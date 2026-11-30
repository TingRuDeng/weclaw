package feishu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type dedupTestEventOptions struct {
	MessageID  string
	EventID    string
	ThreadID   string
	RootID     string
	CreateTime string
	Text       string
	ChatType   string
}

func TestHandleMessageEventDedupesSameFeishuMessageID(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_same", EventID: "evt_1", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 hello",
	})

	dispatches := dispatchFeishuEvents(adapter, event, event)

	if dispatches != 1 {
		t.Fatalf("dispatches=%d, want same message_id dispatched once", dispatches)
	}
}

func TestHandleMessageEventDedupesSameThreadContentWithDifferentMessageID(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_a", EventID: "evt_a", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 A 线程的水果是什么？",
	})
	second := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_b", EventID: "evt_b", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 A 线程的水果是什么？",
	})

	dispatches := dispatchFeishuEvents(adapter, first, second)

	if dispatches != 1 {
		t.Fatalf("dispatches=%d, want same thread/content duplicate dispatched once", dispatches)
	}
}

func TestHandleMessageEventDispatchesDifferentFeishuMessageID(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_a", EventID: "evt_a", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 hello A",
	})
	second := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_b", EventID: "evt_b", ThreadID: "omt_thread",
		CreateTime: "1719730001000", Text: "@_user_1 hello B",
	})

	dispatches := dispatchFeishuEvents(adapter, first, second)

	if dispatches != 2 {
		t.Fatalf("dispatches=%d, want different message_id dispatched twice", dispatches)
	}
}

func TestHandleMessageEventDoesNotDedupDifferentThreads(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_a", EventID: "evt_a", ThreadID: "omt_thread_a",
		CreateTime: "1719730000000", Text: "@_user_1 同一个问题",
	})
	second := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_b", EventID: "evt_b", ThreadID: "omt_thread_b",
		CreateTime: "1719730000000", Text: "@_user_1 同一个问题",
	})

	dispatches := dispatchFeishuEvents(adapter, first, second)

	if dispatches != 2 {
		t.Fatalf("dispatches=%d, want different threads dispatched twice", dispatches)
	}
}

func TestHandleMessageEventDoesNotContentDedupDM(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newDMEvent(dedupTestEventOptions{
		MessageID: "om_dm_a", EventID: "evt_dm_a",
		CreateTime: "1719730000000", Text: "hello",
	})
	second := newDMEvent(dedupTestEventOptions{
		MessageID: "om_dm_b", EventID: "evt_dm_b",
		CreateTime: "1719730000000", Text: "hello",
	})

	dispatches := dispatchFeishuEvents(adapter, first, second)

	if dispatches != 2 {
		t.Fatalf("dispatches=%d, want DM messages with different IDs dispatched twice", dispatches)
	}
}

func TestHandleMessageEventDedupesSameMessageAfterAdapterRestart(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "feishu-dedup.json")
	first := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first.SetDedupStateFile(stateFile)
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_replayed", EventID: "evt_replayed",
		CreateTime: "1719730000000", Text: "/cx ls",
	})

	if dispatchFeishuEvents(first, event) != 1 {
		t.Fatal("首次消息应正常分发")
	}

	second := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	second.SetDedupStateFile(stateFile)
	if dispatchFeishuEvents(second, event) != 0 {
		t.Fatal("重启后同一飞书消息不应再次分发")
	}
}

func TestFeishuEventDedupStateDropsExpiredEntries(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "feishu-dedup.json")
	base := time.Date(2026, 7, 8, 18, 0, 0, 0, time.UTC)
	first := newFeishuEventDeduper(10 * time.Minute)
	first.now = func() time.Time { return base }
	first.setStateFile(stateFile)
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_expired", EventID: "evt_expired",
		CreateTime: "1719730000000", Text: "/cx ls",
	})
	scope := ExtractFeishuSessionScope(event)
	if first.isDuplicate(event, scope) {
		t.Fatal("首次消息不应被判重")
	}

	second := newFeishuEventDeduper(10 * time.Minute)
	second.now = func() time.Time { return base.Add(11 * time.Minute) }
	second.setStateFile(stateFile)
	if second.isDuplicate(event, scope) {
		t.Fatal("超过 TTL 的持久化指纹不应继续判重")
	}
}

