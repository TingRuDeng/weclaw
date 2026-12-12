package messaging

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// trySendPiFeishuCards 渲染 `/pi ls`、翻页和工作空间导航卡片；其他命令保持文本。
func (h *Handler) trySendPiFeishuCards(
	ctx context.Context,
	req platformCommandRequest,
	actorUserID string,
	routeUserID string,
	agentName string,
	ag agent.Agent,
	fields []string,
) bool {
	msg := req.Message
	if msg.Platform != platform.PlatformFeishu || req.Reply == nil || !req.Reply.Capabilities().Buttons || !isPiRPCAgent(agentName, ag) {
		return false
	}
	binding, _ := h.ensurePiSessions().bindingSnapshot(piBindingKey(routeUserID, agentName))
	workspaceRoot := h.piWorkspaceRootForRoute(routeUserID, agentName, ag)
	if strings.TrimSpace(binding.WorkspaceRoot) != "" {
		workspaceRoot = binding.WorkspaceRoot
	}
	snapshot := feishuNavigationSnapshotFromMessage(msg)
	card := piFeishuCardRequest{
		ctx: ctx, actorUserID: actorUserID, routeUserID: routeUserID, agentName: agentName,
		reply: req.Reply, choiceRoute: platformMessageChoiceRoute(msg, routeUserID),
		accountID: msg.AccountID, bindingKey: piBindingKey(routeUserID, agentName),
		binding: binding, workspaceRoot: workspaceRoot, snapshot: snapshot,
	}
	if len(fields) >= 2 {
		switch fields[1] {
		case "ls":
			return h.sendPiSessionCard(card, 1)
		case "page":
			page, ok := parsePiPage(fields)
			if !ok {
				return false
			}
			card.page = page.Page
			if page.Kind == feishuNavigationSectionWorkspaces {
				return h.sendPiWorkspaceCard(card)
			}
			return h.sendPiSessionCard(card, page.Page)
		case "cd":
			if len(fields) == 3 && fields[2] == ".." {
				return h.sendPiWorkspaceCard(card)
			}
		}
	}
	return false
}

type piFeishuCardRequest struct {
	ctx           context.Context
	actorUserID   string
	routeUserID   string
	agentName     string
	reply         platform.Replier
	choiceRoute   platform.SessionRoute
	accountID     string
	bindingKey    string
	binding       piSessionBinding
	workspaceRoot string
	page          int
	snapshot      string
}

func (req piFeishuCardRequest) scope(section string) feishuNavigationSnapshotScope {
	return feishuNavigationSnapshotScope{
		AccountID: req.accountID, ActorUserID: req.actorUserID, BindingKey: req.bindingKey,
		AgentKind: feishuWorkspaceChoicePi, Section: section,
		WorkspaceRoot: normalizeCodexWorkspaceRoot(req.workspaceRoot),
	}
}

func (h *Handler) sendPiSessionCard(req piFeishuCardRequest, page int) bool {
	if err := h.hiddenWorkspaceError(req.agentName, req.workspaceRoot, "pi"); err != nil {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, err.Error())
		return true
	}
	scope := req.scope(feishuNavigationSectionSessions)
	choices, snapshot, ok := h.loadPiSessionSnapshot(req, scope, page)
	if !ok {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Pi 会话卡片已过期，请重新发送 /pi ls。")
		return true
	}
	visible, pageInfo := paginateFeishuChoices(choices, page)
	visible = append(visible, feishuNavigationChoice("/pi new", "＋ 新建会话"))
	visible = append(visible, feishuNavigationChoice("/pi page workspaces 1", "切换工作空间"))
	visible = appendFeishuPageNavigation(visible, "/pi", feishuNavigationSectionSessions, pageInfo, snapshot)
	metadata := piCardBindingMetadata(req.binding)
	visible = platformChoicesWithMetadata(visible, metadata)
	visible = platformChoicesWithRoute(visible, req.choiceRoute)
	prompt := feishuPaginatedPrompt(
		fmt.Sprintf("Pi 会话 · %s\n请选择要切换的会话。", shortCodexWorkspaceName(req.workspaceRoot)), pageInfo,
	)
	if len(choices) == 0 {
		prompt = fmt.Sprintf("Pi 会话 · %s\n当前工作空间没有 Pi 会话。", shortCodexWorkspaceName(req.workspaceRoot))
	}
	if err := req.reply.AskChoices(req.ctx, prompt, visible); err != nil {
		log.Printf("[handler] failed to send pi session choices: %v", err)
		return false
	}
	return true
}

