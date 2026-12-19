package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
)

func defaultControlAgyConfig() agent.AgySessionConfig {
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
			{Value: "low", Name: "Low"},
			{Value: "medium", Name: "Medium"},
			{Value: "high", Name: "High"},
			{Value: "xhigh", Name: "Extra High"},
		},
		ModeChoices: []agent.AgyConfigChoice{
			{Value: "default", Name: "Default"},
			{Value: "accept-edits", Name: "Accept Edits"},
			{Value: "auto", Name: "Auto"},
			{Value: "plan", Name: "Plan"},
		},
	}
}

func cloneControlAgyConfig(config agent.AgySessionConfig) agent.AgySessionConfig {
	config.ModelOptions = append([]string(nil), config.ModelOptions...)
	config.EffortOptions = append([]string(nil), config.EffortOptions...)
	config.ModeOptions = append([]string(nil), config.ModeOptions...)
	config.ModelChoices = append([]agent.AgyConfigChoice(nil), config.ModelChoices...)
	config.EffortChoices = append([]agent.AgyConfigChoice(nil), config.EffortChoices...)
	config.ModeChoices = append([]agent.AgyConfigChoice(nil), config.ModeChoices...)
	return config
}

type controlAgyTestAgent struct {
	mu sync.Mutex

	sessions          []agent.ACPSessionEntry
	listErr           error
	listHook          func()
	current           map[string]string
	loaded            map[string]bool
	configs           map[string]agent.AgySessionConfig
	history           agent.AgyLoadedHistory
	historyHook       func()
	models            []agent.AgyModel
	defaults          agent.AgyModelStatus
	chatFn            func(ctx context.Context, conversationID string, message string, onProgress func(agent.ProgressEvent)) (string, error)
	chatCalls         []string
	useCalls          []controlAgyUseCall
	newCalls          []controlAgyNewCall
	setConfigs        []agent.AgySessionConfigUpdate
	setConfigErr      error
	newSessionCounter int
	stopCalls         int
	refreshCalls      int
	refreshHook       func()
	refreshErr        error
}

type controlAgyUseCall struct {
	conversationID string
	sessionID      string
}

type controlAgyNewCall struct {
	conversationID string
	localCwd       string
}

func newControlAgyTestAgent() *controlAgyTestAgent {
	return &controlAgyTestAgent{
		current: make(map[string]string),
		loaded:  make(map[string]bool),
		configs: make(map[string]agent.AgySessionConfig),
	}
}

func (a *controlAgyTestAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	return a.ChatWithProgressEvents(ctx, conversationID, message, nil)
}

func (a *controlAgyTestAgent) ChatWithProgressEvents(
	ctx context.Context,
	conversationID string,
	message string,
	onProgress func(agent.ProgressEvent),
) (string, error) {
	a.mu.Lock()
	a.chatCalls = append(a.chatCalls, conversationID+"\x00"+message)
	fn := a.chatFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, conversationID, message, onProgress)
	}
	return "agy reply", nil
}

func (a *controlAgyTestAgent) ResetSession(context.Context, string) (string, error) {
	return "", nil
}

func (a *controlAgyTestAgent) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "agy", Type: "acp", Model: "gemini-4-neon", Command: "agy"}
}

func (a *controlAgyTestAgent) SetCwd(string) {}

func (a *controlAgyTestAgent) Stop() {
	a.mu.Lock()
	a.stopCalls++
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) IsAgyACP() bool { return true }

func (a *controlAgyTestAgent) ListAgySessions(context.Context) ([]agent.ACPSessionEntry, error) {
	a.mu.Lock()
	hook := a.listHook
	err := a.listErr
	sessions := append([]agent.ACPSessionEntry(nil), a.sessions...)
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (a *controlAgyTestAgent) UseAgySession(_ context.Context, conversationID string, sessionID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.useCalls = append(a.useCalls, controlAgyUseCall{conversationID: conversationID, sessionID: sessionID})
	a.current[conversationID] = sessionID
	a.loaded[sessionID] = true
	if _, exists := a.configs[conversationID]; !exists {
		a.configs[conversationID] = defaultControlAgyConfig()
	}
	return nil
}

func (a *controlAgyTestAgent) IsAgySessionLoadedInRuntime(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loaded[strings.TrimSpace(sessionID)]
}

func (a *controlAgyTestAgent) RefreshAgySession(_ context.Context, conversationID string, sessionID string) error {
	a.mu.Lock()
	a.refreshCalls++
	hook := a.refreshHook
	err := a.refreshErr
	if err == nil {
		a.loaded = map[string]bool{sessionID: true}
		a.current[conversationID] = sessionID
		if _, exists := a.configs[conversationID]; !exists {
			a.configs[conversationID] = defaultControlAgyConfig()
		}
	}
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (a *controlAgyTestAgent) UseAgySessionWithRecentMessages(
	ctx context.Context,
	conversationID string,
	sessionID string,
) (agent.AgyLoadedHistory, error) {
	a.mu.Lock()
	hook := a.historyHook
	history := a.history
	a.mu.Unlock()
	if err := a.UseAgySession(ctx, conversationID, sessionID); err != nil {
		return agent.AgyLoadedHistory{}, err
	}
	if hook != nil {
		hook()
	}
	history.Messages = append([]agent.AgyLoadedMessage(nil), history.Messages...)
	return history, nil
}

func (a *controlAgyTestAgent) CurrentAgySession(conversationID string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessionID := a.current[conversationID]
	return sessionID, sessionID != ""
}

func (a *controlAgyTestAgent) ClearAgySession(conversationID string) {
	a.mu.Lock()
	delete(a.current, conversationID)
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) NewAgySession(_ context.Context, conversationID string, localCwd string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.newSessionCounter++
	sessionID := fmt.Sprintf("session-new-%d", a.newSessionCounter)
	a.newCalls = append(a.newCalls, controlAgyNewCall{conversationID: conversationID, localCwd: localCwd})
	a.sessions = append(a.sessions, agent.ACPSessionEntry{
		ID: sessionID, ProtocolCwd: localCwd, LocalCwd: localCwd, Title: "新会话",
	})
	a.current[conversationID] = sessionID
	a.loaded[sessionID] = true
	a.configs[conversationID] = defaultControlAgyConfig()
	return sessionID, nil
}

func (a *controlAgyTestAgent) RestoreAgySessionBinding(conversationID string, sessionID string, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current[conversationID] = sessionID
	a.loaded[sessionID] = true
	if _, exists := a.configs[conversationID]; !exists {
		a.configs[conversationID] = defaultControlAgyConfig()
	}
	return nil
}

func (a *controlAgyTestAgent) AgyModelStatus() agent.AgyModelStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.defaults
}

func (a *controlAgyTestAgent) SetAgyModel(model string, effort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.TrimSpace(model) != "" {
		a.defaults.Model = strings.TrimSpace(model)
	}
	if strings.TrimSpace(effort) != "" {
		a.defaults.Effort = strings.TrimSpace(effort)
	}
}

func (a *controlAgyTestAgent) ResetAgyModel() {
	a.mu.Lock()
	a.defaults = agent.AgyModelStatus{}
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) ListAgyModels(context.Context) ([]agent.AgyModel, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.AgyModel(nil), a.models...), nil
}

func (a *controlAgyTestAgent) AgySessionConfig(conversationID string) (agent.AgySessionConfig, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	config, ok := a.configs[conversationID]
	if !ok {
		return agent.AgySessionConfig{}, false
	}
	return cloneControlAgyConfig(config), true
}

