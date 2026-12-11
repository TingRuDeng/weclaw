package messaging

import (
	"context"
	"errors"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/observability"
	"github.com/fastclaw-ai/weclaw/platform"
)

type agentTaskOptions struct {
	ctx                context.Context
	platformName       platform.PlatformName
	accountID          string
	userID             string
	routeUserID        string
	routeIsGroup       bool
	authorizedIdentity string
	reply              platform.Replier
	agentName          string
	workspaceRoot      string
	message            string
	input              agent.MessageInput
	imageLease         *stagedImageLease
	// imageLeaseRetained 标记当前任务是否已持有一个可转交的副本引用。
	imageLeaseRetained bool
	replyPrefix        string
	agent              agent.Agent
	progressCfg        config.ProgressConfig
	claudeBinding      claudeTaskBindingSnapshot
	trace              observability.TraceContext
}

func (o *agentTaskOptions) retainImageLease() {
	if o == nil || o.imageLease == nil || o.imageLeaseRetained {
		return
	}
	o.imageLease.retain()
	o.imageLeaseRetained = true
}

func (o *agentTaskOptions) releaseImageLease() {
	if o == nil || o.imageLease == nil || !o.imageLeaseRetained {
		return
	}
	o.imageLease.release()
	o.imageLeaseRetained = false
}

type agentTaskRuntime struct {
	opts      agentTaskOptions
	lifecycle agentTaskLifecycle
}

// startAgentTask 先创建进度卡和任务登记，再后台执行 Claude ACP。
func (h *Handler) startAgentTask(opts agentTaskOptions) {
	opts.input = normalizeAgentInput(opts.input, opts.message)
	if strings.TrimSpace(opts.routeUserID) == "" {
		opts.routeUserID = opts.userID
	}
	// 本次调用持有一个图片租约引用；只有成功交给运行任务或新 pending 时才取消 defer 释放。
	opts.retainImageLease()
	leaseHandedOff := false
	defer func() {
		if !leaseHandedOff {
			opts.releaseImageLease()
		}
	}()
	bindingKey := claudeBindingKey(opts.routeUserID, opts.agentName)
	unlockRegistry := h.lockWorkspaceRegistryControl()
	defer unlockRegistry()
	store := h.ensureClaudeSessions()
	_, hasBinding := store.bindingSnapshot(bindingKey)
	_, sessionCapable := opts.agent.(agent.ClaudeSessionAgent)
	if hasBinding || sessionCapable {
		unlockBinding := h.lockAgentExecution(claudeBindingExecutionKey(bindingKey))
		defer unlockBinding()
		binding, bindingErr := store.requireWritableBinding(bindingKey)
		if bindingErr != nil {
			sendPlatformText(opts.ctx, opts.reply, opts.userID, renderClaudeBindingError(bindingErr))
			return
		}
		opts.claudeBinding = claudeTaskBindingSnapshot{SessionID: binding.SessionID, Revision: binding.Revision}
		opts.workspaceRoot = firstNonBlank(binding.WorkspaceRoot, h.claudeWorkspaceRootForUser(opts.userID, opts.agentName, opts.agent))
	}
	if err := h.hiddenWorkspaceError(opts.agentName, opts.workspaceRoot, "cc"); err != nil {
		sendPlatformText(opts.ctx, opts.reply, opts.userID, err.Error())
		return
	}
	// 后台任务保留消息上下文值，但不能随平台请求返回而被取消。
	opts.ctx = context.WithoutCancel(opts.ctx)
	agentCtx, cancel := contextWithTaskTimeout(opts.ctx, opts.progressCfg)
	agentCtx = h.withAgentInteractions(agentCtx, agentInteractionContextOptions{
		actorUserID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
		agentName: opts.agentName, reply: opts.reply,
	})
	key := h.agentExecutionKeyForRoute(opts.userID, opts.routeUserID, opts.agentName, opts.agent)
	pendingOpts := opts
	pending := pendingAgentTask{
		message:    opts.message,
		input:      cloneAgentMessageInput(opts.input),
		imageLease: opts.imageLease,
		run:        func() { h.startAgentTask(pendingOpts) },
		release:    pendingOpts.releaseImageLease,
	}
	admission := h.beginOrQueueClaudeTask(agentCtx, key, activeTaskMeta{
		owner: opts.userID, routeUserID: opts.routeUserID, agentName: opts.agentName, message: opts.message,
		writerPlatform: opts.platformName, writerAccountID: opts.accountID,
		authorizedIdentity: opts.authorizedIdentity,
		trace:              opts.trace.WithSession(opts.claudeBinding.SessionID), sessionID: opts.claudeBinding.SessionID,
	}, pending)
	if admission.status != activeTaskStarted {
		if admission.status == activeTaskQueued {
			leaseHandedOff = true
		}
		h.recordTaskAdmissionTrace(opts.trace, admission.status)
		cancel()
		h.replyAgentTaskAdmission(agentTaskAdmissionNotice{
			ctx: opts.ctx, platformName: opts.platformName, accountID: opts.accountID,
			reply: opts.reply, userID: opts.userID, routeUserID: opts.routeUserID, routeIsGroup: opts.routeIsGroup,
			agentName: opts.agentName, executionKey: key, task: admission.task,
		}, admission.status)
		return
	}
	leaseHandedOff = true
	runtime := agentTaskRuntime{
		opts: opts,
		lifecycle: h.startAgentTaskLifecycle(agentTaskLifecycleOptions{
			taskCtx: admission.taskCtx, replyCtx: opts.ctx, reply: opts.reply,
			task: admission.task, cancel: cancel, executionKey: key,
			userID: opts.userID, agentName: opts.agentName, workspaceRoot: opts.workspaceRoot, message: opts.message,
			replyPrefix: opts.replyPrefix, progressConfig: opts.progressCfg, trace: admission.task.traceSnapshot(),
		}),
	}
	go h.runAgentTask(runtime)
}

