package feishu

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// TestGroupMirrorTimeoutAdmitsPendingMessage 验证手动计时器到期后群消息走原准入并正常分发。
func TestGroupMirrorTimeoutAdmitsPendingMessage(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_group", EventID: "evt_group",
		CreateTime: "1719730000000", Text: "@_user_1 普通群聊问题",
	})

	recorder := newDispatchRecorder()
	result := make(chan error, 1)
	go func() {
		result <- adapter.handleMessageEvent(context.Background(), event, recorder.dispatch)
	}()
	timers.next(t).fire()

	if err := receiveMirrorError(t, result); err != nil {
		t.Fatalf("handle group message: %v", err)
	}
	recorder.requireCount(t, 1, 100*time.Millisecond)
	recorder.requireSessionEquals(t, "feishu:cli_a:tenant_1:group:oc_1")
}

// TestGroupMirrorConsumedAfterThreadAdmissionSucceeds 验证群消息先到时，thread 准入成功后才消费镜像。
func TestGroupMirrorConsumedAfterThreadAdmissionSucceeds(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror", EventID: "evt_mirror",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread", EventID: "evt_thread", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})

	recorder := newDispatchRecorder()
	mirrorResult := make(chan error, 1)
	go func() {
		mirrorResult <- adapter.handleMessageEvent(context.Background(), mirror, recorder.dispatch)
	}()
	timers.next(t)

	if err := adapter.handleMessageEvent(context.Background(), thread, recorder.dispatch); err != nil {
		t.Fatalf("handle thread message: %v", err)
	}
	if err := receiveMirrorError(t, mirrorResult); err != nil {
		t.Fatalf("pending group mirror should be consumed without error: %v", err)
	}
	if len(recorder.ch) != 1 {
		t.Fatalf("dispatches=%d, want only the thread message dispatched", len(recorder.ch))
	}
}

// TestGroupMirrorTimerCannotReleaseAfterThreadAdmission 验证话题已准入后即使处理超过窗口，
// 群镜像计时器也不能把它放行；只有话题消息分发一次。
func TestGroupMirrorTimerCannotReleaseAfterThreadAdmission(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror_slow", EventID: "evt_mirror_slow",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的慢问题",
	})
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread_slow", EventID: "evt_thread_slow", ThreadID: "omt_thread_slow",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的慢问题",
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	dispatched := newDispatchRecorder()
	dispatch := func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
		if msg.MessageID == "om_thread_slow" {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
		dispatched.dispatch(ctx, msg, reply)
	}

	mirrorResult := make(chan error, 1)
	go func() {
		mirrorResult <- adapter.handleMessageEvent(context.Background(), mirror, dispatch)
	}()
	timer := timers.next(t)
	threadResult := make(chan error, 1)
	go func() {
		threadResult <- adapter.handleMessageEvent(context.Background(), thread, dispatch)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("thread handler did not enter")
	}
	timer.fire()
	close(release)

	if err := receiveMirrorError(t, mirrorResult); err != nil {
		t.Fatalf("group mirror should be consumed after thread admission: %v", err)
	}
	if err := receiveMirrorError(t, threadResult); err != nil {
		t.Fatalf("thread dispatch: %v", err)
	}
	dispatched.requireCount(t, 1, 100*time.Millisecond)
	if dispatched.seen[0].MessageID != "om_thread_slow" {
		t.Fatalf("dispatched message=%q, want only thread", dispatched.seen[0].MessageID)
	}
}

// TestThreadFirstConsumesGroupMirror 验证 thread 先成功时，后续群镜像直接消费且不创建等待计时器。
func TestThreadFirstConsumesGroupMirror(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread", EventID: "evt_thread", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror", EventID: "evt_mirror",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})

	recorder := newDispatchRecorder()
	if err := adapter.handleMessageEvent(context.Background(), thread, recorder.dispatch); err != nil {
		t.Fatalf("handle thread message: %v", err)
	}
	if err := adapter.handleMessageEvent(context.Background(), mirror, recorder.dispatch); err != nil {
		t.Fatalf("consume group mirror: %v", err)
	}

	timers.requireNone(t)
	recorder.requireCount(t, 1, 100*time.Millisecond)
	recorder.requireSessionEquals(t, "feishu:cli_a:tenant_1:group:oc_1")
}

