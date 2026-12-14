package messaging

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	agyBindingRevisionMetadataKey = "agy_binding_revision"
	agySessionIDMetadataKey       = "agy_session_id"
	agyLatestReplyMaxRunes        = 6000
	agyLatestReplyTruncatedSuffix = "\n……（回复较长已截断）"
)

// formatAgyLatestReplyPreview 去掉首尾空白，并按 UTF-8 rune 边界限制长度。
func formatAgyLatestReplyPreview(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= agyLatestReplyMaxRunes {
		return text
	}
	return string(runes[:agyLatestReplyMaxRunes]) + agyLatestReplyTruncatedSuffix
}

// validateAgyCardMetadata 拒绝缺少目标或绑定已变化的过期 Agy 卡片。
func validateAgyCardMetadata(msg platform.IncomingMessage, binding agySessionBinding) bool {
	command := msg.RawCommand
	if command == nil || command.Action != "choice" {
		return true
	}
	expectedRevision := strings.TrimSpace(command.Value[agyBindingRevisionMetadataKey])
	if expectedRevision == "" {
		return false
	}
	revision, err := strconv.ParseUint(expectedRevision, 10, 64)
	if err != nil || revision != binding.Revision {
		return false
	}
	expectedSession := strings.TrimSpace(command.Value[agySessionIDMetadataKey])
	return expectedSession == "" || expectedSession == strings.TrimSpace(binding.SessionID)
}

// isAgySessionCommand 只识别明确的 Agy 控制子命令，避免抢占 `/agy <普通消息>`。
func isAgySessionCommand(trimmed string) bool {
	fields := strings.Fields(strings.TrimSpace(trimmed))
	if len(fields) < 2 || fields[0] != "/agy" {
		return false
	}
	switch fields[1] {
	case "ls", "pwd", "status", "new", "help":
		return len(fields) == 2
	case "cd":
		return len(fields) >= 2
	case "switch":
		return len(fields) == 2 || len(fields) == 3
	case "page":
		_, ok := parseAgyPage(fields)
		return ok
	default:
		index, ok := parseCodexListIndex(fields[1])
		return ok && index >= 0 && len(fields) == 2
	}
}

type agyPageRequest struct {
	Kind string
	Page int
}

func parseAgyPage(fields []string) (agyPageRequest, bool) {
	if len(fields) < 3 || fields[0] != "/agy" || fields[1] != "page" {
		return agyPageRequest{}, false
	}
	kind := feishuNavigationSectionSessions
	numberField := fields[2]
	if len(fields) == 4 {
		kind = strings.TrimSpace(fields[2])
		if kind != feishuNavigationSectionSessions && kind != feishuNavigationSectionWorkspaces {
			return agyPageRequest{}, false
		}
		numberField = fields[3]
	} else if len(fields) != 3 {
		return agyPageRequest{}, false
	}
	page, err := strconv.Atoi(numberField)
	if err != nil || page < 1 {
		return agyPageRequest{}, false
	}
	return agyPageRequest{Kind: kind, Page: page}, true
}

