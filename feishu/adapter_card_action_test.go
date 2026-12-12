package feishu

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestEventDispatcherIgnoresMessageReadEvent(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	dispatcher := adapter.newEventDispatcher(func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		t.Fatalf("message read event must not dispatch incoming message, got %#v", msg)
	})

	payload := []byte(`{
		"schema":"2.0",
		"header":{
			"event_id":"evt_1",
			"event_type":"im.message.message_read_v1",
			"create_time":"1720000000000",
			"token":"",
			"app_id":"cli_a",
			"tenant_key":"tenant_1"
		},
		"event":{
			"message_id_list":["om_1"],
			"reader":{
				"reader_id":{"open_id":"ou_user"},
				"read_time":"1720000000000",
				"tenant_key":"tenant_1"
			}
		}
	}`)

	if _, err := dispatcher.Do(context.Background(), payload); err != nil {
		t.Fatalf("message read event should be ignored without error, got %v", err)
	}
}

func TestHandleCardActionEventDispatchesRawCommand(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_1", OpenMessageID: "om_msg"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action":                     cardActionChoice,
				"choice":                     "1",
				"label":                      "账本 App 开发",
				"conv":                       "feishu:ou_user",
				"feishu_session_key":         "feishu:tenant_1:group:oc_1:om_root",
				modelSettingAgentKey:         "codex",
				modelSettingCodexThreadKey:   "thread-1",
				modelSettingClaudeSessionKey: "session-1",
				"navigation_snapshot":        "snapshot-1",
			}},
		},
	}
	dispatched := make(chan platform.IncomingMessage, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		dispatched <- msg
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("response=%#v, want success toast", resp)
	}
	if resp.Toast.Content != "已受理，正在处理" {
		t.Fatalf("toast=%q, want pending status", resp.Toast.Content)
	}
	assertPendingChoiceCard(t, resp.Card, "账本 App 开发", "正在处理中，请稍后……")
	select {
	case msg := <-dispatched:
		if msg.RawCommand == nil || msg.RawCommand.Action != cardActionChoice || msg.RawCommand.Value["choice"] != "1" {
			t.Fatalf("msg.RawCommand=%#v, want choice command", msg.RawCommand)
		}
		if msg.Platform != platform.PlatformFeishu || msg.UserID != "ou_user" || msg.ChatID != "oc_1" {
			t.Fatalf("msg=%#v, want feishu ids", msg)
		}
		if msg.SessionRouteKey() != "feishu:tenant_1:group:oc_1:om_root" || !msg.IsGroupSession() {
			t.Fatalf("msg.Route=%#v, want feishu group session route", msg.Route)
		}
		if msg.RawCommand.Value["navigation_snapshot"] != "snapshot-1" {
			t.Fatalf("msg.RawCommand=%#v, want navigation snapshot", msg.RawCommand)
		}
		if msg.RawCommand.Value[modelSettingCodexThreadKey] != "thread-1" {
			t.Fatalf("msg.RawCommand=%#v, want model setting Codex thread", msg.RawCommand)
		}
		if msg.RawCommand.Value[modelSettingClaudeSessionKey] != "session-1" {
			t.Fatalf("msg.RawCommand=%#v, want model setting Claude session", msg.RawCommand)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback dispatch")
	}
}

func TestHandleCardActionEventUsesEventIDForRepeatedNavigation(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	messageIDs := make([]string, 0, 3)
	var duplicateResponse *callback.CardActionTriggerResponse
	dispatch := func(_ context.Context, msg platform.IncomingMessage, _ platform.Replier) {
		messageIDs = append(messageIDs, msg.MessageID)
	}
	for index, eventID := range []string{"evt_page_2_first", "evt_page_2_again", "evt_page_2_again"} {
		event := &callback.CardActionTriggerEvent{
			EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: eventID}},
			Event: &callback.CardActionTriggerRequest{
				Operator: &callback.Operator{OpenID: "ou_user"},
				Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
				Action: &callback.CallBackAction{Value: map[string]interface{}{
					"action": cardActionChoice,
					"choice": "/cx page workspaces 2",
					"label":  "下一页 →",
				}},
			},
		}
		resp, err := adapter.handleCardActionEvent(context.Background(), event, dispatch)
		if err != nil {
			t.Fatal(err)
		}
		if index == 2 {
			duplicateResponse = resp
		}
	}
	if len(messageIDs) != 2 || messageIDs[0] == messageIDs[1] {
		t.Fatalf("messageIDs=%#v，不同点击必须区分，同一事件重投不得重复分发", messageIDs)
	}
	if duplicateResponse == nil || duplicateResponse.Toast == nil || duplicateResponse.Card != nil {
		t.Fatalf("duplicate response=%#v，旧事件重投不得覆盖当前卡片", duplicateResponse)
	}
}

