package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	agyEncodedChineseCwd = "/Users/test/Desktop/%E6%97%A5%E6%8A%A5"
	agyLocalChineseCwd   = "/Users/test/Desktop/日报"
)

func TestAgyACPInitializeIdentityAndCapabilities(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantAgy bool
		wantErr []string
	}{
		{
			name: "官方握手与 camelCase 能力",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}`,
			wantAgy: true,
		},
		{
			name: "官方握手与 snake_case 能力",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server"},` +
				`"agentCapabilities":{"session_capabilities":{"list":{},"resume":{}}}}`,
			wantAgy: true,
		},
		{
			name: "错误握手名称",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-acp"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}`,
			wantErr: []string{"agentInfo.name", agyACPAgentName},
		},
		{
			name: "缺少 list",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server"},` +
				`"agentCapabilities":{"sessionCapabilities":{"resume":{}}}}`,
			wantErr: []string{"缺少必需能力", testACPListCapability},
		},
		{
			name: "缺少 resume",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{}}}}`,
			wantErr: []string{"缺少必需能力", testACPResumeCapability},
		},
		{
			name: "错误协议版本",
			payload: `{"protocolVersion":2,"agentInfo":{"name":"Antigravity ACP Server"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}`,
			wantErr: []string{"protocolVersion", "2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent := newAgyTestAgent(t)
			err := agent.cacheAndValidateACPCapabilities(json.RawMessage(tc.payload))
			if len(tc.wantErr) > 0 {
				if err == nil || !containsAll(err.Error(), tc.wantErr...) {
					t.Fatalf("error=%v, want %v", err, tc.wantErr)
				}
				if agent.IsAgyACP() {
					t.Fatal("failed handshake must not lock Agy identity")
				}
				return
			}
			if err != nil {
				t.Fatalf("cache capabilities error: %v", err)
			}
			if !agent.IsAgyACP() {
				t.Fatal("official Agy handshake was not locked")
			}
		})
	}
}

func TestAgyACPRequiresConfiguredName(t *testing.T) {
	agent := newAgyTestAgent(t)
	agent.configuredName = "generic"
	if err := agent.cacheAndValidateACPCapabilities(agyCapabilityPayload(true)); err != nil {
		t.Fatalf("generic handshake error: %v", err)
	}
	if agent.IsAgyACP() {
		t.Fatal("generic configured name must not be treated as Agy")
	}
}

func TestAgyACPInitializeSubprocessAcceptance(t *testing.T) {
	agent, pidFile := newCapabilityTestAgent(t, "agy", string(agyCapabilityPayload(true)))
	agent.configuredName = canonicalAgyConfiguredName
	t.Cleanup(agent.Stop)

	if err := agent.Start(context.Background()); err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if !agent.IsAgyACP() {
		t.Fatal("initialize did not lock Agy identity")
	}
	agent.Stop()
	assertCapabilityTestProcessExited(t, pidFile)
}

func TestAgyACPListSessionsDecodesProtocolCwdAndPagination(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	var cursors []interface{}
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/list" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		values := marshalParamsForTest(t, params)
		cursors = append(cursors, values["cursor"])
		if values["cursor"] == nil {
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q,"title":"日报","updatedAt":"2026-12-13T01:00:00Z"}],"nextCursor":"page-2"}`,
				agyEncodedChineseCwd,
			)), nil
		}
		return json.RawMessage(`{"sessions":[{"sessionId":"session-2","cwd":"/Users/test/Desktop/plain"}]}`), nil
	}

	sessions, err := agent.ListAgySessions(context.Background())

	if err != nil {
		t.Fatalf("ListAgySessions error: %v", err)
	}
	want := []ACPSessionEntry{
		{
			ID: "session-1", ProtocolCwd: agyEncodedChineseCwd, LocalCwd: agyLocalChineseCwd,
			Title: "日报", UpdatedAt: "2026-12-13T01:00:00Z",
		},
		{ID: "session-2", ProtocolCwd: "/Users/test/Desktop/plain", LocalCwd: "/Users/test/Desktop/plain"},
	}
	if !reflect.DeepEqual(sessions, want) {
		t.Fatalf("sessions=%#v, want %#v", sessions, want)
	}
	if !reflect.DeepEqual(cursors, []interface{}{nil, "page-2"}) {
		t.Fatalf("cursors=%#v, want paginated cursors", cursors)
	}
}

