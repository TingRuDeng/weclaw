package messaging

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/TingRuDeng/weclaw/platform"
)

func TestCodexConcurrentClientMessageIDDeduplicates(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	runEntered := make(chan struct{}, 1)
	beforeAccept := make(chan struct{})
	afterAccept := make(chan struct{})
	fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
		select {
		case runEntered <- struct{}{}:
		default:
		}
		<-beforeAccept
		if err := req.OnTurnStarted(req.Runtime.Ref, "turn-1"); err != nil {
			return "", err
		}
		<-afterAccept
		return "done", nil
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	defer facade.Close()

	type result struct {
		value SendResult
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			value, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hello", "same-client-id")
			results <- result{value: value, err: err}
		}()
	}
	close(start)
	select {
	case <-runEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("RunCodexTurn was not entered")
	}
	time.Sleep(80 * time.Millisecond)
	close(beforeAccept)
	first := <-results
	second := <-results
	close(afterAccept)
	if first.err != nil || second.err != nil {
		t.Fatalf("errors = %v / %v", first.err, second.err)
	}
	if first.value != second.value || !first.value.Accepted || first.value.TurnID != "turn-1" {
		t.Fatalf("results = %+v / %+v, want identical accepted result", first.value, second.value)
	}
	fake.mu.Lock()
	runs := fake.runCalls
	fake.mu.Unlock()
	if runs != 1 {
		t.Fatalf("RunCodexTurn calls = %d, want 1", runs)
	}
}

func TestCodexAcceptTimeoutMarksDeliveryUnknownAndQuickCompletionStable(t *testing.T) {
	oldTimeout := controlCodexAcceptTimeout
	controlCodexAcceptTimeout = 60 * time.Millisecond
	defer func() { controlCodexAcceptTimeout = oldTimeout }()

	t.Run("timeout retains delivery_unknown", func(t *testing.T) {
		fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
		release := make(chan struct{})
		fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
			<-release
			return "", ctx.Err()
		}
		h, _, _ := setupControlHandler(t, fake)
		facade := h.ControlFacade()
		defer facade.Close()
		start := time.Now()
		if _, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "timeout-id"); !errors.Is(err, ErrDeliveryUnknown) {
			t.Fatalf("timeout send err = %v, want ErrDeliveryUnknown", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
		if _, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "timeout-id"); !errors.Is(err, ErrDeliveryUnknown) {
			t.Fatalf("duplicate timeout send err = %v, want ErrDeliveryUnknown", err)
		}
		fake.mu.Lock()
		runs := fake.runCalls
		fake.mu.Unlock()
		if runs != 1 {
			t.Fatalf("RunCodexTurn calls = %d, want no auto resend", runs)
		}
		close(release)
	})

	t.Run("fast synchronous completion returns accepted", func(t *testing.T) {
		fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
		fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
			if err := req.OnTurnStarted(req.Runtime.Ref, "turn-fast"); err != nil {
				return "", err
			}
			return "done", nil
		}
		h, _, _ := setupControlHandler(t, fake)
		facade := h.ControlFacade()
		defer facade.Close()
		for index := 0; index < 5; index++ {
			result, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "fast-"+string(rune('a'+index)))
			if err != nil || !result.Accepted || result.TurnID != "turn-fast" {
				t.Fatalf("fast result[%d]=%+v err=%v", index, result, err)
			}
		}
	})
}

func TestCodexExplicitRejectionRemovesInflightForRetry(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	var mu sync.Mutex
	calls := 0
	fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			return "", agent.ErrCodexRuntimeUnavailable
		}
		if err := req.OnTurnStarted(req.Runtime.Ref, "turn-2"); err != nil {
			return "", err
		}
		return "ok", nil
	}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	defer facade.Close()
	if _, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "retry-id"); !errors.Is(err, ErrControlDaemonUnavailable) {
		t.Fatalf("explicit rejection err = %v, want daemon unavailable", err)
	}
	result, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi again", "retry-id")
	if err != nil || !result.Accepted || result.TurnID != "turn-2" {
		t.Fatalf("retry result=%+v err=%v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("RunCodexTurn calls = %d, want 2 after explicit rejection", calls)
	}
}

