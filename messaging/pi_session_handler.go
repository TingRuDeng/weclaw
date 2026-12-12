package messaging

import (
	"context"
	"errors"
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

const piSessionMaxRenameRunes = 120

var (
	errPiSessionPathUnavailable = errors.New("Pi 会话路径不可用，请先发送 /pi ls 选择。")
	errPiSessionListUnavailable = errors.New("读取 Pi 会话列表失败，请稍后重试。")
)

// isPiSessionCommand 只识别带子命令的 `/pi`；单独的 `/pi` 仍用于切换默认 Agent。
func isPiSessionCommand(trimmed string) bool {
	fields := strings.Fields(strings.TrimSpace(trimmed))
	if len(fields) < 2 || fields[0] != "/pi" {
		return false
	}
	switch fields[1] {
	case "ls", "pwd", "status", "new", "help":
		return len(fields) == 2
	case "cd", "switch":
		return len(fields) <= 3
	case "rename", "compact":
		return true
	case "page":
		_, ok := parsePiPage(fields)
		return ok
	default:
		_, ok := parseCodexListIndex(fields[1])
		return ok && len(fields) == 2
	}
}

type piPageRequest struct {
	Kind string
	Page int
}

func parsePiPage(fields []string) (piPageRequest, bool) {
	if len(fields) < 3 || fields[0] != "/pi" || fields[1] != "page" {
		return piPageRequest{}, false
	}
	kind := feishuNavigationSectionSessions
	numberField := fields[2]
	if len(fields) == 4 {
		kind = strings.TrimSpace(fields[2])
		if kind != feishuNavigationSectionSessions && kind != feishuNavigationSectionWorkspaces {
			return piPageRequest{}, false
		}
		numberField = fields[3]
	} else if len(fields) != 3 {
		return piPageRequest{}, false
	}
	page, err := strconv.Atoi(numberField)
	if err != nil || page < 1 {
		return piPageRequest{}, false
	}
	return piPageRequest{Kind: kind, Page: page}, true
}

// handlePiSessionPlatformCommand 处理 `/pi` 会话命令；旧 pi-acp 仅返回兼容提示。
func (h *Handler) handlePiSessionPlatformCommand(ctx context.Context, req platformCommandRequest, routeUserID string) bool {
	actorUserID := strings.TrimSpace(req.Message.UserID)
	routeUserID = strings.TrimSpace(routeUserID)
	if routeUserID == "" {
		routeUserID = actorUserID
	}
	if _, agentType, ok := h.configuredPiAgentMeta(); ok && !strings.EqualFold(agentType, "pi_rpc") {
		replyPlatformCommand(ctx, req, "当前 pi 使用 ACP 兼容模式，无法执行 "+req.Trimmed+"。请将配置中的类型改为 pi_rpc（例如配置 agents.pi.type=\"pi_rpc\"），即可使用完整 /pi 会话与模型管理命令；现有 pi-acp 对话不受影响。")
		return true
	}
	name, ag, err := h.piSessionAgent(ctx)
	if err != nil {
		replyPlatformCommand(ctx, req, "Pi Agent 当前不可用，请稍后重试。")
		return true
	}
	if !isPiRPCAgent(name, ag) {
		replyPlatformCommand(ctx, req, "当前 pi 使用 ACP 兼容模式，无法执行 "+req.Trimmed+"。请将配置中的类型改为 pi_rpc（例如配置 agents.pi.type=\"pi_rpc\"），即可使用完整 /pi 会话与模型管理命令；现有 pi-acp 对话不受影响。")
		return true
	}
	bindingKey := piBindingKey(routeUserID, name)
	binding, _ := h.ensurePiSessions().bindingSnapshot(bindingKey)
	if !h.validatePiCardMetadata(req.Message, binding) {
		replyPlatformCommand(ctx, req, "该 Pi 会话卡片已过期，请重新发送 /pi ls。")
		return true
	}
	fields := strings.Fields(req.Trimmed)
	if h.trySendPiFeishuCards(ctx, req, actorUserID, routeUserID, name, ag, fields) {
		return true
	}
	authorizedIdentity, _ := req.Message.AuthorizedIdentity()
	reply := h.handlePiSessionCommand(piSessionCommandRequest{
		ctx: ctx, actorUserID: actorUserID, routeUserID: routeUserID,
		agentName: name, agent: ag, bindingKey: bindingKey,
		platformName: req.Message.Platform, accountID: req.Message.AccountID,
		authorizedIdentity: authorizedIdentity, fields: fields,
	})
	replyPlatformCommand(ctx, req, reply)
	return true
}

type piSessionCommandRequest struct {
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
}

func (h *Handler) handlePiSessionCommand(req piSessionCommandRequest) string {
	if len(req.fields) < 2 {
		return buildPiSessionHelpText()
	}
	switch req.fields[1] {
	case "help":
		return buildPiSessionHelpText()
	case "ls":
		return h.renderPiSessionListText(req, 1)
	case "page":
		page, ok := parsePiPage(req.fields)
		if !ok {
			return "用法: /pi page <页码> 或 /pi page sessions|workspaces <页码>"
		}
		if page.Kind == feishuNavigationSectionWorkspaces {
			return h.renderPiWorkspaceListText(req)
		}
		return h.renderPiSessionListText(req, page.Page)
	case "pwd":
		return h.renderPiPwd(req)
	case "cd":
		if len(req.fields) != 3 {
			return "用法: /pi cd <编号|名称|路径|..>"
		}
		return h.handlePiCd(req, req.fields[2])
	case "new":
		return h.handlePiNew(req)
	case "switch":
		if len(req.fields) != 3 {
			return "用法: /pi switch <编号|ID|路径>"
		}
		return h.handlePiSwitch(req, req.fields[2])
	case "rename":
		return h.handlePiRename(req)
	case "compact":
		return h.handlePiCompact(req)
	case "status":
		return h.renderPiStatus(req)
	default:
		if _, ok := parseCodexListIndex(req.fields[1]); ok && len(req.fields) == 2 {
			return h.handlePiSwitch(req, req.fields[1])
		}
		return buildPiSessionHelpText()
	}
}

// configuredPiAgentMeta 只读取配置元数据，避免仅为兼容提示启动 pi-acp。
func (h *Handler) configuredPiAgentMeta() (string, string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, meta := range h.agentMetas {
		if meta.Name == "pi" || meta.Type == "pi_rpc" {
			return meta.Name, meta.Type, true
		}
	}
	if ag, ok := h.agents["pi"]; ok {
		return "pi", ag.Info().Type, true
	}
	return "", "", false
}

func (h *Handler) piSessionAgent(ctx context.Context) (string, agent.Agent, error) {
	h.mu.RLock()
	var name string
	if _, ok := h.agents["pi"]; ok {
		name = "pi"
	} else if strings.TrimSpace(h.defaultName) != "" {
		if ag, exists := h.agents[h.defaultName]; exists && ag.Info().Type == "pi_rpc" {
			name = h.defaultName
		}
	}
	if name == "" {
		for _, meta := range h.agentMetas {
			if meta.Name == "pi" || meta.Type == "pi_rpc" {
				name = meta.Name
				break
			}
		}
	}
	h.mu.RUnlock()
	if name == "" {
		return "", nil, fmt.Errorf("当前没有配置 pi agent")
	}
	ag, err := h.getAgent(ctx, name)
	if err != nil {
		return "", nil, fmt.Errorf("pi agent 不可用: %w", err)
	}
	return name, ag, nil
}

func (h *Handler) piSessionBinding(req piSessionCommandRequest) (piSessionBinding, bool) {
	return h.ensurePiSessions().bindingSnapshot(req.bindingKey)
}

func (h *Handler) piSessionAgentAdapter(req piSessionCommandRequest) (agent.PiRPCSessionAgent, bool) {
	sessionAgent, ok := req.agent.(agent.PiRPCSessionAgent)
	return sessionAgent, ok
}

func (h *Handler) piWorkspaceRoot(req piSessionCommandRequest) string {
	if binding, ok := h.piSessionBinding(req); ok && strings.TrimSpace(binding.WorkspaceRoot) != "" {
		return binding.WorkspaceRoot
	}
	return h.piWorkspaceRootForRoute(req.routeUserID, req.agentName, req.agent)
}

func (h *Handler) piActiveTask(req piSessionCommandRequest) bool {
	key := h.agentExecutionKeyForRoute(req.routeUserID, req.routeUserID, req.agentName, req.agent)
	_, active := h.activeTask(key)
	return active
}

func (h *Handler) listPiSessions(req piSessionCommandRequest) ([]agent.PiRPCSessionSummary, error) {
	sessions, err := h.listPiSessionsRaw(req)
	if err != nil {
		return nil, err
	}
	hidden := h.workspaceRegistrySnapshot(req.agentName)
	filtered := make([]agent.PiRPCSessionSummary, 0, len(sessions))
	for _, session := range sessions {
		if session.SessionID != "" && hidden.IsSessionHidden(session.SessionID) {
			continue
		}
		filtered = append(filtered, session)
	}
	return filtered, nil
}

func (h *Handler) listPiSessionsRaw(req piSessionCommandRequest) ([]agent.PiRPCSessionSummary, error) {
	sessionAgent, ok := h.piSessionAgentAdapter(req)
	if !ok {
		return nil, fmt.Errorf("当前 Pi Agent 不支持会话列表")
	}
	return sessionAgent.ListPiSessions(h.piWorkspaceRoot(req))
}

func (h *Handler) renderPiSessionListText(req piSessionCommandRequest, page int) string {
	if err := h.hiddenWorkspaceError(req.agentName, h.piWorkspaceRoot(req), "pi"); err != nil {
		return err.Error()
	}
	sessions, err := h.listPiSessions(req)
	if err != nil {
		return "读取 Pi 会话列表失败：" + friendlyAgentError(err)
	}
	if len(sessions) == 0 {
		return "当前工作空间没有 Pi 会话。发送 /pi new 新建，或用 /pi cd <路径> 切换工作空间。"
	}
	pageSize := 10
	totalPages := (len(sessions) + pageSize - 1) / pageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if end > len(sessions) {
		end = len(sessions)
	}
	binding, _ := h.piSessionBinding(req)
	lines := []string{fmt.Sprintf("Pi 会话 · %s（第 %d/%d 页）", shortCodexWorkspaceName(h.piWorkspaceRoot(req)), page, totalPages)}
	for index := start; index < end; index++ {
		session := sessions[index]
		label := piSessionSummaryLabel(session)
		if piSessionIsCurrent(binding, session) {
			label += "（当前）"
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s", index+1, label, piSessionUpdatedLabel(session)))
	}
	lines = append(lines, "用 /pi switch <编号|ID> 切换，/pi page <页码> 翻页。")
	return wechatCommandText(lines...)
}

func piSessionSummaryLabel(session agent.PiRPCSessionSummary) string {
	if name := strings.TrimSpace(session.Name); name != "" {
		return name
	}
	if preview := strings.TrimSpace(session.Preview); preview != "" {
		return preview
	}
	if id := strings.TrimSpace(session.SessionID); id != "" {
		return id
	}
	return filepath.Base(session.SessionFile)
}

func piSessionUpdatedLabel(session agent.PiRPCSessionSummary) string {
	if session.UpdatedAt.IsZero() {
		return "未知时间"
	}
	return session.UpdatedAt.Local().Format("2006-01-02 15:04")
}

func piSessionIsCurrent(binding piSessionBinding, session agent.PiRPCSessionSummary) bool {
	if binding.State != piBindingBound {
		return false
	}
	if strings.TrimSpace(binding.SessionID) != "" && binding.SessionID == session.SessionID {
		return true
	}
	return strings.TrimSpace(binding.SessionPath) != "" && filepath.Clean(binding.SessionPath) == filepath.Clean(session.SessionFile)
}

func (h *Handler) renderPiPwd(req piSessionCommandRequest) string {
	workspaceRoot := h.piWorkspaceRoot(req)
	hidden := h.workspaceRegistrySnapshot(req.agentName).IsHidden(workspaceRoot)
	lines := []string{"工作空间: " + workspaceRoot}
	if binding, ok := h.piSessionBinding(req); ok {
		lines = append(lines, "绑定状态: "+string(binding.State))
		if binding.SessionID != "" {
			lines = append(lines, "会话: "+binding.SessionID)
		}
	} else {
		lines = append(lines, "绑定状态: 未建立")
	}
	if hidden {
		lines = append(lines, "导航状态: 已隐藏（请发送 /pi ls 重新选择或 /pi cd <路径>）")
	}
	return wechatCommandText(lines...)
}

func (h *Handler) renderPiStatus(req piSessionCommandRequest) string {
	workspaceRoot := h.piWorkspaceRoot(req)
	binding, hasBinding := h.piSessionBinding(req)
	lines := []string{"Pi 状态", "工作空间: " + workspaceRoot}
	if hasBinding {
		lines = append(lines, "绑定: "+string(binding.State), fmt.Sprintf("绑定 revision: %d", binding.BindingRevision))
	}
	if hasBinding && binding.State == piBindingBound {
		conversationID := buildPiConversationID(req.routeUserID, req.agentName, workspaceRoot)
		if sessionAgent, ok := h.piSessionAgentAdapter(req); ok {
			statusCtx, cancel := context.WithTimeout(req.ctx, 5*time.Second)
			state, err := sessionAgent.PiSessionState(statusCtx, conversationID)
			cancel()
			if err == nil {
				lines = append(lines, piSessionStateLines(state)...)
				return wechatCommandText(lines...)
			}
			lines = append(lines, "实时状态不可用："+friendlyAgentError(err))
		}
	}
	model, thinking := piModelDefaults(req.agent)
	if model == "" {
		model = "(未配置)"
	} else {
		model = displayPiModel(model)
	}
	if thinking == "" {
		thinking = "(未配置)"
	}
	lines = append(lines, "模型: "+model, "思考深度: "+thinking)
	if hasBinding {
		if binding.SessionID != "" {
			lines = append(lines, "会话: "+binding.SessionID)
		}
		if binding.SessionPath != "" {
			lines = append(lines, "会话文件: "+filepath.Base(binding.SessionPath))
		}
	}
	return wechatCommandText(lines...)
}

func piSessionStateLines(state agent.PiRPCSessionState) []string {
	lines := []string{"模型: " + displayPiModel(providerModelID(state.ModelProvider, state.ModelID))}
	if state.ModelName != "" {
		lines = append(lines, "模型名称: "+state.ModelName)
	}
	lines = append(lines, "思考深度: "+firstNonBlank(state.ThinkingLevel, "(未知)"))
	if state.SessionName != "" {
		lines = append(lines, "会话名称: "+state.SessionName)
	}
	lines = append(lines, "会话: "+firstNonBlank(state.SessionID, "(未知)"))
	lines = append(lines, fmt.Sprintf("消息数: %d", state.MessageCount))
	if state.PendingMessageCount > 0 {
		lines = append(lines, fmt.Sprintf("待处理消息: %d", state.PendingMessageCount))
	}
	runtimeState := "空闲"
	if state.IsStreaming {
		runtimeState = "运行中"
	}
	if state.IsCompacting {
		runtimeState += " · 压缩中"
	}
	lines = append(lines, "运行态: "+runtimeState)
	return lines
}

func providerModelID(provider string, modelID string) string {
	if strings.TrimSpace(provider) == "" {
		return strings.TrimSpace(modelID)
	}
	if strings.TrimSpace(modelID) == "" {
		return strings.TrimSpace(provider)
	}
	return provider + "/" + modelID
}

func displayPiModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "(未配置)"
	}
	return strings.TrimSpace(model)
}