func TestAgyACPListSessionsRejectsRepeatedCursor(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, _ string, _ interface{}) (json.RawMessage, error) {
		return json.RawMessage(`{"sessions":[],"nextCursor":"same-cursor"}`), nil
	}

	_, err := agent.ListAgySessions(context.Background())

	if err == nil || !containsAll(err.Error(), "session/list", "重复游标", "same-cursor") {
		t.Fatalf("ListAgySessions error=%v, want repeated cursor rejection", err)
	}
}

func TestAgyACPListSessionsRejectsDuplicateSessionID(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	calls := 0
	agent.rpcCall = func(_ context.Context, _ string, _ interface{}) (json.RawMessage, error) {
		calls++
		if calls == 1 {
			return json.RawMessage(`{"sessions":[{"sessionId":"duplicate","cwd":"/tmp/agy"}],"nextCursor":"page-2"}`), nil
		}
		return json.RawMessage(`{"sessions":[{"sessionId":"duplicate","cwd":"/tmp/agy"}]}`), nil
	}

	_, err := agent.ListAgySessions(context.Background())

	if err == nil || !containsAll(err.Error(), "重复 sessionId", "duplicate") {
		t.Fatalf("ListAgySessions error=%v, want duplicate session rejection", err)
	}
}

func TestAgyACPListSessionsFailsClosedOnInvalidCwdEncoding(t *testing.T) {
	tests := []struct {
		name string
		cwd  string
	}{
		{"非法百分号", "/Users/test/Desktop/%ZZ"},
		{"截断编码", "/Users/test/Desktop/%E6%97"},
		{"解码后首尾空白", "/Users/test/Desktop/%20"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent := newReadyAgyTestAgent(t)
			agent.rpcCall = func(_ context.Context, _ string, _ interface{}) (json.RawMessage, error) {
				return json.RawMessage(fmt.Sprintf(
					`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, tc.cwd,
				)), nil
			}

			_, err := agent.ListAgySessions(context.Background())

			if err == nil || !containsAll(err.Error(), "session/list", "cwd") {
				t.Fatalf("ListAgySessions error=%v, want fail-closed cwd error", err)
			}
		})
	}
}

func TestAgyACPUseSessionResumesWithProtocolCwdAndKeepsRemoteConfig(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.SetAgyModel("gemini-4-pro", "low")
	var resumed acpSessionResumeParams
	setConfigCalls := 0
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/resume":
			resumed = params.(acpSessionResumeParams)
			return agyConfigEnvelopeForTest("", "gemini-4-neon", "high", "plan"), nil
		case "session/set_config_option":
			setConfigCalls++
			return nil, fmt.Errorf("resume must not reapply global defaults")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	if err := agent.UseAgySession(context.Background(), "conversation-1", "session-1"); err != nil {
		t.Fatalf("UseAgySession error: %v", err)
	}

	if resumed.SessionID != "session-1" || resumed.Cwd != agyEncodedChineseCwd {
		t.Fatalf("session/resume params=%#v, want original ProtocolCwd", resumed)
	}
	if setConfigCalls != 0 {
		t.Fatalf("session/set_config_option calls=%d, want 0", setConfigCalls)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("CurrentAgySession=(%q,%v)", sessionID, ok)
	}
	if cwd := agent.cwdForConversation("conversation-1"); cwd != agyLocalChineseCwd {
		t.Fatalf("conversation cwd=%q, want decoded %q", cwd, agyLocalChineseCwd)
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-neon" || config.Effort != "high" || config.Mode != "plan" {
		t.Fatalf("AgySessionConfig=(%#v,%v), want remote config preserved", config, ok)
	}
	if defaults := agent.AgyModelStatus(); defaults.Model != "gemini-4-pro" || defaults.Effort != "low" {
		t.Fatalf("defaults=%#v, resume must not mutate explicit defaults", defaults)
	}
}

func TestAgyACPUseSessionReusesOneResumePerRuntimeGeneration(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	resumeCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/resume":
			resumeCalls++
			return agyConfigEnvelopeForTest("", "gemini-4-neon", "high", "default"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	for _, conversationID := range []string{"frontend-a", "frontend-b"} {
		if err := agent.UseAgySession(context.Background(), conversationID, "session-1"); err != nil {
			t.Fatalf("UseAgySession(%s): %v", conversationID, err)
		}
	}

	if resumeCalls != 1 {
		t.Fatalf("session/resume calls=%d, want one per runtime generation", resumeCalls)
	}
}

func TestAgyACPLazyResumeAfterRuntimeRestartKeepsProtocolCwd(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	var resumeCwds []string
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/resume":
			resumeCwds = append(resumeCwds, params.(acpSessionResumeParams).Cwd)
			return agyConfigEnvelopeForTest("", "gemini-4-neon", "high", "default"), nil
		case "session/prompt":
			sendLegacyTestReply(t, agent, legacyTestReply{sessionID: "session-1", text: "done"})
			return json.RawMessage(`{"ok":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}
	if err := agent.UseAgySession(context.Background(), "conversation-1", "session-1"); err != nil {
		t.Fatalf("UseAgySession error: %v", err)
	}

	agent.mu.Lock()
	agent.legacyRuntimeGeneration++
	agent.resetClaudeHostSessionStateLocked()
	agent.started = true
	agent.mu.Unlock()

	reply, err := agent.Chat(context.Background(), "conversation-1", "hello")

	if err != nil || reply != "done" {
		t.Fatalf("Chat=(%q,%v), want lazy resume then prompt", reply, err)
	}
	wantCwds := []string{agyEncodedChineseCwd, agyEncodedChineseCwd}
	if !reflect.DeepEqual(resumeCwds, wantCwds) {
		t.Fatalf("session/resume cwds=%#v, want original ProtocolCwd preserved", resumeCwds)
	}
}

func TestAgyACPUseSessionRejectsStaleBindingRevision(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/resume":
			agent.ClearAgySession("conversation-1")
			return agyConfigEnvelopeForTest("", "gemini-4-neon", "high", "default"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	err := agent.UseAgySession(context.Background(), "conversation-1", "session-1")

	if err == nil || !containsAll(err.Error(), "绑定", "变化") {
		t.Fatalf("UseAgySession error=%v, want stale revision rejection", err)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); ok || sessionID != "" {
		t.Fatalf("binding=(%q,%v), want empty after stale revision", sessionID, ok)
	}
}

func TestAgyACPNewSessionUsesLocalCwdAndAppliesExplicitDefaults(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.SetAgyModel("gemini-4-neon", "high")
	localCwd := filepath.Join(t.TempDir(), "日报")
	if err := os.MkdirAll(localCwd, 0o700); err != nil {
		t.Fatal(err)
	}
	var newParams newSessionParams
	var setCalls []sessionConfigOptionParams
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "session/new":
			newParams = params.(newSessionParams)
			return agyNewSessionResultForTest("session-new", "gemini-4-pro", "low", "default"), nil
		case "session/set_config_option":
			request := params.(sessionConfigOptionParams)
			setCalls = append(setCalls, request)
			model, effort := "gemini-4-neon", "low"
			if request.ConfigID == agyModelConfigID {
				model = request.Value
			}
			if request.ConfigID == agyEffortConfigID {
				effort = request.Value
			}
			return agyConfigEnvelopeForTest("", model, effort, "default"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	sessionID, err := agent.NewAgySession(context.Background(), "conversation-1", localCwd)

	if err != nil || sessionID != "session-new" {
		t.Fatalf("NewAgySession=(%q,%v)", sessionID, err)
	}
	if newParams.Cwd != localCwd {
		t.Fatalf("session/new cwd=%q, want real local path %q", newParams.Cwd, localCwd)
	}
	if len(setCalls) != 2 {
		t.Fatalf("set_config_option calls=%#v, want model and thought_level", setCalls)
	}
	if setCalls[0].ConfigID != agyModelConfigID || setCalls[0].Value != "gemini-4-neon" {
		t.Fatalf("model call=%#v", setCalls[0])
	}
	if setCalls[1].ConfigID != agyEffortConfigID || setCalls[1].Value != "high" {
		t.Fatalf("effort call=%#v", setCalls[1])
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-neon" || config.Effort != "high" {
		t.Fatalf("AgySessionConfig=(%#v,%v)", config, ok)
	}
	models, err := agent.ListAgyModels(context.Background())
	if err != nil || len(models) != 2 {
		t.Fatalf("ListAgyModels=(%#v,%v), want reported models", models, err)
	}
}

func TestAgyACPNewSessionUsesServerDefaultsWithoutExplicitConfig(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	setCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/new":
			return agyNewSessionResultForTest("session-new", "gemini-4-pro", "medium", "auto"), nil
		case "session/set_config_option":
			setCalls++
			return nil, fmt.Errorf("unexpected explicit config")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	if _, err := agent.NewAgySession(context.Background(), "conversation-1", t.TempDir()); err != nil {
		t.Fatalf("NewAgySession error: %v", err)
	}

	if setCalls != 0 {
		t.Fatalf("set_config_option calls=%d, want Agy defaults untouched", setCalls)
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-pro" || config.Effort != "medium" || config.Mode != "auto" {
		t.Fatalf("AgySessionConfig=(%#v,%v), want server defaults", config, ok)
	}
}

func TestAgyACPRejectsValuesOutsideConfigOptions(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	options := agyConfigOptionsForTest("gemini-4-neon", "high", "default")
	if err := agent.cacheAgySessionConfigAt("session-1", options, 0); err != nil {
		t.Fatalf("cache config: %v", err)
	}
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.mu.Unlock()
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		return nil, fmt.Errorf("unexpected rpc method: %s", method)
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Model: "gemini-4-neon-high",
	})

	if err == nil || !containsAll(err.Error(), "gemini-4-neon-high", "不支持") {
		t.Fatalf("SetAgySessionConfig error=%v, want strict configOptions rejection", err)
	}

	agent.SetAgyModel("gemini-4-neon-high", "high")
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method == "session/new" {
			return agyNewSessionResultForTest("session-2", "gemini-4-neon", "low", "default"), nil
		}
		return nil, fmt.Errorf("unexpected rpc method: %s", method)
	}
	if _, err := agent.NewAgySession(context.Background(), "conversation-2", t.TempDir()); err == nil ||
		!containsAll(err.Error(), "gemini-4-neon-high", "不支持") {
		t.Fatalf("NewAgySession error=%v, want explicit default rejection", err)
	}
}

func TestAgyACPListModelsEmptyBeforeReport(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	models, err := agent.ListAgyModels(context.Background())
	if err != nil {
		t.Fatalf("ListAgyModels error: %v", err)
	}
	if models == nil || len(models) != 0 {
		t.Fatalf("models=%#v, want empty non-nil slice without Claude fallback", models)
	}
}

func TestAgyACPSetSessionConfigRejectsConcurrentBindingChange(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method != "session/new" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		return agyNewSessionResultForTest("session-1", "gemini-4-neon", "low", "default"), nil
	}
	if _, err := agent.NewAgySession(context.Background(), "conversation-1", t.TempDir()); err != nil {
		t.Fatalf("NewAgySession error: %v", err)
	}
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method != "session/set_config_option" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		agent.ClearAgySession("conversation-1")
		return agyConfigEnvelopeForTest("", "gemini-4-pro", "high", "default"), nil
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Model: "gemini-4-pro",
	})

	if err == nil || !containsAll(err.Error(), "绑定", "变化") {
		t.Fatalf("SetAgySessionConfig error=%v, want stale binding rejection", err)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); ok || sessionID != "" {
		t.Fatalf("binding=(%q,%v), want no cross-write", sessionID, ok)
	}
}

func TestAgyACPImagePromptUsesStandardImageBlock(t *testing.T) {
	_, image := localImageTestInput(t)
	agent := newReadyAgyTestAgent(t)
	agent.mu.Lock()
	agent.started = true
	agent.sessions["conversation-1"] = "session-1"
	agent.sessionGenerations["conversation-1"] = agent.legacyRuntimeGeneration
	agent.mu.Unlock()
	var captured promptParams
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/prompt" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		captured = params.(promptParams)
		sendLegacyTestReply(t, agent, legacyTestReply{sessionID: "session-1", text: "done"})
		return json.RawMessage(`{}`), nil
	}

	reply, err := agent.ChatInput(context.Background(), "conversation-1", MessageInput{
		Text: "看看这张图", Images: []ImageInput{image},
	})

	if err != nil || reply != "done" {
		t.Fatalf("ChatInput=(%q,%v)", reply, err)
	}
	if len(captured.Prompt) != 2 || captured.Prompt[1].Type != "image" ||
		captured.Prompt[1].MIMEType != "image/png" {
		t.Fatalf("prompt entries=%#v, want standard ACP image block", captured.Prompt)
	}
}

