package messaging

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/google/uuid"
)

// startCodexAgentTask 先登记 active task 再后台执行，保证 /guide 和 /cancel 可及时进入 Handler。
func (h *Handler) startCodexAgentTask(opts codexAgentTaskOptions) {
	h.startCodexAgentTaskAttempt(opts, false)
}

// startCodexAgentTaskAttempt 执行一次完整启动；retried 表示旧任务退出后只重跑一次准入。
func (h *Handler) startCodexAgentTaskAttempt(opts codexAgentTaskOptions, retried bool) {
	opts.input = normalizeAgentInput(opts.input, opts.message)
	if strings.TrimSpace(opts.routeUserID) == "" {
		opts.routeUserID = opts.userID
	}
	// 本次调用持有一个图片租约引用；只有成功交给运行任务、新 pending 或递归重试时才取消 defer 释放。
	opts.retainImageLease()
	leaseHandedOff := false
	defer func() {
		if !leaseHandedOff {
			opts.releaseImageLease()
		}
	}()
	bindingKey := codexBindingKey(opts.routeUserID, opts.agentName)
	unlockRegistry := h.lockWorkspaceRegistryControl()
	defer func() { unlockRegistry() }()
	unlockBinding := h.lockAgentExecution(codexBindingExecutionKey(bindingKey))
	defer func() { unlockBinding() }()
	// 后台任务保留消息上下文值，但不能随平台请求返回而被取消。
	opts.ctx = context.WithoutCancel(opts.ctx)
	agentCtx, cancelTaskTimeout := contextWithTaskTimeout(opts.ctx, opts.progressCfg)
	interactionLease := &agentInteractionLease{}
	_, liveCodexLifecycle := opts.agent.(agent.CodexLiveRuntimeAgent)
	var detachCodexObserver func()
	if liveCodexLifecycle {
		agentCtx, detachCodexObserver = agent.ContextWithCodexObserverDetach(agentCtx)
	}
	agentCtx = h.withAgentInteractions(agentCtx, agentInteractionContextOptions{
		actorUserID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
		agentName: opts.agentName, reply: opts.reply, lease: interactionLease,
	})
	route := opts.route
	if route.conversationID == "" {
		route = h.codexConversationRouteForSession(opts.userID, opts.routeUserID, opts.agentName, opts.agent)
	}
	if _, err := h.validateCodexConversationBinding(route, opts.agent); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		cancelTaskTimeout()
		return
	}
	controlCtx, cancelControl := h.codexThreadControlContext(agentCtx)
	defer cancelControl()
	unlockControl, err := h.lockCodexThreadControlContext(controlCtx, route.threadID)
	if err != nil {
		cancelTaskTimeout()
		sendPlatformText(opts.ctx, opts.reply, opts.userID, "当前 Codex 会话控制繁忙，请稍后重试。")
		return
	}
	defer func() { unlockControl() }()
	releaseStartLocks := func() {
		unlockControl()
		unlockControl = func() {}
		unlockBinding()
		unlockBinding = func() {}
		unlockRegistry()
		unlockRegistry = func() {}
	}
	noActiveTurn := codexPreflightWaitOutsideLocks
	if retried {
		noActiveTurn = codexPreflightDoNotWait
	}
	handled, waitForOldTask := h.preflightCodexTaskStart(codexTaskPreflightOptions{
		ctx: controlCtx, taskOpts: opts, route: route, cancel: cancelTaskTimeout,
		noActiveTurn: noActiveTurn,
	})
	if handled {
		return
	}
	if waitForOldTask != nil {
		// ErrCodexNoActiveTurn 只表示旧任务终态尚未落盘；必须在锁外等待，
		// 之后重新读取最新 route/thread 再走一次准入，避免重复提交或沿用旧 thread。
		releaseStartLocks()
		select {
		case <-waitForOldTask:
			cancelControl()
			cancelTaskTimeout()
			retryOpts := opts
			retryOpts.route = h.codexConversationRouteForSession(opts.userID, opts.routeUserID, opts.agentName, opts.agent)
			leaseHandedOff = true
			h.startCodexAgentTaskAttempt(retryOpts, true)
			return
		case <-agentCtx.Done():
			cancelTaskTimeout()
			sendPlatformText(opts.ctx, opts.reply, opts.userID,
				"Codex Host 已空闲，但本地上一任务的终态同步尚未完成；输入未发送且不会排队，请重新发送。")
			return
		}
	}
	executionKey := route.conversationID
	runtimeOwner, ownerRevision := codexTaskOwnerSnapshot(opts.agent)
	writerRoute := codexTaskWriterRoute(opts.platform, opts.accountID, opts.reply)
	opts.route = route
	admission := h.beginOrQueueActiveTask(agentCtx, executionKey, activeTaskMeta{
		owner:        opts.userID,
		routeUserID:  opts.routeUserID,
		agentName:    opts.agentName,
		message:      opts.message,
		runtimeOwner: runtimeOwner, ownerRevision: ownerRevision,
		writerPlatform: opts.platform, writerAccountID: opts.accountID, writerDeliveryRoute: writerRoute,
		codexThreadID: route.threadID, inProcessCodexLifecycle: liveCodexLifecycle,
		interactionLease: interactionLease, detachCodexObserver: detachCodexObserver,
		trace: opts.trace.WithConversation(route.conversationID).WithThreadTurn(route.threadID, ""),
	}, h.pendingCodexTask(opts))
	if admission.status != activeTaskStarted {
		if admission.status == activeTaskQueued {
			leaseHandedOff = true
		}
		h.recordTaskAdmissionTrace(opts.trace, admission.status)
		cancelTaskTimeout()
		h.replyAgentTaskAdmission(agentTaskAdmissionNotice{
			ctx: opts.ctx, platformName: opts.platform, accountID: opts.accountID,
			reply: opts.reply, userID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
			agentName: opts.agentName, executionKey: executionKey, task: admission.task, guideSupported: true,
		}, admission.status)
		return
	}
	leaseHandedOff = true
	task := admission.task
	taskCtx := admission.taskCtx

	go h.runCodexAgentTask(codexAgentTaskRuntime{
		opts:              opts,
		agentCtx:          taskCtx,
		cancelTaskTimeout: cancelTaskTimeout,
		executionKey:      executionKey,
		route:             route,
		task:              task,
	})
}

