package messaging

import (
	"context"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

type codexSessionCommandRuntime struct {
	ctx             context.Context
	externalTaskCtx context.Context
	req             codexSessionCommandRequest
	actorUserID     string
	routeUserID     string
	admin           bool
	private         bool
	fields          []string
	agentName       string
	agent           agent.Agent
	bindingKey      string
	workspaceRoot   string
	renameSpec      *sessionRenameCommandSpec
}

type codexSessionCommandPreparation struct {
	runtime codexSessionCommandRuntime
	result  navigationCommandResult
	unlock  func()
	ready   bool
}

// prepareCodexSessionCommand 解析路由并在同一绑定锁内准备命令运行状态。
func (h *Handler) prepareCodexSessionCommand(ctx context.Context, req codexSessionCommandRequest) codexSessionCommandPreparation {
	actorUserID, routeUserID := normalizeCodexCommandUsers(req)
	if spec, handled, err := parseSessionVisibilityCommand(req.Trimmed, "/cx"); handled {
		if err != nil {
			return codexSessionCommandPreparation{result: textNavigationResult(err.Error())}
		}
		agentName, ok := h.codexAgentName()
		if !ok {
			return codexSessionCommandPreparation{result: textNavigationResult("当前没有配置 codex agent")}
		}
		result := h.handleSessionVisibilityCommand(sessionVisibilityCommandRequest{
			Context: ctx, ActorUserID: actorUserID, RouteUserID: routeUserID,
			AgentName: agentName, AgentKind: "codex", BindingKey: codexBindingKey(routeUserID, agentName),
			Platform: req.Platform, Admin: h.codexSessionCommandAdmin(req, actorUserID), Private: req.Private, Spec: spec,
		})
		return codexSessionCommandPreparation{result: textNavigationResult(result)}
	}
	if spec, handled, err := parseWorkspaceCommand(req.Trimmed, "/cx"); handled {
		if err != nil {
			return codexSessionCommandPreparation{result: textNavigationResult(err.Error())}
		}
		agentName, ok := h.codexAgentName()
		if !ok {
			return codexSessionCommandPreparation{result: textNavigationResult("当前没有配置 codex agent")}
		}
		result := h.handleWorkspaceCommand(workspaceCommandRequest{
			Context: ctx, ActorUserID: actorUserID, RouteUserID: routeUserID,
			AgentName: agentName, AgentKind: "codex", BindingKey: codexBindingKey(routeUserID, agentName),
			Platform: req.Platform, Admin: h.codexSessionCommandAdmin(req, actorUserID), Private: req.Private, Spec: spec,
		})
		return codexSessionCommandPreparation{result: textNavigationResult(result)}
	}
	renameSpec, renameHandled, renameErr := parseSessionRenameCommand(req.Trimmed, "/cx")
	if renameHandled && renameErr != nil {
		return codexSessionCommandPreparation{result: textNavigationResult(renameErr.Error())}
	}
	fields := strings.Fields(req.Trimmed)
	if len(fields) < 2 || fields[1] == "help" {
		return codexSessionCommandPreparation{result: textNavigationResult(buildCodexSessionHelpText())}
	}
	if fields[1] == "model" && isCodexModelStatusArgs(fields[2:]) {
		return codexSessionCommandPreparation{result: textNavigationResult(h.renderCodexModelStatusFromConfig())}
	}
	if fields[1] == "ls" {
		return h.prepareCodexListCommand(req, actorUserID, routeUserID)
	}
	if fields[1] == "cd" {
		return h.prepareCodexCdCommand(ctx, req, actorUserID, routeUserID, fields)
	}
	agentName, ag, err := h.getCodexSessionAgent(ctx)
	if err != nil {
		return codexSessionCommandPreparation{result: textNavigationResult(err.Error())}
	}
	unlockRegistry := func() {}
	if codexCommandRequiresWorkspaceRegistryControl(fields[1]) {
		unlockRegistry = h.lockWorkspaceRegistryControl()
	}
	runtime := codexSessionCommandRuntime{
		ctx: ctx, req: req, actorUserID: actorUserID, routeUserID: routeUserID,
		admin: h.codexSessionCommandAdmin(req, actorUserID), private: req.Private, fields: fields,
		agentName: agentName, agent: ag,
		bindingKey:    codexBindingKey(routeUserID, agentName),
		workspaceRoot: h.codexWorkspaceRootForRoute(actorUserID, routeUserID, agentName, ag),
	}
	if renameHandled {
		runtime.renameSpec = &renameSpec
	}
	unlock, err := h.lockCodexSessionBinding(ctx, runtime.bindingKey, fields[1])
	if err != nil {
		unlockRegistry()
		return codexSessionCommandPreparation{result: textNavigationResult(
			"前一项 Codex 会话操作仍在处理，本次命令未执行。",
		)}
	}
	if reply := h.rejectHiddenCodexWorkspace(runtime.bindingKey, agentName, runtime.workspaceRoot, fields); reply != "" {
		unlock()
		unlockRegistry()
		return codexSessionCommandPreparation{result: textNavigationResult(reply)}
	}
	h.ensureCodexSessions().ensureWorkspace(runtime.bindingKey, runtime.workspaceRoot)
	h.syncCodexThreadFromAgent(routeUserID, agentName, runtime.workspaceRoot, ag)
	return codexSessionCommandPreparation{runtime: runtime, unlock: func() {
		unlock()
		unlockRegistry()
	}, ready: true}
}

func codexCommandRequiresWorkspaceRegistryControl(command string) bool {
	if isCodexShortSelectionToken(command) {
		return true
	}
	switch command {
	case "new", "switch", "rename", "archive":
		return true
	default:
		return false
	}
}

// prepareCodexCdCommand 先用本地目录解析工作空间；只有唯一会话需要自动绑定时才延迟启动共享 Host。
func (h *Handler) prepareCodexCdCommand(
	ctx context.Context,
	req codexSessionCommandRequest,
	actorUserID string,
	routeUserID string,
	fields []string,
) codexSessionCommandPreparation {
	if len(fields) != 3 {
		return codexSessionCommandPreparation{result: textNavigationResult("用法: /cx cd <编号|工作空间名|..>")}
	}
	agentName, ok := h.codexAgentName()
	if !ok {
		return codexSessionCommandPreparation{result: textNavigationResult("当前没有配置 codex agent")}
	}
	runtime := codexSessionCommandRuntime{
		ctx: ctx, req: req, actorUserID: actorUserID, routeUserID: routeUserID,
		admin: h.codexSessionCommandAdmin(req, actorUserID), private: req.Private, fields: fields,
		agentName:  agentName,
		agent:      h.AgentByName(agentName),
		bindingKey: codexBindingKey(routeUserID, agentName),
	}
	unlockRegistry := h.lockWorkspaceRegistryControl()
	unlock, err := h.lockCodexSessionBinding(ctx, runtime.bindingKey, fields[1])
	if err != nil {
		unlockRegistry()
		return codexSessionCommandPreparation{result: textNavigationResult(
			"前一项 Codex 会话操作仍在处理，本次命令未执行。",
		)}
	}
	return codexSessionCommandPreparation{runtime: runtime, unlock: func() {
		unlock()
		unlockRegistry()
	}, ready: true}
}

// prepareCodexListCommand 直接读取本地 Codex App 目录，避免只读列表冷启动共享 Host。
func (h *Handler) prepareCodexListCommand(req codexSessionCommandRequest, actorUserID string, routeUserID string) codexSessionCommandPreparation {
	agentName, ok := h.codexAgentName()
	if !ok {
		return codexSessionCommandPreparation{result: textNavigationResult("当前没有配置 codex agent")}
	}
	bindingKey := codexBindingKey(routeUserID, agentName)
	admin := h.codexSessionCommandAdmin(req, actorUserID)
	return codexSessionCommandPreparation{result: cardNavigationResult(
		h.renderCodexListForAccess(bindingKey, actorUserID, admin),
	)}
}

// codexSessionCommandAdmin 只接受入口从 Registry capability 投影的决定。
func (h *Handler) codexSessionCommandAdmin(req codexSessionCommandRequest, actorUserID string) bool {
	return req.Admin
}

// normalizeCodexCommandUsers 补齐真实用户和平台路由用户。
func normalizeCodexCommandUsers(req codexSessionCommandRequest) (string, string) {
	actorUserID := strings.TrimSpace(req.ActorUserID)
	routeUserID := strings.TrimSpace(req.RouteUserID)
	if routeUserID == "" {
		routeUserID = actorUserID
	}
	if actorUserID == "" {
		actorUserID = routeUserID
	}
	return actorUserID, routeUserID
}

// dispatchCodexSessionCommand 按职责分组分发命令，保持每个分支函数可独立验证。
func (h *Handler) dispatchCodexSessionCommand(runtime codexSessionCommandRuntime) navigationCommandResult {
	if result, handled := h.dispatchCodexNavigationCommand(runtime); handled {
		return result
	}
	if result, handled := h.dispatchCodexUtilityCommand(runtime); handled {
		return result
	}
	return h.dispatchCodexMutationCommand(runtime)
}

// dispatchCodexNavigationCommand 处理只读信息和工作空间导航命令。
func (h *Handler) dispatchCodexNavigationCommand(runtime codexSessionCommandRuntime) (navigationCommandResult, bool) {
	fields := runtime.fields
	if len(fields) == 2 && isCodexShortSelectionToken(fields[1]) {
		return h.handleCodexShortSelection(runtime.ctx, runtime.shortSelectionRequest()), true
	}
	switch fields[1] {
	case "whoami":
		return textNavigationResult(h.renderCodexWhoami(runtime.bindingKey, runtime.workspaceRoot)), true
	case "ls":
		return cardNavigationResult(h.renderCodexListForAccess(runtime.bindingKey, runtime.actorUserID, runtime.admin)), true
	case "cd":
		if len(fields) != 3 {
			return textNavigationResult("用法: /cx cd <编号|工作空间名|..>"), true
		}
		return h.handleCodexCdResult(runtime.workspaceCdRequest(fields[2])), true
	case "pwd":
		return textNavigationResult(h.renderCodexPwd(runtime.bindingKey)), true
	default:
		return navigationCommandResult{}, false
	}
}

// dispatchCodexUtilityCommand 处理状态、配额和兼容入口命令。
func (h *Handler) dispatchCodexUtilityCommand(runtime codexSessionCommandRuntime) (navigationCommandResult, bool) {
	fields := runtime.fields
	switch fields[1] {
	case "status":
		if len(fields) != 2 {
			return textNavigationResult("用法: /cx status"), true
		}
		return h.renderCodexStatus(runtime), true
	case "quota":
		return h.codexNoArgCommandResult(fields, "/cx quota", func() string { return h.renderCodexQuota(runtime.ctx, runtime.agent) })
	case "account":
		return h.dispatchCodexAccountCommand(runtime), true
	case "clean":
		return h.codexNoArgCommandResult(fields, "/cx clean", func() string { return h.handleCodexClean(runtime.bindingKey) })
	case "release":
		return textNavigationResult(h.handleCodexReleaseCommand(runtime)), true
	case "app":
		return h.codexNoArgCommandResult(fields, "/cx app", func() string { return codexSingleHostEntryDisabled("app") })
	case "cli":
		return h.codexNoArgCommandResult(fields, "/cx cli", func() string { return codexSingleHostEntryDisabled("cli") })
	case "attach":
		return h.codexNoArgCommandResult(fields, "/cx attach", func() string { return codexSingleHostEntryDisabled("attach") })
	case "detach":
		return h.codexNoArgCommandResult(fields, "/cx detach", func() string { return codexSingleHostEntryDisabled("detach") })
	default:
		return navigationCommandResult{}, false
	}
}

func codexSingleHostEntryDisabled(command string) string {
	return wechatCommandText(
		"/cx "+command+" 已停用。",
		"Codex 现在由单一共享 app-server 执行；启动独立 App、CLI 或 Companion 会重新产生第二个 writer。",
		"请使用 /cx ls、/cx new 和 /cx switch 管理共享会话。",
	)
}

// codexNoArgCommandResult 统一校验无参数命令并返回纯文本结果。
func (h *Handler) codexNoArgCommandResult(fields []string, usage string, run func() string) (navigationCommandResult, bool) {
	if len(fields) != 2 {
		return textNavigationResult("用法: " + usage), true
	}
	return textNavigationResult(run()), true
}

// dispatchCodexMutationCommand 处理模型、新建、归档和切换会话命令。
func (h *Handler) dispatchCodexMutationCommand(runtime codexSessionCommandRuntime) navigationCommandResult {
	fields := runtime.fields
	switch fields[1] {
	case "model":
		return textNavigationResult(h.handleCodexModelCommand(runtime.ctx, runtime.agent, fields[2:]))
	case "new":
		return h.handleCodexNewForRouteResult(codexNewRequest{
			ctx: runtime.ctx, taskContext: runtime.externalTaskCtx,
			actorUserID: runtime.actorUserID, userID: runtime.routeUserID,
			authorizedIdentity: runtime.req.AuthorizedIdentity,
			routeIsGroup:       runtime.req.RouteIsGroup,
			agentName:          runtime.agentName, workspaceRoot: runtime.workspaceRoot,
			agent:    runtime.agent,
			platform: runtime.req.Platform, accountID: runtime.req.AccountID,
			reply: runtime.req.Reply,
		})
	case "archive":
		// 归档主机级共享 thread 会解除当前窗口绑定，群聊统一要求私聊门禁。
		if runtime.req.RouteIsGroup || (!runtime.private && runtime.req.Platform == platform.PlatformFeishu) {
			return textNavigationResult("归档 Codex 会话会修改主机级共享历史，只允许在私聊中执行。")
		}
		return textNavigationResult(h.handleCodexArchiveCommand(runtime))
	case "rename":
		return textNavigationResult(h.handleCodexRenameCommand(runtime))
	case "switch":
		return h.dispatchCodexSwitchCommand(runtime)
	default:
		return textNavigationResult(buildCodexSessionHelpText())
	}
}

// dispatchCodexSwitchCommand 校验并执行会话切换命令。
func (h *Handler) dispatchCodexSwitchCommand(runtime codexSessionCommandRuntime) navigationCommandResult {
	if len(runtime.fields) != 3 {
		return textNavigationResult("用法: /cx switch <编号|threadId>")
	}
	text := h.handleCodexSwitchForRouteWithOptions(codexSwitchRequest{
		ctx: runtime.ctx, userID: runtime.routeUserID, agentName: runtime.agentName,
		workspaceRoot: runtime.workspaceRoot, agent: runtime.agent,
		target: runtime.fields[2],
		options: codexSwitchOptions{
			actorUserID: runtime.actorUserID, authorizedIdentity: runtime.req.AuthorizedIdentity,
			routeIsGroup: runtime.req.RouteIsGroup, platform: runtime.req.Platform,
			accountID: runtime.req.AccountID, reply: runtime.req.Reply,
			externalTaskCtx: runtime.externalTaskCtx,
		},
	})
	return textNavigationResult(text)
}

// shortSelectionRequest 构造短编号选择请求。
func (runtime codexSessionCommandRuntime) shortSelectionRequest() codexShortSelectionRequest {
	return codexShortSelectionRequest{
		UserID: runtime.routeUserID, ActorUserID: runtime.actorUserID, AuthorizedIdentity: runtime.req.AuthorizedIdentity,
		RouteIsGroup: runtime.req.RouteIsGroup,
		AgentName:    runtime.agentName, WorkspaceRoot: runtime.workspaceRoot,
		Agent: runtime.agent, BindingKey: runtime.bindingKey, Target: runtime.fields[1],
		Platform:  runtime.req.Platform,
		AccountID: runtime.req.AccountID, Reply: runtime.req.Reply, Admin: runtime.admin,
		TaskContext: runtime.externalTaskCtx,
	}
}

// workspaceCdRequest 构造工作空间切换请求。
func (runtime codexSessionCommandRuntime) workspaceCdRequest(target string) codexWorkspaceCdRequest {
	return codexWorkspaceCdRequest{
		Context: runtime.ctx, TaskContext: runtime.externalTaskCtx,
		UserID: runtime.routeUserID, ActorUserID: runtime.actorUserID, AuthorizedIdentity: runtime.req.AuthorizedIdentity,
		RouteIsGroup: runtime.req.RouteIsGroup,
		BindingKey:   runtime.bindingKey,
		AgentName:    runtime.agentName, Target: target, Agent: runtime.agent,
		Platform: runtime.req.Platform, AccountID: runtime.req.AccountID,
		Reply: runtime.req.Reply, Admin: runtime.admin,
	}
}
