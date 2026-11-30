package messaging

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

type cwdRoute struct {
	routeUserID string
	platform    platform.PlatformName
	accountID   string
}

// handleCwdForMessage 按消息身份判断 /cwd 权限，并用窗口路由键更新会话绑定。
func (h *Handler) handleCwdForMessage(trimmed string, msg platform.IncomingMessage, routeUserID string) string {
	routeUserID = strings.TrimSpace(routeUserID)
	if routeUserID == "" {
		routeUserID = msg.UserID
	}
	trimmed = strings.TrimSpace(trimmed)
	if isCwdCommand(trimmed) {
		if arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/cwd")); arg != "" {
			if !h.isAdminMessage(msg) {
				return "当前账号未授权切换工作目录，请将该身份加入当前机器人或平台的 allowed_users。"
			}
			if !isPrivatePlatformMessage(msg, routeUserID) {
				return "请在与当前机器人的私聊中切换工作目录。"
			}
		}
	}
	reply := h.handleCwdWithRoute(trimmed, []string{routeUserID}, cwdRoute{
		routeUserID: routeUserID,
		platform:    msg.Platform,
		accountID:   msg.AccountID,
	})
	if strings.HasPrefix(reply, "工作目录: ") {
		actor := strings.TrimSpace(msg.UserID)
		if identity, ok := msg.AuthorizedIdentity(); ok {
			actor = strings.TrimSpace(identity)
		}
		h.auditRecord(auditEntry{
			Platform: string(msg.Platform),
			User:     actor,
			Action:   "cwd_change",
			Summary:  strings.TrimPrefix(reply, "工作目录: "),
		})
	}
	return reply
}

func (h *Handler) handleCwdWithRoute(trimmed string, userID []string, route cwdRoute) string {
	trimmed = strings.TrimSpace(trimmed)
	if !isCwdCommand(trimmed) {
		return "用法: /cwd [路径]"
	}
	arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/cwd"))
	if arg == "" {
		return h.currentCwdStatusForRoute(route)
	}
	absPath, err := resolveCwdPath(arg)
	if err != nil {
		return err.Error()
	}
	agents := h.snapshotAgents()
	unlockRegistry := h.lockWorkspaceRegistryControl()
	defer unlockRegistry()
	if agentKind := h.hiddenCwdWorkspaceAgent(agents, absPath); agentKind != "" {
		namespace := workspaceAgentNamespace(agentKind)
		return fmt.Sprintf(
			"该 %s 工作空间已从 WeClaw 导航中移除，请先在已授权账号私聊中发送 /%s workspace add <路径> 重新登记。",
			workspaceAgentLabel(agentKind), namespace,
		)
	}
	// Active Claude tasks hold the session execution lock for their whole
	// prompt. Check before acquiring binding locks so /cwd rejects immediately
	// instead of waiting behind that writer lease.
	if h.hasActiveClaudeTaskForCwd(userID, agents) {
		return "当前 Claude 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	release := h.lockCwdBindings(userID, agents)
	defer release()
	if h.hasActiveClaudeTaskForCwd(userID, agents) {
		return "当前 Claude 任务正在运行，请等待任务结束或先发送 /stop。"
	}
	if err := h.releaseClaudeWorkspacesForCwd(userID, agents, absPath); err != nil {
		log.Printf("[handler] /cwd 切换前更新 Claude 绑定失败: %v", err)
		return "切换 Claude 工作空间失败，请稍后重试。"
	}
	h.updateAgentWorkingDirectories(absPath, agents)
	h.recordActiveWorkspaceForUser(userID, agents, absPath)
	return fmt.Sprintf("工作目录: %s", absPath)
}

func (h *Handler) hiddenCwdWorkspaceAgent(agents map[string]agent.Agent, workspaceRoot string) string {
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ag := agents[name]
		kind := ""
		switch {
		case isCodexAgent(name, ag.Info()):
			kind = "codex"
		case isClaudeAgent(name, ag.Info()):
			kind = "claude"
		default:
			continue
		}
		if h.workspaceRegistrySnapshot(name).IsHidden(workspaceRoot) {
			return kind
		}
	}
	return ""
}

func (h *Handler) releaseClaudeWorkspacesForCwd(userIDs []string, agents map[string]agent.Agent, workspaceRoot string) error {
	if len(userIDs) == 0 || strings.TrimSpace(userIDs[0]) == "" {
		return nil
	}
	names := make([]string, 0, len(agents))
	for name, ag := range agents {
		if isClaudeAgent(name, ag.Info()) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if err := h.releaseClaudeWorkspaceForUser(context.Background(), userIDs[0], name, agents[name], workspaceRoot); err != nil {
			return err
		}
	}
	return nil
}

