package messaging

import (
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// detachUnauthorizedAgyBindings 取消撤权窗口的 Agy 任务、交互和绑定。
// 删除绑定与取消任务在同一绑定锁内完成，避免撤权扫描后新消息仍登记任务。
func (h *Handler) detachUnauthorizedAgyBindings(registry *platform.Registry, platformName platform.PlatformName, accountID string) {
	if registry == nil {
		return
	}
	accountID = strings.TrimSpace(accountID)
	for _, candidate := range h.ensureAgySessions().bindingsSnapshot() {
		if !strings.EqualFold(candidate.Platform, string(platformName)) ||
			strings.TrimSpace(candidate.AccountID) != accountID {
			continue
		}
		if registry.AllowsStoredIdentity(platformName, accountID, []string{candidate.AuthorizedIdentity}) {
			continue
		}
		h.detachUnauthorizedAgyBinding(registry, platformName, accountID, candidate)
	}
	h.detachUnauthorizedAgyActiveTasks(registry, platformName, accountID)
	// 无持久化绑定的窗口也可能持有 5 分钟导航缓存，撤权时必须按账号无条件清理。
	h.feishuNavSnapshots.clearAgyAccount(accountID)
	h.feishuWorkspaceChoices.clearKindAccount(feishuWorkspaceChoiceAgy, accountID)
}

// detachUnauthorizedAgyActiveTasks 兜底取消无绑定记录但仍属于该账号的 Agy 任务。
func (h *Handler) detachUnauthorizedAgyActiveTasks(registry *platform.Registry, platformName platform.PlatformName, accountID string) {
	type taskCandidate struct {
		task     *activeAgentTask
		route    string
		agent    string
		identity string
	}
	h.tasks.mu.Lock()
	var candidates []taskCandidate
	for _, candidate := range h.tasks.active {
		if candidate == nil {
			continue
		}
		candidate.mu.Lock()
		sameAccount := strings.EqualFold(string(candidate.writerPlatform), string(platformName)) &&
			strings.TrimSpace(candidate.writerAccountID) == accountID
		entry := taskCandidate{
			task: candidate, route: candidate.routeUserID,
			agent: candidate.agentName, identity: candidate.terminalDeliveryGuard.AuthorizedIdentity,
		}
		candidate.mu.Unlock()
		if !sameAccount {
			continue
		}
		candidates = append(candidates, entry)
	}
	h.tasks.mu.Unlock()
	for _, candidate := range candidates {
		if registry.AllowsStoredIdentity(platformName, accountID, []string{candidate.identity}) {
			continue
		}
		ag := h.runningAgent(candidate.agent)
		if ag == nil || !isAgyACPAgent(candidate.agent, ag) {
			continue
		}
		h.detachAgyTaskForRevocation(candidate.task)
		h.clearAgyAgentSession(agySessionBinding{RouteUserID: candidate.route, AgentName: candidate.agent})
	}
}

// detachUnauthorizedAgyBinding 在绑定锁内复核授权、删除绑定并取消任务。
func (h *Handler) detachUnauthorizedAgyBinding(
	registry *platform.Registry,
	platformName platform.PlatformName,
	accountID string,
	candidate agySessionBinding,
) {
	unlock := h.lockAgentExecution(agyBindingExecutionKey(candidate.BindingKey))
	defer unlock()
	current, ok := h.ensureAgySessions().bindingSnapshot(candidate.BindingKey)
	if !ok || !strings.EqualFold(current.Platform, string(platformName)) ||
		strings.TrimSpace(current.AccountID) != accountID ||
		registry.AllowsStoredIdentity(platformName, accountID, []string{current.AuthorizedIdentity}) {
		return
	}
	if err := h.ensureAgySessions().removeBinding(current.BindingKey); err != nil {
		log.Printf("[agy] 清理撤权绑定失败 platform=%s account=%s key=%q: %v", platformName, accountID, current.BindingKey, err)
	}
	// 持久化失败只保留绑定供后续重试，运行态与缓存必须立即清理。
	h.feishuNavSnapshots.clearAgyAccount(accountID)
	h.feishuWorkspaceChoices.clearBinding(current.BindingKey)
	h.detachAgyBindingForRevocation(current)
}

// detachAgyBindingForRevocation 取消活动任务、丢弃排队输入并清理 Agent 会话。
func (h *Handler) detachAgyBindingForRevocation(binding agySessionBinding) {
	h.tasks.mu.Lock()
	var tasks []*activeAgentTask
	for _, candidate := range h.tasks.active {
		if candidate == nil {
			continue
		}
		candidate.mu.Lock()
		matches := candidate.routeUserID == strings.TrimSpace(binding.RouteUserID) &&
			candidate.agentName == strings.TrimSpace(binding.AgentName)
		candidate.mu.Unlock()
		if matches {
			tasks = append(tasks, candidate)
		}
	}
	h.tasks.mu.Unlock()
	if len(tasks) == 0 {
		h.clearAgyAgentSession(binding)
		return
	}
	for _, task := range tasks {
		h.detachAgyTaskForRevocation(task)
	}
	h.clearAgyAgentSession(binding)
}

// detachAgyTaskForRevocation 丢弃暂存输入、脱离审批租约并取消单个活动任务。
func (h *Handler) detachAgyTaskForRevocation(task *activeAgentTask) {
	if task == nil {
		return
	}
	task.mu.Lock()
	pending := task.pending
	task.pending = pendingAgentTask{}
	cancel := task.cancel
	interactionLease := task.interactionLease
	task.detached = true
	task.phase = codexTaskStopping
	task.stopRequested = true
	task.mu.Unlock()
	pending.discard()
	if interactionLease != nil {
		interactionLease.forceDetach()
	}
	if cancel != nil {
		cancel()
	}
}

// clearAgyAgentSession 请求 Agent 丢弃内存映射，不调用 session/close。
func (h *Handler) clearAgyAgentSession(binding agySessionBinding) {
	ag := h.runningAgent(binding.AgentName)
	if ag == nil {
		return
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	if !ok {
		return
	}
	sessionAgent.ClearAgySession(buildAgyConversationID(binding.RouteUserID, binding.AgentName))
}
