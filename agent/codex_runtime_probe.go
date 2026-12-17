package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	// Desktop history may initialize the IPC client, issue the history request,
	// and wait for the returned revision to be projected locally.
	codexRuntimeHandoffProbeTimeout = 2*codexDesktopRequestTimeout + codexDesktopStateApplyTimeout
	// Each blocking shared-host activation phase gets the former thread-control
	// RPC budget. The caller's shorter deadline still caps the complete handoff.
	codexRuntimeHandoffActivationTimeout = 15 * time.Second
	codexThreadTurnsPageSize             = 64
	codexThreadItemsPageSize             = 32
)

var errCodexThreadItemsListUnsupported = errors.New("Codex app-server does not support thread/items/list")

// InspectCodexRuntime 每次重新探测 Desktop，并同步已持久化的用户控制意图。
func (a *ACPAgent) InspectCodexRuntime(ctx context.Context, req CodexRuntimeRequest) (CodexThreadBinding, error) {
	a.codexAdmissionMu.Lock()
	defer a.codexAdmissionMu.Unlock()
	return a.inspectCodexRuntimeLocked(ctx, req)
}

func (a *ACPAgent) inspectCodexRuntimeLocked(ctx context.Context, req CodexRuntimeRequest) (CodexThreadBinding, error) {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return CodexThreadBinding{}, err
	}
	intent := a.beginCodexThreadBindingIntent(req.Ref.ConversationID, req.Ref.ThreadID)
	return a.inspectCodexRuntimeWithIntentLocked(ctx, req, intent)
}

func (a *ACPAgent) inspectCodexRuntimeWithIntentLocked(
	ctx context.Context,
	req CodexRuntimeRequest,
	intent codexThreadBindingIntent,
) (CodexThreadBinding, error) {
	if err := a.reconcileCodexHostTopologyLocked(ctx); err != nil {
		return unknownCodexRuntimeSnapshot(req, CodexThreadState{}), err
	}
	if a.desktopProbe == nil || a.officialDaemonIsAuthoritativeForUnknownBinding() {
		return a.activateSharedCodexHostWithIntent(ctx, req, intent, 0)
	}
	runtime, state, err := a.probeCodexRuntime(ctx, req, codexRuntimeProbeOptions{})
	if runtime == CodexRuntimeDesktop && a.codexDesktopHostSelection {
		if transitionErr := a.transitionCodexRuntimeToDesktop(ctx); transitionErr != nil {
			if a.desktopRuntime != nil {
				_ = a.desktopRuntime.disconnect()
			}
			return unknownCodexRuntimeSnapshot(req, state), transitionErr
		}
	}
	binding, activateErr := a.commitCodexRuntimeBindingIntent(
		intent,
		func(ownerRevision uint64) (CodexThreadBinding, error) {
			return a.codexOwners.activateRuntimeAtRevision(
				req, runtime, state, ownerRevision, intent.expectedThreadID,
			)
		},
	)
	if activateErr != nil {
		return binding, activateErr
	}
	return binding, err
}

// CurrentCodexRuntime 返回已建立的 runtime 绑定，不向 Desktop 发起同步探测。
func (a *ACPAgent) CurrentCodexRuntime(req CodexRuntimeRequest) (CodexThreadBinding, error) {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return CodexThreadBinding{}, err
	}
	binding, ok := a.codexOwners.threadBinding(req.Ref.ThreadID)
	if !ok {
		return unknownCodexRuntimeSnapshot(req, CodexThreadState{}), nil
	}
	if a.desktopProbe == nil {
		binding.Ref = req.Ref
		binding.Control = req.Intent
		return binding, nil
	}
	binding.Ref = req.Ref
	return binding, nil
}

// ReconcileCodexObservedTurn 收敛显式接管后正在观察的 Desktop 或共享 daemon turn 状态。
func (a *ACPAgent) ReconcileCodexObservedTurn(_ context.Context, req CodexRuntimeRequest, state CodexThreadState) (CodexThreadBinding, error) {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return CodexThreadBinding{}, err
	}
	intent, ok := a.observedCodexRuntimeBindingIntent(req.Ref)
	if !ok {
		return CodexThreadBinding{}, ErrCodexControlChanged
	}
	officialSharedHost := a.usesOfficialCodexDaemon() &&
		a.codexRuntimeModeSnapshot() == CodexRuntimeWeClaw && !a.codexDesktopHostSelection
	if officialSharedHost {
		var retained bool
		return a.commitCodexRuntimeBindingIntent(
			intent,
			func(uint64) (CodexThreadBinding, error) {
				binding, currentRetained, err := a.codexOwners.reconcileUncertainSharedHostLease(req, state)
				retained = currentRetained
				if err != nil || retained {
					return binding, err
				}
				return a.codexOwners.reconcileSharedHostObservedTurn(req, state)
			},
		)
	}
	if a.desktopProbe == nil {
		return a.commitCodexRuntimeBindingIntent(
			intent,
			func(ownerRevision uint64) (CodexThreadBinding, error) {
				return a.codexOwners.activateRuntimeAtRevision(
					req, CodexRuntimeWeClaw, state, ownerRevision, intent.expectedThreadID,
				)
			},
		)
	}
	return a.commitCodexRuntimeBindingIntent(
		intent,
		func(uint64) (CodexThreadBinding, error) {
			return a.codexOwners.reconcileObservedTurn(req, state)
		},
	)
}

