package feishu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type fakeResourceDownloader struct {
	attachments []platform.Attachment
	errors      []error
	seen        []types.Resource
}

// DownloadResource 记录资源下载请求，并返回预设附件。
func (f *fakeResourceDownloader) DownloadResource(ctx context.Context, messageID string, resource types.Resource) (platform.Attachment, error) {
	f.seen = append(f.seen, resource)
	if len(f.errors) > 0 {
		err := f.errors[0]
		f.errors = f.errors[1:]
		if err != nil {
			return platform.Attachment{}, err
		}
	}
	if len(f.attachments) == 0 {
		return platform.Attachment{Kind: platform.AttachmentFile, Path: "/tmp/file", SourceID: resource.FileKey}, nil
	}
	attachment := f.attachments[0]
	f.attachments = f.attachments[1:]
	return attachment, nil
}

func TestPermanentFeishuResourceCodes(t *testing.T) {
	for _, code := range []int{230110, 234003, 234037, 234043} {
		if !isPermanentFeishuResourceCode(code) {
			t.Fatalf("code=%d 应归类为不可重试资源错误", code)
		}
	}
	for _, code := range []int{234019, 234042, 999999} {
		if isPermanentFeishuResourceCode(code) {
			t.Fatalf("code=%d 不应静默停止重试", code)
		}
	}
}

func TestFeishuResourceAPIErrorPreservesPermissionCode(t *testing.T) {
	err := newFeishuResourceAPIError("cli_a", "img_1", 99991672, "missing message scope")

	if !IsPermissionError(err) {
		t.Fatalf("error=%v, want structured permission error", err)
	}
	if isPermanentResourceDownloadError(err) {
		t.Fatalf("permission error should use its own terminal policy, not permanent resource policy")
	}
}

func TestFeishuResourceAPIErrorPreservesPermanentCause(t *testing.T) {
	err := newFeishuResourceAPIError("cli_a", "img_1", 234003, "invalid resource type")

	if !isPermanentResourceDownloadError(err) {
		t.Fatalf("error=%v, want permanent resource error", err)
	}
	if code, ok := feishuErrorCode(err); !ok || code != 234003 {
		t.Fatalf("code=%d ok=%v, want wrapped feishu code", code, ok)
	}
}

func TestToIncomingFromMessageParsesText(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	event := newMessageEvent("p2p", "text", `{"text":"<p>hello&nbsp; world</p><br>next"}`)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if incoming.Platform != platform.PlatformFeishu || incoming.UserID != "ou_user" || incoming.MessageID != "om_1" {
		t.Fatalf("incoming=%#v, want feishu user/message fields", incoming)
	}
	if incoming.Text != "hello  world\nnext" {
		t.Fatalf("text=%q, want cleaned text", incoming.Text)
	}
	if incoming.SessionRouteKey() != "feishu:cli_a:tenant_1:dm:oc_1:ou_user" || incoming.IsGroupSession() {
		t.Fatalf("route=%#v, want scoped DM session", incoming.Route)
	}
	if _, duplicated := incoming.Metadata[feishuSessionMetadataKey]; duplicated {
		t.Fatalf("metadata=%#v, should not duplicate feishu_session_key when Route is populated", incoming.Metadata)
	}
	if incoming.Metadata["original_user_id"] != "ou_user" {
		t.Fatalf("metadata=%#v, want original_user_id=ou_user", incoming.Metadata)
	}
}

func TestToIncomingFromMessageAddsStableUserAliases(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	event := newMessageEvent("p2p", "text", `{"text":"hello"}`)
	event.Event.Sender.SenderId.UnionId = stringPtr("on_same_person")
	event.Event.Sender.SenderId.UserId = stringPtr("user_same_person")

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if incoming.Metadata["feishu_union_id"] != "on_same_person" {
		t.Fatalf("metadata=%#v, want feishu_union_id", incoming.Metadata)
	}
	if !containsString(incoming.UserAliases, "on_same_person") || !containsString(incoming.UserAliases, "user_same_person") {
		t.Fatalf("aliases=%#v, want union_id and user_id aliases", incoming.UserAliases)
	}
}

func TestToIncomingFromMessageDMNewThreadUsesDMSession(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	event := newMessageEvent("p2p", "text", `{"text":"/cx new-thread"}`)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("DM new-thread command should be dispatchable")
	}
	if incoming.SessionRouteKey() != "feishu:cli_a:tenant_1:dm:oc_1:ou_user" || incoming.IsGroupSession() {
		t.Fatalf("route=%#v, want plain DM session", incoming.Route)
	}
}

