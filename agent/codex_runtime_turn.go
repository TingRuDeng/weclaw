package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
)

type codexLeasedTurnOptions struct {
	binding  CodexThreadBinding
	request  CodexTurnRequest
	lease    *codexWriterLease
	permit   *codexAppServerPermit
	baseline codexInputDeliveryBaseline
}

const codexTurnStateRaceRetries = 2

// RunCodexTurn reads the authoritative thread state for each input. Active
// turns receive turn/steer; idle turns receive turn/start. Deterministic state
// races are re-read, while unknown delivery is never retried blindly.
func (a *ACPAgent) RunCodexTurn(ctx context.Context, req CodexTurnRequest) (string, error) {
	return a.runCodexTurn(ctx, req, codexTurnStateRaceRetries)
}

// SteerCodexInput reads the selected thread runtime's authoritative state and submits one
// input only when the thread is active. It never starts a new turn or creates a
// second observer; callers can fall back to RunCodexTurn after ErrCodexNoActiveTurn.
func (a *ACPAgent) SteerCodexInput(ctx context.Context, req CodexTurnRequest) (string, error) {
	a.codexAdmissionMu.Lock()
	admissionLocked := true
	defer func() {
		if admissionLocked {
			a.codexAdmissionMu.Unlock()
		}
	}()

	binding, err := a.resolveCodexRuntimeForInputLocked(ctx, req.Runtime)
	if err != nil {
		return "", err
	}

	var permit *codexAppServerPermit
	if a.protocol == protocolCodexAppServer {
		permit, err = a.ensureCodexAppServerGate().acquire(ctx)
		if err != nil {
			return "", err
		}
		defer permit.release()
	}
	binding, err = a.prepareCodexRuntimeForWrite(ctx, req.Runtime, binding)
	if err != nil {
		return "", err
	}
	a.codexAdmissionMu.Unlock()
	admissionLocked = false

	state := binding.State
	if !state.Active {
		return "", ErrCodexNoActiveTurn
	}
	return a.submitCodexSteer(ctx, req, state, codexTurnStateRaceRetries)
}

type codexAdmittedTurnContextKey struct{}