func piModelDefaults(ag agent.Agent) (string, string) {
	if control, ok := ag.(agent.PiRPCModelControlAgent); ok {
		return control.PiModelDefaults()
	}
	return "", ""
}

func (h *Handler) renderPiWorkspaceListText(req piSessionCommandRequest) string {
	groups := h.piWorkspaceGroups(req.agentName, req.routeUserID)
	if len(groups) == 0 {
		return "当前没有可用的 Pi 工作空间。"
	}
	current := h.piWorkspaceRoot(req)
	lines := []string{"Pi 工作空间"}
	for index, group := range groups {
		label := piWorkspaceGroupLabel(group)
		if normalizeCodexWorkspaceRoot(group.Root) == normalizeCodexWorkspaceRoot(current) {
			label += "（当前）"
		}
		lines = append(lines, fmt.Sprintf("%d. %s", index+1, label))
	}
	lines = append(lines, "用 /pi cd <编号|名称|路径|..> 切换。")
	return wechatCommandText(lines...)
}

type piWorkspaceGroup struct {
	Root string
}

func piWorkspaceGroupLabel(group piWorkspaceGroup) string {
	base := filepath.Base(group.Root)
	if strings.TrimSpace(base) == "" || base == "." || base == string(filepath.Separator) {
		return group.Root
	}
	return base + " · " + group.Root
}