// TestThreadAdmissionFailureLetsPendingGroupProceed 验证 thread 准入失败会释放预约并让群回调继续自己的准入。
func TestThreadAdmissionFailureLetsPendingGroupProceed(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	// 目录不能作为状态文件，确保 thread 与后续群消息的持久化准入都失败。
	adapter.SetDedupStateFile(t.TempDir())
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror_retry", EventID: "evt_mirror_retry",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread_retry", EventID: "evt_thread_retry", ThreadID: "omt_thread_retry",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})

	mirrorResult := make(chan error, 1)
	go func() {
		mirrorResult <- adapter.handleMessageEvent(context.Background(), mirror, newDispatchRecorder().dispatch)
	}()
	timers.next(t)

	if err := adapter.handleMessageEvent(context.Background(), thread, newDispatchRecorder().dispatch); err == nil {
		t.Fatal("thread admission should expose the configured persistence failure")
	}
	if err := receiveMirrorError(t, mirrorResult); err == nil {
		t.Fatal("group callback should retry admission and expose the same persistence failure")
	}

	// 群回调重新取得处理权后释放预约，修复状态文件即可再次预约。
	adapter.SetDedupStateFile(filepath.Join(t.TempDir(), "dedup.json"))
	reservation, duplicate := adapter.deduper.reserve(mirror, ExtractFeishuSessionScope(mirror))
	if duplicate {
		t.Fatal("failed mirror admission must release its reservation for retry")
	}
	reservation.release()
}

// TestThreadFirstAdmissionFailureLetsGroupProceed 验证 thread 先到但准入失败时，不留下已提交指纹。
func TestThreadFirstAdmissionFailureLetsGroupProceed(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.SetDedupStateFile(t.TempDir())
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread_first", EventID: "evt_thread_first", ThreadID: "omt_thread_first",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror_after_failed_thread", EventID: "evt_mirror_after_failed_thread",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})

	if err := adapter.handleMessageEvent(context.Background(), thread, newDispatchRecorder().dispatch); err == nil {
		t.Fatal("thread admission should expose the configured persistence failure")
	}
	adapter.SetDedupStateFile(filepath.Join(t.TempDir(), "dedup.json"))

	recorder := newDispatchRecorder()
	result := make(chan error, 1)
	go func() {
		result <- adapter.handleMessageEvent(context.Background(), mirror, recorder.dispatch)
	}()
	timers.next(t).fire()

	if err := receiveMirrorError(t, result); err != nil {
		t.Fatalf("group message should proceed after failed thread admission: %v", err)
	}
	recorder.requireCount(t, 1, 100*time.Millisecond)
}

// TestMirrorMatchCleansUpExactlyOnce 验证匹配成功时消费与附件清理各发生一次。
func TestMirrorMatchCleansUpExactlyOnce(t *testing.T) {
	timers := installManualMirrorTimers(t)
	deduper := newFeishuEventDeduper(10 * time.Minute)
	deduper.mirrorWindow = time.Second
	groupEvent := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_cleanup_group", EventID: "evt_cleanup_group",
		CreateTime: "1719730000000", Text: "@_user_1 cleanup",
	})
	threadEvent := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_cleanup_thread", EventID: "evt_cleanup_thread", ThreadID: "omt_cleanup",
		CreateTime: "1719730000000", Text: "@_user_1 cleanup",
	})

	var consumeCount, cleanupCount int
	result := make(chan bool, 1)
	go func() {
		handled, _ := deduper.deferPossibleGroupMirror(groupEvent, ExtractFeishuSessionScope(groupEvent), "cleanup", func() error {
			consumeCount++
			return nil
		}, func() {
			cleanupCount++
		})
		result <- handled
	}()
	timers.next(t)

	match := deduper.beginThreadMirrorMatch(threadEvent, ExtractFeishuSessionScope(threadEvent), "cleanup")
	if match == nil {
		t.Fatal("thread mirror match was not created")
	}
	match.confirm()

	select {
	case handled := <-result:
		if !handled {
			t.Fatal("group mirror should be consumed")
		}
	case <-time.After(time.Second):
		t.Fatal("group mirror did not resolve")
	}
	if consumeCount != 1 || cleanupCount != 1 {
		t.Fatalf("consume=%d cleanup=%d, want each exactly once", consumeCount, cleanupCount)
	}

	// 重复确认/释放不得再次消费或清理。
	match.confirm()
	match.release()
	if consumeCount != 1 || cleanupCount != 1 {
		t.Fatalf("consume=%d cleanup=%d after repeated resolution, want each exactly once", consumeCount, cleanupCount)
	}
}

