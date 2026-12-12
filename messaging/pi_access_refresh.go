package messaging

import (
	"context"
	"log"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

// detachUnauthorizedPiBindings 取消撤权窗口的 Pi 任务、交互和绑定。
// 该函数在 codexFollowerDeliveryMu 之外运行，不等待任务终态投递。
func (h *Handler) detachUnauthorizedPiBindings(registry *platform.Registry, platformName platform.PlatformName, accountID string) {
	if registry == nil {
		return
	}
	accountID = strings.TrimSpace(accountID)
	for _, binding := range h.ensurePiSessions().bindingsSnapshot() {
		if !strings.EqualFold(binding.Platform, string(platformName)) ||
			strings.TrimSpace(binding.AccountID) != accountID {
			continue
		}
		if registry.AllowsStoredIdentity(platformName, accountID, []string{binding.AuthorizedIdentity}) {
			continue
		}
		h.feishuNavSnapshots.clearPiAccount(accountID)
		h.feishuWorkspaceChoices.clearBinding(binding.BindingKey)
		h.detachPiBindingForRevocation(binding)
	}
	if _, err := h.ensurePiSessions().clearBindingsForRevocation(func(binding piSessionBinding) bool {
		return strings.EqualFold(binding.Platform, string(platformName)) &&
			strings.TrimSpace(binding.AccountID) == accountID &&
			!registry.AllowsStoredIdentity(platformName, accountID, []string{binding.AuthorizedIdentity})
	}); err != nil {
		log.Printf("[pi] 清理撤权绑定失败 platform=%s account=%s: %v", platformName, accountID, err)
	}
}

// detachPiBindingForRevocation 取消活动任务、丢弃排队输入并清理 Agent 会话。
func (h *Handler) detachPiBindingForRevocation(binding piSessionBinding) {
	h.tasks.mu.Lock()
	var task *activeAgentTask
	for _, candidate := range h.tasks.active {
		if candidate == nil {
			continue
		}
		candidate.mu.Lock()
		matches := candidate.routeUserID == strings.TrimSpace(binding.RouteUserID) &&
			candidate.agentName == strings.TrimSpace(binding.AgentName)
		candidate.mu.Unlock()
		if matches {
			task = candidate
			break
		}
	}
	h.tasks.mu.Unlock()
	if task == nil {
		if ag := h.runningAgent(binding.AgentName); ag != nil {
			if sessionAgent, ok := ag.(agent.PiRPCSessionAgent); ok {
				sessionAgent.ClearPiSession(buildPiConversationID(binding.RouteUserID, binding.AgentName, binding.WorkspaceRoot))
			}
		}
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
	h.clearPiAgentSession(binding)
}

// clearPiAgentSession 停止关联 Pi 会话并请求 Agent 丢弃内存绑定。
func (h *Handler) clearPiAgentSession(binding piSessionBinding) {
	ag := h.runningAgent(binding.AgentName)
	if ag == nil {
		return
	}
	conversationID := buildPiConversationID(binding.RouteUserID, binding.AgentName, binding.WorkspaceRoot)
	if control, ok := ag.(agent.PiRPCTaskControlAgent); ok {
		stopCtx, cancel := context.WithTimeout(context.Background(), piRPCDetachTimeout)
		defer cancel()
		if err := control.StopPi(stopCtx, conversationID); err != nil {
			log.Printf("[pi] 撤权停止任务失败 conversation=%q: %v", conversationID, err)
		}
	}
	if sessionAgent, ok := ag.(agent.PiRPCSessionAgent); ok {
		sessionAgent.ClearPiSession(conversationID)
	}
}
