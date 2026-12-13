package messaging

import (
	"context"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	modelSettingModel                    = "model"
	modelSettingReasoning                = "reasoning"
	modelSettingFast                     = "fast"
	modelSettingAgentMetadataKey         = "model_setting_agent"
	modelSettingThreadMetadataKey        = "model_setting_codex_thread"
	modelSettingClaudeSessionMetadataKey = "model_setting_claude_session"
	modelSettingAgyRevisionMetadataKey   = "model_setting_agy_revision"
	modelSettingAgySessionIDMetadataKey  = "model_setting_agy_session"
)

type modelAgentRoute struct {
	routeUserID                 string
	platform                    platform.PlatformName
	accountID                   string
	routeIsGroup                bool
	modelSettingCard            bool
	modelSettingCodexThreadID   string
	modelSettingClaudeSessionID string
	modelSettingPiSessionID     string
	modelSettingPiRevision      string
	modelSettingAgySessionID    string
	modelSettingAgyRevision     string
	agyPrivate                  bool
	authorizedIdentity          string
	// resolved* 缓存入口已解析的 Agent，避免门禁与启动之间重复读取默认值。
	resolved      bool
	resolvedName  string
	resolvedAgent agent.Agent
}

type modelSettingCardRequest struct {
	message  platform.IncomingMessage
	reply    platform.Replier
	setting  string
	route    modelAgentRoute
	page     int
	snapshot string
}

func isModelSettingCommand(command string) bool {
	return command == "/model" || strings.HasPrefix(command, "/model ") ||
		command == "/reasoning" || strings.HasPrefix(command, "/reasoning ") ||
		command == "/fast" || strings.HasPrefix(command, "/fast ")
}

// handleModelSettingPlatformCommand 统一模型设置文本命令和飞书卡片入口。
func (h *Handler) handleModelSettingPlatformCommand(ctx context.Context, req platformCommandRequest) bool {
	msg := req.Message
	route := modelAgentRoute{
		routeUserID:  req.RouteUserID,
		platform:     msg.Platform,
		accountID:    msg.AccountID,
		routeIsGroup: platformMessageIsGroup(msg, req.RouteUserID),
		agyPrivate:   isAgyPrivateMessage(msg, req.RouteUserID),
	}
	name, ag, blocked, resolved := h.resolveModelAgentForRoute(ctx, route)
	if blocked {
		sendPlatformText(ctx, req.Reply, msg.UserID, agyPrivateOnlyText)
		return true
	}
	if !h.modelSettingCardMatchesResolved(req, route, name, ag, resolved) {
		sendPlatformText(ctx, req.Reply, msg.UserID, expiredModelSettingCardText())
		return true
	}
	route.resolved, route.resolvedName, route.resolvedAgent = true, name, ag
	setting, prefix := modelSettingModel, "/model"
	switch {
	case strings.HasPrefix(req.Trimmed, "/reasoning"):
		setting, prefix = modelSettingReasoning, "/reasoning"
	case strings.HasPrefix(req.Trimmed, "/fast"):
		setting, prefix = modelSettingFast, "/fast"
	}
	arg := strings.TrimSpace(strings.TrimPrefix(req.Trimmed, prefix))
	authorizedIdentity, _ := msg.AuthorizedIdentity()
	route.authorizedIdentity = authorizedIdentity
	if command := msg.RawCommand; command != nil && command.Action == "choice" {
		route.modelSettingCard = true
		route.modelSettingCodexThreadID = strings.TrimSpace(command.Value[modelSettingThreadMetadataKey])
		route.modelSettingClaudeSessionID = strings.TrimSpace(command.Value[modelSettingClaudeSessionMetadataKey])
		route.modelSettingPiSessionID = strings.TrimSpace(command.Value[modelSettingPiSessionIDMetadataKey])
		route.modelSettingPiRevision = strings.TrimSpace(command.Value[modelSettingPiRevisionMetadataKey])
		route.modelSettingAgySessionID = strings.TrimSpace(command.Value[modelSettingAgySessionIDMetadataKey])
		route.modelSettingAgyRevision = strings.TrimSpace(command.Value[modelSettingAgyRevisionMetadataKey])
	}
	if page, ok := parsePiModelPageArg(arg); ok && setting == modelSettingModel {
		if pageName, pageAgent, _, resolved := h.resolveModelAgentForRoute(ctx, route); resolved && isPiRPCAgent(pageName, pageAgent) {
			if h.sendFeishuModelSettingCard(ctx, modelSettingCardRequest{
				message: msg, reply: req.Reply, setting: setting, route: route,
				page: page, snapshot: feishuNavigationSnapshotFromMessage(msg),
			}) {
				return true
			}
			sendPlatformText(ctx, req.Reply, msg.UserID, "当前平台不支持 Pi 模型翻页卡片，请直接发送 /model <provider/modelId>。")
			return true
		}
	}
	if arg == "" && h.sendFeishuModelSettingCard(ctx, modelSettingCardRequest{
		message: msg,
		reply:   req.Reply,
		setting: setting,
		route:   route,
	}) {
		return true
	}
	var text string
	switch setting {
	case modelSettingReasoning:
		text = h.handleReasoningCommandForRoute(ctx, route, arg)
	case modelSettingFast:
		text = h.handleFastCommandForRoute(ctx, route, arg)
	default:
		text = h.handleModelCommandForRoute(ctx, route, arg)
	}
	sendPlatformText(ctx, req.Reply, msg.UserID, text)
	return true
}

