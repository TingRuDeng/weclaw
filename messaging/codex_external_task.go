package messaging

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/platform"
)

type externalCodexTaskOptions struct {
	ctx                    context.Context
	actorUserID            string
	routeUserID            string
	routeIsGroup           bool
	agentName              string
	agent                  agent.Agent
	conversationID         string
	bindingKey             string
	threadID               string
	workspaceRoot          string
	platform               platform.PlatformName
	accountID              string
	progressCfg            config.ProgressConfig
	reply                  platform.Replier
	terminalDeliveryKey    string
	runtimeGeneration      uint64
	followerAttach         *codexFollowerSnapshot
	allowedAttachmentRoots []string
	// runtimeInactiveAuthoritative 仅用于同一绑定事务内的 active→terminal 二次确认。
	runtimeInactiveAuthoritative bool
}

type externalCodexTaskState struct {
	agent.CodexThreadState
	Progress       string
	ProgressEvents []agent.ProgressEvent
	Controllable   bool
}

type externalCodexTaskWatch func(
	context.Context,
	func(agent.CodexThreadObserverReady) error,
	func(agent.ProgressEvent),
) (string, error)

type resolvedExternalCodexTask struct {
	state             externalCodexTaskState
	watch             externalCodexTaskWatch
	active            bool
	confirmedInactive bool
	err               error
}

// externalTaskReservationUsesProgressCard 判断活动任务是否由独立原生任务卡承载。
// 复用任务优先读取其启动时的进度会话，避免配置变更后误判展示位置。
func (h *Handler) externalTaskReservationUsesProgressCard(reservation externalCodexTaskReservation, fallback externalCodexTaskOptions) bool {
	if progress, _, ok := reservation.task.progressReanchorSnapshot(); ok {
		return progress.usesNativeProgressCard()
	}
	opts := reservation.runtime.opts
	if opts.reply == nil {
		opts = fallback
	}
	if opts.reply == nil || !opts.reply.Capabilities().Streaming {
		return false
	}
	cfg := opts.progressCfg
	if cfg.Mode == "" {
		cfg = h.resolveProgressConfigForAccount(opts.platform, opts.accountID, opts.agentName)
	}
	return progressModeAllowsProgress(cfg.Mode)
}

// startExternalCodexTaskIfActive 在切换会话后登记可持续回推的外部任务。
func (h *Handler) startExternalCodexTaskIfActive(opts externalCodexTaskOptions) (externalCodexTaskState, bool, error) {
	prepared, err := h.prepareExternalCodexTask(opts)
	if err != nil || !prepared.active {
		return prepared.state, false, err
	}
	claim, hasClaim := h.codexFollowerTurnClaim(
		opts.bindingKey, opts.conversationID, opts.threadID, prepared.state.ActiveTurnID,
	)
	if hasClaim {
		opts.terminalDeliveryKey = claim.deliveryKey
	}
	reservation, err := h.reserveExternalCodexTask(opts, prepared)
	if err != nil {
		return prepared.state, false, err
	}
	if hasClaim {
		reservation.task.setTerminalDeliveryKey(claim.deliveryKey)
		reservation.task.setTerminalDeliveryGuard(terminalDeliveryGuardFromFollower(claim.snapshot))
		if err := h.ensureCodexSessions().commitFollowerTurnPending(claim.snapshot, prepared.state.ActiveTurnID); err != nil {
			h.cancelExternalCodexTaskReservation(reservation)
			return prepared.state, false, err
		}
	}
	if !h.activateExternalCodexTaskReservation(reservation) {
		return prepared.state, false, errExternalCodexTaskReservationConflict
	}
	return prepared.state, true, nil
}

// resolveExternalCodexTask 优先使用可控制的 runtime，活动 rollout 作为跨进程补充证据。
func (h *Handler) resolveExternalCodexTask(opts externalCodexTaskOptions) resolvedExternalCodexTask {
	runtime := resolveExternalCodexRuntime(opts)
	if runtime.active && runtime.state.ActiveTurnID != "" ||
		opts.runtimeInactiveAuthoritative && runtime.confirmedInactive {
		return runtime
	}
	rollout := h.resolveExternalCodexRollout(opts.threadID)
	if rollout.err != nil || rollout.active {
		return rollout
	}
	if runtime.active || runtime.err != nil || runtime.confirmedInactive {
		return runtime
	}
	return rollout
}