func (a *ACPAgent) runCodexTurn(ctx context.Context, req CodexTurnRequest, raceRetries int) (string, error) {
	baseCtx := ctx
	a.codexAdmissionMu.Lock()
	admissionLocked := true
	defer func() {
		if admissionLocked {
			a.codexAdmissionMu.Unlock()
		}
	}()
	binding, err := a.resolveCodexRuntimeForInputLocked(ctx, req.Runtime)
	if err != nil {
		req, binding, err = a.replaceMissingFirstTurnThread(ctx, req, err)
		if err != nil {
			return "", err
		}
	}
	// Runtime discovery, account reconciliation, and handoff may restart the
	// shared Host by draining this gate. Admit the turn only after those
	// maintenance paths finish, then acquire the writer lease while the permit
	// is held so account switching cannot observe a lease-free admitted turn.
	var permit *codexAppServerPermit
	if a.protocol == protocolCodexAppServer {
		permit, err = a.ensureCodexAppServerGate().acquire(ctx)
		if err != nil {
			return "", err
		}
		ctx = context.WithValue(ctx, codexAdmittedTurnContextKey{}, a)
	}
	releasePermit := func() {
		if permit != nil {
			permit.release()
			permit = nil
		}
	}
	defer releasePermit()
	binding, err = a.prepareCodexRuntimeForWrite(ctx, req.Runtime, binding)
	if err != nil {
		return "", err
	}
	if binding.State.Active {
		a.codexAdmissionMu.Unlock()
		admissionLocked = false
		return a.steerAndObserveCodexTurnWithPermit(baseCtx, req, binding.State, raceRetries, releasePermit)
	}
	lease, err := a.codexOwners.beginTurn(req.Runtime)
	if err != nil {
		if errors.Is(err, ErrCodexWriterBusy) && raceRetries > 0 {
			resolved, exists := a.codexOwners.writerLeaseResolution(req.Runtime.Ref.ThreadID)
			a.codexAdmissionMu.Unlock()
			admissionLocked = false
			releasePermit()
			if exists {
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-resolved:
				}
			}
			return a.redispatchCodexTurn(baseCtx, req, raceRetries-1)
		}
		return "", err
	}
	a.codexAdmissionMu.Unlock()
	admissionLocked = false
	retainLease := false
	defer func() {
		if !retainLease {
			lease.finish()
		}
	}()
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go cancelCodexTurnOnConflict(turnCtx, cancel, lease.conflictSignal())
	baseline := newCodexStartDeliveryBaseline(req, binding.State)
	if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptPending); err != nil {
		return "", err
	}

	reply, runErr := a.runCodexTurnWithLease(turnCtx, codexLeasedTurnOptions{
		binding: binding, request: req, lease: lease, permit: permit, baseline: baseline,
	})
	if leaseErr := lease.check(); leaseErr != nil {
		return "", leaseErr
	}
	if isCodexInputDeliveryUnknown(runErr) {
		turnID, confirmErr := a.confirmCodexInputDelivery(ctx, req, baseline)
		if confirmErr != nil {
			if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptUnconfirmed); err != nil {
				log.Printf("[codex-input] 保存未知交付状态失败 thread=%q: %v", req.Runtime.Ref.ThreadID, err)
			}
			lease.markUncertain()
			retainLease = true
			return "", confirmErr
		}
		if err := lease.accept(turnID); err != nil {
			lease.markUncertain()
			retainLease = true
			return "", fmt.Errorf("%w: %v", errCodexTurnStartAcceptanceFailed, err)
		}
		if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptAccepted); err != nil {
			log.Printf("[codex-input] 保存已确认交付状态失败 thread=%q turn=%q: %v", req.Runtime.Ref.ThreadID, turnID, err)
		}
		if req.OnTurnStarted != nil {
			if err := req.OnTurnStarted(req.Runtime.Ref, turnID); err != nil {
				lease.markUncertain()
				retainLease = true
				return "", fmt.Errorf("%w: %v", errCodexTurnStartAcceptanceFailed, err)
			}
		}
		releasePermit()
		reply, runErr = a.WatchCodexThreadEventsForTurn(
			baseCtx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID, turnID, req.OnProgressEvent,
		)
	}
	uncertain := codexTurnExitLacksTerminalProof(runErr)
	if runErr != nil && !uncertain && raceRetries > 0 && lease.acceptedTurnID() == "" && isCodexRejectedTurnStateRace(runErr) {
		lease.finish()
		releasePermit()
		return a.redispatchCodexTurn(baseCtx, req, raceRetries-1)
	}
	if runErr != nil && !uncertain && lease.acceptedTurnID() == "" {
		recordCodexRejectedInputAttempt(req, baseline)
	}
	if retainCodexTurnLeaseOnUnprovenExit(lease, runErr) {
		retainLease = true
	}
	var interrupted *CodexTurnInterruptedError
	if errors.As(runErr, &interrupted) {
		lease.markUncertain()
		interrupted.setTerminalConfirmation(lease.finish)
		retainLease = true
	}
	return reply, runErr
}

// codexTurnExitLacksTerminalProof identifies the exits where the client lost
// the observation or confirmation channel after input may have reached the
// Host. The writer lease stays uncertain until an authoritative terminal
// snapshot releases it.
func retainCodexTurnLeaseOnUnprovenExit(lease *codexWriterLease, runErr error) bool {
	if !codexTurnExitLacksTerminalProof(runErr) {
		return false
	}
	lease.markUncertain()
	return true
}

func codexTurnExitLacksTerminalProof(runErr error) bool {
	return errors.Is(runErr, ErrCodexObserverDetached) ||
		errors.Is(runErr, ErrCodexInputDeliveryUnconfirmed) ||
		errors.Is(runErr, errCodexTurnStartAcceptanceFailed) ||
		errors.Is(runErr, errCodexInteractionResponseFailed)
}

