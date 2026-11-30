package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

type recordedCalls struct {
	mu             sync.Mutex
	messages       []ilink.SendMessageRequest
	typing         []ilink.SendTypingRequest
	getConfigs     int
	failNextTyping atomic.Int32
}

func (c *recordedCalls) messageRequests() []ilink.SendMessageRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ilink.SendMessageRequest(nil), c.messages...)
}

func (c *recordedCalls) typingRequests() []ilink.SendTypingRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ilink.SendTypingRequest(nil), c.typing...)
}

func (c *recordedCalls) getConfigCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getConfigs
}

func newRecordingClient(t *testing.T) (*ilink.Client, *recordedCalls, func()) {
	t.Helper()
	calls := &recordedCalls{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getconfig":
			calls.mu.Lock()
			calls.getConfigs++
			calls.mu.Unlock()
			_ = json.NewEncoder(w).Encode(ilink.GetConfigResponse{Ret: 0, TypingTicket: "ticket-1"})
		case "/ilink/bot/sendtyping":
			var req ilink.SendTypingRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode typing request: %v", err)
			}
			calls.mu.Lock()
			calls.typing = append(calls.typing, req)
			calls.mu.Unlock()
			if calls.failNextTyping.CompareAndSwap(1, 0) {
				_ = json.NewEncoder(w).Encode(ilink.SendTypingResponse{Ret: 1, ErrMsg: "typing failed"})
				return
			}
			_ = json.NewEncoder(w).Encode(ilink.SendTypingResponse{Ret: 0})
		case "/ilink/bot/sendmessage":
			var req ilink.SendMessageRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode message request: %v", err)
			}
			calls.mu.Lock()
			calls.messages = append(calls.messages, req)
			calls.mu.Unlock()
			_ = json.NewEncoder(w).Encode(ilink.SendMessageResponse{Ret: 0})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	client := ilink.NewClient(&ilink.Credentials{
		BotToken:   "token-1",
		ILinkBotID: "bot-1",
		BaseURL:    server.URL,
	})
	return client, calls, server.Close
}

func TestReadCDNBodyRejectsBodyAboveLimit(t *testing.T) {
	resp := &http.Response{
		Body:          io.NopCloser(strings.NewReader("123456789")),
		ContentLength: -1,
	}

	_, err := readCDNBody(resp, 8)
	if err == nil {
		t.Fatal("readCDNBody() error = nil, want body size rejection")
	}
}

func (c *recordedCalls) texts() []string {
	messages := c.messageRequests()
	texts := make([]string, 0, len(messages))
	for _, msg := range messages {
		for _, item := range msg.Msg.ItemList {
			if item.TextItem != nil {
				texts = append(texts, item.TextItem.Text)
			}
		}
	}
	return texts
}

func (c *recordedCalls) clientIDs() []string {
	messages := c.messageRequests()
	ids := make([]string, 0, len(messages))
	for _, msg := range messages {
		ids = append(ids, msg.Msg.ClientID)
	}
	return ids
}

func TestReplierSendTextFormatsForWeChat(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.SendText(context.Background(), "# 标题\n正文 `code`"); err != nil {
		t.Fatalf("SendText error: %v", err)
	}

	texts := calls.texts()
	if len(texts) != 1 || texts[0] != "标题\n\n正文 code" {
		t.Fatalf("texts=%#v, want formatted plain text", texts)
	}
	base := calls.messageRequests()[0].BaseInfo
	if base.ChannelVersion != "2.4.4" || base.BotAgent != "WeClaw/2.4.4" {
		t.Fatalf("text base_info=%+v, want 2.4.4 metadata", base)
	}
}

func TestReplierSendTextLogDoesNotContainReplyBody(t *testing.T) {
	client, _, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")
	message := "top-secret-wechat-reply-微信正文"
	var logs bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	if err := reply.SendText(context.Background(), message); err != nil {
		t.Fatalf("SendText error: %v", err)
	}
	if strings.Contains(logs.String(), message) || strings.Contains(logs.String(), "top-secret-wechat-reply") {
		t.Fatalf("wechat log contains reply body: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "runes=") {
		t.Fatalf("wechat log=%q, want reply length metadata", logs.String())
	}
}

func TestReplierSendTextUsesUniqueClientIDPerSend(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.SendText(context.Background(), "第一条"); err != nil {
		t.Fatalf("first SendText error: %v", err)
	}
	if err := reply.SendText(context.Background(), "第二条"); err != nil {
		t.Fatalf("second SendText error: %v", err)
	}

	ids := calls.clientIDs()
	if len(ids) != 2 {
		t.Fatalf("client ids=%#v, want two sends", ids)
	}
	if ids[0] != "client-1" {
		t.Fatalf("first client id=%q, want incoming client id", ids[0])
	}
	if ids[1] == "" || ids[1] == ids[0] {
		t.Fatalf("client ids=%#v, want unique id for second SendText call", ids)
	}
}

func TestReplierOptionalSettersApplyToNextReply(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "old-client")

	if err := reply.SendText(context.Background(), "旧回复"); err != nil {
		t.Fatalf("old SendText error: %v", err)
	}
	reply.SetClientID("new-client")
	reply.SetTextChunkLimit(2)
	if err := reply.SendText(context.Background(), "甲乙丙"); err != nil {
		t.Fatalf("new SendText error: %v", err)
	}

	ids := calls.clientIDs()
	if len(ids) != 3 || ids[1] != "new-client" || ids[2] == "" || ids[2] == ids[1] {
		t.Fatalf("client ids=%#v, want reset client id followed by unique chunk id", ids)
	}
	if texts := calls.texts(); len(texts) != 3 || texts[1] != "甲乙" || texts[2] != "丙" {
		t.Fatalf("texts=%#v, want chunk limit applied", texts)
	}
}

