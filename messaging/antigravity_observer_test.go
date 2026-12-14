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

type antigravityFakePlatform struct {
	name    platform.PlatformName
	account string
	mu      sync.Mutex
	access  platform.AccessControl
	reply   platform.Replier
}

func (p *antigravityFakePlatform) Name() platform.PlatformName { return p.name }
func (p *antigravityFakePlatform) AccountID() string           { return p.account }
func (p *antigravityFakePlatform) Capabilities() platform.Capabilities {
	return platform.Capabilities{Text: true, Buttons: true, Streaming: true}
}
func (p *antigravityFakePlatform) Run(context.Context, platform.DispatchFunc) error { return nil }
func (p *antigravityFakePlatform) SetAccessControl(access platform.AccessControl) {
	p.mu.Lock()
	p.access = access
	p.mu.Unlock()
}
func (p *antigravityFakePlatform) NewReplierForRoute(platform.DeliveryRoute) platform.Replier {
	return p.reply
}

func TestAntigravityObserverSyncsDesktopTurn(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	conversation := antigravity.Conversation{ID: "conv-a", Title: "Alpha one", ProjectID: "p1", ProjectName: "Project One", RunState: "RUN_STATE_RUNNING"}
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "desktop question", Offset: 0},
					{Kind: antigravity.EventProgress, Text: "desktop progress", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "desktop answer", Offset: 11}},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, conversation, antigravity.Baseline{})
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	result := reply.snapshotResults()[0]
	if result.text != "desktop answer" {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.title, "Antigravity") || !strings.Contains(result.title, "Project One") || !strings.Contains(result.title, "Alpha one") {
		t.Fatalf("result title = %q", result.title)
	}
	if !strings.Contains(result.key, ":conv-a:0") {
		t.Fatalf("delivery key = %q", result.key)
	}
	updates, completed, _, _, _ := reply.stream.snapshot()
	if len(updates) == 0 || !strings.Contains(strings.Join(updates, "\n"), "desktop progress") {
		t.Fatalf("stream updates = %q", updates)
	}
	if completed == "" {
		t.Fatal("progress card must complete")
	}
}

func TestAntigravityObserverSyncsFeishuTurn(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	conversation := antigravity.Conversation{ID: "conv-a", Title: "Alpha one", ProjectID: "p1", ProjectName: "Project One", RunState: "RUN_STATE_RUNNING"}
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: antigravityFeishuPrefix + "from feishu", FromFeishu: true, Offset: 0},
					{Kind: antigravity.EventProgress, Text: "feishu progress", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "feishu answer", Offset: 11}},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		default:
			return antigravity.ObserveResult{Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"}, NextFileID: "f1", NextOffset: 20}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, conversation, antigravity.Baseline{})
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if result := reply.snapshotResults()[0]; result.text != "feishu answer" {
		t.Fatalf("result = %+v", result)
	}
}

func TestAntigravityObserverAuthorizationRevocationAndUnionID(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	msg.UserAliases = []string{"union_1"}
	baseReply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	fakePlatform := &antigravityFakePlatform{
		name: platform.PlatformFeishu, account: msg.AccountID, reply: baseReply,
		access: platform.NewAccessControl([]string{"union_1"}),
	}
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: fakePlatform, Access: platform.NewAccessControl([]string{"union_1"}),
	}})
	authorized, ok := registry.AuthorizeIncomingMessage(msg)
	if !ok {
		t.Fatal("message must authorize through union_id")
	}
	if identity, ok := authorized.AuthorizedIdentity(); !ok || identity != "union_1" {
		t.Fatalf("authorized identity = %q ok=%v", identity, ok)
	}
	client := &antigravityFakeClient{}
	h := newAntigravityTestHandler(client)
	h.SetPlatformRegistry(registry)
	defer h.StopAntigravityObservers()
	conversation := antigravity.Conversation{ID: "conv-a", Title: "Alpha", ProjectName: "Project One"}
	h.installAntigravityBinding(authorized, route, baseReply, conversation, antigravity.Baseline{})
	binding, ok := h.antigravityBindingSnapshot(msg.AccountID, route)
	if !ok {
		t.Fatal("binding missing")
	}
	binding.observer.deliverTurn("first answer", 0)
	if results := baseReply.snapshotResults(); len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	binding.observer.deliverTurn("first answer duplicate", 0)
	if results := baseReply.snapshotResults(); len(results) != 1 {
		t.Fatalf("duplicate cursor must be idempotent: %+v", results)
	}
	registry.UpdateAccessForAccount(platform.PlatformFeishu, msg.AccountID, []string{"someone-else"})
	binding.observer.deliverTurn("second answer", 10)
	if results := baseReply.snapshotResults(); len(results) != 1 {
		t.Fatalf("revoked identity must stop delivery: %+v", results)
	}
	binding.observer.updateStream("should not open")
	if _, _, _, _, _ = baseReply.stream.snapshot(); len(baseReply.snapshotResults()) != 1 {
		t.Fatal("revoked identity must not receive progress")
	}
}

