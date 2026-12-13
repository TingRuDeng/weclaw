package messaging

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
)

type agyModelSettingRequest struct {
	ctx    context.Context
	route  modelAgentRoute
	name   string
	agent  agent.Agent
	model  string
	effort string
}

// withCurrentAgySessionStatus 用当前绑定 session 的 configOptions 覆盖默认值。
func (h *Handler) withCurrentAgySessionStatus(req modelSettingControllerRequest) modelSettingController {
	if !isAgyACPAgent(req.name, req.agent) {
		return req.controller
	}
	control, ok := req.agent.(agent.AgyACPModelAgent)
	if !ok {
		return req.controller
	}
	binding, ok := h.ensureAgySessions().bindingSnapshot(agyBindingKey(req.route.routeUserID, req.name))
	if !ok || binding.State != agyBindingBound {
		return req.controller
	}
	config, ok := control.AgySessionConfig(buildAgyConversationID(req.route.routeUserID, req.name))
	if !ok {
		return req.controller
	}
	return agyModelSettingController{control: control, session: &config}
}

// setCurrentAgySessionSetting 只修改当前已绑定 Agy 会话，不在待恢复状态静默改默认值。
func (h *Handler) setCurrentAgySessionSetting(req agyModelSettingRequest) (string, bool) {
	if !isAgyACPAgent(req.name, req.agent) {
		return "", false
	}
	sessionAgent, ok := req.agent.(agent.AgyACPSessionAgent)
	if !ok {
		return "当前 Agy Agent 不支持会话控制。", true
	}
	control, ok := req.agent.(agent.AgyACPModelAgent)
	if !ok {
		return "当前 Agy Agent 不支持模型或思考强度控制。", true
	}
	routeUserID := strings.TrimSpace(req.route.routeUserID)
	if routeUserID == "" {
		return "当前窗口没有有效路由，无法修改 Agy 会话配置。", true
	}
	bindingKey := agyBindingKey(routeUserID, req.name)
	unlockBinding := h.lockAgentExecution(agyBindingExecutionKey(bindingKey))
	defer unlockBinding()
	binding, ok := h.ensureAgySessions().bindingSnapshot(bindingKey)
	if req.route.modelSettingCard {
		// 卡片必须命中当前 bound 绑定；否则直接判过期，绝不跌落修改默认值。
		if !ok || binding.State != agyBindingBound || !agyCardMatchesSettingRoute(req.route, binding) {
			return expiredModelSettingCardText(), true
		}
	}
	if !h.agyRouteAuthorized(req.route.platform, req.route.accountID, req.route.authorizedIdentity) {
		return agyAuthorizationRevokedText, true
	}
	if !ok || binding.State == agyBindingUnbound || binding.State == agyBindingPendingNew {
		return "", false
	}
	if binding.State == agyBindingPendingResume || binding.State == agyBindingResumeFailed {
		return "当前 Agy 会话尚未恢复，请先发送 /agy ls 确认会话或发送 /agy new 新建后再修改配置。", true
	}
	taskKey := h.agentExecutionKeyForRoute(routeUserID, routeUserID, req.name, req.agent)
	if _, active := h.activeTask(taskKey); active {
		return "当前 Agy 会话正在执行任务，请在任务结束后再切换模型或思考强度。", true
	}
	task, taskCtx, started := h.beginActiveTask(req.ctx, taskKey, activeTaskMeta{
		owner: routeUserID, routeUserID: routeUserID, agentName: req.name,
		message: "更新 Agy session 配置", sessionID: binding.SessionID, workspaceRoot: binding.WorkspaceRoot,
	})
	if !started {
		return "当前 Agy 会话正在执行其他控制操作，请稍后重试。", true
	}
	defer h.finishActiveTask(taskKey, task)
	conversationID := buildAgyConversationID(routeUserID, req.name)
	if currentID, bound := sessionAgent.CurrentAgySession(conversationID); !bound || currentID != binding.SessionID {
		if err := sessionAgent.UseAgySession(taskCtx, conversationID, binding.SessionID); err != nil {
			return "恢复当前 Agy 会话失败：" + friendlyAgentError(err), true
		}
	}
	update := agent.AgySessionConfigUpdate{
		ConversationID: conversationID, Model: req.model, Effort: req.effort,
	}
	if err := control.SetAgySessionConfig(taskCtx, update); err != nil {
		var unsupported *agent.AgySessionConfigUnsupportedError
		if errors.As(err, &unsupported) {
			return agyUnsupportedSettingReply(unsupported), true
		}
		return "切换当前 Agy 会话配置失败：" + friendlyAgentError(err), true
	}
	if strings.TrimSpace(req.model) != "" {
		return "已将当前 Agy 会话模型切换为: " + strings.TrimSpace(req.model), true
	}
	return "已将当前 Agy 会话思考强度切换为: " + strings.TrimSpace(req.effort), true
}

