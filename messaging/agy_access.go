package messaging

import (
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

const (
	agyPrivateOnlyText          = "Antigravity CLI（/agy）仅支持私聊使用，请改为私聊机器人后重试。"
	agyAuthorizationRevokedText = "当前 Agy 授权已失效，请重新授权后重试。"
	canonicalAgyAgentName       = "agy"
)

// isAgyACPAgent 只按运行态能力识别 Agy，不依赖命令路径或展示名称。
func isAgyACPAgent(_ string, ag agent.Agent) bool {
	if ag == nil {
		return false
	}
	sessionAgent, ok := ag.(agent.AgyACPSessionAgent)
	return ok && sessionAgent.IsAgyACP()
}

// isConfiguredAgyAgent 在不启动子进程的前提下识别已配置的 Agy 入口。
func (h *Handler) isConfiguredAgyAgent(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if ag, ok := h.agents[name]; ok && isAgyACPAgent(name, ag) {
		return true
	}
	for _, meta := range h.agentMetas {
		if meta.Name != name || !strings.EqualFold(name, canonicalAgyAgentName) {
			continue
		}
		if strings.TrimSpace(meta.Type) == "" || strings.EqualFold(meta.Type, "acp") {
			return true
		}
	}
	return false
}

// configuredAgyAgentMeta 返回配置中的 Agy 名称与类型，不触发懒启动。
func (h *Handler) configuredAgyAgentMeta() (string, string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for name, ag := range h.agents {
		if strings.EqualFold(name, canonicalAgyAgentName) && isAgyACPAgent(name, ag) {
			return name, ag.Info().Type, true
		}
	}
	for _, meta := range h.agentMetas {
		if strings.EqualFold(meta.Name, canonicalAgyAgentName) {
			return meta.Name, meta.Type, true
		}
	}
	return "", "", false
}

// isAgyPrivateMessage 只接受飞书严格私聊与微信用户对用户私聊。
func isAgyPrivateMessage(msg platform.IncomingMessage, routeUserID string) bool {
	switch msg.Platform {
	case platform.PlatformFeishu:
		return isFeishuPrivateMessage(msg, routeUserID)
	case platform.PlatformWeChat:
		if msg.Route.IsGroup {
			return false
		}
		userID := strings.TrimSpace(msg.UserID)
		if userID == "" {
			return false
		}
		chatID := strings.TrimSpace(msg.ChatID)
		if chatID == "" || chatID != userID {
			return false
		}
		candidate := firstNonBlank(strings.TrimSpace(routeUserID), strings.TrimSpace(msg.SessionRouteKey()))
		if candidate == "" {
			return true
		}
		if strings.Contains(strings.ToLower(candidate), ":group:") {
			return false
		}
		if candidate == userID || candidate == "wechat:"+userID {
			return true
		}
		accountID := strings.TrimSpace(msg.AccountID)
		return accountID != "" && candidate == "wechat:"+accountID+":"+userID
	default:
		return false
	}
}

// agyNamePrivateBlocked 判断目标名称是否必须在私聊中才能继续。
func (h *Handler) agyNamePrivateBlocked(name string, private bool) bool {
	return !private && h.isConfiguredAgyAgent(name)
}

// agyNamesContainBlocked 判断一组目标中是否存在非私聊 Agy。
func (h *Handler) agyNamesContainBlocked(names []string, private bool) bool {
	for _, name := range names {
		if h.agyNamePrivateBlocked(name, private) {
			return true
		}
	}
	return false
}

// platformRegistrySnapshot 返回当前访问控制注册表，供任务登记前复核授权。
func (h *Handler) platformRegistrySnapshot() *platform.Registry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.platformRegistry
}

// agyRouteAuthorized 在登记或提交 Agy 状态前复核当前身份仍被账号授权。
func (h *Handler) agyRouteAuthorized(platformName platform.PlatformName, accountID string, authorizedIdentity string) bool {
	registry := h.platformRegistrySnapshot()
	if registry == nil {
		return true
	}
	return registry.AllowsStoredIdentity(platformName, accountID, []string{authorizedIdentity})
}