func TestMobileActiveTasksJoinDrainAndCount(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
		fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
			if err := req.OnTurnStarted(req.Runtime.Ref, "turn-1"); err != nil {
				return "", err
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		h, _, _ := setupControlHandler(t, fake)
		ag := &controlFakeAG{conv: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"}}
		h.SetAntigravityClient(ag)
		facade := h.ControlFacade()
		defer facade.Close()
		result, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hi", "drain-codex")
		if err != nil || !result.Accepted {
			t.Fatalf("send result=%+v err=%v", result, err)
		}
		if h.ActiveTaskCount() == 0 {
			t.Fatal("ActiveTaskCount()=0 while mobile Codex task is running")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		drainResult, err := h.Drain(ctx, true)
		if err != nil || drainResult.RemainingTasks != 0 {
			t.Fatalf("Drain result=%+v err=%v", drainResult, err)
		}
		if h.ActiveTaskCount() != 0 {
			t.Fatalf("ActiveTaskCount()=%d after drain", h.ActiveTaskCount())
		}
		if _, err := facade.SendMessage(context.Background(), "codex", "thread-1", "new", "drain-new-codex"); !errors.Is(err, ErrControlRuntimeDraining) {
			t.Fatalf("draining Codex send err = %v", err)
		}
		if _, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "new", "drain-new-ag"); !errors.Is(err, ErrControlRuntimeDraining) {
			t.Fatalf("draining Antigravity send err = %v", err)
		}
		h.CancelDrain()
	})

	t.Run("antigravity", func(t *testing.T) {
		h := NewHandler(nil, nil)
		ag := &controlFakeAG{
			conv:     antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
			baseline: antigravity.Baseline{FileID: "f1", Offset: 1},
		}
		h.SetAntigravityClient(ag)
		facade := h.ControlFacade()
		defer facade.Close()
		result, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hi", "drain-ag")
		if err != nil || !result.Accepted {
			t.Fatalf("AG send result=%+v err=%v", result, err)
		}
		if h.ActiveTaskCount() == 0 {
			t.Fatal("ActiveTaskCount()=0 while mobile Antigravity task is running")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		drainResult, err := h.Drain(ctx, true)
		if err != nil || drainResult.RemainingTasks != 0 {
			t.Fatalf("AG Drain result=%+v err=%v", drainResult, err)
		}
		if h.ActiveTaskCount() != 0 {
			t.Fatalf("ActiveTaskCount()=%d after AG drain", h.ActiveTaskCount())
		}
		if _, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "new", "drain-new-ag2"); !errors.Is(err, ErrControlRuntimeDraining) {
			t.Fatalf("draining Antigravity send err = %v", err)
		}
		h.CancelDrain()
	})
}

