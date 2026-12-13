package messaging

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// trySendAgyFeishuCards 渲染 `/agy ls`、翻页和工作空间导航卡片；其他命令保持文本。
func (h *Handler) trySendAgyFeishuCards(
	ctx context.Context,
	req platformCommandRequest,
	actorUserID string,
	routeUserID string,
	agentName string,
	ag agent.Agent,
	fields []string,
) bool {
	msg := req.Message
	if msg.Platform != platform.PlatformFeishu || req.Reply == nil || !req.Reply.Capabilities().Buttons || !isAgyACPAgent(agentName, ag) {
		return false
	}
	binding, _ := h.ensureAgySessions().bindingSnapshot(agyBindingKey(routeUserID, agentName))
	authorizedIdentity, _ := msg.AuthorizedIdentity()
	card := agyFeishuCardRequest{
		ctx: ctx, actorUserID: actorUserID, routeUserID: routeUserID, agentName: agentName, agent: ag,
		reply: req.Reply, choiceRoute: platformMessageChoiceRoute(msg, routeUserID),
		platformName: msg.Platform, accountID: msg.AccountID, authorizedIdentity: authorizedIdentity,
		bindingKey: agyBindingKey(routeUserID, agentName), binding: binding,
		snapshot: feishuNavigationSnapshotFromMessage(msg), trimmed: req.Trimmed,
	}
	if len(fields) < 2 {
		return false
	}
	switch fields[1] {
	case "ls":
		if normalizeCodexWorkspaceRoot(binding.WorkspaceRoot) != "" {
			return h.sendAgySessionCard(card, 1)
		}
		return h.sendAgyWorkspaceCard(card)
	case "page":
		page, ok := parseAgyPage(fields)
		if !ok {
			return false
		}
		card.page = page.Page
		if msg.RawCommand != nil && msg.RawCommand.Action == "choice" && card.snapshot != "" {
			// 分页快照通过授权与 revision 校验后再清理桌面 /ag，避免过期卡片误清。
			card.clearAntigravityOnValid = true
		}
		if page.Kind == feishuNavigationSectionWorkspaces || normalizeCodexWorkspaceRoot(binding.WorkspaceRoot) == "" {
			return h.sendAgyWorkspaceCard(card)
		}
		return h.sendAgySessionCard(card, page.Page)
	case "cd":
		target := agyCommandRest(card.trimmed, "cd")
		if target == "" {
			return false
		}
		cardAction := msg.RawCommand != nil && msg.RawCommand.Action == "choice"
		renderList := !cardAction && target != ".."
		reply, switched := h.executeAgyCd(card.commandRequest(), target, renderList)
		if !switched {
			sendPlatformText(ctx, req.Reply, actorUserID, reply)
			return true
		}
		if isFeishuWorkspaceChoiceToken(target) {
			h.clearAntigravityBinding(msg.AccountID, routeUserID)
		}
		card.refreshBinding(h)
		card.switchedReply = reply
		if target == ".." {
			if h.sendAgyWorkspaceCard(card) {
				return true
			}
			sendPlatformText(ctx, req.Reply, actorUserID, reply)
			return true
		}
		if cardAction {
			card.snapshot = ""
			if h.sendAgySessionCard(card, 1) {
				return true
			}
			sendPlatformText(ctx, req.Reply, actorUserID, reply)
			return true
		}
		sendPlatformText(ctx, req.Reply, actorUserID, reply)
		return true
	}
	return false
}

type agyFeishuCardRequest struct {
	ctx                     context.Context
	actorUserID             string
	routeUserID             string
	agentName               string
	agent                   agent.Agent
	reply                   platform.Replier
	choiceRoute             platform.SessionRoute
	platformName            platform.PlatformName
	accountID               string
	authorizedIdentity      string
	bindingKey              string
	binding                 agySessionBinding
	page                    int
	snapshot                string
	trimmed                 string
	switchedReply           string
	clearAntigravityOnValid bool
}

func (req agyFeishuCardRequest) commandRequest() agySessionCommandRequest {
	return agySessionCommandRequest{
		ctx: req.ctx, actorUserID: req.actorUserID, routeUserID: req.routeUserID,
		agentName: req.agentName, agent: req.agent, bindingKey: req.bindingKey,
		platformName: req.platformName, accountID: req.accountID,
		authorizedIdentity: req.authorizedIdentity, trimmed: req.trimmed,
	}
}

func (req *agyFeishuCardRequest) refreshBinding(h *Handler) {
	binding, _ := h.ensureAgySessions().bindingSnapshot(req.bindingKey)
	req.binding = binding
}