func TestReplierSendTextIdempotentUsesStableClientIDsPerChunk(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "")
	reply.ChunkRunes = 5
	for attempt := 0; attempt < 2; attempt++ {
		if err := reply.SendTextIdempotent(context.Background(), "甲乙丙丁戊己", "delivery-1:text"); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	ids := calls.clientIDs()
	if len(ids) != 4 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] || ids[0] != ids[2] || ids[1] != ids[3] {
		t.Fatalf("client ids=%#v, want stable per-chunk retry IDs", ids)
	}
}

func TestReplierSendTextChunksLongText(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")
	reply.ChunkRunes = 15
	text := strings.Join([]string{
		strings.Repeat("甲", 12),
		strings.Repeat("乙", 12),
		strings.Repeat("丙", 12),
	}, "\n")

	if err := reply.SendText(context.Background(), text); err != nil {
		t.Fatalf("SendText error: %v", err)
	}

	texts := calls.texts()
	if len(texts) != 3 {
		t.Fatalf("texts=%#v, want three chunks", texts)
	}
	for _, text := range texts {
		if len([]rune(text)) > 15 {
			t.Fatalf("chunk too long: %q", text)
		}
	}
}

// resetTypingTicketCache 为缓存测试安装可控时钟并清空进程级缓存。
func resetTypingTicketCache(t *testing.T) *time.Time {
	t.Helper()
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	typingTickets.mu.Lock()
	typingTickets.entries = make(map[typingTicketCacheKey]typingTicketCacheEntry)
	typingTickets.mu.Unlock()
	previousNow := typingNow
	typingNow = func() time.Time { return now }
	t.Cleanup(func() {
		typingNow = previousNow
		typingTickets.mu.Lock()
		typingTickets.entries = make(map[typingTicketCacheKey]typingTicketCacheEntry)
		typingTickets.mu.Unlock()
	})
	return &now
}

func TestReplierTyping(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	resetTypingTicketCache(t)
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("Typing true error: %v", err)
	}
	if err := reply.Typing(context.Background(), false); err != nil {
		t.Fatalf("Typing false error: %v", err)
	}

	typing := calls.typingRequests()
	if len(typing) != 2 || typing[0].Status != ilink.TypingStatusTyping || typing[1].Status != ilink.TypingStatusCancel {
		t.Fatalf("typing calls=%#v", typing)
	}
}

func TestReplierTypingCachesTicketForTwoMinutes(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	now := resetTypingTicketCache(t)
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("first Typing error: %v", err)
	}
	if err := reply.Typing(context.Background(), false); err != nil {
		t.Fatalf("cached Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 1 {
		t.Fatalf("getconfig calls=%d, want cached ticket reuse", count)
	}

	*now = now.Add(2*time.Minute - time.Second)
	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("Typing before expiry error: %v", err)
	}
	if count := calls.getConfigCount(); count != 1 {
		t.Fatalf("getconfig calls=%d before TTL expiry, want 1", count)
	}

	*now = now.Add(time.Second)
	if err := reply.Typing(context.Background(), false); err != nil {
		t.Fatalf("Typing after expiry error: %v", err)
	}
	if count := calls.getConfigCount(); count != 2 {
		t.Fatalf("getconfig calls=%d after TTL expiry, want 2", count)
	}
}