func (a *controlAgyTestAgent) SetAgySessionConfig(_ context.Context, update agent.AgySessionConfigUpdate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setConfigErr != nil {
		return a.setConfigErr
	}
	config, ok := a.configs[update.ConversationID]
	if !ok {
		return agent.ErrAgentSessionNotBound
	}
	if model := strings.TrimSpace(update.Model); model != "" {
		if !stringListContains(config.ModelOptions, model) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "model", Value: model, Available: append([]string(nil), config.ModelOptions...),
			}
		}
		config.Model = model
	}
	if effort := strings.TrimSpace(update.Effort); effort != "" {
		if !stringListContains(config.EffortOptions, effort) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "thought_level", Value: effort, Available: append([]string(nil), config.EffortOptions...),
			}
		}
		config.Effort = effort
	}
	if mode := strings.TrimSpace(update.Mode); mode != "" {
		if !stringListContains(config.ModeOptions, mode) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "mode", Value: mode, Available: append([]string(nil), config.ModeOptions...),
			}
		}
		config.Mode = mode
	}
	a.configs[update.ConversationID] = config
	a.setConfigs = append(a.setConfigs, update)
	return nil
}

func (a *controlAgyTestAgent) setListErr(err error) {
	a.mu.Lock()
	a.listErr = err
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) setChatFn(fn func(context.Context, string, string, func(agent.ProgressEvent)) (string, error)) {
	a.mu.Lock()
	a.chatFn = fn
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) setHistory(history agent.AgyLoadedHistory) {
	a.mu.Lock()
	a.history = history
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) setHistoryHook(hook func()) {
	a.mu.Lock()
	a.historyHook = hook
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) setRefreshHook(hook func()) {
	a.mu.Lock()
	a.refreshHook = hook
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) setRefreshErr(err error) {
	a.mu.Lock()
	a.refreshErr = err
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) useCallsSnapshot() []controlAgyUseCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]controlAgyUseCall(nil), a.useCalls...)
}

func (a *controlAgyTestAgent) refreshCallsSnapshot() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refreshCalls
}

func (a *controlAgyTestAgent) chatCallsSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.chatCalls...)
}

func (a *controlAgyTestAgent) stopCallsSnapshot() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopCalls
}

func (a *controlAgyTestAgent) newCallsSnapshot() []controlAgyNewCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]controlAgyNewCall(nil), a.newCalls...)
}

func (a *controlAgyTestAgent) setConfigsSnapshot() []agent.AgySessionConfigUpdate {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.AgySessionConfigUpdate(nil), a.setConfigs...)
}

func (a *controlAgyTestAgent) setSetConfigErr(err error) {
	a.mu.Lock()
	a.setConfigErr = err
	a.mu.Unlock()
}

func (a *controlAgyTestAgent) currentSnapshot(conversationID string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessionID := a.current[conversationID]
	return sessionID, sessionID != ""
}

type controlAgyTestFixture struct {
	h          *Handler
	facade     *ControlFacade
	ag         *controlAgyTestAgent
	workspace  string
	stateFile  string
	appDataDir string
}

func newControlAgyTestFixture(t *testing.T, workspace string, sessions []agent.ACPSessionEntry) *controlAgyTestFixture {
	t.Helper()
	if workspace == "" {
		workspace = t.TempDir()
	}
	appDataDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_CLI_APP_DATA_DIR", appDataDir)
	ag := newControlAgyTestAgent()
	ag.sessions = append([]agent.ACPSessionEntry(nil), sessions...)
	h := NewHandlerWithErrorFactory(func(_ context.Context, name string) (agent.Agent, error) {
		if strings.EqualFold(name, "agy") {
			return ag, nil
		}
		return nil, fmt.Errorf("unexpected agent %s", name)
	}, nil)
	h.SetAgentMetas([]AgentMeta{{Name: "agy", Type: "acp", Command: "agy"}})
	h.SetAgentWorkDirs(map[string]string{"agy": workspace})
	h.SetDefaultAgentName("agy")
	stateFile := filepath.Join(t.TempDir(), "agy-sessions.json")
	if err := h.SetAgySessionFile(stateFile); err != nil {
		t.Fatal(err)
	}
	if err := h.SetAgentSessionFile(filepath.Join(t.TempDir(), "agent-sessions.json")); err != nil {
		t.Fatal(err)
	}
	if err := h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatal(err)
	}
	facade := h.ControlFacade()
	t.Cleanup(facade.Close)
	return &controlAgyTestFixture{
		h: h, facade: facade, ag: ag, workspace: workspace, stateFile: stateFile, appDataDir: appDataDir,
	}
}

func waitAgyEvent(t *testing.T, events <-chan SessionEvent, want string, timeout time.Duration) SessionEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case event := <-events:
			if event.Type == want {
				return event
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %s", want)
		}
	}
}

