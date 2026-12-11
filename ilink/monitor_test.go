package ilink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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
	secondEntered := make(chan struct{})
	monitor := &Monitor{
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
			accept()
			text := msg.ItemList[0].TextItem.Text
			if text == "first" {
				close(firstEntered)
				<-releaseFirst
				return
			}
			close(secondEntered)
		},
	}

	if _, ok := monitor.enqueueQueuedMessage(ctx, textMonitorMessage("u1", "first"), nil, nil); !ok {
		t.Fatal("first enqueue failed")
	}
	<-firstEntered
	if _, ok := monitor.enqueueQueuedMessage(ctx, textMonitorMessage("u1", "second"), nil, nil); !ok {
		t.Fatal("second enqueue failed")
	}

	select {
	case <-secondEntered:
		t.Fatal("同一用户第二条消息不应在第一条完成前处理")
	default:
	}

	close(releaseFirst)
	select {
	case <-secondEntered:
	case <-time.After(time.Second):
		t.Fatal("同一用户第二条消息未在第一条完成后处理")
	}
}

func TestMonitorAllowsDifferentUsersInParallel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	monitor := &Monitor{
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
			accept()
			if msg.ItemList[0].TextItem.Text == "first" {
				close(firstEntered)
				<-releaseFirst
				return
			}
			close(secondEntered)
		},
	}

	if _, ok := monitor.enqueueQueuedMessage(ctx, textMonitorMessage("u1", "first"), nil, nil); !ok {
		t.Fatal("first enqueue failed")
	}
	<-firstEntered
	if _, ok := monitor.enqueueQueuedMessage(ctx, textMonitorMessage("u2", "second"), nil, nil); !ok {
		t.Fatal("second enqueue failed")
	}

	select {
	case <-secondEntered:
	case <-time.After(time.Second):
		t.Fatal("不同用户消息应允许并行处理")
	}
	close(releaseFirst)
}

func TestEnqueueDoesNotBlockOnUserBacklog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	handled := make(chan int64, 80)
	monitor := &Monitor{
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
			accept()
			if msg.MessageID == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			handled <- msg.MessageID
		},
	}

	first := textMonitorMessage("u1", "first")
	first.MessageID = 1
	if _, ok := monitor.enqueueQueuedMessage(ctx, first, nil, nil); !ok {
		t.Fatal("first enqueue failed")
	}
	<-firstEntered

	enqueueDone := make(chan struct{})
	go func() {
		defer close(enqueueDone)
		for id := int64(2); id <= 66; id++ {
			msg := textMonitorMessage("u1", "backlog")
			msg.MessageID = id
			if _, ok := monitor.enqueueQueuedMessage(ctx, msg, nil, nil); !ok {
				return
			}
		}
	}()
	select {
	case <-enqueueDone:
	case <-time.After(time.Second):
		t.Fatal("backlogged user queue blocked the enqueue path")
	}

	close(releaseFirst)
	for id := int64(1); id <= 66; id++ {
		select {
		case got := <-handled:
			if got != id {
				t.Fatalf("handled id=%d, want %d", got, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("message %d was orphaned after the backlog drained", id)
		}
	}
}

func TestProcessUpdateResponseFiltersInvalidMessagesBeforeAggregation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bufPath := filepath.Join(t.TempDir(), "sync.json")
	handled := make(chan WeixinMessage, 2)
	monitor := &Monitor{
		bufPath:       bufPath,
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
	}
	monitor.SetMessageFilter(func(msg WeixinMessage) bool {
		return msg.MessageType == MessageTypeUser &&
			msg.MessageState == MessageStateFinish &&
			!strings.HasPrefix(msg.ClientID, "weclaw:")
	})
	monitor.handler = func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
		accept()
		handled <- msg
	}
	monitor.SetAggregationWindow(time.Hour)

	first := textMonitorMessage("u1", "first")
	first.MessageID = 1
	first.ContextToken = "ctx-1"
	generating := textMonitorMessage("u1", "generating")
	generating.MessageID = 2
	generating.MessageState = MessageStateGenerating
	generating.ContextToken = "ctx-generating"
	second := textMonitorMessage("u1", "second")
	second.MessageID = 3
	second.ContextToken = "ctx-3"
	echo := textMonitorMessage("u1", "echo")
	echo.MessageID = 4
	echo.ClientID = "weclaw:echo"
	bot := textMonitorMessage("u1", "bot")
	bot.MessageID = 5
	bot.MessageType = MessageTypeBot
	command := textMonitorMessage("u1", "/status")
	command.MessageID = 6
	command.ContextToken = "ctx-command"

	if err := monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
		GetUpdatesBuf: "batch-1",
		Msgs:          []WeixinMessage{first, generating, second, echo, bot, command},
	}); err != nil {
		t.Fatal(err)
	}

	firstHandled := <-handled
	secondHandled := <-handled
	var aggregated, commandMessage WeixinMessage
	for _, msg := range []WeixinMessage{firstHandled, secondHandled} {
		if len(msg.ItemList) > 0 && msg.ItemList[0].TextItem != nil && msg.ItemList[0].TextItem.Text == "first\nsecond" {
			aggregated = msg
		} else {
			commandMessage = msg
		}
	}
	if aggregated.MessageID != second.MessageID || aggregated.ContextToken != second.ContextToken {
		t.Fatalf("aggregated identity=(%d,%q), want last valid (%d,%q)",
			aggregated.MessageID, aggregated.ContextToken, second.MessageID, second.ContextToken)
	}
	if aggregated.ItemList[0].TextItem == nil || aggregated.ItemList[0].TextItem.Text != "first\nsecond" {
		t.Fatalf("aggregated text=%#v, want only valid messages", aggregated.ItemList[0].TextItem)
	}
	if commandMessage.MessageID != command.MessageID {
		t.Fatalf("command id=%d, want %d", commandMessage.MessageID, command.MessageID)
	}
	if got := monitor.fetchCursor(); got != "batch-1" {
		t.Fatalf("fetch cursor=%q, want batch-1", got)
	}
	if got := monitor.committedCursor(); got != "batch-1" {
		t.Fatalf("committed cursor=%q, want batch-1", got)
	}
}