func expiredModelSettingCardText() string {
	return "该会话设置卡片已失效，请重新发送 /model、/reasoning 或 /fast。"
}

// modelSettingCardMatchesResolved 使用入口已解析的 Agent 拒绝旧模型卡片。
func (h *Handler) modelSettingCardMatchesResolved(
	req platformCommandRequest,
	route modelAgentRoute,
	current string,
	ag agent.Agent,
	resolved bool,
) bool {
	command := req.Message.RawCommand
	if command == nil || command.Action != "choice" {
		return true
	}
	expected := strings.TrimSpace(command.Value[modelSettingAgentMetadataKey])
	if expected == "" {
		return false
	}
	if expected != current {
		return false
	}
	if !resolved || ag == nil {
		return false
	}
	if isCodexAgent(current, ag.Info()) {
		expectedThread := strings.TrimSpace(command.Value[modelSettingThreadMetadataKey])
		currentRef, bound := h.currentCodexSessionSettingRef(route, current)
		if expectedThread == "" {
			return !bound
		}
		return bound && currentRef.threadID == expectedThread
	}
	if isClaudeAgent(current, ag.Info()) {
		expectedSession := strings.TrimSpace(command.Value[modelSettingClaudeSessionMetadataKey])
		currentRef, bound := h.currentClaudeSessionSettingRef(route, current)
		if expectedSession == "" {
			return !bound
		}
		return bound && currentRef.sessionID == expectedSession
	}
	if isPiRPCAgent(current, ag) {
		binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey(req.RouteUserID, current))
		if !ok {
			return false
		}
		return piCardMatchesSettingRoute(modelAgentRoute{
			modelSettingPiRevision:  strings.TrimSpace(command.Value[modelSettingPiRevisionMetadataKey]),
			modelSettingPiSessionID: strings.TrimSpace(command.Value[modelSettingPiSessionIDMetadataKey]),
		}, binding)
	}
	if isAgyACPAgent(current, ag) {
		binding, ok := h.ensureAgySessions().bindingSnapshot(agyBindingKey(req.RouteUserID, current))
		if !ok || binding.State != agyBindingBound {
			return false
		}
		return agyCardMatchesSettingRoute(modelAgentRoute{
			modelSettingAgyRevision:  strings.TrimSpace(command.Value[modelSettingAgyRevisionMetadataKey]),
			modelSettingAgySessionID: strings.TrimSpace(command.Value[modelSettingAgySessionIDMetadataKey]),
		}, binding)
	}
	return true
}

// handleModelCommand 统一的 /model 入口：查看/切换当前会话 Agent 的模型。
func (h *Handler) handleModelCommand(ctx context.Context, platformName platform.PlatformName, arg string) string {
	return h.handleModelCommandForAccount(ctx, platformName, "", arg)
}

func (h *Handler) handleModelCommandForAccount(ctx context.Context, platformName platform.PlatformName, accountID string, arg string) string {
	return h.handleModelCommandForRoute(ctx, modelAgentRoute{platform: platformName, accountID: accountID}, arg)
}