func (a *ACPAgent) resolveCodexRuntimeForInputLocked(
	ctx context.Context,
	req CodexRuntimeRequest,
) (CodexThreadBinding, error) {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return CodexThreadBinding{}, err
	}
	intent := a.beginCodexThreadBindingIntent(req.Ref.ConversationID, req.Ref.ThreadID)
	// A private Desktop binding always stays on its verified IPC transport. It
	// must never fall through to app-server startup merely because this route is
	// not the one that originally populated the runtime cache.
	if a.desktopProbe != nil && !a.codexDesktopHostSelection {
		if current, err := a.CurrentCodexRuntime(req); err == nil && current.Runtime == CodexRuntimeDesktop {
			if a.desktopRuntime == nil {
				return CodexThreadBinding{}, ErrCodexRuntimeUnavailable
			}
			if err := a.desktopProbe.LoadHistory(ctx, req.Ref); err != nil {
				return CodexThreadBinding{}, err
			}
			state, stateErr := a.desktopRuntime.threadState(req.Ref.ThreadID)
			state, stateErr = validateCodexThreadSelectionState(req.Ref.ThreadID, state, stateErr)
			if stateErr != nil {
				return CodexThreadBinding{}, stateErr
			}
			current.Ref = req.Ref
			current.State = state
			return a.commitCodexRuntimeBindingIntent(
				intent,
				func(ownerRevision uint64) (CodexThreadBinding, error) {
					return a.codexOwners.bindConversationAtRevision(req.Ref, current, ownerRevision)
				},
			)
		}
	}

	var (
		binding CodexThreadBinding
		err     error
	)
	if a.desktopProbe == nil || !a.codexDesktopHostSelection {
		if a.desktopProbe != nil {
			if err := a.reconcileCodexHostTopologyLocked(ctx); err != nil {
				return CodexThreadBinding{}, err
			}
		}
		if a.usesCodexSharedHost() {
			if err := a.ensureStarted(ctx); err != nil {
				return CodexThreadBinding{}, err
			}
		}
		if err := a.ensureCodexAccountForTurn(ctx); err != nil {
			return CodexThreadBinding{}, err
		}
		preparation, prepareErr := a.prepareCodexThreadProviderLocked(ctx, req)
		if prepareErr != nil {
			return CodexThreadBinding{}, prepareErr
		}
		if preparation.Deferred {
			return CodexThreadBinding{}, errCodexProviderMigrationDeferred
		}
		binding, err = a.activateSharedCodexHostWithIntent(ctx, req, intent, 0)
	} else {
		preparation, prepareErr := a.prepareCodexThreadProviderLocked(ctx, req)
		if prepareErr != nil {
			return CodexThreadBinding{}, prepareErr
		}
		if preparation.Deferred {
			return CodexThreadBinding{}, errCodexProviderMigrationDeferred
		}
		binding, err = a.inspectCodexRuntimeWithIntentLocked(ctx, req, intent)
	}
	if err != nil {
		return binding, err
	}
	if a.desktopProbe != nil && (binding.Runtime == CodexRuntimeUnknown || binding.Runtime == CodexRuntimeConflict) {
		return a.handoffCodexRuntimeWithIntentLocked(ctx, req, intent)
	}
	return binding, nil
}

func (a *ACPAgent) prepareCodexRuntimeForWrite(
	ctx context.Context,
	req CodexRuntimeRequest,
	binding CodexThreadBinding,
) (CodexThreadBinding, error) {
	if binding.Runtime != CodexRuntimeWeClaw {
		if strings.EqualFold(binding.State.ThreadStatus, "systemError") {
			return binding, &CodexThreadNotWritableError{
				ThreadID:     req.Ref.ThreadID,
				ThreadStatus: binding.State.ThreadStatus,
				Phase:        CodexThreadRejectPhasePreflightRead,
			}
		}
		return binding, nil
	}
	a.codexSubscriptionMu.Lock()
	defer a.codexSubscriptionMu.Unlock()
	needsResume := strings.EqualFold(binding.State.ThreadStatus, "notLoaded") && !binding.State.Active
	if strings.EqualFold(binding.State.ThreadStatus, "systemError") {
		return binding, &CodexThreadNotWritableError{
			ThreadID:     req.Ref.ThreadID,
			ThreadStatus: binding.State.ThreadStatus,
			Phase:        CodexThreadRejectPhasePreflightRead,
		}
	}
	if !needsResume {
		return binding, nil
	}
	intent, ok := a.currentCodexThreadBindingIntent(req.Ref)
	if !ok {
		return binding, ErrCodexControlChanged
	}
	if err := a.resumeThreadWithoutSubscription(ctx, req.Ref.ConversationID, req.Ref.ThreadID); err != nil {
		if recovered, ok, recoverErr := a.recoverCodexDesktopActiveWriterExpected(
			ctx, req, err, &binding, intent,
		); recoverErr != nil {
			return binding, recoverErr
		} else if ok {
			return recovered, nil
		}
		return binding, fmt.Errorf("写入前恢复 Codex thread: %w", err)
	}
	state, _, err := a.readCodexAppServerThreadStateResult(ctx, req.Ref.ThreadID)
	if err != nil {
		return binding, err
	}
	if strings.EqualFold(state.ThreadStatus, "systemError") || strings.EqualFold(state.ThreadStatus, "notLoaded") {
		return binding, &CodexThreadNotWritableError{
			ThreadID:     req.Ref.ThreadID,
			ThreadStatus: state.ThreadStatus,
			Phase:        CodexThreadRejectPhasePostResumeRead,
		}
	}
	binding, err = a.commitCodexThreadBindingIntent(
		intent, false, true,
		func(ownerRevision uint64) (CodexThreadBinding, error) {
			return a.codexOwners.activateRuntimeAtRevision(
				req, CodexRuntimeWeClaw, state, ownerRevision, intent.expectedThreadID,
			)
		},
	)
	if err == nil {
		a.persistState()
	}
	return binding, err
}