func unknownCodexRuntimeSnapshot(req CodexRuntimeRequest, state CodexThreadState) CodexThreadBinding {
	state.ThreadID = req.Ref.ThreadID
	return CodexThreadBinding{
		Ref: req.Ref, Control: req.Intent, Runtime: CodexRuntimeUnknown, State: state,
	}
}

// HandoffCodexRuntime 保留兼容 API 名称；它绑定 frontend，并只在确需更换 Host 时执行切换。
func (a *ACPAgent) HandoffCodexRuntime(ctx context.Context, req CodexRuntimeRequest) (CodexThreadBinding, error) {
	a.codexAdmissionMu.Lock()
	defer a.codexAdmissionMu.Unlock()
	return a.handoffCodexRuntimeLocked(ctx, req)
}

func (a *ACPAgent) handoffCodexRuntimeLocked(ctx context.Context, req CodexRuntimeRequest) (CodexThreadBinding, error) {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return CodexThreadBinding{}, err
	}
	intent := a.beginCodexThreadBindingIntent(req.Ref.ConversationID, req.Ref.ThreadID)
	return a.handoffCodexRuntimeWithIntentLocked(ctx, req, intent)
}

func (a *ACPAgent) handoffCodexRuntimeWithIntentLocked(
	ctx context.Context,
	req CodexRuntimeRequest,
	intent codexThreadBindingIntent,
) (CodexThreadBinding, error) {
	if req.Intent.Owner != CodexControlUnclaimed {
		if err := a.reconcileCodexHostTopologyLocked(ctx); err != nil {
			return CodexThreadBinding{}, err
		}
	}
	if a.desktopProbe == nil {
		return a.activateSharedCodexHostWithIntent(
			ctx, req, intent, codexRuntimeHandoffActivationTimeout,
		)
	}
	if req.Intent.Owner == CodexControlUnclaimed {
		return a.commitCodexRuntimeBindingIntent(
			intent,
			func(ownerRevision uint64) (CodexThreadBinding, error) {
				return a.codexOwners.activateRuntimeAtRevision(
					req, CodexRuntimeUnknown, CodexThreadState{ThreadID: req.Ref.ThreadID},
					ownerRevision, intent.expectedThreadID,
				)
			},
		)
	}
	// thread/start/session resume 已经给出了当前 app-server 的本地 writer 证据。
	// 窗口认领只需同步控制 revision，不应为此再次探测 Codex Desktop。
	if isRemoteCodexControlOwner(req.Intent.Owner) && !a.codexDesktopCoordination {
		if current, ok := a.codexOwners.threadBinding(req.Ref.ThreadID); ok && current.Runtime == CodexRuntimeWeClaw {
			binding, err := a.commitCodexThreadBindingIntent(
				intent, false, false,
				func(ownerRevision uint64) (CodexThreadBinding, error) {
					return a.codexOwners.activateRuntimeAtRevision(
						req, CodexRuntimeWeClaw, current.State,
						ownerRevision, intent.expectedThreadID,
					)
				},
			)
			if err == nil {
				a.persistState()
			}
			return binding, err
		}
	}
	// official daemon 是唯一 Host 时，Codex App 只是 frontend。App 的
	// Desktop IPC 可能不存在或已不可达，不能阻止飞书 follower 直接复用
	// 同一 daemon；否则每次恢复都会把 frontend 故障误报成 Host ownership unknown。
	if isRemoteCodexControlOwner(req.Intent.Owner) &&
		a.usesOfficialCodexDaemon() &&
		a.codexRuntimeModeSnapshot() == CodexRuntimeWeClaw &&
		!a.codexDesktopHostSelection {
		return a.activateSharedCodexHostWithIntent(
			ctx, req, intent, codexRuntimeHandoffActivationTimeout,
		)
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, codexRuntimeHandoffProbeTimeout)
	runtime, state, err := a.probeCodexRuntime(probeCtx, req, codexRuntimeProbeOptions{
		allowConflictRecovery: true,
		allowNoClientRelease:  true,
	})
	cancelProbe()
	if isRemoteCodexControlOwner(req.Intent.Owner) && canRecoverCodexRuntimeForRemoteOwner(err) &&
		(!a.codexDesktopCoordination || desktopHostDefinitelyAbsent(a.desktopProbe)) {
		log.Printf("[codex-runtime] remote owner 忽略 Desktop 探测不确定状态 thread=%q: %v", req.Ref.ThreadID, err)
		runtime, err = CodexRuntimeUnknown, nil
	}
	if err != nil && !(req.Intent.Owner == CodexControlDesktop && runtime == CodexRuntimeConflict) {
		return CodexThreadBinding{}, err
	}
	// The verified daemon is already the authoritative Host. Once the explicit
	// Desktop probe confirms release, attaching a new frontend only needs to read
	// and bind the target thread on the existing client. Restarting that client
	// would unnecessarily drain unrelated active turns.
	if isRemoteCodexControlOwner(req.Intent.Owner) && runtime == CodexRuntimeUnknown &&
		a.usesOfficialCodexDaemon() && a.codexRuntimeModeSnapshot() == CodexRuntimeWeClaw {
		return a.activateSharedCodexHostWithIntent(
			ctx, req, intent, codexRuntimeHandoffActivationTimeout,
		)
	}
	if req.Intent.Owner == CodexControlDesktop && runtime == CodexRuntimeConflict {
		runtime = CodexRuntimeDesktop
	}
	if runtime == CodexRuntimeDesktop && a.codexDesktopHostSelection {
		activationCtx, cancelActivation := context.WithTimeout(ctx, codexRuntimeHandoffActivationTimeout)
		defer cancelActivation()
		if transitionErr := a.transitionCodexRuntimeToDesktop(activationCtx); transitionErr != nil {
			if a.desktopRuntime != nil {
				_ = a.desktopRuntime.disconnect()
			}
			return CodexThreadBinding{}, transitionErr
		}
	}
	if req.Intent.Owner == CodexControlDesktop || runtime != CodexRuntimeUnknown {
		if runtime == CodexRuntimeWeClaw {
			binding, activateErr := a.commitCodexThreadBindingIntent(
				intent, false, false,
				func(ownerRevision uint64) (CodexThreadBinding, error) {
					return a.codexOwners.activateRuntimeAtRevision(
						req, runtime, state, ownerRevision, intent.expectedThreadID,
					)
				},
			)
			if activateErr == nil {
				a.persistState()
			}
			return binding, activateErr
		}
		return a.commitCodexRuntimeBindingIntent(
			intent,
			func(ownerRevision uint64) (CodexThreadBinding, error) {
				return a.codexOwners.activateRuntimeAtRevision(
					req, runtime, state, ownerRevision, intent.expectedThreadID,
				)
			},
		)
	}
	return a.activateSharedCodexHostWithIntent(
		ctx, req, intent, codexRuntimeHandoffActivationTimeout,
	)
}