func TestToIncomingFromMessageDMThreadReplyUsesDMSession(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	event := newMessageEvent("p2p", "text", `{"text":"继续"}`)
	event.Event.Message.MessageId = stringPtr("om_2")
	event.Event.Message.RootId = stringPtr("om_1")

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("DM thread reply should be dispatchable")
	}
	if incoming.SessionRouteKey() != "feishu:cli_a:tenant_1:dm:oc_1:ou_user" || incoming.IsGroupSession() {
		t.Fatalf("route=%#v, want plain DM session", incoming.Route)
	}
}

func TestToIncomingFromMessageIgnoresUnmentionedGroupByDefault(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newMessageEvent("group", "text", `{"text":"hello"}`)

	_, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if ok {
		t.Fatal("group chat should be ignored")
	}
}

func TestToIncomingFromMessageLogsUnmentionedGroupReason(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newMessageEvent("group", "text", `{"text":"hello"}`)
	logOutput := captureLogOutput(t, func() {
		adapter.toIncomingFromMessage(context.Background(), event)
	})

	wantParts := []string{
		"ignored group message without bot mention",
		"account=cli_a",
		"chat=oc_1",
		"message=om_1",
	}
	for _, want := range wantParts {
		if !strings.Contains(logOutput, want) {
			t.Fatalf("log=%q, want %q", logOutput, want)
		}
	}
}

func TestDispatchIncomingMessageLogsAccount(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	msg := platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "cli_a",
		UserID:    "ou_user",
		ChatID:    "oc_1",
		MessageID: "om_1",
		Text:      "hello",
	}

	logOutput := captureLogOutput(t, func() {
		adapter.dispatchIncomingMessage(context.Background(), msg, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {})
	})

	if !strings.Contains(logOutput, "account=cli_a") {
		t.Fatalf("log=%q, want account id", logOutput)
	}
}

func TestHandleMessageEventDoesNotDownloadUnauthorizedAttachment(t *testing.T) {
	downloader := &fakeResourceDownloader{}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = downloader
	adapter.SetAccessControl(platform.NewAccessControl([]string{"ou_allowed"}))
	event := newMessageEvent("p2p", "image", `{"image_key":"img_1"}`)

	dispatched := false
	if err := adapter.handleMessageEvent(context.Background(), event, func(_ context.Context, msg platform.IncomingMessage, _ platform.Replier) {
		dispatched = true
		if len(msg.Attachments) != 0 {
			t.Fatalf("unauthorized envelope attachments=%#v, want none before authorization", msg.Attachments)
		}
	}); err != nil {
		t.Fatalf("handleMessageEvent error: %v", err)
	}

	if !dispatched {
		t.Fatal("unauthorized envelope should still reach registry for deny notice")
	}
	if len(downloader.seen) != 0 {
		t.Fatalf("downloaded resources=%#v, want none before authorization", downloader.seen)
	}
}

func TestHandleMessageEventCleansAllTemporaryAttachmentsAfterDispatch(t *testing.T) {
	tempDir := t.TempDir()
	first := filepath.Join(tempDir, "first.png")
	second := filepath.Join(tempDir, "second.png")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("image"), 0o600); err != nil {
			t.Fatalf("write temporary attachment: %v", err)
		}
	}
	downloader := &fakeResourceDownloader{attachments: []platform.Attachment{
		{Kind: platform.AttachmentImage, Path: first, Metadata: map[string]string{"temporary": "true"}},
		{Kind: platform.AttachmentImage, Path: second, Metadata: map[string]string{"temporary": "true"}},
	}}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = downloader
	content := `{"zh_cn":{"content":[[{"tag":"text","text":"两张图"},{"tag":"img","image_key":"img_1"},{"tag":"img","image_key":"img_2"}]]}}`
	event := newMessageEvent("p2p", "post", content)

	dispatched := false
	err := adapter.handleMessageEvent(context.Background(), event, func(_ context.Context, msg platform.IncomingMessage, _ platform.Replier) {
		dispatched = true
		if len(msg.Attachments) != 2 {
			t.Fatalf("attachments=%d, want 2", len(msg.Attachments))
		}
		for _, attachment := range msg.Attachments {
			if _, err := os.Stat(attachment.Path); err != nil {
				t.Fatalf("attachment unavailable during dispatch: %v", err)
			}
		}
	})
	if err != nil {
		t.Fatalf("handleMessageEvent error: %v", err)
	}
	if !dispatched {
		t.Fatal("message was not dispatched")
	}
	for _, path := range []string{first, second} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("temporary attachment still exists: %s err=%v", path, err)
		}
	}
}