// recoverCodexDesktopActiveWriterExpected handles the Codex App Code Mode
// topology. Only verified follower IPC may steer the process holding the
// writer lock, and only for the active turn proven by Desktop state.
func (a *ACPAgent) recoverCodexDesktopActiveWriterExpected(
	ctx context.Context,
	req CodexRuntimeRequest,
	resumeErr error,
	expected *CodexThreadBinding,
	intent codexThreadBindingIntent,
) (CodexThreadBinding, bool, error) {
	if !a.codexDesktopCoordination || a.desktopProbe == nil || a.desktopRuntime == nil ||
		!strings.Contains(strings.ToLower(resumeErr.Error()), "already has an active writer") {
		return CodexThreadBinding{}, false, nil
	}
	if err := a.desktopProbe.LoadHistoryForActiveWriter(ctx, req.Ref); err != nil {
		return CodexThreadBinding{}, false, nil
	}
	state, err := a.desktopRuntime.threadState(req.Ref.ThreadID)
	state, err = validateCodexThreadSelectionState(req.Ref.ThreadID, state, err)
	if err != nil || strings.EqualFold(state.ThreadStatus, "systemError") ||
		!state.Active || strings.TrimSpace(state.ActiveTurnID) == "" {
		return CodexThreadBinding{}, false, nil
	}
	binding, err := a.commitCodexThreadBindingIntent(
		intent, false, false,
		func(ownerRevision uint64) (CodexThreadBinding, error) {
			return a.codexOwners.activateDesktopActiveWriter(
				req, expected, state, ownerRevision, intent.expectedThreadID,
			)
		},
	)
	if err != nil {
		return binding, false, err
	}
	a.persistState()
	log.Printf("[codex-runtime] Codex App Code Mode owns active writer; using verified Desktop follower thread=%q turn=%q",
		req.Ref.ThreadID, state.ActiveTurnID)
	return binding, true, nil
}

func (a *ACPAgent) redispatchCodexTurn(ctx context.Context, req CodexTurnRequest, raceRetries int) (string, error) {
	state, err := a.ReadCodexThreadState(ctx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID)
	if err != nil {
		return "", err
	}
	if state.Active {
		return a.steerAndObserveCodexTurn(ctx, req, state, raceRetries)
	}
	return a.runCodexTurn(ctx, req, raceRetries)
}

func (a *ACPAgent) steerAndObserveCodexTurn(
	ctx context.Context,
	req CodexTurnRequest,
	state CodexThreadState,
	raceRetries int,
) (string, error) {
	return a.steerAndObserveCodexTurnWithPermit(ctx, req, state, raceRetries, nil)
}

func (a *ACPAgent) steerAndObserveCodexTurnWithPermit(
	ctx context.Context,
	req CodexTurnRequest,
	state CodexThreadState,
	raceRetries int,
	releasePermit func(),
) (string, error) {
	turnID, err := a.submitCodexSteer(ctx, req, state, raceRetries)
	if releasePermit != nil {
		releasePermit()
	}
	if errors.Is(err, ErrCodexNoActiveTurn) && raceRetries > 0 {
		return a.runCodexTurn(ctx, req, raceRetries-1)
	}
	if err != nil {
		return "", err
	}
	return a.WatchCodexThreadEventsForTurn(
		ctx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID, turnID, req.OnProgressEvent,
	)
}