// pendingCodexTask 冻结第二条消息的 route 与回复上下文，供上一任务结束后续跑。
func (h *Handler) pendingCodexTask(opts codexAgentTaskOptions) pendingAgentTask {
	opts.ctx = context.WithoutCancel(opts.ctx)
	return pendingAgentTask{
		message:    opts.message,
		input:      cloneAgentMessageInput(opts.input),
		imageLease: opts.imageLease,
		codexRoute: opts.route,
		run: func() {
			opts.route = h.refreshReplacedCodexRoute(opts.route)
			h.startCodexAgentTask(opts)
		},
		release: opts.releaseImageLease,
	}
}

// refreshReplacedCodexRoute follows a first-turn replacement recorded in this
// frontend's binding. No global owner transition is involved.
func (h *Handler) refreshReplacedCodexRoute(route codexConversationRoute) codexConversationRoute {
	threadID, pending := h.ensureCodexSessions().getThread(route.bindingKey, route.workspaceRoot)
	threadID = strings.TrimSpace(threadID)
	if pending || threadID == "" || threadID == route.threadID {
		return route
	}
	route.threadID = threadID
	return route
}

// runCodexAgentTask 在后台完成 Codex 调用和最终回复发送。
func (h *Handler) runCodexAgentTask(runtime codexAgentTaskRuntime) {
	opts := runtime.opts
	unlock := h.lockAgentExecution(runtime.executionKey)
	lifecycle := h.startAgentTaskLifecycle(agentTaskLifecycleOptions{
		taskCtx: runtime.agentCtx, replyCtx: opts.ctx, reply: opts.reply,
		task: runtime.task, cancel: runtime.cancelTaskTimeout, executionKey: runtime.executionKey,
		userID: opts.userID, agentName: opts.agentName, workspaceRoot: runtime.route.workspaceRoot, message: opts.message,
		replyPrefix: opts.replyPrefix, progressConfig: opts.progressCfg, trace: runtime.task.traceSnapshot(),
	})
	defer h.completeAgentTaskLifecycle(lifecycle)
	defer opts.releaseImageLease()
	defer unlock()

	if err := h.prepareCodexConversation(runtime.agentCtx, runtime.route, opts.agent); err != nil {
		h.finishAgentTaskLifecycle(lifecycle, "", err)
		return
	}
	reply, err := h.executeCodexAgentTurn(runtime, lifecycle.recordProgress)
	if err == nil {
		h.recordCodexThreadForWorkspace(opts.routeUserID, opts.agentName, opts.agent, runtime.route.conversationID, runtime.route.workspaceRoot)
	}
	h.finishAgentTaskLifecycle(lifecycle, reply, err)
}

