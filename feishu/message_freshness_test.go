package feishu

import (
	"bytes"
	"context"
	"errors"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestStaleMessageSilentlyRemainsDeduplicatedAcrossRestart(t *testing.T) {
	now := time.Now()
	event := newFreshnessDMEvent("old-image", now.Add(-time.Hour), "")
	event.Event.Message.MessageType = stringPtr("image")
	event.Event.Message.Content = stringPtr(`{"image_key":"private-resource"}`)
	stateFile := filepath.Join(t.TempDir(), "dedup.json")
	makeAdapter := func() *Adapter {
		a := NewAdapter(Credentials{AppID: "test"})
		a.now = func() time.Time { return now }
		a.SetAccessControl(platform.NewAccessControl([]string{ExtractFeishuSessionScope(event).SenderOpenID}))
		a.SetDedupStateFile(stateFile)
		a.beginMessageAcceptance()
		return a
	}
	a := makeAdapter()
	download := &fakeResourceDownloader{}
	a.downloader = download
	failure := errors.New("notice send failed")
	sender := &failingDirectTextSender{err: failure}
	a.sender = sender
	dispatch := func(context.Context, platform.IncomingMessage, platform.Replier) { t.Error("stale input dispatched") }
	if err := a.handleMessageEvent(context.Background(), event, dispatch); err != nil {
		t.Fatalf("err=%v", err)
	}
	a = makeAdapter()
	a.sender, a.downloader = sender, download
	if err := a.handleMessageEvent(context.Background(), event, dispatch); err != nil {
		t.Fatal(err)
	}
	if len(sender.texts) != 0 || len(download.seen) != 0 {
		t.Fatalf("notices=%v downloads=%v", sender.texts, download.seen)
	}
}

// TestHandleMessageEventRejectsMessageCreatedBeforeRun 验证服务停机期间的积压消息不会进入业务层。
func TestHandleMessageEventRejectsMessageCreatedBeforeRun(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter, _ := startFreshnessTestAdapter(t, startedAt)
	event := newFreshnessDMEvent("om_before_run", startedAt.Add(-time.Second), "/restart")

	if got := dispatchFeishuEvents(adapter, event); got != 0 {
		t.Fatalf("dispatches=%d，期望启动前消息不分发", got)
	}
}

// TestHandleMessageEventRejectsMessageOlderThanMaximumAge 验证运行期间首次到达的超龄消息也会被拦截。
func TestHandleMessageEventRejectsMessageOlderThanMaximumAge(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter, setNow := startFreshnessTestAdapter(t, startedAt)
	setNow(startedAt.Add(3 * time.Minute))
	event := newFreshnessDMEvent("om_too_old", startedAt.Add(time.Second), "/cc ls")

	if got := dispatchFeishuEvents(adapter, event); got != 0 {
		t.Fatalf("dispatches=%d，期望超过最大年龄的消息不分发", got)
	}
}

// TestHandleMessageEventRejectsInvalidCreateTime 验证非法外部时间戳不能绕过重放保护。
func TestHandleMessageEventRejectsInvalidCreateTime(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter, _ := startFreshnessTestAdapter(t, startedAt)
	event := newDMEvent(dedupTestEventOptions{
		MessageID: "om_invalid_time", EventID: "evt_invalid_time",
		CreateTime: "invalid", Text: "/cx ls",
	})

	if got := dispatchFeishuEvents(adapter, event); got != 0 {
		t.Fatalf("dispatches=%d，期望非法时间戳消息不分发", got)
	}
}

// TestHandleMessageEventDispatchesFreshMessage 验证重放保护不影响正常实时消息。
func TestHandleMessageEventDispatchesFreshMessage(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter, setNow := startFreshnessTestAdapter(t, startedAt)
	setNow(startedAt.Add(30 * time.Second))
	event := newFreshnessDMEvent("om_fresh", startedAt.Add(time.Second), "正常消息")

	if got := dispatchFeishuEvents(adapter, event); got != 1 {
		t.Fatalf("dispatches=%d，期望实时消息正常分发", got)
	}
}

// TestHandleMessageEventAllowsHistoricalMessageWhenProtectionDisabled 验证显式配置 0 可以关闭整套时效保护。
func TestHandleMessageEventAllowsHistoricalMessageWhenProtectionDisabled(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	setter, ok := any(adapter).(interface{ SetMaxMessageAge(time.Duration) })
	if !ok {
		t.Fatal("Adapter 缺少 SetMaxMessageAge 配置入口")
	}
	setter.SetMaxMessageAge(0)
	adapter, _ = runFreshnessTestAdapter(t, adapter, startedAt)
	event := newFreshnessDMEvent("om_disabled", startedAt.Add(-time.Hour), "/cx ls")

	if got := dispatchFeishuEvents(adapter, event); got != 1 {
		t.Fatalf("dispatches=%d，期望关闭保护后继续分发", got)
	}
}

// TestStaleMessageLogContainsTimingWithoutContent 验证诊断日志包含时间边界且不泄露消息正文。
func TestStaleMessageLogContainsTimingWithoutContent(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	adapter, _ := startFreshnessTestAdapter(t, startedAt)
	event := newFreshnessDMEvent("om_log", startedAt.Add(-time.Hour), "敏感正文")
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	dispatchFeishuEvents(adapter, event)

	output := logs.String()
	for _, want := range []string{"account=cli_a", "message=om_log", "created_at=", "received_at=", "age=", "reason=created_before_run"} {
		if !strings.Contains(output, want) {
			t.Fatalf("日志=%q，缺少 %q", output, want)
		}
	}
	if strings.Contains(output, "敏感正文") {
		t.Fatalf("日志不应包含消息正文：%q", output)
	}
}

// TestAdapterRunKeepsAcceptanceWatermarkAcrossReconnect 验证重连不会重置接收水位。
func TestAdapterRunKeepsAcceptanceWatermarkAcrossReconnect(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	clock := newControlledFreshnessClock(startedAt)
	first := &failingWSRunner{err: errors.New("temporary connection failure"), started: make(chan struct{})}
	second := &blockingWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	reconnectEntered := make(chan struct{})
	var attempts int
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.now = clock.Now
	adapter.validate = func(context.Context, Credentials) error { return nil }
	adapter.reconnectWait = func(context.Context, time.Duration) error {
		// 先推进时钟，旧实现会在重连后建立新水位并拒收窗口内消息。
		clock.Set(startedAt.Add(40 * time.Second))
		close(reconnectEntered)
		return nil
	}
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
		attempts++
		if attempts == 1 {
			return first
		}
		return second
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	<-first.started
	<-reconnectEntered
	select {
	case <-second.started:
	case <-time.After(time.Second):
		t.Fatal("Run did not reconnect")
	}

	var dispatched atomic.Int64
	dispatch := func(context.Context, platform.IncomingMessage, platform.Replier) { dispatched.Add(1) }

	// 重连窗口内产生的消息在重连完成后仍处于同一运行周期，必须正常分发。
	if err := adapter.handleMessageEvent(ctx, newFreshnessDMEvent("om_reconnect_window", startedAt.Add(10*time.Second), "/cx ls"), dispatch); err != nil {
		t.Fatalf("dispatch reconnect-window message: %v", err)
	}
	if got := dispatched.Load(); got != 1 {
		t.Fatalf("dispatches=%d, want reconnect-window message accepted", got)
	}

	// 冷启动前消息仍按运行水位拒收。
	if err := adapter.handleMessageEvent(ctx, newFreshnessDMEvent("om_before_run", startedAt.Add(-time.Second), "/cx ls"), dispatch); err != nil {
		t.Fatalf("reject message created before run: %v", err)
	}
	if got := dispatched.Load(); got != 1 {
		t.Fatalf("dispatches=%d, want message created before run rejected", got)
	}

	// 超过最大年龄的消息仍拒收。
	clock.Set(startedAt.Add(5 * time.Minute))
	if err := adapter.handleMessageEvent(ctx, newFreshnessDMEvent("om_too_old_after_reconnect", startedAt.Add(45*time.Second), "/cx ls"), dispatch); err != nil {
		t.Fatalf("reject over-age message: %v", err)
	}
	if got := dispatched.Load(); got != 1 {
		t.Fatalf("dispatches=%d, want over-age message rejected", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error=%v, want nil after cancellation", err)
	}
}

// TestMessageFreshnessSnapshotSurvivesConcurrentConfiguration 验证配置写入与时效判断并发时共享同一份快照。
func TestMessageFreshnessSnapshotSurvivesConcurrentConfiguration(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 20, 47, 52, 0, time.Local)
	clock := newControlledFreshnessClock(startedAt)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.now = clock.Now
	adapter.beginMessageAcceptance()
	event := newFreshnessDMEvent("om_concurrent", startedAt.Add(time.Second), "/cx ls")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				adapter.SetMaxMessageAge(DefaultMessageMaxAge)
				adapter.beginMessageAcceptance()
				_ = adapter.shouldIgnoreStaleMessage(event)
			}
		}()
	}
	wg.Wait()

	if adapter.shouldIgnoreStaleMessage(event) {
		t.Fatal("fresh message should not be rejected after concurrent configuration")
	}
}