func (a *ACPAgent) submitCodexSteer(
	ctx context.Context,
	req CodexTurnRequest,
	state CodexThreadState,
	raceRetries int,
) (string, error) {
	if !state.Active {
		return "", ErrCodexNoActiveTurn
	}
	turnID := strings.TrimSpace(state.ActiveTurnID)
	if turnID == "" {
		if raceRetries <= 0 {
			return "", &CodexThreadNotWritableError{
				ThreadID:     req.Runtime.Ref.ThreadID,
				ThreadStatus: firstNonEmpty(state.ThreadStatus, "active"),
				Phase:        CodexThreadRejectPhaseSteerMissingTurnID,
			}
		}
		return a.rereadAndSubmitCodexSteer(ctx, req, raceRetries-1)
	}
	baseline, err := a.captureCodexSteerDeliveryBaseline(ctx, req, state)
	if err != nil {
		return "", err
	}
	if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptPending); err != nil {
		return "", err
	}
	err = a.steerCodexThreadInput(
		ctx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID, turnID, req.Message, req.Images,
	)
	if err != nil {
		if isCodexInputDeliveryUnknown(err) {
			confirmedTurnID, confirmErr := a.confirmCodexInputDelivery(ctx, req, baseline)
			if confirmErr != nil {
				if persistErr := notifyCodexInputAttempt(req, baseline, CodexInputAttemptUnconfirmed); persistErr != nil {
					log.Printf("[codex-input] 保存未知交付状态失败 thread=%q: %v", req.Runtime.Ref.ThreadID, persistErr)
				}
				return "", confirmErr
			}
			turnID = confirmedTurnID
		} else {
			if raceRetries > 0 && isCodexRejectedTurnStateRace(err) {
				return a.rereadAndSubmitCodexSteer(ctx, req, raceRetries-1)
			}
			recordCodexRejectedInputAttempt(req, baseline)
			return "", err
		}
	}
	if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptAccepted); err != nil {
		log.Printf("[codex-input] 保存已确认交付状态失败 thread=%q turn=%q: %v", req.Runtime.Ref.ThreadID, turnID, err)
	}
	if req.OnTurnSteered != nil {
		if err := req.OnTurnSteered(req.Runtime.Ref, turnID); err != nil {
			return "", err
		}
	}
	return turnID, nil
}

func recordCodexRejectedInputAttempt(req CodexTurnRequest, baseline codexInputDeliveryBaseline) {
	if err := notifyCodexInputAttempt(req, baseline, CodexInputAttemptRejected); err != nil {
		log.Printf("[codex-input] 保存明确拒绝状态失败 thread=%q: %v", req.Runtime.Ref.ThreadID, err)
	}
}

func (a *ACPAgent) rereadAndSubmitCodexSteer(
	ctx context.Context,
	req CodexTurnRequest,
	raceRetries int,
) (string, error) {
	state, err := a.ReadCodexThreadState(ctx, req.Runtime.Ref.ConversationID, req.Runtime.Ref.ThreadID)
	if err != nil {
		return "", err
	}
	if !state.Active {
		return "", ErrCodexNoActiveTurn
	}
	return a.submitCodexSteer(ctx, req, state, raceRetries)
}

// codexTurnRejectedStateRaceError 只由 turn/start 或 turn/steer 写入 RPC 在
// 明确拒绝（非交付未知、非超时/断连）时包装，作为允许重读重试的唯一凭据。
type codexTurnRejectedStateRaceError struct {
	method string
	err    error
}

func (e *codexTurnRejectedStateRaceError) Error() string { return e.err.Error() }
func (e *codexTurnRejectedStateRaceError) Unwrap() error { return e.err }

func isCodexRejectedTurnStateRace(err error) bool {
	var target *codexTurnRejectedStateRaceError
	return errors.As(err, &target)
}