// executeCodexAgentTurn 在观察流中断时接续同一 rollout turn，不重复执行任务。
func (h *Handler) executeCodexAgentTurn(runtime codexAgentTaskRuntime, onProgress func(agent.ProgressEvent)) (string, error) {
	reply, err := h.runCodexAgentTurn(runtime, onProgress)
	var interrupted *agent.CodexTurnInterruptedError
	if !errors.As(err, &interrupted) {
		return reply, err
	}
	runtime.task.markCodexObservationInterrupted(interrupted.ThreadID, interrupted.TurnID)
	result := h.reconcileInterruptedCodexTurn(runtime.agentCtx, interrupted, onProgress)
	confirmInterruptedCodexTerminal(interrupted, result)
	if result.Terminal && !result.Failed {
		return result.Final, nil
	}
	if result.Err != nil {
		return "", result.Err
	}
	return "", interrupted
}

func confirmInterruptedCodexTerminal(interrupted *agent.CodexTurnInterruptedError, result codexExternalWatchResult) {
	if interrupted != nil && result.ConfirmedTerminal {
		interrupted.ConfirmTerminal()
	}
}

// runCodexAgentTurn 让新版 Codex 在 writer lease 内执行，旧 Agent 保持原调用路径。
func (h *Handler) runCodexAgentTurn(runtime codexAgentTaskRuntime, onProgress func(agent.ProgressEvent)) (string, error) {
	return h.runControlledCodexTurn(codexControlledTurnOptions{
		ctx: runtime.agentCtx, agent: runtime.opts.agent, route: runtime.route,
		message: runtime.opts.message, input: runtime.opts.input, onProgress: onProgress, task: runtime.task,
		messageKey: runtime.opts.messageKey,
		onSteered: func() {
			sendPlatformText(runtime.opts.ctx, runtime.opts.reply, runtime.opts.userID,
				"已作为补充输入加入当前任务。")
		},
	})
}

type codexControlledTurnOptions struct {
	ctx        context.Context
	agent      agent.Agent
	route      codexConversationRoute
	message    string
	input      agent.MessageInput
	onProgress func(agent.ProgressEvent)
	task       *activeAgentTask
	onSteered  func()
	messageKey string
}

