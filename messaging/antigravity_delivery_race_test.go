package messaging

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/internal/antigravity"
	"github.com/fastclaw-ai/weclaw/platform"
)

type switchConfirmReplier struct {
	*antigravityFakeReplier
	onSendText func(text string)
}

func (r *switchConfirmReplier) SendText(ctx context.Context, text string) error {
	if r.onSendText != nil {
		r.onSendText(text)
	}
	return r.antigravityFakeReplier.SendText(ctx, text)
}

type blockingOpenReplier struct {
	*antigravityFakeReplier
	started  chan struct{}
	finished chan struct{}
	once     sync.Once
}

func (r *blockingOpenReplier) OpenStream(ctx context.Context, _ platform.StreamOptions) (platform.Stream, error) {
	defer close(r.finished)
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

type blockingResultReplier struct {
	*antigravityFakeReplier
	started  chan struct{}
	finished chan struct{}
	once     sync.Once
}

func (r *blockingResultReplier) SendResultIdempotent(ctx context.Context, _ platform.TerminalResult, _ string) error {
	defer close(r.finished)
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	return ctx.Err()
}

func TestAntigravityClearWaitsForInFlightOpenStream(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	base := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	reply := &blockingOpenReplier{antigravityFakeReplier: base, started: make(chan struct{}), finished: make(chan struct{})}
	client := &antigravityFakeClient{conversations: []antigravity.Conversation{{ID: "conv-a", Title: "Alpha"}}}
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
			Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "progress"}},
			NextFileID:   "f1", NextOffset: offset + 1,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	observer := h.installAntigravityBinding(msg, route, reply, client.conversations[0], antigravity.Baseline{})
	select {
	case <-reply.started:
	case <-time.After(3 * time.Second):
		t.Fatal("OpenStream was not reached")
	}
	cleared := make(chan struct{})
	go func() {
		h.clearAntigravityBinding(msg.AccountID, route)
		close(cleared)
	}()
	select {
	case <-cleared:
	case <-time.After(3 * time.Second):
		t.Fatal("clear did not return after cancelling the in-flight write")
	}
	select {
	case <-reply.finished:
	case <-time.After(time.Second):
		t.Fatal("in-flight OpenStream was not cancelled before clear returned")
	}
	observer.updateStream("late progress")
	observer.deliverTurn("late answer", 99)
	time.Sleep(50 * time.Millisecond)
	if results := base.snapshotResults(); len(results) != 0 {
		t.Fatalf("old observer delivered after clear: %+v", results)
	}
	if texts := base.snapshotTexts(); len(texts) != 0 {
		t.Fatalf("old observer sent text after clear: %+v", texts)
	}
}

func TestAntigravitySwitchWaitsForInFlightOpenStream(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	oldBase := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	oldReply := &blockingOpenReplier{antigravityFakeReplier: oldBase, started: make(chan struct{}), finished: make(chan struct{})}
	client := &antigravityFakeClient{conversations: []antigravity.Conversation{
		{ID: "conv-a", Title: "Alpha", ProjectName: "Project"},
		{ID: "conv-b", Title: "Beta", ProjectName: "Project"},
	}}
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
			Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "progress"}},
			NextFileID:   "f1", NextOffset: offset + 1,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	oldObserver := h.installAntigravityBinding(msg, route, oldReply, client.conversations[0], antigravity.Baseline{})
	select {
	case <-oldReply.started:
	case <-time.After(3 * time.Second):
		t.Fatal("OpenStream was not reached")
	}
	client.observeFn = nil
	newReply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	switched := make(chan struct{})
	go func() {
		h.installAntigravityBinding(msg, route, newReply, client.conversations[1], antigravity.Baseline{})
		close(switched)
	}()
	select {
	case <-switched:
	case <-time.After(3 * time.Second):
		t.Fatal("switch did not return after cancelling the in-flight write")
	}
	select {
	case <-oldReply.finished:
	case <-time.After(time.Second):
		t.Fatal("in-flight OpenStream was not cancelled before switch returned")
	}
	oldObserver.deliverTurn("late answer", 99)
	time.Sleep(50 * time.Millisecond)
	if results := oldBase.snapshotResults(); len(results) != 0 {
		t.Fatalf("old observer delivered after switch: %+v", results)
	}
}

