package messaging

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
)

type controlFakeAG struct {
	mu           sync.Mutex
	conv         antigravity.Conversation
	baseline     antigravity.Baseline
	list         []antigravity.Conversation
	listErr      error
	sent         []string
	observeCalls []controlObserveCall
	observeFn    func(fileID string, offset int64) (antigravity.ObserveResult, error)
	getErr       error
}

type controlObserveCall struct {
	FileID string
	Offset int64
}

func (f *controlFakeAG) Health(context.Context) (antigravity.Health, error) {
	return antigravity.Health{Status: "ok"}, nil
}

func (f *controlFakeAG) ListConversations(context.Context) ([]antigravity.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.list != nil {
		return append([]antigravity.Conversation(nil), f.list...), nil
	}
	return []antigravity.Conversation{f.conv}, nil
}

func (f *controlFakeAG) GetConversation(_ context.Context, id string) (antigravity.Conversation, antigravity.Baseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return antigravity.Conversation{}, antigravity.Baseline{}, f.getErr
	}
	conv := f.conv
	if conv.ID == "" {
		conv.ID = id
	}
	return conv, f.baseline, nil
}

func (f *controlFakeAG) CreateConversation(context.Context, antigravity.CreateConversationRequest) (antigravity.Conversation, antigravity.Baseline, error) {
	return f.conv, f.baseline, nil
}

func (f *controlFakeAG) SendMessage(_ context.Context, _ string, content string) error {
	f.mu.Lock()
	f.sent = append(f.sent, content)
	f.mu.Unlock()
	return nil
}

func (f *controlFakeAG) Observe(_ context.Context, _ string, fileID string, offset int64) (antigravity.ObserveResult, error) {
	f.mu.Lock()
	f.observeCalls = append(f.observeCalls, controlObserveCall{FileID: fileID, Offset: offset})
	fn := f.observeFn
	conv := f.conv
	f.mu.Unlock()
	if fn != nil {
		return fn(fileID, offset)
	}
	return antigravity.ObserveResult{Conversation: conv, NextFileID: fileID, NextOffset: offset}, nil
}

func (f *controlFakeAG) observeCallSnapshot() []controlObserveCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]controlObserveCall(nil), f.observeCalls...)
}

func (f *controlFakeAG) sentSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

type controlFakeCodex struct {
	mu                  sync.Mutex
	state               agent.CodexThreadState
	readErr             error
	uncontrollable      bool
	runFn               func(context.Context, agent.CodexTurnRequest) (string, error)
	runCalls            int
	interruptCalls      []string
	unsubscribe         []string
	unsubscribeVersions []uint64
	subscriptionVersion uint64
	watchCalls          int
}

func (f *controlFakeCodex) Chat(context.Context, string, string) (string, error) { return "", nil }
func (f *controlFakeCodex) ResetSession(context.Context, string) (string, error) { return "", nil }
func (f *controlFakeCodex) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}
}
func (f *controlFakeCodex) SetCwd(string) {}
func (f *controlFakeCodex) CodexMobileControlCapability() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncontrollable {
		return false, "runtime_not_controllable"
	}
	return true, ""
}
func (f *controlFakeCodex) ReadCodexThreadState(context.Context, string, string) (agent.CodexThreadState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return agent.CodexThreadState{}, f.readErr
	}
	return f.state, nil
}
func (f *controlFakeCodex) WatchCodexThread(ctx context.Context, _ string, _ string, onProgress func(string)) (string, error) {
	f.mu.Lock()
	f.watchCalls++
	f.mu.Unlock()
	if onProgress != nil {
		onProgress("watching")
	}
	<-ctx.Done()
	return "", ctx.Err()
}
func (f *controlFakeCodex) SteerCodexThread(context.Context, string, string, string, string) error {
	return nil
}
func (f *controlFakeCodex) InterruptCodexThread(_ context.Context, _ string, _ string, turnID string) error {
	f.mu.Lock()
	f.interruptCalls = append(f.interruptCalls, turnID)
	f.mu.Unlock()
	return nil
}
func (f *controlFakeCodex) InspectCodexRuntime(_ context.Context, req agent.CodexRuntimeRequest) (agent.CodexThreadBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return agent.CodexThreadBinding{Ref: req.Ref, Runtime: agent.CodexRuntimeWeClaw, State: f.state}, nil
}
func (f *controlFakeCodex) CurrentCodexRuntime(req agent.CodexRuntimeRequest) (agent.CodexThreadBinding, error) {
	return agent.CodexThreadBinding{Ref: req.Ref, Runtime: agent.CodexRuntimeWeClaw, State: f.state}, nil
}
func (f *controlFakeCodex) HandoffCodexRuntime(_ context.Context, req agent.CodexRuntimeRequest) (agent.CodexThreadBinding, error) {
	return agent.CodexThreadBinding{Ref: req.Ref, Runtime: agent.CodexRuntimeWeClaw, State: f.state}, nil
}
func (f *controlFakeCodex) ReconcileCodexObservedTurn(_ context.Context, req agent.CodexRuntimeRequest, state agent.CodexThreadState) (agent.CodexThreadBinding, error) {
	return agent.CodexThreadBinding{Ref: req.Ref, Runtime: agent.CodexRuntimeWeClaw, State: state}, nil
}
func (f *controlFakeCodex) MarkCodexRuntimeConflict(context.Context, agent.CodexRuntimeRequest) error {
	return nil
}
func (f *controlFakeCodex) RunCodexTurn(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
	f.mu.Lock()
	f.runCalls++
	fn := f.runFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return "", nil
}
func (f *controlFakeCodex) UnsubscribeCodexThread(_ context.Context, threadID string) (bool, error) {
	f.mu.Lock()
	f.unsubscribe = append(f.unsubscribe, threadID)
	f.mu.Unlock()
	return true, nil
}
func (f *controlFakeCodex) CodexThreadSubscriptionVersion(string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscriptionVersion
}
func (f *controlFakeCodex) UnsubscribeCodexThreadAtVersion(_ context.Context, threadID string, version uint64) (bool, error) {
	f.mu.Lock()
	f.unsubscribe = append(f.unsubscribe, threadID)
	f.unsubscribeVersions = append(f.unsubscribeVersions, version)
	f.mu.Unlock()
	return true, nil
}

