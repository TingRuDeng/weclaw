package feishu

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestAgyCardMetadataSurvivesChoiceCardRoundTrip(t *testing.T) {
	metadata := map[string]string{
		agyBindingRevisionKey:      "0",
		agySessionIDKey:            "session-agy",
		modelSettingAgyRevisionKey: "0",
		modelSettingAgySessionKey:  "session-model",
	}
	cardJSON, err := buildChoiceCard("Agy 会话", []platform.Choice{{
		ID: "/agy switch session-agy", Label: "切换会话", Metadata: metadata,
	}}, "feishu:ou_user")
	if err != nil {
		t.Fatalf("buildChoiceCard: %v", err)
	}
	card := decodeCardJSON(t, cardJSON)
	elements := card["body"].(map[string]any)["elements"].([]any)
	var actionValue map[string]any
	for _, element := range elements {
		button, ok := element.(map[string]any)
		if !ok || button["tag"] != "button" {
			continue
		}
		actionValue = button["value"].(map[string]any)
	}
	if actionValue == nil {
		t.Fatal("button value missing")
	}

	parsed, ok := parseCardAction(&callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_1", OpenMessageID: "om_card"},
			Action:   &callback.CallBackAction{Value: actionValue},
		},
	})
	if !ok {
		t.Fatal("parseCardAction rejected Agy card")
	}
	value := regularCardActionValue(parsed)
	for key, want := range metadata {
		if got := value[key]; got != want {
			t.Fatalf("RawCommand.Value[%q]=%q, want %q", key, got, want)
		}
	}
	if value[agyBindingRevisionKey] != "0" || value[modelSettingAgyRevisionKey] != "0" {
		t.Fatalf("revision zero dropped: %#v", value)
	}
}

func TestAgyInlineCardCommandRecognition(t *testing.T) {
	inline := []string{
		"/agy help", "/agy ls", "/agy cd @ws_0123456789abcdef0123456789abcdef",
		"/agy page 1", "/agy page sessions 2", "/agy page workspaces 1",
		"/agy status", "/agy pwd", "/agy switch session-1", "/agy new", "/agy 2",
	}
	for _, command := range inline {
		if !isInlineCardCommand(command) {
			t.Fatalf("isInlineCardCommand(%q)=false, want true", command)
		}
	}
	for _, command := range []string{
		"/agy", "/agy 0", "/agy -1", "/agy unknown",
	} {
		if isInlineCardCommand(command) {
			t.Fatalf("isInlineCardCommand(%q)=true, want false", command)
		}
	}
}

func TestAgyDeferredCardResultRecognition(t *testing.T) {
	for _, command := range []string{"/agy switch session-1", "/agy new", "/agy 3", "/agy cd @ws_0123456789abcdef0123456789abcdef"} {
		if !isDeferredCardResultCommand(command) {
			t.Fatalf("isDeferredCardResultCommand(%q)=false, want true", command)
		}
	}
	for _, command := range []string{"/agy ls", "/agy page 1", "/agy 0"} {
		if isDeferredCardResultCommand(command) {
			t.Fatalf("isDeferredCardResultCommand(%q)=true, want false", command)
		}
	}
}

func TestAgyDeferredCardResultCopyAndTemplate(t *testing.T) {
	if got := deferredCardResultTitle("/agy new"); got != "Agy 新建结果" {
		t.Fatalf("new title=%q", got)
	}
	if got := deferredCardResultTitle("/agy switch session-1"); got != "Agy 会话切换结果" {
		t.Fatalf("switch title=%q", got)
	}
	if got := deferredCardResultTitle("/agy 2"); got != "Agy 会话切换结果" {
		t.Fatalf("index title=%q", got)
	}
	if got := deferredCardResultTitle("/agy cd @ws_0123456789abcdef0123456789abcdef"); got != "Agy 工作空间" {
		t.Fatalf("cd title=%q", got)
	}
	if got := deferredCardTimeoutText("/agy new"); got != "Agy 操作等待超时，请发送 /agy status 检查当前状态后重试。" {
		t.Fatalf("timeout text=%q", got)
	}
	for _, command := range []string{"/agy switch session-1", "/agy new", "/agy 2"} {
		if got := choiceCommandResultTemplate(command, "已切换 Agy 会话：日报"); got != "green" {
			t.Fatalf("template(%q)=%q, want green", command, got)
		}
	}
	if got := choiceCommandResultTemplate("/agy new", "已新建 Agy 会话：session-new"); got != "green" {
		t.Fatalf("new result template=%q, want green", got)
	}
	if got := choiceCommandResultTemplate("/agy switch 1", "未找到 Agy 会话：1。请发送 /agy ls 查看。"); got != "red" {
		t.Fatalf("failure template=%q, want red", got)
	}
	if got := choiceCommandResultTemplate("/agy switch 1", "Agy 操作等待超时，请发送 /agy status 检查当前状态后重试。"); got != "yellow" {
		t.Fatalf("timeout template=%q, want yellow", got)
	}
	if got := choicePendingDetail("/agy cd @ws_0123456789abcdef0123456789abcdef"); got != "正在加载中，请稍后……" {
		t.Fatalf("cd pending=%q", got)
	}
	if got := choicePendingDetail("/agy switch session-1"); got != "正在切换中，请稍后……" {
		t.Fatalf("switch pending=%q", got)
	}
}

func TestAgyCdSlowCardPatchesOriginalCard(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.cardInlineTimeout = 20 * time.Millisecond
	sender := &deferredPatchSender{patches: make(chan string, 1), texts: make(chan string, 1)}
	adapter.sender = sender
	release := make(chan struct{})
	event := cardChoiceEventForOrderTest("feishu:tenant:dm:oc_1:ou_user")
	event.Event.Action.Value["choice"] = "/agy cd @ws_0123456789abcdef0123456789abcdef"
	event.Event.Action.Value["label"] = "日报"

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, _ platform.IncomingMessage, reply platform.Replier) {
		<-release
		_ = reply.AskChoices(ctx, "Agy 会话 · 日报", []platform.Choice{{
			ID: "/agy switch session-1", Label: "1. 日报会话",
		}})
	})
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	assertPendingChoiceCard(t, resp.Card, "日报", "正在加载中，请稍后……")
	select {
	case got := <-sender.patches:
		if !strings.Contains(got, "om_card:") ||
			!strings.Contains(got, "Agy 会话 · 日报") ||
			!strings.Contains(got, "/agy switch session-1") {
			t.Fatalf("patched agy cd card=%q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("慢 Agy 工作空间切换完成后未更新原卡")
	}
	select {
	case got := <-sender.texts:
		t.Fatalf("更新原卡成功后不应单独发送结果: %q", got)
	default:
	}
}