// TestMirrorConsumeFailureCleansUpExactlyOnce 验证消费失败时仍只清理一次附件。
func TestMirrorConsumeFailureCleansUpExactlyOnce(t *testing.T) {
	timers := installManualMirrorTimers(t)
	deduper := newFeishuEventDeduper(10 * time.Minute)
	deduper.mirrorWindow = time.Second
	groupEvent := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_fail_group", EventID: "evt_fail_group",
		CreateTime: "1719730000000", Text: "@_user_1 fail",
	})
	threadEvent := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_fail_thread", EventID: "evt_fail_thread", ThreadID: "omt_fail",
		CreateTime: "1719730000000", Text: "@_user_1 fail",
	})

	cleanupCount := 0
	type outcome struct {
		handled bool
		err     error
	}
	result := make(chan outcome, 1)
	go func() {
		handled, err := deduper.deferPossibleGroupMirror(groupEvent, ExtractFeishuSessionScope(groupEvent), "fail", func() error {
			return errors.New("persist failed")
		}, func() {
			cleanupCount++
		})
		result <- outcome{handled: handled, err: err}
	}()
	timers.next(t)

	match := deduper.beginThreadMirrorMatch(threadEvent, ExtractFeishuSessionScope(threadEvent), "fail")
	if match == nil {
		t.Fatal("thread mirror match was not created")
	}
	match.confirm()

	select {
	case got := <-result:
		if !got.handled || got.err == nil {
			t.Fatalf("handled=%v err=%v, want consumed with persistence error", got.handled, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("group mirror did not resolve")
	}
	if cleanupCount != 1 {
		t.Fatalf("cleanup=%d, want exactly once", cleanupCount)
	}
}

func TestHandleMessageEventDropsGroupMirrorAfterThreadFirst(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	thread := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_thread", EventID: "evt_thread", ThreadID: "omt_thread",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})
	mirror := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_mirror", EventID: "evt_mirror",
		CreateTime: "1719730000000", Text: "@_user_1 D 线程的水果是什么？",
	})

	recorder := newDispatchRecorder()
	_ = adapter.handleMessageEvent(context.Background(), thread, recorder.dispatch)
	_ = adapter.handleMessageEvent(context.Background(), mirror, recorder.dispatch)

	timers.requireNone(t)
	recorder.requireCount(t, 1, 100*time.Millisecond)
	recorder.requireSessionEquals(t, "feishu:cli_a:tenant_1:group:oc_1")
}

func TestHandleMessageEventDispatchesRepeatedPlainGroupMessagesWithoutThreadMirror(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	first := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_group_a", EventID: "evt_group_a",
		CreateTime: "1719730000000", Text: "@_user_1 普通群聊问题",
	})
	second := newDispatchableGroupEvent(dedupTestEventOptions{
		MessageID: "om_group_b", EventID: "evt_group_b",
		CreateTime: "1719730000000", Text: "@_user_1 普通群聊问题",
	})

	recorder := newDispatchRecorder()
	for _, event := range []*larkim.P2MessageReceiveV1{first, second} {
		result := make(chan error, 1)
		go func(event *larkim.P2MessageReceiveV1) {
			result <- adapter.handleMessageEvent(context.Background(), event, recorder.dispatch)
		}(event)
		timers.next(t).fire()
		if err := receiveMirrorError(t, result); err != nil {
			t.Fatalf("dispatch plain group message: %v", err)
		}
	}

	recorder.requireCount(t, 2, 100*time.Millisecond)
}