func TestAntigravityObserverReportsUnconfirmedIdleAndDiscontinuity(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	for _, testCase := range []struct {
		name   string
		script func(call int, conversationID string, offset int64) (antigravity.ObserveResult, error)
	}{
		{
			name: "idle without final reply",
			script: func(call int, conversationID string, offset int64) (antigravity.ObserveResult, error) {
				if call == 1 {
					return antigravity.ObserveResult{
						Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
						Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "work", Offset: offset}},
						NextFileID:   "f1", NextOffset: offset + 1,
					}, nil
				}
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: offset + 1,
				}, nil
			},
		},
		{
			name: "cancelling then idle",
			script: func(call int, conversationID string, offset int64) (antigravity.ObserveResult, error) {
				switch call {
				case 1:
					return antigravity.ObserveResult{
						Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
						Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "work", Offset: offset}},
						NextFileID:   "f1", NextOffset: offset + 1,
					}, nil
				case 2:
					return antigravity.ObserveResult{
						Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_CANCELLING"},
						NextFileID:   "f1", NextOffset: offset + 1,
					}, nil
				default:
					return antigravity.ObserveResult{
						Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
						NextFileID:   "f1", NextOffset: offset + 1,
					}, nil
				}
			},
		},
		{
			name: "discontinuous transcript",
			script: func(call int, conversationID string, offset int64) (antigravity.ObserveResult, error) {
				if call == 1 {
					return antigravity.ObserveResult{
						Conversation:  antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
						Discontinuous: true, NextFileID: "f2", NextOffset: 0,
					}, nil
				}
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f2", NextOffset: 0,
				}, nil
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
			client := &antigravityFakeClient{}
			call := 0
			client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
				call++
				return testCase.script(call, conversationID, offset)
			}
			h := newAntigravityTestHandler(client)
			defer h.StopAntigravityObservers()
			h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
			waitForAntigravity(t, func() bool {
				_, _, failed, _, _ := reply.stream.snapshot()
				if strings.Contains(failed, "本轮结果未确认") {
					return true
				}
				for _, text := range reply.snapshotTexts() {
					if strings.Contains(text, "本轮结果未确认") {
						return true
					}
				}
				return false
			})
			if results := reply.snapshotResults(); len(results) != 0 {
				t.Fatalf("unconfirmed turn must not produce a result: %+v", results)
			}
		})
	}
}

func TestAntigravityObserverAttributesConsecutiveTurns(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		if calls == 1 {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "first", Offset: 0},
					{Kind: antigravity.EventReply, Text: "answer one", Offset: 1},
					{Kind: antigravity.EventTurnInput, Text: "second", Offset: 2},
					{Kind: antigravity.EventReply, Text: "answer two", Offset: 3},
				},
				NextFileID: "f1", NextOffset: 4,
			}, nil
		}
		return antigravity.ObserveResult{Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"}, NextFileID: "f1", NextOffset: 4}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 2 })
	results := reply.snapshotResults()
	if results[0].text != "answer one" || results[1].text != "answer two" {
		t.Fatalf("results = %+v", results)
	}
	if results[0].key == results[1].key {
		t.Fatalf("consecutive turns must use distinct delivery keys: %+v", results)
	}
}

func TestAntigravityObserverPostRotationOffsetZeroAndTailReadAndCancelledTurn(t *testing.T) {
	t.Run("post-rotation offset 0 turn is delivered", func(t *testing.T) {
		route := "feishu:bot:tenant:dm:chat:user"
		msg := antigravityTestMessage(route)
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			if calls == 1 {
				return antigravity.ObserveResult{
					Conversation:  antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Discontinuous: true,
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q2", Offset: 0},
						{Kind: antigravity.EventReply, Text: "a2", Offset: 1},
					},
					NextFileID: "f2", NextOffset: 10,
				}, nil
			}
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f2", NextOffset: 10,
			}, nil
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		observer := h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{FileID: "f1", Offset: 0})
		observer.deliverTurnWithFile("a1", "f1", 0)
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 2 })
		results := reply.snapshotResults()
		if results[0].text != "a1" || results[1].text != "a2" {
			t.Fatalf("results=%+v, want both a1 and post-rotation a2", results)
		}
	})

	t.Run("idle tail read preserves turn 1 and turn 2", func(t *testing.T) {
		route := "feishu:bot:tenant:dm:chat:user"
		msg := antigravityTestMessage(route)
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q1", Offset: 0},
						{Kind: antigravity.EventProgress, Text: "p1", Offset: 1},
					},
					NextFileID: "f1", NextOffset: 10,
				}, nil
			case 2:
				// Tail read sees Turn 1 reply AND Turn 2 starting immediately.
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventReply, Text: "a1", Offset: 10},
						{Kind: antigravity.EventTurnInput, Text: "q2", Offset: 20},
						{Kind: antigravity.EventReply, Text: "a2", Offset: 21},
					},
					NextFileID: "f1", NextOffset: 30,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 30,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 2 })
		results := reply.snapshotResults()
		if results[0].text != "a1" || results[1].text != "a2" {
			t.Fatalf("results=%+v, want both a1 and a2", results)
		}
	})

	t.Run("cancelled turn followed by new turn suppresses cancelled reply and closes open stream", func(t *testing.T) {
		route := "feishu:bot:tenant:dm:chat:user"
		msg := antigravityTestMessage(route)
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_CANCELLING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q1", Offset: 0},
						{Kind: antigravity.EventReply, Text: "cancelled partial", Offset: 5},
					},
					NextFileID: "f1", NextOffset: 10,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q2", Offset: 10},
						{Kind: antigravity.EventReply, Text: "a2", Offset: 15},
					},
					NextFileID: "f1", NextOffset: 20,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 20,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		results := reply.snapshotResults()
		if results[0].text != "a2" {
			t.Fatalf("results=%+v, want only a2 (cancelled partial must not deliver)", results)
		}
		_, _, failed, _, _ := reply.stream.snapshot()
		if !strings.Contains(failed, "上一轮结果未确认") {
			t.Fatalf("expected open stream from cancelled turn to close via Fail, got failed=%q", failed)
		}
	})
}