func TestInteractionSubmitWaitsForBrokerResultAndRetries(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	defer facade.Close()
	session := facade.session(controlSessionKey{Kind: ControlKindCodex, ID: "thread-1"})
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	submitEntered := make(chan struct{}, 1)
	submitResult := make(chan error, 1)
	var submitCalls int
	var submitMu sync.Mutex
	submit := func(ctx context.Context, option string) error {
		submitMu.Lock()
		submitCalls++
		call := submitCalls
		submitMu.Unlock()
		if call == 1 {
			submitEntered <- struct{}{}
			return <-submitResult
		}
		return nil
	}
	handler := facade.codexApprovalHandler(session)
	decisionCh := make(chan string, 1)
	handlerErr := make(chan error, 1)
	go func() {
		decision, err := handler(context.Background(), agent.ApprovalRequest{
			RequestID: "req-rework", Options: []agent.ApprovalOption{{ID: "allow", Name: "Allow"}}, Submit: submit,
		})
		decisionCh <- decision
		handlerErr <- err
	}()
	interactionID := waitForInteractionID(t, events, "approval")
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- facade.RespondInteraction(context.Background(), "thread-1", interactionID, InteractionResponse{OptionID: "allow"})
	}()
	select {
	case <-submitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("interaction submit was not entered")
	}
	if err := facade.RespondInteraction(context.Background(), "thread-1", interactionID, InteractionResponse{OptionID: "allow"}); !errors.Is(err, ErrInteractionResolved) {
		t.Fatalf("concurrent resolve err = %v, want ErrInteractionResolved", err)
	}
	submitResult <- errors.New("responder failed")
	if err := <-firstResult; !errors.Is(err, ErrInteractionSubmitFailed) {
		t.Fatalf("failed submit err = %v, want ErrInteractionSubmitFailed", err)
	}
	session.mu.Lock()
	pendingAfterFailure := session.interactions[interactionID] != nil
	session.mu.Unlock()
	if !pendingAfterFailure {
		t.Fatal("failed responder must keep interaction pending for retry")
	}
	if err := facade.RespondInteraction(context.Background(), "thread-1", interactionID, InteractionResponse{OptionID: "allow"}); err != nil {
		t.Fatalf("retry submit err = %v", err)
	}
	if decision := <-decisionCh; decision != "allow" {
		t.Fatalf("decision = %q", decision)
	}
	if err := <-handlerErr; err != nil {
		t.Fatalf("handler err = %v", err)
	}
	event := nextControlEvent(t, events, time.Second)
	if event.Type != "interaction.resolved" || event.Data.(map[string]any)["status"] != "resolved" {
		t.Fatalf("resolved event = %#v", event)
	}

	// Another frontend wins the broker race: mobile gets conflict and pending is removed.
	externalSubmit := func(context.Context, string) error { return agent.ErrCodexInteractionResolvedExternally }
	extDecision := make(chan string, 1)
	extErr := make(chan error, 1)
	go func() {
		decision, err := handler(context.Background(), agent.ApprovalRequest{
			RequestID: "req-external", Options: []agent.ApprovalOption{{ID: "allow", Name: "Allow"}}, Submit: externalSubmit,
		})
		extDecision <- decision
		extErr <- err
	}()
	externalID := waitForInteractionID(t, events, "approval")
	if err := facade.RespondInteraction(context.Background(), "thread-1", externalID, InteractionResponse{OptionID: "allow"}); !errors.Is(err, ErrInteractionResolved) {
		t.Fatalf("external race err = %v, want ErrInteractionResolved", err)
	}
	if err := <-extErr; !errors.Is(err, agent.ErrCodexInteractionResolvedExternally) {
		t.Fatalf("external handler err = %v", err)
	}
	<-extDecision
	session.mu.Lock()
	pendingAfterExternal := session.interactions[externalID] != nil
	session.mu.Unlock()
	if pendingAfterExternal {
		t.Fatal("external resolution must remove mobile pending interaction")
	}
}

func waitForInteractionID(t *testing.T, events <-chan SessionEvent, kind string) string {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Type != "interaction.pending" {
				continue
			}
			interaction := event.Data.(Interaction)
			if interaction.Kind == kind {
				return interaction.ID
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s interaction", kind)
		}
	}
}

type serialAntigravityClient struct {
	mu            sync.Mutex
	conv          antigravity.Conversation
	baseline      antigravity.Baseline
	sent          []string
	activeGets    int
	maxActiveGets int
	getDelay      time.Duration
}

func (f *serialAntigravityClient) Health(context.Context) (antigravity.Health, error) {
	return antigravity.Health{Status: "ok"}, nil
}
func (f *serialAntigravityClient) ListConversations(context.Context) ([]antigravity.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []antigravity.Conversation{f.conv}, nil
}
func (f *serialAntigravityClient) GetConversation(_ context.Context, _ string) (antigravity.Conversation, antigravity.Baseline, error) {
	f.mu.Lock()
	f.activeGets++
	if f.activeGets > f.maxActiveGets {
		f.maxActiveGets = f.activeGets
	}
	conv, baseline, delay := f.conv, f.baseline, f.getDelay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	f.activeGets--
	resultConv, resultBaseline := conv, baseline
	f.mu.Unlock()
	return resultConv, resultBaseline, nil
}
func (f *serialAntigravityClient) CreateConversation(context.Context, antigravity.CreateConversationRequest) (antigravity.Conversation, antigravity.Baseline, error) {
	return f.conv, f.baseline, nil
}
func (f *serialAntigravityClient) SendMessage(_ context.Context, _ string, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, content)
	f.conv.RunState = "RUN_STATE_RUNNING"
	return nil
}
func (f *serialAntigravityClient) Observe(context.Context, string, string, int64) (antigravity.ObserveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return antigravity.ObserveResult{Conversation: f.conv, NextFileID: "f1", NextOffset: 1}, nil
}