func (h *Handler) piWorkspaceGroups(agentName string, routeUserID string) []piWorkspaceGroup {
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
	add(h.agentConfiguredWorkspace(agentName))
	if binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey(routeUserID, agentName)); ok {
		add(binding.WorkspaceRoot)
	}
	for _, entry := range h.workspaceRegistrySnapshot(agentName).Registered {
		add(entry.Root)
	}
	hidden := h.workspaceRegistrySnapshot(agentName)
	groups := make([]piWorkspaceGroup, 0, len(roots))
	for _, root := range roots {
		if hidden.IsHidden(root) {
			continue
		}
		groups = append(groups, piWorkspaceGroup{Root: root})
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Root < groups[j].Root })
	return groups
}

func (h *Handler) findPiWorkspaceTarget(req piSessionCommandRequest, target string) (string, error) {
	target = strings.TrimSpace(target)
	groups := h.piWorkspaceGroups(req.agentName, req.routeUserID)
	if index, ok := parseCodexListIndex(target); ok {
		if index < 0 || index >= len(groups) {
			return "", fmt.Errorf("工作空间编号不存在，请先发送 /pi ls 查看。")
		}
		return groups[index].Root, nil
	}
	for _, group := range groups {
		if strings.EqualFold(filepath.Base(group.Root), target) || normalizeCodexWorkspaceRoot(group.Root) == normalizeCodexWorkspaceRoot(target) {
			return group.Root, nil
		}
	}
	resolved, err := resolveCwdPath(target)
	if err != nil {
		return "", err
	}
	return normalizeCodexWorkspaceRoot(resolved), nil
}