func TestAntigravitySwitchStopsOldObserverBeforeConfirming(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	oldBase := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	newBase := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	confirming := &switchConfirmReplier{antigravityFakeReplier: newBase}
	client := &antigravityFakeClient{
		conversations: []antigravity.Conversation{
			{ID: "conv-a", Title: "Alpha", ProjectName: "Project", RunState: "RUN_STATE_RUNNING"},
			{ID: "conv-b", Title: "Beta", ProjectName: "Project", RunState: "RUN_STATE_IDLE"},
		},
		baselines: map[string]antigravity.Baseline{"conv-a": {}, "conv-b": {}},
	}
	bCalls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		if conversationID == "conv-a" {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "旧会话进度", Offset: offset + 1}},
				NextFileID:   "f1", NextOffset: offset + 1,
			}, nil
		}
		bCalls++
		switch bCalls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "新会话进度", Offset: offset + 1}},
				NextFileID:   "f2", NextOffset: offset + 1,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "新会话答复", Offset: offset + 1}},
				NextFileID:   "f2", NextOffset: offset + 1,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f2", NextOffset: offset,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	oldObserver := h.installAntigravityBinding(msg, route, oldBase, client.conversations[0], antigravity.Baseline{})
	select {
	case <-oldBase.opened:
	case <-time.After(3 * time.Second):
		t.Fatal("old observer did not open its progress card")
	}

	var (
		oldClosedDuringSend      bool
		oldDeliveryRejected      bool
		bindingUpdatedDuringSend bool
		newCardOpenedDuringSend  bool
	)
	confirming.onSendText = func(text string) {
		if !strings.Contains(text, "已切换并绑定") {
			return
		}
		deadline := time.Now().Add(1500 * time.Millisecond)
		for !oldObserver.closed() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		oldClosedDuringSend = oldObserver.closed()
		_, oldDeliveryOK := h.antigravityDelivery(oldObserver)
		oldDeliveryRejected = !oldDeliveryOK
		binding, bound := h.antigravityBindingSnapshot(msg.AccountID, route)
		bindingUpdatedDuringSend = bound && binding.conversationID == "conv-b"
		newCardOpenedDuringSend = newBase.stream.openCount() > 0
	}
	h.handleAntigravityCommand(context.Background(), msg, route, confirming, "/ag switch conv-b")

	if !oldClosedDuringSend {
		t.Fatal("old observer must be closed before the switch confirmation is sent")
	}
	if !oldDeliveryRejected {
		t.Fatal("old observer must fail the generation check during the switch confirmation")
	}
	if !bindingUpdatedDuringSend {
		t.Fatal("binding must already point at the new conversation while confirming")
	}
	if newCardOpenedDuringSend {
		t.Fatal("new observer must not open its card before the confirmation text is sent")
	}
	oldObserver.updateStream("迟到的旧进度")
	oldObserver.deliverTurn("迟到的旧答复", 99)
	time.Sleep(50 * time.Millisecond)
	if results := oldBase.snapshotResults(); len(results) != 0 {
		t.Fatalf("old observer delivered after switch: %+v", results)
	}
	if texts := oldBase.snapshotTexts(); len(texts) != 0 {
		t.Fatalf("old observer sent text after switch: %+v", texts)
	}

	waitForAntigravity(t, func() bool { return len(newBase.snapshotResults()) == 1 })
	if result := newBase.snapshotResults()[0]; result.text != "新会话答复" {
		t.Fatalf("new conversation result = %+v", result)
	}
	texts := newBase.snapshotTexts()
	if len(texts) == 0 || !strings.Contains(texts[0], "已切换并绑定 Antigravity 会话：Beta") {
		t.Fatalf("confirmation texts = %q", texts)
	}
	if initial := newBase.stream.initialContent(); !strings.Contains(initial, "新会话进度") {
		t.Fatalf("new progress card initial content = %q", initial)
	}
	time.Sleep(50 * time.Millisecond)
	if opens := newBase.stream.openCount(); opens != 1 {
		t.Fatalf("new progress card opened %d times, want exactly once after confirmation", opens)
	}
}