func TestHandleMessageEventDispatchesSameContentInDifferentThreadsWithMirrorDedup(t *testing.T) {
	timers := installManualMirrorTimers(t)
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
		t.Fatalf("dispatches=%d, want same content in different threads dispatched twice", dispatches)
	}
	timers.requireNone(t)
}

func TestHandleMessageEventMirrorDedupDoesNotDelayDM(t *testing.T) {
	timers := installManualMirrorTimers(t)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_dm", EventID: "evt_dm",
		CreateTime: "1719730000000", Text: "hello",
	})

	recorder := newDispatchRecorder()
	_ = adapter.handleMessageEvent(context.Background(), event, recorder.dispatch)

	timers.requireNone(t)
	recorder.requireCount(t, 1, 10*time.Millisecond)
}

type manualMirrorTimer struct {
	ch chan time.Time
}

func newManualMirrorTimer() *manualMirrorTimer {
	return &manualMirrorTimer{ch: make(chan time.Time, 1)}
}

func (m *manualMirrorTimer) C() <-chan time.Time { return m.ch }
func (m *manualMirrorTimer) Stop()               {}
func (m *manualMirrorTimer) fire()               { m.ch <- time.Now() }

type manualMirrorTimerSource struct {
	created chan *manualMirrorTimer
}

func installManualMirrorTimers(t *testing.T) *manualMirrorTimerSource {
	t.Helper()
	previous := newFeishuMirrorTimer
	source := &manualMirrorTimerSource{created: make(chan *manualMirrorTimer, 8)}
	newFeishuMirrorTimer = func(time.Duration) feishuMirrorTimer {
		timer := newManualMirrorTimer()
		source.created <- timer
		return timer
	}
	t.Cleanup(func() {
		newFeishuMirrorTimer = previous
	})
	return source
}

func (s *manualMirrorTimerSource) next(t *testing.T) *manualMirrorTimer {
	t.Helper()
	select {
	case timer := <-s.created:
		return timer
	case <-time.After(time.Second):
		t.Fatal("mirror timer was not created")
		return nil
	}
}

func (s *manualMirrorTimerSource) requireNone(t *testing.T) {
	t.Helper()
	select {
	case <-s.created:
		t.Fatal("unexpected mirror timer created")
	default:
	}
}

func receiveMirrorError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(time.Second):
		t.Fatal("group message callback did not return")
		return nil
	}
}

type dispatchRecorder struct {
	ch   chan platform.IncomingMessage
	seen []platform.IncomingMessage
}

func newDispatchRecorder() *dispatchRecorder {
	return &dispatchRecorder{ch: make(chan platform.IncomingMessage, 8)}
}

func (r *dispatchRecorder) dispatch(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {
	r.ch <- msg
}

func (r *dispatchRecorder) requireCount(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for len(r.seen) < want {
		select {
		case msg := <-r.ch:
			r.seen = append(r.seen, msg)
		case <-deadline:
			t.Fatalf("dispatches=%d, want %d", len(r.seen), want)
		}
	}
	select {
	case msg := <-r.ch:
		r.seen = append(r.seen, msg)
		t.Fatalf("dispatches=%d, want %d", len(r.seen), want)
	case <-time.After(timeout):
	}
}

func (r *dispatchRecorder) requireSessionEquals(t *testing.T, value string) {
	t.Helper()
	if len(r.seen) == 0 {
		t.Fatal("no dispatched message")
	}
	session := r.seen[0].SessionRouteKey()
	if session != value {
		t.Fatalf("session=%q, want %q", session, value)
	}
}