func TestReplierTypingCachesTicketPerBotAndUser(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	resetTypingTicketCache(t)

	if err := NewReplier(client, "user-1", "ctx-1", "client-1").Typing(context.Background(), true); err != nil {
		t.Fatalf("user-1 Typing error: %v", err)
	}
	if err := NewReplier(client, "user-2", "ctx-2", "client-2").Typing(context.Background(), true); err != nil {
		t.Fatalf("user-2 Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 2 {
		t.Fatalf("getconfig calls=%d, want one per user", count)
	}

	if err := NewReplier(client, "user-1", "ctx-3", "client-3").Typing(context.Background(), false); err != nil {
		t.Fatalf("cached user-1 Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 2 {
		t.Fatalf("getconfig calls=%d, want same bot/user cache hit", count)
	}

	secondClient := ilink.NewClient(&ilink.Credentials{
		BotToken:   "token-2",
		ILinkBotID: "bot-2",
		BaseURL:    client.BaseURL(),
	})
	if err := NewReplier(secondClient, "user-1", "ctx-1", "client-4").Typing(context.Background(), true); err != nil {
		t.Fatalf("second bot Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 3 {
		t.Fatalf("getconfig calls=%d, want separate cache per bot", count)
	}
}

func TestReplierTypingRefetchesAfterCachedTicketSendFailure(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	resetTypingTicketCache(t)
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("first Typing error: %v", err)
	}
	calls.failNextTyping.Store(1)
	if err := reply.Typing(context.Background(), false); err != nil {
		t.Fatalf("retried Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 2 {
		t.Fatalf("getconfig calls=%d, want refetch after cached sendtyping failure", count)
	}
	typing := calls.typingRequests()
	if len(typing) != 3 {
		t.Fatalf("typing calls=%d, want cached attempt, failure, and retry", len(typing))
	}
	if typing[2].TypingTicket != "ticket-1" || typing[2].Status != ilink.TypingStatusCancel {
		t.Fatalf("retry request=%+v, want refetched ticket and cancel status", typing[2])
	}

	if err := reply.Typing(context.Background(), true); err != nil {
		t.Fatalf("post-retry Typing error: %v", err)
	}
	if count := calls.getConfigCount(); count != 2 {
		t.Fatalf("getconfig calls=%d, want refreshed ticket cached", count)
	}
}

func TestReplierSendImageUploadsAndSendsImageItem(t *testing.T) {
	client, calls, closeServer := newRecordingClient(t)
	defer closeServer()
	imagePath := filepath.Join(t.TempDir(), "image.png")
	if err := os.WriteFile(imagePath, []byte("png-data"), 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}
	originalUpload := uploadFileToCDN
	t.Cleanup(func() { uploadFileToCDN = originalUpload })
	uploadFileToCDN = func(ctx context.Context, client *ilink.Client, data []byte, toUserID string, mediaType int) (*UploadedFile, error) {
		if string(data) != "png-data" || toUserID != "user-1" || mediaType != ilink.CDNMediaTypeImage {
			t.Fatalf("unexpected upload args data=%q to=%q type=%d", string(data), toUserID, mediaType)
		}
		return &UploadedFile{
			DownloadParam: "download-param",
			AESKeyHex:     "00112233445566778899aabbccddeeff",
			FileSize:      len(data),
			CipherSize:    32,
		}, nil
	}
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")

	if err := reply.SendImage(context.Background(), imagePath); err != nil {
		t.Fatalf("SendImage error: %v", err)
	}

	messages := calls.messageRequests()
	if len(messages) != 1 {
		t.Fatalf("messages=%#v, want one image message", messages)
	}
	if base := messages[0].BaseInfo; base.ChannelVersion != "2.4.4" || base.BotAgent != "WeClaw/2.4.4" {
		t.Fatalf("media base_info=%+v, want 2.4.4 metadata", base)
	}
	item := messages[0].Msg.ItemList[0]
	if item.Type != ilink.ItemTypeImage || item.ImageItem == nil || item.ImageItem.Media == nil {
		t.Fatalf("sent item=%#v, want image item", item)
	}
	if item.ImageItem.Media.EncryptQueryParam != "download-param" || item.ImageItem.MidSize != 32 {
		t.Fatalf("image item=%#v", item.ImageItem)
	}
}

func TestReplierSendImageRejectsOversizedLocalFile(t *testing.T) {
	client, _, closeServer := newRecordingClient(t)
	defer closeServer()
	imagePath := filepath.Join(t.TempDir(), "oversized.png")
	file, err := os.Create(imagePath)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	if err := file.Truncate(maxLocalMediaBytes + 1); err != nil {
		file.Close()
		t.Fatalf("truncate image: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close image: %v", err)
	}

	originalUpload := uploadFileToCDN
	t.Cleanup(func() { uploadFileToCDN = originalUpload })
	uploadFileToCDN = func(context.Context, *ilink.Client, []byte, string, int) (*UploadedFile, error) {
		t.Fatal("oversized media must be rejected before upload")
		return nil, nil
	}
	reply := NewReplier(client, "user-1", "ctx-1", "client-1")
	if err := reply.SendImage(context.Background(), imagePath); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("SendImage error=%v, want size limit error", err)
	}
}