// handleAgySessionPlatformCommand 在私聊门禁后处理 `/agy` 控制命令。
func (h *Handler) handleAgySessionPlatformCommand(ctx context.Context, req platformCommandRequest, routeUserID string) bool {
	routeUserID = strings.TrimSpace(routeUserID)
	if routeUserID == "" {
		routeUserID = strings.TrimSpace(req.Message.UserID)
	}
	if !isAgyPrivateMessage(req.Message, routeUserID) {
		replyPlatformCommand(ctx, req, agyPrivateOnlyText)
		return true
	}
	configuredName, _, configured := h.configuredAgyAgentMeta()
	if !configured {
		replyPlatformCommand(ctx, req, "Agy Agent 当前不可用，请稍后重试。")
		return true
	}
	binding, _ := h.ensureAgySessions().bindingSnapshot(agyBindingKey(routeUserID, configuredName))
	if !validateAgyCardMetadata(req.Message, binding) {
		replyPlatformCommand(ctx, req, "该 Agy 会话卡片已过期，请重新发送 /agy ls。")
		return true
	}
	if !isAgyDeferredAntigravityClear(req.Message) {
		h.clearAntigravityBinding(req.Message.AccountID, routeUserID)
	}
	name, ag, err := h.agySessionAgent(ctx)
	if err != nil {
		replyPlatformCommand(ctx, req, "Agy Agent 当前不可用，请稍后重试。")
		return true
	}
	fields := strings.Fields(req.Trimmed)
	if h.trySendAgyFeishuCards(ctx, req, req.Message.UserID, routeUserID, name, ag, fields) {
		return true
	}
	authorizedIdentity, _ := req.Message.AuthorizedIdentity()
	commandReq := agySessionCommandRequest{
		ctx: ctx, actorUserID: req.Message.UserID, routeUserID: routeUserID,
		agentName: name, agent: ag, bindingKey: agyBindingKey(routeUserID, name),
		platformName: req.Message.Platform, accountID: req.Message.AccountID,
		authorizedIdentity: authorizedIdentity, fields: fields,
		trimmed: req.Trimmed,
	}
	if !h.agyCommandAuthorized(commandReq) {
		return true
	}
	reply := h.handleAgySessionCommand(commandReq)
	replyPlatformCommand(ctx, req, reply)
	return true
}

// isAgyDeferredAntigravityClear 让 token 与分页快照先通过验证，避免过期卡片误清桌面 /ag 绑定。
func isAgyDeferredAntigravityClear(msg platform.IncomingMessage) bool {
	command := msg.RawCommand
	if command == nil || command.Action != "choice" {
		return false
	}
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(command.Value["choice"])))
	if len(fields) < 2 || fields[0] != "/agy" {
		return false
	}
	switch fields[1] {
	case "cd":
		return len(fields) == 3 && isFeishuWorkspaceChoiceToken(fields[2])
	case "page":
		return strings.TrimSpace(command.Value[platform.ChoiceMetadataNavigationSnapshot]) != ""
	default:
		return false
	}
}

type agySessionCommandRequest struct {
	ctx                context.Context
	actorUserID        string
	routeUserID        string
	agentName          string
	agent              agent.Agent
	bindingKey         string
	platformName       platform.PlatformName
	accountID          string
	authorizedIdentity string
	fields             []string
	trimmed            string
}

func (h *Handler) agySessionAgent(ctx context.Context) (string, agent.Agent, error) {
	name, _, ok := h.configuredAgyAgentMeta()
	if !ok {
		return "", nil, fmt.Errorf("当前没有配置 agy agent")
	}
	ag, err := h.getAgent(ctx, name)
	if err != nil {
		return "", nil, fmt.Errorf("agy agent 不可用: %w", err)
	}
	if !isAgyACPAgent(name, ag) {
		return "", nil, fmt.Errorf("当前 Agent 不是 Agy ACP")
	}
	return name, ag, nil
}

func (h *Handler) handleAgySessionCommand(req agySessionCommandRequest) string {
	if len(req.fields) < 2 {
		return buildAgySessionHelpText()
	}
	switch req.fields[1] {
	case "help":
		return buildAgySessionHelpText()
	case "ls":
		return h.renderAgySessionListText(req, 1)
	case "page":
		page, ok := parseAgyPage(req.fields)
		if !ok {
			return "用法: /agy page <页码> 或 /agy page sessions|workspaces <页码>"
		}
		if page.Kind == feishuNavigationSectionWorkspaces {
			return h.renderAgyWorkspaceListText(req, page.Page)
		}
		return h.renderAgySessionListText(req, page.Page)
	case "pwd":
		return h.renderAgyPwd(req)
	case "cd":
		target := agyCommandRest(req.trimmed, "cd")
		if target == "" {
			return "用法: /agy cd <编号|名称|路径|..>"
		}
		reply, _ := h.handleAgyCd(req, target)
		return reply
	case "new":
		return h.handleAgyNew(req)
	case "switch":
		if len(req.fields) != 3 {
			return "用法: /agy switch <编号|sessionId>"
		}
		return h.handleAgySwitch(req, req.fields[2])
	case "status":
		return h.renderAgyStatus(req)
	default:
		if index, ok := parseCodexListIndex(req.fields[1]); ok && index >= 0 && len(req.fields) == 2 {
			return h.handleAgySwitch(req, req.fields[1])
		}
		return buildAgySessionHelpText()
	}
}