func (h *Handler) handlePiCd(req piSessionCommandRequest, target string) string {
	if target == ".." {
		return h.renderPiWorkspaceListText(req)
	}
	if h.piActiveTask(req) {
		return "当前 Pi 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	if workspaceRoot, ok := h.consumePiWorkspaceCard(req, target); ok {
		return h.commitPiWorkspaceSwitch(req, workspaceRoot)
	}
	workspaceRoot, err := h.findPiWorkspaceTarget(req, target)
	if err != nil {
		return "切换 Pi 工作空间失败：" + friendlyAgentError(err)
	}
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "pi"); err != nil {
		return err.Error()
	}
	return h.commitPiWorkspaceSwitch(req, workspaceRoot)
}

func (h *Handler) consumePiWorkspaceCard(req piSessionCommandRequest, target string) (string, bool) {
	if !isFeishuWorkspaceChoiceToken(target) {
		return "", false
	}
	workspaceRoot, ok := h.feishuWorkspaceChoices.consume(target, feishuWorkspaceChoicePi, req.actorUserID, req.bindingKey)
	if !ok {
		return "", false
	}
	return normalizeCodexWorkspaceRoot(workspaceRoot), true
}

func (h *Handler) commitPiWorkspaceSwitch(req piSessionCommandRequest, workspaceRoot string) string {
	workspaceRoot = normalizeCodexWorkspaceRoot(workspaceRoot)
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "pi"); err != nil {
		return err.Error()
	}
	oldConversationID := buildPiConversationID(req.routeUserID, req.agentName, h.piWorkspaceRoot(req))
	meta := piRouteMeta{
		RouteUserID: req.routeUserID, AgentName: req.agentName,
		Platform: string(req.platformName), AccountID: req.accountID,
		AuthorizedIdentity: req.authorizedIdentity,
	}
	if _, err := h.ensurePiSessions().setWorkspaceSnapshot(meta, workspaceRoot); err != nil {
		return "保存 Pi 工作空间失败：" + friendlyAgentError(err)
	}
	if workspaceAg, ok := req.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(buildPiConversationID(req.routeUserID, req.agentName, workspaceRoot), workspaceRoot)
	}
	if sessionAgent, ok := h.piSessionAgentAdapter(req); ok && oldConversationID != "" {
		sessionAgent.ClearPiSession(oldConversationID)
	}
	_, _ = h.ensureWorkspaceRegistry().Add(req.agentName, workspaceRoot)
	return "已切换 Pi 工作空间：" + workspaceRoot + "\n" + h.renderPiSessionListText(req, 1)
}