func agyTranscriptLine(t *testing.T, payload map[string]any) string {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func agyTranscriptPath(t *testing.T, fixture *controlAgyTestFixture, sessionID string) string {
	t.Helper()
	path, err := antigravity.TranscriptPath(fixture.appDataDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func writeAgyTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replaceAgyTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	replacement := path + ".replacement"
	writeAgyTranscript(t, replacement, lines...)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
}

func appendAgyTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Join(lines, "")); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestControlAgyInboxMergesStateAndDegrades(t *testing.T) {
	workspace := t.TempDir()
	hiddenSessionWorkspace := t.TempDir()
	hiddenWorkspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
		{ID: "session-hidden", LocalCwd: hiddenSessionWorkspace, ProtocolCwd: hiddenSessionWorkspace},
		{ID: "session-hidden-ws", LocalCwd: hiddenWorkspace, ProtocolCwd: hiddenWorkspace},
	})
	if _, err := fixture.h.ensureWorkspaceRegistry().HideSession("agy", "session-hidden"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.h.ensureWorkspaceRegistry().Remove("agy", hiddenWorkspace); err != nil {
		t.Fatal(err)
	}

	inbox := fixture.facade.ListInbox(context.Background())
	health := inbox.Sources[ControlKindAgy]
	if !health.Available || health.Status != "ok" {
		t.Fatalf("agy health=%#v", health)
	}
	agyItems := 0
	for _, item := range inbox.Items {
		if item.Kind != ControlKindAgy {
			continue
		}
		agyItems++
		if item.ID != "session-1" || item.Workspace != workspace || item.Title != "日报" {
			t.Fatalf("agy item=%#v", item)
		}
	}
	if agyItems != 1 {
		t.Fatalf("agy inbox items=%d, want 1 after filtering hidden", agyItems)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setChatFn(func(context.Context, string, string, func(agent.ProgressEvent)) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return "done", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "hello", "inbox-send"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("agy turn did not start")
	}
	inbox = fixture.facade.ListInbox(context.Background())
	state := ""
	for _, item := range inbox.Items {
		if item.Kind == ControlKindAgy && item.ID == "session-1" {
			state = item.State
		}
	}
	if state != ControlStateRunning {
		t.Fatalf("running agy inbox state=%q, want running", state)
	}
	close(release)
	waitControlUntil(t, 2*time.Second, func() bool {
		return fixture.facade.ListInbox(context.Background()).Sources[ControlKindAgy].Available
	})

	fixture.ag.setListErr(errors.New("agy down"))
	inbox = fixture.facade.ListInbox(context.Background())
	health = inbox.Sources[ControlKindAgy]
	if health.Available || health.ErrorCode != "agy_unavailable" ||
		health.Status != ControlStateUnavailable {
		t.Fatalf("degraded agy health=%#v", health)
	}
	if _, ok := inbox.Sources[ControlKindCodex]; !ok {
		t.Fatal("codex source health missing while agy unavailable")
	}
}

func collectAgyEventsUntil(t *testing.T, events <-chan SessionEvent, want string, timeout time.Duration) []SessionEvent {
	t.Helper()
	collected := make([]SessionEvent, 0, 8)
	deadline := time.After(timeout)
	for {
		select {
		case event := <-events:
			collected = append(collected, event)
			if event.Type == want {
				return collected
			}
		case <-deadline:
			types := make([]string, 0, len(collected))
			for _, event := range collected {
				types = append(types, event.Type)
			}
			t.Fatalf("timed out waiting %s, collected=%v", want, types)
		}
	}
}

func TestControlAgyReadOnlyOpenUsesTranscriptWithoutSessionLoad(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
		{ID: "session-hidden", LocalCwd: workspace, ProtocolCwd: workspace},
		{ID: "session-running", LocalCwd: workspace, ProtocolCwd: workspace, Title: "运行中"},
	})
	if _, err := fixture.h.ensureWorkspaceRegistry().HideSession("agy", "session-hidden"); err != nil {
		t.Fatal(err)
	}
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{
			"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "历史问题",
		}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "历史回答"}),
	)

	snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatalf("SessionSnapshot error: %v", err)
	}
	if snapshot.Kind != ControlKindAgy || snapshot.ID != "session-1" ||
		snapshot.Title != "日报" || snapshot.Workspace != workspace {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	if snapshot.LatestReply != "历史回答" || len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Role != "user" || snapshot.Messages[0].Text != "历史问题" ||
		snapshot.Messages[1].Role != "assistant" || snapshot.Messages[1].Text != "历史回答" {
		t.Fatalf("snapshot messages=%+v latest=%q", snapshot.Messages, snapshot.LatestReply)
	}
	for _, message := range snapshot.Messages {
		if !strings.HasPrefix(message.ID, "agy-transcript:") {
			t.Fatalf("transcript message id=%q", message.ID)
		}
	}
	if snapshot.Capabilities != FullMobileCapabilities() || !snapshot.Respondable ||
		snapshot.State != ControlStateIdle || snapshot.ActiveTurnID != "" {
		t.Fatalf("idle snapshot=%+v", snapshot)
	}
	if uses := fixture.ag.useCallsSnapshot(); len(uses) != 0 {
		t.Fatalf("read model called UseAgySession: %#v", uses)
	}
	if fixture.ag.refreshCallsSnapshot() != 0 {
		t.Fatal("read model triggered ACP refresh")
	}
	if calls := fixture.ag.newCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("read model created sessions: %#v", calls)
	}
	if _, ok := fixture.ag.currentSnapshot(mobileAgyRouteID("session-1")); ok {
		t.Fatal("read model bound mobile route to ACP")
	}
	if _, err := os.Stat(fixture.stateFile); !os.IsNotExist(err) {
		t.Fatalf("read model wrote agy-sessions.json: %v", err)
	}

	runningPath := agyTranscriptPath(t, fixture, "session-running")
	writeAgyTranscript(t, runningPath, agyTranscriptLine(t, map[string]any{
		"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "运行中问题",
	}))
	running, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-running")
	if err != nil {
		t.Fatalf("running SessionSnapshot error: %v", err)
	}
	if running.State != ControlStateRunning || running.ActiveTurnID != "" ||
		running.Capabilities != (Capabilities{}) || running.Respondable {
		t.Fatalf("external running snapshot=%+v", running)
	}
	if _, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-hidden"); !errors.Is(err, ErrControlSessionNotFound) {
		t.Fatalf("hidden session err=%v, want not found", err)
	}

	subscribed, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatalf("SubscribeSession error: %v", err)
	}
	defer unsubscribe()
	if len(subscribed.Messages) != 2 || subscribed.LatestReply != "历史回答" {
		t.Fatalf("subscribed snapshot=%+v", subscribed)
	}
	select {
	case <-events:
		t.Fatal("read-only subscribe must not push transcript events")
	default:
	}
	if uses := fixture.ag.useCallsSnapshot(); len(uses) != 0 {
		t.Fatalf("subscribe called UseAgySession: %#v", uses)
	}
}

func TestControlAgyExternalTranscriptStreamsEventsAndSettles(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "旧问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "旧回答"}),
	)
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{
			"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "外部运行",
		}),
		agyTranscriptLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "处理中",
			"tool_calls": []any{
				map[string]any{"name": "update_focus", "args": map[string]any{"focus": "检查仓库"}},
			},
		}),
		agyTranscriptLine(t, map[string]any{
			"type": "GENERIC", "status": "RUNNING",
			"content": "Tool is running as a background task with task id: task-a",
		}),
	)
	first := collectAgyEventsUntil(t, events, "turn.progress", 3*time.Second)
	var started map[string]any
	var progress map[string]any
	for _, event := range first {
		if event.Type == "turn.started" {
			started, _ = event.Data.(map[string]any)
		}
		if event.Type == "turn.progress" && progress == nil {
			progress, _ = event.Data.(map[string]any)
		}
	}
	if started == nil || started["text"] != "外部运行" {
		t.Fatalf("started event=%#v, all=%v", started, first)
	}
	if progress == nil || strings.TrimSpace(fmt.Sprint(progress["text"])) == "" {
		t.Fatalf("progress event=%#v", progress)
	}
	running, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if running.State != ControlStateRunning || running.ActiveTurnID != "" ||
		running.Capabilities != (Capabilities{}) || running.Respondable {
		t.Fatalf("external running snapshot=%+v", running)
	}

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{
			"type":    "SYSTEM_MESSAGE",
			"content": "Task id \"task-a\" finished with result: ok\n[Message] sender=task-a",
		}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部完成"}),
	)
	rest := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	replyIndex, terminalIndex := -1, -1
	var terminal map[string]any
	for index, event := range rest {
		switch event.Type {
		case "turn.reply":
			if replyIndex < 0 {
				replyIndex = index
			}
		case "turn.terminal":
			terminalIndex = index
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if replyIndex < 0 || terminalIndex < replyIndex {
		t.Fatalf("events=%v, want reply before terminal", rest)
	}
	if terminal == nil || terminal["state"] != ControlStateIdle ||
		terminal["reply"] != "外部完成" || terminal["cancelled"] != false {
		t.Fatalf("terminal=%#v", terminal)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if final.State != ControlStateIdle || final.ActiveTurnID != "" ||
		final.Capabilities != FullMobileCapabilities() || !final.Respondable ||
		final.LatestReply != "外部完成" || len(final.Messages) != 4 ||
		final.Messages[2].Text != "外部运行" || final.Messages[3].Text != "外部完成" {
		t.Fatalf("final snapshot=%+v", final)
	}
	if uses := fixture.ag.useCallsSnapshot(); len(uses) != 0 {
		t.Fatalf("external streaming called UseAgySession: %#v", uses)
	}
}

func TestControlAgyTranscriptRotationAndTruncationRebuildBaseline(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "旧问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "旧回答"}),
	)
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	rotatedQuestion := "轮换问题" + strings.Repeat("长", 200)
	rotatedAnswer := "轮换回答" + strings.Repeat("答", 200)
	replaceAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": rotatedQuestion}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": rotatedAnswer}),
	)
	rotatedEvents := collectAgyEventsUntil(t, events, "sync.degraded", 3*time.Second)
	var rotatedSnapshot *SessionSnapshot
	sawDegraded := false
	for _, event := range rotatedEvents {
		if event.Type == "snapshot" {
			if data, ok := event.Data.(SessionSnapshot); ok {
				rotatedSnapshot = &data
			}
		}
		if event.Type == "sync.degraded" {
			if data, ok := event.Data.(map[string]any); ok && data["code"] == "transcript_reset" {
				sawDegraded = true
			}
		}
	}
	if !sawDegraded || rotatedSnapshot == nil || len(rotatedSnapshot.Messages) != 2 ||
		rotatedSnapshot.Messages[0].Text != rotatedQuestion ||
		rotatedSnapshot.Messages[1].Text != rotatedAnswer {
		t.Fatalf("rotation snapshot=%+v events=%v", rotatedSnapshot, rotatedEvents)
	}

	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "截断问"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "截断答"}),
	)
	truncatedEvents := collectAgyEventsUntil(t, events, "sync.degraded", 3*time.Second)
	var truncatedSnapshot *SessionSnapshot
	for _, event := range truncatedEvents {
		if event.Type == "snapshot" {
			if data, ok := event.Data.(SessionSnapshot); ok {
				truncatedSnapshot = &data
			}
		}
	}
	if truncatedSnapshot == nil || len(truncatedSnapshot.Messages) != 2 ||
		truncatedSnapshot.Messages[0].Text != "截断问" ||
		truncatedSnapshot.Messages[1].Text != "截断答" {
		t.Fatalf("truncation snapshot=%+v", truncatedSnapshot)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Messages) != 2 || final.Messages[0].Text != "截断问" ||
		final.Messages[1].Text != "截断答" || final.LatestReply != "截断答" {
		t.Fatalf("final snapshot=%+v", final)
	}
}