func TestHandleCardActionEventFallsBackToCardRevision(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	messageIDs := make([]string, 0, 2)
	for _, revision := range []string{"revision-page-1", "revision-page-1-again"} {
		event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action": cardActionChoice, "choice": "/cx page workspaces 2", cardRevisionValueKey: revision,
			}},
		}}
		if _, err := adapter.handleCardActionEvent(context.Background(), event, func(_ context.Context, msg platform.IncomingMessage, _ platform.Replier) {
			messageIDs = append(messageIDs, msg.MessageID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(messageIDs) != 2 || messageIDs[0] == messageIDs[1] {
		t.Fatalf("messageIDs=%#v，不带事件 ID 时必须按卡片 revision 区分后续点击", messageIDs)
	}
}

func TestHandleCardActionEventGroupResultUpdatesOriginalCard(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	sender := &fakeMessageSender{}
	adapter.sender = sender
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action":             cardActionChoice,
				"choice":             "/cx status",
				"conv":               "feishu:ou_user",
				"feishu_session_key": "feishu:tenant_1:group:oc_chat",
			}},
		},
	}
	done := make(chan struct{}, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		if err := reply.SendText(ctx, "已切换"); err != nil {
			t.Fatalf("SendText error: %v", err)
		}
		done <- struct{}{}
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("response=%#v, want success toast", resp)
	}
	assertInlineCardContent(t, resp.Card, "已切换")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback dispatch")
	}
	if len(sender.texts) != 0 {
		t.Fatalf("texts=%#v, quick result should update original group card", sender.texts)
	}
}

func TestHandleCardActionEventDMResultUpdatesOriginalCard(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	sender := &fakeMessageSender{}
	adapter.sender = sender
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action":             cardActionChoice,
				"choice":             "/cx status",
				"conv":               "feishu:ou_user",
				"feishu_session_key": "feishu:tenant_1:dm:oc_chat:ou_user",
			}},
		},
	}
	done := make(chan struct{}, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		if err := reply.SendText(ctx, "已切换"); err != nil {
			t.Fatalf("SendText error: %v", err)
		}
		done <- struct{}{}
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("response=%#v, want success toast", resp)
	}
	assertInlineCardContent(t, resp.Card, "已切换")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback dispatch")
	}
	if len(sender.texts) != 0 {
		t.Fatalf("texts=%#v, quick result should update original DM card", sender.texts)
	}
}

func TestHandleCardActionEventFastSwitchUpdatesOriginalCard(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	sender := &fakeMessageSender{}
	adapter.sender = sender
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_user"},
		Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_switch"},
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"action": cardActionChoice, "choice": "/cx switch thread-1", "label": "会话 1",
		}},
	}}

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, _ platform.IncomingMessage, reply platform.Replier) {
		if sendErr := reply.SendText(ctx, "已切换到会话 1"); sendErr != nil {
			t.Errorf("SendText error: %v", sendErr)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	assertInlineCardContent(t, resp.Card, "已切换到会话 1")
	assertInlineCardTemplate(t, resp.Card, "green")
	if len(sender.patchCards) != 0 || len(sender.texts) != 0 {
		t.Fatalf("sender=%#v，快速切换应由回调直接替换原卡", sender)
	}
}

func TestHandleCardActionEventInlineChoiceCardReplacesOriginal(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	sender := &fakeMessageSender{}
	adapter.sender = sender
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_user"},
		Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"action": cardActionChoice, "choice": "/help codex", "label": "Codex",
		}},
	}}

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, _ platform.IncomingMessage, reply platform.Replier) {
		if err := reply.AskChoices(ctx, "Codex 帮助", []platform.Choice{{ID: "/cx ls", Label: "工作空间"}}); err != nil {
			t.Fatalf("AskChoices error: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	assertInlineCardContent(t, resp.Card, "Codex 帮助")
	data, _ := json.Marshal(resp.Card.Data)
	if !strings.Contains(string(data), `"choice":"/cx ls"`) {
		t.Fatalf("card=%s，期望原卡直接替换为下一层按钮", data)
	}
	if len(sender.texts) != 0 || len(sender.cards) != 0 {
		t.Fatalf("sender=%#v，原卡更新不应再发新消息", sender)
	}
}

func TestHandleCardActionEventInlineUsesLastSynchronousResult(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	sender := &fakeMessageSender{}
	adapter.sender = sender
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_user"},
		Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"action": cardActionChoice, "choice": "/status", "label": "状态",
		}},
	}}

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, _ platform.IncomingMessage, reply platform.Replier) {
		_ = reply.SendText(ctx, "中间结果")
		_ = reply.SendText(ctx, "最终结果")
	})
	if err != nil {
		t.Fatal(err)
	}
	assertInlineCardContent(t, resp.Card, "最终结果")
	data, _ := json.Marshal(resp.Card.Data)
	if strings.Contains(string(data), "中间结果") || len(sender.texts) != 0 {
		t.Fatalf("card=%s texts=%#v，原卡应只展示同步命令最终结果", data, sender.texts)
	}
}