// resolveExternalCodexRuntime 二次读取可控制 runtime，并显式记录 inactive 证据。
func resolveExternalCodexRuntime(opts externalCodexTaskOptions) resolvedExternalCodexTask {
	runtimeAg, ok := opts.agent.(agent.CodexThreadRuntimeAgent)
	if !ok {
		return resolvedExternalCodexTask{}
	}
	state, progressEvents, err := readExternalCodexRuntimeSnapshot(opts, runtimeAg)
	resolved := resolvedExternalCodexTask{
		state: externalCodexTaskState{
			CodexThreadState: state, ProgressEvents: progressEvents, Controllable: true,
		},
		err: err,
	}
	if err != nil {
		return resolved
	}
	if !state.Active {
		// 当前 Host 未加载会话不能证明另一个 App 执行端已经结束任务。
		resolved.confirmedInactive = !strings.EqualFold(state.ThreadStatus, "notLoaded")
		return resolved
	}
	resolved.active = true
	if state.ActiveTurnID != "" {
		if ready, ok := opts.agent.(agent.CodexReadyExpectedStructuredThreadRuntimeAgent); ok {
			resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
				return ready.WatchCodexThreadEventsForTurnReady(
					ctx, opts.conversationID, opts.threadID, state.ActiveTurnID, onReady, onProgress,
				)
			}
		} else if structured, ok := opts.agent.(agent.CodexExpectedStructuredThreadRuntimeAgent); ok {
			resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
				if err := notifyLegacyCodexObserverReady(onReady, opts, state.ActiveTurnID); err != nil {
					return "", err
				}
				return structured.WatchCodexThreadEventsForTurn(ctx, opts.conversationID, opts.threadID, state.ActiveTurnID, onProgress)
			}
		} else if structured, ok := opts.agent.(agent.CodexStructuredThreadRuntimeAgent); ok {
			resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
				if err := notifyLegacyCodexObserverReady(onReady, opts, state.ActiveTurnID); err != nil {
					return "", err
				}
				return structured.WatchCodexThreadEvents(ctx, opts.conversationID, opts.threadID, onProgress)
			}
		} else if expected, ok := opts.agent.(agent.CodexExpectedThreadRuntimeAgent); ok {
			resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
				if err := notifyLegacyCodexObserverReady(onReady, opts, state.ActiveTurnID); err != nil {
					return "", err
				}
				return expected.WatchCodexThreadForTurn(ctx, opts.conversationID, opts.threadID, state.ActiveTurnID, textProgressCallback(onProgress))
			}
		} else {
			resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
				if err := notifyLegacyCodexObserverReady(onReady, opts, state.ActiveTurnID); err != nil {
					return "", err
				}
				return runtimeAg.WatchCodexThread(ctx, opts.conversationID, opts.threadID, textProgressCallback(onProgress))
			}
		}
	}
	return resolved
}

func notifyLegacyCodexObserverReady(
	onReady func(agent.CodexThreadObserverReady) error,
	opts externalCodexTaskOptions,
	turnID string,
) error {
	if onReady == nil {
		return nil
	}
	return onReady(agent.CodexThreadObserverReady{
		ThreadID: strings.TrimSpace(opts.threadID), TurnID: strings.TrimSpace(turnID),
		RuntimeGeneration: opts.runtimeGeneration,
	})
}

func readExternalCodexRuntimeSnapshot(opts externalCodexTaskOptions, runtimeAg agent.CodexThreadRuntimeAgent) (agent.CodexThreadState, []agent.ProgressEvent, error) {
	if snapshotAgent, ok := opts.agent.(agent.CodexThreadProgressSnapshotAgent); ok {
		return snapshotAgent.ReadCodexThreadProgressSnapshot(opts.ctx, opts.conversationID, opts.threadID)
	}
	state, err := runtimeAg.ReadCodexThreadState(opts.ctx, opts.conversationID, opts.threadID)
	return state, nil, err
}