// agyCommandRest 返回 `/agy <subcommand>` 之后保留内部空格的参数。
func agyCommandRest(trimmed string, subcommand string) string {
	trimmed = strings.TrimSpace(trimmed)
	if !strings.HasPrefix(trimmed, "/agy") {
		return ""
	}
	rest := strings.TrimSpace(trimmed[len("/agy"):])
	if rest == subcommand {
		return ""
	}
	if !strings.HasPrefix(rest, subcommand+" ") {
		return ""
	}
	return strings.TrimSpace(rest[len(subcommand):])
}

func (h *Handler) agySessionBinding(req agySessionCommandRequest) (agySessionBinding, bool) {
	return h.ensureAgySessions().bindingSnapshot(req.bindingKey)
}

func (h *Handler) agySessionAgentAdapter(req agySessionCommandRequest) (agent.AgyACPSessionAgent, bool) {
	sessionAgent, ok := req.agent.(agent.AgyACPSessionAgent)
	return sessionAgent, ok
}

func (h *Handler) agyWorkspaceRoot(req agySessionCommandRequest) string {
	if binding, ok := h.agySessionBinding(req); ok {
		return normalizeCodexWorkspaceRoot(binding.WorkspaceRoot)
	}
	return ""
}

func (h *Handler) agyActiveTask(req agySessionCommandRequest) bool {
	key := h.agentExecutionKeyForRoute(req.routeUserID, req.routeUserID, req.agentName, req.agent)
	_, active := h.activeTask(key)
	return active
}

func (h *Handler) listAgySessions(req agySessionCommandRequest) ([]agent.ACPSessionEntry, error) {
	sessions, err := h.listAgySessionsRaw(req)
	if err != nil {
		return nil, err
	}
	hidden := h.workspaceRegistrySnapshot(req.agentName)
	filtered := make([]agent.ACPSessionEntry, 0, len(sessions))
	for _, session := range sessions {
		if hidden.IsHidden(session.LocalCwd) || hidden.IsSessionHidden(session.ID) {
			continue
		}
		filtered = append(filtered, session)
	}
	return filtered, nil
}

func (h *Handler) listAgySessionsRaw(req agySessionCommandRequest) ([]agent.ACPSessionEntry, error) {
	sessionAgent, ok := h.agySessionAgentAdapter(req)
	if !ok {
		return nil, fmt.Errorf("当前 Agy Agent 不支持会话列表")
	}
	return sessionAgent.ListAgySessions(req.ctx)
}

// agyVisibleSessionsForWorkspace 使用调用方已捕获的工作空间过滤，避免绑定被删后退化为全目录。
func agyVisibleSessionsForWorkspace(workspaceRoot string, sessions []agent.ACPSessionEntry) []agent.ACPSessionEntry {
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	visible := make([]agent.ACPSessionEntry, 0, len(sessions))
	for _, session := range sessions {
		if workspaceRoot != "" && normalizeCodexWorkspaceRoot(session.LocalCwd) != workspaceRoot {
			continue
		}
		visible = append(visible, session)
	}
	return agySortedSessions(visible)
}

func agySortedSessions(sessions []agent.ACPSessionEntry) []agent.ACPSessionEntry {
	visible := append([]agent.ACPSessionEntry(nil), sessions...)
	sort.SliceStable(visible, func(i, j int) bool {
		left, right := agySessionUpdatedAt(visible[i].UpdatedAt), agySessionUpdatedAt(visible[j].UpdatedAt)
		if left.Equal(right) {
			return visible[i].ID < visible[j].ID
		}
		return left.After(right)
	})
	return visible
}

