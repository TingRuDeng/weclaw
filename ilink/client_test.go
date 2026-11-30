package ilink

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestClientMethodsRejectBusinessErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ret":17,"errmsg":"denied"}`))
	}))
	defer server.Close()
	client := NewClient(&Credentials{BaseURL: server.URL})

	tests := []struct {
		name string
		call func() error
	}{
		{name: "send message", call: func() error {
			_, err := client.SendMessage(context.Background(), &SendMessageRequest{})
			return err
		}},
		{name: "get config", call: func() error {
			_, err := client.GetConfig(context.Background(), "user", "token")
			return err
		}},
		{name: "get upload url", call: func() error {
			_, err := client.GetUploadURL(context.Background(), &GetUploadURLRequest{})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err == nil {
				t.Fatal("business error should be returned")
			}
		})
	}
}

func TestBuildBaseInfoMatchesOpenclawWeixin244(t *testing.T) {
	info := BuildBaseInfo()
	if info.ChannelVersion != "2.4.4" || info.BotAgent != "WeClaw/2.4.4" {
		t.Fatalf("BuildBaseInfo()=%+v, want 2.4.4 metadata", info)
	}
}

func TestClientRequestsCarryChannelMetadata(t *testing.T) {
	var mu sync.Mutex
	bodies := make(map[string][]byte)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read %s request: %v", r.URL.Path, err)
			return
		}
		mu.Lock()
		bodies[r.URL.Path] = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			_, _ = w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getconfig":
			_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"ticket"}`))
		case "/ilink/bot/sendtyping":
			_, _ = w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getuploadurl":
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClient(&Credentials{BaseURL: server.URL})
	ctx := context.Background()

	if _, err := client.GetUpdates(ctx, "buffer"); err != nil {
		t.Fatalf("GetUpdates error: %v", err)
	}
	if _, err := client.GetConfig(ctx, "user", "context-token"); err != nil {
		t.Fatalf("GetConfig error: %v", err)
	}
	if err := client.SendTyping(ctx, "user", "ticket", TypingStatusTyping); err != nil {
		t.Fatalf("SendTyping error: %v", err)
	}
	callerBaseInfo := BaseInfo{ChannelVersion: "caller-version", BotAgent: "caller-agent"}
	uploadReq := &GetUploadURLRequest{
		FileKey: "file-key", MediaType: CDNMediaTypeImage, ToUserID: "user", BaseInfo: callerBaseInfo,
	}
	if _, err := client.GetUploadURL(ctx, uploadReq); err != nil {
		t.Fatalf("GetUploadURL error: %v", err)
	}
	if uploadReq.BaseInfo != callerBaseInfo {
		t.Fatalf("GetUploadURL mutated caller BaseInfo=%+v, want %+v", uploadReq.BaseInfo, callerBaseInfo)
	}

	mu.Lock()
	snapshot := make(map[string][]byte, len(bodies))
	for path, body := range bodies {
		snapshot[path] = append([]byte(nil), body...)
	}
	mu.Unlock()

	for _, path := range []string{
		"/ilink/bot/getupdates",
		"/ilink/bot/getconfig",
		"/ilink/bot/sendtyping",
		"/ilink/bot/getuploadurl",
	} {
		body, ok := snapshot[path]
		if !ok {
			t.Fatalf("missing request body for %s", path)
		}
		var envelope struct {
			BaseInfo BaseInfo `json:"base_info"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatalf("decode %s request: %v", path, err)
		}
		if envelope.BaseInfo.ChannelVersion != "2.4.4" || envelope.BaseInfo.BotAgent != "WeClaw/2.4.4" {
			t.Fatalf("%s base_info=%+v, want 2.4.4 metadata", path, envelope.BaseInfo)
		}
	}

	var uploaded GetUploadURLRequest
	if err := json.Unmarshal(snapshot["/ilink/bot/getuploadurl"], &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.FileKey != "file-key" || uploaded.MediaType != CDNMediaTypeImage || uploaded.ToUserID != "user" {
		t.Fatalf("upload request=%+v, want caller fields preserved", uploaded)
	}
}

func TestClientRejectsOversizedPostAndGetResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 33)))
	}))
	defer server.Close()
	client := NewClient(&Credentials{BaseURL: server.URL})
	client.maxResponseBytes = 32

	var result map[string]any
	if err := client.doPost(context.Background(), "/post", map[string]string{"key": "value"}, &result); err == nil ||
		!strings.Contains(err.Error(), "exceeds 32 byte limit") {
		t.Fatalf("doPost oversized response error=%v", err)
	}
	if err := client.doGet(context.Background(), server.URL+"/get", &result); err == nil ||
		!strings.Contains(err.Error(), "exceeds 32 byte limit") {
		t.Fatalf("doGet oversized response error=%v", err)
	}
}
