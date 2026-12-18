package messaging

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/platform"
	"github.com/TingRuDeng/weclaw/platform/platformtest"
)

type fakeAgyAgent struct {
	mu sync.Mutex

	info             agent.AgentInfo
	sessions         []agent.ACPSessionEntry
	listErr          error
	listHook         func()
	useCalls         []agyUseCall
	newCalls         []agyNewCall
	restoreCall      []agyRestoreCall
	current          map[string]string
	configs          map[string]agent.AgySessionConfig
	models           []agent.AgyModel
	defaults         agent.AgyModelStatus
	setConfigs       []agent.AgySessionConfigUpdate
	setErr           error
	reply            string
	chatErr          error
	chatCalls        []agyChatCall
	conversationCwds map[string]string
	chatEntered      chan struct{}
	chatBlock        <-chan struct{}
	newSessionHook   func()
	historyHook      func()
	latestReply      string
	recentMessages   []agent.AgyLoadedMessage
	historyCalls     []agyHistoryCall
	enteredOnce      sync.Once
	clearCalls       int
}

type agyUseCall struct {
	conversationID string
	sessionID      string
}

type agyNewCall struct {
	conversationID string
	localCwd       string
}

type agyRestoreCall struct {
	conversationID string
	sessionID      string
	protocolCwd    string
}

type agyChatCall struct {
	conversationID string
	text           string
	images         int
}

type agyHistoryCall struct {
	conversationID string
	sessionID      string
}

func newFakeAgyAgent() *fakeAgyAgent {
	return &fakeAgyAgent{
		info:             agent.AgentInfo{Name: "agy", Type: "acp", Model: "gemini-4-neon", Command: "agy"},
		current:          make(map[string]string),
		configs:          make(map[string]agent.AgySessionConfig),
		reply:            "agy reply",
		conversationCwds: make(map[string]string),
	}
}

func (f *fakeAgyAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	return f.ChatWithProgressEvents(ctx, conversationID, message, nil)
}

