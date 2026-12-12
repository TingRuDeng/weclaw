package messaging

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	piModelCardPageSize                = 8
	modelSettingPiSessionIDMetadataKey = "model_setting_pi_session"
	modelSettingPiRevisionMetadataKey  = "model_setting_pi_revision"
	feishuNavigationSectionPiModels    = "pi_models"
)

type piModelSettingController struct {
	ctx            context.Context
	session        agent.PiRPCSessionAgent
	control        agent.PiRPCModelControlAgent
	conversationID string
	bound          bool
	defaultsModel  string
	defaultsEffort string
}

func (c piModelSettingController) AgentLabel() string { return "Pi" }
func (c piModelSettingController) SettingScope() string {
	if c.bound {
		return "当前会话"
	}
	return "当前工作区"
}
func (c piModelSettingController) DefaultValue() string                 { return "(Pi 配置默认)" }
func (c piModelSettingController) SetModel(model string, effort string) {}

func (c piModelSettingController) Status() modelSettingStatus {
	model, effort := c.defaultsModel, c.defaultsEffort
	if c.bound && c.session != nil && strings.TrimSpace(c.conversationID) != "" {
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		state, err := c.session.PiSessionState(ctx, c.conversationID)
		cancel()
		if err == nil {
			model = providerModelID(state.ModelProvider, state.ModelID)
			effort = state.ThinkingLevel
		}
	}
	return modelSettingStatus{Model: strings.TrimSpace(model), Effort: strings.TrimSpace(effort)}
}

func (c piModelSettingController) ListModels(ctx context.Context) ([]modelSettingOption, error) {
	models, err := c.control.ListPiModels(ctx, c.conversationID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].Provider == models[j].Provider {
			return models[i].ID < models[j].ID
		}
		return models[i].Provider < models[j].Provider
	})
	status := c.Status()
	levels := []string(nil)
	if strings.TrimSpace(c.conversationID) != "" {
		if current, levelErr := c.control.ListPiThinkingLevels(ctx, c.conversationID); levelErr == nil {
			levels = current
		}
	}
	result := make([]modelSettingOption, 0, len(models))
	for _, model := range models {
		id := providerModelID(model.Provider, model.ID)
		option := modelSettingOption{ID: id, Label: piModelLabel(model)}
		if modelOptionMatches(option, status.Model) || (status.Model == "" && len(result) == 0) {
			option.EffortOptions = levels
		}
		result = append(result, option)
	}
	return result, nil
}

func piModelLabel(model agent.PiRPCModel) string {
	name := strings.TrimSpace(model.Name)
	if name == "" {
		name = strings.TrimSpace(model.ID)
	}
	provider := strings.TrimSpace(model.Provider)
	if provider == "" {
		return name
	}
	return name + " · " + provider + "/" + strings.TrimSpace(model.ID)
}

// withCurrentPiSessionStatus 用当前 Pi 会话状态覆盖新会话默认值。
func (h *Handler) withCurrentPiSessionStatus(req modelSettingControllerRequest) modelSettingController {
	if !isPiRPCAgent(req.name, req.agent) {
		return req.controller
	}
	session, ok := req.agent.(agent.PiRPCSessionAgent)
	if !ok {
		return req.controller
	}
	control, ok := req.agent.(agent.PiRPCModelControlAgent)
	if !ok {
		return req.controller
	}
	workspaceRoot := h.piWorkspaceRootForRoute(req.route.routeUserID, req.name, req.agent)
	binding, hasBinding := h.ensurePiSessions().bindingSnapshot(piBindingKey(req.route.routeUserID, req.name))
	if hasBinding && strings.TrimSpace(binding.WorkspaceRoot) != "" {
		workspaceRoot = binding.WorkspaceRoot
	}
	model, effort := control.PiModelDefaults()
	return piModelSettingController{
		ctx: req.ctx, session: session, control: control,
		conversationID: buildPiConversationID(req.route.routeUserID, req.name, workspaceRoot),
		bound:          hasBinding && binding.State == piBindingBound && binding.SessionPath != "",
		defaultsModel:  model, defaultsEffort: effort,
	}
}

type piModelSettingRequest struct {
	ctx    context.Context
	route  modelAgentRoute
	name   string
	agent  agent.Agent
	model  string
	effort string
}