func TestFeishuDedupReservationCannotReleaseNewerOwner(t *testing.T) {
	base := time.Date(2026, 7, 13, 22, 0, 0, 0, time.UTC)
	deduper := newFeishuEventDeduper(time.Minute)
	now := base
	deduper.now = func() time.Time { return now }
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_owner", EventID: "evt_owner",
		CreateTime: "1719730000000", Text: "附件",
	})
	scope := ExtractFeishuSessionScope(event)
	first, duplicate := deduper.reserve(event, scope)
	if duplicate {
		t.Fatal("首次预约不应判重")
	}
	now = base.Add(2 * time.Minute)
	if _, duplicate = deduper.reserve(event, scope); duplicate {
		t.Fatal("过期后新处理者应取得预约")
	}
	first.release()
	if _, duplicate = deduper.reserve(event, scope); !duplicate {
		t.Fatal("旧处理者释放操作删除了新处理者的记录")
	}
}

func TestFeishuDedupReservationCannotCompleteAfterOwnershipChanged(t *testing.T) {
	base := time.Date(2026, 7, 13, 22, 0, 0, 0, time.UTC)
	deduper := newFeishuEventDeduper(time.Minute)
	now := base
	deduper.now = func() time.Time { return now }
	event := newDMEvent(dedupTestEventOptions{MessageID: "om_stale", EventID: "evt_stale", Text: "附件"})
	scope := ExtractFeishuSessionScope(event)
	first, _ := deduper.reserve(event, scope)
	now = base.Add(2 * time.Minute)
	second, duplicate := deduper.reserve(event, scope)
	if duplicate {
		t.Fatal("过期后新处理者应取得预约")
	}
	if owned, err := first.complete(); err != nil || owned {
		t.Fatal("失去所有权的旧处理者不应提交完成状态")
	}
	if owned, err := second.complete(); err != nil || !owned {
		t.Fatal("当前所有者应能提交完成状态")
	}
}

func TestFeishuDedupReservationIsNotPersistedBeforeCompletion(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "feishu-dedup.json")
	first := newFeishuEventDeduper(time.Minute)
	first.setStateFile(stateFile)
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_processing", EventID: "evt_processing",
		CreateTime: "1719730000000", Text: "附件",
	})
	scope := ExtractFeishuSessionScope(event)
	if _, duplicate := first.reserve(event, scope); duplicate {
		t.Fatal("首次预约不应判重")
	}
	second := newFeishuEventDeduper(time.Minute)
	second.setStateFile(stateFile)
	if _, duplicate := second.reserve(event, scope); duplicate {
		t.Fatal("未完成的处理中预约不应跨重启持久化")
	}
}

func TestFeishuDedupReservationRollsBackWhenPersistenceFails(t *testing.T) {
	deduper := newFeishuEventDeduper(time.Minute)
	// 把目标文件设置成已存在的目录，确保最终 rename 失败。
	deduper.setStateFile(t.TempDir())
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_persist_failure", EventID: "evt_persist_failure", Text: "/cx ls",
	})
	scope := ExtractFeishuSessionScope(event)
	reservation, duplicate := deduper.reserve(event, scope)
	if duplicate {
		t.Fatal("首次预约不应判重")
	}
	if owned, err := reservation.complete(); err == nil || owned {
		t.Fatalf("complete=(%t,%v), want persistence failure", owned, err)
	}
	reservation.release()
	if _, duplicate := deduper.reserve(event, scope); duplicate {
		t.Fatal("持久化失败后事件必须可重新取得处理权")
	}
}

func TestHandleMessageEventDoesNotDispatchWhenDedupPersistenceFails(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetDedupStateFile(t.TempDir())
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_persist_retry", EventID: "evt_persist_retry", Text: "/cx ls",
	})
	dispatches := 0
	dispatch := func(context.Context, platform.IncomingMessage, platform.Replier) { dispatches++ }

	if err := adapter.handleMessageEvent(context.Background(), event, dispatch); err == nil {
		t.Fatal("去重状态持久化失败时必须把事件交回平台重试")
	}
	if dispatches != 0 {
		t.Fatalf("dispatches=%d, want no business dispatch before durable admission", dispatches)
	}
	adapter.SetDedupStateFile(filepath.Join(t.TempDir(), "dedup.json"))
	if err := adapter.handleMessageEvent(context.Background(), event, dispatch); err != nil {
		t.Fatalf("retry error=%v", err)
	}
	if dispatches != 1 {
		t.Fatalf("dispatches=%d, want retry dispatched once", dispatches)
	}
}