func waitForAntigravitySlow(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached before timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAntigravityObserverHoldsIdleWhileBackgroundTaskRuns(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventProgress, Text: "> ⏳ 正在执行...", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10, ActiveTasks: task,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "后台任务仍在执行", Offset: 10}},
				NextFileID:   "f1", NextOffset: 20, ActiveTasks: task,
			}, nil
		case 3:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "final answer", Offset: 20}},
				NextFileID:   "f1", NextOffset: 30,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 30,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{
		FileID: "f1", Offset: 0, ActiveTasks: task,
	})
	waitForAntigravity(t, func() bool {
		updates, _, _, _, _ := reply.stream.snapshot()
		return strings.Contains(strings.Join(updates, "\n"), "后台任务仍在执行")
	})
	if updates, completed, failed, _, _ := reply.stream.snapshot(); completed != "" || failed != "" {
		t.Fatalf("progress card settled while task ran: updates=%q completed=%q failed=%q", updates, completed, failed)
	}
	if results := reply.snapshotResults(); len(results) != 0 {
		t.Fatalf("intermediate turn must not deliver: %+v", results)
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	results := reply.snapshotResults()
	if results[0].text != "final answer" {
		t.Fatalf("results = %+v", results)
	}
	updates, completed, failed, _, _ := reply.stream.snapshot()
	if completed != "本轮已完成" || failed != "" {
		t.Fatalf("completed=%q failed=%q updates=%q", completed, failed, updates)
	}
	if !strings.Contains(strings.Join(updates, "\n"), "> ⏳ 正在执行...") {
		t.Fatalf("intermediate announcement missing from progress card: %q", updates)
	}
}

func TestAntigravityObserverWaitsPassiveWakeupAfterBlockingClears(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "work", Offset: 0}},
				NextFileID:   "f1", NextOffset: 5, ActiveTasks: task,
			}, nil
		case 2, 3:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 5, ActiveTasks: nil,
			}, nil
		case 4:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				NextFileID:   "f1", NextOffset: 5, ActiveTasks: nil,
			}, nil
		case 5:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "woke result", Offset: 5}},
				NextFileID:   "f1", NextOffset: 10, ActiveTasks: nil,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 10, ActiveTasks: nil,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{
		FileID: "f1", Offset: 0, ActiveTasks: task,
	})
	waitForAntigravitySlow(t, func() bool { return len(reply.snapshotResults()) == 1 })
	results := reply.snapshotResults()
	if results[0].text != "woke result" {
		t.Fatalf("results = %+v", results)
	}
	_, _, failed, _, _ := reply.stream.snapshot()
	if strings.Contains(failed, "本轮结果未确认") {
		t.Fatalf("passive wakeup window settled too early: %q", failed)
	}
	for _, text := range reply.snapshotTexts() {
		if strings.Contains(text, "本轮结果未确认") {
			t.Fatalf("passive wakeup window sent unconfirmed notice: %q", text)
		}
	}
}

func TestAntigravityObserverSettlesRestartClearedTasksAfterGrace(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		if calls == 1 {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "work", Offset: 0}},
				NextFileID:   "f1", NextOffset: 5, ActiveTasks: task,
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f1", NextOffset: 5, ActiveTasks: nil,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{
		FileID: "f1", Offset: 0, ActiveTasks: task,
	})
	waitForAntigravitySlow(t, func() bool {
		_, _, failed, _, _ := reply.stream.snapshot()
		return strings.Contains(failed, "会话已空闲，本轮结果未确认。")
	})
	if results := reply.snapshotResults(); len(results) != 0 {
		t.Fatalf("restart-cleared turn must not deliver: %+v", results)
	}
}

func TestAntigravityObserverAllowsDaemonTaskConvergence(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	daemon := []antigravity.BackgroundTask{{ID: "daemon-1", Kind: antigravity.BackgroundTaskKindTask, Daemon: true}}
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		if offset == 0 {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventReply, Text: "daemon answer", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 5, ActiveTasks: daemon,
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f1", NextOffset: 5, ActiveTasks: daemon,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if result := reply.snapshotResults()[0]; result.text != "daemon answer" {
		t.Fatalf("result = %+v", result)
	}
}