func TestAntigravityRevocationBarrierStopsInFlightResult(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	msg.UserAliases = []string{"union_1"}
	base := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	reply := &blockingResultReplier{antigravityFakeReplier: base, started: make(chan struct{}), finished: make(chan struct{})}
	fakePlatform := &antigravityFakePlatform{
		name: platform.PlatformFeishu, account: msg.AccountID, reply: reply,
		access: platform.NewAccessControl([]string{"union_1"}),
	}
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: fakePlatform, Access: platform.NewAccessControl([]string{"union_1"}),
	}})
	authorized, ok := registry.AuthorizeIncomingMessage(msg)
	if !ok {
		t.Fatal("message must authorize")
	}
	client := &antigravityFakeClient{}
	h := newAntigravityTestHandler(client)
	h.SetPlatformRegistry(registry)
	observer := h.installAntigravityBinding(authorized, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	delivered := make(chan struct{})
	go func() {
		observer.deliverTurn("in-flight answer", 0)
		close(delivered)
	}()
	select {
	case <-reply.started:
	case <-time.After(3 * time.Second):
		t.Fatal("SendResultIdempotent was not reached")
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, msg.AccountID, []string{"someone-else"})
	cleared := make(chan struct{})
	go func() {
		h.clearAntigravityBinding(msg.AccountID, route)
		close(cleared)
	}()
	select {
	case <-cleared:
	case <-time.After(3 * time.Second):
		t.Fatal("clear did not return after revocation")
	}
	select {
	case <-reply.finished:
	case <-time.After(time.Second):
		t.Fatal("in-flight result was not cancelled before clear returned")
	}
	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight delivery did not observe cancellation")
	}
	if results := base.snapshotResults(); len(results) != 0 {
		t.Fatalf("revoked delivery was recorded: %+v", results)
	}
	observer.deliverTurn("late answer", 10)
	time.Sleep(50 * time.Millisecond)
	if results := base.snapshotResults(); len(results) != 0 {
		t.Fatalf("old observer delivered after revocation: %+v", results)
	}
}

func TestAntigravityInFlightDeliveryDoesNotBlockOtherUsersClear(t *testing.T) {
	routeA := "feishu:bot:tenant:dm:chat-a:user-a"
	routeB := "feishu:bot:tenant:dm:chat-b:user-b"
	msgA := antigravityTestMessage(routeA)
	msgA.UserID = "user-a"
	msgA.ChatID = "chat-a"
	msgB := antigravityTestMessage(routeB)
	msgB.UserID = "user-b"
	msgB.ChatID = "chat-b"

	baseA := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "bot", ChatID: "chat-a"})
	replyA := &blockingOpenReplier{antigravityFakeReplier: baseA, started: make(chan struct{}), finished: make(chan struct{})}
	replyB := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "bot", ChatID: "chat-b"})

	client := &antigravityFakeClient{conversations: []antigravity.Conversation{
		{ID: "conv-a", Title: "Alpha"},
		{ID: "conv-b", Title: "Beta"},
	}}
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		if conversationID == "conv-a" {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "progress"}},
				NextFileID:   "f1", NextOffset: offset + 1,
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f1", NextOffset: offset,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msgA, routeA, replyA, client.conversations[0], antigravity.Baseline{})
	select {
	case <-replyA.started:
	case <-time.After(3 * time.Second):
		t.Fatal("User A OpenStream was not reached")
	}

	h.installAntigravityBinding(msgB, routeB, replyB, client.conversations[1], antigravity.Baseline{})
	doneB := make(chan struct{})
	go func() {
		h.clearAntigravityBinding("bot", routeB)
		close(doneB)
	}()
	select {
	case <-doneB:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("User B clearAntigravityBinding blocked behind User A's Feishu HTTP I/O")
	}
}