func agySessionUpdatedAt(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, strings.TrimSpace(value)); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func (h *Handler) renderAgySessionListText(req agySessionCommandRequest, page int) string {
	workspaceRoot := normalizeCodexWorkspaceRoot(h.agyWorkspaceRoot(req))
	if workspaceRoot == "" {
		return h.renderAgyWorkspaceListText(req, page)
	}
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "agy"); err != nil {
		return err.Error()
	}
	sessions, err := h.listAgySessions(req)
	if err != nil {
		return "读取 Agy 会话列表失败：" + friendlyAgentError(err)
	}
	visible := agyVisibleSessionsForWorkspace(workspaceRoot, sessions)
	if len(visible) == 0 {
		return "当前工作空间没有 Agy 会话。发送 /agy new 新建，或用 /agy cd <路径> 切换工作空间。"
	}
	pageSize := 10
	totalPages := (len(visible) + pageSize - 1) / pageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if end > len(visible) {
		end = len(visible)
	}
	binding, _ := h.agySessionBinding(req)
	lines := []string{fmt.Sprintf("Agy 会话 · %s（第 %d/%d 页）", workspaceRoot, page, totalPages)}
	for index := start; index < end; index++ {
		session := visible[index]
		label := firstNonBlank(session.Title, session.ID)
		if agySessionIsCurrent(binding, session) {
			label += "（当前）"
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s", index+1, label, agySessionUpdatedLabel(session)))
	}
	lines = append(lines, "用 /agy <编号> 或 /agy switch <编号|sessionId> 切换，/agy page <页码> 翻页。")
	return wechatCommandText(lines...)
}

func agySessionUpdatedLabel(session agent.ACPSessionEntry) string {
	updated := agySessionUpdatedAt(session.UpdatedAt)
	if updated.IsZero() {
		return "未知时间"
	}
	return updated.Local().Format("2006-01-02 15:04")
}

func agySessionIsCurrent(binding agySessionBinding, session agent.ACPSessionEntry) bool {
	return binding.State == agyBindingBound && binding.SessionID == session.ID
}

func (h *Handler) renderAgyWorkspaceListText(req agySessionCommandRequest, page int) string {
	groups, err := h.agyWorkspaceGroups(req)
	if err != nil {
		return "读取 Agy 工作空间失败：" + friendlyAgentError(err)
	}
	if len(groups) == 0 {
		return "当前没有可用的 Agy 工作空间。发送 /agy cd <路径> 选择工作空间。"
	}
	pageSize := 10
	totalPages := (len(groups) + pageSize - 1) / pageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if end > len(groups) {
		end = len(groups)
	}
	lines := []string{fmt.Sprintf("Agy 工作空间（第 %d/%d 页）", page, totalPages)}
	for index := start; index < end; index++ {
		lines = append(lines, fmt.Sprintf("%d. %s", index+1, agyWorkspaceLabel(groups[index])))
	}
	lines = append(lines, "用 /agy cd <编号|名称|路径|..> 切换。")
	return wechatCommandText(lines...)
}

func agyWorkspaceLabel(root string) string {
	base := filepath.Base(root)
	if strings.TrimSpace(base) == "" || base == "." || base == string(filepath.Separator) {
		return root
	}
	return base + " · " + root
}

