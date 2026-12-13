package messaging

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// switchDefault 切换当前消息会话的默认 Agent，并在目标 Agent 可用后持久化选择。
func (h *Handler) switchDefault(ctx context.Context, routeUserID string, name string) string {
	return h.switchDefaultWithPrivate(ctx, routeUserID, name, true)
}

// switchDefaultWithPrivate 在启动目标 Agent 后再次核对 Agy 私聊边界。
func (h *Handler) switchDefaultWithPrivate(ctx context.Context, routeUserID string, name string, private bool) string {
	ag, err := h.getAgent(ctx, name)
	if err != nil {
		log.Printf("[handler] failed to switch default to %q: %v", name, err)
		return fmt.Sprintf("切换到 %q 失败：%v", name, err)
	}
	if !private && isAgyACPAgent(name, ag) {
		return agyPrivateOnlyText
	}
	if err := h.ensureAgentSessions().Set(routeUserID, name); err != nil {
		log.Printf("[handler] failed to save session agent %q for %q: %v", name, routeUserID, err)
		return fmt.Sprintf("切换到 %q 失败：%v", name, err)
	}

	info := ag.Info()
	log.Printf("[handler] switched session %q to agent %s (%s)", routeUserID, name, info)
	return fmt.Sprintf("当前会话已切换到 %s", name)
}

type defaultSessionResetRequest struct {
	actorUserID        string
	authorizedIdentity string
	routeUserID        string
	platform           platform.PlatformName
	accountID          string
	agyPrivate         bool
	reply              platform.Replier
	admin              bool
}

type claudeDefaultSessionResetRequest struct {
	ctx         context.Context
	actorUserID string
	userID      string
	agentName   string
	agent       agent.Agent
	admin       bool
}

// resetDefaultSessionForMessage 按消息会话选择的 Agent 重置对应会话。
func (h *Handler) resetDefaultSessionForMessage(ctx context.Context, req defaultSessionResetRequest) string {
	actorUserID := req.actorUserID
	routeUserID := req.routeUserID
	if strings.TrimSpace(routeUserID) == "" {
		routeUserID = actorUserID
	}
	name := h.defaultAgentNameForRoute(routeUserID, req.platform, req.accountID)
	if h.agyNamePrivateBlocked(name, req.agyPrivate) {
		return agyPrivateOnlyText
	}
	ag, err := h.getAgent(ctx, name)
	if err != nil || ag == nil {
		return "当前 Agent 不可用，无法新建会话。"
	}
	if !req.agyPrivate && isAgyACPAgent(name, ag) {
		return agyPrivateOnlyText
	}
	if isCodexAgent(name, ag.Info()) {
		return h.resetDefaultCodexSessionForRoute(ctx, defaultCodexSessionCreateRequest{
			actorUserID: actorUserID, routeUserID: routeUserID, agentName: name,
			authorizedIdentity: req.authorizedIdentity,
			agent:              ag, platform: req.platform, accountID: req.accountID, reply: req.reply,
		})
	}
	if isClaudeAgent(name, ag.Info()) {
		return h.resetDefaultClaudeSession(claudeDefaultSessionResetRequest{
			ctx: ctx, actorUserID: actorUserID, userID: routeUserID, agentName: name, agent: ag,
			admin: req.admin,
		})
	}
	if isAgyACPAgent(name, ag) {
		return h.resetDefaultAgySession(ctx, agyDefaultSessionResetRequest{
			actorUserID: actorUserID, routeUserID: routeUserID, agentName: name, agent: ag,
			authorizedIdentity: req.authorizedIdentity,
			platform:           req.platform, accountID: req.accountID, reply: req.reply,
		})
	}
	if isPiRPCAgent(name, ag) {
		return h.resetDefaultPiSession(ctx, routeUserID, name, ag)
	}
	sessionID, err := ag.ResetSession(ctx, routeUserID)
	if err != nil {
		log.Printf("[handler] reset session failed for %s: %v", routeUserID, err)
		return "新建会话失败：" + friendlyAgentError(err)
	}
	if sessionID != "" {
		return wechatCommandText(fmt.Sprintf("已创建新的%s会话", name), sessionID)
	}
	return fmt.Sprintf("已创建新的%s会话", name)
}