func TestAntigravityAccessRevocationAndReloadDetachObserver(t *testing.T) {
	for _, viaReload := range []bool{false, true} {
		name := "refreshFeishuAccountAccess"
		if viaReload {
			name = "ReconcilePlatformAccess"
		}
		t.Run(name, func(t *testing.T) {
			route := "feishu:bot:tenant:dm:chat:user"
			msg := antigravityTestMessage(route)
			msg.UserAliases = []string{"union_1"}
			base := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
			reply := &blockingResultReplier{antigravityFakeReplier: base, started: make(chan struct{}), finished: make(chan struct{})}
			fakePlatform := &antigravityFakePlatform{
				name: platform.PlatformFeishu, account: msg.AccountID, reply: reply,
				access: platform.NewAccessControl([]string{"union_1"}),
			}
			registry := platform.NewRegistry([]platform.RegistryEntry{{
				Platform: fakePlatform, Access: platform.NewAccessControl([]string{"union_1"}),
			}})
			authorized, ok := registry.AuthorizeIncomingMessage(msg)
			if !ok {
				t.Fatal("message must authorize")
			}
			h := newAntigravityTestHandler(&antigravityFakeClient{})
			h.SetPlatformRegistry(registry)
			observer := h.installAntigravityBinding(authorized, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
			go observer.deliverTurn("in-flight answer", 0)
			select {
			case <-reply.started:
			case <-time.After(3 * time.Second):
				t.Fatal("SendResultIdempotent was not reached")
			}
			if viaReload {
				registry.UpdateAccessForAccount(platform.PlatformFeishu, msg.AccountID, []string{"someone-else"})
				h.ReconcilePlatformAccess(platform.PlatformFeishu, msg.AccountID)
			} else {
				h.refreshFeishuAccountAccess(msg.AccountID, []string{"someone-else"})
			}
			select {
			case <-reply.finished:
			case <-time.After(time.Second):
				t.Fatal("revocation did not cancel in-flight Antigravity delivery")
			}
			select {
			case <-observer.done:
			case <-time.After(time.Second):
				t.Fatal("revoked Antigravity observer goroutine did not exit")
			}
			if h.hasAntigravityBinding(msg.AccountID, route) {
				t.Fatal("revocation must remove Antigravity binding")
			}
		})
	}
}

type wrappedCardReplier struct {
	platform.Replier
	inner platform.Replier
}

func (w *wrappedCardReplier) ProgressReplier() platform.Replier {
	return w.inner
}

func TestAntigravityBindingUnwrapsProgressReplierProvider(t *testing.T) {
	route := "feishu:bot:tenant:dm:oc_dm:user"
	msg := antigravityTestMessage(route)
	msg.ChatID = "" // Simulate Feishu card callback omitting Context.OpenChatID.
	expectedRoute := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "bot", ChatID: "oc_dm"}
	base := newAntigravityFakeReplier(expectedRoute)
	wrapped := &wrappedCardReplier{Replier: newAntigravityFakeReplier(platform.DeliveryRoute{}), inner: base}
	h := newAntigravityTestHandler(&antigravityFakeClient{})
	defer h.StopAntigravityObservers()

	observer := h.installAntigravityBinding(msg, route, wrapped, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	if observer.deliveryRoute != expectedRoute {
		t.Fatalf("deliveryRoute=%+v, want unwrapped %+v", observer.deliveryRoute, expectedRoute)
	}
	if observer.fallbackReply != base {
		t.Fatal("fallbackReply must store unwrapped base replier")
	}
}