func TestControlAgyMobileTurnTranscriptDoubleWriteDedupes(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setChatFn(func(ctx context.Context, _ string, _ string, onProgress func(agent.ProgressEvent)) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		if onProgress != nil {
			onProgress(agent.ProgressEvent{Kind: agent.ProgressKindStatus, Text: "手机进度"})
		}
		<-release
		return "手机答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机问题", "mobile-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("mobile turn did not start")
	}
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "手机问题"}),
		agyTranscriptLine(t, map[string]any{
			"type": "PLANNER_RESPONSE", "content": "手机处理中",
			"tool_calls": []any{
				map[string]any{"name": "update_focus", "args": map[string]any{"focus": "处理"}},
			},
		}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "手机答复"}),
	)
	time.Sleep(450 * time.Millisecond)
	active, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if active.State != ControlStateRunning || active.ActiveTurnID == "" ||
		len(active.Messages) != 1 || active.Messages[0].Text != "手机问题" {
		t.Fatalf("active snapshot overwritten by transcript=%+v", active)
	}
	close(release)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	counts := map[string]int{}
	var terminal map[string]any
	for _, event := range collected {
		counts[event.Type]++
		if event.Type == "turn.terminal" {
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if counts["turn.started"] != 1 || counts["turn.reply"] != 1 || counts["turn.terminal"] != 1 {
		t.Fatalf("event counts=%v events=%v", counts, collected)
	}
	if terminal == nil || terminal["reply"] != "手机答复" || terminal["state"] != ControlStateIdle ||
		terminal["cancelled"] != false {
		t.Fatalf("terminal=%#v", terminal)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Messages) != 2 ||
		final.Messages[0].Role != "user" || final.Messages[0].Text != "手机问题" ||
		final.Messages[1].Role != "assistant" || final.Messages[1].Text != "手机答复" ||
		final.LatestReply != "手机答复" || final.ActiveTurnID != "" ||
		final.Capabilities != FullMobileCapabilities() {
		t.Fatalf("final snapshot=%+v", final)
	}
	for _, message := range final.Messages {
		if !strings.HasPrefix(message.ID, "agy-transcript:") {
			t.Fatalf("reconciled message id=%q", message.ID)
		}
	}
	if uses := fixture.ag.useCallsSnapshot(); len(uses) != 1 || fixture.ag.refreshCallsSnapshot() != 0 {
		t.Fatalf("uses=%#v refresh=%d", uses, fixture.ag.refreshCallsSnapshot())
	}
}

func TestControlAgyWriteBarrierBusyUseRefreshAndFailClosed(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "初始问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "初始回答"}),
	)
	if _, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1"); err != nil {
		t.Fatal(err)
	}
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部运行中"}),
	)
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateRunning
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "忙时发送", "busy-1"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("external running send err=%v, want busy", err)
	}
	if _, err := fixture.facade.GetAgySessionConfig(context.Background(), "session-1"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("external running get config err=%v, want busy", err)
	}
	if _, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{Mode: "plan"}); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("external running update config err=%v, want busy", err)
	}
	if err := fixture.facade.InterruptAgy(context.Background(), "session-1", ""); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("external running interrupt err=%v, want busy", err)
	}
	if len(fixture.ag.useCallsSnapshot()) != 0 || fixture.ag.refreshCallsSnapshot() != 0 ||
		len(fixture.ag.chatCallsSnapshot()) != 0 {
		t.Fatalf("busy checks touched ACP: uses=%d refresh=%d chats=%d",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot(), len(fixture.ag.chatCallsSnapshot()))
	}

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部完成"}),
	)
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "外部完成"
	})
	fixture.ag.setChatFn(func(_ context.Context, _ string, message string, _ func(agent.ProgressEvent)) (string, error) {
		switch message {
		case "手机1":
			return "答复1", nil
		case "手机2":
			return "答复2", nil
		default:
			return "答复-" + message, nil
		}
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机1", "mobile-1"); err != nil {
		t.Fatalf("first takeover send err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "答复1"
	})
	if len(fixture.ag.useCallsSnapshot()) != 1 || fixture.ag.refreshCallsSnapshot() != 0 ||
		fixture.ag.stopCallsSnapshot() != 0 {
		t.Fatalf("first takeover uses=%d refresh=%d stop=%d",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot(), fixture.ag.stopCallsSnapshot())
	}

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部推进"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部推进答复"}),
	)
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机2", "mobile-2"); err != nil {
		t.Fatalf("refresh send err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "答复2"
	})
	if len(fixture.ag.useCallsSnapshot()) != 1 || fixture.ag.refreshCallsSnapshot() != 1 {
		t.Fatalf("refresh takeover uses=%d refresh=%d",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot())
	}

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部3"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部3答复"}),
	)
	fixture.ag.setRefreshHook(func() {
		appendAgyTranscript(t, path,
			agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "刷新期间外部"}),
			agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "刷新期间答复"}),
		)
	})
	defer fixture.ag.setRefreshHook(nil)
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机3", "mobile-3"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("refresh race send err=%v, want ErrConversationBusy", err)
	}
	if fixture.ag.refreshCallsSnapshot() != 2 {
		t.Fatalf("refresh calls=%d, want 2", fixture.ag.refreshCallsSnapshot())
	}
	for _, call := range fixture.ag.chatCallsSnapshot() {
		if strings.HasSuffix(call, "\x00手机3") {
			t.Fatalf("refresh race must not send prompt: %v", fixture.ag.chatCallsSnapshot())
		}
	}
	fixture.ag.setRefreshHook(nil)
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机4", "mobile-4"); err != nil {
		t.Fatalf("retry after refresh race err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "答复-手机4"
	})
	if fixture.ag.refreshCallsSnapshot() != 3 || len(fixture.ag.useCallsSnapshot()) != 1 {
		t.Fatalf("retry after refresh race uses=%d refresh=%d, want refresh retriggered",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot())
	}
}

