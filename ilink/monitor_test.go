package ilink

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestWriteSyncDataAtomicallyReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sync.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSyncData(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("data=%q err=%v, want new", data, err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".sync-*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files=%v err=%v, want none", matches, err)
	}
}

func TestNewMonitorRejectsEmptyBotID(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	client := NewClient(&Credentials{BotToken: "secret"})
	if _, err := NewMonitor(client, nil); err == nil {
		t.Fatal("NewMonitor should reject an empty bot id")
	}
}

func TestSortMessagesForDispatchUsesSeqThenMessageID(t *testing.T) {
	messages := []WeixinMessage{
		{Seq: 2, MessageID: 20, FromUserID: "u1"},
		{Seq: 1, MessageID: 10, FromUserID: "u1"},
		{MessageID: 30, FromUserID: "u1"},
		{MessageID: 25, FromUserID: "u1"},
	}

	sortMessagesForDispatch(messages)

	var got []int64
	for _, msg := range messages {
		got = append(got, msg.MessageID)
	}
	want := []int64{10, 20, 25, 30}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("message ids = %#v, want %#v", got, want)
	}
}

func TestMonitorSerializesMessagesFromSameUser(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondHandled := make(chan struct{})
	handled := make(chan string, 2)
	monitor := &Monitor{
		queues: make(map[string]*monitorMessageQueue),
		handler: func(_ context.Context, _ *Client, msg WeixinMessage) {
			text := msg.ItemList[0].TextItem.Text
			handled <- text
			if text == "first" {
				close(firstEntered)
				<-releaseFirst
				return
			}
			close(secondHandled)
		},
	}

	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "first"))
	<-firstEntered
	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "second"))

	select {
	case <-secondHandled:
		t.Fatal("同一用户第二条消息不应在第一条完成前处理")
	case <-time.After(20 * time.Millisecond):
	}

	close(releaseFirst)
	select {
	case <-secondHandled:
	case <-time.After(time.Second):
		t.Fatal("同一用户第二条消息未在第一条完成后处理")
	}

	if got := []string{<-handled, <-handled}; !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("handled = %#v, want first/second", got)
	}
}

func TestMonitorAllowsDifferentUsersInParallel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	secondHandled := make(chan struct{})
	releaseFirst := make(chan struct{})
	monitor := &Monitor{
		queues: make(map[string]*monitorMessageQueue),
		handler: func(_ context.Context, _ *Client, msg WeixinMessage) {
			text := msg.ItemList[0].TextItem.Text
			if text == "first" {
				close(firstEntered)
				<-releaseFirst
				return
			}
			close(secondHandled)
		},
	}

	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "first"))
	<-firstEntered
	monitor.enqueueMessage(ctx, textMonitorMessage("u2", "second"))

	select {
	case <-secondHandled:
	case <-time.After(time.Second):
		t.Fatal("不同用户消息应允许并行处理")
	}
	close(releaseFirst)
}

func TestFullUserQueueDoesNotHoldGlobalQueueLock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fullQueue := make(chan queuedWeixinMessage, 1)
	fullQueue <- queuedWeixinMessage{message: textMonitorMessage("u1", "queued")}
	secondHandled := make(chan struct{})
	monitor := &Monitor{
		queues: map[string]*monitorMessageQueue{"u1": {ch: fullQueue}},
		handler: func(_ context.Context, _ *Client, msg WeixinMessage) {
			if msg.FromUserID == "u2" {
				close(secondHandled)
			}
		},
	}
	blockedSendDone := make(chan struct{})
	go func() {
		monitor.enqueueMessage(ctx, textMonitorMessage("u1", "blocked"))
		close(blockedSendDone)
	}()

	secondEnqueueDone := make(chan struct{})
	go func() {
		monitor.enqueueMessage(ctx, textMonitorMessage("u2", "independent"))
		close(secondEnqueueDone)
	}()
	select {
	case <-secondHandled:
	case <-time.After(time.Second):
		t.Fatal("full u1 queue blocked independent u2 queue")
	}
	<-secondEnqueueDone
	cancel()
	select {
	case <-blockedSendDone:
	case <-time.After(time.Second):
		t.Fatal("blocked u1 enqueue did not observe cancellation")
	}
}

func TestProcessUpdateResponseAdvancesCursorAfterDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	monitor := &Monitor{
		getUpdatesBuf: "before",
		bufPath:       t.TempDir() + "/sync.json",
		queues:        make(map[string]*monitorMessageQueue),
		handler: func(context.Context, *Client, WeixinMessage) {
			close(entered)
			<-release
		},
	}
	done := make(chan bool, 1)
	go func() {
		done <- monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
			GetUpdatesBuf: "after",
			Msgs:          []WeixinMessage{textMonitorMessage("u1", "hello")},
		})
	}()
	<-entered
	if monitor.getUpdatesBuf != "before" {
		t.Fatalf("cursor=%q, should not advance before dispatch completes", monitor.getUpdatesBuf)
	}
	close(release)
	if ok := <-done; !ok || monitor.getUpdatesBuf != "after" {
		t.Fatalf("processed=%v cursor=%q, want after", ok, monitor.getUpdatesBuf)
	}
}