// resolveExternalCodexRollout 读取共享 rollout，并只把真实文件中的终态当 inactive 证据。
func (h *Handler) resolveExternalCodexRollout(threadID string) resolvedExternalCodexTask {
	rollout, found, err := h.readLocalCodexRolloutTaskState(threadID)
	resolved := resolvedExternalCodexTask{err: err}
	if err != nil || !found {
		return resolved
	}
	if !rollout.Active {
		resolved.confirmedInactive = true
		return resolved
	}
	resolved.active = true
	resolved.state = externalCodexTaskState{
		CodexThreadState: agent.CodexThreadState{
			ThreadID: threadID, Active: true, ActiveTurnID: rollout.TurnID,
			Preview: firstNonBlank(rollout.Preview, "共享 Codex 任务"),
		},
		Progress: rollout.Progress,
	}
	resolved.watch = func(ctx context.Context, onReady func(agent.CodexThreadObserverReady) error, onProgress func(agent.ProgressEvent)) (string, error) {
		if onReady != nil {
			if err := onReady(agent.CodexThreadObserverReady{ThreadID: threadID, TurnID: rollout.TurnID}); err != nil {
				return "", err
			}
		}
		return watchCodexRolloutTask(ctx, rollout, textProgressCallback(onProgress))
	}
	return resolved
}

// renderExternalCodexActiveNotice 展示当前任务、最新进展和真实可用的控制方式。
func renderExternalCodexActiveNotice(state externalCodexTaskState) []string {
	lines := []string{"共享 Codex 任务正在进行。"}
	if state.Preview != "" {
		lines = append(lines, "任务: "+previewPendingCodexMessage(state.Preview))
	}
	if state.Progress != "" {
		lines = append(lines, "当前进展: "+previewPendingCodexMessage(state.Progress))
	}
	if state.Controllable {
		lines = append(lines, "新消息会直接发送到当前任务；回复 /stop 会同时停止本地 Codex 和当前消息窗口中的共享任务。")
	} else {
		lines = append(lines, "当前仅同步进度；运行通道恢复前不会接收或排队新输入。任务完成后结果会自动返回当前会话。")
	}
	return lines
}

func externalCodexTaskOwner(state externalCodexTaskState) (agent.CodexRuntimeHolder, uint64) {
	if state.Controllable {
		return agent.CodexRuntimeWeClaw, 0
	}
	return agent.CodexRuntimeUnknown, 0
}

type externalCodexTaskRuntime struct {
	opts    externalCodexTaskOptions
	state   externalCodexTaskState
	watch   externalCodexTaskWatch
	task    *activeAgentTask
	ctx     context.Context
	control *externalCodexTaskReservationControl
}