// canRecoverCodexRuntimeForRemoteOwner 只放宽已持久化 remote owner 的 Desktop 探测结果。
// Desktop 不可达或旧 conflict 不能证明存在另一 writer；真正的 writer lease 仍在入口处拒绝移交。
func canRecoverCodexRuntimeForRemoteOwner(err error) bool {
	return errors.Is(err, ErrCodexDesktopOwnershipUnknown) || errors.Is(err, ErrCodexRuntimeConflict)
}

// MarkCodexRuntimeConflict 将无法确认 writer 的 thread 持续登记为冲突态。
func (a *ACPAgent) MarkCodexRuntimeConflict(ctx context.Context, req CodexRuntimeRequest) error {
	if err := a.validateCodexRuntimeSupport(req); err != nil {
		return err
	}
	_ = ctx
	if a.desktopProbe == nil {
		// A transport timeout is not evidence of a second writer. The single
		// app-server remains authoritative and will reject conflicting turn IDs.
		return nil
	}
	intent, ok := a.observedCodexRuntimeBindingIntent(req.Ref)
	if !ok {
		return ErrCodexControlChanged
	}
	_, err := a.commitCodexRuntimeBindingIntent(
		intent,
		func(ownerRevision uint64) (CodexThreadBinding, error) {
			return a.codexOwners.markRuntimeConflictAtRevision(
				req, "控制权移交结果未确认", ownerRevision, intent.expectedThreadID,
			)
		},
	)
	return err
}