func TestProcessUpdateResponseDoesNotWaitForAsyncHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	monitor := &Monitor{
		getUpdatesBuf: "before",
		bufPath:       t.TempDir() + "/sync.json",
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(context.Context, *Client, WeixinMessage) {
			close(entered)
			<-release
		},
	}
	done := make(chan bool, 1)
	go func() {
		done <- monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
			GetUpdatesBuf: "after",
			Msgs:          []WeixinMessage{textMonitorMessage("u1", "long task")},
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("async handler did not start")
	}
	select {
	case ok := <-done:
		if !ok || monitor.getUpdatesBuf != "after" {
			t.Fatalf("processed=%v cursor=%q, want async cursor advance", ok, monitor.getUpdatesBuf)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("processUpdateResponse waited for long handler")
	}
	close(release)
}

func TestAsyncMonitorKeepsPerUserQueueSerialized(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondHandled := make(chan struct{})
	monitor := &Monitor{
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(_ context.Context, _ *Client, msg WeixinMessage) {
			if msg.ItemList[0].TextItem.Text == "first" {
				close(firstEntered)
				<-releaseFirst
				return
			}
			close(secondHandled)
		},
	}
	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "first"))
	<-firstEntered
	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "second"))
	select {
	case <-secondHandled:
		t.Fatal("same-user async messages must remain serialized")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseFirst)
	select {
	case <-secondHandled:
	case <-time.After(time.Second):
		t.Fatal("second async message was not dispatched after first completed")
	}
}

func TestMonitorRemovesIdleUserQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handled := make(chan struct{})
	monitor := &Monitor{
		queues: make(map[string]*monitorMessageQueue),
		handler: func(context.Context, *Client, WeixinMessage) {
			close(handled)
		},
	}

	monitor.enqueueMessage(ctx, textMonitorMessage("u1", "hello"))
	<-handled
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		monitor.queuesMu.Lock()
		count := len(monitor.queues)
		monitor.queuesMu.Unlock()
		if count == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("handled user queue was not removed")
}

func TestAggregateWeixinMessagesMergesTextAndAttachments(t *testing.T) {
	first := textMonitorMessage("u1", "第一句")
	first.MessageID = 1
	second := textMonitorMessage("u1", "第二句")
	second.MessageID = 2
	second.ItemList = append(second.ItemList, MessageItem{
		Type:      ItemTypeImage,
		ImageItem: &ImageItem{URL: "https://example.com/a.png"},
	})

	got := aggregateWeixinMessages([]WeixinMessage{first, second})

	if got.MessageID != 2 {
		t.Fatalf("MessageID=%d, want latest message id 2", got.MessageID)
	}
	if len(got.ItemList) != 2 {
		t.Fatalf("items=%#v, want text plus image", got.ItemList)
	}
	if got.ItemList[0].TextItem == nil || got.ItemList[0].TextItem.Text != "第一句\n第二句" {
		t.Fatalf("merged text=%#v, want joined text", got.ItemList[0].TextItem)
	}
	if got.ItemList[1].ImageItem == nil {
		t.Fatalf("second item=%#v, want image attachment", got.ItemList[1])
	}
}