func (h *Handler) agyWorkspaceGroups(req agySessionCommandRequest) ([]string, error) {
	sessions, err := h.listAgySessions(req)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	roots := make([]string, 0)
	add := func(root string) {
		root = normalizeCodexWorkspaceRoot(strings.TrimSpace(root))
		if root == "" {
			return
		}
		if _, exists := seen[root]; exists {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	for _, session := range sessions {
		add(session.LocalCwd)
	}
	add(h.agyWorkspaceRoot(req))
	add(h.agentConfiguredWorkspace(req.agentName))
	hidden := h.workspaceRegistrySnapshot(req.agentName)
	visible := make([]string, 0, len(roots))
	for _, root := range roots {
		if hidden.IsHidden(root) {
			continue
		}
		visible = append(visible, root)
	}
	sort.Strings(visible)
	return visible, nil
}

func (h *Handler) findAgyWorkspaceTarget(req agySessionCommandRequest, target string) (string, error) {
	target = strings.TrimSpace(target)
	groups, err := h.agyWorkspaceGroups(req)
	if err != nil {
		return "", err
	}
	if index, ok := parseCodexListIndex(target); ok {
		if index < 0 || index >= len(groups) {
			return "", fmt.Errorf("工作空间编号不存在，请先发送 /agy ls 查看。")
		}
		return groups[index], nil
	}
	for _, root := range groups {
		if strings.EqualFold(filepath.Base(root), target) || normalizeCodexWorkspaceRoot(root) == normalizeCodexWorkspaceRoot(target) {
			return root, nil
		}
	}
	// 目标解析必须覆盖已隐藏目录，随后由 hiddenWorkspaceError 明确拒绝，
	// 不能把隐藏目录误报成路径不存在。
	if raw, rawErr := h.listAgySessionsRaw(req); rawErr == nil {
		for _, session := range raw {
			root := normalizeCodexWorkspaceRoot(session.LocalCwd)
			if strings.EqualFold(filepath.Base(root), target) || root == normalizeCodexWorkspaceRoot(target) {
				return root, nil
			}
		}
	}
	resolved, err := resolveCwdPath(target)
	if err != nil {
		return "", err
	}
	return normalizeCodexWorkspaceRoot(resolved), nil
}

// handleAgyCd 返回包含会话列表的文本结果，保持文本命令原有行为。
func (h *Handler) handleAgyCd(req agySessionCommandRequest, target string) (string, bool) {
	return h.executeAgyCd(req, target, true)
}

// executeAgyCd 提交工作空间切换；renderList=false 供飞书卡片避免重复查询会话目录。
func (h *Handler) executeAgyCd(req agySessionCommandRequest, target string, renderList bool) (string, bool) {
	unlock := h.lockAgentExecution(agyBindingExecutionKey(req.bindingKey))
	defer unlock()
	if h.agyActiveTask(req) {
		return "当前 Agy 任务正在运行，请等待任务结束或先发送 /stop。", false
	}
	if !h.agyCommandAuthorized(req) {
		return agyAuthorizationRevokedText, false
	}
	meta := req.agyRouteMeta()
	if target == ".." {
		if _, err := h.ensureAgySessions().resetUnbound(meta); err != nil {
			return "保存 Agy 工作空间失败：" + friendlyAgentError(err), false
		}
		h.clearAgyRuntimeSession(req)
		if !renderList {
			return "已返回 Agy 工作空间列表。", true
		}
		return h.renderAgyWorkspaceListText(req, 1), true
	}
	var workspaceRoot string
	if isFeishuWorkspaceChoiceToken(target) {
		root, ok := h.feishuWorkspaceChoices.consume(target, feishuWorkspaceChoiceAgy, req.actorUserID, req.bindingKey)
		if !ok {
			return "Agy 工作空间卡片已过期，请重新发送 /agy ls。", false
		}
		workspaceRoot = normalizeCodexWorkspaceRoot(root)
	} else {
		var err error
		workspaceRoot, err = h.findAgyWorkspaceTarget(req, target)
		if err != nil {
			return "切换 Agy 工作空间失败：" + friendlyAgentError(err), false
		}
	}
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "agy"); err != nil {
		return err.Error(), false
	}
	// 目录查询可能跨 RPC；提交新工作空间前再次复核授权。
	if !h.agyCommandAuthorized(req) {
		return agyAuthorizationRevokedText, false
	}
	if _, err := h.ensureAgySessions().ensureUnbound(meta, workspaceRoot); err != nil {
		return "保存 Agy 工作空间失败：" + friendlyAgentError(err), false
	}
	h.clearAgyRuntimeSession(req)
	if workspaceAg, ok := req.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(buildAgyConversationID(req.routeUserID, req.agentName), workspaceRoot)
	}
	reply := "已切换 Agy 工作空间：" + workspaceRoot
	if renderList {
		reply += "\n" + h.renderAgySessionListText(req, 1)
	}
	return reply, true
}

func (h *Handler) handleAgyNew(req agySessionCommandRequest) string {
	unlock := h.lockAgentExecution(agyBindingExecutionKey(req.bindingKey))
	defer unlock()
	if h.agyActiveTask(req) {
		return "当前 Agy 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	workspaceRoot := h.agyWorkspaceRoot(req)
	if workspaceRoot == "" {
		workspaceRoot = h.agentConfiguredWorkspace(req.agentName)
	}
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "agy"); err != nil {
		return err.Error()
	}
	return h.createAgySession(req, workspaceRoot)
}