func TestControlAgyDelayedTranscriptFlushDedupesAndAlignsIDs(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		return "延迟答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "延迟问题", "delayed-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	collectAgyEventsUntil(t, events, "turn.terminal", 2*time.Second)

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "延迟问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "延迟答复"}),
	)
	waitControlUntil(t, 3*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		if err != nil || len(snapshot.Messages) != 2 || snapshot.LatestReply != "延迟答复" {
			return false
		}
		return strings.HasPrefix(snapshot.Messages[0].ID, "agy-transcript:") &&
			strings.HasPrefix(snapshot.Messages[1].ID, "agy-transcript:")
	})
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Messages) != 2 || final.Messages[0].Text != "延迟问题" ||
		final.Messages[1].Text != "延迟答复" || final.LatestReply != "延迟答复" {
		t.Fatalf("delayed transcript snapshot=%+v", final)
	}
	select {
	case event := <-events:
		t.Fatalf("delayed flush replayed event %+v", event)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestControlAgyDelayedTranscriptSurvivesEmptyPoll(t *testing.T) {
	oldNow := agyNow
	base := time.Now()
	agyNow = func() time.Time { return base }
	defer func() { agyNow = oldNow }()
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		return "延迟答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "延迟问题", "empty-poll-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	collectAgyEventsUntil(t, events, "turn.terminal", 2*time.Second)

	session := fixture.facade.session(controlSessionKey{Kind: ControlKindAgy, ID: "session-1"})
	if err := fixture.facade.syncAgyTranscript(session); err != nil {
		t.Fatalf("empty poll sync error: %v", err)
	}
	session.mu.Lock()
	pendingAfterEmptyPoll := session.agyOwnTranscriptPending
	externalRunning := session.agyExternalRunning
	session.mu.Unlock()
	if !pendingAfterEmptyPoll || externalRunning {
		t.Fatalf("empty poll pending=%v externalRunning=%v, want pending kept and idle",
			pendingAfterEmptyPoll, externalRunning)
	}

	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "延迟问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "延迟答复"}),
	)
	if err := fixture.facade.syncAgyTranscript(session); err != nil {
		t.Fatalf("delayed transcript sync error: %v", err)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Messages) != 2 || final.LatestReply != "延迟答复" ||
		!strings.HasPrefix(final.Messages[0].ID, "agy-transcript:") ||
		!strings.HasPrefix(final.Messages[1].ID, "agy-transcript:") {
		t.Fatalf("delayed flush after empty poll snapshot=%+v", final)
	}
	session.mu.Lock()
	cursorOffset := session.agyCursorOffset
	frontierOffset := session.agyACPFrontierOffset
	pendingAfterFlush := session.agyOwnTranscriptPending
	session.mu.Unlock()
	if cursorOffset <= 0 || frontierOffset != cursorOffset || pendingAfterFlush {
		t.Fatalf("delayed flush cursor=%d frontier=%d pending=%v, want frontier advanced",
			cursorOffset, frontierOffset, pendingAfterFlush)
	}
	select {
	case event := <-events:
		t.Fatalf("delayed flush after empty poll replayed event %+v", event)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestControlAgyExternalErrorSettlesAndAllowsWrites(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部出错"}),
		agyTranscriptLine(t, map[string]any{"type": "ERROR_MESSAGE", "error": "backend exploded"}),
	)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	var terminal map[string]any
	for _, event := range collected {
		if event.Type == "turn.terminal" {
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if terminal == nil || terminal["state"] != ControlStateFailed ||
		!strings.Contains(fmt.Sprint(terminal["error"]), "backend exploded") {
		t.Fatalf("error terminal=%#v events=%v", terminal, collected)
	}
	failed, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != ControlStateFailed || failed.Capabilities != FullMobileCapabilities() ||
		!failed.Respondable || failed.ActiveTurnID != "" {
		t.Fatalf("failed snapshot=%+v", failed)
	}
	fixture.ag.setChatFn(func(_ context.Context, _ string, message string, _ func(agent.ProgressEvent)) (string, error) {
		return "恢复-" + message, nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "恢复", "recover-1"); err != nil {
		t.Fatalf("send after external error err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "恢复-恢复"
	})
}

func TestControlAgyRefreshFailureClearsBoundAndRetries(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "初始问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "初始回答"}),
	)
	fixture.ag.setChatFn(func(_ context.Context, _ string, message string, _ func(agent.ProgressEvent)) (string, error) {
		return "答复-" + message, nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机1", "mobile-1"); err != nil {
		t.Fatalf("first send err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "答复-手机1"
	})
	session := fixture.facade.session(controlSessionKey{Kind: ControlKindAgy, ID: "session-1"})
	session.mu.Lock()
	frontierFileID := session.agyACPFrontierFileID
	frontierOffset := session.agyACPFrontierOffset
	session.mu.Unlock()
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部推进"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部推进答复"}),
	)
	fixture.ag.setRefreshErr(errors.New("refresh failed"))
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机2", "mobile-2"); !errors.Is(err, ErrControlAgyUnavailable) {
		t.Fatalf("refresh failure send err=%v, want unavailable", err)
	}
	if fixture.ag.refreshCallsSnapshot() != 1 {
		t.Fatalf("refresh calls=%d, want 1", fixture.ag.refreshCallsSnapshot())
	}
	session.mu.Lock()
	boundAfterFailure := session.agyACPBound
	frontierFileIDAfterFailure := session.agyACPFrontierFileID
	frontierOffsetAfterFailure := session.agyACPFrontierOffset
	cursorOffset := session.agyCursorOffset
	session.mu.Unlock()
	if boundAfterFailure || frontierFileIDAfterFailure != frontierFileID ||
		frontierOffsetAfterFailure != frontierOffset || cursorOffset <= frontierOffset {
		t.Fatalf("refresh failure bound=%v frontier=(%q,%d)->(%q,%d) cursor=%d, want unbound frontier preserved",
			boundAfterFailure, frontierFileID, frontierOffset,
			frontierFileIDAfterFailure, frontierOffsetAfterFailure, cursorOffset)
	}
	fixture.ag.setRefreshErr(nil)
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机3", "mobile-3"); err != nil {
		t.Fatalf("retry send err=%v", err)
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
		return err == nil && snapshot.State == ControlStateIdle && snapshot.LatestReply == "答复-手机3"
	})
	if fixture.ag.refreshCallsSnapshot() != 2 || len(fixture.ag.useCallsSnapshot()) != 1 {
		t.Fatalf("retry uses=%d refresh=%d, want refresh retry",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot())
	}
}