// setCurrentPiSessionSetting 只修改当前绑定 Pi 会话的模型或思考深度。
func (h *Handler) setCurrentPiSessionSetting(req piModelSettingRequest) (string, bool) {
	if !isPiRPCAgent(req.name, req.agent) {
		return "", false
	}
	control, ok := req.agent.(agent.PiRPCModelControlAgent)
	if !ok {
		return "当前 Pi Agent 不支持模型或思考深度控制。", true
	}
	routeUserID := strings.TrimSpace(req.route.routeUserID)
	if routeUserID == "" {
		return "当前窗口没有有效路由，无法修改 Pi 会话配置。", true
	}
	bindingKey := piBindingKey(routeUserID, req.name)
	unlock := h.lockAgentExecution(piBindingExecutionKey(bindingKey))
	defer unlock()
	binding, ok := h.ensurePiSessions().bindingSnapshot(bindingKey)
	if !ok || binding.State != piBindingBound || strings.TrimSpace(binding.SessionPath) == "" {
		return "当前窗口没有有效的 Pi 会话，请发送 /pi ls 选择或 /pi new 新建。", true
	}
	if req.route.modelSettingCard && !piCardMatchesSettingRoute(req.route, binding) {
		return expiredModelSettingCardText(), true
	}
	if _, active := h.activeTask(h.agentExecutionKeyForRoute(routeUserID, routeUserID, req.name, req.agent)); active {
		return "当前 Pi 任务正在运行，请在任务结束后再切换模型或思考深度。", true
	}
	conversationID := buildPiConversationID(routeUserID, req.name, binding.WorkspaceRoot)
	if workspaceAg, ok := req.agent.(agent.ConversationWorkspaceAgent); ok {
		workspaceAg.SetConversationCwd(conversationID, binding.WorkspaceRoot)
	}
	if model := strings.TrimSpace(req.model); model != "" {
		provider, modelID, reply, ok := h.resolvePiModelTarget(req.ctx, control, conversationID, model)
		if !ok {
			return reply, true
		}
		result, err := control.SetPiModel(req.ctx, conversationID, provider, modelID)
		if err != nil {
			return "切换当前 Pi 会话模型失败：" + friendlyAgentError(err), true
		}
		return "已将当前 Pi 会话模型切换为: " + providerModelID(result.Provider, result.ID), true
	}
	if effort := strings.TrimSpace(req.effort); effort != "" {
		if err := control.SetPiThinkingLevel(req.ctx, conversationID, effort); err != nil {
			available, _ := control.ListPiThinkingLevels(req.ctx, conversationID)
			reply := "切换当前 Pi 会话思考深度失败：" + friendlyAgentError(err)
			if len(available) > 0 {
				reply += " 当前可用: " + strings.Join(available, ", ")
			}
			return reply, true
		}
		return "已将当前 Pi 会话思考深度切换为: " + effort, true
	}
	return "", false
}

func piCardMatchesSettingRoute(route modelAgentRoute, binding piSessionBinding) bool {
	expectedRevision := strings.TrimSpace(route.modelSettingPiRevision)
	if expectedRevision == "" {
		return false
	}
	revision, err := strconv.ParseUint(expectedRevision, 10, 64)
	if err != nil || revision != binding.BindingRevision {
		return false
	}
	expectedSession := strings.TrimSpace(route.modelSettingPiSessionID)
	return expectedSession == "" || expectedSession == strings.TrimSpace(binding.SessionID)
}

// resolvePiModelTarget 优先精确匹配 provider/id，再补全唯一 modelId。
func (h *Handler) resolvePiModelTarget(ctx context.Context, control agent.PiRPCModelControlAgent, conversationID string, value string) (string, string, string, bool) {
	value = strings.TrimSpace(value)
	models, err := control.ListPiModels(ctx, conversationID)
	if err != nil {
		return "", "", "读取 Pi 模型列表失败：" + friendlyAgentError(err), false
	}
	for _, model := range models {
		if providerModelID(model.Provider, model.ID) == value {
			return model.Provider, model.ID, "", true
		}
	}
	matches := make([]agent.PiRPCModel, 0)
	for _, model := range models {
		if model.ID == value || (strings.TrimSpace(model.Name) != "" && model.Name == value) {
			matches = append(matches, model)
		}
	}
	switch len(matches) {
	case 0:
		return "", "", "未找到 Pi 模型: " + value + "。请发送 /model 查看可用模型。", false
	case 1:
		return matches[0].Provider, matches[0].ID, "", true
	default:
		candidates := make([]string, 0, len(matches))
		for _, model := range matches {
			candidates = append(candidates, providerModelID(model.Provider, model.ID))
		}
		return "", "", "Pi 模型 " + value + " 匹配到多个 provider，请使用 provider/modelId 指定: " + strings.Join(candidates, ", "), false
	}
}

