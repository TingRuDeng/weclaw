package messaging

import (
	"context"
	"fmt"
	"log"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/observability"
	"github.com/fastclaw-ai/weclaw/platform"
)

// agentMessageRequest 统一承载 Agent 消息，避免默认与指定 Agent 入口长期分叉。
type agentMessageRequest struct {
	ctx                context.Context
	platformName       platform.PlatformName
	accountID          string
	userID             string
	routeUserID        string
	routeIsGroup       bool
	agyPrivate         bool
	authorizedIdentity string
	reply              platform.Replier
	name               string
	message            string
	input              agent.MessageInput
	imageLease         *stagedImageLease
	clientID           string
	messageKey         string
	trace              observability.TraceContext
	// imageLeaseRetained 记录当前请求是否已持有一个可转交的副本引用。
	imageLeaseRetained bool
}

type synchronousAgentRuntime struct {
	req         agentMessageRequest
	agent       agent.Agent
	prefix      string
	replyCtx    context.Context
	progressCfg config.ProgressConfig
	lifecycle   agentTaskLifecycle
}

// retainImageLease 为可能排队或异步执行的请求持有图片副本引用。
func (r *agentMessageRequest) retainImageLease() {
	if r == nil || r.imageLease == nil || r.imageLeaseRetained {
		return
	}
	r.imageLease.retain()
	r.imageLeaseRetained = true
}

func (r *agentMessageRequest) releaseImageLease() {
	if r == nil || r.imageLease == nil || !r.imageLeaseRetained {
		return
	}
	r.imageLease.release()
	r.imageLeaseRetained = false
}

type agentDispatchRuntime struct {
	req         agentMessageRequest
	agent       agent.Agent
	prefix      string
	progressCfg config.ProgressConfig
}

type synchronousAgentResult struct {
	runtime synchronousAgentRuntime
	reply   string
	err     error
}

// sendToDefaultAgent 解析当前窗口默认 Agent，并按其运行时能力分发消息。
func (h *Handler) sendToDefaultAgent(req agentMessageRequest) {
	req.name = h.defaultAgentNameForRoute(req.routeUserID, req.platformName, req.accountID)
	if req.name == "" {
		sendPlatformText(req.ctx, req.reply, req.userID, "未配置默认 Agent，请先配置或选择 Agent。")
		return
	}
	if h.agyNamePrivateBlocked(req.name, req.agyPrivate) {
		sendPlatformText(req.ctx, req.reply, req.userID, agyPrivateOnlyText)
		return
	}
	ag, err := h.getAgent(req.ctx, req.name)
	if err != nil {
		log.Printf("[handler] default agent %q not available: %v", req.name, err)
		sendPlatformText(req.ctx, req.reply, req.userID, "Agent 启动失败："+friendlyAgentError(err))
		return
	}
	if !req.agyPrivate && isAgyACPAgent(req.name, ag) {
		sendPlatformText(req.ctx, req.reply, req.userID, agyPrivateOnlyText)
		return
	}
	h.dispatchAgentMessage(req, ag, "")
}

// sendToNamedAgent 向指定 Agent 发送消息，并保留名称前缀用于多 Agent 场景。
func (h *Handler) sendToNamedAgent(req agentMessageRequest) {
	if h.agyNamePrivateBlocked(req.name, req.agyPrivate) {
		sendPlatformText(req.ctx, req.reply, req.userID, agyPrivateOnlyText)
		return
	}
	ag, err := h.getAgent(req.ctx, req.name)
	if err != nil {
		log.Printf("[handler] agent %q not available: %v", req.name, err)
		sendPlatformText(req.ctx, req.reply, req.userID, fmt.Sprintf("Agent %q 不可用：%s", req.name, friendlyAgentError(err)))
		return
	}
	if !req.agyPrivate && isAgyACPAgent(req.name, ag) {
		sendPlatformText(req.ctx, req.reply, req.userID, agyPrivateOnlyText)
		return
	}
	h.dispatchAgentMessage(req, ag, "["+req.name+"] ")
}