func (h *Handler) runExternalCodexTaskWatcher(runtime externalCodexTaskRuntime) {
	progressCfg := runtime.opts.progressCfg
	if progressCfg.Mode == "" {
		progressCfg = h.resolveProgressConfigForAccount(runtime.opts.platform, runtime.opts.accountID, runtime.opts.agentName)
	}
	runtime.task.setProgressTimelineLimit(progressCfg.EffectiveStreamTimelineLimit())
	taskText := firstNonBlank(runtime.state.Preview, "共享 Codex 任务")
	guard := h.codexFollowerDeliveryGuardForTask(runtime.task)
	initialSnapshot, _ := runtime.task.progressCardSnapshot()
	onProgress, finishProgress, progressSession := h.startProgressSessionForWorkspaceAgentWithGuardAndSnapshot(
		runtime.ctx, runtime.opts.reply, "", runtime.opts.agentName, runtime.opts.workspaceRoot, taskText, progressCfg,
		guard, initialSnapshot,
	)
	runtime.task.attachProgressSession(progressSession)
	defer runtime.task.detachProgressSession(progressSession)
	if progressSession != nil {
		if err := progressSession.nativeProgressReadyError(); err != nil {
			runtime.control.setProgressError(err)
			trace := runtime.task.traceSnapshot()
			h.recordTraceStage(trace, "task.progress_sync_degraded", "degraded", err.Error())
			log.Printf("[codex-follower] 进度同步已降级，继续等待共享任务终态 thread=%q turn=%q: %v",
				runtime.opts.threadID, runtime.state.ActiveTurnID, err)
		}
	}
	runtime.task.mu.Lock()
	runtime.task.trace = traceWithReply(runtime.task.trace, runtime.opts.reply)
	runtime.task.mu.Unlock()
	trace := runtime.task.traceSnapshot()
	recordProgress := func(event agent.ProgressEvent) {
		update, recorded := runtime.task.recordProgressUpdate(time.Now(), event)
		if !recorded {
			return
		}
		if !runtime.task.shouldSendFinal() {
			return
		}
		h.recordProgressTrace(runtime.task.traceSnapshot(), event, update.latest)
		if progressSession != nil {
			progressSession.onTaskProgress(update)
			return
		}
		onProgress(update.latest)
	}
	if runtime.state.Progress != "" {
		recordProgress(agent.TextProgressEvent(runtime.state.Progress))
	}
	readyCallback := func(ready agent.CodexThreadObserverReady) error {
		err := h.commitExternalCodexObserverReady(runtime, ready)
		runtime.control.finishObserverReady(ready, true, err)
		return err
	}
	result := h.superviseExternalCodexWatch(runtime, readyCallback, recordProgress)
	if readyErr, complete := runtime.control.readyResult(); complete && readyErr != nil {
		_ = finishProgress("", false)
		h.finishActiveTask(runtime.opts.conversationID, runtime.task)
		return
	}
	if !result.Terminal && runtime.task.shouldPreserveRecoveryOnDrain() {
		h.recordTraceStage(trace, "task.observer_preserved", "detached", "observer stopped for service restart; shared turn continues")
		if progressSession != nil {
			progressSession.stopBackground()
		}
		h.finishActiveTask(runtime.opts.conversationID, runtime.task)
		return
	}
	if !result.Terminal && runtime.task.isStopping() {
		result.Terminal = true
		result.Failed = true
		if result.Err == nil {
			result.Err = context.Canceled
		}
	}
	if runtime.task.stoppedByRequest(result.Err) {
		result.Stopped = true
		result.Failed = false
		result.Final = ""
	}
	if !result.Terminal {
		h.recordTraceStage(trace, "task.observer_disconnected", "unknown", "observer ended without authoritative terminal")
		_ = finishProgress("", false)
		h.finishActiveTask(runtime.opts.conversationID, runtime.task)
		return
	}
	if !runtime.task.shouldSendFinal() {
		_ = finishProgress("", false)
		h.finishActiveTask(runtime.opts.conversationID, runtime.task)
		return
	}
	if result.ConfirmedTerminal {
		if reconcileErr := h.reconcileExternalCodexTerminal(runtime, result); reconcileErr != nil {
			log.Printf("[codex-runtime] 外部任务终态同步失败 thread=%q turn=%q: %v",
				runtime.opts.threadID, runtime.state.ActiveTurnID, reconcileErr)
			if errors.Is(reconcileErr, agent.ErrCodexRuntimeConflict) {
				result.Final = ""
				result.Err = reconcileErr
				result.Failed = true
				result.Stopped = false
			}
		}
	}
	runtime.task.closeProgress()
	if !h.claimActiveTaskTerminal(runtime.opts.conversationID, runtime.task) {
		_ = finishProgress("", false)
		h.finishActiveTask(runtime.opts.conversationID, runtime.task)
		return
	}
	reply := renderFinalSuccess("", result.Final)
	if result.Stopped {
		reply = renderFinalStopped("")
		h.recordTraceStage(trace, "task.stopped", "stopped", "shared Codex task stopped by user request")
	} else if result.Failed {
		reply = renderFinalFailure("", result.Err)
		summary := "shared Codex task failed"
		if result.Err != nil {
			summary = result.Err.Error()
		}
		h.recordTraceStage(trace, "task.failed", "failed", summary)
	} else {
		h.recordTraceStage(trace, "task.completed", "completed", "shared Codex task completed")
	}
	if runtime.task.shouldSendFinal() {
		h.finishAndSendProgressReply(progressReplyDelivery{
			delivery: replyDeliveryRequest{
				ctx: context.WithoutCancel(normalizeContext(runtime.ctx)), replyWriter: runtime.opts.reply,
				userID: runtime.opts.actorUserID, agentName: runtime.opts.agentName, reply: reply, trace: trace,
				deliveryGuard:          runtime.task.terminalDeliveryGuardSnapshot(),
				allowedAttachmentRoots: runtime.opts.allowedAttachmentRoots,
			},
			failed: result.Failed, stopped: result.Stopped,
			idempotencyKey: firstNonBlank(runtime.task.terminalDeliveryKeySnapshot(), runtime.opts.terminalDeliveryKey),
			finish:         finishProgress, progress: progressSession,
		})
	} else {
		if result.Stopped && progressSession != nil {
			_ = progressSession.stopWithTerminal("", false, true)
		} else {
			_ = finishProgress("", false)
		}
	}
	pending, hasPending := h.finishClaimedActiveTask(runtime.opts.conversationID, runtime.task)
	if hasPending {
		pending.run()
	}
}