// runControlledCodexTurn 是所有消息入口启动 Codex turn 的唯一业务层出口。
func (h *Handler) runControlledCodexTurn(opts codexControlledTurnOptions) (string, error) {
	opts.input = normalizeAgentInput(opts.input, opts.message)
	liveAgent, ok := opts.agent.(agent.CodexLiveRuntimeAgent)
	if !ok {
		return h.chatWithAgentInputWithProgressEvents(
			opts.ctx, opts.agent, opts.route.conversationID, opts.input, opts.onProgress,
		)
	}
	request := h.buildCodexRuntimeRequestForTurn(opts.route, opts.route.threadID)
	acceptTurn := func(thread agent.CodexThreadRef, turnID string, started bool) error {
		trace, traceErr := opts.task.setTraceThreadTurn(thread.ThreadID, turnID)
		stageSummary := "input steered to active Codex turn"
		if started {
			stageSummary = "Codex turn accepted"
		}
		h.recordTraceStage(trace, "turn.started", "running", stageSummary)
		if traceErr != nil {
			log.Printf("[terminal-outbox] 首次 turn trace 暂未持久化，将在 follower 恢复时重试: %v", traceErr)
		}
		if err := h.claimCodexFollowerTurnForTask(
			opts.route.bindingKey, opts.route.conversationID, thread.ThreadID, turnID, opts.task,
		); err != nil {
			h.recordCodexFollowerSyncFailure(opts.route.bindingKey, thread.ThreadID, err)
			log.Printf("[codex-task] 输入已接收，但 follower 同步降级 thread=%q: %v", thread.ThreadID, err)
		}
		if started && thread.ConversationID == opts.route.conversationID {
			h.ensureCodexSessions().clearPendingFirstTurn(
				opts.route.bindingKey, opts.route.workspaceRoot, thread.ThreadID,
			)
			if traceErr == nil {
				h.ensureCodexSessions().clearFirstTurnRecoveryJournal(
					opts.route.bindingKey, opts.route.workspaceRoot, thread.ThreadID,
					opts.route.threadID, opts.task.activeRecoveryReservationID(),
				)
			}
		}
		if !started && opts.onSteered != nil {
			opts.onSteered()
		}
		return nil
	}
	return liveAgent.RunCodexTurn(opts.ctx, agent.CodexTurnRequest{
		Runtime: request, Message: opts.input.Text, Images: opts.input.Images, OnProgressEvent: opts.onProgress,
		AttemptID: uuid.NewString(), MessageKey: opts.messageKey,
		OnInputAttempt: h.ensureCodexInputAttempts().record,
		OnThreadReplaced: func(previous agent.CodexThreadRef, current agent.CodexThreadRef) error {
			return h.commitCodexFirstTurnReplacement(opts, previous, current)
		},
		OnTurnStarted: func(thread agent.CodexThreadRef, turnID string) error {
			return acceptTurn(thread, turnID, true)
		},
		OnTurnSteered: func(thread agent.CodexThreadRef, turnID string) error {
			return acceptTurn(thread, turnID, false)
		},
	})
}

func (h *Handler) commitCodexFirstTurnReplacement(
	opts codexControlledTurnOptions,
	previous agent.CodexThreadRef,
	current agent.CodexThreadRef,
) error {
	if previous.ConversationID != opts.route.conversationID || current.ConversationID != opts.route.conversationID ||
		previous.ThreadID != opts.route.threadID {
		return fmt.Errorf("Codex 首次写入 thread 替换与当前路由不一致")
	}
	unlockBinding, err := h.lockCodexSessionBinding(
		opts.ctx, opts.route.bindingKey, "first-turn-replace",
	)
	if err != nil {
		return err
	}
	defer unlockBinding()
	unlock, err := h.lockCodexSessionThreads(codexSessionThreadLockRequest{
		ctx: opts.ctx, command: "first-turn-replace",
		threadIDs: []string{previous.ThreadID, current.ThreadID},
	})
	if err != nil {
		return err
	}
	defer unlock()
	recoveryReservationID := opts.task.activeRecoveryReservationID()
	if err := h.ensureCodexSessions().replaceRemoteFirstTurnThread(
		opts.route.bindingKey, opts.route.workspaceRoot, opts.route.conversationID,
		previous.ThreadID, current.ThreadID, recoveryReservationID,
	); err != nil {
		return err
	}
	if opts.task != nil {
		if traceErr := opts.task.replaceCodexThread(previous.ThreadID, current.ThreadID); traceErr != nil {
			log.Printf("[terminal-outbox] 首次 thread 替换 trace 暂未持久化，将保留恢复前驱: %v", traceErr)
		}
	}
	return nil
}

func codexTaskOwnerSnapshot(ag agent.Agent) (agent.CodexRuntimeHolder, uint64) {
	if _, ok := ag.(agent.CodexLiveRuntimeAgent); !ok {
		return agent.CodexRuntimeWeClaw, 0
	}
	return agent.CodexRuntimeUnknown, 0
}