// classifyCodexRejectedTurnStateRace 仅在写入调用点把明确的未接受状态竞态
// 转为结构化错误；交付未知、超时和断连绝不进入可重发分类。
func classifyCodexRejectedTurnStateRace(method string, err error) error {
	if err == nil {
		return nil
	}
	if isCodexInputDeliveryUnknown(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if !isCodexTurnStateRace(err) {
		return err
	}
	return &codexTurnRejectedStateRaceError{method: method, err: err}
}

func isCodexTurnStateRace(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"already has an active turn",
		"already active",
		"no active turn",
		"expected turn id",
		"expectedturnid",
		"active turn changed",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// replaceMissingFirstTurnThread 仅在 app-server 明确确认旧 thread 不存在且外层允许首写补建时创建替代 thread。
func (a *ACPAgent) replaceMissingFirstTurnThread(
	ctx context.Context,
	req CodexTurnRequest,
	recoveryErr error,
) (CodexTurnRequest, CodexThreadBinding, error) {
	if !req.Runtime.PendingFirstTurn || req.OnThreadReplaced == nil || !isMissingThreadError(recoveryErr) {
		return req, CodexThreadBinding{}, recoveryErr
	}
	previous := req.Runtime.Ref
	threadID, err := a.createThread(ctx, previous.ConversationID)
	if err != nil {
		return req, CodexThreadBinding{}, fmt.Errorf("补建 Codex 首次写入 thread: %w", err)
	}
	current := CodexThreadRef{ConversationID: previous.ConversationID, ThreadID: threadID}
	if err := req.OnThreadReplaced(previous, current); err != nil {
		return req, CodexThreadBinding{}, fmt.Errorf("提交 Codex 首次写入 thread 替换: %w", err)
	}
	req.Runtime.Ref = current
	req.Runtime.Checkpoint = CodexRolloutCheckpoint{}
	req.Runtime.PendingFirstTurn = true
	intent, ok := a.currentCodexThreadBindingIntent(current)
	if !ok {
		return req, CodexThreadBinding{}, ErrCodexControlChanged
	}
	binding, err := a.commitCodexThreadBindingIntent(
		intent, false, true,
		func(ownerRevision uint64) (CodexThreadBinding, error) {
			return a.codexOwners.activateRuntimeAtRevision(
				req.Runtime, CodexRuntimeWeClaw, CodexThreadState{ThreadID: threadID},
				ownerRevision, intent.expectedThreadID,
			)
		},
	)
	if err != nil {
		return req, binding, err
	}
	a.persistState()
	return req, binding, nil
}

func (a *ACPAgent) runCodexTurnWithLease(ctx context.Context, opts codexLeasedTurnOptions) (string, error) {
	req := opts.request
	onStarted := func(turnID string) error {
		if err := opts.lease.accept(turnID); err != nil {
			return fmt.Errorf("%w: %v", errCodexTurnStartAcceptanceFailed, err)
		}
		if err := notifyCodexInputAttempt(req, opts.baseline, CodexInputAttemptAccepted); err != nil {
			log.Printf("[codex-input] 保存已确认交付状态失败 thread=%q turn=%q: %v", req.Runtime.Ref.ThreadID, turnID, err)
		}
		if req.OnTurnStarted != nil {
			if err := req.OnTurnStarted(req.Runtime.Ref, turnID); err != nil {
				return fmt.Errorf("%w: %v", errCodexTurnStartAcceptanceFailed, err)
			}
		}
		return nil
	}
	if a.desktopProbe == nil {
		return a.chatCodexAppServerControlledTurn(codexAppServerTurnOptions{
			ctx: ctx, conversationID: req.Runtime.Ref.ConversationID,
			message: req.Message, images: req.Images,
			onProgress: req.OnProgress, onProgressEvent: req.OnProgressEvent, onStarted: onStarted,
			permit: opts.permit,
		})
	}
	switch opts.binding.Runtime {
	case CodexRuntimeDesktop:
		return a.chatCodexDesktopTurn(codexDesktopTurnOptions{
			ctx: ctx, binding: opts.binding, message: req.Message, images: req.Images,
			onProgress: req.OnProgress, onProgressEvent: req.OnProgressEvent, onStarted: onStarted,
		})
	case CodexRuntimeWeClaw:
		return a.chatCodexAppServerControlledTurn(codexAppServerTurnOptions{
			ctx: ctx, conversationID: req.Runtime.Ref.ConversationID,
			message: req.Message, images: req.Images,
			onProgress: req.OnProgress, onProgressEvent: req.OnProgressEvent, onStarted: onStarted,
			permit: opts.permit,
		})
	case CodexRuntimeConflict:
		return "", ErrCodexRuntimeConflict
	default:
		return "", fmt.Errorf("%w: %s", ErrCodexRuntimeUnavailable, opts.binding.Runtime)
	}
}

func cancelCodexTurnOnConflict(ctx context.Context, cancel context.CancelFunc, conflict <-chan struct{}) {
	select {
	case <-ctx.Done():
	case <-conflict:
		cancel()
	}
}
