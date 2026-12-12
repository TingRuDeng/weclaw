package messaging

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/observability"
	"github.com/fastclaw-ai/weclaw/platform"
)

// isPiRPCAgent 只识别原生 Pi RPC 后端；pi-acp 仍保持 acp 类型与既有行为。
func isPiRPCAgent(name string, ag agent.Agent) bool {
	return ag != nil && strings.EqualFold(ag.Info().Type, "pi_rpc")
}

// piAgentTaskOptions 承载原生 Pi 后台任务所需的冻结输入。
type piAgentTaskOptions struct {
	ctx                context.Context
	platformName       platform.PlatformName
	accountID          string
	userID             string
	routeUserID        string
	routeIsGroup       bool
	authorizedIdentity string
	reply              platform.Replier
	agentName          string
	message            string
	input              agent.MessageInput
	imageLease         *stagedImageLease
	imageLeaseRetained bool
	replyPrefix        string
	agent              agent.Agent
	progressCfg        config.ProgressConfig
	trace              observability.TraceContext
	binding            piSessionBinding
	workspaceRoot      string
}

func newPiAgentTaskOptions(runtime agentDispatchRuntime) piAgentTaskOptions {
	return piAgentTaskOptions{
		ctx: runtime.req.ctx, platformName: runtime.req.platformName, accountID: runtime.req.accountID,
		userID: runtime.req.userID, routeUserID: runtime.req.routeUserID, routeIsGroup: runtime.req.routeIsGroup,
		authorizedIdentity: runtime.req.authorizedIdentity,
		reply:              runtime.req.reply, agentName: runtime.req.name, message: runtime.req.message,
		input: runtime.req.input, imageLease: runtime.req.imageLease, imageLeaseRetained: runtime.req.imageLeaseRetained,
		replyPrefix: runtime.prefix, agent: runtime.agent, progressCfg: runtime.progressCfg,
	}
}

func (o *piAgentTaskOptions) retainImageLease() {
	if o == nil || o.imageLease == nil || o.imageLeaseRetained {
		return
	}
	o.imageLease.retain()
	o.imageLeaseRetained = true
}

func (o *piAgentTaskOptions) releaseImageLease() {
	if o == nil || o.imageLease == nil || !o.imageLeaseRetained {
		return
	}
	o.imageLease.release()
	o.imageLeaseRetained = false
}

// startPiAgentTask 建立绑定、排队准入和任务生命周期，再后台执行一次 Pi prompt。
func (h *Handler) startPiAgentTask(opts piAgentTaskOptions) {
	opts.input = normalizeAgentInput(opts.input, opts.message)
	if strings.TrimSpace(opts.routeUserID) == "" {
		opts.routeUserID = opts.userID
	}
	opts.retainImageLease()
	handedOff := false
	defer func() {
		if !handedOff {
			opts.releaseImageLease()
		}
	}()

	meta := h.piRouteMeta(opts)
	bindingKey := piBindingKey(meta.RouteUserID, meta.AgentName)
	unlockBinding := h.lockAgentExecution(piBindingExecutionKey(bindingKey))
	defer unlockBinding()
	workspaceRoot := h.piWorkspaceRootForRoute(meta.RouteUserID, meta.AgentName, opts.agent)
	if err := h.hiddenWorkspaceError(meta.AgentName, workspaceRoot, "pi"); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		return
	}
	store := h.ensurePiSessions()
	binding, err := store.ensureWorkspaceBindingSnapshot(meta, workspaceRoot)
	if err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, "读取 Pi 会话绑定失败："+friendlyAgentError(err))
		return
	}
	if binding.State == piBindingUnavailable {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, renderPiBindingError(errPiRuntimeUnavailable))
		return
	}
	opts.binding = binding
	opts.workspaceRoot = binding.WorkspaceRoot
	if opts.workspaceRoot == "" {
		opts.workspaceRoot = workspaceRoot
	}
	if err := h.hiddenWorkspaceError(opts.agentName, opts.workspaceRoot, "pi"); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		return
	}
	opts.ctx = context.WithoutCancel(opts.ctx)
	agentCtx, cancel := contextWithTaskTimeout(opts.ctx, opts.progressCfg)
	interactionLease := &agentInteractionLease{}
	agentCtx = h.withAgentInteractions(agentCtx, agentInteractionContextOptions{
		actorUserID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
		agentName: opts.agentName, reply: opts.reply, lease: interactionLease,
	})
	key := h.agentExecutionKeyForRoute(opts.userID, opts.routeUserID, opts.agentName, opts.agent)
	pendingOpts := opts
	pending := pendingAgentTask{
		message: opts.message, input: cloneAgentMessageInput(opts.input), imageLease: opts.imageLease,
		run: func() { h.startPiAgentTask(pendingOpts) }, release: pendingOpts.releaseImageLease,
	}
	admission := h.beginOrQueueActiveTask(agentCtx, key, activeTaskMeta{
		owner: opts.userID, routeUserID: opts.routeUserID, agentName: opts.agentName, message: opts.message,
		writerPlatform: opts.platformName, writerAccountID: opts.accountID,
		authorizedIdentity: opts.authorizedIdentity, trace: opts.trace,
		sessionID: binding.SessionID, workspaceRoot: opts.workspaceRoot,
		interactionLease: interactionLease,
	}, pending)
	if admission.status != activeTaskStarted {
		if admission.status == activeTaskQueued {
			handedOff = true
		}
		h.recordTaskAdmissionTrace(opts.trace, admission.status)
		cancel()
		h.replyAgentTaskAdmission(agentTaskAdmissionNotice{
			ctx: opts.ctx, platformName: opts.platformName, accountID: opts.accountID,
			reply: opts.reply, userID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
			agentName: opts.agentName, executionKey: key, task: admission.task, guideSupported: true,
		}, admission.status)
		return
	}
	handedOff = true
	lifecycle := h.startAgentTaskLifecycle(agentTaskLifecycleOptions{
		taskCtx: admission.taskCtx, replyCtx: opts.ctx, reply: opts.reply,
		task: admission.task, cancel: cancel, executionKey: key,
		userID: opts.userID, agentName: opts.agentName, workspaceRoot: opts.workspaceRoot, message: opts.message,
		replyPrefix: opts.replyPrefix, progressConfig: opts.progressCfg, trace: admission.task.traceSnapshot(),
	})
	go h.runPiAgentTask(piAgentTaskRuntime{opts: opts, lifecycle: lifecycle})
}