func (req agyFeishuCardRequest) scope(section string) feishuNavigationSnapshotScope {
	return feishuNavigationSnapshotScope{
		AccountID: req.accountID, ActorUserID: req.actorUserID, BindingKey: req.bindingKey,
		AgentKind: feishuWorkspaceChoiceAgy, Section: section,
		WorkspaceRoot: normalizeCodexWorkspaceRoot(req.binding.WorkspaceRoot),
	}
}

type agyCardContextStatus uint8

const (
	agyCardContextOK agyCardContextStatus = iota
	agyCardContextUnauthorized
	agyCardContextStale
)

// agyCardContext 在目录 RPC 返回后复核授权与绑定 revision，避免撤权或并发切换后继续投递。
func (h *Handler) agyCardContext(req agyFeishuCardRequest) agyCardContextStatus {
	if !h.agyRouteAuthorized(req.platformName, req.accountID, req.authorizedIdentity) {
		return agyCardContextUnauthorized
	}
	current, ok := h.ensureAgySessions().bindingSnapshot(req.bindingKey)
	if !ok {
		if req.binding.Revision == 0 {
			return agyCardContextOK
		}
		return agyCardContextStale
	}
	if current.Revision != req.binding.Revision ||
		normalizeCodexWorkspaceRoot(current.WorkspaceRoot) != normalizeCodexWorkspaceRoot(req.binding.WorkspaceRoot) ||
		strings.TrimSpace(current.SessionID) != strings.TrimSpace(req.binding.SessionID) {
		return agyCardContextStale
	}
	return agyCardContextOK
}

type agyCardSnapshotStatus uint8

const (
	agyCardSnapshotOK agyCardSnapshotStatus = iota
	agyCardSnapshotExpired
	agyCardSnapshotUnauthorized
	agyCardSnapshotListError
	agyCardSnapshotEmpty
)

type agyCardSnapshotResult struct {
	choices  []platform.Choice
	snapshot string
	status   agyCardSnapshotStatus
	err      error
}

func (h *Handler) sendAgySessionCard(req agyFeishuCardRequest, page int) bool {
	if h.agyCardContext(req) == agyCardContextUnauthorized {
		return true
	}
	workspaceRoot := normalizeCodexWorkspaceRoot(req.binding.WorkspaceRoot)
	if workspaceRoot == "" {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Agy 当前未选择工作空间，请发送 /agy ls 重新选择。")
		return true
	}
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "agy"); err != nil {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, err.Error())
		return true
	}
	scope := req.scope(feishuNavigationSectionSessions)
	result := h.loadAgySessionSnapshot(req, scope)
	switch result.status {
	case agyCardSnapshotUnauthorized:
		return true
	case agyCardSnapshotExpired:
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Agy 会话卡片已过期，请重新发送 /agy ls。")
		return true
	case agyCardSnapshotListError:
		sendPlatformText(req.ctx, req.reply, req.actorUserID, agySessionListErrorText(req, result.err))
		return true
	}
	if status := h.agyCardContext(req); status == agyCardContextUnauthorized {
		return true
	} else if status == agyCardContextStale {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Agy 会话卡片已过期，请重新发送 /agy ls。")
		return true
	}
	visible, pageInfo := paginateFeishuChoices(result.choices, page)
	visible = append(visible, feishuNavigationChoice("/agy new", "＋ 新建会话"))
	visible = append(visible, feishuNavigationChoice("/agy page workspaces 1", "切换工作空间"))
	visible = appendFeishuPageNavigation(visible, "/agy", feishuNavigationSectionSessions, pageInfo, result.snapshot)
	visible = platformChoicesWithMetadata(visible, agyCardBindingMetadata(req.binding))
	visible = platformChoicesWithRoute(visible, req.choiceRoute)
	if req.clearAntigravityOnValid {
		h.clearAntigravityBinding(req.accountID, req.routeUserID)
	}
	prompt := feishuPaginatedPrompt(
		fmt.Sprintf("Agy 会话 · %s\n请选择要切换的会话。", shortCodexWorkspaceName(workspaceRoot)), pageInfo,
	)
	if len(result.choices) == 0 {
		prompt = fmt.Sprintf("Agy 会话 · %s\n当前工作空间没有 Agy 会话。", shortCodexWorkspaceName(workspaceRoot))
	}
	if err := req.reply.AskChoices(req.ctx, prompt, visible); err != nil {
		log.Printf("[handler] failed to send agy session choices: %v", err)
		return h.agyCardContext(req) == agyCardContextUnauthorized
	}
	return true
}