func setupControlHandler(t *testing.T, codex agent.Agent) (*Handler, string, string) {
	t.Helper()
	h := NewHandler(nil, nil)
	workspace := t.TempDir()
	h.ensureCodexSessions().setThread(codexBindingKey("ou_user", "codex"), workspace, "thread-1")
	if codex != nil {
		h.SetDefaultAgent("codex", codex)
	}
	return h, workspace, "thread-1"
}

func waitControlUntil(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

func nextControlEvent(t *testing.T, events <-chan SessionEvent, timeout time.Duration) SessionEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("event channel closed")
		}
		return event
	case <-time.After(timeout):
		t.Fatal("timed out waiting for session event")
		return SessionEvent{}
	}
}

func TestControlInboxSortsAndDegradesSingleSource(t *testing.T) {
	h, workspace, _ := setupControlHandler(t, &controlFakeCodex{
		state: agent.CodexThreadState{ThreadID: "thread-1", Active: false, WaitingOnApproval: true},
	})
	h.ensureCodexSessions().mu.Lock()
	binding := h.ensureCodexSessions().bindings[codexBindingKey("ou_user", "codex")]
	session := binding.Workspaces[workspace]
	session.UpdatedAt = "2026-01-01T00:00:00Z"
	binding.Workspaces[workspace] = session
	h.ensureCodexSessions().bindings[codexBindingKey("ou_user", "codex")] = binding
	h.ensureCodexSessions().mu.Unlock()
	ag := &controlFakeAG{list: []antigravity.Conversation{
		{ID: "ag-idle", RunState: "RUN_STATE_IDLE", UpdatedAt: "2026-01-05T00:00:00Z"},
		{ID: "ag-running", RunState: "RUN_STATE_RUNNING", UpdatedAt: "2026-01-03T00:00:00Z"},
	}}
	h.SetAntigravityClient(ag)
	facade := h.ControlFacade()
	inbox := facade.ListInbox(context.Background())
	if !inbox.Sources[messagingKind("codex")].Available || !inbox.Sources[messagingKind("antigravity")].Available {
		t.Fatalf("sources = %#v", inbox.Sources)
	}
	if len(inbox.Items) != 3 {
		t.Fatalf("items = %#v", inbox.Items)
	}
	got := []string{inbox.Items[0].Kind + ":" + inbox.Items[0].ID, inbox.Items[1].Kind + ":" + inbox.Items[1].ID, inbox.Items[2].Kind + ":" + inbox.Items[2].ID}
	want := []string{"codex:thread-1", "antigravity:ag-running", "antigravity:ag-idle"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if inbox.Items[0].Attention != ControlAttentionApproval {
		t.Fatalf("codex attention = %q", inbox.Items[0].Attention)
	}

	ag.listErr = errors.New("sidecar down")
	inbox = facade.ListInbox(context.Background())
	if inbox.Sources["antigravity"].Available || inbox.Sources["antigravity"].ErrorCode != "sidecar_unavailable" {
		t.Fatalf("antigravity health = %#v", inbox.Sources["antigravity"])
	}
	if len(inbox.Items) == 0 || inbox.Items[0].Kind != "codex" {
		t.Fatalf("codex items should remain: %#v", inbox.Items)
	}

	ag.listErr = nil
	h.AgentByName("codex").(*controlFakeCodex).readErr = errors.New("daemon down")
	inbox = facade.ListInbox(context.Background())
	if inbox.Sources["codex"].Available || inbox.Sources["codex"].ErrorCode != "daemon_unavailable" {
		t.Fatalf("codex health = %#v", inbox.Sources["codex"])
	}
	foundAG := false
	for _, item := range inbox.Items {
		if item.Kind == "antigravity" && item.ID == "ag-running" {
			foundAG = true
		}
	}
	if !foundAG {
		t.Fatalf("antigravity items missing during codex degradation: %#v", inbox.Items)
	}
}

func messagingKind(kind string) string { return kind }

func TestControlAntigravityAwaitDesktopBusyAndRawSend(t *testing.T) {
	h, _, _ := setupControlHandler(t, nil)
	ag := &controlFakeAG{
		conv: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE", AwaitDesktop: true},
	}
	h.SetAntigravityClient(ag)
	facade := h.ControlFacade()
	snapshot, err := facade.SessionSnapshot(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Attention != ControlAttentionDesktop || !snapshot.AwaitDesktop || snapshot.Respondable {
		t.Fatalf("await_desktop snapshot = %+v", snapshot)
	}
	if snapshot.Capabilities.Respond {
		t.Fatalf("antigravity capabilities = %+v", snapshot.Capabilities)
	}
	if _, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m1"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("await_desktop send err = %v", err)
	}

	ag.mu.Lock()
	ag.conv = antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_RUNNING"}
	ag.mu.Unlock()
	if _, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m1"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("running send err = %v", err)
	}

	ag.mu.Lock()
	ag.conv = antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"}
	ag.baseline = antigravity.Baseline{ActiveTasks: []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}}
	ag.mu.Unlock()
	if _, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m1"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("blocking task send err = %v", err)
	}

	ag.mu.Lock()
	ag.baseline = antigravity.Baseline{FileID: "file-1", Offset: 3}
	observeCount := 0
	ag.observeFn = func(fileID string, offset int64) (antigravity.ObserveResult, error) {
		ag.mu.Lock()
		defer ag.mu.Unlock()
		observeCount++
		if observeCount == 1 {
			return antigravity.ObserveResult{
				Conversation: ag.conv, NextFileID: "file-1", NextOffset: 30,
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "hello", Offset: 3},
					{Kind: antigravity.EventReply, Text: "done", Offset: 20},
				},
			}, nil
		}
		return antigravity.ObserveResult{Conversation: ag.conv, NextFileID: "file-1", NextOffset: 30}, nil
	}
	ag.mu.Unlock()
	result, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m1")
	if err != nil {
		t.Fatalf("idle send err = %v", err)
	}
	if !result.Accepted || result.Action != "send" {
		t.Fatalf("send result = %+v", result)
	}
	duplicate, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m1")
	if err != nil || !duplicate.Duplicate {
		t.Fatalf("duplicate result=%+v err=%v", duplicate, err)
	}
	sent := ag.sentSnapshot()
	if len(sent) != 1 || sent[0] != "hello" {
		t.Fatalf("sent = %#v, want raw unprefixed message once", sent)
	}
	facade.Close()
}