// dispatchAgentMessage 根据 Agent 能力选择专用后台执行器或通用同步执行器。
func (h *Handler) dispatchAgentMessage(req agentMessageRequest, ag agent.Agent, prefix string) {
	req.trace = req.trace.Branch(req.name)
	req.ctx = observability.ContextWithTrace(req.ctx, req.trace)
	h.recordTraceStage(req.trace, "agent.dispatched", "accepted", "agent="+req.name)
	if isAgyACPAgent(req.name, ag) && !req.agyPrivate {
		sendPlatformText(req.ctx, req.reply, req.userID, agyPrivateOnlyText)
		return
	}
	runtime := agentDispatchRuntime{
		req: req, agent: ag, prefix: prefix,
		progressCfg: h.resolveProgressConfigForAccount(req.platformName, req.accountID, req.name),
	}
	if isCodexAgent(req.name, ag.Info()) {
		h.startCodexAgentTask(newCodexAgentTaskOptions(runtime))
		return
	}
	if isAgyACPAgent(req.name, ag) {
		h.startAgyAgentTask(newAgyAgentTaskOptions(runtime))
		return
	}
	if isPiRPCAgent(req.name, ag) {
		h.startPiAgentTask(newPiAgentTaskOptions(runtime))
		return
	}
	if isBackgroundClaudeAgent(req.name, ag) {
		h.startAgentTask(newAgentTaskOptions(runtime))
		return
	}
	h.runSynchronousAgentMessage(synchronousAgentRuntime{
		req: req, agent: ag, prefix: prefix, replyCtx: req.ctx, progressCfg: runtime.progressCfg,
	})
}

// newCodexAgentTaskOptions 将统一消息请求转换为 Codex 专用后台任务参数。
func newCodexAgentTaskOptions(runtime agentDispatchRuntime) codexAgentTaskOptions {
	return codexAgentTaskOptions{
		ctx: runtime.req.ctx, platform: runtime.req.platformName, accountID: runtime.req.accountID,
		userID: runtime.req.userID, routeUserID: runtime.req.routeUserID, routeIsGroup: runtime.req.routeIsGroup,
		reply: runtime.req.reply, agentName: runtime.req.name, message: runtime.req.message,
		input: runtime.req.input, imageLease: runtime.req.imageLease, imageLeaseRetained: runtime.req.imageLeaseRetained,
		clientID: runtime.req.clientID, messageKey: runtime.req.messageKey, replyPrefix: runtime.prefix,
		agent: runtime.agent, progressCfg: runtime.progressCfg, trace: runtime.req.trace,
	}
}

// newAgentTaskOptions 将统一消息请求转换为通用 ACP 后台任务参数。
func newAgentTaskOptions(runtime agentDispatchRuntime) agentTaskOptions {
	return agentTaskOptions{
		ctx: runtime.req.ctx, platformName: runtime.req.platformName, accountID: runtime.req.accountID,
		userID: runtime.req.userID, routeUserID: runtime.req.routeUserID, routeIsGroup: runtime.req.routeIsGroup,
		authorizedIdentity: runtime.req.authorizedIdentity,
		reply:              runtime.req.reply, agentName: runtime.req.name, message: runtime.req.message,
		input: runtime.req.input, imageLease: runtime.req.imageLease, imageLeaseRetained: runtime.req.imageLeaseRetained,
		replyPrefix: runtime.prefix, agent: runtime.agent, progressCfg: runtime.progressCfg, trace: runtime.req.trace,
	}
}