func TestControlAgyDelayedTranscriptTimeoutReleasesSameTextExternal(t *testing.T) {
	oldNow := agyNow
	base := time.Now()
	agyNow = func() time.Time { return base }
	defer func() { agyNow = oldNow }()
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		return "手机答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "继续", "timeout-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	collectAgyEventsUntil(t, events, "turn.terminal", 2*time.Second)
	agyNow = func() time.Time { return base.Add(6 * time.Second) }
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "继续"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部答复"}),
	)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	var started, reply, terminal map[string]any
	for _, event := range collected {
		switch event.Type {
		case "turn.started":
			started, _ = event.Data.(map[string]any)
		case "turn.reply":
			reply, _ = event.Data.(map[string]any)
		case "turn.terminal":
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if started == nil || started["text"] != "继续" ||
		reply == nil || reply["text"] != "外部答复" ||
		terminal == nil || terminal["state"] != ControlStateIdle || terminal["reply"] != "外部答复" {
		t.Fatalf("external after deadline started=%#v reply=%#v terminal=%#v", started, reply, terminal)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if final.LatestReply != "外部答复" || len(final.Messages) != 4 ||
		final.Messages[2].Role != "user" || final.Messages[2].Text != "继续" ||
		final.Messages[3].Text != "外部答复" {
		t.Fatalf("external after deadline snapshot=%+v", final)
	}
}

func TestControlAgyDelayedTranscriptMismatchedReplyPreservesExternal(t *testing.T) {
	oldNow := agyNow
	base := time.Now()
	agyNow = func() time.Time { return base }
	defer func() { agyNow = oldNow }()
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		return "手机答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "继续", "mismatch-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	collectAgyEventsUntil(t, events, "turn.terminal", 2*time.Second)
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "继续"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部答复"}),
	)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	var reply, terminal map[string]any
	for _, event := range collected {
		switch event.Type {
		case "turn.reply":
			reply, _ = event.Data.(map[string]any)
		case "turn.terminal":
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if reply == nil || reply["text"] != "外部答复" ||
		terminal == nil || terminal["reply"] != "外部答复" || terminal["state"] != ControlStateIdle {
		t.Fatalf("mismatched reply=%#v terminal=%#v events=%v", reply, terminal, collected)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if final.LatestReply != "外部答复" {
		t.Fatalf("mismatched external snapshot=%+v", final)
	}
	found := false
	for _, message := range final.Messages {
		if message.Role == "assistant" && message.Text == "外部答复" {
			found = true
		}
	}
	if !found {
		t.Fatalf("external mismatched reply was dropped: %+v", final.Messages)
	}
}

func TestControlAgyDelayedTranscriptNewInputReleasesPending(t *testing.T) {
	oldNow := agyNow
	base := time.Now()
	agyNow = func() time.Time { return base }
	defer func() { agyNow = oldNow }()
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		return "手机答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "继续", "newinput-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	collectAgyEventsUntil(t, events, "turn.terminal", 2*time.Second)
	appendAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "继续"}),
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "外部新问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "外部新答复"}),
	)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	var started map[string]any
	for _, event := range collected {
		if event.Type == "turn.started" {
			started, _ = event.Data.(map[string]any)
		}
	}
	if started == nil || started["text"] != "外部新问题" {
		t.Fatalf("new external input was suppressed: started=%#v events=%v", started, collected)
	}
	final, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if final.LatestReply != "外部新答复" || len(final.Messages) != 4 ||
		final.Messages[2].Text != "外部新问题" || final.Messages[3].Text != "外部新答复" {
		t.Fatalf("new external input snapshot=%+v", final)
	}
}

func TestControlAgyFinishSyncErrorDegradesWithoutAdvancingFrontier(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	path := agyTranscriptPath(t, fixture, "session-1")
	writeAgyTranscript(t, path,
		agyTranscriptLine(t, map[string]any{"type": "USER_INPUT", "content": "初始问题"}),
		agyTranscriptLine(t, map[string]any{"type": "PLANNER_RESPONSE", "content": "初始答复"}),
	)
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setChatFn(func(_ context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return "手机终态答复", nil
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "手机问题", "finish-err-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("mobile turn did not enter chat")
	}
	session := fixture.facade.session(controlSessionKey{Kind: ControlKindAgy, ID: "session-1"})
	session.mu.Lock()
	frontierFileID := session.agyACPFrontierFileID
	frontierOffset := session.agyACPFrontierOffset
	session.mu.Unlock()
	appendAgyTranscript(t, path, agyTranscriptLine(t, map[string]any{
		"type": "USER_INPUT", "content": "手机问题",
	}))
	if err := fixture.facade.syncAgyTranscript(session); err != nil {
		t.Fatalf("active transcript sync error: %v", err)
	}
	session.mu.Lock()
	cursorOffset := session.agyCursorOffset
	session.mu.Unlock()
	if cursorOffset <= frontierOffset {
		t.Fatalf("cursor=%d frontier=%d, want cursor advanced before finish failure", cursorOffset, frontierOffset)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	close(release)
	collected := collectAgyEventsUntil(t, events, "turn.terminal", 3*time.Second)
	degraded := 0
	var replyMessage, terminal map[string]any
	for _, event := range collected {
		switch event.Type {
		case "sync.degraded":
			degraded++
		case "turn.reply":
			replyMessage, _ = event.Data.(map[string]any)
		case "turn.terminal":
			terminal, _ = event.Data.(map[string]any)
		}
	}
	if degraded != 1 || replyMessage == nil || replyMessage["text"] != "手机终态答复" ||
		terminal == nil || terminal["state"] != ControlStateIdle || terminal["reply"] != "手机终态答复" {
		t.Fatalf("finish failure degraded=%d reply=%#v terminal=%#v events=%v",
			degraded, replyMessage, terminal, collected)
	}
	session.mu.Lock()
	frontierFileIDAfter := session.agyACPFrontierFileID
	frontierOffsetAfter := session.agyACPFrontierOffset
	cursorOffsetAfter := session.agyCursorOffset
	pending := session.agyOwnTranscriptPending
	snapshot := cloneControlSessionSnapshot(session.snapshot)
	session.mu.Unlock()
	if frontierFileIDAfter != frontierFileID || frontierOffsetAfter != frontierOffset ||
		cursorOffsetAfter != cursorOffset || pending {
		t.Fatalf("finish failure frontier=(%q,%d)->(%q,%d) cursor=%d->%d pending=%v",
			frontierFileID, frontierOffset, frontierFileIDAfter, frontierOffsetAfter,
			cursorOffset, cursorOffsetAfter, pending)
	}
	if snapshot.State != ControlStateIdle || snapshot.LatestReply != "手机终态答复" ||
		snapshot.ActiveTurnID != "" {
		t.Fatalf("finish failure terminal snapshot=%+v", snapshot)
	}
}

func TestControlAgyCreateInitializesObserverFrontierWithoutRefresh(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, nil)
	snapshot, err := fixture.facade.CreateAgySession(context.Background(), workspace)
	if err != nil {
		t.Fatalf("CreateAgySession error: %v", err)
	}
	if view, err := fixture.facade.GetAgySessionConfig(context.Background(), snapshot.ID); err != nil {
		t.Fatalf("GetAgySessionConfig after create error: %v", err)
	} else if view.Model != "gemini-4-neon" {
		t.Fatalf("created config view=%+v", view)
	}
	if fixture.ag.refreshCallsSnapshot() != 0 || fixture.ag.stopCallsSnapshot() != 0 ||
		len(fixture.ag.useCallsSnapshot()) != 1 {
		t.Fatalf("create takeover uses=%d refresh=%d stop=%d",
			len(fixture.ag.useCallsSnapshot()), fixture.ag.refreshCallsSnapshot(), fixture.ag.stopCallsSnapshot())
	}
}

func TestControlAgyWorkspacesCreateRejectsEscapeHiddenAndWrites(t *testing.T) {
	workspace := t.TempDir()
	sessionWorkspace := t.TempDir()
	registeredWorkspace := t.TempDir()
	hiddenWorkspace := t.TempDir()
	outside := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: sessionWorkspace, ProtocolCwd: sessionWorkspace},
	})
	registry := fixture.h.ensureWorkspaceRegistry()
	if _, err := registry.Add("agy", registeredWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Add("agy", hiddenWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Remove("agy", hiddenWorkspace); err != nil {
		t.Fatal(err)
	}

	workspaces, err := fixture.facade.ListAgyWorkspaces(context.Background())
	if err != nil {
		t.Fatalf("ListAgyWorkspaces error: %v", err)
	}
	byPath := make(map[string]AgyWorkspaceCandidate, len(workspaces))
	for _, candidate := range workspaces {
		byPath[candidate.Path] = candidate
	}
	for _, wantPath := range []string{workspace, sessionWorkspace, registeredWorkspace} {
		canonical, err := canonicalizePath(wantPath, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := byPath[canonical]; !ok {
			t.Fatalf("workspaces=%#v missing %s", workspaces, canonical)
		}
	}
	if canonical, _ := canonicalizePath(hiddenWorkspace, false); byPath[canonical].Path != "" {
		t.Fatalf("hidden workspace leaked into candidates: %#v", workspaces)
	}

	subdir := filepath.Join(workspace, "项目")
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalSubdir, err := canonicalizePath(subdir, false)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := fixture.facade.CreateAgySession(context.Background(), subdir)
	if err != nil {
		t.Fatalf("CreateAgySession(valid) error: %v", err)
	}
	if snapshot.Kind != ControlKindAgy || snapshot.Workspace != canonicalSubdir ||
		snapshot.ID != "session-new-1" || !snapshot.Respondable {
		t.Fatalf("created snapshot=%+v", snapshot)
	}
	newCalls := fixture.ag.newCallsSnapshot()
	if len(newCalls) != 1 || newCalls[0].localCwd != canonicalSubdir ||
		!strings.HasPrefix(newCalls[0].conversationID, "mobile:agy:") {
		t.Fatalf("new calls=%#v", newCalls)
	}
	if sessionID, ok := fixture.ag.currentSnapshot(mobileAgyRouteID("session-new-1")); !ok || sessionID != "session-new-1" {
		t.Fatalf("created session route binding=(%q,%v)", sessionID, ok)
	}
	if _, err := os.Stat(fixture.stateFile); !os.IsNotExist(err) {
		t.Fatalf("mobile create wrote agy-sessions.json: %v", err)
	}

	if _, err := fixture.facade.CreateAgySession(context.Background(), ""); !errors.Is(err, ErrControlInvalidRequest) {
		t.Fatalf("empty workspace err=%v", err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), outside); !errors.Is(err, ErrControlWorkspaceForbidden) {
		t.Fatalf("outside workspace err=%v, want forbidden", err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), filepath.Join(workspace, "missing")); !errors.Is(err, ErrControlWorkspaceForbidden) {
		t.Fatalf("missing workspace err=%v, want forbidden", err)
	}
	link := filepath.Join(workspace, "escape-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), link); !errors.Is(err, ErrControlWorkspaceForbidden) {
		t.Fatalf("symlink escape err=%v, want forbidden", err)
	}
	dotHidden := filepath.Join(workspace, ".hidden")
	if err := os.MkdirAll(dotHidden, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), dotHidden); !errors.Is(err, ErrControlWorkspaceForbidden) {
		t.Fatalf("dot hidden workspace err=%v, want forbidden", err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), hiddenWorkspace); !errors.Is(err, ErrControlWorkspaceForbidden) {
		t.Fatalf("registry hidden workspace err=%v, want forbidden", err)
	}
	if _, err := fixture.facade.CreateAgySession(context.Background(), sessionWorkspace); err != nil {
		t.Fatalf("session workspace create err=%v", err)
	}
}

func TestControlAgySendEventsDedupeAndConfigBusy(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
	})
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	view, err := fixture.facade.GetAgySessionConfig(context.Background(), "session-1")
	if err != nil {
		t.Fatalf("GetAgySessionConfig error: %v", err)
	}
	if view.SessionID != "session-1" || view.Model != "gemini-4-neon" ||
		view.ThoughtLevel != "low" || view.Mode != "default" ||
		len(view.ModelOptions) != 2 || view.ModelOptions[1].Label != "Gemini 4 Pro" ||
		len(view.ModeOptions) != 4 || view.ModeOptions[3].ID != "plan" ||
		view.ModeOptions[3].Label != "Plan" {
		t.Fatalf("config view=%+v", view)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setChatFn(func(ctx context.Context, _ string, _ string, onProgress func(agent.ProgressEvent)) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		if onProgress != nil {
			onProgress(agent.ProgressEvent{Kind: agent.ProgressKindStatus, Text: "正在分析"})
			onProgress(agent.ProgressEvent{Kind: agent.ProgressKindStatus, Text: "正在修改"})
		}
		<-release
		return "最终答复", nil
	})
	result, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "你好", "client-1")
	if err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	if !result.Accepted || result.Action != "send" || result.ClientMessageID != "client-1" {
		t.Fatalf("send result=%+v", result)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("agy turn did not enter chat")
	}
	duplicate, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "你好", "client-1")
	if err != nil || !duplicate.Duplicate || !duplicate.Accepted {
		t.Fatalf("duplicate result=%+v err=%v", duplicate, err)
	}
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "另一个", "client-2"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("busy send err=%v, want ErrConversationBusy", err)
	}
	if _, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{Model: "gemini-4-pro"}); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("active config update err=%v, want ErrConversationBusy", err)
	}
	close(release)

	seen := map[string]bool{}
	sawProgress := false
	deadline := time.After(3 * time.Second)
	for !seen["turn.terminal"] {
		select {
		case event := <-events:
			seen[event.Type] = true
			if event.Type == "turn.progress" {
				data := event.Data.(map[string]any)
				if data["text"] == "正在分析" || data["text"] == "正在修改" {
					sawProgress = true
				}
			}
			if event.Type == "turn.terminal" {
				data := event.Data.(map[string]any)
				if data["state"] != ControlStateIdle || data["cancelled"] != false {
					t.Fatalf("terminal event=%#v", data)
				}
			}
		case <-deadline:
			t.Fatalf("event stream timed out, seen=%#v", seen)
		}
	}
	for _, want := range []string{"turn.started", "turn.progress", "turn.reply", "turn.terminal"} {
		if !seen[want] {
			t.Fatalf("missing event %s, seen=%#v", want, seen)
		}
	}
	if !sawProgress {
		t.Fatal("progress payload missing")
	}
	snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != ControlStateIdle || snapshot.LatestReply != "最终答复" ||
		snapshot.ActiveTurnID != "" || len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Role != "user" || snapshot.Messages[1].Role != "assistant" ||
		snapshot.Messages[1].Text != "最终答复" {
		t.Fatalf("terminal snapshot=%+v", snapshot)
	}

	updated, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{
		Model: "gemini-4-pro", ThoughtLevel: "high", Mode: "plan",
	})
	if err != nil {
		t.Fatalf("UpdateAgySessionConfig error: %v", err)
	}
	if updated.Model != "gemini-4-pro" || updated.ThoughtLevel != "high" || updated.Mode != "plan" {
		t.Fatalf("updated view=%+v", updated)
	}
	calls := fixture.ag.setConfigsSnapshot()
	if len(calls) != 1 || calls[0].ConversationID != mobileAgyRouteID("session-1") ||
		calls[0].Model != "gemini-4-pro" || calls[0].Effort != "high" || calls[0].Mode != "plan" {
		t.Fatalf("set config calls=%#v", calls)
	}
	if _, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{Mode: "bogus"}); !errors.Is(err, ErrControlInvalidRequest) {
		t.Fatalf("invalid mode update err=%v, want invalid request", err)
	}
	if _, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{}); !errors.Is(err, ErrControlInvalidRequest) {
		t.Fatalf("empty config update err=%v, want invalid request", err)
	}
	if updated, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1", AgySessionConfigPatch{Effort: "medium"}); err != nil || updated.ThoughtLevel != "medium" {
		t.Fatalf("effort alias update view=%+v err=%v", updated, err)
	}
}