func (h *Handler) loadAgySessionSnapshot(req agyFeishuCardRequest, scope feishuNavigationSnapshotScope) agyCardSnapshotResult {
	if req.snapshot != "" {
		choices, ok := h.feishuNavSnapshots.load(req.snapshot, scope)
		if !ok {
			return agyCardSnapshotResult{status: agyCardSnapshotExpired}
		}
		switch h.agyCardContext(req) {
		case agyCardContextUnauthorized:
			return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
		case agyCardContextStale:
			return agyCardSnapshotResult{status: agyCardSnapshotExpired}
		default:
			return agyCardSnapshotResult{choices: choices, snapshot: req.snapshot, status: agyCardSnapshotOK}
		}
	}
	commandReq := req.commandRequest()
	sessions, err := h.listAgySessions(commandReq)
	switch h.agyCardContext(req) {
	case agyCardContextUnauthorized:
		return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
	case agyCardContextStale:
		return agyCardSnapshotResult{status: agyCardSnapshotExpired}
	}
	if err != nil {
		log.Printf("[agy] 读取会话列表失败: %v", err)
		return agyCardSnapshotResult{status: agyCardSnapshotListError, err: err}
	}
	visible := agyVisibleSessionsForWorkspace(req.binding.WorkspaceRoot, sessions)
	choices := make([]platform.Choice, 0, len(visible))
	for index, session := range visible {
		sessionID := strings.TrimSpace(session.ID)
		if sessionID == "" {
			continue
		}
		label := feishuIndexedChoiceLabel(index, agyFeishuSessionTitle(session))
		if agySessionIsCurrent(req.binding, session) {
			label += "（当前）"
		}
		choices = append(choices, platform.Choice{ID: "/agy switch " + sessionID, Label: label})
	}
	switch h.agyCardContext(req) {
	case agyCardContextUnauthorized:
		return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
	case agyCardContextStale:
		return agyCardSnapshotResult{status: agyCardSnapshotExpired}
	}
	snapshot := h.feishuNavSnapshots.issue(scope, choices)
	return agyCardSnapshotResult{choices: choices, snapshot: snapshot, status: agyCardSnapshotOK}
}

func (h *Handler) sendAgyWorkspaceCard(req agyFeishuCardRequest) bool {
	if h.agyCardContext(req) == agyCardContextUnauthorized {
		return true
	}
	scope := req.scope(feishuNavigationSectionWorkspaces)
	result := h.loadAgyWorkspaceSnapshot(req, scope)
	switch result.status {
	case agyCardSnapshotUnauthorized:
		return true
	case agyCardSnapshotExpired:
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Agy 工作空间卡片已过期，请重新发送 /agy ls。")
		return true
	case agyCardSnapshotListError:
		sendPlatformText(req.ctx, req.reply, req.actorUserID, agyWorkspaceListErrorText(req, result.err))
		return true
	case agyCardSnapshotEmpty:
		sendPlatformText(req.ctx, req.reply, req.actorUserID, agyWorkspaceEmptyText(req))
		return true
	}
	if status := h.agyCardContext(req); status == agyCardContextUnauthorized {
		return true
	} else if status == agyCardContextStale {
		sendPlatformText(req.ctx, req.reply, req.actorUserID, "Agy 工作空间卡片已过期，请重新发送 /agy ls。")
		return true
	}
	visible, pageInfo := paginateFeishuChoices(result.choices, req.page)
	if req.clearAntigravityOnValid {
		h.clearAntigravityBinding(req.accountID, req.routeUserID)
	}
	for index := range visible {
		token := h.feishuWorkspaceChoices.issueForAccount(
			feishuWorkspaceChoiceAgy, req.accountID, req.actorUserID, req.bindingKey, visible[index].ID,
		)
		visible[index].ID = "/agy cd " + token
	}
	if strings.TrimSpace(h.agentConfiguredWorkspace(req.agentName)) != "" {
		visible = append(visible, feishuNavigationChoice("/agy new", "＋ 新建会话"))
	}
	if normalizeCodexWorkspaceRoot(req.binding.WorkspaceRoot) != "" {
		visible = append(visible, feishuNavigationChoice("/agy page sessions 1", "返回会话列表"))
	}
	visible = appendFeishuPageNavigation(visible, "/agy", feishuNavigationSectionWorkspaces, pageInfo, result.snapshot)
	visible = platformChoicesWithMetadata(visible, agyCardBindingMetadata(req.binding))
	visible = platformChoicesWithRoute(visible, req.choiceRoute)
	prompt := feishuPaginatedPrompt("Agy 工作空间\n请选择要进入的工作空间。", pageInfo)
	if err := req.reply.AskChoices(req.ctx, prompt, visible); err != nil {
		log.Printf("[handler] failed to send agy workspace choices: %v", err)
		return h.agyCardContext(req) == agyCardContextUnauthorized
	}
	return true
}