func (h *Handler) loadPiSessionSnapshot(req piFeishuCardRequest, scope feishuNavigationSnapshotScope, page int) ([]platform.Choice, string, bool) {
	if req.snapshot != "" {
		choices, ok := h.feishuNavSnapshots.load(req.snapshot, scope)
		return choices, req.snapshot, ok
	}
	sessions, err := h.listPiSessionsForWorkspace(req.agentName, req.workspaceRoot)
	if err != nil {
		log.Printf("[pi] 读取会话列表失败: %v", err)
		return nil, "", false
	}
	choices := make([]platform.Choice, 0, len(sessions))
	for index, session := range sessions {
		target := strings.TrimSpace(session.SessionID)
		if target == "" {
			target = fmt.Sprintf("%d", index+1)
		}
		label := feishuIndexedChoiceLabel(index, piSessionSummaryLabel(session))
		if piSessionIsCurrent(req.binding, session) {
			label += "（当前）"
		}
		choices = append(choices, platform.Choice{ID: "/pi switch " + target, Label: label})
	}
	snapshot := h.feishuNavSnapshots.issue(scope, choices)
	return choices, snapshot, true
}

func (h *Handler) sendPiWorkspaceCard(req piFeishuCardRequest) bool {
	scope := req.scope(feishuNavigationSectionWorkspaces)
	choices, snapshot, ok := h.loadPiWorkspaceSnapshot(req, scope)
	if !ok {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Pi 工作空间卡片已过期，请重新发送 /pi ls。")
		return true
	}
	visible, pageInfo := paginateFeishuChoices(choices, req.page)
	for index := range visible {
		token := h.feishuWorkspaceChoices.issue(feishuWorkspaceChoicePi, req.actorUserID, req.bindingKey, visible[index].ID)
		visible[index].ID = "/pi cd " + token
	}
	visible = append(visible, feishuNavigationChoice("/pi page sessions 1", "返回会话列表"))
	visible = appendFeishuPageNavigation(visible, "/pi", feishuNavigationSectionWorkspaces, pageInfo, snapshot)
	metadata := piCardBindingMetadata(req.binding)
	visible = platformChoicesWithMetadata(visible, metadata)
	visible = platformChoicesWithRoute(visible, req.choiceRoute)
	prompt := feishuPaginatedPrompt("Pi 工作空间\n请选择要进入的工作空间。", pageInfo)
	if err := req.reply.AskChoices(req.ctx, prompt, visible); err != nil {
		log.Printf("[handler] failed to send pi workspace choices: %v", err)
		return false
	}
	return true
}

func (h *Handler) loadPiWorkspaceSnapshot(req piFeishuCardRequest, scope feishuNavigationSnapshotScope) ([]platform.Choice, string, bool) {
	if req.snapshot != "" {
		choices, ok := h.feishuNavSnapshots.load(req.snapshot, scope)
		return choices, req.snapshot, ok
	}
	groups := h.piWorkspaceGroups(req.agentName, req.routeUserID)
	if len(groups) == 0 {
		return nil, "", false
	}
	current := normalizeCodexWorkspaceRoot(req.workspaceRoot)
	choices := make([]platform.Choice, 0, len(groups))
	for index, group := range groups {
		label := feishuIndexedChoiceLabel(index, piWorkspaceGroupLabel(group))
		if normalizeCodexWorkspaceRoot(group.Root) == current {
			label += "（当前）"
		}
		choices = append(choices, platform.Choice{ID: normalizeCodexWorkspaceRoot(group.Root), Label: label})
	}
	snapshot := h.feishuNavSnapshots.issue(scope, choices)
	return choices, snapshot, true
}

func (h *Handler) listPiSessionsForWorkspace(agentName string, workspaceRoot string) ([]agent.PiRPCSessionSummary, error) {
	ag := h.runningAgent(agentName)
	if ag == nil {
		return nil, fmt.Errorf("Pi Agent 未启动")
	}
	sessionAgent, ok := ag.(agent.PiRPCSessionAgent)
	if !ok {
		return nil, fmt.Errorf("Pi Agent 不支持会话列表")
	}
	sessions, err := sessionAgent.ListPiSessions(workspaceRoot)
	if err != nil {
		return nil, err
	}
	hidden := h.workspaceRegistrySnapshot(agentName)
	filtered := make([]agent.PiRPCSessionSummary, 0, len(sessions))
	for _, session := range sessions {
		if session.SessionID != "" && hidden.IsSessionHidden(session.SessionID) {
			continue
		}
		filtered = append(filtered, session)
	}
	return filtered, nil
}