func TestAntigravitySharedConversationLockSerializesMobileAndFeishu(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	client := &serialAntigravityClient{
		conv:     antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		baseline: antigravity.Baseline{FileID: "f1", Offset: 1, HasHistory: true},
		getDelay: 120 * time.Millisecond,
	}
	h := NewHandler(nil, nil)
	h.SetAntigravityClient(client)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	h.installAntigravityBinding(msg, route, reply, client.conv, client.baseline)
	defer h.StopAntigravityObservers()
	facade := h.ControlFacade()
	defer facade.Close()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		h.dispatchParsedAgentMessage(platformMessageRuntime{
			ctx: context.Background(), msg: msg, reply: reply, routeUserID: route, text: "from feishu",
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, _ = facade.SendMessage(context.Background(), "antigravity", "conv-a", "from mobile", "m-lock")
	}()
	close(start)
	wg.Wait()
	client.mu.Lock()
	sent := append([]string(nil), client.sent...)
	maxActive := client.maxActiveGets
	client.mu.Unlock()
	if maxActive != 1 {
		t.Fatalf("max concurrent GetConversation = %d, want serialized access", maxActive)
	}
	if len(sent) != 1 {
		t.Fatalf("sent = %#v, want exactly one accepted sender", sent)
	}
}

type scriptedAntigravityClient struct {
	mu              sync.Mutex
	getCalls        int
	initial         antigravity.Conversation
	initialBaseline antigravity.Baseline
	resetConv       antigravity.Conversation
	resetBaseline   antigravity.Baseline
	observeResults  []antigravity.ObserveResult
	observeGate     <-chan struct{}
	sent            []string
}

func (f *scriptedAntigravityClient) Health(context.Context) (antigravity.Health, error) {
	return antigravity.Health{Status: "ok"}, nil
}
func (f *scriptedAntigravityClient) ListConversations(context.Context) ([]antigravity.Conversation, error) {
	return []antigravity.Conversation{f.initial}, nil
}
func (f *scriptedAntigravityClient) GetConversation(_ context.Context, _ string) (antigravity.Conversation, antigravity.Baseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.getCalls <= 2 {
		return f.initial, f.initialBaseline, nil
	}
	return f.resetConv, f.resetBaseline, nil
}
func (f *scriptedAntigravityClient) CreateConversation(context.Context, antigravity.CreateConversationRequest) (antigravity.Conversation, antigravity.Baseline, error) {
	return f.initial, f.initialBaseline, nil
}
func (f *scriptedAntigravityClient) SendMessage(_ context.Context, _ string, content string) error {
	f.mu.Lock()
	f.sent = append(f.sent, content)
	f.mu.Unlock()
	return nil
}
func (f *scriptedAntigravityClient) Observe(context.Context, string, string, int64) (antigravity.ObserveResult, error) {
	f.mu.Lock()
	gate := f.observeGate
	if len(f.observeResults) > 0 {
		result := f.observeResults[0]
		f.observeResults = f.observeResults[1:]
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		return result, nil
	}
	result := antigravity.ObserveResult{Conversation: f.resetConv, NextFileID: f.resetBaseline.FileID, NextOffset: f.resetBaseline.Offset}
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return result, nil
}

func TestAntigravityResetEmptyReleasesMobileActiveAndClearsReply(t *testing.T) {
	gate := make(chan struct{})
	client := &scriptedAntigravityClient{
		initial:         antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		initialBaseline: antigravity.Baseline{FileID: "f1", Offset: 5, LatestReply: "old"},
		resetConv:       antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		resetBaseline:   antigravity.Baseline{FileID: "f2", Offset: 0},
		observeResults: []antigravity.ObserveResult{{
			Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f2", NextOffset: 0, Discontinuous: true,
		}},
		observeGate: gate,
	}
	h := NewHandler(nil, nil)
	h.SetAntigravityClient(client)
	facade := h.ControlFacade()
	defer facade.Close()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	result, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "hello", "m-reset")
	if err != nil || !result.Accepted {
		t.Fatalf("send result=%+v err=%v", result, err)
	}
	close(gate)
	deadline := time.After(3 * time.Second)
	sawReset := false
	for !sawReset {
		select {
		case event := <-events:
			if event.Type == "sync.reset" {
				data, _ := event.Data.(map[string]any)
				if data["unconfirmed"] != true {
					t.Fatalf("reset data = %#v, want unconfirmed", event.Data)
				}
				sawReset = true
			}
		case <-deadline:
			t.Fatal("timed out waiting sync.reset")
		}
	}
	session := facade.session(controlSessionKey{Kind: ControlKindAntigravity, ID: "conv-a"})
	waitControlUntil(t, 2*time.Second, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return !session.mobileActive && session.agLatestReply == ""
	})
	snapshot, err := facade.SessionSnapshot(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.LatestReply != "" {
		t.Fatalf("reset snapshot LatestReply=%q, want cleared", snapshot.LatestReply)
	}
	client.mu.Lock()
	client.resetConv.RunState = "RUN_STATE_IDLE"
	client.mu.Unlock()
	if result, err := facade.SendMessage(context.Background(), "antigravity", "conv-a", "again", "m-reset-2"); err != nil || !result.Accepted {
		t.Fatalf("resend after empty reset result=%+v err=%v", result, err)
	}
}