func (f *fakeAgyAgent) ChatWithProgressEvents(ctx context.Context, conversationID string, message string, _ func(agent.ProgressEvent)) (string, error) {
	f.mu.Lock()
	f.chatCalls = append(f.chatCalls, agyChatCall{conversationID: conversationID, text: message})
	entered := f.chatEntered
	block := f.chatBlock
	reply, err := f.reply, f.chatErr
	f.mu.Unlock()
	if entered != nil {
		f.enteredOnce.Do(func() { close(entered) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return reply, err
}

func (f *fakeAgyAgent) ChatInput(ctx context.Context, conversationID string, input agent.MessageInput) (string, error) {
	return f.ChatInputWithProgressEvents(ctx, conversationID, input, nil)
}

func (f *fakeAgyAgent) ChatInputWithProgressEvents(ctx context.Context, conversationID string, input agent.MessageInput, _ func(agent.ProgressEvent)) (string, error) {
	f.mu.Lock()
	f.chatCalls = append(f.chatCalls, agyChatCall{conversationID: conversationID, text: input.Text, images: len(input.Images)})
	entered := f.chatEntered
	block := f.chatBlock
	reply, err := f.reply, f.chatErr
	f.mu.Unlock()
	if entered != nil {
		f.enteredOnce.Do(func() { close(entered) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return reply, err
}

func (f *fakeAgyAgent) ResetSession(_ context.Context, conversationID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sessionID := "session-reset"
	f.current[conversationID] = sessionID
	return sessionID, nil
}

func (f *fakeAgyAgent) Info() agent.AgentInfo { return f.info }

func (f *fakeAgyAgent) SetCwd(cwd string) {}

func (f *fakeAgyAgent) SetConversationCwd(conversationID string, cwd string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conversationCwds[conversationID] = cwd
}

func (f *fakeAgyAgent) IsAgyACP() bool { return true }

func (f *fakeAgyAgent) ListAgySessions(context.Context) ([]agent.ACPSessionEntry, error) {
	f.mu.Lock()
	err, hook := f.listErr, f.listHook
	sessions := append([]agent.ACPSessionEntry(nil), f.sessions...)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (f *fakeAgyAgent) UseAgySession(_ context.Context, conversationID string, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.useCalls = append(f.useCalls, agyUseCall{conversationID: conversationID, sessionID: sessionID})
	f.current[conversationID] = sessionID
	if _, ok := f.configs[conversationID]; !ok {
		f.configs[conversationID] = agent.AgySessionConfig{
			Model: "gemini-4-neon", Effort: "low", Mode: "default",
			ModelOptions:  []string{"gemini-4-neon", "gemini-4-pro"},
			EffortOptions: []string{"low", "medium", "high", "xhigh"},
			ModeOptions:   []string{"default", "accept-edits", "auto", "plan"},
		}
	}
	return nil
}

func (f *fakeAgyAgent) UseAgySessionWithLatestReply(ctx context.Context, conversationID string, sessionID string) (string, error) {
	f.mu.Lock()
	f.historyCalls = append(f.historyCalls, agyHistoryCall{
		conversationID: conversationID, sessionID: sessionID,
	})
	reply, hook := f.latestReply, f.historyHook
	f.mu.Unlock()
	if err := f.UseAgySession(ctx, conversationID, sessionID); err != nil {
		return "", err
	}
	if hook != nil {
		hook()
	}
	return reply, nil
}

func (f *fakeAgyAgent) UseAgySessionWithRecentMessages(ctx context.Context, conversationID string, sessionID string) (agent.AgyLoadedHistory, error) {
	f.mu.Lock()
	f.historyCalls = append(f.historyCalls, agyHistoryCall{
		conversationID: conversationID, sessionID: sessionID,
	})
	messages := append([]agent.AgyLoadedMessage(nil), f.recentMessages...)
	reply, hook := f.latestReply, f.historyHook
	f.mu.Unlock()
	if err := f.UseAgySession(ctx, conversationID, sessionID); err != nil {
		return agent.AgyLoadedHistory{}, err
	}
	if hook != nil {
		hook()
	}
	return agent.AgyLoadedHistory{Messages: messages, LatestReply: reply, HistoryComplete: false}, nil
}

func (f *fakeAgyAgent) CurrentAgySession(conversationID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sessionID := f.current[conversationID]
	return sessionID, sessionID != ""
}

func (f *fakeAgyAgent) ClearAgySession(conversationID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearCalls++
	delete(f.current, conversationID)
}

func (f *fakeAgyAgent) NewAgySession(_ context.Context, conversationID string, localCwd string) (string, error) {
	f.mu.Lock()
	sessionID := "session-new"
	f.newCalls = append(f.newCalls, agyNewCall{conversationID: conversationID, localCwd: localCwd})
	f.current[conversationID] = sessionID
	f.configs[conversationID] = agent.AgySessionConfig{
		Model: "gemini-4-neon", Effort: "low", Mode: "plan",
		ModelOptions:  []string{"gemini-4-neon", "gemini-4-pro"},
		EffortOptions: []string{"low", "medium", "high", "xhigh"},
		ModeOptions:   []string{"default", "accept-edits", "auto", "plan"},
	}
	f.sessions = append(f.sessions, agent.ACPSessionEntry{
		ID: sessionID, ProtocolCwd: localCwd, LocalCwd: localCwd, Title: "新会话",
	})
	hook := f.newSessionHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return sessionID, nil
}

func (f *fakeAgyAgent) RestoreAgySessionBinding(conversationID string, sessionID string, protocolCwd string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restoreCall = append(f.restoreCall, agyRestoreCall{
		conversationID: conversationID, sessionID: sessionID, protocolCwd: protocolCwd,
	})
	f.current[conversationID] = sessionID
	return nil
}

func (f *fakeAgyAgent) AgyModelStatus() agent.AgyModelStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.defaults
}

func (f *fakeAgyAgent) SetAgyModel(model string, effort string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.TrimSpace(model) != "" {
		f.defaults.Model = strings.TrimSpace(model)
	}
	if strings.TrimSpace(effort) != "" {
		f.defaults.Effort = strings.TrimSpace(effort)
	}
}

func (f *fakeAgyAgent) ResetAgyModel() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaults = agent.AgyModelStatus{}
}

func (f *fakeAgyAgent) ListAgyModels(context.Context) ([]agent.AgyModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agent.AgyModel(nil), f.models...), nil
}

func (f *fakeAgyAgent) AgySessionConfig(conversationID string) (agent.AgySessionConfig, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	config, ok := f.configs[conversationID]
	return config, ok
}

func (f *fakeAgyAgent) SetAgySessionConfig(_ context.Context, update agent.AgySessionConfigUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	config, ok := f.configs[update.ConversationID]
	if !ok {
		return agent.ErrAgentSessionNotBound
	}
	if model := strings.TrimSpace(update.Model); model != "" {
		if !stringListContains(config.ModelOptions, model) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "model", Value: model, Available: config.ModelOptions,
			}
		}
		config.Model = model
	}
	if effort := strings.TrimSpace(update.Effort); effort != "" {
		if !stringListContains(config.EffortOptions, effort) {
			return &agent.AgySessionConfigUnsupportedError{
				ConfigID: "thought_level", Value: effort, Available: config.EffortOptions,
			}
		}
		config.Effort = effort
	}
	if mode := strings.TrimSpace(update.Mode); mode != "" {
		if len(config.ModeOptions) == 0 || !stringListContains(config.ModeOptions, mode) {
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

func (f *fakeAgyAgent) useCallsSnapshot() []agyUseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agyUseCall(nil), f.useCalls...)
}

func (f *fakeAgyAgent) historyCallsSnapshot() []agyHistoryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agyHistoryCall(nil), f.historyCalls...)
}

func (f *fakeAgyAgent) newCallsSnapshot() []agyNewCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agyNewCall(nil), f.newCalls...)
}

func (f *fakeAgyAgent) setConfigSnapshot() []agent.AgySessionConfigUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agent.AgySessionConfigUpdate(nil), f.setConfigs...)
}