func (h *Handler) loadAgyWorkspaceSnapshot(req agyFeishuCardRequest, scope feishuNavigationSnapshotScope) agyCardSnapshotResult {
	if req.snapshot != "" {
		choices, ok := h.feishuNavSnapshots.load(req.snapshot, scope)
		if !ok {
			return agyCardSnapshotResult{status: agyCardSnapshotExpired}
		}
		switch h.agyCardContext(req) {
		case agyCardContextUnauthorized:
			return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
		case agyCardContextStale:
			return agyCardSnapshotResult{status: agyCardSnapshotExpired}
		default:
			return agyCardSnapshotResult{choices: choices, snapshot: req.snapshot, status: agyCardSnapshotOK}
		}
	}
	groups, err := h.agyWorkspaceGroups(req.commandRequest())
	switch h.agyCardContext(req) {
	case agyCardContextUnauthorized:
		return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
	case agyCardContextStale:
		return agyCardSnapshotResult{status: agyCardSnapshotExpired}
	}
	if err != nil {
		log.Printf("[agy] 读取工作空间失败: %v", err)
		return agyCardSnapshotResult{status: agyCardSnapshotListError, err: err}
	}
	if len(groups) == 0 {
		return agyCardSnapshotResult{status: agyCardSnapshotEmpty}
	}
	current := normalizeCodexWorkspaceRoot(req.binding.WorkspaceRoot)
	choices := make([]platform.Choice, 0, len(groups))
	for index, root := range groups {
		label := feishuIndexedChoiceLabel(index, shortCodexWorkspaceName(root))
		if normalizeCodexWorkspaceRoot(root) == current {
			label += "（当前）"
		}
		choices = append(choices, platform.Choice{ID: normalizeCodexWorkspaceRoot(root), Label: label})
	}
	switch h.agyCardContext(req) {
	case agyCardContextUnauthorized:
		return agyCardSnapshotResult{status: agyCardSnapshotUnauthorized}
	case agyCardContextStale:
		return agyCardSnapshotResult{status: agyCardSnapshotExpired}
	}
	snapshot := h.feishuNavSnapshots.issue(scope, choices)
	return agyCardSnapshotResult{choices: choices, snapshot: snapshot, status: agyCardSnapshotOK}
}

func agySessionListErrorText(req agyFeishuCardRequest, err error) string {
	return agyCardSwitchedPrefix(req) + "读取 Agy 会话列表失败：" + agyCardErrorText(err) + "\n请稍后发送 /agy ls。"
}

func agyWorkspaceListErrorText(req agyFeishuCardRequest, err error) string {
	return agyCardSwitchedPrefix(req) + "读取 Agy 工作空间失败：" + agyCardErrorText(err) + "\n请稍后发送 /agy ls。"
}

func agyWorkspaceEmptyText(req agyFeishuCardRequest) string {
	return agyCardSwitchedPrefix(req) + "当前没有可用的 Agy 工作空间。请先使用 /agy cd <路径> 选择工作空间，或发送 /agy new 新建会话。"
}

func agyCardSwitchedPrefix(req agyFeishuCardRequest) string {
	if switched := strings.TrimSpace(req.switchedReply); switched != "" {
		return switched + "\n"
	}
	return ""
}

func agyCardErrorText(err error) string {
	if err == nil {
		return "请稍后重试"
	}
	return friendlyAgentError(err)
}

// agyFeishuSessionTitle 从按钮标签中剥离本地路径与原协议百分号路径，避免进入卡片载荷。
func agyFeishuSessionTitle(session agent.ACPSessionEntry) string {
	title := strings.TrimSpace(session.Title)
	replacement := strings.TrimSpace(shortCodexWorkspaceName(session.LocalCwd))
	candidates := []string{
		strings.TrimSpace(session.LocalCwd),
		normalizeCodexWorkspaceRoot(session.LocalCwd),
		strings.TrimSpace(session.ProtocolCwd),
	}
	sort.SliceStable(candidates, func(i, j int) bool { return len(candidates[i]) > len(candidates[j]) })
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		title = strings.ReplaceAll(title, candidate, replacement)
	}
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		title = strings.TrimSpace(session.ID)
	}
	return title
}

// agyCardBindingMetadata 让飞书按钮绑定当前绑定 revision，防止过期卡片误切。
func agyCardBindingMetadata(binding agySessionBinding) map[string]string {
	metadata := map[string]string{
		agyBindingRevisionMetadataKey: strconv.FormatUint(binding.Revision, 10),
	}
	if sessionID := strings.TrimSpace(binding.SessionID); sessionID != "" {
		metadata[agySessionIDMetadataKey] = sessionID
	}
	return metadata
}
