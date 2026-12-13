package messaging

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/observability"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	agyUnboundMessage      = "当前窗口没有有效的 Agy 会话，请发送 /agy ls 选择或 /agy new 新建。"
	agyResumeFailedMessage = "当前 Agy 会话不可用，请发送 /agy ls 重新选择或 /agy new 新建。"
	agyBindingChanged      = "Agy 会话绑定已变化，请重新选择。"
)

type agyAgentTaskOptions struct {
	ctx                context.Context
	platformName       platform.PlatformName
	accountID          string
	userID             string
	routeUserID        string
	routeIsGroup       bool
	agyPrivate         bool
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
	binding            agySessionBinding
	workspaceRoot      string
}

func newAgyAgentTaskOptions(runtime agentDispatchRuntime) agyAgentTaskOptions {
	return agyAgentTaskOptions{
		ctx: runtime.req.ctx, platformName: runtime.req.platformName, accountID: runtime.req.accountID,
		userID: runtime.req.userID, routeUserID: runtime.req.routeUserID, routeIsGroup: runtime.req.routeIsGroup,
		agyPrivate:         runtime.req.agyPrivate,
		authorizedIdentity: runtime.req.authorizedIdentity,
		reply:              runtime.req.reply, agentName: runtime.req.name, message: runtime.req.message,
		input: runtime.req.input, imageLease: runtime.req.imageLease, imageLeaseRetained: runtime.req.imageLeaseRetained,
		replyPrefix: runtime.prefix, agent: runtime.agent, progressCfg: runtime.progressCfg, trace: runtime.req.trace,
	}
}

func (o *agyAgentTaskOptions) retainImageLease() {
	if o == nil || o.imageLease == nil || o.imageLeaseRetained {
		return
	}
	o.imageLease.retain()
	o.imageLeaseRetained = true
}

func (o *agyAgentTaskOptions) releaseImageLease() {
	if o == nil || o.imageLease == nil || !o.imageLeaseRetained {
		return
	}
	o.imageLease.release()
	o.imageLeaseRetained = false
}