// activateSharedCodexHostWithIntent validates and binds a frontend route
// against the one authoritative app-server without resuming or subscribing.
func (a *ACPAgent) activateSharedCodexHostWithIntent(
	ctx context.Context,
	req CodexRuntimeRequest,
	intent codexThreadBindingIntent,
	phaseTimeout time.Duration,
) (CodexThreadBinding, error) {
	leaseSnapshot, uncertainLease := a.codexOwners.writerLeaseSnapshot(req.Ref.ThreadID)
	hasLease := leaseSnapshot != nil
	startCtx, cancelStart := codexRuntimeActivationPhaseContext(ctx, phaseTimeout)
	err := a.ensureCodexAppServerStartedForTurn(startCtx, req.Ref.ConversationID)
	cancelStart()
	if err != nil {
		return CodexThreadBinding{}, err
	}
	readCtx, cancelRead := codexRuntimeActivationPhaseContext(ctx, phaseTimeout)
	state, _, err := a.readCodexAppServerThreadStateResult(readCtx, req.Ref.ThreadID)
	cancelRead()
	if err != nil {
		return CodexThreadBinding{}, err
	}
	if uncertainLease {
		var retained bool
		binding, reconcileErr := a.commitCodexThreadBindingIntent(
			intent,
			strings.EqualFold(state.ThreadStatus, "notLoaded") && !state.Active,
			false,
			func(ownerRevision uint64) (CodexThreadBinding, error) {
				current, currentRetained, err := a.codexOwners.reconcileUncertainSharedHostLeaseAtRevision(
					req, state, leaseSnapshot, ownerRevision, intent.expectedThreadID,
				)
				retained = currentRetained
				if err != nil {
					return current, err
				}
				if retained {
					return a.codexOwners.bindConversationAtRevision(req.Ref, current, ownerRevision)
				}
				return a.codexOwners.activateRuntimeAtRevision(
					req, CodexRuntimeWeClaw, state, ownerRevision, intent.expectedThreadID,
				)
			},
		)
		if reconcileErr == nil {
			a.persistState()
		}
		return binding, reconcileErr
	}
	if hasLease && !uncertainLease {
		binding, bindErr := a.commitCodexThreadBindingIntent(
			intent,
			strings.EqualFold(state.ThreadStatus, "notLoaded") && !state.Active,
			false,
			func(ownerRevision uint64) (CodexThreadBinding, error) {
				return a.codexOwners.bindSharedHostFrontendDuringLeaseAtRevision(
					req, state, ownerRevision, intent.expectedThreadID,
				)
			},
		)
		if bindErr == nil {
			a.persistState()
		}
		return binding, bindErr
	}
	binding, err := a.commitCodexThreadBindingIntent(
		intent,
		strings.EqualFold(state.ThreadStatus, "notLoaded") && !state.Active,
		false,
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

func codexRuntimeActivationPhaseContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

func isRemoteCodexControlOwner(owner CodexControlOwner) bool {
	return owner == "" || owner == CodexControlRemote
}

func (a *ACPAgent) validateCodexRuntimeSupport(req CodexRuntimeRequest) error {
	if a.protocol != protocolCodexAppServer || a.codexOwners == nil {
		return ErrCodexRuntimeUnavailable
	}
	return validateCodexRuntimeRequest(req)
}

type codexRuntimeProbeOptions struct {
	allowConflictRecovery bool
	allowNoClientRelease  bool
}

// probeCodexRuntime 只把完整 Desktop 快照或明确无人处理视为确定性结论。
func (a *ACPAgent) probeCodexRuntime(ctx context.Context, req CodexRuntimeRequest, opts codexRuntimeProbeOptions) (CodexRuntimeHolder, CodexThreadState, error) {
	current, _ := a.codexOwners.threadBinding(req.Ref.ThreadID)
	if a.desktopProbe == nil {
		return CodexRuntimeUnknown, current.State, ErrCodexDesktopOwnershipUnknown
	}
	if a.codexDesktopCoordination && desktopHostDefinitelyAbsent(a.desktopProbe) {
		if current.Runtime == CodexRuntimeWeClaw {
			return CodexRuntimeWeClaw, current.State, nil
		}
		return CodexRuntimeUnknown, current.State, nil
	}
	loadErr := a.desktopProbe.LoadHistory(ctx, req.Ref)
	if a.codexDesktopHostSelection && loadErr == nil && a.desktopRuntime != nil {
		if state, stateErr := a.desktopRuntime.threadState(req.Ref.ThreadID); stateErr == nil {
			return CodexRuntimeDesktop, state, nil
		}
	}
	// App 和 WeClaw 连接的是同一个 official daemon 时，App 历史只证明
	// thread 对该前端可见，不代表 Desktop 拥有另一个 Host。显式接管应继续
	// 通过现有 daemon 客户端 resume/read，并由该连接建立实时观察器。
	if loadErr == nil && opts.allowNoClientRelease && !a.codexDesktopHostSelection &&
		a.usesOfficialCodexDaemon() && a.codexRuntimeModeSnapshot() == CodexRuntimeWeClaw {
		return CodexRuntimeUnknown, current.State, nil
	}
	if binding, ok := a.codexOwners.threadBinding(req.Ref.ThreadID); ok {
		if binding.Runtime == CodexRuntimeConflict {
			if opts.allowConflictRecovery && desktopReleaseConfirmed(a.desktopProbe, loadErr) {
				return CodexRuntimeUnknown, binding.State, nil
			}
			return CodexRuntimeConflict, binding.State, ErrCodexRuntimeConflict
		}
		if a.codexDesktopHostSelection && binding.Runtime == CodexRuntimeDesktop {
			return CodexRuntimeDesktop, binding.State, nil
		}
	}
	released := desktopReleaseConfirmed(a.desktopProbe, loadErr)
	// A verified official daemon remains the only Host even when the App is
	// visible. During an explicit handoff, no-client then proves only that the
	// App frontend released this thread, so the shared daemon may resume it.
	officialDaemonHandoff := opts.allowNoClientRelease && a.usesOfficialCodexDaemon() &&
		a.codexRuntimeModeSnapshot() == CodexRuntimeWeClaw
	if a.codexDesktopCoordination && !officialDaemonHandoff {
		released = desktopHostDefinitelyAbsent(a.desktopProbe)
	}
	if released {
		if current.Runtime == CodexRuntimeWeClaw {
			return CodexRuntimeWeClaw, current.State, nil
		}
		return CodexRuntimeUnknown, current.State, nil
	}
	return CodexRuntimeUnknown, current.State, codexProbeError(loadErr)
}

func desktopReleaseConfirmed(probe codexDesktopOwnerProbe, loadErr error) bool {
	if errors.Is(loadErr, ErrCodexDesktopNoClient) {
		return true
	}
	socketExists, processExists := probe.Presence()
	return !socketExists && !processExists
}

func codexProbeError(loadErr error) error {
	if loadErr != nil {
		return fmt.Errorf("%w: %v", ErrCodexDesktopOwnershipUnknown, loadErr)
	}
	return ErrCodexDesktopOwnershipUnknown
}

func (a *ACPAgent) readCodexAppServerThreadState(ctx context.Context, threadID string) (CodexThreadState, error) {
	state, _, err := a.readCodexAppServerThreadStateResult(ctx, threadID)
	return state, err
}

// ReadCodexThreadRecentMessages 读取最近若干轮用户/助手可见消息，供手机首屏恢复完整历史。
func (a *ACPAgent) ReadCodexThreadRecentMessages(
	ctx context.Context,
	conversationID string,
	threadID string,
	maxTurns int,
) ([]CodexThreadMessage, error) {
	if a.protocol != protocolCodexAppServer {
		return nil, fmt.Errorf("agent is not codex app-server")
	}
	conversationID = strings.TrimSpace(conversationID)
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, fmt.Errorf("empty thread id")
	}
	if maxTurns <= 0 {
		maxTurns = 10
	}
	useDesktop := false
	if binding, ok := a.runtimeBindingForThread(conversationID, threadID); ok && binding.Runtime == CodexRuntimeDesktop {
		if a.desktopRuntime == nil {
			return nil, ErrCodexRuntimeUnavailable
		}
		useDesktop = true
	} else if a.codexRuntimeModeSnapshot() == CodexRuntimeDesktop && a.desktopRuntime != nil {
		useDesktop = true
	}
	if useDesktop {
		state, err := a.desktopRuntime.threadState(threadID)
		if err != nil {
			return nil, err
		}
		return limitCodexRecentMessages(state.RecentMessages, maxTurns), nil
	}
	if err := a.ensureStarted(ctx); err != nil {
		return nil, err
	}
	turnsDesc, err := a.readCodexRecentTurns(ctx, threadID, maxTurns, "notLoaded")
	if err != nil {
		if isCodexThreadPendingFirstTurn(err) {
			return []CodexThreadMessage{}, nil
		}
		return nil, err
	}
	if len(turnsDesc) == 0 {
		return []CodexThreadMessage{}, nil
	}
	loadedDesc := make([]codexTurnSnapshot, 0, len(turnsDesc))
	for _, turn := range turnsDesc {
		items, _, itemsErr := a.readCodexAppServerTurnItems(ctx, threadID, turn.ID)
		if itemsErr != nil {
			if !errors.Is(itemsErr, errCodexThreadItemsListUnsupported) {
				return nil, itemsErr
			}
			// Codex 0.147.0 不支持按 turn 拉 items，一次性读取带正文的最近多轮。
			fullTurns, fullErr := a.readCodexRecentTurns(ctx, threadID, maxTurns, "full")
			if fullErr != nil {
				if isCodexThreadPendingFirstTurn(fullErr) {
					return []CodexThreadMessage{}, nil
				}
				return nil, fullErr
			}
			loadedDesc = fullTurns
			break
		}
		loaded := turn
		loaded.Items = items
		loadedDesc = append(loadedDesc, loaded)
		if codexRecentTurnsReachedBudget(loadedDesc) {
			break
		}
	}
	ordered := make([]codexTurnSnapshot, len(loadedDesc))
	for index := range loadedDesc {
		ordered[len(loadedDesc)-1-index] = loadedDesc[index]
	}
	return recentCodexMessages(ordered), nil
}

func (a *ACPAgent) readCodexRecentTurns(
	ctx context.Context,
	threadID string,
	maxTurns int,
	itemsView string,
) ([]codexTurnSnapshot, error) {
	params := map[string]interface{}{
		"threadId": strings.TrimSpace(threadID), "limit": maxTurns,
		"sortDirection": "desc", "itemsView": itemsView,
	}
	result, err := a.rpc(ctx, "thread/turns/list", params)
	if err != nil {
		return nil, err
	}
	var page codexThreadTurnsListResponse
	if err := json.Unmarshal(result, &page); err != nil {
		return nil, fmt.Errorf("parse thread/turns/list result: %w", err)
	}
	return page.Data, nil
}

// limitCodexRecentMessages 安全复制 Desktop 历史，并按最近 maxTurns 轮与统一预算裁剪。
func limitCodexRecentMessages(messages []CodexThreadMessage, maxTurns int) []CodexThreadMessage {
	if len(messages) == 0 {
		return nil
	}
	allowedTurns := make(map[string]bool)
	remaining := maxTurns
	for index := len(messages) - 1; index >= 0 && remaining > 0; index -= 1 {
		turnID := strings.TrimSpace(messages[index].TurnID)
		if turnID == "" || allowedTurns[turnID] {
			continue
		}
		allowedTurns[turnID] = true
		remaining--
	}
	result := make([]CodexThreadMessage, 0, len(messages))
	for _, message := range messages {
		turnID := strings.TrimSpace(message.TurnID)
		if len(allowedTurns) > 0 && turnID != "" && !allowedTurns[turnID] {
			continue
		}
		result = appendCodexRecentMessage(result, CodexThreadMessage{
			ID: strings.TrimSpace(message.ID), Role: strings.TrimSpace(message.Role),
			Text: strings.TrimSpace(message.Text), TurnID: turnID,
		})
	}
	return result
}

func codexRecentTurnsReachedBudget(turnsDesc []codexTurnSnapshot) bool {
	count := 0
	totalBytes := 0
	for _, turn := range turnsDesc {
		for _, item := range turn.Items {
			switch strings.ToLower(strings.TrimSpace(item.Type)) {
			case "usermessage":
				text := strings.TrimSpace(codexItemText(item))
				if text != "" {
					count++
					totalBytes += len(text)
				}
			case "agentmessage":
				phase := strings.ToLower(strings.TrimSpace(item.Phase))
				if phase != "" && phase != "final_answer" {
					continue
				}
				text := strings.TrimSpace(codexItemText(item))
				if text != "" {
					count++
					totalBytes += len(text)
				}
			}
		}
		if count >= maxCodexRecentMessages || totalBytes >= maxCodexRecentBytes {
			return true
		}
	}
	return false
}

func (a *ACPAgent) readCodexAppServerThreadStateResult(ctx context.Context, threadID string) (CodexThreadState, bool, error) {
	thread, pendingFirstTurn, _, err := a.readCodexAppServerThreadMetadata(ctx, threadID)
	if err != nil || pendingFirstTurn {
		return codexThreadStateFromSnapshot(thread), pendingFirstTurn, err
	}
	state := codexThreadStateFromSnapshot(thread)
	if codexThreadStatusDoesNotExposeTurns(state.ThreadStatus) {
		return state, false, nil
	}
	turn, found, _, err := a.readCodexAppServerTargetTurn(ctx, threadID, "", false)
	if err != nil {
		return CodexThreadState{}, false, err
	}
	if found {
		thread.Turns = []codexTurnSnapshot{turn}
	}
	state = codexThreadStateFromSnapshot(thread)
	if found && strings.EqualFold(turn.Status, "inProgress") {
		state.Active = true
		state.ActiveTurnID = strings.TrimSpace(turn.ID)
	}
	return state, false, nil
}

func codexThreadStatusDoesNotExposeTurns(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "systemerror":
		return true
	default:
		return false
	}
}