func TestProcessUpdateResponseAllInvalidBatchAdvancesCursor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bufPath := filepath.Join(t.TempDir(), "sync.json")
	handlerCalled := make(chan struct{}, 1)
	monitor := &Monitor{
		bufPath:       bufPath,
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(context.Context, *Client, WeixinMessage, func()) {
			handlerCalled <- struct{}{}
		},
	}
	monitor.SetMessageFilter(func(WeixinMessage) bool { return false })

	msg := textMonitorMessage("u1", "ignored")
	msg.MessageID = 9
	if err := monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
		GetUpdatesBuf: "all-invalid", Msgs: []WeixinMessage{msg},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handlerCalled:
		t.Fatal("filtered message must not reach the handler")
	default:
	}
	if got := monitor.fetchCursor(); got != "all-invalid" {
		t.Fatalf("fetch cursor=%q, want all-invalid", got)
	}
	if got := monitor.committedCursor(); got != "all-invalid" {
		t.Fatalf("committed cursor=%q, want all-invalid", got)
	}
	assertSyncCursor(t, bufPath, "all-invalid")
}

func TestStopDoesNotWaitForSlowMediaOrOtherUsers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bufPath := filepath.Join(t.TempDir(), "sync.json")
	if err := writeSyncData(bufPath, []byte(`{"get_updates_buf":"old"}`)); err != nil {
		t.Fatal(err)
	}
	mediaEntered := make(chan struct{})
	releaseMedia := make(chan struct{})
	mediaAccepted := make(chan struct{})
	stopHandled := make(chan struct{})
	bodyHandled := make(chan struct{})

	var persistedMu sync.Mutex
	var persisted []string
	monitor := &Monitor{
		bufPath:       bufPath,
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
	}
	monitor.handler = func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
		switch weixinMessageText(msg) {
		case "media":
			close(mediaEntered)
			<-releaseMedia
			accept()
			close(mediaAccepted)
		case "/stop":
			accept()
			close(stopHandled)
		case "body":
			accept()
			close(bodyHandled)
		default:
			accept()
		}
	}
	monitor.persistHook = func(buf string) error {
		persistedMu.Lock()
		persisted = append(persisted, buf)
		persistedMu.Unlock()
		return writeSyncData(bufPath, []byte(fmt.Sprintf(`{"get_updates_buf":%q}`, buf)))
	}
	monitor.loadBuf()

	requests := make(chan string, 8)
	responses := make(chan *GetUpdatesResponse)
	monitor.getUpdates = func(ctx context.Context, buf string) (*GetUpdatesResponse, error) {
		select {
		case requests <- buf:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case resp := <-responses:
			return resp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	runDone := make(chan error, 1)
	go func() { runDone <- monitor.Run(ctx) }()

	if got := <-requests; got != "old" {
		t.Fatalf("initial fetch cursor=%q, want old", got)
	}
	responses <- &GetUpdatesResponse{
		GetUpdatesBuf: "c1",
		Msgs:          []WeixinMessage{withMessageText("media", "u1", 1)},
	}
	<-mediaEntered
	if got := <-requests; got != "c1" {
		t.Fatalf("next fetch cursor=%q, want c1 while media download is blocked", got)
	}
	assertSyncCursor(t, bufPath, "old")

	responses <- &GetUpdatesResponse{
		GetUpdatesBuf: "c2",
		Msgs:          []WeixinMessage{withMessageText("/stop", "u1", 2)},
	}
	select {
	case <-stopHandled:
	case <-time.After(time.Second):
		t.Fatal("/stop was blocked behind the same user's slow media")
	}
	if got := <-requests; got != "c2" {
		t.Fatalf("next fetch cursor=%q, want c2", got)
	}

	responses <- &GetUpdatesResponse{
		GetUpdatesBuf: "c3",
		Msgs:          []WeixinMessage{withMessageText("body", "u2", 3)},
	}
	select {
	case <-bodyHandled:
	case <-time.After(time.Second):
		t.Fatal("another user's message was blocked behind the slow media")
	}
	if got := <-requests; got != "c3" {
		t.Fatalf("next fetch cursor=%q, want c3", got)
	}
	assertSyncCursor(t, bufPath, "old")
	if got := monitor.committedCursor(); got != "old" {
		t.Fatalf("committed cursor=%q, want old before the prefix is accepted", got)
	}

	close(releaseMedia)
	<-mediaAccepted
	assertSyncCursor(t, bufPath, "c3")
	if got := monitor.committedCursor(); got != "c3" {
		t.Fatalf("committed cursor=%q, want c3", got)
	}
	persistedMu.Lock()
	gotPersisted := append([]string(nil), persisted...)
	persistedMu.Unlock()
	if want := []string{"c1", "c2", "c3"}; !reflect.DeepEqual(gotPersisted, want) {
		t.Fatalf("committed sequence=%v, want %v", gotPersisted, want)
	}

	cancel()
	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
}

func TestSameBatchTextStartsBeforeStopAndStopBypassesSlowHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	textStarted := make(chan struct{})
	releaseText := make(chan struct{})
	textFinished := make(chan struct{})
	stopHandled := make(chan struct{})
	monitor := &Monitor{
		bufPath:         filepath.Join(t.TempDir(), "sync.json"),
		queues:          make(map[string]*monitorMessageQueue),
		dispatchAsync:   true,
		aggregateWindow: time.Hour,
	}
	monitor.handler = func(_ context.Context, _ *Client, msg WeixinMessage, accept func()) {
		if weixinMessageText(msg) == "/stop" {
			accept()
			close(stopHandled)
			return
		}
		close(textStarted)
		<-releaseText
		accept()
		close(textFinished)
	}

	text := withMessageText("body", "u1", 1)
	stop := withMessageText("/stop", "u1", 2)
	if err := monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
		GetUpdatesBuf: "batch-stop", Msgs: []WeixinMessage{text, stop},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-textStarted:
	case <-time.After(time.Second):
		t.Fatal("text before /stop was not flushed when the control command arrived")
	}
	select {
	case <-stopHandled:
	case <-time.After(time.Second):
		t.Fatal("/stop waited for the same-batch text handler to finish")
	}
	select {
	case <-textFinished:
		t.Fatal("test expected the text handler to still be blocked")
	default:
	}
	close(releaseText)
	select {
	case <-textFinished:
	case <-time.After(time.Second):
		t.Fatal("text handler did not finish after release")
	}
}

func TestMonitorRemovesIdleUserQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	handled := make(chan struct{})
	monitor := &Monitor{
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		handler: func(context.Context, *Client, WeixinMessage, func()) {
			close(entered)
			<-release
			close(handled)
		},
	}

	if _, ok := monitor.enqueueQueuedMessage(ctx, textMonitorMessage("u1", "hello"), nil, nil); !ok {
		t.Fatal("enqueue failed")
	}
	<-entered
	monitor.queuesMu.Lock()
	entry := monitor.queues["u1"]
	monitor.queuesMu.Unlock()
	if entry == nil {
		t.Fatal("user queue was not created")
	}
	close(release)
	<-handled
	select {
	case <-entry.done:
	case <-time.After(time.Second):
		t.Fatal("handled user queue was not removed")
	}
}

func TestProcessUpdateResponseReportsCommitFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	commitFailure := errors.New("disk unavailable")
	handled := make(chan struct{})
	monitor := &Monitor{
		bufPath:       filepath.Join(t.TempDir(), "sync.json"),
		queues:        make(map[string]*monitorMessageQueue),
		dispatchAsync: true,
		persistHook:   func(string) error { return commitFailure },
		handler: func(_ context.Context, _ *Client, _ WeixinMessage, accept func()) {
			accept()
			close(handled)
		},
	}
	if err := monitor.processUpdateResponse(ctx, &GetUpdatesResponse{
		GetUpdatesBuf: "batch-fail",
		Msgs:          []WeixinMessage{textMonitorMessage("u1", "hello")},
	}); err != nil {
		t.Fatal(err)
	}
	<-handled
	if err := monitor.commitError(); !errors.Is(err, commitFailure) {
		t.Fatalf("commit error=%v, want %v", err, commitFailure)
	}
}