type piAgentTaskRuntime struct {
	opts      piAgentTaskOptions
	lifecycle agentTaskLifecycle
}

func (h *Handler) runPiAgentTask(runtime piAgentTaskRuntime) {
	defer h.completeAgentTaskLifecycle(runtime.lifecycle)
	defer runtime.opts.releaseImageLease()
	conversationID := buildPiConversationID(
		runtime.opts.binding.RouteUserID, runtime.opts.agentName, runtime.opts.workspaceRoot,
	)
	// 只在本次任务真正执行前预置历史会话，避免排队消息关闭正在运行的 worker。
	if runtime.opts.binding.State == piBindingBound && strings.TrimSpace(runtime.opts.binding.SessionPath) != "" {
		if binder, ok := runtime.opts.agent.(agent.PiRPCSessionAgent); ok {
			binder.BindPiSession(conversationID, runtime.opts.workspaceRoot, runtime.opts.binding.SessionPath)
		}
	}
	if workspaceAg, ok := runtime.opts.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, runtime.opts.workspaceRoot)
	}
	runtime.lifecycle.opts.task.setTraceConversation(conversationID, runtime.opts.binding.SessionID)
	reply, err := h.chatWithAgentInputWithProgressEvents(
		runtime.lifecycle.opts.taskCtx, runtime.opts.agent, conversationID,
		runtime.opts.input, runtime.lifecycle.recordProgress,
	)
	if err == nil {
		err = h.commitPiBindingFromState(runtime.lifecycle.opts.taskCtx, runtime.opts, conversationID)
	}
	if err != nil {
		h.markPiBindingFailure(runtime.opts, err)
	}
	h.finishAgentTaskLifecycle(runtime.lifecycle, reply, err)
}

// commitPiBindingFromState 读取真实 sessionFile/sessionID，并把 pending_new 原子提交为 bound。
func (h *Handler) commitPiBindingFromState(ctx context.Context, opts piAgentTaskOptions, conversationID string) error {
	sessionAgent, ok := opts.agent.(agent.PiRPCSessionAgent)
	if !ok {
		return nil
	}
	state, err := sessionAgent.PiSessionState(ctx, conversationID)
	if err != nil {
		return fmt.Errorf("读取 Pi 会话状态失败: %w", err)
	}
	if strings.TrimSpace(state.SessionFile) == "" {
		return fmt.Errorf("Pi 会话未返回 sessionFile")
	}
	bindingKey := piBindingKey(opts.binding.RouteUserID, opts.agentName)
	if err := h.ensurePiSessions().commitBoundSession(
		bindingKey, opts.binding.BindingRevision, opts.workspaceRoot, state.SessionFile, state.SessionID,
	); err != nil {
		return fmt.Errorf("保存 Pi 会话绑定失败: %w", err)
	}
	if recorder, ok := opts.agent.(agent.ConversationWorkspaceAgent); ok {
		recorder.SetConversationCwd(conversationID, opts.workspaceRoot)
	}
	return nil
}