func TestAntigravityCancelledTurnDoesNotReusePreviousReply(t *testing.T) {
	client := &scriptedAntigravityClient{
		initial:         antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
		initialBaseline: antigravity.Baseline{FileID: "f1", Offset: 0},
		observeResults: []antigravity.ObserveResult{
			{
				Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 10,
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "old", Offset: 0},
					{Kind: antigravity.EventReply, Text: "old reply", Offset: 5},
				},
			},
			{
				Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_CANCELLING"},
				NextFileID:   "f1", NextOffset: 20,
				Events: []antigravity.Event{{Kind: antigravity.EventTurnInput, Text: "new", Offset: 15}},
			},
			{
				Conversation: antigravity.Conversation{ID: "conv-a", RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 30,
			},
		},
	}
	h := NewHandler(nil, nil)
	h.SetAntigravityClient(client)
	facade := h.ControlFacade()
	defer facade.Close()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "antigravity", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	var terminals []map[string]any
	deadline := time.After(4 * time.Second)
	for len(terminals) < 2 {
		select {
		case event := <-events:
			if event.Type == "turn.terminal" {
				terminals = append(terminals, event.Data.(map[string]any))
			}
		case <-deadline:
			t.Fatalf("timed out waiting two terminals: %#v", terminals)
		}
	}
	if terminals[0]["reply"] != "old reply" || terminals[0]["cancelled"] != false {
		t.Fatalf("first terminal = %#v", terminals[0])
	}
	if terminals[1]["reply"] != "" || terminals[1]["cancelled"] != true {
		t.Fatalf("cancelled terminal = %#v, want empty reply and cancelled=true", terminals[1])
	}
}

func TestCodexInterruptedMobileTurnReconcilesBeforeTerminal(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
		if err := req.OnTurnStarted(req.Runtime.Ref, "turn-1"); err != nil {
			return "", err
		}
		return "", &agent.CodexTurnInterruptedError{ThreadID: "thread-1", TurnID: "turn-1"}
	}
	h, workspace, _ := setupControlHandler(t, fake)
	codexDir := t.TempDir()
	h.SetCodexLocalSessionDir(codexDir)
	writeLocalCodexSession(t, codexDir, "thread-1", workspace, "会话", "2026-07-14T00:00:00Z")
	path := localRolloutPathForTest(codexDir, "thread-1")
	facade := h.ControlFacade()
	defer facade.Close()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	if result, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hello", "interrupt-1"); err != nil || !result.Accepted {
		t.Fatalf("send result=%+v err=%v", result, err)
	}
	event := nextControlEvent(t, events, 2*time.Second)
	for event.Type != "sync.degraded" {
		event = nextControlEvent(t, events, 2*time.Second)
	}
	select {
	case early := <-events:
		if early.Type == "turn.terminal" {
			t.Fatalf("interrupted turn must not immediately emit terminal: %#v", early)
		}
	default:
	}
	appendCodexRolloutRecord(t, path, rolloutTaskStartedRecord("turn-1"))
	appendCodexRolloutRecord(t, path, rolloutTaskCompleteRecord("turn-1", "恢复后的最终结果"))
	deadline := time.After(4 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Type == "turn.terminal" {
				data := event.Data.(map[string]any)
				if data["reply"] != "恢复后的最终结果" || data["state"] != ControlStateIdle {
					t.Fatalf("terminal data = %#v", data)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting reconciled terminal")
		}
	}
}