func (h *Handler) handlePiNew(req piSessionCommandRequest) string {
	if h.piActiveTask(req) {
		return "当前 Pi 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	workspaceRoot := h.piWorkspaceRoot(req)
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "pi"); err != nil {
		return err.Error()
	}
	sessionAgent, ok := h.piSessionAgentAdapter(req)
	if !ok {
		return "当前 Pi Agent 不支持新建会话。"
	}
	conversationID := buildPiConversationID(req.routeUserID, req.agentName, workspaceRoot)
	if workspaceAg, ok := req.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, workspaceRoot)
	}
	state, err := sessionAgent.NewPiSession(req.ctx, conversationID)
	if err != nil {
		return "新建 Pi 会话失败：" + friendlyAgentError(err)
	}
	meta := piRouteMeta{
		RouteUserID: req.routeUserID, AgentName: req.agentName,
		Platform: string(req.platformName), AccountID: req.accountID,
		AuthorizedIdentity: req.authorizedIdentity,
	}
	binding, err := h.ensurePiSessions().markPendingNew(meta, workspaceRoot)
	if err != nil {
		return "保存 Pi 会话绑定失败：" + friendlyAgentError(err)
	}
	if strings.TrimSpace(state.SessionFile) != "" {
		if err := h.ensurePiSessions().commitBoundSession(binding.BindingKey, binding.BindingRevision, workspaceRoot, state.SessionFile, state.SessionID); err != nil {
			return "保存 Pi 会话绑定失败：" + friendlyAgentError(err)
		}
	}
	reply := "已新建 Pi 会话"
	if state.SessionID != "" {
		reply += "：" + state.SessionID
	}
	return reply
}