func assertInlineCardContent(t *testing.T, card *callback.Card, want string) {
	t.Helper()
	if card == nil {
		t.Fatal("response card is nil")
	}
	data, err := json.Marshal(card.Data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("card=%s，期望包含 %q", data, want)
	}
}

func assertInlineCardTemplate(t *testing.T, card *callback.Card, want string) {
	t.Helper()
	if card == nil {
		t.Fatal("card is nil")
	}
	data, ok := card.Data.(map[string]any)
	if !ok {
		t.Fatalf("card data=%T, want map", card.Data)
	}
	header, ok := data["header"].(map[string]any)
	if !ok {
		t.Fatalf("card header=%#v, want map", data["header"])
	}
	if got := header["template"]; got != want {
		t.Fatalf("card template=%v, want %s", got, want)
	}
}

func TestHandleCardActionEventRejectsUnauthorizedUser(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetAccessControl(platform.NewAccessControl([]string{"ou_allowed"}))
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_msg"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action": cardActionChoice,
				"choice": "1",
				"conv":   "feishu:ou_user",
			}},
		},
	}
	dispatched := make(chan platform.IncomingMessage, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		dispatched <- msg
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type == "success" {
		t.Fatalf("response=%#v, want non-success toast", resp)
	}
	if resp.Card != nil {
		t.Fatalf("response=%#v, unauthorized action must not update card", resp)
	}
	select {
	case msg := <-dispatched:
		t.Fatalf("unexpected dispatch: %#v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHandleCardActionEventAllowsCachedUnionIDAlias(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	adapter.SetAccessControl(platform.NewAccessControl([]string{"on_same_person"}))
	message := newMessageEvent("p2p", "text", `{"text":"hello"}`)
	message.Event.Sender.SenderId.UnionId = stringPtr("on_same_person")
	if err := adapter.handleMessageEvent(context.Background(), message, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {}); err != nil {
		t.Fatalf("handleMessageEvent error: %v", err)
	}
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_msg"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action": cardActionChoice,
				"choice": "1",
				"conv":   "feishu:ou_user",
			}},
		},
	}
	dispatched := make(chan platform.IncomingMessage, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		dispatched <- msg
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("response=%#v, want success toast", resp)
	}
	select {
	case msg := <-dispatched:
		if !containsString(msg.UserAliases, "on_same_person") {
			t.Fatalf("aliases=%#v, want cached union_id", msg.UserAliases)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback dispatch")
	}
}

func TestHandleCardActionEventAllowsOperatorUserIDAlias(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetAccessControl(platform.NewAccessControl([]string{"user_1"}))
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user", UserID: stringPtr("user_1")},
			Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_msg"},
			Action: &callback.CallBackAction{Value: map[string]interface{}{
				"action": cardActionChoice,
				"choice": "1",
				"conv":   "feishu:ou_user",
			}},
		},
	}
	dispatched := make(chan platform.IncomingMessage, 1)

	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		dispatched <- msg
	})

	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("response=%#v, want success toast", resp)
	}
	select {
	case msg := <-dispatched:
		if !containsString(msg.UserAliases, "user_1") {
			t.Fatalf("aliases=%#v, want callback user_id", msg.UserAliases)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for callback dispatch")
	}
}