func TestAntigravityObserverDiscontinuityResetsBlockingTaskState(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		if calls == 1 {
			return antigravity.ObserveResult{
				Conversation:  antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Discontinuous: true,
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q2", Offset: 0},
					{Kind: antigravity.EventProgress, Text: "p2", Offset: 1},
				},
				NextFileID: "f2", NextOffset: 2, ActiveTasks: nil,
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f2", NextOffset: 2, ActiveTasks: nil,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	start := time.Now()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{
		FileID: "f1", Offset: 10, ActiveTasks: []antigravity.BackgroundTask{
			{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask},
		},
	})
	waitForAntigravity(t, func() bool {
		_, _, failed, _, _ := reply.stream.snapshot()
		return strings.Contains(failed, "会话已空闲，本轮结果未确认。")
	})
	if elapsed := time.Since(start); elapsed > 1300*time.Millisecond {
		t.Fatalf("discontinuous read kept stale blocking state: settled after %s", elapsed)
	}
}

func TestAntigravityObserverProgressCardOmitsToolNames(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventFocus, Focus: "梳理配置加载", Offset: 0},
					{Kind: antigravity.EventTool, Tool: "write_file", Offset: 1},
					{Kind: antigravity.EventTool, Tool: "run_command", Offset: 2},
					{Kind: antigravity.EventProgress, Text: "正在更新配置", Offset: 3},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "最终回复", Offset: 10}},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if result := reply.snapshotResults()[0]; result.text != "最终回复" {
		t.Fatalf("result = %+v", result)
	}
	updates, completed, failed, _, _ := reply.stream.snapshot()
	if completed != "本轮已完成" || failed != "" {
		t.Fatalf("completed=%q failed=%q updates=%q", completed, failed, updates)
	}
	content := strings.Join(updates, "\n")
	for _, want := range []string{"聚焦：梳理配置加载", "正在更新配置"} {
		if !strings.Contains(content, want) {
			t.Fatalf("progress card missing %q: %q", want, content)
		}
	}
	for _, unwanted := range []string{"工具：", "write_file", "run_command"} {
		if strings.Contains(content, unwanted) {
			t.Fatalf("progress card must not contain %q: %q", unwanted, content)
		}
	}
}

func TestAntigravityObserverToolOnlyTurnStaysActiveWithoutBlankCard(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)

	t.Run("tool-only turn delivers final reply without opening a card", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventTool, Tool: "read_file", Offset: 0}},
					NextFileID:   "f1", NextOffset: 5,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "工具轮次回复", Offset: 5}},
					NextFileID:   "f1", NextOffset: 10,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 10,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		results := reply.snapshotResults()
		if results[0].text != "工具轮次回复" {
			t.Fatalf("results = %+v", results)
		}
		select {
		case <-reply.opened:
			t.Fatal("tool-only turn must not open a blank progress card")
		default:
		}
		if updates, _, _, _, _ := reply.stream.snapshot(); len(updates) != 0 {
			t.Fatalf("blank progress card updates = %q", updates)
		}
	})

	t.Run("tool-only turn going idle reports unconfirmed", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			if calls == 1 {
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventTool, Tool: "run_command", Offset: 0}},
					NextFileID:   "f1", NextOffset: 5,
				}, nil
			}
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 5,
			}, nil
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool {
			for _, text := range reply.snapshotTexts() {
				if strings.Contains(text, "会话已空闲，本轮结果未确认。") {
					return true
				}
			}
			return false
		})
		select {
		case <-reply.opened:
			t.Fatal("tool-only turn must not open a blank progress card")
		default:
		}
		if results := reply.snapshotResults(); len(results) != 0 {
			t.Fatalf("unconfirmed turn must not produce a result: %+v", results)
		}
	})
}

func TestAntigravityObserverReplaysPendingTurnOnBinding(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventProgress, Text: "后台任务仍在执行", Offset: 20}},
				NextFileID:   "f1", NextOffset: 20, ActiveTasks: task,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventProgress, Text: "任务完成", Offset: 30},
					{Kind: antigravity.EventReply, Text: "最终答复", Offset: 31},
				},
				NextFileID: "f1", NextOffset: 40, ActiveTasks: nil,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 40, ActiveTasks: nil,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_IDLE"}, antigravity.Baseline{
		FileID: "f1", Offset: 10, HasHistory: true, LatestReply: "历史答复", CurrentTurnStart: 5,
		ActiveTasks: task,
		PendingEvents: []antigravity.Event{
			{Kind: antigravity.EventFocus, Focus: "梳理结构", Text: "梳理结构", Offset: 5},
			{Kind: antigravity.EventProgress, Text: "绑定前进度", Offset: 6},
		},
	})
	select {
	case <-reply.opened:
	case <-time.After(3 * time.Second):
		t.Fatal("observer did not open the initial progress card")
	}
	initial := reply.stream.initialContent()
	if !strings.Contains(initial, "聚焦：梳理结构") || !strings.Contains(initial, "绑定前进度") {
		t.Fatalf("initial card content = %q, want replayed pending progress", initial)
	}
	if strings.Contains(initial, "历史答复") {
		t.Fatalf("initial card must not resend history: %q", initial)
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	results := reply.snapshotResults()
	if results[0].text != "最终答复" {
		t.Fatalf("results = %+v", results)
	}
	updates, completed, failed, _, _ := reply.stream.snapshot()
	if completed != "本轮已完成" || failed != "" {
		t.Fatalf("completed=%q failed=%q updates=%q", completed, failed, updates)
	}
	if !strings.Contains(strings.Join(updates, "\n"), "任务完成") {
		t.Fatalf("progress card missing the post-binding update: %q", updates)
	}
}

