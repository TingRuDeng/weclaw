package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestACPCapabilitySnapshotParsesPromptImage(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "image enabled",
			raw:  `{"protocolVersion":1,"agentInfo":{"name":"claude-agent-acp"},"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}},"promptCapabilities":{"image":true}}}`,
			want: true,
		},
		{
			name: "image disabled",
			raw:  `{"protocolVersion":1,"agentInfo":{"name":"claude-agent-acp"},"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}},"promptCapabilities":{"image":false}}}`,
			want: false,
		},
		{
			name: "prompt capabilities missing",
			raw:  `{"protocolVersion":1,"agentInfo":{"name":"generic"},"agentCapabilities":{"sessionCapabilities":{}}}`,
			want: false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			snapshot, err := parseACPCapabilitySnapshot(json.RawMessage(testCase.raw))
			if err != nil {
				t.Fatalf("parseACPCapabilitySnapshot() error = %v", err)
			}
			if snapshot.Prompt.Image != testCase.want {
				t.Fatalf("Prompt.Image=%v, want %v", snapshot.Prompt.Image, testCase.want)
			}
		})
	}
}

func newACPImageTestAgent(t *testing.T, promptImage bool) *ACPAgent {
	t.Helper()
	a := NewACPAgent(ACPAgentConfig{
		ConfiguredName: "generic", Command: "mock-acp",
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	a.mu.Lock()
	a.started = true
	a.sessions["conversation-1"] = "session-1"
	a.capabilities = acpCapabilitySnapshot{Prompt: acpPromptCapabilitySnapshot{Image: promptImage}}
	a.mu.Unlock()
	return a
}

func TestACPChatInputSendsNativeImageBlocks(t *testing.T) {
	path, image := localImageTestInput(t)
	a := newACPImageTestAgent(t, true)
	var captured promptParams
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{
		Text: "看看这张图", Images: []ImageInput{image},
	})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	if len(captured.Prompt) != 2 {
		t.Fatalf("prompt entries=%#v, want text and image", captured.Prompt)
	}
	if captured.Prompt[0].Type != "text" || captured.Prompt[0].Text != "看看这张图" {
		t.Fatalf("text entry=%#v", captured.Prompt[0])
	}
	if captured.Prompt[1].Type != "image" || captured.Prompt[1].MIMEType != "image/png" {
		t.Fatalf("image entry=%#v", captured.Prompt[1])
	}
	data, err := base64.StdEncoding.DecodeString(captured.Prompt[1].Data)
	if err != nil {
		t.Fatalf("decode image data: %v", err)
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(want) {
		t.Fatalf("image data mismatch: got %d bytes want %d", len(data), len(want))
	}
}

func TestACPChatInputWithProgressEventsSendsNativeImageBlocks(t *testing.T) {
	_, image := localImageTestInput(t)
	a := newACPImageTestAgent(t, true)
	captured := false
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		prompt := params.(promptParams).Prompt
		captured = len(prompt) == 1 && prompt[0].Type == "image"
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := a.ChatInputWithProgressEvents(context.Background(), "conversation-1", MessageInput{
		Images: []ImageInput{image},
	}, func(ProgressEvent) {})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInputWithProgressEvents() = %q, %v", reply, err)
	}
	if !captured {
		t.Fatal("progress variant did not send the native image block")
	}
}

func TestACPChatInputTextOnlyUsesTextPrompt(t *testing.T) {
	a := newACPImageTestAgent(t, true)
	var captured promptParams
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}
	reply, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{Text: "hello"})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	if len(captured.Prompt) != 1 || captured.Prompt[0].Type != "text" || captured.Prompt[0].Text != "hello" {
		t.Fatalf("prompt=%#v, want text-only compatibility", captured.Prompt)
	}
}

func TestACPChatInputFallsBackWhenImageCapabilityMissing(t *testing.T) {
	_, image := localImageTestInput(t)
	a := newACPImageTestAgent(t, false)
	var captured promptParams
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{
		Text: "看看这张图", Images: []ImageInput{image},
	})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	if len(captured.Prompt) != 1 || captured.Prompt[0].Type != "text" {
		t.Fatalf("prompt entries=%#v, want explicit path fallback text", captured.Prompt)
	}
	text := captured.Prompt[0].Text
	if !strings.Contains(text, "看看这张图") || !strings.Contains(text, "本地路径：") ||
		!strings.Contains(text, filepath.Base(image.Path)) {
		t.Fatalf("fallback text=%q", text)
	}
}

func TestACPChatInputFallsBackWhenInlineImageTooLarge(t *testing.T) {
	data := make([]byte, maxInlineImageBytes+1)
	copy(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	path := filepath.Join(t.TempDir(), "large.png")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	image := ImageInput{
		Path: path, Name: "large.png", MIMEType: "image/png",
		SizeBytes: int64(len(data)), Digest: "sha256:" + hex.EncodeToString(sum[:]),
	}
	a := newACPImageTestAgent(t, true)
	var captured promptParams
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{Images: []ImageInput{image}})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	if len(captured.Prompt) != 1 || captured.Prompt[0].Type != "text" ||
		!strings.Contains(captured.Prompt[0].Text, "本地路径：") {
		t.Fatalf("prompt entries=%#v, want explicit path fallback", captured.Prompt)
	}
}

func TestACPChatInputFallsBackWhenInlineImageTotalTooLarge(t *testing.T) {
	data := make([]byte, 7*1024*1024)
	copy(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	images := make([]ImageInput, 0, 4)
	for index := 0; index < 4; index++ {
		path := filepath.Join(t.TempDir(), "image.png")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		images = append(images, ImageInput{Path: path, Name: "image.png", MIMEType: "image/png"})
	}
	a := newACPImageTestAgent(t, true)
	var captured promptParams
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, errors.New("unexpected rpc method: " + method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, a, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{Images: images})
	if err != nil || reply != "done" {
		t.Fatalf("ChatInput() = %q, %v", reply, err)
	}
	if len(captured.Prompt) != 1 || captured.Prompt[0].Type != "text" ||
		!strings.Contains(captured.Prompt[0].Text, "本地路径：") {
		t.Fatalf("prompt entries=%#v, want total-limit path fallback", captured.Prompt)
	}
}

func TestACPChatInputRejectsCodexAppServerPath(t *testing.T) {
	_, image := localImageTestInput(t)
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	a.protocol = protocolCodexAppServer
	_, err := a.ChatInput(context.Background(), "conversation-1", MessageInput{Images: []ImageInput{image}})
	if !errors.Is(err, ErrCodexControlRequired) {
		t.Fatalf("ChatInput error=%v, want ErrCodexControlRequired", err)
	}
}