func (h *Handler) handlePiSwitch(req piSessionCommandRequest, target string) string {
	if h.piActiveTask(req) {
		return "当前 Pi 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	workspaceRoot := h.piWorkspaceRoot(req)
	if err := h.hiddenWorkspaceError(req.agentName, workspaceRoot, "pi"); err != nil {
		return err.Error()
	}
	sessionAgent, ok := h.piSessionAgentAdapter(req)
	if !ok {
		return "当前 Pi Agent 不支持切换会话。"
	}
	if _, err := h.ensurePiSessions().ensureWorkspaceBindingSnapshot(req.piRouteMeta(), workspaceRoot); err != nil {
		return "保存 Pi 会话绑定失败：" + friendlyAgentError(err)
	}
	sessionPath, sessionID, err := h.resolvePiSwitchTarget(req, workspaceRoot, target)
	if err != nil {
		if errors.Is(err, errPiSessionPathUnavailable) || errors.Is(err, errPiSessionListUnavailable) {
			return err.Error()
		}
		return "切换 Pi 会话失败：" + friendlyAgentError(err)
	}
	if err := h.hiddenSessionError(req.agentName, sessionID, "pi"); err != nil {
		return err.Error()
	}
	conversationID := buildPiConversationID(req.routeUserID, req.agentName, workspaceRoot)
	if workspaceAg, ok := req.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, workspaceRoot)
	}
	state, err := sessionAgent.SwitchPiSession(req.ctx, conversationID, sessionPath)
	if err != nil {
		log.Printf("[pi] 切换会话失败 conversation=%q: %v", conversationID, err)
		if errors.Is(err, agent.ErrPiRPCInvalidSession) || errors.Is(err, agent.ErrPiRPCWorkerUnusable) {
			return errPiSessionPathUnavailable.Error()
		}
		return "切换 Pi 会话失败：" + friendlyAgentError(err)
	}
	binding, ok := h.piSessionBinding(req)
	if !ok {
		return "切换 Pi 会话失败：当前窗口没有可更新的绑定。"
	}
	if err := h.ensurePiSessions().commitBoundSession(binding.BindingKey, binding.BindingRevision, workspaceRoot, state.SessionFile, state.SessionID); err != nil {
		return "切换 Pi 会话失败：" + friendlyAgentError(err)
	}
	return "已切换 Pi 会话：" + firstNonBlank(state.SessionName, state.SessionID, filepath.Base(state.SessionFile))
}