func TestToIncomingFromMessageDispatchesMentionedGroup(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newMessageEvent("group", "text", `{"text":"<at user_id=\"cli_a\">bot</at> hello"}`)
	event.Event.Message.RootId = stringPtr("om_root")
	event.Event.Message.Mentions = []*larkim.MentionEvent{newMention("cli_a")}

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("mentioned group message should be dispatchable")
	}
	if incoming.UserID != "ou_user" {
		t.Fatalf("incoming.UserID=%q, want sender open_id for access control", incoming.UserID)
	}
	if incoming.SessionRouteKey() != "feishu:cli_a:tenant_1:group:oc_1" || !incoming.IsGroupSession() {
		t.Fatalf("route=%#v, want scoped group chat session", incoming.Route)
	}
	if incoming.Metadata["feishu_is_mentioned"] != "true" {
		t.Fatalf("metadata=%#v, want feishu_is_mentioned=true", incoming.Metadata)
	}
}

func TestToIncomingFromMessageScopesSessionByAccount(t *testing.T) {
	first := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	second := NewAdapter(Credentials{AppID: "cli_b", AppSecret: "secret"})
	firstEvent := newMessageEvent("group", "text", `{"text":"<at user_id=\"cli_a\">bot</at> hello"}`)
	firstEvent.Event.Message.Mentions = []*larkim.MentionEvent{newMention("cli_a")}
	secondEvent := newMessageEvent("group", "text", `{"text":"<at user_id=\"cli_b\">bot</at> hello"}`)
	secondEvent.Event.Message.Mentions = []*larkim.MentionEvent{newMention("cli_b")}

	firstIncoming, firstOK := first.toIncomingFromMessage(context.Background(), firstEvent)
	secondIncoming, secondOK := second.toIncomingFromMessage(context.Background(), secondEvent)

	if !firstOK || !secondOK {
		t.Fatal("mentioned group messages should be dispatchable")
	}
	firstKey := firstIncoming.SessionRouteKey()
	secondKey := secondIncoming.SessionRouteKey()
	if firstKey == secondKey {
		t.Fatalf("session keys should differ across bot accounts: %q", firstKey)
	}
	if firstKey != "feishu:cli_a:tenant_1:group:oc_1" || !firstIncoming.IsGroupSession() {
		t.Fatalf("session key=%q group=%v, want account-scoped key", firstKey, firstIncoming.IsGroupSession())
	}
}

func TestToIncomingFromMessageGroupIgnoresRootForSession(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newMessageEvent("group", "text", `{"text":"<at user_id=\"cli_a\">bot</at> first"}`)
	first.Event.Message.RootId = stringPtr("om_root_a")
	first.Event.Message.Mentions = []*larkim.MentionEvent{newMention("cli_a")}
	second := newMessageEvent("group", "text", `{"text":"<at user_id=\"cli_a\">bot</at> second"}`)
	second.Event.Message.MessageId = stringPtr("om_2")
	second.Event.Message.RootId = stringPtr("om_root_b")
	second.Event.Message.Mentions = []*larkim.MentionEvent{newMention("cli_a")}

	firstIncoming, firstOK := adapter.toIncomingFromMessage(context.Background(), first)
	secondIncoming, secondOK := adapter.toIncomingFromMessage(context.Background(), second)

	if !firstOK || !secondOK {
		t.Fatal("mentioned group reply threads should both be dispatchable")
	}
	firstKey := firstIncoming.SessionRouteKey()
	secondKey := secondIncoming.SessionRouteKey()
	if firstKey != "feishu:cli_a:tenant_1:group:oc_1" || secondKey != firstKey {
		t.Fatalf("session keys=(%q,%q), want same group chat session", firstKey, secondKey)
	}
}

func TestIsMentionedBotUsesNormalizedFlag(t *testing.T) {
	if !isMentionedBotFromParts(feishuMentionCheck{NormalizedMentioned: true, AppID: "cli_a"}) {
		t.Fatal("normalized mentioned bot should be treated as bot mention")
	}
}