func TestControlAgyApprovalSingleSubmitAndInvalidOption(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace},
	})
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	session := fixture.facade.session(controlSessionKey{Kind: ControlKindAgy, ID: "session-1"})
	handler := fixture.facade.agyApprovalHandler(session, context.Background())

	var submitMu sync.Mutex
	var submitted []string
	submitEntered := make(chan struct{}, 1)
	submitRelease := make(chan struct{})
	submit := func(_ context.Context, optionID string) error {
		submitMu.Lock()
		submitted = append(submitted, optionID)
		submitMu.Unlock()
		select {
		case submitEntered <- struct{}{}:
		default:
		}
		<-submitRelease
		return nil
	}
	decisionCh := make(chan string, 1)
	handlerErr := make(chan error, 1)
	go func() {
		decision, err := handler(context.Background(), agent.ApprovalRequest{
			RequestID: "req-1",
			ToolCall:  json.RawMessage(`{"cmd":"go test ./..."}`),
			Context:   agent.ApprovalContext{Operation: "运行测试", Reason: "验证改动"},
			Options: []agent.ApprovalOption{
				{ID: "allow", Name: "允许", Kind: "allow"},
				{ID: "deny", Name: "拒绝", Kind: "deny"},
			},
			Submit: submit,
		})
		decisionCh <- decision
		handlerErr <- err
	}()
	pendingEvent := waitAgyEvent(t, events, "interaction.pending", 2*time.Second)
	interaction := pendingEvent.Data.(Interaction)
	if interaction.Kind != "approval" || len(interaction.Options) != 2 ||
		interaction.Options[0].ID != "allow" || interaction.Options[0].Label == "" ||
		interaction.Options[0].Kind != "allow" || interaction.Options[1].ID != "deny" ||
		!strings.Contains(interaction.Prompt, "运行测试") ||
		!strings.Contains(interaction.Prompt, "go test ./...") {
		t.Fatalf("interaction=%+v", interaction)
	}
	if err := fixture.facade.RespondSessionInteraction(context.Background(), "agy", "session-1",
		interaction.ID, InteractionResponse{OptionID: "not-allowed"}); !errors.Is(err, ErrControlInvalidRequest) {
		t.Fatalf("invalid option err=%v, want invalid request", err)
	}
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- fixture.facade.respondAgyInteraction(context.Background(), "session-1",
			interaction.ID, InteractionResponse{OptionID: "allow"})
	}()
	select {
	case <-submitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("approval submit was not entered")
	}
	if err := fixture.facade.respondAgyInteraction(context.Background(), "session-1",
		interaction.ID, InteractionResponse{OptionID: "allow"}); !errors.Is(err, ErrInteractionResolved) {
		t.Fatalf("duplicate submit err=%v, want ErrInteractionResolved", err)
	}
	close(submitRelease)
	if err := <-firstResult; err != nil {
		t.Fatalf("first submit err=%v", err)
	}
	if decision := <-decisionCh; decision != "allow" {
		t.Fatalf("approval decision=%q, want allow", decision)
	}
	if err := <-handlerErr; err != nil {
		t.Fatalf("approval handler err=%v", err)
	}
	submitMu.Lock()
	submitCount := len(submitted)
	submitMu.Unlock()
	if submitCount != 1 || submitted[0] != "allow" {
		t.Fatalf("submitted=%#v, want single allow", submitted)
	}
	resolved := waitAgyEvent(t, events, "interaction.resolved", 2*time.Second)
	if data := resolved.Data.(map[string]any); data["interactionId"] != interaction.ID ||
		data["status"] != "resolved" {
		t.Fatalf("resolved event=%#v", resolved.Data)
	}
}

