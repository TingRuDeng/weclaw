package messaging

import (
	"strings"

	"github.com/fastclaw-ai/weclaw/platform"
)

// isPrivatePlatformMessage 只把可证明为私聊的窗口用于主机级控制命令。
// 飞书卡片回调不再携带 chat_type，因此必须从 adapter 固定的 route key 恢复范围，并校验 DM 会话归属。
func isPrivatePlatformMessage(msg platform.IncomingMessage, routeUserID string) bool {
	if msg.Platform != platform.PlatformFeishu {
		return true
	}
	if msg.Route.IsGroup {
		return false
	}
	candidateRoute := strings.TrimSpace(routeUserID)
	if candidateRoute == "" {
		candidateRoute = strings.TrimSpace(msg.SessionRouteKey())
	}
	if dmChatID, dmOpenID, isDMRoute := parseFeishuDMRouteKey(candidateRoute); isDMRoute {
		if msgChat := strings.TrimSpace(msg.ChatID); msgChat != "" && dmChatID != msgChat {
			return false
		}
		if msgUser := strings.TrimSpace(msg.UserID); msgUser != "" && dmOpenID != msgUser {
			return false
		}
	}
	chatType := ""
	if msg.Metadata != nil {
		chatType = strings.ToLower(strings.TrimSpace(msg.Metadata["feishu_chat_type"]))
	}
	switch chatType {
	case "group", "topic_group":
		return false
	case "p2p", "private", "direct":
		return true
	}
	route := ":" + strings.ToLower(candidateRoute) + ":"
	if strings.Contains(route, ":group:") {
		return false
	}
	return strings.Contains(route, ":dm:")
}

func parseFeishuDMRouteKey(routeKey string) (chatID string, openID string, ok bool) {
	parts := strings.Split(strings.TrimSpace(routeKey), ":")
	if len(parts) < 4 || parts[0] != "feishu" {
		return "", "", false
	}
	for i := 1; i < len(parts); i++ {
		if parts[i] != "dm" {
			continue
		}
		if i+2 >= len(parts) {
			return "", "", false
		}
		chat := strings.TrimSpace(parts[i+1])
		user := strings.TrimSpace(parts[i+2])
		if chat == "" || user == "" {
			return "", "", false
		}
		return chat, user, true
	}
	return "", "", false
}

func isPrivateCodexCommandMessage(msg platform.IncomingMessage, routeUserID string) bool {
	return isPrivatePlatformMessage(msg, routeUserID)
}