func (h *Handler) handleModelCommandForRoute(ctx context.Context, route modelAgentRoute, arg string) string {
	name, ag, blocked, ok := h.resolveModelAgentForRoute(ctx, route)
	if blocked {
		return agyPrivateOnlyText
	}
	if !ok {
		return "当前没有可用的默认 Agent。"
	}
	control, ok := newModelSettingController(name, ag)
	if !ok {
		return modelFixedByConfigHint(name)
	}
	arg = strings.TrimSpace(arg)
	if arg != "" && !h.groupModelSettingTargetsBoundSession(route, name, ag) {
		return groupModelSettingRejectedText()
	}
	control = h.withCurrentSessionStatus(modelSettingControllerRequest{
		ctx: ctx, route: route, name: name, agent: ag, controller: control,
	})
	if arg == "" {
		return renderModelOverview(ctx, control)
	}
	if reply, handled := h.setCurrentAgySessionSetting(agyModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, model: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentPiSessionSetting(piModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, model: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentClaudeSessionSetting(claudeModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, model: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentCodexSessionSetting(codexModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, model: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setAgyDefaultModelSetting(ctx, route, name, ag, arg, ""); handled {
		return reply
	}
	control.SetModel(arg, "")
	return wechatCommandText(
		"已将 "+name+" 模型切换为: "+arg,
		"将在下一个新会话生效，发送 /new 立即开新会话使用。",
	)
}

// handleReasoningCommand 统一的 /reasoning 入口：查看/切换默认 agent 的推理强度。
func (h *Handler) handleReasoningCommand(ctx context.Context, platformName platform.PlatformName, arg string) string {
	return h.handleReasoningCommandForAccount(ctx, platformName, "", arg)
}

func (h *Handler) handleReasoningCommandForAccount(ctx context.Context, platformName platform.PlatformName, accountID string, arg string) string {
	return h.handleReasoningCommandForRoute(ctx, modelAgentRoute{platform: platformName, accountID: accountID}, arg)
}

func (h *Handler) handleReasoningCommandForRoute(ctx context.Context, route modelAgentRoute, arg string) string {
	name, ag, blocked, ok := h.resolveModelAgentForRoute(ctx, route)
	if blocked {
		return agyPrivateOnlyText
	}
	if !ok {
		return "当前没有可用的默认 Agent。"
	}
	control, ok := newModelSettingController(name, ag)
	if !ok {
		return modelFixedByConfigHint(name)
	}
	arg = strings.TrimSpace(arg)
	if arg != "" && !h.groupModelSettingTargetsBoundSession(route, name, ag) {
		return groupModelSettingRejectedText()
	}
	control = h.withCurrentSessionStatus(modelSettingControllerRequest{
		ctx: ctx, route: route, name: name, agent: ag, controller: control,
	})
	if arg == "" {
		return renderReasoningOverview(ctx, control)
	}
	if reply, handled := h.setCurrentAgySessionSetting(agyModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, effort: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentPiSessionSetting(piModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, effort: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentClaudeSessionSetting(claudeModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, effort: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setCurrentCodexSessionSetting(codexModelSettingRequest{
		ctx: ctx, route: route, name: name, agent: ag, effort: arg,
	}); handled {
		return reply
	}
	if reply, handled := h.setAgyDefaultModelSetting(ctx, route, name, ag, "", arg); handled {
		return reply
	}
	control.SetModel("", arg)
	return wechatCommandText(
		"已将 "+name+" 推理强度切换为: "+arg,
		"将在下一个新会话生效，发送 /new 立即开新会话使用。",
	)
}

// resolveModelAgentForRoute 只读取一次窗口默认 Agent，并在启动前后各自校验
// Agy 私聊边界，避免配置热重载把门禁与启动拆到两次读取之间。
func (h *Handler) resolveModelAgentForRoute(ctx context.Context, route modelAgentRoute) (string, agent.Agent, bool, bool) {
	if route.resolved {
		return route.resolvedName, route.resolvedAgent, false, route.resolvedAgent != nil
	}
	name := h.defaultAgentNameForRoute(route.routeUserID, route.platform, route.accountID)
	if strings.TrimSpace(name) == "" {
		return "", nil, false, false
	}
	if h.agyNamePrivateBlocked(name, route.agyPrivate) {
		return name, nil, true, false
	}
	ag, err := h.getAgent(ctx, name)
	if err != nil || ag == nil {
		return name, nil, false, false
	}
	if !route.agyPrivate && isAgyACPAgent(name, ag) {
		return name, ag, true, false
	}
	return name, ag, false, true
}

// groupModelSettingTargetsBoundSession 保证群聊内的修改只落在当前 route 已绑定的会话上。
// 群聊没有绑定或 Agent 不支持会话级配置时拒绝，避免静默跌落修改全局 Agent 默认值。
func (h *Handler) groupModelSettingTargetsBoundSession(route modelAgentRoute, name string, ag agent.Agent) bool {
	if !route.routeIsGroup {
		return true
	}
	if isCodexAgent(name, ag.Info()) {
		_, bound := h.currentCodexSessionSettingRef(route, name)
		return bound
	}
	if isClaudeAgent(name, ag.Info()) {
		_, bound := h.currentClaudeSessionSettingRef(route, name)
		return bound
	}
	if isPiRPCAgent(name, ag) {
		binding, ok := h.ensurePiSessions().bindingSnapshot(piBindingKey(route.routeUserID, name))
		return ok && binding.State == piBindingBound && strings.TrimSpace(binding.SessionPath) != ""
	}
	return false
}

func groupModelSettingRejectedText() string {
	return "群聊中只能修改当前窗口已绑定的会话配置。请先在私聊中修改 Agent 默认值，或发送 /cx ls、/cc ls 选择会话后再试。"
}
