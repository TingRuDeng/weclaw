package mobile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/messaging"
)

func mobileAgyDefaultConfig() agent.AgySessionConfig {
	return agent.AgySessionConfig{
		Model: "gemini-4-neon", Effort: "low", Mode: "default",
		ModelOptions:  []string{"gemini-4-neon", "gemini-4-pro"},
		EffortOptions: []string{"low", "medium", "high", "xhigh"},
		ModeOptions:   []string{"default", "accept-edits", "auto", "plan"},
		ModelChoices: []agent.AgyConfigChoice{
			{Value: "gemini-4-neon", Name: "Gemini 4 Neon"},
			{Value: "gemini-4-pro", Name: "Gemini 4 Pro"},
		},
		EffortChoices: []agent.AgyConfigChoice{
			{Value: "low", Name: "Low"}, {Value: "medium", Name: "Medium"},
			{Value: "high", Name: "High"}, {Value: "xhigh", Name: "Extra High"},
		},
		ModeChoices: []agent.AgyConfigChoice{
			{Value: "default", Name: "Default"}, {Value: "accept-edits", Name: "Accept Edits"},
			{Value: "auto", Name: "Auto"}, {Value: "plan", Name: "Plan"},
		},
	}
}

type mobileFakeAgy struct {
	mu sync.Mutex

	sessions     []agent.ACPSessionEntry
	current      map[string]string
	configs      map[string]agent.AgySessionConfig
	newCalls     []string
	setConfigs   []agent.AgySessionConfigUpdate
	newSessionID int
	chatFn       func(ctx context.Context, conversationID string, message string) (string, error)
}

func newMobileFakeAgy(workspace string) *mobileFakeAgy {
	return &mobileFakeAgy{
		sessions: []agent.ACPSessionEntry{{
			ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报",
		}},
		current: make(map[string]string),
		configs: make(map[string]agent.AgySessionConfig),
	}
}

func (f *mobileFakeAgy) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	f.mu.Lock()
	fn := f.chatFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, conversationID, message)
	}
	return "mobile reply", nil
}

func (f *mobileFakeAgy) ResetSession(context.Context, string) (string, error) { return "", nil }

func (f *mobileFakeAgy) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "agy", Type: "acp", Model: "gemini-4-neon", Command: "agy"}
}

func (f *mobileFakeAgy) SetCwd(string) {}

func (f *mobileFakeAgy) IsAgyACP() bool { return true }

func (f *mobileFakeAgy) ListAgySessions(context.Context) ([]agent.ACPSessionEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agent.ACPSessionEntry(nil), f.sessions...), nil
}

func (f *mobileFakeAgy) UseAgySession(_ context.Context, conversationID string, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current[conversationID] = sessionID
	if _, ok := f.configs[conversationID]; !ok {
		f.configs[conversationID] = mobileAgyDefaultConfig()
	}
	return nil
}

func (f *mobileFakeAgy) UseAgySessionWithRecentMessages(
	ctx context.Context,
	conversationID string,
	sessionID string,
) (agent.AgyLoadedHistory, error) {
	if err := f.UseAgySession(ctx, conversationID, sessionID); err != nil {
		return agent.AgyLoadedHistory{}, err
	}
	return agent.AgyLoadedHistory{
		Messages: []agent.AgyLoadedMessage{
			{Role: "user", Text: "旧问题"}, {Role: "assistant", Text: "旧答复"},
		},
		LatestReply: "旧答复", HistoryComplete: false,
	}, nil
}

func (f *mobileFakeAgy) CurrentAgySession(conversationID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sessionID := f.current[conversationID]
	return sessionID, sessionID != ""
}

func (f *mobileFakeAgy) ClearAgySession(conversationID string) {
	f.mu.Lock()
	delete(f.current, conversationID)
	f.mu.Unlock()
}

func (f *mobileFakeAgy) NewAgySession(_ context.Context, conversationID string, localCwd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.newSessionID++
	sessionID := fmt.Sprintf("mobile-new-%d", f.newSessionID)
	f.newCalls = append(f.newCalls, conversationID)
	f.sessions = append(f.sessions, agent.ACPSessionEntry{
		ID: sessionID, LocalCwd: localCwd, ProtocolCwd: localCwd, Title: "新会话",
	})
	f.current[conversationID] = sessionID
	f.configs[conversationID] = mobileAgyDefaultConfig()
	return sessionID, nil
}

func (f *mobileFakeAgy) RestoreAgySessionBinding(conversationID string, sessionID string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current[conversationID] = sessionID
	if _, ok := f.configs[conversationID]; !ok {
		f.configs[conversationID] = mobileAgyDefaultConfig()
	}
	return nil
}

func (f *mobileFakeAgy) AgyModelStatus() agent.AgyModelStatus {
	return agent.AgyModelStatus{}
}

func (f *mobileFakeAgy) SetAgyModel(string, string) {}

func (f *mobileFakeAgy) ResetAgyModel() {}

func (f *mobileFakeAgy) ListAgyModels(context.Context) ([]agent.AgyModel, error) {
	return nil, nil
}