func (h *Handler) createAgySession(req agySessionCommandRequest, workspaceRoot string) string {
	sessionAgent, ok := h.agySessionAgentAdapter(req)
	if !ok {
		return "当前 Agy Agent 不支持新建会话。"
	}
	if !h.agyCommandAuthorized(req) {
		return agyAuthorizationRevokedText
	}
	meta := req.agyRouteMeta()
	oldBinding, hadOldBinding := h.agySessionBinding(req)
	binding, err := h.ensureAgySessions().ensureUnbound(meta, workspaceRoot)
	if err != nil {
		return "保存 Agy 会话绑定失败：" + friendlyAgentError(err)
	}
	h.clearAgyRuntimeSession(req)
	conversationID := buildAgyConversationID(req.routeUserID, req.agentName)
	sessionID, err := sessionAgent.NewAgySession(req.ctx, conversationID, workspaceRoot)
	if err != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			"新建 Agy 会话失败："+friendlyAgentError(err))
	}
	if !h.agyCommandAuthorized(req) {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			agyAuthorizationRevokedText)
	}
	committedRevision, err := h.ensureAgySessions().commitBound(
		binding.BindingKey, binding.Revision, workspaceRoot, workspaceRoot, sessionID,
	)
	if err != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			"保存 Agy 会话绑定失败："+friendlyAgentError(err))
	}
	if err := h.ensureAgentSessions().Set(req.routeUserID, req.agentName); err != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, committedRevision, oldBinding, hadOldBinding,
			"保存窗口默认 Agent 失败："+friendlyAgentError(err))
	}
	return "已新建 Agy 会话：" + sessionID
}

// rollbackAgyBinding 仅在绑定仍处于预期 revision 时回滚，并显式报告回滚失败。
func (h *Handler) rollbackAgyBinding(
	bindingKey string,
	expectedRevision uint64,
	oldBinding agySessionBinding,
	existed bool,
	failure string,
) string {
	applied, err := h.ensureAgySessions().restoreBindingIfMatches(bindingKey, expectedRevision, oldBinding, existed)
	if err != nil {
		log.Printf("[agy] 回滚绑定失败 key=%q revision=%d: %v", bindingKey, expectedRevision, err)
		return failure + "；恢复原 Agy 绑定失败，请发送 /agy status 核查后重试。"
	}
	if !applied {
		return failure + "；绑定已被其他操作更新，请发送 /agy status 核查后重试。"
	}
	return failure
}