func TestControlAgyInterruptCancelsTurnAndCleansApproval(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace},
	})
	_, events, unsubscribe, err := fixture.facade.SubscribeSession(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	entered := make(chan struct{}, 1)
	cancelSeen := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setChatFn(func(ctx context.Context, _ string, _ string, _ func(agent.ProgressEvent)) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case cancelSeen <- struct{}{}:
		default:
		}
		<-release
		return "", ctx.Err()
	})
	if _, err := fixture.facade.SendMessage(context.Background(), "agy", "session-1", "长任务", "cancel-1"); err != nil {
		t.Fatalf("SendMessage error: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}
	session := fixture.facade.session(controlSessionKey{Kind: ControlKindAgy, ID: "session-1"})
	pending := &controlPendingInteraction{
		Interaction: Interaction{
			ID: "pending-approval", Kind: "approval", Prompt: "等待审批",
			Options: []InteractionOption{{ID: "allow", Label: "允许"}},
		},
		Options:  map[string]bool{"allow": true},
		Response: make(chan *controlInteractionAttempt, 1),
	}
	if err := session.registerInteraction(pending); err != nil {
		t.Fatalf("registerInteraction error: %v", err)
	}
	if err := fixture.facade.InterruptSession(context.Background(), "agy", "session-1", "wrong-session"); !errors.Is(err, ErrTurnChanged) {
		t.Fatalf("mismatched interrupt err=%v, want ErrTurnChanged", err)
	}
	if err := fixture.facade.InterruptSession(context.Background(), "agy", "session-1", "session-1"); err != nil {
		t.Fatalf("InterruptSession error: %v", err)
	}
	select {
	case <-cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("turn context was not canceled")
	}
	snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != ControlStateCancelling {
		t.Fatalf("cancelling state=%q, want cancelling", snapshot.State)
	}
	if fixture.ag.stopCallsSnapshot() != 0 {
		t.Fatal("interrupt called ACPAgent.Stop")
	}
	close(release)

	sawResolved := false
	sawTerminal := false
	deadline := time.After(3 * time.Second)
	for !sawTerminal {
		select {
		case event := <-events:
			if event.Type == "interaction.resolved" {
				data := event.Data.(map[string]any)
				if data["interactionId"] == "pending-approval" {
					sawResolved = true
				}
			}
			if event.Type == "turn.terminal" {
				data := event.Data.(map[string]any)
				if data["cancelled"] != true || data["state"] != ControlStateIdle {
					t.Fatalf("cancelled terminal=%#v", data)
				}
				sawTerminal = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting cancel cleanup resolved=%v", sawResolved)
		}
	}
	if !sawResolved {
		t.Fatal("pending approval was not resolved during cancel cleanup")
	}
	snapshot, err = fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != ControlStateIdle || snapshot.ActiveTurnID != "" ||
		snapshot.Attention != ControlAttentionNone || len(snapshot.Interactions) != 0 {
		t.Fatalf("terminal snapshot after cancel=%+v", snapshot)
	}
}

func TestControlAgyConfigUpdateErrorMapping(t *testing.T) {
	workspace := t.TempDir()
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace},
	})
	if _, err := fixture.facade.GetAgySessionConfig(context.Background(), "session-1"); err != nil {
		t.Fatalf("GetAgySessionConfig error: %v", err)
	}

	_, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1",
		AgySessionConfigPatch{Mode: "unsupported-mode"})
	if !errors.Is(err, ErrControlInvalidRequest) {
		t.Fatalf("unsupported mode err=%v, want ErrControlInvalidRequest", err)
	}
	if errors.Is(err, ErrControlAgyUnavailable) {
		t.Fatalf("unsupported mode err=%v, must not be agy unavailable", err)
	}

	cases := []struct {
		name string
		err  error
	}{
		{name: "unbound sentinel", err: agent.ErrAgentSessionNotBound},
		{name: "binding changed wrapped", err: fmt.Errorf(
			"Agy 会话绑定已变化，配置结果仅保留在原 session: %w", agent.ErrAgentSessionNotBound,
		)},
		{name: "binding changed text", err: errors.New("Agy 会话绑定已变化，配置结果仅保留在原 session")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture.ag.setSetConfigErr(tc.err)
			defer fixture.ag.setSetConfigErr(nil)
			_, err := fixture.facade.UpdateAgySessionConfig(context.Background(), "session-1",
				AgySessionConfigPatch{Mode: "plan"})
			if !errors.Is(err, ErrTurnChanged) {
				t.Fatalf("err=%v, want ErrTurnChanged", err)
			}
			if errors.Is(err, ErrControlAgyUnavailable) {
				t.Fatalf("err=%v, binding change must not map to ErrControlAgyUnavailable", err)
			}
		})
	}
}