func TestAggregateWeixinMessagesMergesTextAndAttachments(t *testing.T) {
	first := textMonitorMessage("u1", "第一句")
	first.MessageID = 1
	second := textMonitorMessage("u1", "第二句")
	second.MessageID = 2
	second.ContextToken = "ctx-2"
	second.ItemList = append(second.ItemList, MessageItem{
		Type:      ItemTypeImage,
		ImageItem: &ImageItem{URL: "https://example.com/a.png"},
	})

	got := aggregateWeixinMessages([]WeixinMessage{first, second})

	if got.MessageID != 2 || got.ContextToken != "ctx-2" {
		t.Fatalf("identity=(%d,%q), want latest message identity (2,ctx-2)", got.MessageID, got.ContextToken)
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
		fetchBuf: "stale-cursor",
		bufPath:  filepath.Join(t.TempDir(), "sync.json"),
	}

	backoff := monitor.recoverExpiredSession()

	if backoff != sessionExpiredBackoff {
		t.Fatalf("backoff=%s, want %s", backoff, sessionExpiredBackoff)
	}
	if monitor.fetchCursor() != "" {
		t.Fatalf("cursor=%q, want empty", monitor.fetchCursor())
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

func assertSyncCursor(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sync cursor: %v", err)
	}
	var state syncData
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode sync cursor %q: %v", data, err)
	}
	if state.GetUpdatesBuf != want {
		t.Fatalf("persisted cursor=%q, want %q", state.GetUpdatesBuf, want)
	}
}

func withMessageText(text string, userID string, messageID int64) WeixinMessage {
	msg := textMonitorMessage(userID, text)
	msg.MessageID = messageID
	return msg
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

// TestSameBatchNormalCommandWaitsForPrecedingTextStarted 验证同批正文后的普通命令
// 必须等待正文进入 handler（started 信号）后才启动，不能与正文并发抢跑。
func TestSameBatchNormalCommandWaitsForPrecedingTextStarted(t *testing.T) {
	textStarted := make(chan struct{})
	commandStarted := make(chan struct{})
	m := &Monitor{
		handler: func(_ context.Context, _ *Client, msg WeixinMessage, _ func()) {
			switch weixinMessageText(msg) {
			case "正文":
				close(textStarted)
			case "/guide 继续":
				close(commandStarted)
			}
		},
		dispatchAsync:   true,
		aggregateWindow: time.Hour,
	}
	entry := newMonitorMessageQueue()
	first := queuedWeixinMessage{
		message: WeixinMessage{ItemList: []MessageItem{{Type: ItemTypeText, TextItem: &TextItem{Text: "正文"}}}},
		started: make(chan struct{}),
		accept:  func() {},
	}
	after := make(chan struct{})
	command := queuedWeixinMessage{
		message: WeixinMessage{ItemList: []MessageItem{{Type: ItemTypeText, TextItem: &TextItem{Text: "/guide 继续"}}}},
		started: make(chan struct{}),
		after:   after,
		accept:  func() {},
	}
	entry.normal = append(entry.normal, command)
	signalQueue(entry.normalReady)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		m.processNormalMessages(ctx, entry, first)
		close(done)
	}()

	select {
	case <-textStarted:
	case <-time.After(time.Second):
		t.Fatal("preceding text did not start")
	}
	select {
	case <-commandStarted:
		t.Fatal("normal command started before the preceding text started signal")
	case <-time.After(50 * time.Millisecond):
	}
	close(after)
	select {
	case <-commandStarted:
	case <-time.After(time.Second):
		t.Fatal("normal command did not start after the preceding text started signal")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("queue processing did not finish")
	}
}