// startAgyAgentTask 在私聊门禁、绑定校验和会话锁内登记 Agy 后台任务。
func (h *Handler) startAgyAgentTask(opts agyAgentTaskOptions) {
	opts.input = normalizeAgentInput(opts.input, opts.message)
	if strings.TrimSpace(opts.routeUserID) == "" {
		opts.routeUserID = opts.userID
	}
	if !opts.agyPrivate || !isAgyACPAgent(opts.agentName, opts.agent) {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, agyPrivateOnlyText)
		return
	}
	opts.retainImageLease()
	handedOff := false
	defer func() {
		if !handedOff {
			opts.releaseImageLease()
		}
	}()

	bindingKey := agyBindingKey(opts.routeUserID, opts.agentName)
	unlockRegistry := h.lockWorkspaceRegistryControl()
	unlockBinding := h.lockAgentExecution(agyBindingExecutionKey(bindingKey))
	defer unlockBinding()
	defer unlockRegistry()
	if registry := h.platformRegistrySnapshot(); registry != nil &&
		!registry.AllowsStoredIdentity(opts.platformName, opts.accountID, []string{opts.authorizedIdentity}) {
		return
	}
	binding, ok := h.ensureAgySessions().bindingSnapshot(bindingKey)
	if !ok || binding.State == agyBindingUnbound || binding.State == agyBindingPendingNew {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, agyUnboundMessage)
		return
	}
	if binding.State == agyBindingResumeFailed {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, agyResumeFailedMessage)
		return
	}
	if strings.TrimSpace(binding.SessionID) == "" {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, agyUnboundMessage)
		return
	}
	workspaceRoot := normalizeCodexWorkspaceRoot(binding.WorkspaceRoot)
	if err := h.hiddenWorkspaceError(opts.agentName, workspaceRoot, "agy"); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		return
	}
	if err := h.hiddenSessionError(opts.agentName, binding.SessionID, "agy"); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		return
	}
	opts.binding = binding
	opts.workspaceRoot = workspaceRoot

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
		run: func() { h.startAgyAgentTask(pendingOpts) }, release: pendingOpts.releaseImageLease,
	}
	admission := h.beginOrQueueSessionTask(agentCtx, key, activeTaskMeta{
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
			sessionBusyText: "当前 Agy 会话正在另一个窗口执行任务，请稍后再试。",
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
	go h.runAgyAgentTask(agyAgentTaskRuntime{opts: opts, lifecycle: lifecycle})
}

type agyAgentTaskRuntime struct {
	opts      agyAgentTaskOptions
	lifecycle agentTaskLifecycle
}

func (h *Handler) runAgyAgentTask(runtime agyAgentTaskRuntime) {
	defer h.completeAgentTaskLifecycle(runtime.lifecycle)
	defer runtime.opts.releaseImageLease()
	unlock := h.lockAgentExecution(runtime.lifecycle.opts.executionKey)
	defer unlock()
	bindingKey := agyBindingKey(runtime.opts.routeUserID, runtime.opts.agentName)
	conversationID := buildAgyConversationID(runtime.opts.routeUserID, runtime.opts.agentName)
	agyAg, ok := runtime.opts.agent.(agent.AgyACPSessionAgent)
	if !ok {
		h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New("当前 Agent 不是 Agy ACP"))
		return
	}
	if runtime.opts.binding.State == agyBindingPendingResume {
		// 远程目录核对在绑定锁外执行，避免阻塞撤权与绑定提交。
		if err := runtime.lifecycle.opts.taskCtx.Err(); err != nil {
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", err)
			return
		}
		target, err := h.resumeAgyBinding(runtime.lifecycle.opts.taskCtx, agyAg, conversationID, runtime.opts.binding)
		if err != nil {
			h.markAgyResumeFailed(bindingKey, runtime.opts.binding.Revision, err)
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", err)
			return
		}
		unlockBinding := h.lockAgentExecution(agyBindingExecutionKey(bindingKey))
		authorized := h.agyRouteAuthorized(runtime.opts.platformName, runtime.opts.accountID, runtime.opts.authorizedIdentity)
		current, ok := h.ensureAgySessions().bindingSnapshot(bindingKey)
		if !authorized || runtime.lifecycle.opts.taskCtx.Err() != nil || !ok ||
			current.Revision != runtime.opts.binding.Revision || current.SessionID != runtime.opts.binding.SessionID {
			agyAg.ClearAgySession(conversationID)
			unlockBinding()
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(agyAuthorizationRevokedText))
			return
		}
		if err := h.ensureAgySessions().markBound(bindingKey, current.Revision, target.ProtocolCwd); err != nil {
			unlockBinding()
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", fmt.Errorf("保存 Agy 会话恢复状态失败: %w", err))
			return
		}
		if resumed, ok := h.ensureAgySessions().bindingSnapshot(bindingKey); ok {
			runtime.opts.binding = resumed
		}
		unlockBinding()
	}
	// 短临界区：复核授权与绑定后恢复运行态映射，然后释放绑定锁再执行长任务。
	unlockBinding := h.lockAgentExecution(agyBindingExecutionKey(bindingKey))
	authorized := h.agyRouteAuthorized(runtime.opts.platformName, runtime.opts.accountID, runtime.opts.authorizedIdentity)
	current, ok := h.ensureAgySessions().bindingSnapshot(bindingKey)
	if !authorized || runtime.lifecycle.opts.taskCtx.Err() != nil || !ok ||
		current.Revision != runtime.opts.binding.Revision ||
		current.SessionID != runtime.opts.binding.SessionID {
		unlockBinding()
		h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(agyBindingChanged))
		return
	}
	if current.State == agyBindingPendingResume {
		unlockBinding()
		h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(agyResumeFailedMessage))
		return
	} else if current.State == agyBindingBound {
		if !agyAg.IsAgyACP() {
			unlockBinding()
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New("当前 Agent 不是 Agy ACP"))
			return
		}
		currentID, bound := agyAg.CurrentAgySession(conversationID)
		if !bound || currentID != current.SessionID {
			agyAg.ClearAgySession(conversationID)
			restore, ok := runtime.opts.agent.(agent.AgyACPSessionRestoreAgent)
			if !ok {
				unlockBinding()
				h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(agyResumeFailedMessage))
				return
			}
			if err := restore.RestoreAgySessionBinding(conversationID, current.SessionID, current.ProtocolCwd); err != nil {
				unlockBinding()
				h.finishAgentTaskLifecycle(runtime.lifecycle, "", fmt.Errorf("恢复 Agy 会话失败: %w", err))
				return
			}
		}
	} else {
		unlockBinding()
		h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(agyResumeFailedMessage))
		return
	}
	h.bindConversationCwd(runtime.opts.agent, conversationID, current.WorkspaceRoot)
	unlockBinding()
	runtime.lifecycle.opts.task.setTraceConversation(conversationID, current.SessionID)
	reply, err := h.chatWithAgentInputWithProgressEvents(
		runtime.lifecycle.opts.taskCtx, runtime.opts.agent, conversationID,
		runtime.opts.input, runtime.lifecycle.recordProgress,
	)
	h.finishAgentTaskLifecycle(runtime.lifecycle, reply, err)
}