func TestAgyACPStandardPermissionRequestUsesSharedBridge(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	output := &bytes.Buffer{}
	agent.mu.Lock()
	agent.stdin = acpServerRequestTestWriteCloser{Buffer: output}
	agent.mu.Unlock()
	t.Cleanup(func() {
		agent.mu.Lock()
		agent.stdin = nil
		agent.mu.Unlock()
	})
	turnCh := make(chan *codexTurnEvent, 1)
	agent.notifyMu.Lock()
	agent.turnCh["session-1"] = turnCh
	agent.notifyMu.Unlock()

	agent.handlePermissionRequest(`{"jsonrpc":"2.0","id":8,"method":"session/request_permission","params":{"sessionId":"session-1","toolCall":{"title":"Run tests"},"options":[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"},{"optionId":"reject-once","name":"Reject once","kind":"reject_once"}]}}`)

	var event *codexTurnEvent
	select {
	case event = <-turnCh:
	default:
		t.Fatal("standard ACP permission request was not dispatched")
	}
	if event.Approval == nil {
		t.Fatal("approval event missing")
	}
	if err := event.Approval.Respond(context.Background(), "allow-once"); err != nil {
		t.Fatalf("approval response error: %v", err)
	}
	var response struct {
		ID     int64 `json:"id"`
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.ID != 8 || response.Result.Outcome.Outcome != "selected" ||
		response.Result.Outcome.OptionID != "allow-once" {
		t.Fatalf("permission response=%+v", response)
	}
}

func TestAgyACPStringIDPermissionRequestRoundTripsRawID(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	output := &bytes.Buffer{}
	agent.mu.Lock()
	agent.stdin = acpServerRequestTestWriteCloser{Buffer: output}
	agent.mu.Unlock()
	t.Cleanup(func() {
		agent.mu.Lock()
		agent.stdin = nil
		agent.mu.Unlock()
	})
	turnCh := make(chan *codexTurnEvent, 1)
	agent.notifyMu.Lock()
	agent.turnCh["session-1"] = turnCh
	agent.notifyMu.Unlock()

	agent.handleACPWireLine(`{"jsonrpc":"2.0","id":"agy-permission-1","method":"session/request_permission","params":{"sessionId":"session-1","toolCall":{"title":"Run tests"},"options":[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"},{"optionId":"reject-once","name":"Reject once","kind":"reject_once"}]}}`)

	var event *codexTurnEvent
	select {
	case event = <-turnCh:
	case <-time.After(time.Second):
		t.Fatalf("string-id permission request was not dispatched; response=%s", output.String())
	}
	if event.Approval == nil {
		t.Fatal("approval event missing")
	}
	if got := event.Approval.Request.RequestID; got != "agy-permission-1" {
		t.Fatalf("RequestID=%q, want agy-permission-1 without JSON quotes", got)
	}
	if err := event.Approval.Respond(context.Background(), "allow-once"); err != nil {
		t.Fatalf("approval response error: %v", err)
	}

	var response struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"agy-permission-1"` {
		t.Fatalf("response id=%s, want JSON string %q", response.ID, "agy-permission-1")
	}
	if response.Result.Outcome.Outcome != "selected" || response.Result.Outcome.OptionID != "allow-once" {
		t.Fatalf("permission response=%+v", response)
	}
}

func TestAgyACPStringIDPermissionRequestInvalidParamsReturnsInvalidParams(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	output := &bytes.Buffer{}
	agent.mu.Lock()
	agent.stdin = acpServerRequestTestWriteCloser{Buffer: output}
	agent.mu.Unlock()
	t.Cleanup(func() {
		agent.mu.Lock()
		agent.stdin = nil
		agent.mu.Unlock()
	})

	agent.handleACPWireLine(`{"jsonrpc":"2.0","id":"agy-bad-params","method":"session/request_permission","params":"not-an-object"}`)

	var response struct {
		ID    json.RawMessage `json:"id"`
		Error *rpcError       `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"agy-bad-params"` {
		t.Fatalf("response id=%s, want raw JSON string %q", response.ID, "agy-bad-params")
	}
	if response.Error == nil || response.Error.Code != rpcInvalidParams {
		t.Fatalf("error=%+v, want -32602 invalid params", response.Error)
	}
}

func TestAgyACPDirectPermissionInvalidParamsUsesRawIDFallback(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	output := &bytes.Buffer{}
	agent.mu.Lock()
	agent.stdin = acpServerRequestTestWriteCloser{Buffer: output}
	agent.mu.Unlock()
	t.Cleanup(func() {
		agent.mu.Lock()
		agent.stdin = nil
		agent.mu.Unlock()
	})

	agent.handlePermissionRequest(`{"jsonrpc":"2.0","id":"agy-direct-bad","method":"session/request_permission","params":"not-an-object"}`)

	var response struct {
		ID    json.RawMessage `json:"id"`
		Error *rpcError       `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"agy-direct-bad"` {
		t.Fatalf("response id=%s, want raw JSON string %q", response.ID, "agy-direct-bad")
	}
	if response.Error == nil || response.Error.Code != rpcInvalidParams {
		t.Fatalf("error=%+v, want -32602 invalid params", response.Error)
	}
}

func newAgyTestAgent(t *testing.T) *ACPAgent {
	t.Helper()
	return NewACPAgent(ACPAgentConfig{
		ConfiguredName: canonicalAgyConfiguredName,
		Command:        "mock-agy",
		Cwd:            t.TempDir(),
		StateFile:      filepath.Join(t.TempDir(), "state.json"),
	})
}

func newReadyAgyTestAgent(t *testing.T) *ACPAgent {
	t.Helper()
	agent := newAgyTestAgent(t)
	if err := agent.cacheAndValidateACPCapabilities(agyCapabilityPayload(true)); err != nil {
		t.Fatalf("cache Agy capabilities: %v", err)
	}
	return agent
}

func agyCapabilityPayload(image bool) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"protocolVersion":1,"agentInfo":{"name":%q,"title":"Antigravity","version":"1.0.0"},`+
			`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{},"load":{}},"promptCapabilities":{"image":%t}}}`,
		agyACPAgentName, image,
	))
}