func (h *Handler) resolvePiSwitchTarget(req piSessionCommandRequest, workspaceRoot string, target string) (string, string, error) {
	target = strings.TrimSpace(target)
	if index, ok := parseCodexListIndex(target); ok {
		sessions, err := h.listPiSessions(req)
		if err != nil {
			log.Printf("[pi] 读取会话列表失败 workspace=%q: %v", workspaceRoot, err)
			return "", "", errPiSessionListUnavailable
		}
		if index < 0 || index >= len(sessions) {
			return "", "", fmt.Errorf("会话编号不存在，请先发送 /pi ls 查看。")
		}
		return sessions[index].SessionFile, sessions[index].SessionID, nil
	}
	// ID/路径定位使用未过滤列表，以便随后执行隐藏会话校验。
	sessions, err := h.listPiSessionsRaw(req)
	if err != nil {
		log.Printf("[pi] 读取会话列表失败 workspace=%q: %v", workspaceRoot, err)
		return "", "", errPiSessionListUnavailable
	}
	for _, session := range sessions {
		if strings.TrimSpace(session.SessionID) == target || filepath.Clean(session.SessionFile) == filepath.Clean(target) {
			return session.SessionFile, session.SessionID, nil
		}
	}
	path := target
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspaceRoot, path)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		log.Printf("[pi] 解析会话路径失败 target=%q: %v", target, err)
		return "", "", errPiSessionPathUnavailable
	}
	var root string
	if provider, ok := req.agent.(interface{ PiSessionRoot() (string, error) }); ok {
		root, err = provider.PiSessionRoot()
	} else {
		root, err = agent.ResolvePiSessionRoot("")
	}
	if err != nil {
		log.Printf("[pi] 解析会话根目录失败: %v", err)
		return "", "", errPiSessionPathUnavailable
	}
	if err := agent.ValidatePiSessionPath(root, workspaceRoot, path); err != nil {
		log.Printf("[pi] 会话路径校验失败 target=%q workspace=%q: %v", target, workspaceRoot, err)
		return "", "", errPiSessionPathUnavailable
	}
	return filepath.Clean(path), "", nil
}