func TestAntigravityObserverOpensWaitingCardForLegacyIdleBlockingBaseline(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		if calls == 1 {
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "任务完成后的答复", Offset: 20}},
				NextFileID:   "f1", NextOffset: 30, ActiveTasks: nil,
			}, nil
		}
		return antigravity.ObserveResult{
			Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
			NextFileID:   "f1", NextOffset: 30, ActiveTasks: nil,
		}, nil
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_IDLE"}, antigravity.Baseline{
		FileID: "f1", Offset: 10, HasHistory: true, LatestReply: "历史答复", ActiveTasks: task,
	})
	select {
	case <-reply.opened:
	case <-time.After(3 * time.Second):
		t.Fatal("legacy idle baseline with a blocking task must open a waiting card")
	}
	if initial := reply.stream.initialContent(); initial != "桌面端正在等待后台任务完成，等待后续进度…" {
		t.Fatalf("initial card content = %q", initial)
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	results := reply.snapshotResults()
	for _, result := range results {
		if result.text == "历史答复" {
			t.Fatalf("history reply must not be resent: %+v", results)
		}
	}
	if results[0].text != "任务完成后的答复" {
		t.Fatalf("results = %+v", results)
	}
	if _, _, failed, _, _ := reply.stream.snapshot(); failed != "" {
		t.Fatalf("progress card failed = %q", failed)
	}
}

func TestAntigravityObserverReusesInitialRunningCardOnFirstTurnInput(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventProgress, Text: "首条进度", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "运行答复", Offset: 10}},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_RUNNING"}, antigravity.Baseline{
		FileID: "f1", Offset: 0,
	})
	select {
	case <-reply.opened:
	case <-time.After(3 * time.Second):
		t.Fatal("running baseline must open an initial progress card")
	}
	if initial := reply.stream.initialContent(); initial != "桌面端正在运行，等待后续进度…" {
		t.Fatalf("initial card content = %q", initial)
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if results := reply.snapshotResults(); results[0].text != "运行答复" {
		t.Fatalf("results = %+v", results)
	}
	updates, _, failed, _, _ := reply.stream.snapshot()
	if failed != "" {
		t.Fatalf("first turn input must not fail the reused card: %q", failed)
	}
	if !strings.Contains(strings.Join(updates, "\n"), "首条进度") {
		t.Fatalf("progress card missing first progress: %q", updates)
	}
	if opens := reply.stream.openCount(); opens != 1 {
		t.Fatalf("progress card opened %d times, want the initial card reused", opens)
	}
}

func TestAntigravityObserverDoesNotPreopenCardForNewEmptyConversation(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	observeStarted := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		startOnce.Do(func() { close(observeStarted) })
		<-release
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "首句", Offset: 0},
					{Kind: antigravity.EventProgress, Text: "首轮进度", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "首轮答复", Offset: 10}},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "created-1", Title: "New", RunState: "RUN_STATE_RUNNING"}, antigravity.Baseline{})
	select {
	case <-observeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("observer did not start observing")
	}
	openedEarly := false
	select {
	case <-reply.opened:
		openedEarly = true
	default:
	}
	close(release)
	if openedEarly {
		t.Fatal("new empty conversation must not pre-open a placeholder card")
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if results := reply.snapshotResults(); results[0].text != "首轮答复" {
		t.Fatalf("results = %+v", results)
	}
	initial := reply.stream.initialContent()
	if !strings.Contains(initial, "首轮进度") || strings.Contains(initial, "等待后续进度") {
		t.Fatalf("initial card content = %q, want first real progress only", initial)
	}
	if opens := reply.stream.openCount(); opens != 1 {
		t.Fatalf("progress card opened %d times, want exactly once", opens)
	}
	if _, _, failed, _, _ := reply.stream.snapshot(); failed != "" {
		t.Fatalf("progress card failed = %q", failed)
	}
}