// markPiBindingFailure 只在懒恢复或历史会话失效时标记 unavailable，
// 普通模型/网络错误保留绑定供重试。
func (h *Handler) markPiBindingFailure(opts piAgentTaskOptions, err error) {
	if !isPiSessionFailure(err) {
		return
	}
	bindingKey := piBindingKey(opts.binding.RouteUserID, opts.agentName)
	if markErr := h.ensurePiSessions().markUnavailable(bindingKey, opts.binding.BindingRevision); markErr != nil {
		log.Printf("[pi] 标记会话不可用失败 key=%q: %v", bindingKey, markErr)
	}
}

// isPiSessionFailure 识别需要重新选择会话的错误，不把忙碌或取消误判为失效。
func isPiSessionFailure(err error) bool {
	if err == nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, agent.ErrPiRPCSessionBusy) {
		return false
	}
	return errors.Is(err, errPiRuntimeUnavailable) ||
		errors.Is(err, agent.ErrPiRPCInvalidSession) ||
		errors.Is(err, agent.ErrPiRPCWorkerUnusable) ||
		errors.Is(err, agent.ErrAgentSessionNotBound) ||
		isPiStateError(err)
}

func (h *Handler) piRouteMeta(opts piAgentTaskOptions) piRouteMeta {
	return piRouteMeta{
		RouteUserID: opts.routeUserID, AgentName: opts.agentName,
		Platform: string(opts.platformName), AccountID: opts.accountID,
		AuthorizedIdentity: opts.authorizedIdentity,
	}
}

// piWorkspaceRootForRoute 优先返回已有 Pi 绑定，其次使用 Agent 配置工作目录。
func (h *Handler) piWorkspaceRootForRoute(routeUserID string, agentName string, ag agent.Agent) string {
	if strings.TrimSpace(routeUserID) == "" {
		return h.agentConfiguredWorkspace(agentName)
	}
	if binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey(routeUserID, agentName)); ok && strings.TrimSpace(binding.WorkspaceRoot) != "" {
		return binding.WorkspaceRoot
	}
	return h.agentConfiguredWorkspace(agentName)
}

func (h *Handler) agentConfiguredWorkspace(agentName string) string {
	h.mu.RLock()
	workspaceRoot := h.agentWorkDirs[agentName]
	h.mu.RUnlock()
	workspaceRoot = strings.TrimSpace(workspaceRoot)
	if workspaceRoot == "" {
		workspaceRoot = defaultAttachmentWorkspace()
	}
	return normalizeCodexWorkspaceRoot(workspaceRoot)
}

// resolvePiConversationIDForRoute 校验绑定与隐藏工作空间，并预置懒恢复目标。
func (h *Handler) resolvePiConversationIDForRoute(ctx context.Context, ownerUserID string, routeUserID string, agentName string, ag agent.Agent) (string, error) {
	if strings.TrimSpace(routeUserID) == "" {
		routeUserID = ownerUserID
	}
	workspaceRoot := h.piWorkspaceRootForRoute(routeUserID, agentName, ag)
	if err := h.hiddenWorkspaceError(agentName, workspaceRoot, "pi"); err != nil {
		return "", err
	}
	bindingKey := piBindingKey(routeUserID, agentName)
	binding, ok := h.ensurePiSessions().bindingSnapshot(bindingKey)
	if !ok {
		return buildPiConversationID(routeUserID, agentName, workspaceRoot), nil
	}
	if binding.State == piBindingUnavailable {
		return "", errors.New(renderPiBindingError(errPiRuntimeUnavailable))
	}
	if binding.WorkspaceRoot != "" {
		workspaceRoot = binding.WorkspaceRoot
	}
	conversationID := buildPiConversationID(routeUserID, agentName, workspaceRoot)
	if workspaceAg, ok := ag.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, workspaceRoot)
	}
	if binding.State == piBindingBound {
		if sessionAgent, ok := ag.(agent.PiRPCSessionAgent); ok {
			sessionAgent.BindPiSession(conversationID, workspaceRoot, binding.SessionPath)
		}
	}
	return conversationID, nil
}

const piRPCDetachTimeout = 5 * time.Second

// piTaskConversationID 优先使用活动任务已登记的会话目标，避免绑定变化后停止错对象。
func piTaskConversationID(task *activeAgentTask, routeUserID string, agentName string, workspaceRoot string) string {
	if task != nil {
		task.mu.Lock()
		conversationID := strings.TrimSpace(task.conversationID)
		task.mu.Unlock()
		if conversationID != "" {
			return conversationID
		}
	}
	return buildPiConversationID(routeUserID, agentName, workspaceRoot)
}