// setAgyDefaultModelSetting 只在未绑定会话时修改后续新建会话的显式默认值。
func (h *Handler) setAgyDefaultModelSetting(
	ctx context.Context,
	route modelAgentRoute,
	name string,
	ag agent.Agent,
	model string,
	effort string,
) (string, bool) {
	if !isAgyACPAgent(name, ag) {
		return "", false
	}
	control, ok := ag.(agent.AgyACPModelAgent)
	if !ok {
		return "当前 Agy Agent 不支持模型或思考强度控制。", true
	}
	binding, ok := h.ensureAgySessions().bindingSnapshot(agyBindingKey(route.routeUserID, name))
	if ok && binding.State != agyBindingUnbound && binding.State != agyBindingPendingNew {
		return "", false
	}
	models, err := control.ListAgyModels(ctx)
	if value := strings.TrimSpace(model); value != "" {
		if err != nil || len(models) == 0 {
			return "尚未获取到 Agy 可用模型列表，请先通过 `/agy ls` 绑定或 `/agy new` 新建会话后再设置。", true
		}
		if !agyModelListed(models, value) {
			return agyUnknownModelReply(models, value), true
		}
	}
	if value := strings.TrimSpace(effort); value != "" {
		options := agyModelEffortOptions(models)
		if err != nil || len(models) == 0 || len(options) == 0 {
			return "尚未获取到 Agy 可用思考强度选项，请先通过 `/agy ls` 绑定或 `/agy new` 新建会话后再设置。", true
		}
		if !stringListContains(options, value) {
			return "Agy 思考强度不支持值 " + value + "。可选: " + strings.Join(options, ", "), true
		}
	}
	control.SetAgyModel(model, effort)
	if strings.TrimSpace(model) != "" {
		return wechatCommandText(
			"已将 Agy 模型切换为: "+strings.TrimSpace(model),
			"将在下一个新会话生效，发送 /agy new 立即新建会话使用。",
		), true
	}
	return wechatCommandText(
		"已将 Agy 思考强度切换为: "+strings.TrimSpace(effort),
		"将在下一个新会话生效，发送 /agy new 立即新建会话使用。",
	), true
}

func agyCardMatchesSettingRoute(route modelAgentRoute, binding agySessionBinding) bool {
	if binding.State != agyBindingBound {
		return false
	}
	expectedRevision := strings.TrimSpace(route.modelSettingAgyRevision)
	if expectedRevision == "" {
		return false
	}
	revision, err := strconv.ParseUint(expectedRevision, 10, 64)
	if err != nil || revision != binding.Revision {
		return false
	}
	expectedSession := strings.TrimSpace(route.modelSettingAgySessionID)
	return expectedSession == "" || expectedSession == strings.TrimSpace(binding.SessionID)
}

func agyUnsupportedSettingReply(err *agent.AgySessionConfigUnsupportedError) string {
	text := fmt.Sprintf("Agy 当前会话不支持配置 %s=%s。", err.ConfigID, err.Value)
	if len(err.Available) > 0 {
		text += " 可选: " + strings.Join(err.Available, ", ")
	}
	return text
}

func agyModelListed(models []agent.AgyModel, value string) bool {
	for _, model := range models {
		if model.ID == value {
			return true
		}
	}
	return false
}

func agyUnknownModelReply(models []agent.AgyModel, value string) string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return "Agy 模型不支持值 " + value + "。可选: " + strings.Join(ids, ", ")
}

func agyModelEffortOptions(models []agent.AgyModel) []string {
	seen := make(map[string]struct{})
	options := make([]string, 0)
	for _, model := range models {
		for _, option := range model.EffortOptions {
			option = strings.TrimSpace(option)
			if option == "" {
				continue
			}
			if _, exists := seen[option]; exists {
				continue
			}
			seen[option] = struct{}{}
			options = append(options, option)
		}
	}
	return options
}

func stringListContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
