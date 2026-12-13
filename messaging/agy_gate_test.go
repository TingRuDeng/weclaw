package messaging

import (
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestAgyPrivateGateRejectsEveryNonPrivateEntry(t *testing.T) {
	feishuGroup := agyFeishuGroupMessage
	tests := []struct {
		name string
		msg  func(string) platform.IncomingMessage
		text string
	}{
		{"飞书群 /agy ls", feishuGroup, "/agy ls"},
		{"飞书群 /agy", feishuGroup, "/agy"},
		{"飞书群 /agy hello", feishuGroup, "/agy hello"},
		{"飞书群 @agy", feishuGroup, "@agy"},
		{"飞书群 @agy hello", feishuGroup, "@agy hello"},
		{"飞书群 @agy @cx hello", feishuGroup, "@agy @cx hello"},
		{"飞书群 默认 agy", feishuGroup, "hello"},
		{"飞书群 /new", feishuGroup, "/new"},
		{"飞书群 /model", feishuGroup, "/model"},
		{"飞书群 /model id", feishuGroup, "/model gemini-4-pro"},
		{"飞书群 /reasoning", feishuGroup, "/reasoning"},
		{"飞书群 /reasoning high", feishuGroup, "/reasoning high"},
		{"微信群 IsGroup", agyWeChatGroupMessage, "/agy ls"},
		{"微信群 ChatID 不同", func(text string) platform.IncomingMessage {
			msg := agyWeChatPrivateMessage(text)
			msg.ChatID = "another-chat"
			return msg
		}, "/agy ls"},
		{"微信群 group route", func(text string) platform.IncomingMessage {
			msg := agyWeChatPrivateMessage(text)
			msg.Route = platform.SessionRoute{Key: "wechat:bot-1:group:group-chat"}
			return msg
		}, "/agy ls"},
		{"未知平台", func(text string) platform.IncomingMessage {
			msg := agyFeishuPrivateMessage(text)
			msg.Platform = platform.PlatformName("unknown")
			msg.Route = platform.SessionRoute{Key: "unknown:user"}
			return msg
		}, "/agy ls"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newAgyTestFixture(t)
			groupRoute := platformMessageRouteUserID(agyFeishuGroupMessage(""))
			fixture.h.antigravityMu.Lock()
			fixture.h.antigravityBindings = map[string]*antigravityBinding{
				antigravityBindingKey("bot", groupRoute): {},
			}
			fixture.h.antigravityMu.Unlock()
			reply := newAgyTestReply()

			runAgyTestMessage(t, fixture, tc.msg(tc.text), reply)

			if !containsAgyText(reply, agyPrivateOnlyText) {
				t.Fatalf("reply=%#v, want private-only rejection", reply.TextsSnapshot())
			}
			if calls := fixture.factoryCalls.Load(); calls != 0 {
				t.Fatalf("Agy factory calls=%d, want zero before getAgent", calls)
			}
			if selected, ok := fixture.h.ensureAgentSessions().Get(groupRoute); ok && selected != "" {
				t.Fatalf("default agent changed to %q", selected)
			}
			fixture.h.antigravityMu.Lock()
			_, bindingExists := fixture.h.antigravityBindings[antigravityBindingKey("bot", groupRoute)]
			fixture.h.antigravityMu.Unlock()
			if !bindingExists {
				t.Fatal("desktop /ag binding was cleared by rejected Agy message")
			}
		})
	}
}

func TestAgyPrivateGateAcceptsStrictPrivateMessages(t *testing.T) {
	tests := []struct {
		name string
		msg  platform.IncomingMessage
	}{
		{"飞书私聊", agyFeishuPrivateMessage("/agy ls")},
		{"微信私聊", agyWeChatPrivateMessage("/agy ls")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !isAgyPrivateMessage(tc.msg, platformMessageRouteUserID(tc.msg)) {
				t.Fatalf("message %#v was not recognized as private", tc.msg)
			}
		})
	}
}

func TestAgyPrivateGateRejectsWeChatWhenChatIsNotUser(t *testing.T) {
	msg := agyWeChatPrivateMessage("/agy ls")
	msg.ChatID = "group-chat"
	if isAgyPrivateMessage(msg, platformMessageRouteUserID(msg)) {
		t.Fatal("WeChat ChatID different from UserID must be rejected")
	}
	msg = agyWeChatPrivateMessage("/agy ls")
	msg.Route = platform.SessionRoute{Key: "wechat:bot-1:group:user-1"}
	if isAgyPrivateMessage(msg, platformMessageRouteUserID(msg)) {
		t.Fatal("WeChat :group: route must be rejected")
	}
	msg = agyWeChatPrivateMessage("/agy ls")
	msg.Route = platform.SessionRoute{Key: "wechat:bot-2:user-1"}
	if isAgyPrivateMessage(msg, platformMessageRouteUserID(msg)) {
		t.Fatal("WeChat route for another account must be rejected")
	}
}

func TestAgyPrivateGateRejectsEmptyAndUnknownPlatforms(t *testing.T) {
	for _, platformName := range []platform.PlatformName{"", "slack"} {
		msg := agyFeishuPrivateMessage("/agy ls")
		msg.Platform = platformName
		if isAgyPrivateMessage(msg, platformMessageRouteUserID(msg)) {
			t.Fatalf("platform %q must fail closed", platformName)
		}
	}
}

func TestAgyPrivateOnlyTextIsStable(t *testing.T) {
	if !strings.Contains(agyPrivateOnlyText, "仅支持私聊") {
		t.Fatalf("private-only text=%q", agyPrivateOnlyText)
	}
}