func agyConfigOptionsForTest(model string, effort string, mode string) []acpSessionConfigOption {
	return []acpSessionConfigOption{
		{
			ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: model,
			Options: []acpSessionConfigChoice{
				{Value: "gemini-4-neon", Name: "Gemini 4 Neon"},
				{Value: "gemini-4-pro", Name: "Gemini 4 Pro"},
			},
		},
		{
			ID: "thought_level", Name: "Thinking", Category: "thought_level", Type: "select", CurrentValue: effort,
			Options: []acpSessionConfigChoice{
				{Value: "low", Name: "Low"},
				{Value: "medium", Name: "Medium"},
				{Value: "high", Name: "High"},
				{Value: "xhigh", Name: "Extra High"},
			},
		},
		{
			ID: "mode", Name: "Mode", Category: "mode", Type: "select", CurrentValue: mode,
			Options: []acpSessionConfigChoice{
				{Value: "default", Name: "Default"},
				{Value: "accept-edits", Name: "Accept Edits"},
				{Value: "auto", Name: "Auto"},
				{Value: "plan", Name: "Plan"},
			},
		},
	}
}

func agyConfigEnvelopeForTest(sessionID string, model string, effort string, mode string) json.RawMessage {
	payload := map[string]interface{}{
		"configOptions": agyConfigOptionsForTest(model, effort, mode),
	}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	data, _ := json.Marshal(payload)
	return data
}

func agyNewSessionResultForTest(sessionID string, model string, effort string, mode string) json.RawMessage {
	return agyConfigEnvelopeForTest(sessionID, model, effort, mode)
}

func TestAgyACPDecodeLocalCwdNormalizesCleanPath(t *testing.T) {
	decoded, err := decodeAgyLocalCwd("/Users/test/Desktop/a/../%E6%97%A5%E6%8A%A5")
	if err != nil {
		t.Fatalf("decodeAgyLocalCwd error: %v", err)
	}
	if decoded != "/Users/test/Desktop/日报" {
		t.Fatalf("decoded=%q, want cleaned decoded path", decoded)
	}
	if !strings.HasSuffix(decoded, "日报") {
		t.Fatalf("decoded=%q", decoded)
	}
}