func (h *Handler) commitExternalCodexObserverReady(
	runtime externalCodexTaskRuntime,
	ready agent.CodexThreadObserverReady,
) error {
	return h.commitCodexObserverReadyForAttach(
		runtime.opts.followerAttach,
		runtime.opts.threadID,
		runtime.state.ActiveTurnID,
		ready,
	)
}

func (h *Handler) commitCodexObserverReadyForAttach(
	expected *codexFollowerSnapshot,
	threadID string,
	turnID string,
	ready agent.CodexThreadObserverReady,
) error {
	if strings.TrimSpace(ready.ThreadID) != strings.TrimSpace(threadID) ||
		strings.TrimSpace(ready.TurnID) != strings.TrimSpace(turnID) {
		return errCodexRemoteSelectionChanged
	}
	if expected == nil {
		return nil
	}
	if ready.RuntimeGeneration != expected.RuntimeGeneration {
		return errCodexRemoteSelectionChanged
	}
	return h.ensureCodexSessions().commitFollowerAttachReady(
		*expected, ready.TurnID, ready.RuntimeGeneration,
	)
}

func (t *activeAgentTask) shouldPreserveRecoveryOnDrain() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.preserveRecoveryOnDrain
}

// reconcileExternalCodexTerminal 在消息层释放观察任务前，先收敛同一 turn 的运行态。
func (h *Handler) reconcileExternalCodexTerminal(runtime externalCodexTaskRuntime, result codexExternalWatchResult) error {
	turnID := strings.TrimSpace(runtime.state.ActiveTurnID)
	if !runtime.state.Controllable || turnID == "" {
		return nil
	}
	liveAgent, ok := runtime.opts.agent.(agent.CodexLiveRuntimeAgent)
	if !ok {
		return agent.ErrCodexRuntimeUnavailable
	}
	state := runtime.state.CodexThreadState
	state.Active = false
	state.ActiveTurnID = ""
	state.LastTurnID = turnID
	state.LastTurnStatus = "completed"
	state.WaitingOnApproval = false
	state.WaitingOnUserInput = false
	if result.Stopped {
		state.LastTurnStatus = "interrupted"
	} else if result.Failed {
		state.LastTurnStatus = "failed"
	}
	if strings.TrimSpace(result.Final) != "" {
		state.LastAgentMessageText = result.Final
	}

	controlCtx, cancel := h.codexThreadControlContext(context.WithoutCancel(normalizeContext(runtime.ctx)))
	defer cancel()
	unlock, err := h.lockCodexThreadControlContext(controlCtx, runtime.opts.threadID)
	if err != nil {
		return err
	}
	defer unlock()
	request := agent.CodexRuntimeRequest{
		Ref: agent.CodexThreadRef{
			ConversationID: runtime.opts.conversationID,
			ThreadID:       runtime.opts.threadID,
		},
	}
	_, err = liveAgent.ReconcileCodexObservedTurn(controlCtx, request, state)
	return err
}