// readCodexAppServerThreadSnapshotResult 先读取轻量 thread 元数据，再只为目标
// turn 分页加载 items，避免把整个 rollout 历史放进一条 ACP 响应。
func (a *ACPAgent) readCodexAppServerThreadSnapshotResult(ctx context.Context, threadID string, targetTurnID string) (CodexThreadState, codexThreadSnapshot, bool, uint64, error) {
	return a.readCodexAppServerThreadSnapshotResultWithItems(ctx, threadID, targetTurnID, true)
}

func (a *ACPAgent) readCodexAppServerThreadSnapshotResultWithItems(
	ctx context.Context,
	threadID string,
	targetTurnID string,
	loadItems bool,
) (CodexThreadState, codexThreadSnapshot, bool, uint64, error) {
	thread, pendingFirstTurn, sequence, err := a.readCodexAppServerThreadMetadata(ctx, threadID)
	if err != nil || pendingFirstTurn {
		return codexThreadStateFromSnapshot(thread), thread, pendingFirstTurn, sequence, err
	}
	state := codexThreadStateFromSnapshot(thread)
	if codexThreadStatusDoesNotExposeTurns(state.ThreadStatus) && strings.TrimSpace(targetTurnID) == "" {
		return state, thread, false, sequence, nil
	}
	turn, found, turnSequence, err := a.readCodexAppServerTargetTurn(ctx, threadID, targetTurnID, loadItems)
	if turnSequence > sequence {
		sequence = turnSequence
	}
	if err != nil {
		return CodexThreadState{}, codexThreadSnapshot{}, false, sequence, err
	}
	if found {
		thread.Turns = []codexTurnSnapshot{turn}
	}
	state = codexThreadStateFromSnapshot(thread)
	state.LastTurnBodyLoaded = loadItems
	if found {
		state.Active = turn.Status == "inProgress"
		if state.Active {
			state.ActiveTurnID = strings.TrimSpace(turn.ID)
		}
		state.WaitingOnApproval = state.Active && codexStatusHasFlag(thread.Status.ActiveFlags, "waitingOnApproval")
		state.WaitingOnUserInput = state.Active && codexStatusHasFlag(thread.Status.ActiveFlags, "waitingOnUserInput")
	}
	return state, thread, false, sequence, nil
}