// currentCwdStatusForRoute 返回当前消息窗口实际选择的 Agent 与工作空间，不修改任何 binding 或运行时 cwd。
func (h *Handler) currentCwdStatusForRoute(route cwdRoute) string {
	name := h.defaultAgentNameForRoute(route.routeUserID, route.platform, route.accountID)
	if strings.TrimSpace(name) == "" {
		return "未配置默认 Agent。"
	}
	h.mu.RLock()
	ag := h.agents[name]
	workspaceRoot := h.agentWorkDirs[name]
	h.mu.RUnlock()
	if ag == nil {
		return wechatCommandText("工作目录: "+firstNonBlank(workspaceRoot, defaultAttachmentWorkspace()), "agent: "+name+"（未启动）")
	}
	switch {
	case isCodexAgent(name, ag.Info()):
		if route.routeUserID != "" {
			if current, ok := h.ensureCodexSessions().getActiveWorkspace(codexBindingKey(route.routeUserID, name)); ok {
				workspaceRoot = normalizeCodexWorkspaceRoot(current)
			}
		}
		if workspaceRoot == "" {
			workspaceRoot = h.codexWorkspaceRoot(name)
		}
	case isClaudeAgent(name, ag.Info()):
		workspaceRoot = h.claudeWorkspaceRootForUser(route.routeUserID, name, ag)
	default:
		workspaceRoot = firstNonBlank(workspaceRoot, defaultAttachmentWorkspace())
	}
	return wechatCommandText("工作目录: "+workspaceRoot, "agent: "+name)
}

// resolveCwdPath 展开用户目录并校验目标确实是目录。
func resolveCwdPath(arg string) (string, error) {
	if home, err := os.UserHomeDir(); err == nil {
		if arg == "~" {
			arg = home
		} else if strings.HasPrefix(arg, "~/") {
			arg = filepath.Join(home, arg[2:])
		}
	}
	absPath, err := filepath.Abs(arg)
	if err != nil {
		return "", fmt.Errorf("路径无效: %v", err)
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %s", absPath)
	}
	realPath = filepath.Clean(realPath)
	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %s", realPath)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("路径不是目录: %s", realPath)
	}
	return realPath, nil
}

// snapshotAgents 复制 Agent 映射，避免后续流程持有 Handler 主锁。
func (h *Handler) snapshotAgents() map[string]agent.Agent {
	h.mu.RLock()
	agents := make(map[string]agent.Agent, len(h.agents))
	for name, ag := range h.agents {
		agents[name] = ag
	}
	h.mu.RUnlock()
	return agents
}

// updateAgentWorkingDirectories 更新运行时和 Handler 中记录的 Agent 工作目录。
func (h *Handler) updateAgentWorkingDirectories(absPath string, agents map[string]agent.Agent) {
	for name, ag := range agents {
		ag.SetCwd(absPath)
		log.Printf("[handler] updated cwd for agent %s: %s", name, absPath)
	}

	h.mu.Lock()
	if h.agentWorkDirs == nil {
		h.agentWorkDirs = make(map[string]string)
	}
	for name := range agents {
		h.agentWorkDirs[name] = absPath
	}
	h.mu.Unlock()
}

// lockCwdBindings 按固定顺序锁定当前用户的所有会话绑定，避免工作空间与任务快照交错。
func (h *Handler) lockCwdBindings(userIDs []string, agents map[string]agent.Agent) func() {
	if len(userIDs) == 0 || strings.TrimSpace(userIDs[0]) == "" {
		return func() {}
	}
	keys := make([]string, 0)
	for name, ag := range agents {
		if isCodexAgent(name, ag.Info()) {
			keys = append(keys, codexBindingExecutionKey(codexBindingKey(userIDs[0], name)))
		}
		if isClaudeAgent(name, ag.Info()) {
			keys = append(keys, claudeBindingExecutionKey(claudeBindingKey(userIDs[0], name)))
		}
	}
	sort.Strings(keys)
	unlocks := make([]func(), 0, len(keys))
	for _, key := range keys {
		unlocks = append(unlocks, h.lockAgentExecution(key))
	}
	return func() {
		for index := len(unlocks) - 1; index >= 0; index-- {
			unlocks[index]()
		}
	}
}

// hasActiveClaudeTaskForCwd 判断工作目录切换是否会覆盖正在执行的 Claude 绑定。
func (h *Handler) hasActiveClaudeTaskForCwd(userIDs []string, agents map[string]agent.Agent) bool {
	if len(userIDs) == 0 || strings.TrimSpace(userIDs[0]) == "" {
		return false
	}
	for name, ag := range agents {
		if !isClaudeAgent(name, ag.Info()) {
			continue
		}
		key := h.agentExecutionKeyForRoute(userIDs[0], userIDs[0], name, ag)
		if _, active := h.activeTask(key); active {
			return true
		}
	}
	return false
}

func (h *Handler) recordActiveWorkspaceForUser(userIDs []string, agents map[string]agent.Agent, workspaceRoot string) {
	if len(userIDs) == 0 || strings.TrimSpace(userIDs[0]) == "" {
		return
	}
	for name, ag := range agents {
		if isCodexAgent(name, ag.Info()) {
			h.ensureCodexSessions().setActiveWorkspace(codexBindingKey(userIDs[0], name), workspaceRoot)
		}
	}
}