func TestRunMessageQueueFlushesBeforeCommand(t *testing.T) {
	queue := make(chan queuedWeixinMessage, 4)
	entry := &monitorMessageQueue{ch: queue}
	got := make(chan WeixinMessage, 2)
	monitor := &Monitor{
		client:          &Client{},
		handler:         func(ctx context.Context, client *Client, msg WeixinMessage) { got <- msg },
		aggregateWindow: time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go monitor.runMessageQueue(ctx, "u1", entry)

	queue <- queuedWeixinMessage{message: textMonitorMessage("u1", "第一句")}
	queue <- queuedWeixinMessage{message: textMonitorMessage("u1", "/status")}

	first := <-got
	second := <-got
	if first.ItemList[0].TextItem.Text != "第一句" {
		t.Fatalf("first text=%q, want aggregated text before command", first.ItemList[0].TextItem.Text)
	}
	if second.ItemList[0].TextItem.Text != "/status" {
		t.Fatalf("second text=%q, want command flushed immediately", second.ItemList[0].TextItem.Text)
	}
}

func TestCalcBackoffUsesFixedSteps(t *testing.T) {
	monitor := &Monitor{}
	want := []time.Duration{
		3 * time.Second,
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, expected := range want {
		monitor.failures = i + 1
		if got := monitor.calcBackoff(); got != expected {
			t.Fatalf("failures=%d backoff=%s, want %s", monitor.failures, got, expected)
		}
	}
}

func TestMonitorBusinessErrorsUseOrSemanticsAndBackoff(t *testing.T) {
	for _, response := range []string{
		`{"ret":1,"errcode":0,"errmsg":"busy"}`,
		`{"ret":0,"errcode":123,"errmsg":"busy"}`,
	} {
		t.Run(response, func(t *testing.T) {
			t.Setenv("WECLAW_HOME", t.TempDir())
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			monitor, err := NewMonitor(NewClient(&Credentials{
				BotToken: "token", ILinkBotID: "bot-1", BaseURL: server.URL,
			}), nil)
			if err != nil {
				t.Fatal(err)
			}
			sentinel := time.Unix(123, 0)
			monitor.setLastActivity(sentinel)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()

			if err := monitor.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run() error=%v, want deadline", err)
			}
			if monitor.failures != 1 {
				t.Fatalf("failures=%d, want one business failure", monitor.failures)
			}
			if got := monitor.LastActivity(); !got.Equal(sentinel) {
				t.Fatalf("lastActivity=%v, business error must not refresh success activity", got)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("requests=%d, business error should enter backoff before retry", got)
			}
		})
	}
}

func TestRecoverSessionExpiredWithCursorUsesShortBackoff(t *testing.T) {
	monitor := &Monitor{
		getUpdatesBuf: "stale-cursor",
		bufPath:       filepath.Join(t.TempDir(), "sync.json"),
	}

	backoff := monitor.recoverExpiredSession()

	if backoff != sessionExpiredBackoff {
		t.Fatalf("backoff=%s, want %s", backoff, sessionExpiredBackoff)
	}
	if monitor.getUpdatesBuf != "" {
		t.Fatalf("cursor=%q, want empty", monitor.getUpdatesBuf)
	}
	data, err := os.ReadFile(monitor.bufPath)
	if err != nil {
		t.Fatalf("read persisted cursor: %v", err)
	}
	if string(data) != `{"get_updates_buf":""}` {
		t.Fatalf("persisted cursor=%s, want empty", data)
	}
}

func TestRecoverSessionExpiredWithoutCursorUsesFatalBackoff(t *testing.T) {
	monitor := &Monitor{}

	backoff := monitor.recoverExpiredSession()

	if backoff != fatalSessionBackoff {
		t.Fatalf("backoff=%s, want %s", backoff, fatalSessionBackoff)
	}
}

func TestFullQueueWaiterIsNotOrphanedOnIdleDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var handledCount atomic.Int32
	allDone := make(chan struct{})
	monitor := &Monitor{
		queues: make(map[string]*monitorMessageQueue),
		handler: func(_ context.Context, _ *Client, msg WeixinMessage) {
			if msg.MessageID == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			if handledCount.Add(1) == 66 {
				close(allDone)
			}
		},
	}
	msgWithID := func(id int64) WeixinMessage {
		msg := textMonitorMessage("u1", "msg")
		msg.MessageID = id
		return msg
	}

	firstAck, ok := monitor.enqueueMessageWithAck(ctx, msgWithID(1))
	if !ok {
		t.Fatal("first enqueue failed")
	}
	<-firstEntered

	acks := make([]<-chan struct{}, 0, 65)
	acks = append(acks, firstAck)
	for i := int64(2); i <= 65; i++ {
		ack, ok := monitor.enqueueMessageWithAck(ctx, msgWithID(i))
		if !ok {
			t.Fatalf("enqueue %d failed", i)
		}
		acks = append(acks, ack)
	}

	lastAckCh := make(chan (<-chan struct{}), 1)
	go func() {
		ack, ok := monitor.enqueueMessageWithAck(ctx, msgWithID(66))
		if ok {
			lastAckCh <- ack
		}
	}()

	// 等待第 66 条消息确定已进入 pendingSenders 并阻塞在满通道上，再放行前 65 条排空。
	deadline := time.Now().Add(time.Second)
	for {
		monitor.queuesMu.Lock()
		entry := monitor.queues["u1"]
		pending := 0
		if entry != nil {
			pending = entry.pendingSenders
		}
		monitor.queuesMu.Unlock()
		if pending == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(releaseFirst)
			t.Fatal("66th message did not register as pending sender")
		}
		time.Sleep(time.Millisecond)
	}

	close(releaseFirst)
	var lastAck <-chan struct{}
	select {
	case lastAck = <-lastAckCh:
	case <-time.After(2 * time.Second):
		t.Fatal("66th message blocked or failed after queue drained")
	}
	acks = append(acks, lastAck)
	for i, ack := range acks {
		select {
		case <-ack:
		case <-time.After(2 * time.Second):
			t.Fatalf("message %d ack was orphaned", i+1)
		}
	}
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("not all 66 messages were handled")
	}
}

func textMonitorMessage(userID string, text string) WeixinMessage {
	return WeixinMessage{
		FromUserID:   userID,
		MessageType:  MessageTypeUser,
		MessageState: MessageStateFinish,
		ItemList: []MessageItem{{
			Type:     ItemTypeText,
			TextItem: &TextItem{Text: text},
		}},
	}
}
