package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func newHTTPAgentCaptureServer(t *testing.T) (*httptest.Server, <-chan []byte) {
	t.Helper()
	bodies := make(chan []byte, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(server.Close)
	return server, bodies
}

type httpCapturedPayload struct {
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func decodeCapturedPayload(t *testing.T, body []byte) httpCapturedPayload {
	t.Helper()
	var payload httpCapturedPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return payload
}

func TestHTTPAgentChatInputSendsImageURLDataURI(t *testing.T) {
	path, image := localImageTestInput(t)
	server, bodies := newHTTPAgentCaptureServer(t)
	ag, err := NewHTTPAgent(HTTPAgentConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	reply, err := ag.ChatInput(context.Background(), "conversation-1", MessageInput{
		Text: "看看这张图", Images: []ImageInput{image},
	})
	if err != nil || reply != "ok" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	payload := decodeCapturedPayload(t, <-bodies)
	if len(payload.Messages) != 1 {
		t.Fatalf("messages=%#v, want one user message", payload.Messages)
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(payload.Messages[0].Content, &parts); err != nil {
		t.Fatalf("decode multimodal content: %v", err)
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "看看这张图" {
		t.Fatalf("content parts=%#v", parts)
	}
	if parts[1].Type != "image_url" || !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("image part=%#v", parts[1])
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	encoded := strings.TrimPrefix(parts[1].ImageURL.URL, "data:image/png;base64,")
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(decoded) != string(want) {
		t.Fatalf("image data decode err=%v len=%d", err, len(decoded))
	}

	if _, err := ag.Chat(context.Background(), "conversation-1", "继续分析"); err != nil {
		t.Fatalf("follow-up Chat: %v", err)
	}
	followUp := decodeCapturedPayload(t, <-bodies)
	followUpBody, _ := json.Marshal(followUp)
	if strings.Contains(string(followUpBody), "base64,") {
		t.Fatalf("follow-up request still contains inline image data: %s", truncateForTest(followUpBody))
	}
	followUpText, _ := json.Marshal(followUp.Messages)
	if !strings.Contains(string(followUpText), "[附带 1 张图片: input.png]") {
		t.Fatalf("follow-up history=%s, want lightweight image placeholder", truncateForTest(followUpText))
	}

	ag.mu.Lock()
	history := append([]ChatMessage(nil), ag.history["conversation-1"].messages...)
	ag.mu.Unlock()
	for _, message := range history {
		if strings.Contains(message.Content, "base64") {
			t.Fatalf("history contains inline image data: %#v", message)
		}
	}
}

func TestHTTPAgentChatKeepsStringContentForTextOnly(t *testing.T) {
	server, bodies := newHTTPAgentCaptureServer(t)
	ag, err := NewHTTPAgent(HTTPAgentConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Chat(context.Background(), "conversation-1", "hello"); err != nil {
		t.Fatal(err)
	}
	payload := decodeCapturedPayload(t, <-bodies)
	last := payload.Messages[len(payload.Messages)-1]
	var content string
	if err := json.Unmarshal(last.Content, &content); err != nil {
		t.Fatalf("text-only content must stay a JSON string: %v (%s)", err, last.Content)
	}
	if content != "hello" {
		t.Fatalf("content=%q, want hello", content)
	}
}

func TestHTTPAgentChatInputRejectsOversizedRequestBody(t *testing.T) {
	data := make([]byte, maxHTTPAgentRequestBytes*3/4)
	copy(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	path := pathForHTTPImageTest(t)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()
	ag, err := NewHTTPAgent(HTTPAgentConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	_, err = ag.ChatInput(context.Background(), "conversation-1", MessageInput{
		Text: "大图", Images: []ImageInput{{Path: path, Name: "huge.png", MIMEType: "image/png"}},
	})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("ChatInput error=%v, want explicit request body too large", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("oversized request reached server %d times", requests.Load())
	}
}

func pathForHTTPImageTest(t *testing.T) string {
	t.Helper()
	return t.TempDir() + "/huge.png"
}

func truncateForTest(data []byte) string {
	if len(data) > 400 {
		return string(data[:400]) + "..."
	}
	return string(data)
}