func (a *ACPAgent) readCodexAppServerThreadMetadata(ctx context.Context, threadID string) (codexThreadSnapshot, bool, uint64, error) {
	threadID = strings.TrimSpace(threadID)
	// 绑定校验和后台观察也会在断线后先读 thread，不能只靠普通输入恢复连接。
	if err := a.ensureStarted(ctx); err != nil {
		return codexThreadSnapshot{}, false, 0, err
	}
	result, sequence, err := a.rpcWithSequence(ctx, "thread/read", map[string]interface{}{
		"threadId": threadID, "includeTurns": false,
	})
	if err != nil {
		if isCodexThreadPendingFirstTurn(err) {
			return codexThreadSnapshot{ID: threadID}, true, sequence, nil
		}
		return codexThreadSnapshot{}, false, sequence, err
	}
	var response codexThreadReadResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return codexThreadSnapshot{}, false, sequence, fmt.Errorf("parse thread/read result: %w", err)
	}
	if strings.TrimSpace(response.Thread.ID) == "" {
		return codexThreadSnapshot{}, false, sequence, fmt.Errorf("thread/read returned empty thread id")
	}
	return response.Thread, false, sequence, nil
}

func (a *ACPAgent) readCodexAppServerTargetTurn(ctx context.Context, threadID string, targetTurnID string, loadItems bool) (codexTurnSnapshot, bool, uint64, error) {
	turn, found, pageCursor, sequence, err := a.readCodexAppServerTargetTurnView(ctx, threadID, targetTurnID, "notLoaded", "")
	if err != nil || !found || !loadItems {
		return turn, found, sequence, err
	}
	items, itemsSequence, itemsErr := a.readCodexAppServerTurnItems(ctx, threadID, turn.ID)
	if itemsSequence > sequence {
		sequence = itemsSequence
	}
	if itemsErr == nil {
		turn.Items = items
		return turn, true, sequence, nil
	}
	if !errors.Is(itemsErr, errCodexThreadItemsListUnsupported) {
		return codexThreadSnapshotTurnError(itemsErr, sequence)
	}

	// Codex 0.147.0 supports the full turn view but not the newer paginated
	// thread/items/list method. Re-read the requested turn page so the fallback
	// remains bounded and preserves the existing target-turn checks. When the
	// first lookup selected the latest turn, pin that ID before the second read;
	// otherwise a newly-created turn could be mistaken for the original page.
	fullTargetTurnID := strings.TrimSpace(targetTurnID)
	if fullTargetTurnID == "" {
		fullTargetTurnID = strings.TrimSpace(turn.ID)
	}
	if fullTargetTurnID == "" {
		return codexThreadSnapshotTurnError(
			fmt.Errorf("%w: metadata page returned an empty turn id", ErrCodexControlChanged),
			sequence,
		)
	}
	fullTurn, fullFound, _, fullSequence, fullErr := a.readCodexAppServerTargetTurnView(ctx, threadID, fullTargetTurnID, "full", pageCursor)
	if fullSequence > sequence {
		sequence = fullSequence
	}
	if fullErr != nil {
		return codexThreadSnapshotTurnError(fullErr, sequence)
	}
	if !fullFound {
		return codexThreadSnapshotTurnError(
			fmt.Errorf("%w: target turn %s not found in full turn view", ErrCodexControlChanged, fullTargetTurnID),
			sequence,
		)
	}
	return fullTurn, true, sequence, nil
}