func (h *Handler) handleAgySwitch(req agySessionCommandRequest, target string) string {
	unlock := h.lockAgentExecution(agyBindingExecutionKey(req.bindingKey))
	defer unlock()
	if h.agyActiveTask(req) {
		return "当前 Agy 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	if !h.agyCommandAuthorized(req) {
		return agyAuthorizationRevokedText
	}
	sessions, err := h.listAgySessions(req)
	if err != nil {
		return "读取 Agy 会话列表失败：" + friendlyAgentError(err)
	}
	visible := agyVisibleSessionsForWorkspace(h.agyWorkspaceRoot(req), sessions)
	if _, isIndex := parseCodexListIndex(target); !isIndex {
		// sessionId 定位使用未过滤目录，以便命中隐藏会话时给出明确拒绝。
		raw, rawErr := h.listAgySessionsRaw(req)
		if rawErr != nil {
			return "读取 Agy 会话列表失败：" + friendlyAgentError(rawErr)
		}
		visible = agySortedSessions(raw)
	}
	selected, ok := h.resolveAgySwitchTarget(visible, target)
	if !ok {
		return "未找到 Agy 会话：" + target + "。请发送 /agy ls 查看。"
	}
	if err := h.hiddenWorkspaceError(req.agentName, selected.LocalCwd, "agy"); err != nil {
		return err.Error()
	}
	if err := h.hiddenSessionError(req.agentName, selected.ID, "agy"); err != nil {
		return err.Error()
	}
	sessionAgent, ok := h.agySessionAgentAdapter(req)
	if !ok {
		return "当前 Agy Agent 不支持切换会话。"
	}
	if !h.agyCommandAuthorized(req) {
		return agyAuthorizationRevokedText
	}
	meta := req.agyRouteMeta()
	oldBinding, hadOldBinding := h.agySessionBinding(req)
	binding, err := h.ensureAgySessions().ensureUnbound(meta, selected.LocalCwd)
	if err != nil {
		return "保存 Agy 会话绑定失败：" + friendlyAgentError(err)
	}
	h.clearAgyRuntimeSession(req)
	conversationID := buildAgyConversationID(req.routeUserID, req.agentName)
	var latestReply string
	var switchErr error
	if _, targetBusy := h.activeTask(agySessionExecutionKey(selected.ID)); !targetBusy {
		if historyAgent, ok := req.agent.(agent.AgyACPSessionHistoryAgent); ok {
			latestReply, switchErr = historyAgent.UseAgySessionWithLatestReply(
				req.ctx, conversationID, selected.ID,
			)
		} else {
			switchErr = sessionAgent.UseAgySession(req.ctx, conversationID, selected.ID)
		}
	} else {
		switchErr = sessionAgent.UseAgySession(req.ctx, conversationID, selected.ID)
	}
	if switchErr != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			"切换 Agy 会话失败："+friendlyAgentError(switchErr))
	}
	if !h.agyCommandAuthorized(req) {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			agyAuthorizationRevokedText)
	}
	committedRevision, err := h.ensureAgySessions().commitBound(
		binding.BindingKey, binding.Revision, selected.LocalCwd, selected.ProtocolCwd, selected.ID,
	)
	if err != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, binding.Revision, oldBinding, hadOldBinding,
			"保存 Agy 会话绑定失败："+friendlyAgentError(err))
	}
	if err := h.ensureAgentSessions().Set(req.routeUserID, req.agentName); err != nil {
		h.clearAgyRuntimeSession(req)
		return h.rollbackAgyBinding(binding.BindingKey, committedRevision, oldBinding, hadOldBinding,
			"保存窗口默认 Agent 失败："+friendlyAgentError(err))
	}
	reply := "已切换 Agy 会话：" + firstNonBlank(selected.Title, selected.ID)
	if preview := formatAgyLatestReplyPreview(latestReply); preview != "" {
		reply += "\n\n最近答复：\n" + preview
	}
	return reply
}

// agyCommandAuthorized 在 Agy 控制命令的 RPC 前后复核账号授权。
func (h *Handler) agyCommandAuthorized(req agySessionCommandRequest) bool {
	return h.agyRouteAuthorized(req.platformName, req.accountID, req.authorizedIdentity)
}

func (h *Handler) resolveAgySwitchTarget(sessions []agent.ACPSessionEntry, target string) (agent.ACPSessionEntry, bool) {
	target = strings.TrimSpace(target)
	if index, ok := parseCodexListIndex(target); ok {
		if index < 0 || index >= len(sessions) {
			return agent.ACPSessionEntry{}, false
		}
		return sessions[index], true
	}
	for _, session := range sessions {
		if session.ID == target {
			return session, true
		}
	}
	for _, session := range sessions {
		if session.Title == target {
			return session, true
		}
	}
	return agent.ACPSessionEntry{}, false
}

func (h *Handler) renderAgyPwd(req agySessionCommandRequest) string {
	binding, ok := h.agySessionBinding(req)
	if !ok || strings.TrimSpace(binding.WorkspaceRoot) == "" {
		return "Agy 当前未选择工作空间。发送 /agy ls 选择或 /agy cd <路径> 切换。"
	}
	lines := []string{"Agy 工作空间: " + binding.WorkspaceRoot, "绑定状态: " + string(binding.State)}
	if binding.SessionID != "" {
		lines = append(lines, "会话: "+binding.SessionID)
	}
	return wechatCommandText(lines...)
}