// sendFeishuPiModelSettingCard 渲染 Pi 模型/思考深度选择卡片，模型超过单页时使用快照翻页。
func (h *Handler) sendFeishuPiModelSettingCard(ctx context.Context, req modelSettingCardRequest, name string, ag agent.Agent, control modelSettingController) bool {
	if req.message.Platform != platform.PlatformFeishu || req.reply == nil || !req.reply.Capabilities().Buttons {
		return false
	}
	binding, hasBinding := h.ensurePiSessions().bindingSnapshot(piBindingKey(req.route.routeUserID, name))
	if !hasBinding || binding.State != piBindingBound || strings.TrimSpace(binding.SessionPath) == "" {
		return false
	}
	metadata := map[string]string{modelSettingAgentMetadataKey: name}
	if binding.BindingRevision > 0 {
		metadata[modelSettingPiRevisionMetadataKey] = strconv.FormatUint(binding.BindingRevision, 10)
	}
	if binding.SessionID != "" {
		metadata[modelSettingPiSessionIDMetadataKey] = binding.SessionID
	}
	if req.setting != modelSettingModel {
		prompt, choices := modelSettingCard(ctx, control, req.setting)
		if len(choices) == 0 {
			return false
		}
		return h.askPiModelChoices(ctx, req, choices, prompt, metadata)
	}
	scope := feishuNavigationSnapshotScope{
		AccountID: req.message.AccountID, ActorUserID: req.message.UserID,
		BindingKey: piBindingKey(req.route.routeUserID, name), AgentKind: feishuWorkspaceChoicePi,
		Section: feishuNavigationSectionPiModels, WorkspaceRoot: binding.WorkspaceRoot,
	}
	var choices []platform.Choice
	prompt := ""
	if strings.TrimSpace(req.snapshot) != "" {
		loaded, loadedPrompt, ok := h.feishuNavSnapshots.loadWithPrompt(req.snapshot, scope)
		if !ok {
			sendPlatformText(ctx, req.reply, req.message.UserID, expiredModelSettingCardText())
			return true
		}
		choices, prompt = loaded, loadedPrompt
	} else {
		prompt, choices = modelSettingCard(ctx, control, modelSettingModel)
		if len(choices) == 0 {
			return false
		}
		if len(choices) > piModelCardPageSize {
			req.snapshot = h.feishuNavSnapshots.issueWithPrompt(scope, choices, prompt)
		}
	}
	if len(choices) == 0 {
		return false
	}
	visible, pageInfo := paginatePiModelChoices(choices, req.page)
	visible = appendPiModelPageNavigation(visible, pageInfo, req.snapshot)
	visible = platformChoicesWithMetadata(visible, metadata)
	visible = platformChoicesWithRoute(visible, platformMessageChoiceRoute(req.message, req.route.routeUserID))
	if len(choices) > piModelCardPageSize {
		prompt = feishuPaginatedPrompt(prompt, pageInfo)
	}
	if err := req.reply.AskChoices(ctx, prompt, visible); err != nil {
		return false
	}
	return true
}

func (h *Handler) askPiModelChoices(ctx context.Context, req modelSettingCardRequest, choices []platform.Choice, prompt string, metadata map[string]string) bool {
	choices = platformChoicesWithMetadata(choices, metadata)
	choices = platformChoicesWithRoute(choices, platformMessageChoiceRoute(req.message, req.route.routeUserID))
	return req.reply.AskChoices(ctx, prompt, choices) == nil
}

func paginatePiModelChoices(choices []platform.Choice, requestedPage int) ([]platform.Choice, feishuChoicePage) {
	total := len(choices)
	totalPages := (total + piModelCardPageSize - 1) / piModelCardPageSize
	if totalPages == 0 {
		totalPages = 1
	}
	if requestedPage < 1 {
		requestedPage = 1
	}
	if requestedPage > totalPages {
		requestedPage = totalPages
	}
	start := (requestedPage - 1) * piModelCardPageSize
	end := start + piModelCardPageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	return choices[start:end], feishuChoicePage{Number: requestedPage, TotalPages: totalPages, TotalItems: total}
}

func appendPiModelPageNavigation(choices []platform.Choice, page feishuChoicePage, snapshot string) []platform.Choice {
	if page.TotalPages <= 1 {
		return choices
	}
	if page.Number > 1 {
		choices = append(choices, feishuSnapshotNavigationChoice(
			fmt.Sprintf("/model page %d", page.Number-1), "← 上一页", snapshot,
		))
	}
	if page.Number < page.TotalPages {
		choices = append(choices, feishuSnapshotNavigationChoice(
			fmt.Sprintf("/model page %d", page.Number+1), "下一页 →", snapshot,
		))
	}
	return choices
}

// parsePiModelPageArg 解析 `/model page <N>` 或 `/model page models <N>`。
func parsePiModelPageArg(arg string) (int, bool) {
	fields := strings.Fields(strings.TrimSpace(arg))
	if len(fields) == 2 && fields[0] == "page" {
		page, err := strconv.Atoi(fields[1])
		return page, err == nil && page >= 1
	}
	if len(fields) == 3 && fields[0] == "page" && fields[1] == "models" {
		page, err := strconv.Atoi(fields[2])
		return page, err == nil && page >= 1
	}
	return 0, false
}