func codexThreadSnapshotTurnError(err error, sequence uint64) (codexTurnSnapshot, bool, uint64, error) {
	return codexTurnSnapshot{}, false, sequence, err
}

func (a *ACPAgent) readCodexAppServerTargetTurnView(ctx context.Context, threadID string, targetTurnID string, itemsView string, cursor string) (codexTurnSnapshot, bool, string, uint64, error) {
	threadID = strings.TrimSpace(threadID)
	targetTurnID = strings.TrimSpace(targetTurnID)
	cursor = strings.TrimSpace(cursor)
	seenCursors := make(map[string]bool)
	if cursor != "" {
		seenCursors[cursor] = true
	}
	var sequence uint64
	for {
		params := map[string]interface{}{
			"threadId": threadID, "limit": codexThreadTurnsPageSize,
			"sortDirection": "desc", "itemsView": itemsView,
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, pageSequence, err := a.rpcWithSequence(ctx, "thread/turns/list", params)
		if pageSequence > sequence {
			sequence = pageSequence
		}
		if err != nil {
			if isCodexThreadPendingFirstTurn(err) {
				return codexTurnSnapshot{}, false, "", sequence, nil
			}
			return codexTurnSnapshot{}, false, "", sequence, fmt.Errorf("list Codex thread turns: %w", err)
		}
		var page codexThreadTurnsListResponse
		if err := json.Unmarshal(result, &page); err != nil {
			return codexTurnSnapshot{}, false, "", sequence, fmt.Errorf("parse thread/turns/list result: %w", err)
		}
		for _, turn := range page.Data {
			if targetTurnID == "" || strings.TrimSpace(turn.ID) == targetTurnID {
				return turn, true, cursor, sequence, nil
			}
		}
		nextCursor := strings.TrimSpace(page.NextCursor)
		if targetTurnID == "" || nextCursor == "" {
			break
		}
		if seenCursors[nextCursor] {
			return codexTurnSnapshot{}, false, "", sequence, fmt.Errorf("thread/turns/list returned repeated cursor")
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	if targetTurnID != "" {
		return codexTurnSnapshot{}, false, "", sequence, fmt.Errorf("%w: target turn %s not found", ErrCodexControlChanged, targetTurnID)
	}
	return codexTurnSnapshot{}, false, "", sequence, nil
}

func (a *ACPAgent) readCodexAppServerTurnItems(ctx context.Context, threadID string, turnID string) ([]codexThreadItem, uint64, error) {
	cursor := ""
	seenCursors := make(map[string]bool)
	items := make([]codexThreadItem, 0)
	var sequence uint64
	for {
		params := map[string]interface{}{
			"threadId": strings.TrimSpace(threadID), "turnId": strings.TrimSpace(turnID),
			"limit": codexThreadItemsPageSize, "sortDirection": "asc",
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, pageSequence, err := a.rpcWithSequence(ctx, "thread/items/list", params)
		if pageSequence > sequence {
			sequence = pageSequence
		}
		if err != nil {
			if isCodexThreadItemsListUnsupported(err) {
				return nil, sequence, fmt.Errorf("%w: %v", errCodexThreadItemsListUnsupported, err)
			}
			return nil, sequence, fmt.Errorf("list Codex turn items: %w", err)
		}
		var page codexThreadItemsListResponse
		if err := json.Unmarshal(result, &page); err != nil {
			return nil, sequence, fmt.Errorf("parse thread/items/list result: %w", err)
		}
		for _, entry := range page.Data {
			if strings.TrimSpace(entry.TurnID) != strings.TrimSpace(turnID) {
				return nil, sequence, fmt.Errorf("thread/items/list returned item for different turn")
			}
			items = append(items, entry.Item)
		}
		nextCursor := strings.TrimSpace(page.NextCursor)
		if nextCursor == "" {
			return items, sequence, nil
		}
		if seenCursors[nextCursor] {
			return nil, sequence, fmt.Errorf("thread/items/list returned repeated cursor")
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
}

func isCodexThreadItemsListUnsupported(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errCodexThreadItemsListUnsupported) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "thread/items/list") && strings.Contains(message, "not supported")
}