func TestIsMentionedBotRecognizesBotMentionWhenIDDiffersFromAppID(t *testing.T) {
	mentions := []*larkim.MentionEvent{newTypedMention("ou_bot_open_id", "app")}

	if !isMentionedBotFromParts(feishuMentionCheck{Mentions: mentions, Content: "@_user_1 hello", AppID: "cli_a"}) {
		t.Fatal("bot/app typed mention should be treated as bot mention even when id is not app_id")
	}
}

func TestIsMentionedBotDoesNotTreatOtherBotMentionAsCurrentBot(t *testing.T) {
	mentions := []*larkim.MentionEvent{newTypedMention("ou_other_bot", "app")}
	mentions[0].Key = stringPtr("")

	if isMentionedBotFromParts(feishuMentionCheck{Mentions: mentions, Content: "@_other_bot hello", AppID: "cli_a"}) {
		t.Fatal("other bot mention with empty key should not be treated as current bot mention")
	}
}

func TestIsMentionedBotDoesNotTreatUserMentionAsBot(t *testing.T) {
	mentions := []*larkim.MentionEvent{newTypedMention("ou_other_user", "user")}

	if isMentionedBotFromParts(feishuMentionCheck{Mentions: mentions, Content: "@_user_1 hello", AppID: "cli_a"}) {
		t.Fatal("ordinary user mention should not be treated as bot mention")
	}
}

func TestToIncomingFromMessageDispatchesBotTypedMentionedGroup(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newMessageEvent("group", "text", `{"text":"@_user_1 hello"}`)
	event.Event.Message.Mentions = []*larkim.MentionEvent{newTypedMention("ou_bot_open_id", "app")}

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("bot/app typed mention group message should be dispatchable")
	}
	if incoming.Metadata["feishu_is_mentioned"] != "true" {
		t.Fatalf("metadata=%#v, want feishu_is_mentioned=true", incoming.Metadata)
	}
}

func TestToIncomingFromMessageDispatchesGroupWhenMentionNotRequired(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetSessionOptions(FeishuSessionOptions{RequireMentionInGroup: false})
	event := newMessageEvent("group", "text", `{"text":"hello"}`)
	event.Event.Message.ThreadId = stringPtr("omt_thread")

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("group message should dispatch when require_mention_in_group=false")
	}
	if incoming.SessionRouteKey() != "feishu:cli_a:tenant_1:group:oc_1" || !incoming.IsGroupSession() {
		t.Fatalf("route=%#v, want scoped group chat session", incoming.Route)
	}
}

func TestToIncomingFromMessageDownloadsImage(t *testing.T) {
	downloader := &fakeResourceDownloader{attachments: []platform.Attachment{{
		Kind:     platform.AttachmentImage,
		Path:     "/tmp/image.png",
		SourceID: "img_1",
	}}}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = downloader
	event := newMessageEvent("p2p", "image", `{"image_key":"img_1"}`)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if len(incoming.Attachments) != 1 || incoming.Attachments[0].Kind != platform.AttachmentImage {
		t.Fatalf("attachments=%#v, want one image", incoming.Attachments)
	}
	if len(downloader.seen) != 1 || downloader.seen[0].FileKey != "img_1" {
		t.Fatalf("downloaded resources=%#v, want img_1", downloader.seen)
	}
}

func TestToIncomingFromMessageParsesPost(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	content := `{"zh_cn":{"title":"标题","content":[[{"tag":"text","text":"第一段"},{"tag":"a","text":"链接","href":"https://example.com"}],[{"tag":"text","text":"第二段"}]]}}`
	event := newMessageEvent("p2p", "post", content)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if incoming.Text == "" || incoming.Text == "[rich text message]" {
		t.Fatalf("post text=%q, want extracted rich text", incoming.Text)
	}
}

func TestToIncomingFromMessageParsesPostWithImage(t *testing.T) {
	downloader := &fakeResourceDownloader{attachments: []platform.Attachment{{
		Kind:     platform.AttachmentImage,
		Path:     "/tmp/img_1.png",
		SourceID: "img_1",
	}}}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = downloader
	content := `{"zh_cn":{"content":[[{"tag":"text","text":"请看这张图"},{"tag":"img","image_key":"img_1"}]]}}`
	event := newMessageEvent("p2p", "post", content)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if incoming.Text != "请看这张图" {
		t.Fatalf("post text=%q, want extracted text without image marker", incoming.Text)
	}
	if strings.Contains(incoming.Text, "img_1") || strings.Contains(incoming.Text, "![image]") {
		t.Fatalf("post text=%q, want no raw image key marker", incoming.Text)
	}
	if len(incoming.Attachments) != 1 || incoming.Attachments[0].Kind != platform.AttachmentImage {
		t.Fatalf("attachments=%#v, want one image", incoming.Attachments)
	}
	if len(downloader.seen) != 1 || downloader.seen[0].Type != "image" || downloader.seen[0].FileKey != "img_1" {
		t.Fatalf("downloaded resources=%#v, want image img_1", downloader.seen)
	}
}