func (f *fakeAgyAgent) chatCallsSnapshot() []agyChatCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agyChatCall(nil), f.chatCalls...)
}

func (f *fakeAgyAgent) clearCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clearCalls
}

type agyTestFixture struct {
	h            *Handler
	ag           *fakeAgyAgent
	workspace    string
	stateFile    string
	factoryCalls atomic.Int32
}

func newAgyTestFixture(t *testing.T) *agyTestFixture {
	t.Helper()
	return newAgyTestFixtureWithState(t, filepath.Join(t.TempDir(), "agy-sessions.json"), newFakeAgyAgent())
}

func newAgyTestFixtureWithState(t *testing.T, stateFile string, ag *fakeAgyAgent) *agyTestFixture {
	t.Helper()
	workspace := t.TempDir()
	if ag == nil {
		ag = newFakeAgyAgent()
	}
	fixture := &agyTestFixture{ag: ag, workspace: workspace, stateFile: stateFile}
	fixture.h = NewHandlerWithErrorFactory(func(_ context.Context, name string) (agent.Agent, error) {
		fixture.factoryCalls.Add(1)
		if strings.EqualFold(name, "agy") {
			return ag, nil
		}
		return nil, fmt.Errorf("unexpected agent %s", name)
	}, nil)
	fixture.h.SetAgentMetas([]AgentMeta{
		{Name: "agy", Type: "acp", Command: "agy"},
		{Name: "codex", Type: "acp", Command: "codex-acp"},
	})
	fixture.h.SetAgentWorkDirs(map[string]string{"agy": workspace})
	fixture.h.SetDefaultAgentName("agy")
	if err := fixture.h.SetAgySessionFile(stateFile); err != nil {
		t.Fatalf("SetAgySessionFile: %v", err)
	}
	if err := fixture.h.SetAgentSessionFile(filepath.Join(t.TempDir(), "agent-sessions.json")); err != nil {
		t.Fatalf("SetAgentSessionFile: %v", err)
	}
	if err := fixture.h.SetWorkspaceRegistryFile(filepath.Join(t.TempDir(), "workspace-registry.json")); err != nil {
		t.Fatalf("SetWorkspaceRegistryFile: %v", err)
	}
	fixture.h.mu.Lock()
	fixture.h.agents["codex"] = &fakeAgent{reply: "cx reply"}
	fixture.h.mu.Unlock()
	return fixture
}

func (f *agyTestFixture) binding(t *testing.T, routeUserID string) (agySessionBinding, bool) {
	t.Helper()
	return f.h.ensureAgySessions().bindingSnapshot(agyBindingKey(routeUserID, "agy"))
}

func agyFeishuPrivateMessage(text string) platform.IncomingMessage {
	return platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "bot",
		UserID:    "user",
		ChatID:    "chat",
		MessageID: nextAgyTestMessageID(),
		Text:      text,
		Route:     platform.SessionRoute{Key: "feishu:bot:tenant:dm:chat:user"},
	}
}

func agyFeishuGroupMessage(text string) platform.IncomingMessage {
	return platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "bot",
		UserID:    "user",
		ChatID:    "group-chat",
		MessageID: nextAgyTestMessageID(),
		Text:      text,
		Route:     platform.SessionRoute{Key: "feishu:bot:tenant:group:group-chat", IsGroup: true},
	}
}

func agyWeChatPrivateMessage(text string) platform.IncomingMessage {
	return platform.IncomingMessage{
		Platform:  platform.PlatformWeChat,
		AccountID: "bot-1",
		UserID:    "user-1",
		ChatID:    "user-1",
		MessageID: nextAgyTestMessageID(),
		Text:      text,
		Route:     platform.SessionRoute{Key: "wechat:bot-1:user-1"},
	}
}

func agyWeChatGroupMessage(text string) platform.IncomingMessage {
	return platform.IncomingMessage{
		Platform:  platform.PlatformWeChat,
		AccountID: "bot-1",
		UserID:    "user-1",
		ChatID:    "group-chat",
		MessageID: nextAgyTestMessageID(),
		Text:      text,
		Route:     platform.SessionRoute{Key: "wechat:bot-1:group:group-chat", IsGroup: true},
	}
}

var agyTestMessageCounter atomic.Int64

func nextAgyTestMessageID() string {
	return fmt.Sprintf("agy-test-%d", agyTestMessageCounter.Add(1))
}

func newAgyTestReply() *platformtest.Replier {
	return platformtest.NewReplier(platform.Capabilities{Text: true})
}

func runAgyTestMessage(t *testing.T, fixture *agyTestFixture, msg platform.IncomingMessage, reply platform.Replier) {
	t.Helper()
	fixture.h.handleMessageForTest(context.Background(), msg, reply)
}

func waitForAgyTaskIdle(t *testing.T, h *Handler) {
	t.Helper()
	waitForHandlerTasksIdle(t, h)
}

func containsAgyText(reply *platformtest.Replier, part string) bool {
	for _, text := range reply.TextsSnapshot() {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}