func TestCodexInterruptedMobileTurnUnconfirmedEmitsDegraded(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}}
	fake.runFn = func(ctx context.Context, req agent.CodexTurnRequest) (string, error) {
		if err := req.OnTurnStarted(req.Runtime.Ref, "turn-1"); err != nil {
			return "", err
		}
		return "", &agent.CodexTurnInterruptedError{ThreadID: "thread-1", TurnID: "turn-1"}
	}
	h, workspace, _ := setupControlHandler(t, fake)
	codexDir := t.TempDir()
	h.SetCodexLocalSessionDir(codexDir)
	writeLocalCodexSession(t, codexDir, "thread-1", workspace, "会话", "2026-07-14T00:00:00Z")
	facade := h.ControlFacade()
	defer facade.Close()
	_, events, unsubscribe, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	if result, err := facade.SendMessage(context.Background(), "codex", "thread-1", "hello", "interrupt-2"); err != nil || !result.Accepted {
		t.Fatalf("send result=%+v err=%v", result, err)
	}
	waitForDegradedCode(t, events, "observation_interrupted", 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := h.Drain(ctx, true); err != nil {
		t.Fatalf("Drain force err = %v", err)
	}
	h.CancelDrain()
	sawUnconfirmed := false
	deadline := time.After(2 * time.Second)
	for !sawUnconfirmed {
		select {
		case event := <-events:
			if event.Type == "turn.terminal" {
				t.Fatalf("unconfirmed turn must not emit terminal: %#v", event)
			}
			if event.Type == "sync.degraded" {
				data, _ := event.Data.(map[string]any)
				if data["code"] == "observation_unconfirmed" {
					sawUnconfirmed = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting observation_unconfirmed")
		}
	}
}

func waitForDegradedCode(t *testing.T, events <-chan SessionEvent, code string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case event := <-events:
			if event.Type != "sync.degraded" {
				continue
			}
			data, _ := event.Data.(map[string]any)
			if data["code"] == code {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting sync.degraded code %q", code)
		}
	}
}

func TestMobileCodexReferenceReleaseTriggersVersionedUnsubscribe(t *testing.T) {
	fake := &controlFakeCodex{state: agent.CodexThreadState{ThreadID: "thread-1"}, subscriptionVersion: 7}
	h, _, _ := setupControlHandler(t, fake)
	facade := h.ControlFacade()
	defer facade.Close()
	_, _, unsubscribe1, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	attempted, err := h.unsubscribeCodexThreadIfUnusedLocked(ctx, fake, "thread-1", 7, "")
	if err != nil || attempted {
		t.Fatalf("Feishu release attempted=%v err=%v, want skipped by mobile ref", attempted, err)
	}
	_, _, unsubscribe2, err := facade.SubscribeSession(context.Background(), "codex", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe1()
	if !h.HasMobileCodexThreadReference("thread-1") {
		t.Fatal("second subscription must retain mobile reference")
	}
	fake.mu.Lock()
	if len(fake.unsubscribe) != 0 {
		fake.mu.Unlock()
		t.Fatalf("upstream unsubscribe called while reference still active: %#v", fake.unsubscribe)
	}
	fake.mu.Unlock()
	unsubscribe2()
	waitControlUntil(t, 2*time.Second, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return !h.HasMobileCodexThreadReference("thread-1") && len(fake.unsubscribe) > 0
	})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.unsubscribeVersions) == 0 || fake.unsubscribeVersions[len(fake.unsubscribeVersions)-1] != 7 ||
		fake.unsubscribe[len(fake.unsubscribe)-1] != "thread-1" {
		t.Fatalf("versioned unsubscribe calls=%#v versions=%#v", fake.unsubscribe, fake.unsubscribeVersions)
	}
}