func (f *mobileFakeAgy) AgySessionConfig(conversationID string) (agent.AgySessionConfig, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	config, ok := f.configs[conversationID]
	return config, ok
}

func (f *mobileFakeAgy) SetAgySessionConfig(_ context.Context, update agent.AgySessionConfigUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	config, ok := f.configs[update.ConversationID]
	if !ok {
		return agent.ErrAgentSessionNotBound
	}
	if model := strings.TrimSpace(update.Model); model != "" {
		if !mobileStringListed(config.ModelOptions, model) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "model", Value: model, Available: config.ModelOptions,
			}
		}
		config.Model = model
	}
	if effort := strings.TrimSpace(update.Effort); effort != "" {
		if !mobileStringListed(config.EffortOptions, effort) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "thought_level", Value: effort, Available: config.EffortOptions,
			}
		}
		config.Effort = effort
	}
	if mode := strings.TrimSpace(update.Mode); mode != "" {
		if !mobileStringListed(config.ModeOptions, mode) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "mode", Value: mode, Available: config.ModeOptions,
			}
		}
		config.Mode = mode
	}
	f.configs[update.ConversationID] = config
	f.setConfigs = append(f.setConfigs, update)
	return nil
}

func mobileStringListed(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func newMobileAgyFixture(t *testing.T, origin string) (*mobileFixture, *mobileFakeAgy, string) {
	t.Helper()
	cfg := config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: origin,
		AllowInsecureHTTP: strings.HasPrefix(origin, "http://"),
	}
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "mobile", "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	ag := newMobileFakeAgy(workspace)
	handler := messaging.NewHandlerWithErrorFactory(func(_ context.Context, name string) (agent.Agent, error) {
		if strings.EqualFold(name, "agy") {
			return ag, nil
		}
		return nil, fmt.Errorf("unexpected agent %s", name)
	}, nil)
	handler.SetAgentMetas([]messaging.AgentMeta{{Name: "agy", Type: "acp", Command: "agy"}})
	handler.SetAgentWorkDirs(map[string]string{"agy": workspace})
	handler.SetDefaultAgentName("agy")
	if err := handler.SetAgySessionFile(filepath.Join(t.TempDir(), "agy-sessions.json")); err != nil {
		t.Fatal(err)
	}
	if err := handler.SetAgentSessionFile(filepath.Join(t.TempDir(), "agent-sessions.json")); err != nil {
		t.Fatal(err)
	}
	if err := handler.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatal(err)
	}
	facade := handler.ControlFacade()
	runs := &mobileFakeRuns{
		pollRaw: json.RawMessage(`{"selected":{"key":"run-a"},"runs":[]}`),
		diffRaw: json.RawMessage(`{"diffMode":"working-tree","truncated":false,"files":[]}`),
	}
	server, err := NewServer(normalized, facade, WithDeviceManager(manager), WithRunsClient(runs))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		ts.Close()
		server.Close()
		facade.Close()
	})
	parsed, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	return &mobileFixture{
		server: server, ts: ts, manager: manager, facade: facade,
		runs: runs, origin: origin, host: parsed.Host,
	}, ag, workspace
}