func TestHandleMessageEventSkipsDedupAndDispatchQueueForUnauthorizedUser(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "feishu-dedup.json")
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetDedupStateFile(stateFile)
	adapter.SetAccessControl(platform.NewAccessControl([]string{"ou_allowed"}))

	// 通过 adapter.dispatches 直接占位一个“前序已授权排队任务”，不触发真实 dedup 落盘。
	stallStarted := make(chan struct{})
	releaseStall := make(chan struct{})
	stallTicket := adapter.dispatches.reserve("cli_a:dm:oc_1:ou_stranger", "stalled-task")
	go func() {
		stallTicket.runWithWaitNotice(context.Background(), dispatchWaitOptions{
			dispatch: func() {
				close(stallStarted)
				<-releaseStall
			},
		})
	}()
	<-stallStarted
	defer close(releaseStall)

	unauthEvent := newDMEvent(dedupTestEventOptions{
		MessageID: "om_unauth", EventID: "evt_unauth", CreateTime: "1719730001000", Text: "hi",
	})
	unauthEvent.Event.Sender.SenderId.OpenId = stringPtr("ou_stranger")
	unauthDispatched := make(chan struct{})
	if err := adapter.handleMessageEvent(context.Background(), unauthEvent, func(context.Context, platform.IncomingMessage, platform.Replier) {
		close(unauthDispatched)
	}); err != nil {
		t.Fatalf("unauth handleMessageEvent err=%v", err)
	}
	select {
	case <-unauthDispatched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("unauthorized message blocked on group/session dispatch queue")
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("unauthorized message created dedup state file: %v", err)
	}
}

func TestFeishuEventDeduperEvictsOldestBeyondMaxEntries(t *testing.T) {
	now := time.Unix(1000, 0)
	d := newFeishuEventDeduper(time.Hour)
	d.maxEntries = 3
	d.now = func() time.Time { return now }

	for i := 1; i <= 5; i++ {
		now = now.Add(time.Second)
		ev := newDMEvent(dedupTestEventOptions{
			MessageID: fmt.Sprintf("om_%d", i), EventID: fmt.Sprintf("evt_%d", i),
			CreateTime: "1719730000000", Text: "hi",
		})
		res, dup := d.reserve(ev, ExtractFeishuSessionScope(ev))
		if dup {
			t.Fatalf("unexpected dup for %d", i)
		}
		if _, err := res.complete(); err != nil {
			t.Fatal(err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.seen) > 3 {
		t.Fatalf("deduper seen=%d, want <= 3", len(d.seen))
	}
}

// dispatchFeishuEvents 统计事件进入 adapter 后实际分发到 messaging 的次数。
func dispatchFeishuEvents(adapter *Adapter, events ...*larkim.P2MessageReceiveV1) int {
	dispatches := 0
	for _, event := range events {
		_ = adapter.handleMessageEvent(context.Background(), event, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
			dispatches++
		})
	}
	return dispatches
}

// newDispatchableGroupEvent 构造默认可触发 agent 的飞书群聊事件。
func newDispatchableGroupEvent(opts dedupTestEventOptions) *larkim.P2MessageReceiveV1 {
	event := newMessageEvent("group", "text", fmt.Sprintf(`{"text":%q}`, opts.Text))
	setMessageIdentity(event, opts)
	event.Event.Message.ThreadId = stringPtr(opts.ThreadID)
	event.Event.Message.RootId = stringPtr(opts.RootID)
	event.Event.Message.Mentions = []*larkim.MentionEvent{newTypedMention("ou_bot_open_id", "app")}
	return event
}

// newDMEvent 构造飞书私聊事件，验证群聊内容指纹不会影响 DM。
func newDMEvent(opts dedupTestEventOptions) *larkim.P2MessageReceiveV1 {
	event := newMessageEvent("p2p", "text", fmt.Sprintf(`{"text":%q}`, opts.Text))
	setMessageIdentity(event, opts)
	return event
}

// setMessageIdentity 设置飞书事件和消息 ID，便于覆盖去重边界。
func setMessageIdentity(event *larkim.P2MessageReceiveV1, opts dedupTestEventOptions) {
	event.EventV2Base.Header.EventID = opts.EventID
	event.Event.Message.MessageId = stringPtr(opts.MessageID)
	event.Event.Message.CreateTime = stringPtr(opts.CreateTime)
}