func TestHandleCardActionEventRejectsForwardedAndCrossUserSessionCards(t *testing.T) {
	cases := []struct {
		name       string
		operatorID string
		chatID     string
		sessionKey string
		groupFlag  string
	}{
		{
			name:       "forwarded DM card clicked in group",
			operatorID: "ou_alice",
			chatID:     "oc_group",
			sessionKey: "feishu:cli_a:tenant:dm:oc_dm:ou_alice",
		},
		{
			name:       "DM card clicked by another authorized user",
			operatorID: "ou_bob",
			chatID:     "oc_dm",
			sessionKey: "feishu:cli_a:tenant:dm:oc_dm:ou_alice",
		},
		{
			name:       "DM card clicked by another user without chat ID",
			operatorID: "ou_bob",
			chatID:     "",
			sessionKey: "feishu:cli_a:tenant:dm:oc_dm:ou_alice",
		},
		{
			name:       "group card forwarded to another group",
			operatorID: "ou_alice",
			chatID:     "oc_group_2",
			sessionKey: "feishu:cli_a:tenant:group:oc_group_1",
			groupFlag:  "1",
		},
		{
			name:       "malformed session key",
			operatorID: "ou_alice",
			chatID:     "oc_dm",
			sessionKey: "feishu:tenant:invalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
			adapter.SetAccessControl(platform.NewAccessControl([]string{"ou_alice", "ou_bob"}))
			value := map[string]interface{}{
				"action":             cardActionChoice,
				"choice":             "/ag switch conv-1",
				"feishu_session_key": tc.sessionKey,
			}
			if tc.groupFlag != "" {
				value[feishuSessionGroupValueKey] = tc.groupFlag
			}
			event := &callback.CardActionTriggerEvent{
				Event: &callback.CardActionTriggerRequest{
					Operator: &callback.Operator{OpenID: tc.operatorID},
					Context:  &callback.Context{OpenChatID: tc.chatID, OpenMessageID: "om_card"},
					Action:   &callback.CallBackAction{Value: value},
				},
			}
			called := false
			resp, err := adapter.handleCardActionEvent(context.Background(), event, func(context.Context, platform.IncomingMessage, platform.Replier) {
				called = true
			})
			if err != nil {
				t.Fatalf("handleCardActionEvent error: %v", err)
			}
			if called {
				t.Fatal("forwarded or mismatched card action must not dispatch")
			}
			if resp == nil || resp.Toast == nil || resp.Toast.Type != "warning" {
				t.Fatalf("response=%#v, want warning toast", resp)
			}
		})
	}
}

func TestPiCardMetadataSurvivesCardActionAndUsesInlineUpdate(t *testing.T) {
	metadata := map[string]string{
		piBindingRevisionKey:      "0",
		piSessionIDKey:            "session-pi",
		modelSettingPiRevisionKey: "0",
		modelSettingPiSessionKey:  "session-model",
	}
	cardJSON, err := buildChoiceCard("Pi 会话", []platform.Choice{{
		ID: "/pi page 2", Label: "下一页", Metadata: metadata,
	}}, "feishu:ou_user")
	if err != nil {
		t.Fatal(err)
	}
	card := decodeCardJSON(t, cardJSON)
	elements := card["body"].(map[string]any)["elements"].([]any)
	var actionValue map[string]interface{}
	for _, element := range elements {
		button, ok := element.(map[string]any)
		if !ok || button["tag"] != "button" {
			continue
		}
		actionValue = button["value"].(map[string]interface{})
	}
	if actionValue == nil {
		t.Fatal("button value missing")
	}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Context:  &callback.Context{OpenChatID: "oc_1", OpenMessageID: "om_card"},
			Action:   &callback.CallBackAction{Value: actionValue},
		},
	}
	dispatched := make(chan platform.IncomingMessage, 1)
	resp, err := adapter.handleCardActionEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		dispatched <- msg
		_ = reply.SendText(ctx, "已切换")
	})
	if err != nil {
		t.Fatalf("handleCardActionEvent error: %v", err)
	}
	if resp == nil || resp.Card == nil {
		t.Fatalf("response=%#v, want inline card update", resp)
	}
	select {
	case msg := <-dispatched:
		if msg.RawCommand == nil {
			t.Fatal("RawCommand missing")
		}
		for key, expected := range metadata {
			if got := msg.RawCommand.Value[key]; got != expected {
				t.Fatalf("RawCommand.Value[%q]=%q, want %q", key, got, expected)
			}
		}
		if msg.RawCommand.Value[piBindingRevisionKey] != "0" {
			t.Fatalf("revision zero dropped: %#v", msg.RawCommand.Value)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for inline dispatch")
	}
}