func TestToIncomingFromMessageParsesPostContentObjectFallback(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.downloader = &fakeResourceDownloader{}
	content := `{"zh_cn":{"content":{"blocks":[{"tag":"text","text":"非标准富文本"}]}}}`
	event := newMessageEvent("p2p", "post", content)

	incoming, ok := adapter.toIncomingFromMessage(context.Background(), event)

	if !ok {
		t.Fatal("toIncomingFromMessage ok=false, want true")
	}
	if incoming.Text != "非标准富文本" {
		t.Fatalf("post text=%q, want fallback extracted text", incoming.Text)
	}
}

func TestIsMentionedBotRejectsOtherBotWhenSelfBotOpenIDKnown(t *testing.T) {
	mentions := []*larkim.MentionEvent{newTypedMention("ou_bot_b", "app")}
	if isMentionedBotFromParts(feishuMentionCheck{
		NormalizedMentioned: true,
		Mentions:            mentions,
		Content:             "@_user_1 hello",
		AppID:               "cli_a",
		BotOpenID:           "ou_bot_a",
	}) {
		t.Fatal("other bot mention must not match when self bot open_id is known")
	}
	if !isMentionedBotFromParts(feishuMentionCheck{
		Mentions:  []*larkim.MentionEvent{newTypedMention("ou_bot_a", "app")},
		Content:   "@_user_1 hello",
		AppID:     "cli_a",
		BotOpenID: "ou_bot_a",
	}) {
		t.Fatal("self bot open_id mention should match")
	}
}

func TestBoundedFeishuHTTPClientRejectsOversizedResourceBeforeReadAll(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "chunked") {
			w.Header().Set("Content-Type", "application/octet-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 256))
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(bytes.Repeat([]byte("b"), 256))
			return
		}
		data := bytes.Repeat([]byte("x"), 512)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	client := &boundedFeishuHTTPClient{client: server.Client(), maxBytes: 128}
	req1, _ := http.NewRequest(http.MethodGet, server.URL+"/open-apis/im/v1/messages/om_1/resources/fk_1", nil)
	if _, err := client.Do(req1); !errors.Is(err, errFeishuResourceTooLarge) {
		t.Fatalf("Content-Length overshoot err=%v, want errFeishuResourceTooLarge", err)
	}

	req2, _ := http.NewRequest(http.MethodGet, server.URL+"/open-apis/im/v1/messages/om_1/resources/chunked", nil)
	resp, err := client.Do(req2)
	if err != nil {
		t.Fatalf("unexpected Do error for chunked stream: %v", err)
	}
	defer resp.Body.Close()
	if _, readErr := io.ReadAll(resp.Body); !errors.Is(readErr, errFeishuResourceTooLarge) {
		t.Fatalf("stream read err=%v, want errFeishuResourceTooLarge", readErr)
	}
}

// newMessageEvent 构造飞书 P2 消息事件。
func newMessageEvent(chatType string, messageType string, content string) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{TenantKey: "tenant_1"},
		},
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId: &larkim.UserId{OpenId: stringPtr("ou_user")},
			},
			Message: &larkim.EventMessage{
				MessageId:   stringPtr("om_1"),
				ChatId:      stringPtr("oc_1"),
				ChatType:    stringPtr(chatType),
				MessageType: stringPtr(messageType),
				Content:     stringPtr(content),
			},
		},
	}
}

// newMention 构造飞书 @ 事件条目。
func newMention(openID string) *larkim.MentionEvent {
	return &larkim.MentionEvent{
		Key: stringPtr("@_user_1"),
		Id:  &larkim.UserId{OpenId: stringPtr(openID)},
	}
}

// newTypedMention 构造带身份类型的飞书 @ 事件条目。
func newTypedMention(openID string, mentionedType string) *larkim.MentionEvent {
	mention := newMention(openID)
	mention.MentionedType = stringPtr(mentionedType)
	return mention
}

// stringPtr 返回字符串指针，匹配飞书 SDK 事件模型。
func stringPtr(value string) *string {
	return &value
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func captureLogOutput(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldWriter) })
	fn()
	return buf.String()
}