// resumeAgyBinding 在首次真实消息前核对目录与工作空间，再恢复原会话。
func (h *Handler) resumeAgyBinding(
	ctx context.Context,
	agyAg agent.AgyACPSessionAgent,
	conversationID string,
	binding agySessionBinding,
) (agent.ACPSessionEntry, error) {
	sessions, err := agyAg.ListAgySessions(ctx)
	if err != nil {
		return agent.ACPSessionEntry{}, fmt.Errorf("读取 Agy 会话目录失败，请发送 /agy ls 重新选择或 /agy new 新建: %w", err)
	}
	for _, session := range sessions {
		if session.ID != binding.SessionID {
			continue
		}
		if normalizeCodexWorkspaceRoot(session.LocalCwd) != normalizeCodexWorkspaceRoot(binding.WorkspaceRoot) {
			return agent.ACPSessionEntry{}, errors.New("Agy 会话工作空间已变化，请发送 /agy ls 重新选择或 /agy new 新建。")
		}
		if err := agyAg.UseAgySession(ctx, conversationID, session.ID); err != nil {
			return agent.ACPSessionEntry{}, fmt.Errorf("恢复 Agy 会话失败，请发送 /agy ls 重新选择或 /agy new 新建: %w", err)
		}
		return session, nil
	}
	return agent.ACPSessionEntry{}, errors.New("Agy 会话已不存在，请发送 /agy ls 重新选择或 /agy new 新建。")
}

func (h *Handler) markAgyResumeFailed(bindingKey string, revision uint64, cause error) {
	if err := h.ensureAgySessions().markResumeFailed(bindingKey, revision); err != nil {
		log.Printf("[agy] 标记会话恢复失败 key=%q: %v", bindingKey, err)
	}
	log.Printf("[agy] 会话恢复失败 key=%q: %v", bindingKey, cause)
}

// resolveAgyConversationIDForRoute 供非任务入口校验绑定并恢复运行态会话。
func (h *Handler) resolveAgyConversationIDForRoute(ctx context.Context, ownerUserID string, routeUserID string, agentName string, ag agent.Agent) (string, error) {
	if strings.TrimSpace(routeUserID) == "" {
		routeUserID = ownerUserID
	}
	bindingKey := agyBindingKey(routeUserID, agentName)
	binding, ok := h.ensureAgySessions().bindingSnapshot(bindingKey)
	if !ok || binding.State == agyBindingUnbound || binding.State == agyBindingPendingNew {
		return "", errors.New(agyUnboundMessage)
	}
	if binding.State == agyBindingResumeFailed {
		return "", errors.New(agyResumeFailedMessage)
	}
	if err := h.hiddenWorkspaceError(agentName, binding.WorkspaceRoot, "agy"); err != nil {
		return "", err
	}
	if err := h.hiddenSessionError(agentName, binding.SessionID, "agy"); err != nil {
		return "", err
	}
	conversationID := buildAgyConversationID(routeUserID, agentName)
	h.bindConversationCwd(ag, conversationID, binding.WorkspaceRoot)
	agyAg, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return "", errors.New("当前 Agent 不是 Agy ACP")
	}
	if binding.State == agyBindingPendingResume {
		target, err := h.resumeAgyBinding(ctx, agyAg, conversationID, binding)
		if err != nil {
			h.markAgyResumeFailed(bindingKey, binding.Revision, err)
			return "", err
		}
		if err := h.ensureAgySessions().markBound(bindingKey, binding.Revision, target.ProtocolCwd); err != nil {
			return "", fmt.Errorf("保存 Agy 会话恢复状态失败: %w", err)
		}
		return conversationID, nil
	}
	if _, bound := agyAg.CurrentAgySession(conversationID); !bound {
		restore, ok := ag.(agent.AgyACPSessionRestoreAgent)
		if !ok {
			return "", errors.New(agyResumeFailedMessage)
		}
		if err := restore.RestoreAgySessionBinding(conversationID, binding.SessionID, binding.ProtocolCwd); err != nil {
			return "", fmt.Errorf("恢复 Agy 会话失败: %w", err)
		}
	}
	return conversationID, nil
}