// runAgentTask 在后台恢复当前会话并持续转发结构化进度。
func (h *Handler) runAgentTask(runtime agentTaskRuntime) {
	defer h.completeAgentTaskLifecycle(runtime.lifecycle)
	defer runtime.opts.releaseImageLease()
	unlock := h.lockAgentExecution(runtime.lifecycle.opts.executionKey)
	defer unlock()
	if runtime.opts.claudeBinding.SessionID != "" {
		bindingKey := claudeBindingKey(runtime.opts.routeUserID, runtime.opts.agentName)
		if bindingErr := h.ensureClaudeSessions().validateBindingSnapshot(bindingKey, runtime.opts.claudeBinding); bindingErr != nil {
			h.finishAgentTaskLifecycle(runtime.lifecycle, "", errors.New(renderClaudeBindingError(bindingErr)))
			return
		}
	}
	conversationID, err := h.resolveAgentConversationIDForRoute(
		runtime.lifecycle.opts.taskCtx, runtime.opts.userID, runtime.opts.routeUserID,
		runtime.opts.agentName, runtime.opts.agent,
	)
	if err != nil {
		h.finishAgentTaskLifecycle(runtime.lifecycle, "", err)
		return
	}
	runtime.lifecycle.opts.task.setTraceConversation(conversationID, runtime.opts.claudeBinding.SessionID)
	reply, err := h.chatWithAgentInputWithProgressEvents(
		runtime.lifecycle.opts.taskCtx, runtime.opts.agent, conversationID,
		runtime.opts.input, runtime.lifecycle.recordProgress,
	)
	h.finishAgentTaskLifecycle(runtime.lifecycle, reply, err)
}

// isBackgroundClaudeAgent 只让 Claude ACP 使用通用后台任务执行器。
func isBackgroundClaudeAgent(name string, ag agent.Agent) bool {
	return isClaudeAgent(name, ag.Info()) && strings.EqualFold(ag.Info().Type, "acp")
}