func TestAntigravityObserverCancellingPlaceholderOnlyWithoutReplay(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)

	t.Run("cancelling without replay reuses the placeholder", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "新轮问题", Offset: 20},
						{Kind: antigravity.EventProgress, Text: "新轮进度", Offset: 21},
					},
					NextFileID: "f1", NextOffset: 30,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "取消后新答复", Offset: 30}},
					NextFileID:   "f1", NextOffset: 40,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 30,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_CANCELLING"}, antigravity.Baseline{
			FileID: "f1", Offset: 10, HasHistory: true, LatestReply: "历史答复",
		})
		select {
		case <-reply.opened:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelling baseline must open a placeholder card")
		}
		if initial := reply.stream.initialContent(); initial != "桌面端正在取消本轮…" {
			t.Fatalf("initial card content = %q", initial)
		}
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		if result := reply.snapshotResults()[0]; result.text != "取消后新答复" {
			t.Fatalf("results = %+v", result)
		}
		updates, _, failed, _, _ := reply.stream.snapshot()
		if failed != "" {
			t.Fatalf("new turn input must not fail the cancelling placeholder: %q", failed)
		}
		if !strings.Contains(strings.Join(updates, "\n"), "新轮进度") {
			t.Fatalf("progress card missing new turn progress: %q", updates)
		}
		if opens := reply.stream.openCount(); opens != 1 {
			t.Fatalf("progress card opened %d times, want the cancelling placeholder reused", opens)
		}
	})

	t.Run("cancelling with replay keeps the unconfirmed notice", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventTurnInput, Text: "下一轮问题", Offset: 20}},
					NextFileID:   "f1", NextOffset: 30,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "下一轮答复", Offset: 30}},
					NextFileID:   "f1", NextOffset: 40,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 40,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_CANCELLING"}, antigravity.Baseline{
			FileID: "f1", Offset: 10, HasHistory: true, LatestReply: "历史答复", CurrentTurnStart: 5,
			PendingEvents: []antigravity.Event{{Kind: antigravity.EventProgress, Text: "取消前进度", Offset: 5}},
		})
		waitForAntigravity(t, func() bool {
			_, _, failed, _, _ := reply.stream.snapshot()
			return strings.Contains(failed, "上一轮结果未确认")
		})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		if result := reply.snapshotResults()[0]; result.text != "下一轮答复" {
			t.Fatalf("results = %+v", result)
		}
	})
}

func TestAntigravityObserverMidBindingBaselineDoesNotResendHistory(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 0, ActiveTasks: task,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "new answer", Offset: 1}},
				NextFileID:   "f1", NextOffset: 10, ActiveTasks: nil,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 10, ActiveTasks: nil,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{
		FileID: "f1", Offset: 0, LatestReply: "history answer", ActiveTasks: task,
	})
	time.Sleep(150 * time.Millisecond)
	if results := reply.snapshotResults(); len(results) != 0 {
		t.Fatalf("history reply must not be resent: %+v", results)
	}
	waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
	results := reply.snapshotResults()
	if results[0].text != "new answer" {
		t.Fatalf("results = %+v", results)
	}
}

func assertNoAntigravityErrorOutput(t *testing.T, reply *antigravityFakeReplier) {
	t.Helper()
	updates, completed, failed, _, _ := reply.stream.snapshot()
	contents := append(reply.snapshotTexts(), reply.stream.initialContent(), completed, failed)
	contents = append(contents, updates...)
	for _, result := range reply.snapshotResults() {
		contents = append(contents, result.text)
	}
	for _, content := range contents {
		if strings.Contains(content, "错误") || strings.Contains(content, "API error") {
			t.Fatalf("transient or recovered error leaked to output: %q", content)
		}
	}
}

func TestAntigravityObserverSuppressesTransientErrors(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)

	t.Run("retry recovers with progress and reply", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
						{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
						{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 2},
						{Kind: antigravity.EventProgress, Text: "正在恢复处理", Offset: 3},
					},
					NextFileID: "f1", NextOffset: 10,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventError, Text: "API error (attempt 3): timeout", Offset: 10}},
					NextFileID:   "f1", NextOffset: 20,
				}, nil
			case 3:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "恢复后的回复", Offset: 20}},
					NextFileID:   "f1", NextOffset: 30,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 30,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		if result := reply.snapshotResults()[0]; result.text != "恢复后的回复" {
			t.Fatalf("results = %+v", result)
		}
		if _, completed, failed, _, _ := reply.stream.snapshot(); completed != "本轮已完成" || failed != "" {
			t.Fatalf("completed=%q failed=%q", completed, failed)
		}
		assertNoAntigravityErrorOutput(t, reply)
	})

	t.Run("replayed pending error recovers", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			if calls == 1 {
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "pending 后的回复", Offset: 10}},
					NextFileID:   "f1", NextOffset: 20,
				}, nil
			}
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20,
			}, nil
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{
			ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_RUNNING",
		}, antigravity.Baseline{
			FileID: "f1", Offset: 0, HasHistory: true,
			PendingEvents: []antigravity.Event{
				{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
			},
		})
		waitForAntigravity(t, func() bool { return len(reply.snapshotResults()) == 1 })
		if result := reply.snapshotResults()[0]; result.text != "pending 后的回复" {
			t.Fatalf("results = %+v", result)
		}
		assertNoAntigravityErrorOutput(t, reply)
		if opens := reply.stream.openCount(); opens != 0 {
			t.Fatalf("pure pending error opened %d progress cards", opens)
		}
	})

	t.Run("pure pending error settles before next turn", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			if calls == 1 {
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "next turn", Offset: 20},
						{Kind: antigravity.EventReply, Text: "新一轮回复", Offset: 21},
					},
					NextFileID: "f1", NextOffset: 30,
				}, nil
			}
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 30,
			}, nil
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{
			ID: "conv-a", Title: "Alpha", RunState: "RUN_STATE_RUNNING",
		}, antigravity.Baseline{
			FileID: "f1", Offset: 10, HasHistory: true, CurrentTurnStart: 5,
			PendingEvents: []antigravity.Event{
				{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 6},
			},
		})
		waitForAntigravity(t, func() bool {
			return len(reply.snapshotTexts()) == 1 && len(reply.snapshotResults()) == 1
		})
		if opens := reply.stream.openCount(); opens != 0 {
			t.Fatalf("pure pending error opened %d progress cards", opens)
		}
		texts := reply.snapshotTexts()
		if texts[0] != "本轮未获得回复，Antigravity 错误：API error (attempt 1): EOF" {
			t.Fatalf("texts = %+v", texts)
		}
		results := reply.snapshotResults()
		if results[0].text != "新一轮回复" || strings.Contains(results[0].text, "API error") {
			t.Fatalf("results = %+v", results)
		}
	})
}

