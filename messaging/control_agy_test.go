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
	if _, exists := a.configs[conversationID]; !exists {
		a.configs[conversationID] = defaultControlAgyConfig()
	}
	return nil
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
	a.configs[conversationID] = defaultControlAgyConfig()
	return sessionID, nil
}

func (a *controlAgyTestAgent) RestoreAgySessionBinding(conversationID string, sessionID string, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current[conversationID] = sessionID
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
	h         *Handler
	facade    *ControlFacade
	ag        *controlAgyTestAgent
	workspace string
	stateFile string
}

func newControlAgyTestFixture(t *testing.T, workspace string, sessions []agent.ACPSessionEntry) *controlAgyTestFixture {
	t.Helper()
	if workspace == "" {
		workspace = t.TempDir()
	}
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
		h: h, facade: facade, ag: ag, workspace: workspace, stateFile: stateFile,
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

func TestControlAgyLazyLoadRouteIsolationAndBusy(t *testing.T) {
	workspace := t.TempDir()
	history := agent.AgyLoadedHistory{
		Messages: []agent.AgyLoadedMessage{
			{Role: "user", Text: "问题"},
			{Role: "assistant", Text: "回答"},
		},
		LatestReply: "回答", HistoryComplete: false,
	}
	fixture := newControlAgyTestFixture(t, workspace, []agent.ACPSessionEntry{
		{ID: "session-1", LocalCwd: workspace, ProtocolCwd: workspace, Title: "日报"},
		{ID: "session-hidden", LocalCwd: t.TempDir(), ProtocolCwd: workspace},
		{ID: "session-3", LocalCwd: workspace, ProtocolCwd: workspace},
		{ID: "session-4", LocalCwd: workspace, ProtocolCwd: workspace},
	})
	fixture.ag.setHistory(history)
	if _, err := fixture.h.ensureWorkspaceRegistry().HideSession("agy", "session-hidden"); err != nil {
		t.Fatal(err)
	}

	snapshot, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-1")
	if err != nil {
		t.Fatalf("SessionSnapshot error: %v", err)
	}
	if snapshot.Kind != ControlKindAgy || snapshot.ID != "session-1" ||
		snapshot.Title != "日报" || snapshot.Workspace != workspace {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	if snapshot.LatestReply != "回答" || len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Role != "user" || snapshot.Messages[1].Text != "回答" {
		t.Fatalf("snapshot history=%+v latest=%q", snapshot.Messages, snapshot.LatestReply)
	}
	if !snapshot.Capabilities.Send || !snapshot.Capabilities.Interrupt ||
		!snapshot.Capabilities.Respond || !snapshot.Respondable {
		t.Fatalf("snapshot capabilities=%+v respondable=%v", snapshot.Capabilities, snapshot.Respondable)
	}
	route := mobileAgyRouteID("session-1")
	if sessionID, ok := fixture.ag.currentSnapshot(route); !ok || sessionID != "session-1" {
		t.Fatalf("mobile route binding=(%q,%v)", sessionID, ok)
	}
	if _, ok := fixture.ag.currentSnapshot("agy:feishu-user:agy"); ok {
		t.Fatal("mobile load touched Feishu agy route binding")
	}
	if _, err := os.Stat(fixture.stateFile); !os.IsNotExist(err) {
		t.Fatalf("mobile load wrote agy-sessions.json: %v", err)
	}
	if calls := fixture.ag.newCallsSnapshot(); len(calls) != 0 {
		t.Fatalf("lazy load created sessions: %#v", calls)
	}

	_, err = fixture.facade.SessionSnapshot(context.Background(), "agy", "session-hidden")
	if !errors.Is(err, ErrControlSessionNotFound) {
		t.Fatalf("hidden session err=%v, want not found", err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fixture.ag.setHistoryHook(func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	firstDone := make(chan error, 1)
	go func() {
		_, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-3")
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first lazy load did not enter")
	}
	if _, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-3"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("concurrent lazy load err=%v, want busy", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first lazy load err=%v", err)
	}
	fixture.ag.setHistoryHook(nil)

	unlock := fixture.h.lockAgentExecution(agySessionExecutionKey("session-4"))
	if _, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-4"); !errors.Is(err, ErrConversationBusy) {
		unlock()
		t.Fatalf("locked session lazy load err=%v, want busy", err)
	}
	unlock()
	if _, err := fixture.facade.SessionSnapshot(context.Background(), "agy", "session-4"); err != nil {
		t.Fatalf("unlocked session lazy load err=%v", err)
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