func (h *Handler) renderAgyStatus(req agySessionCommandRequest) string {
	binding, hasBinding := h.agySessionBinding(req)
	lines := []string{"Agy 状态"}
	if hasBinding {
		lines = append(lines,
			"绑定: "+string(binding.State),
			fmt.Sprintf("绑定 revision: %d", binding.Revision),
			"工作空间: "+firstNonBlank(binding.WorkspaceRoot, "(未选择)"),
		)
		if binding.SessionID != "" {
			lines = append(lines, "会话: "+binding.SessionID)
		}
	} else {
		lines = append(lines, "绑定: 未建立", "工作空间: (未选择)")
	}
	runtimeState := "空闲"
	if h.agyActiveTask(req) {
		runtimeState = "运行中"
	}
	lines = append(lines, "运行态: "+runtimeState)
	if control, ok := req.agent.(agent.AgyACPModelAgent); ok {
		if hasBinding && binding.State == agyBindingBound {
			if config, ok := control.AgySessionConfig(buildAgyConversationID(req.routeUserID, req.agentName)); ok {
				lines = append(lines,
					"当前会话模型: "+firstNonBlank(config.Model, "(未知)"),
					"当前会话思考强度: "+firstNonBlank(config.Effort, "(未知)"),
					"当前会话模式（只读）: "+firstNonBlank(config.Mode, "(未知)"),
				)
			}
		}
		defaults := control.AgyModelStatus()
		lines = append(lines,
			"新会话默认模型: "+firstNonBlank(defaults.Model, "(Agy 默认)"),
			"新会话默认思考强度: "+firstNonBlank(defaults.Effort, "(Agy 默认)"),
		)
	}
	return wechatCommandText(lines...)
}

func (req agySessionCommandRequest) agyRouteMeta() agyRouteMeta {
	return agyRouteMeta{
		RouteUserID: req.routeUserID, AgentName: req.agentName,
		Platform: string(req.platformName), AccountID: req.accountID,
		AuthorizedIdentity: req.authorizedIdentity,
	}
}

func (h *Handler) clearAgyRuntimeSession(req agySessionCommandRequest) {
	if sessionAgent, ok := h.agySessionAgentAdapter(req); ok {
		sessionAgent.ClearAgySession(buildAgyConversationID(req.routeUserID, req.agentName))
	}
}

type agyDefaultSessionResetRequest struct {
	actorUserID        string
	routeUserID        string
	agentName          string
	agent              agent.Agent
	authorizedIdentity string
	platform           platform.PlatformName
	accountID          string
	reply              platform.Replier
}

// resetDefaultAgySession 使用当前窗口工作空间新建并绑定 Agy 会话。
func (h *Handler) resetDefaultAgySession(ctx context.Context, req agyDefaultSessionResetRequest) string {
	h.clearAntigravityBinding(req.accountID, req.routeUserID)
	unlock := h.lockAgentExecution(agyBindingExecutionKey(agyBindingKey(req.routeUserID, req.agentName)))
	defer unlock()
	commandReq := agySessionCommandRequest{
		ctx: ctx, actorUserID: req.actorUserID, routeUserID: req.routeUserID,
		agentName: req.agentName, agent: req.agent, bindingKey: agyBindingKey(req.routeUserID, req.agentName),
		platformName: req.platform, accountID: req.accountID, authorizedIdentity: req.authorizedIdentity,
	}
	if h.agyActiveTask(commandReq) {
		return "当前 Agy 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	workspaceRoot := h.agyWorkspaceRoot(commandReq)
	if workspaceRoot == "" {
		workspaceRoot = h.agentConfiguredWorkspace(req.agentName)
	}
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "agy"); err != nil {
		return err.Error()
	}
	return h.createAgySession(commandReq, workspaceRoot)
}

func buildAgySessionHelpText() string {
	return wechatCommandText(
		"Agy 会话命令（仅私聊，独立于桌面 /ag）：",
		"/agy ls 查看当前工作空间会话或工作空间列表",
		"/agy <编号> 或 /agy switch <编号|sessionId> 切换会话",
		"/agy new 新建会话",
		"/agy cd <编号|名称|路径|..> 切换工作空间",
		"/agy pwd 查看当前工作空间与绑定",
		"/agy status 查看绑定、运行态与只读会话配置",
		"/agy page <页码> 或 /agy page sessions|workspaces <页码> 翻页",
		"/agy help 查看本帮助",
	)
}