func TestAntigravityObserverReportsFinalErrorOnce(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	const prefix = "本轮未获得回复，Antigravity 错误："

	t.Run("without progress card", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
						{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
						{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 2},
					},
					NextFileID: "f1", NextOffset: 10,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 10,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return len(reply.snapshotTexts()) == 1 })
		texts := reply.snapshotTexts()
		if texts[0] != prefix+"API error (attempt 2): timeout" {
			t.Fatalf("texts = %+v", texts)
		}
		if results := reply.snapshotResults(); len(results) != 0 {
			t.Fatalf("final error must not produce a result: %+v", results)
		}
		if opens := reply.stream.openCount(); opens != 0 {
			t.Fatalf("pure error turn opened %d progress cards", opens)
		}
	})

	t.Run("with progress card", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
						{Kind: antigravity.EventProgress, Text: "已收到请求", Offset: 1},
						{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 2},
						{Kind: antigravity.EventError, Text: "API error (attempt 2): timeout", Offset: 3},
					},
					NextFileID: "f1", NextOffset: 10,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 10,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravity(t, func() bool { return reply.stream.failCount() == 1 })
		updates, _, failed, _, _ := reply.stream.snapshot()
		if failed != prefix+"API error (attempt 2): timeout" {
			t.Fatalf("failed = %q", failed)
		}
		if texts := reply.snapshotTexts(); len(texts) != 0 {
			t.Fatalf("card failure must not send duplicate text: %+v", texts)
		}
		content := strings.Join(updates, "\n")
		for _, unwanted := range []string{"API error", "attempt 1", "attempt 2", "错误："} {
			if strings.Contains(content, unwanted) {
				t.Fatalf("progress card contains transient error %q: %q", unwanted, content)
			}
		}
		if results := reply.snapshotResults(); len(results) != 0 {
			t.Fatalf("final error must not produce a result: %+v", results)
		}
	})
}

func TestAntigravityObserverClearsRecoveredErrorBeforeIdle(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)

	for _, testCase := range []struct {
		name    string
		recover antigravity.Event
	}{
		{name: "tool event", recover: antigravity.Event{Kind: antigravity.EventTool, Tool: "run_command", Offset: 2}},
		{name: "progress event", recover: antigravity.Event{Kind: antigravity.EventProgress, Text: "继续执行", Offset: 2}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
			client := &antigravityFakeClient{}
			calls := 0
			client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
				calls++
				if calls == 1 {
					return antigravity.ObserveResult{
						Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
						Events: []antigravity.Event{
							{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
							{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
							testCase.recover,
						},
						NextFileID: "f1", NextOffset: 10,
					}, nil
				}
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 10,
				}, nil
			}
			h := newAntigravityTestHandler(client)
			defer h.StopAntigravityObservers()
			h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
			waitForAntigravity(t, func() bool {
				_, _, failed, _, _ := reply.stream.snapshot()
				if strings.Contains(failed, "会话已空闲，本轮结果未确认。") {
					return true
				}
				for _, text := range reply.snapshotTexts() {
					if strings.Contains(text, "会话已空闲，本轮结果未确认。") {
						return true
					}
				}
				return false
			})
			_, _, failed, _, _ := reply.stream.snapshot()
			if strings.Contains(failed, "API error") {
				t.Fatalf("recovered error settled as final failure: %q", failed)
			}
			for _, text := range reply.snapshotTexts() {
				if strings.Contains(text, "API error") {
					t.Fatalf("recovered error settled as final text: %q", text)
				}
			}
			if results := reply.snapshotResults(); len(results) != 0 {
				t.Fatalf("unconfirmed turn must not produce a result: %+v", results)
			}
		})
	}
}

func TestAntigravityObserverWaitsWhenTailReadFails(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1}},
				NextFileID:   "f1", NextOffset: 1,
			}, nil
		case 2:
			return antigravity.ObserveResult{}, context.DeadlineExceeded
		case 3:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "尾读恢复后的回复", Offset: 1}},
				NextFileID:   "f1", NextOffset: 2,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 2,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravitySlow(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if result := reply.snapshotResults()[0]; result.text != "尾读恢复后的回复" {
		t.Fatalf("results = %+v", result)
	}
	if texts := reply.snapshotTexts(); len(texts) != 0 {
		t.Fatalf("tail read failure must not settle early: %+v", texts)
	}
	if _, _, failed, _, _ := reply.stream.snapshot(); failed != "" {
		t.Fatalf("tail read failure failed the progress card: %q", failed)
	}
}