func TestControlAntigravityActiveTasksProtectTerminal(t *testing.T) {
	h, _, _ := setupControlHandler(t, nil)
	ag := &controlFakeAG{conv: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"}, baseline: antigravity.Baseline{FileID: "f1", Offset: 10}}
	release := make(chan struct{})
	ag.observeFn = func(fileID string, offset int64) (antigravity.ObserveResult, error) {
		select {
		case <-release:
			return antigravity.ObserveResult{Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"}, NextFileID: "f1", NextOffset: 20}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
				Events:      []antigravity.Event{{Kind: antigravity.EventProgress, Text: "working", Offset: 10}},
				ActiveTasks: []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}},
			}, nil
		}
	}
	h.SetAntigravityClient(ag)
	facade := h.ControlFacade()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	sawProgress := false
	terminal := false
	deadline := time.After(3 * time.Second)
	for !sawProgress {
		select {
		case event := <-events:
			if event.Type == "turn.progress" {
				sawProgress = true
			}
			if event.Type == "turn.terminal" {
				terminal = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for progress")
		}
	}
	if terminal {
		t.Fatal("non-daemon ActiveTasks must not settle terminal")
	}
	time.Sleep(250 * time.Millisecond)
	select {
	case event := <-events:
		if event.Type == "turn.terminal" {
			t.Fatal("non-daemon ActiveTasks must not settle terminal")
		}
	default:
	}
	close(release)
	deadline = time.After(3 * time.Second)
	for !terminal {
		select {
		case event := <-events:
			if event.Type == "turn.terminal" {
				terminal = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for terminal after tasks cleared")
		}
	}
	facade.Close()
}

func TestControlAntigravityResetRecoversBaseline(t *testing.T) {
	h, _, _ := setupControlHandler(t, nil)
	ag := &controlFakeAG{
		conv:     antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		baseline: antigravity.Baseline{FileID: "f1", Offset: 5},
	}
	ag.observeFn = func(fileID string, offset int64) (antigravity.ObserveResult, error) {
		if fileID == "f1" {
			ag.mu.Lock()
			ag.baseline = antigravity.Baseline{FileID: "f2", Offset: 42, HasHistory: true}
			ag.mu.Unlock()
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f2", NextOffset: 42, Discontinuous: true,
				Events: []antigravity.Event{{Kind: antigravity.EventReply, Text: "after reset", Offset: 42}},
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
			NextFileID:   fileID, NextOffset: offset,
		}, nil
	}
	h.SetAntigravityClient(ag)
	facade := h.ControlFacade()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	sawReset, sawReply := false, false
	deadline := time.After(3 * time.Second)
	for !sawReset || !sawReply {
		select {
		case event := <-events:
			switch event.Type {
			case "sync.reset":
				sawReset = true
			case "turn.reply":
				sawReply = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting reset/reply: reset=%v reply=%v", sawReset, sawReply)
		}
	}
	waitControlUntil(t, 2*time.Second, func() bool {
		calls := ag.observeCallSnapshot()
		if len(calls) < 2 {
			return false
		}
		last := calls[len(calls)-1]
		return last.FileID == "f2" && last.Offset == 42
	})
	facade.Close()
}

func TestControlCodexSendAcceptedWithoutRequestLifecycle(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	runEntered := make(chan context.Context, 1)
	release := make(chan struct{})
	fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
		runEntered <- ctx
		if err := req.OnTurnStarted(req.Runtime.Ref, "turn-1"); err != nil {
			return "", err
		}
		<-release
		return "done", nil
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	resultCh := make(chan struct {
		result SendResult
		err    error
	}, 1)
	go func() {
		result, err := facade.SendMessage(requestCtx, "codex", "thread-1", "hello", "m1")
		resultCh <- struct {
			result SendResult
			err    error
		}{result: result, err: err}
	}()
	var runCtx context.Context
	select {
	case runCtx = <-runEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("RunCodexTurn was not invoked")
	}
	var sendResult struct {
		result SendResult
		err    error
	}
	select {
	case sendResult = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("send did not return after OnTurnStarted")
	}
	if sendResult.err != nil || !sendResult.result.Accepted || sendResult.result.Action != "start" || sendResult.result.TurnID != "turn-1" {
		t.Fatalf("send result=%+v err=%v", sendResult.result, sendResult.err)
	}
	cancelRequest()
	time.Sleep(50 * time.Millisecond)
	if runCtx.Err() != nil {
		t.Fatalf("request cancellation must not cancel service turn context: %v", runCtx.Err())
	}
	close(release)
	sawReply, sawTerminal := false, false
	deadline := time.After(3 * time.Second)
	for !sawReply || !sawTerminal {
		select {
		case event := <-events:
			switch event.Type {
			case "turn.reply":
				sawReply = true
			case "turn.terminal":
				sawTerminal = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting events: reply=%v terminal=%v", sawReply, sawTerminal)
		}
	}
	duplicate, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hello", "m1")
	if err != nil || !duplicate.Duplicate || !duplicate.Accepted {
		t.Fatalf("duplicate result=%+v err=%v", duplicate, err)
	}
	fake.mu.Lock()
	runs := fake.runCalls
	fake.mu.Unlock()
	if runs != 1 {
		t.Fatalf("run calls = %d, want 1", runs)
	}
	facade.Close()
}

func TestControlCodexCapabilitiesInterruptAndInteractions(t *testing.T) {
	fake := &controlFakeCodex{
		state: agent.CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-1"},
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	if err := facade.InterruptCodex(context.Background(), "thread-1", "turn-2"); !errors.Is(err, ErrTurnChanged) {
		t.Fatalf("interrupt mismatch err = %v", err)
	}
	if len(fake.interruptCalls) != 0 {
		t.Fatal("mismatched expectedTurnId must not call upstream interrupt")
	}
	if err := facade.InterruptCodex(context.Background(), "thread-1", "turn-1"); err != nil {
		t.Fatalf("interrupt err = %v", err)
	}
	if len(fake.interruptCalls) != 1 || fake.interruptCalls[0] != "turn-1" {
		t.Fatalf("interrupt calls = %#v", fake.interruptCalls)
	}

	fake.mu.Lock()
	fake.uncontrollable = true
	fake.state = agent.CodexThreadState{ThreadID: "thread-1"}
	fake.mu.Unlock()
	snapshot, err := facade.SessionSnapshot(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Capabilities.Send || snapshot.Capabilities.Interrupt || snapshot.Capabilities.Respond ||
		snapshot.Capabilities.Reason != "runtime_not_controllable" {
		t.Fatalf("uncontrolled capabilities = %+v", snapshot.Capabilities)
	}
	if _, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "m1"); !errors.Is(err, ErrRuntimeNotControllable) {
		t.Fatalf("uncontrolled send err = %v", err)
	}
	if err := facade.InterruptCodex(context.Background(), "thread-1", "turn-1"); !errors.Is(err, ErrRuntimeNotControllable) {
		t.Fatalf("uncontrolled interrupt err = %v", err)
	}
}

func TestCodexApprovalAndUserInputSingleResolutionBroadcast(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	_, events1, unsubscribe1, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe1()
	_, events2, unsubscribe2, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe2()

	session := facade.session(controlSessionKey{Kind: ControlKindCodex, ID: "thread-1"})
	handler := facade.codexApprovalHandler(session)
	decisionCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		decision, err := handler(context.Background(), agent.ApprovalRequest{
			RequestID: "req-1",
			Options:   []agent.ApprovalOption{{ID: "allow", Name: "Allow"}, {ID: "deny", Name: "Deny"}},
		})
		decisionCh <- decision
		errCh <- err
	}()
	var interactionID string
	deadline := time.After(2 * time.Second)
	for interactionID == "" {
		select {
		case event := <-events1:
			if event.Type == "interaction.pending" {
				interaction, ok := event.Data.(Interaction)
				if !ok {
					t.Fatalf("pending event data = %#v", event.Data)
				}
				interactionID = interaction.ID
			}
		case <-deadline:
			t.Fatal("timed out waiting interaction.pending")
		}
	}
	// Drain second subscriber pending event.
	if event := nextControlEvent(t, events2, time.Second); event.Type != "interaction.pending" {
		t.Fatalf("subscriber2 first event = %q", event.Type)
	}
	if err := facade.RespondInteraction(context.Background(), "thread-1", interactionID, InteractionResponse{OptionID: "allow"}); err != nil {
		t.Fatalf("RespondInteraction err = %v", err)
	}
	if decision := <-decisionCh; decision != "allow" {
		t.Fatalf("decision = %q", decision)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("approval handler err = %v", err)
	}
	if err := facade.RespondInteraction(context.Background(), "thread-1", interactionID, InteractionResponse{OptionID: "allow"}); !errors.Is(err, ErrInteractionResolved) {
		t.Fatalf("duplicate interaction err = %v", err)
	}
	for index, events := range []<-chan SessionEvent{events1, events2} {
		event := nextControlEvent(t, events, time.Second)
		if event.Type != "interaction.resolved" {
			t.Fatalf("subscriber%d event = %q, want interaction.resolved", index+1, event.Type)
		}
		data, _ := event.Data.(map[string]any)
		if data["interactionId"] != interactionID {
			t.Fatalf("resolved data = %#v", event.Data)
		}
	}

	// External resolution clears pending and broadcasts without auto-deny.
	resolution := &controlTestResolution{done: make(chan struct{})}
	resolvedCh := make(chan error, 1)
	go func() {
		_, err := handler(context.Background(), agent.ApprovalRequest{
			RequestID: "req-2", Options: []agent.ApprovalOption{{ID: "allow", Name: "Allow"}},
			Resolution: resolution,
		})
		resolvedCh <- err
	}()
	var externalID string
	deadline = time.After(2 * time.Second)
	for externalID == "" {
		select {
		case event := <-events1:
			if event.Type == "interaction.pending" {
				externalID = event.Data.(Interaction).ID
			}
		case <-deadline:
			t.Fatal("timed out waiting external pending interaction")
		}
	}
	close(resolution.done)
	select {
	case err := <-resolvedCh:
		if !errors.Is(err, agent.ErrCodexInteractionResolvedExternally) {
			t.Fatalf("external resolution handler err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("external resolution did not unblock handler")
	}
	event := nextControlEvent(t, events1, time.Second)
	if event.Type != "interaction.resolved" {
		t.Fatalf("external event = %q", event.Type)
	}

	// Structured user input.
	inputHandler := facade.codexUserInputHandler(session)
	answerCh := make(chan agent.UserInputAnswers, 1)
	inputErr := make(chan error, 1)
	go func() {
		answers, err := inputHandler(context.Background(), agent.UserInputRequest{
			RequestID: "req-3",
			Questions: []agent.UserInputQuestion{{ID: "q1", Prompt: "选择", Options: []agent.UserInputOption{{Label: "A"}, {Label: "B"}}}},
		})
		answerCh <- answers
		inputErr <- err
	}()
	var inputID string
	deadline = time.After(2 * time.Second)
	for inputID == "" {
		select {
		case event := <-events1:
			if event.Type == "interaction.pending" {
				interaction := event.Data.(Interaction)
				if interaction.Kind == "user_input" {
					inputID = interaction.ID
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting user_input interaction")
		}
	}
	if err := facade.RespondInteraction(context.Background(), "thread-1", inputID,
		InteractionResponse{Answers: map[string][]string{"q1": {"A"}}}); err != nil {
		t.Fatalf("user input response err = %v", err)
	}
	if answers := <-answerCh; len(answers["q1"]) != 1 || answers["q1"][0] != "A" {
		t.Fatalf("answers = %#v", answers)
	}
	if err := <-inputErr; err != nil {
		t.Fatalf("user input handler err = %v", err)
	}
	facade.Close()
}

type controlTestResolution struct {
	done chan struct{}
}

func (r *controlTestResolution) Done() <-chan struct{} { return r.done }
func (r *controlTestResolution) Err() error            { return nil }

func TestMobileCodexReferencePreventsFeishuUnsubscribe(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	h, workspace, _ := setupControlHandler(t, fake)
	release := h.RetainMobileCodexThreadReference("thread-1")
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	attempted, err := h.unsubscribeCodexThreadIfUnusedLocked(ctx, fake, "thread-1", 0, "")
	if err != nil || attempted {
		t.Fatalf("unsubscribeCodexThreadIfUnusedLocked attempted=%v err=%v, want retained", attempted, err)
	}
	if len(fake.unsubscribe) != 0 {
		t.Fatalf("upstream unsubscribe calls = %#v", fake.unsubscribe)
	}

	// Switching Feishu route away must also retain mobile-observed thread.
	previous := codexRemoteSelectionSnapshot{
		TargetThreadID: "thread-1",
		Binding: codexSessionBinding{
			ActiveWorkspace: workspace,
			Workspaces: map[string]codexWorkspaceSession{
				workspace: {ThreadID: "thread-1"},
			},
		},
	}
	result := h.unsubscribePreviousCodexThread(codexSessionAcquireResult{}, codexSessionAcquireRequest{
		ctx: ctx, agent: fake, route: codexConversationRoute{workspaceRoot: workspace, threadID: "thread-2"},
	}, previous)
	if !result.handoffReleaseRetained || result.handoffReleaseAttempted {
		t.Fatalf("handoff release result = %+v", result)
	}
	if len(fake.unsubscribe) != 0 {
		t.Fatalf("switch unsubscribe calls = %#v", fake.unsubscribe)
	}

	// ControlFacade subscription owns the reference and releases it after disconnect.
	h2, _, _ := setupControlHandler(t, fake)
	facade := h2.ControlFacade()
	_, _, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if !h2.HasMobileCodexThreadReference("thread-1") {
		t.Fatal("codex subscription must retain mobile reference")
	}
	unsubscribe()
	waitControlUntil(t, 2*time.Second, func() bool {
		return !h2.HasMobileCodexThreadReference("thread-1")
	})
	facade.Close()
}

func TestCodexObserverStreamsExternalTurnAndInterrupt(t *testing.T) {
	fake := &controlFakeCodex{
		state: agent.CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-1"},
	}
	watchStarted := make(chan struct{}, 1)
	fake.runFn = nil
	// Watch uses controlFakeCodex.WatchCodexThread which blocks until context cancel.
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	deadline := time.After(2 * time.Second)
	sawProgress := false
	for !sawProgress {
		select {
		case event := <-events:
			if event.Type == "turn.progress" {
				sawProgress = true
			}
		case <-deadline:
			t.Fatal("timed out waiting codex observer progress")
		}
	}
	select {
	case watchStarted <- struct{}{}:
	default:
	}
	fake.mu.Lock()
	watchCalls := fake.watchCalls
	fake.mu.Unlock()
	if watchCalls == 0 {
		t.Fatal("codex active turn watcher was not started")
	}
	fake.mu.Lock()
	fake.state = agent.CodexThreadState{ThreadID: "thread-1", Active: true, ActiveTurnID: "turn-2"}
	fake.mu.Unlock()
	if err := facade.InterruptCodex(context.Background(), "thread-1", "turn-2"); err != nil {
		t.Fatalf("interrupt active observer turn err = %v", err)
	}
	facade.Close()
}

func TestControlAntigravityRecentMessagesToolProgressAndStartedText(t *testing.T) {
	h, _, _ := setupControlHandler(t, nil)
	ag := &controlFakeAG{
		conv: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_RUNNING"},
		baseline: antigravity.Baseline{
			FileID: "f1", Offset: 10, LatestReply: "旧答",
			RecentMessages: []antigravity.TranscriptMessage{
				{Role: "user", Text: "旧问", Offset: 1},
				{Role: "assistant", Text: "旧答", Offset: 5},
			},
		},
	}
	h.SetAntigravityClient(ag)
	facade := h.ControlFacade()
	snapshot, err := facade.SessionSnapshot(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Role != "user" || snapshot.Messages[0].Text != "旧问" ||
		snapshot.Messages[1].Role != "assistant" || snapshot.Messages[1].Text != "旧答" {
		t.Fatalf("snapshot messages = %+v", snapshot.Messages)
	}
	if snapshot.LatestReply != "旧答" {
		t.Fatalf("latest reply = %q, want 旧答", snapshot.LatestReply)
	}

	session := facade.session(controlSessionKey{Kind: ControlKindAntigravity, ID: "conv-a"})
	subscriber := &sessionSubscriber{events: make(chan SessionEvent, 64)}
	session.mu.Lock()
	session.nextSubscriber = 1
	session.subscribers[1] = subscriber
	session.mu.Unlock()
	state := facade.applyAntigravityObserve(session, antigravity.ObserveResult{
		Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_RUNNING"},
		NextFileID:   "f1",
		NextOffset:   40,
		Events: []antigravity.Event{
			{Kind: antigravity.EventTurnInput, Text: "新问题", Offset: 11},
			{Kind: antigravity.EventTool, Tool: "read_file", Offset: 12},
			{Kind: antigravity.EventTool, Tool: "read_file", Offset: 13},
			{Kind: antigravity.EventTool, Tool: "run_command", Offset: 14},
			{Kind: antigravity.EventTool, Tool: "bad tool; rm -rf /", Offset: 15},
			{Kind: antigravity.EventReply, Text: "新回答", Offset: 20},
		},
	})
	if state.terminal {
		t.Fatal("running observe must not be terminal")
	}
	var (
		startedText string
		progress    []string
		replyText   string
	)
	for {
		select {
		case event := <-subscriber.events:
			data, _ := event.Data.(map[string]any)
			switch event.Type {
			case "turn.started":
				startedText, _ = data["text"].(string)
			case "turn.progress":
				if text, _ := data["text"].(string); text != "" {
					progress = append(progress, text)
				}
			case "turn.reply":
				replyText, _ = data["text"].(string)
			}
			continue
		default:
		}
		break
	}
	if startedText != "新问题" {
		t.Fatalf("turn.started text = %q, want 新问题", startedText)
	}
	if replyText != "新回答" {
		t.Fatalf("turn.reply text = %q, want 新回答", replyText)
	}
	wantProgress := []string{"正在读取文件", "正在执行命令"}
	if strings.Join(progress, "|") != strings.Join(wantProgress, "|") {
		t.Fatalf("progress = %#v, want %#v", progress, wantProgress)
	}
	session.mu.Lock()
	updated := copySessionMessages(session.snapshot.Messages)
	session.mu.Unlock()
	if len(updated) != 4 {
		t.Fatalf("updated messages = %+v, want 4", updated)
	}
	if updated[2].Role != "user" || updated[2].Text != "新问题" ||
		updated[3].Role != "assistant" || updated[3].Text != "新回答" {
		t.Fatalf("updated tail = %+v", updated[2:])
	}

	for _, test := range []struct {
		tool string
		want string
	}{
		{"read_file", "正在读取文件"},
		{"view_file_outline", "正在读取文件"},
		{"multi_replace_file_content", "正在修改文件"},
		{"run_command", "正在执行命令"},
		{"grep_search", "正在检索代码"},
		{"read_url_content", "正在查阅资料"},
		{"call_mcp_tool", "正在调用协作工具"},
		{"custom_tool", "正在执行：custom_tool"},
		{"", ""},
		{"bad tool", ""},
	} {
		if got := antigravityToolProgressText(test.tool); got != test.want {
			t.Fatalf("tool progress text(%q) = %q, want %q", test.tool, got, test.want)
		}
	}
	facade.Close()
}

func TestControlCodexRecentMessagesMapAndFinishWatchUpsert(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{
		ThreadID: "thread-1",
		RecentMessages: []agent.CodexThreadMessage{
			{ID: "u1", Role: "user", Text: "问题", TurnID: "turn-1"},
			{ID: "a1", Role: "assistant", Text: "回答", TurnID: "turn-1"},
		},
	}}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	snapshot, err := facade.SessionSnapshot(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Role != "user" || snapshot.Messages[0].Text != "问题" ||
		snapshot.Messages[1].Role != "assistant" || snapshot.Messages[1].Text != "回答" ||
		snapshot.Messages[1].TurnID != "turn-1" {
		t.Fatalf("codex snapshot messages = %+v", snapshot.Messages)
	}

	session := facade.session(controlSessionKey{Kind: ControlKindCodex, ID: "thread-1"})
	session.mu.Lock()
	session.snapshot = SessionSnapshot{
		Kind: ControlKindCodex, ID: "thread-1", State: ControlStateRunning,
		Messages: []SessionMessage{{ID: "u2", Role: "user", Text: "新问题", TurnID: "turn-2"}},
	}
	session.mu.Unlock()
	facade.finishCodexWatch(session, "turn-2", codexWatchOutcome{text: "新回答"})
	session.mu.Lock()
	updated := copySessionMessages(session.snapshot.Messages)
	session.mu.Unlock()
	if len(updated) != 2 || updated[1].Role != "assistant" || updated[1].Text != "新回答" || updated[1].TurnID != "turn-2" {
		t.Fatalf("updated codex messages = %+v", updated)
	}
	facade.Close()
}

type controlHistoryFakeCodex struct {
	*controlFakeCodex
	historyMu    sync.Mutex
	history      []agent.CodexThreadMessage
	historyErr   error
	historyCalls int
	maxTurns     []int
}

func (f *controlHistoryFakeCodex) ReadCodexThreadRecentMessages(
	_ context.Context,
	_ string,
	_ string,
	maxTurns int,
) ([]agent.CodexThreadMessage, error) {
	f.historyMu.Lock()
	defer f.historyMu.Unlock()
	f.historyCalls++
	f.maxTurns = append(f.maxTurns, maxTurns)
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	return append([]agent.CodexThreadMessage(nil), f.history...), nil
}

func (f *controlHistoryFakeCodex) historySnapshot() (int, []int) {
	f.historyMu.Lock()
	defer f.historyMu.Unlock()
	return f.historyCalls, append([]int(nil), f.maxTurns...)
}

func TestControlCodexSnapshotLoadsMultiTurnHistoryAndMergesLatestRefresh(t *testing.T) {
	base := &controlFakeCodex{state: agent.CodexThreadState{
		ThreadID: "thread-1",
		RecentMessages: []agent.CodexThreadMessage{
			{ID: "u3", Role: "user", Text: "问3", TurnID: "turn-3"},
			{ID: "a3", Role: "assistant", Text: "答3", TurnID: "turn-3"},
		},
	}}
	fake := &controlHistoryFakeCodex{
		controlFakeCodex: base,
		history: []agent.CodexThreadMessage{
			{ID: "u1", Role: "user", Text: "问1", TurnID: "turn-1"},
			{ID: "a1", Role: "assistant", Text: "答1", TurnID: "turn-1"},
			{ID: "u2", Role: "user", Text: "问2", TurnID: "turn-2"},
			{ID: "a2", Role: "assistant", Text: "答2", TurnID: "turn-2"},
			{ID: "u3", Role: "user", Text: "问3", TurnID: "turn-3"},
			{ID: "a3", Role: "assistant", Text: "答3", TurnID: "turn-3"},
		},
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	snapshot, err := facade.SessionSnapshot(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 6 ||
		snapshot.Messages[0].Text != "问1" ||
		snapshot.Messages[len(snapshot.Messages)-1].Text != "答3" {
		t.Fatalf("initial messages = %+v, want 3 turns", snapshot.Messages)
	}
	calls, turns := fake.historySnapshot()
	if calls != 1 || len(turns) != 1 || turns[0] != 10 {
		t.Fatalf("history calls=%d maxTurns=%v, want one call with 10", calls, turns)
	}

	base.mu.Lock()
	base.state = agent.CodexThreadState{
		ThreadID: "thread-1",
		RecentMessages: []agent.CodexThreadMessage{
			{ID: "u3", Role: "user", Text: "问3", TurnID: "turn-3"},
			{ID: "", Role: "assistant", Text: "答3-更新", TurnID: "turn-3"},
		},
	}
	base.mu.Unlock()
	snapshot, err = facade.SessionSnapshot(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 6 {
		t.Fatalf("refreshed messages = %+v, want earlier history preserved without duplicates", snapshot.Messages)
	}
	if snapshot.Messages[0].Text != "问1" || snapshot.Messages[3].Text != "答2" ||
		snapshot.Messages[5].Text != "答3-更新" {
		t.Fatalf("refreshed order = %+v", snapshot.Messages)
	}
	calls, _ = fake.historySnapshot()
	if calls != 1 {
		t.Fatalf("history calls=%d after refresh, want history bootstrap only once", calls)
	}
	facade.Close()
}

func TestControlCodexSnapshotHistoryReadFailureFallsBackToStateMessages(t *testing.T) {
	base := &controlFakeCodex{state: agent.CodexThreadState{
		ThreadID: "thread-1",
		RecentMessages: []agent.CodexThreadMessage{
			{ID: "u1", Role: "user", Text: "问1", TurnID: "turn-1"},
			{ID: "a1", Role: "assistant", Text: "答1", TurnID: "turn-1"},
		},
	}}
	fake := &controlHistoryFakeCodex{
		controlFakeCodex: base,
		historyErr:       errors.New("history unavailable"),
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	snapshot, err := facade.SessionSnapshot(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatalf("SessionSnapshot() error=%v, want graceful fallback", err)
	}
	if len(snapshot.Messages) != 2 ||
		snapshot.Messages[0].Text != "问1" ||
		snapshot.Messages[1].Text != "答1" {
		t.Fatalf("fallback messages = %+v, want state.RecentMessages", snapshot.Messages)
	}
	facade.Close()
}