type controlledFreshnessClock struct {
	mu      sync.Mutex
	current time.Time
}

func newControlledFreshnessClock(current time.Time) *controlledFreshnessClock {
	return &controlledFreshnessClock{current: current}
}

func (c *controlledFreshnessClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *controlledFreshnessClock) Set(current time.Time) {
	c.mu.Lock()
	c.current = current
	c.mu.Unlock()
}

// startFreshnessTestAdapter 创建使用固定时钟的运行中飞书适配器。
func startFreshnessTestAdapter(t *testing.T, startedAt time.Time) (*Adapter, func(time.Time)) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	return runFreshnessTestAdapter(t, adapter, startedAt)
}

// runFreshnessTestAdapter 启动指定适配器，并返回安全推进测试时钟的函数。
func runFreshnessTestAdapter(t *testing.T, adapter *Adapter, startedAt time.Time) (*Adapter, func(time.Time)) {
	t.Helper()
	current := startedAt
	adapter.now = func() time.Time { return current }
	adapter.validate = func(context.Context, Credentials) error { return nil }
	ws := &fakeWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner { return ws }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	<-ws.started
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Adapter.Run 退出失败：%v", err)
		}
	})
	return adapter, func(next time.Time) { current = next }
}

// newFreshnessDMEvent 构造带毫秒创建时间的飞书私聊事件。
func newFreshnessDMEvent(messageID string, createdAt time.Time, text string) *larkim.P2MessageReceiveV1 {
	return newDMEvent(dedupTestEventOptions{
		MessageID:  messageID,
		EventID:    "evt_" + messageID,
		CreateTime: strconv.FormatInt(createdAt.UnixMilli(), 10),
		Text:       text,
	})
}