func TestMobileAgyRoutesAuthAndStatusCodes(t *testing.T) {
	f, ag, workspace := newMobileAgyFixture(t, "https://mobile.example.com")
	unauthPaths := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/mobile/v1/agy/workspaces", ""},
		{http.MethodPost, "/mobile/v1/agy/sessions", `{"workspace":"` + workspace + `"}`},
		{http.MethodGet, "/mobile/v1/sessions/agy/session-1/config", ""},
		{http.MethodPatch, "/mobile/v1/sessions/agy/session-1/config", `{"mode":"plan"}`},
		{http.MethodPost, "/mobile/v1/sessions/agy/session-1/interrupt", `{}`},
		{http.MethodPost, "/mobile/v1/sessions/agy/session-1/interactions/i1", `{"optionId":"allow"}`},
	}
	for _, tc := range unauthPaths {
		resp := f.do(t, tc.method, tc.path, nil, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s status=%d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	token, _ := f.pairNative(t)
	auth := map[string]string{"Authorization": "Bearer " + token}

	resp := f.do(t, http.MethodGet, "/mobile/v1/agy/workspaces", auth, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"workspaces"`) ||
		!strings.Contains(string(body), workspace) {
		t.Fatalf("workspaces status=%d body=%s", resp.StatusCode, body)
	}

	resp = f.do(t, http.MethodPost, "/mobile/v1/agy/sessions", auth, `{"workspace":"`+workspace+`"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"kind":"agy"`) ||
		!strings.Contains(string(body), `"mobile-new-1"`) {
		t.Fatalf("create agy session status=%d body=%s", resp.StatusCode, body)
	}
	ag.mu.Lock()
	if len(ag.newCalls) != 1 || !strings.HasPrefix(ag.newCalls[0], "mobile:agy:") {
		ag.mu.Unlock()
		t.Fatalf("new session calls=%#v", ag.newCalls)
	}
	ag.mu.Unlock()

	outside := t.TempDir()
	resp = f.do(t, http.MethodPost, "/mobile/v1/agy/sessions", auth, `{"workspace":"`+outside+`"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "workspace_forbidden") {
		t.Fatalf("outside create status=%d body=%s", resp.StatusCode, body)
	}
	resp = f.do(t, http.MethodPost, "/mobile/v1/agy/sessions", auth, `{`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid create body status=%d", resp.StatusCode)
	}

	resp = f.do(t, http.MethodGet, "/mobile/v1/sessions/agy/session-1/config", auth, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"sessionId":"session-1"`) ||
		!strings.Contains(string(body), `"thoughtLevel":"low"`) ||
		!strings.Contains(string(body), `"modelOptions"`) ||
		!strings.Contains(string(body), `"mode":"default"`) {
		t.Fatalf("get agy config status=%d body=%s", resp.StatusCode, body)
	}

	resp = f.do(t, http.MethodPatch, "/mobile/v1/sessions/agy/session-1/config", auth,
		`{"model":"gemini-4-pro","thoughtLevel":"high","mode":"plan"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"model":"gemini-4-pro"`) ||
		!strings.Contains(string(body), `"thoughtLevel":"high"`) ||
		!strings.Contains(string(body), `"mode":"plan"`) {
		t.Fatalf("patch agy config status=%d body=%s", resp.StatusCode, body)
	}
	resp = f.do(t, http.MethodPatch, "/mobile/v1/sessions/agy/session-1/config", auth, `{"mode":"bogus"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_request") {
		t.Fatalf("invalid patch config status=%d body=%s", resp.StatusCode, body)
	}

	// Active turn send + interrupt route works for agy and returns 202.
	entered := make(chan struct{}, 1)
	ag.mu.Lock()
	ag.chatFn = func(ctx context.Context, _ string, _ string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	ag.mu.Unlock()
	resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/agy/session-1/messages", auth,
		`{"text":"手机发送","clientMessageId":"mobile-1"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || !strings.Contains(string(body), `"accepted":true`) {
		t.Fatalf("agy send status=%d body=%s", resp.StatusCode, body)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("agy chat did not start")
	}
	resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/agy/session-1/interrupt", auth, `{}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || !strings.Contains(string(body), `"accepted":true`) ||
		!strings.Contains(string(body), `"sessionId":"session-1"`) {
		t.Fatalf("agy interrupt status=%d body=%s", resp.StatusCode, body)
	}
	waitSnapshot := func() map[string]any {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			resp := f.do(t, http.MethodGet, "/mobile/v1/sessions/agy/session-1", auth, "")
			var snapshot map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&snapshot)
			resp.Body.Close()
			if snapshot["state"] == messaging.ControlStateIdle {
				return snapshot
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("agy snapshot did not return to idle")
		return nil
	}
	waitSnapshot()
	resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/agy/session-1/interrupt", auth, `{}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "turn_changed") {
		t.Fatalf("idle agy interrupt status=%d body=%s", resp.StatusCode, body)
	}

	// Legacy Codex routes still work through generalized handlers.
	resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/codex/thread-missing/interrupt", auth,
		`{"expectedTurnId":"turn-1"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "session_not_found") {
		t.Fatalf("codex interrupt missing status=%d body=%s", resp.StatusCode, body)
	}
	resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/codex/thread-missing/interrupt", auth, `{}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_request") {
		t.Fatalf("codex interrupt missing expectedTurnId status=%d body=%s", resp.StatusCode, body)
	}
	for _, kind := range []string{"codex", "agy"} {
		resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/"+kind+"/id-1/interactions/i-missing", auth,
			`{"optionId":"allow"}`)
		body, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "interaction_resolved") {
			t.Fatalf("%s missing interaction status=%d body=%s", kind, resp.StatusCode, body)
		}
		resp = f.do(t, http.MethodPost, "/mobile/v1/sessions/"+kind+"/id-1/interactions/i-missing", auth, `{}`)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s empty interaction status=%d", kind, resp.StatusCode)
		}
	}
}

func TestMobileRunsGlobalScopeRejectsConversationID(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	token, _ := f.pairNative(t)
	auth := map[string]string{"Authorization": "Bearer " + token}

	resp := f.do(t, http.MethodGet, "/mobile/v1/runs?scope=global&conversationId=conv-1", auth, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_request") ||
		!strings.Contains(string(body), "scope=global") ||
		!strings.Contains(string(body), "conversationId") {
		t.Fatalf("global+conversation status=%d body=%s", resp.StatusCode, body)
	}
	if f.runs.pollHits != 0 {
		t.Fatalf("invalid runs poll reached client: hits=%d", f.runs.pollHits)
	}

	resp = f.do(t, http.MethodGet, "/mobile/v1/runs?scope=global", auth, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"selected"`) {
		t.Fatalf("global runs status=%d body=%s", resp.StatusCode, body)
	}
	if f.runs.pollReq.Scope != "global" || f.runs.pollReq.ConversationID != "" {
		t.Fatalf("global poll request=%+v", f.runs.pollReq)
	}
}