type defaultCodexSessionCreateRequest struct {
	actorUserID        string
	authorizedIdentity string
	routeUserID        string
	agentName          string
	agent              agent.Agent
	platform           platform.PlatformName
	accountID          string
	reply              platform.Replier
}

// resetDefaultCodexSessionForRoute 按 route 当前工作空间创建并绑定新的 Codex thread。
func (h *Handler) resetDefaultCodexSessionForRoute(ctx context.Context, req defaultCodexSessionCreateRequest) string {
	bindingKey := codexBindingKey(req.routeUserID, req.agentName)
	unlockBinding := h.lockAgentExecution(codexBindingExecutionKey(bindingKey))
	defer unlockBinding()
	workspaceRoot := h.codexWorkspaceRootForRoute(
		req.actorUserID, req.routeUserID, req.agentName, req.agent,
	)
	return h.handleCodexNewForRoute(codexNewRequest{
		ctx: ctx, taskContext: normalizeContext(ctx), actorUserID: req.actorUserID,
		authorizedIdentity: strings.TrimSpace(req.authorizedIdentity),
		userID:             req.routeUserID, agentName: req.agentName,
		workspaceRoot: workspaceRoot, agent: req.agent,
		platform: req.platform, accountID: req.accountID, reply: req.reply,
	})
}

// resetDefaultClaudeSession 使用当前工作空间创建并绑定新的 Claude ACP session。
func (h *Handler) resetDefaultClaudeSession(req claudeDefaultSessionResetRequest) string {
	workspaceRoot := h.claudeWorkspaceRootForUser(req.userID, req.agentName, req.agent)
	route := claudeSessionRoute{
		Context: req.ctx, ActorUserID: req.actorUserID, UserID: req.userID, AgentName: req.agentName,
		Agent: req.agent, WorkspaceRoot: workspaceRoot, BindingKey: claudeBindingKey(req.userID, req.agentName),
		Admin: req.admin,
	}
	return h.handleClaudeNew(route)
}

// resetDefaultPiSession 新建 Pi 会话并把绑定置为 pending_new；失败不覆盖现有绑定。
func (h *Handler) resetDefaultPiSession(ctx context.Context, routeUserID string, agentName string, ag agent.Agent) string {
	meta := piRouteMeta{RouteUserID: routeUserID, AgentName: agentName}
	bindingKey := piBindingKey(routeUserID, agentName)
	unlock := h.lockAgentExecution(piBindingExecutionKey(bindingKey))
	defer unlock()
	workspaceRoot := h.piWorkspaceRootForRoute(routeUserID, agentName, ag)
	if err := h.hiddenWorkspaceError(agentName, workspaceRoot, "pi"); err != nil {
		return err.Error()
	}
	conversationID := buildPiConversationID(routeUserID, agentName, workspaceRoot)
	if _, active := h.activeTask(conversationID); active {
		return "当前 Pi 任务正在运行，请先停止或等待任务结束后再新建会话。"
	}
	if workspaceAg, ok := ag.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, workspaceRoot)
	}
	sessionAgent, ok := ag.(agent.PiRPCSessionAgent)
	if !ok {
		return "当前 Pi Agent 不支持新建会话。"
	}
	state, err := sessionAgent.NewPiSession(ctx, conversationID)
	if err != nil {
		return "新建 Pi 会话失败：" + friendlyAgentError(err)
	}
	store := h.ensurePiSessions()
	binding, err := store.markPendingNew(meta, workspaceRoot)
	if err != nil {
		return "保存 Pi 会话绑定失败：" + friendlyAgentError(err)
	}
	if strings.TrimSpace(state.SessionFile) != "" {
		if err := store.commitBoundSession(bindingKey, binding.BindingRevision, workspaceRoot, state.SessionFile, state.SessionID); err != nil {
			return "保存 Pi 会话绑定失败：" + friendlyAgentError(err)
		}
	}
	return "已创建新的 Pi 会话"
}