// runSynchronousAgentMessage 为非后台 Agent 建立互斥锁、可停止任务状态并在独立 goroutine 中执行，
// 避免长耗时任务阻塞同一用户的控制命令（如 /stop、/status）或审批回复。
func (h *Handler) runSynchronousAgentMessage(runtime synchronousAgentRuntime) {
	runtime.req.input = normalizeAgentInput(runtime.req.input, runtime.req.message)
	taskParentCtx := context.WithoutCancel(runtime.req.ctx)
	runtime.req.ctx = taskParentCtx
	runtime.replyCtx = taskParentCtx
	agentCtx, cancel := contextWithTaskTimeout(taskParentCtx, runtime.progressCfg)
	key := h.agentExecutionKeyForRoute(runtime.req.userID, runtime.req.routeUserID, runtime.req.name, runtime.agent)
	runtime.req.retainImageLease()
	admission := h.beginOrQueueActiveTask(agentCtx, key, activeTaskMeta{
		owner: runtime.req.userID, routeUserID: runtime.req.routeUserID,
		agentName: runtime.req.name, message: runtime.req.message, trace: runtime.req.trace,
		writerPlatform: runtime.req.platformName, writerAccountID: runtime.req.accountID,
		authorizedIdentity: runtime.req.authorizedIdentity,
	}, h.pendingSynchronousAgentTask(runtime))
	if admission.status != activeTaskStarted {
		if admission.status != activeTaskQueued {
			runtime.req.releaseImageLease()
		}
		h.recordTaskAdmissionTrace(runtime.req.trace, admission.status)
		cancel()
		h.replyAgentTaskAdmission(agentTaskAdmissionNotice{
			ctx: runtime.replyCtx, platformName: runtime.req.platformName, accountID: runtime.req.accountID,
			reply: runtime.req.reply, userID: runtime.req.userID, routeUserID: runtime.req.routeUserID,
			routeIsGroup: runtime.req.routeIsGroup, agentName: runtime.req.name, executionKey: key, task: admission.task,
		}, admission.status)
		return
	}
	taskCtx := h.withAgentInteractions(admission.taskCtx, agentInteractionContextOptions{
		actorUserID: runtime.req.userID, routeUserID: runtime.req.routeUserID, routeIsGroup: runtime.req.routeIsGroup,
		agentName: runtime.req.name, reply: runtime.req.reply,
	})
	runtime.lifecycle = h.startAgentTaskLifecycle(agentTaskLifecycleOptions{
		taskCtx: taskCtx, replyCtx: runtime.replyCtx, reply: runtime.req.reply,
		task: admission.task, cancel: cancel, executionKey: key,
		userID: runtime.req.userID, agentName: runtime.req.name, message: runtime.req.message,
		replyPrefix: runtime.prefix, progressConfig: runtime.progressCfg, trace: admission.task.traceSnapshot(),
	})
	go h.runSynchronousAgentTask(runtime, key)
}

func (h *Handler) runSynchronousAgentTask(runtime synchronousAgentRuntime, key string) {
	defer h.completeAgentTaskLifecycle(runtime.lifecycle)
	defer runtime.req.releaseImageLease()
	unlock := h.lockAgentExecution(key)
	defer unlock()
	h.executeSynchronousAgentMessage(runtime)
}

// pendingSynchronousAgentTask 冻结同步任务请求，供当前任务结束后异步续跑。
func (h *Handler) pendingSynchronousAgentTask(runtime synchronousAgentRuntime) pendingAgentTask {
	frozenCtx := context.WithoutCancel(runtime.req.ctx)
	runtime.req.ctx = frozenCtx
	runtime.replyCtx = frozenCtx
	return pendingAgentTask{
		message: runtime.req.message,
		run:     func() { h.runSynchronousAgentMessage(runtime) },
		release: runtime.req.releaseImageLease,
	}
}

// executeSynchronousAgentMessage 解析会话并执行一次同步对话。
func (h *Handler) executeSynchronousAgentMessage(runtime synchronousAgentRuntime) {
	conversationID, err := h.resolveAgentConversationIDForRoute(
		runtime.lifecycle.opts.taskCtx, runtime.req.userID, runtime.req.routeUserID, runtime.req.name, runtime.agent,
	)
	if err != nil {
		h.finishSynchronousAgentMessage(synchronousAgentResult{runtime: runtime, err: err})
		return
	}
	runtime.lifecycle.opts.task.setTraceConversation(conversationID, "")
	reply, err := h.chatWithAgentInputWithProgressEvents(
		runtime.lifecycle.opts.taskCtx, runtime.agent, conversationID,
		runtime.req.input, runtime.lifecycle.recordProgress,
	)
	if err == nil {
		h.recordCodexThread(runtime.req.routeUserID, runtime.req.name, runtime.agent, conversationID)
	}
	h.finishSynchronousAgentMessage(synchronousAgentResult{
		runtime: runtime, reply: reply, err: err,
	})
}

// finishSynchronousAgentMessage 统一收口同步任务的最终卡片和正文。
func (h *Handler) finishSynchronousAgentMessage(result synchronousAgentResult) {
	h.finishAgentTaskLifecycle(result.runtime.lifecycle, result.reply, result.err)
}