func TestStaleMessageSilentlySkipsAuthorizedMessages(t *testing.T) {
	now := time.Now()
	a := NewAdapter(Credentials{AppID: "test"})
	a.now = func() time.Time { return now }
	a.beginMessageAcceptance()
	sender := &fakeMessageSender{}
	a.sender = sender
	event := newFreshnessDMEvent("old-1", now.Add(-time.Hour), "private")
	a.SetAccessControl(platform.NewAccessControl([]string{ExtractFeishuSessionScope(event).SenderOpenID}))
	if got := dispatchFeishuEvents(a, event, event, newFreshnessDMEvent("old-2", now.Add(-time.Hour), "private")); got != 0 {
		t.Fatal("stale message dispatched")
	}
	if len(sender.texts) != 0 {
		t.Fatalf("notices=%v", sender.texts)
	}
	now = now.Add(time.Minute)
	dispatchFeishuEvents(a, event, newFreshnessDMEvent("old-3", now.Add(-time.Hour), "private"))
	if len(sender.texts) != 0 {
		t.Fatalf("notices=%v", sender.texts)
	}
}

func TestStaleMessageNoticeSkipsUnauthorizedGroupAndInvalidTime(t *testing.T) {
	for _, kind := range []string{"unauthorized", "group", "invalid", "unconfigured"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			a := NewAdapter(Credentials{AppID: "test"})
			a.now = func() time.Time { return now }
			a.beginMessageAcceptance()
			sender := &fakeMessageSender{}
			a.sender = sender
			event := newFreshnessDMEvent("old", now.Add(-time.Hour), "private")
			if kind != "unconfigured" {
				a.SetAccessControl(platform.NewAccessControl([]string{ExtractFeishuSessionScope(event).SenderOpenID}))
			}
			if kind == "unauthorized" {
				a.SetAccessControl(platform.NewAccessControl(nil))
			}
			if kind == "group" {
				event.Event.Message.ChatType = stringPtr("group")
			}
			if kind == "invalid" {
				event.Event.Message.CreateTime = stringPtr("invalid")
			}
			if got := dispatchFeishuEvents(a, event); got != 0 || len(sender.texts) != 0 {
				t.Fatalf("dispatches=%d notices=%v", got, sender.texts)
			}
		})
	}
}