func (h *Handler) handlePiRename(req piSessionCommandRequest) string {
	if err := h.hiddenWorkspaceError(req.agentName, h.piWorkspaceRoot(req), "pi"); err != nil {
		return err.Error()
	}
	if h.piActiveTask(req) {
		return "当前 Pi 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	name := strings.TrimSpace(strings.Join(req.fields[2:], " "))
	if name == "" {
		return "用法: /pi rename <名称>"
	}
	if len([]rune(name)) > piSessionMaxRenameRunes {
		return fmt.Sprintf("Pi 会话名称最多 %d 个字符。", piSessionMaxRenameRunes)
	}
	sessionAgent, ok := h.piSessionAgentAdapter(req)
	if !ok {
		return "当前 Pi Agent 不支持重命名会话。"
	}
	conversationID := buildPiConversationID(req.routeUserID, req.agentName, h.piWorkspaceRoot(req))
	if err := sessionAgent.RenamePiSession(req.ctx, conversationID, name); err != nil {
		return "重命名 Pi 会话失败：" + friendlyAgentError(err)
	}
	return "已重命名当前 Pi 会话：" + name
}

func (h *Handler) handlePiCompact(req piSessionCommandRequest) string {
	if err := h.hiddenWorkspaceError(req.agentName, h.piWorkspaceRoot(req), "pi"); err != nil {
		return err.Error()
	}
	if h.piActiveTask(req) {
		return "当前 Pi 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	sessionAgent, ok := h.piSessionAgentAdapter(req)
	if !ok {
		return "当前 Pi Agent 不支持压缩会话。"
	}
	instructions := strings.TrimSpace(strings.Join(req.fields[2:], " "))
	conversationID := buildPiConversationID(req.routeUserID, req.agentName, h.piWorkspaceRoot(req))
	summary, err := sessionAgent.CompactPiSession(req.ctx, conversationID, instructions)
	if err != nil {
		return "压缩 Pi 会话失败：" + friendlyAgentError(err)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "Pi 会话已压缩。"
	}
	return "Pi 会话已压缩。\n摘要：" + summary
}

func buildPiSessionHelpText() string {
	return wechatCommandText(
		"Pi 会话命令：",
		"/pi ls 查看当前工作空间会话列表",
		"/pi <编号> 或 /pi switch <编号|ID|路径> 切换会话",
		"/pi new 新建会话",
		"/pi cd <编号|名称|路径|..> 切换工作空间",
		"/pi pwd 查看当前工作空间与绑定",
		"/pi status 查看会话运行态与模型设置",
		"/pi rename <名称> 重命名当前会话",
		"/pi compact [说明] 压缩当前会话上下文",
		"/pi page <页码> 翻页（飞书卡片同样支持）",
		"/pi help 查看本帮助",
	)
}

// piCardBindingMetadata 让飞书按钮绑定当前绑定 revision，防止过期卡片误切。
func piCardBindingMetadata(binding piSessionBinding) map[string]string {
	return map[string]string{
		piBindingRevisionMetadataKey: strconv.FormatUint(binding.BindingRevision, 10),
		piSessionIDMetadataKey:       binding.SessionID,
	}
}

const (
	piBindingRevisionMetadataKey = "pi_binding_revision"
	piSessionIDMetadataKey       = "pi_session_id"
)

func (h *Handler) validatePiCardMetadata(msg platform.IncomingMessage, binding piSessionBinding) bool {
	command := msg.RawCommand
	if command == nil || command.Action != "choice" {
		return true
	}
	expectedRevision := strings.TrimSpace(command.Value[piBindingRevisionMetadataKey])
	if expectedRevision == "" {
		return false
	}
	revision, err := strconv.ParseUint(expectedRevision, 10, 64)
	if err != nil || revision != binding.BindingRevision {
		return false
	}
	expectedSession := strings.TrimSpace(command.Value[piSessionIDMetadataKey])
	return expectedSession == "" || expectedSession == strings.TrimSpace(binding.SessionID)
}

func (req piSessionCommandRequest) piRouteMeta() piRouteMeta {
	return piRouteMeta{
		RouteUserID: req.routeUserID, AgentName: req.agentName,
		Platform: string(req.platformName), AccountID: req.accountID,
		AuthorizedIdentity: req.authorizedIdentity,
	}
}