func TestAntigravityObserverDoesNotReportErrorWhenCancelling(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_CANCELLING"},
				NextFileID:   "f1", NextOffset: 10,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 10,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravity(t, func() bool {
		_, _, failed, _, _ := reply.stream.snapshot()
		return strings.Contains(failed, "会话已空闲，本轮结果未确认。")
	})
	assertNoAntigravityErrorOutput(t, reply)
}

func TestAntigravityObserverKeepsErrorWhileBackgroundTaskRuns(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
	client := &antigravityFakeClient{}
	task := []antigravity.BackgroundTask{{ID: "task-a", Kind: antigravity.BackgroundTaskKindTask}}
	calls := 0
	client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
		calls++
		switch calls {
		case 1:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
				Events: []antigravity.Event{
					{Kind: antigravity.EventTurnInput, Text: "q", Offset: 0},
					{Kind: antigravity.EventError, Text: "API error (attempt 1): EOF", Offset: 1},
				},
				NextFileID: "f1", NextOffset: 10, ActiveTasks: task,
			}, nil
		case 2:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 10, ActiveTasks: task,
			}, nil
		case 3:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				Events:       []antigravity.Event{{Kind: antigravity.EventReply, Text: "后台任务完成后的回复", Offset: 10}},
				NextFileID:   "f1", NextOffset: 20, ActiveTasks: nil,
			}, nil
		default:
			return antigravity.ObserveResult{
				Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
				NextFileID:   "f1", NextOffset: 20, ActiveTasks: nil,
			}, nil
		}
	}
	h := newAntigravityTestHandler(client)
	defer h.StopAntigravityObservers()
	h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
	waitForAntigravitySlow(t, func() bool { return len(reply.snapshotResults()) == 1 })
	if result := reply.snapshotResults()[0]; result.text != "后台任务完成后的回复" {
		t.Fatalf("results = %+v", result)
	}
	if opens := reply.stream.openCount(); opens != 0 {
		t.Fatalf("pure error with blocking task opened %d progress cards", opens)
	}
	assertNoAntigravityErrorOutput(t, reply)
}

func TestAntigravityObserverIsolatesErrorsAcrossTurns(t *testing.T) {
	route := "feishu:bot:tenant:dm:chat:user"
	msg := antigravityTestMessage(route)
	const prefix = "本轮未获得回复，Antigravity 错误："

	t.Run("new turn input settles prior error and resets state", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventError, Text: "turn 1 error", Offset: 0}},
					NextFileID:   "f1", NextOffset: 1,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "turn 2", Offset: 1},
						{Kind: antigravity.EventError, Text: "turn 2 error", Offset: 2},
					},
					NextFileID: "f1", NextOffset: 3,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f1", NextOffset: 3,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravitySlow(t, func() bool { return len(reply.snapshotTexts()) == 2 })
		texts := reply.snapshotTexts()
		if texts[0] != prefix+"turn 1 error" {
			t.Fatalf("first turn error = %q", texts[0])
		}
		if texts[1] != prefix+"turn 2 error" || strings.Contains(texts[1], "turn 1 error") {
			t.Fatalf("second turn carried prior error: %+v", texts)
		}
	})

	t.Run("discontinuous reset clears prior error", func(t *testing.T) {
		reply := newAntigravityFakeReplier(platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: msg.AccountID, ChatID: msg.ChatID})
		client := &antigravityFakeClient{}
		calls := 0
		client.observeFn = func(conversationID, fileID string, offset int64) (antigravity.ObserveResult, error) {
			calls++
			switch calls {
			case 1:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_RUNNING"},
					Events:       []antigravity.Event{{Kind: antigravity.EventError, Text: "turn 1 error", Offset: 0}},
					NextFileID:   "f1", NextOffset: 1,
				}, nil
			case 2:
				return antigravity.ObserveResult{
					Conversation:  antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Discontinuous: true, NextFileID: "f2", NextOffset: 0,
				}, nil
			case 3:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					Events: []antigravity.Event{
						{Kind: antigravity.EventTurnInput, Text: "turn 2", Offset: 0},
						{Kind: antigravity.EventError, Text: "turn 2 error", Offset: 1},
					},
					NextFileID: "f2", NextOffset: 2,
				}, nil
			default:
				return antigravity.ObserveResult{
					Conversation: antigravity.Conversation{ID: conversationID, RunState: "RUN_STATE_IDLE"},
					NextFileID:   "f2", NextOffset: 2,
				}, nil
			}
		}
		h := newAntigravityTestHandler(client)
		defer h.StopAntigravityObservers()
		h.installAntigravityBinding(msg, route, reply, antigravity.Conversation{ID: "conv-a", Title: "Alpha"}, antigravity.Baseline{})
		waitForAntigravitySlow(t, func() bool { return len(reply.snapshotTexts()) == 2 })
		texts := reply.snapshotTexts()
		if !strings.Contains(texts[0], "会话日志已重置，本轮结果未确认。") {
			t.Fatalf("reset notice = %q", texts[0])
		}
		if texts[1] != prefix+"turn 2 error" || strings.Contains(texts[1], "turn 1 error") {
			t.Fatalf("post-reset turn carried prior error: %+v", texts)
		}
	})
}
