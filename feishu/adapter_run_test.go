package feishu

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TingRuDeng/weclaw/platform"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

type fakeWSRunner struct {
	started chan struct{}
	closed  chan struct{}
}

type stubbornWSRunner struct {
	started chan struct{}
	release chan struct{}
	closed  chan struct{}
}

type failingWSRunner struct {
	err     error
	started chan struct{}
}

func (f *failingWSRunner) Start(context.Context) error {
	if f.started != nil {
		close(f.started)
	}
	return f.err
}
func (f *failingWSRunner) Close() {}

type blockingWSRunner struct {
	started chan struct{}
	closed  chan struct{}
}

func (f *blockingWSRunner) Start(context.Context) error {
	close(f.started)
	<-f.closed
	return nil
}

func (f *blockingWSRunner) Close() {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
}

func (f *stubbornWSRunner) Start(context.Context) error {
	close(f.started)
	<-f.release
	return nil
}

func (f *stubbornWSRunner) Close() { close(f.closed) }

// Start 记录启动状态，并阻塞到 Close 被调用。
func (f *fakeWSRunner) Start(ctx context.Context) error {
	close(f.started)
	<-f.closed
	return nil
}

// Close 关闭测试长连接。
func (f *fakeWSRunner) Close() {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
}

func TestAdapterCapabilities(t *testing.T) {
	caps := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"}).Capabilities()

	if !caps.Text || !caps.Typing || !caps.Image || !caps.File || !caps.Card || !caps.Streaming || !caps.Buttons {
		t.Fatalf("capabilities=%#v, want feishu rich capabilities", caps)
	}
	if caps.LongText {
		t.Fatalf("LongText=%v, want false", caps.LongText)
	}
}

func TestAdapterRunValidatesAndStartsWS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ws := &fakeWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	var validated bool
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(ctx context.Context, creds Credentials) error {
		validated = true
		return nil
	}
	adapter.wsFactory = func(eventDispatcher *dispatcher.EventDispatcher) wsRunner {
		if eventDispatcher == nil {
			t.Fatal("event dispatcher is nil")
		}
		return ws
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {})
	}()
	<-ws.started
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !validated {
		t.Fatal("credentials were not validated")
	}
}

func TestAdapterRunLogsPermissionGuideAfterValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ws := &fakeWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(ctx context.Context, creds Credentials) error { return nil }
	adapter.wsFactory = func(eventDispatcher *dispatcher.EventDispatcher) wsRunner { return ws }
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {})
	}()
	<-ws.started
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error: %v", err)
	}

	output := logs.String()
	if !strings.Contains(output, "https://open.feishu.cn/app/cli_a/permission") ||
		!strings.Contains(output, "im:message") ||
		!strings.Contains(output, "im:message:readonly") ||
		!strings.Contains(output, "cardkit:card") {
		t.Fatalf("logs=%q, want permission guide", output)
	}
}

func TestAdapterRunStopsWhenValidationFails(t *testing.T) {
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(ctx context.Context, creds Credentials) error {
		return context.Canceled
	}
	adapter.wsFactory = func(eventDispatcher *dispatcher.EventDispatcher) wsRunner {
		t.Fatal("ws should not start when validation fails")
		return nil
	}

	err := adapter.Run(context.Background(), func(ctx context.Context, msg platform.IncomingMessage, reply platform.Replier) {})

	if err == nil {
		t.Fatal("Run error=nil, want validation failure")
	}
}

func TestAdapterRunRetriesWithoutReturningSDKControlledErrorDetails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(context.Context, Credentials) error { return nil }
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
		return &failingWSRunner{err: errors.New("connect failed: access_key=secret&ticket=secret"), started: started}
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	<-started
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error=%v, want nil after cancellation", err)
	}
}

func TestAdapterRunReturnsWhenWSStartIgnoresClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ws := &stubbornWSRunner{
		started: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{}),
	}
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(context.Context, Credentials) error { return nil }
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner { return ws }
	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	<-ws.started
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run error=%v, want nil after cancellation", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Run should not wait forever for ws Start")
	}
	select {
	case <-ws.closed:
	default:
		t.Fatal("Run should close ws client on cancellation")
	}
	close(ws.release)
}

func TestAdapterRunReconnectsAfterWebSocketStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &failingWSRunner{err: errors.New("temporary connection failure")}
	second := &blockingWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	var attempts int
	var validations int
	var dispatchers []*dispatcher.EventDispatcher
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(context.Context, Credentials) error {
		validations++
		return nil
	}
	adapter.reconnectWait = func(context.Context, time.Duration) error { return nil }
	adapter.wsFactory = func(eventDispatcher *dispatcher.EventDispatcher) wsRunner {
		dispatchers = append(dispatchers, eventDispatcher)
		attempts++
		if attempts == 1 {
			return first
		}
		return second
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	select {
	case <-second.started:
	case <-time.After(time.Second):
		t.Fatal("Run did not reconnect after the first websocket stopped")
	}
	if attempts != 2 || validations != 2 || len(dispatchers) != 2 || dispatchers[0] == dispatchers[1] {
		t.Fatalf("attempts=%d validations=%d dispatchers=%d, want two distinct websocket attempts with revalidation", attempts, validations, len(dispatchers))
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error=%v, want nil after cancellation", err)
	}
}

func TestAdapterRunRevalidatesCredentialsBeforeReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &failingWSRunner{err: errors.New("temporary connection failure")}
	second := &blockingWSRunner{started: make(chan struct{}), closed: make(chan struct{})}
	validations := 0
	attempts := 0
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.reconnectWait = func(context.Context, time.Duration) error { return nil }
	adapter.validate = func(context.Context, Credentials) error {
		validations++
		if validations == 2 {
			return errors.New("temporary credential validation failure")
		}
		return nil
	}
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
		attempts++
		if attempts == 1 {
			return first
		}
		return second
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	select {
	case <-second.started:
	case <-time.After(time.Second):
		t.Fatal("Run did not reconnect after credential validation recovered")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error=%v, want nil after cancellation", err)
	}
	if validations != 3 || attempts != 2 {
		t.Fatalf("validations=%d attempts=%d, want 3 validations and 2 websocket attempts", validations, attempts)
	}
}

type closeTrackingWSRunner struct {
	startFn func(context.Context) error
	closed  int
	onClose func()
}

func (c *closeTrackingWSRunner) Start(ctx context.Context) error {
	return c.startFn(ctx)
}

func (c *closeTrackingWSRunner) Close() {
	c.closed++
	if c.onClose != nil {
		c.onClose()
	}
}

func TestAdapterRunClosesWSRunnerOnErrorAndResetsBackoffAfterStableUptime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	currentNow := time.Unix(1000, 0)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.now = func() time.Time { return currentNow }
	adapter.validate = func(context.Context, Credentials) error { return nil }
	var delays []time.Duration
	adapter.reconnectWait = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}

	var runners []*closeTrackingWSRunner
	attempt := 0
	thirdStarted := make(chan struct{})
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
		attempt++
		switch attempt {
		case 1:
			r := &closeTrackingWSRunner{startFn: func(context.Context) error {
				currentNow = currentNow.Add(2 * time.Second)
				return errors.New("short disconnect")
			}}
			runners = append(runners, r)
			return r
		case 2:
			r := &closeTrackingWSRunner{startFn: func(context.Context) error {
				currentNow = currentNow.Add(feishuReconnectStableWindow + time.Second)
				return errors.New("stable disconnect")
			}}
			runners = append(runners, r)
			return r
		default:
			r := &closeTrackingWSRunner{startFn: func(runCtx context.Context) error {
				close(thirdStarted)
				<-runCtx.Done()
				return nil
			}}
			runners = append(runners, r)
			return r
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()
	select {
	case <-thirdStarted:
	case <-time.After(time.Second):
		t.Fatal("third websocket runner did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run error=%v", err)
	}
	if len(runners) < 3 || runners[0].closed != 1 || runners[1].closed != 1 {
		t.Fatalf("expected Close() called on failed runners, got=%+v", runners)
	}
	if len(delays) != 2 || delays[0] != 2*feishuReconnectInitialDelay || delays[1] != feishuReconnectInitialDelay {
		t.Fatalf("delays=%v, want [2s 1s] (double after short run, reset after stable uptime)", delays)
	}
}

func TestFeishuWSClientExitsOnFatalClientError(t *testing.T) {
	wrapper := newFeishuWSClient(Credentials{AppID: "cli_a", AppSecret: "secret"}, dispatcher.NewEventDispatcher("", ""))
	raw := newFakeFeishuWSRawConnection()
	wrapper.raw = raw
	wrapper.notifyFatal(larkws.NewClientError(99991663, "invalid app secret"))
	done := make(chan error, 1)
	go func() {
		done <- wrapper.Start(context.Background())
	}()
	select {
	case err := <-done:
		var clientErr *larkws.ClientError
		if !errors.As(err, &clientErr) {
			t.Fatalf("expected *larkws.ClientError, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("websocket wrapper did not exit on fatal error")
	}
	<-raw.closed
	if got := raw.closeCount.Load(); got != 1 {
		t.Fatalf("raw close count=%d, want 1", got)
	}
}

func TestFeishuWSClientDisablesSDKAutoReconnect(t *testing.T) {
	wrapper := newFeishuWSClient(Credentials{AppID: "cli_a", AppSecret: "secret"}, dispatcher.NewEventDispatcher("", ""))

	if wrapper.autoReconnect {
		t.Fatal("SDK auto reconnect must stay disabled; Adapter.Run owns reconnect generations")
	}
	if wrapper.watchdog == nil {
		t.Fatal("newFeishuWSClient must initialize the websocket watchdog")
	}
	if wrapper.watchdogInterval != 0 {
		t.Fatalf("watchdogInterval=%v, want zero for default fallback", wrapper.watchdogInterval)
	}
}

// TestFeishuWSClientClosesOnceAfterDisconnectSignal 验证断线回调只发信号，关闭发生在 Start 内且只执行一次。
func TestFeishuWSClientClosesOnceAfterDisconnectSignal(t *testing.T) {
	wrapper := newFeishuWSClient(Credentials{AppID: "cli_a", AppSecret: "secret"}, dispatcher.NewEventDispatcher("", ""))
	raw := newFakeFeishuWSRawConnection()
	wrapper.raw = raw
	wrapper.notifyDisconnected()
	wrapper.notifyDisconnected()

	done := make(chan error, 1)
	go func() {
		done <- wrapper.Start(context.Background())
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errFeishuWSDisconnected) {
			t.Fatalf("err=%v, want %v", err, errFeishuWSDisconnected)
		}
	case <-time.After(time.Second):
		t.Fatal("websocket wrapper did not exit after disconnect signal")
	}
	<-raw.closed
	select {
	case <-wrapper.stopped:
	default:
		t.Fatal("wrapper stopped channel should be closed")
	}
	wrapper.Close()
	if got := raw.closeCount.Load(); got != 1 {
		t.Fatalf("raw close count=%d, want 1 after repeated Close", got)
	}
}

// TestFeishuWSClientClosesOnceOnContextCancel 验证取消当前代时及时关闭底层连接并返回取消原因。
func TestFeishuWSClientClosesOnceOnContextCancel(t *testing.T) {
	wrapper := newFeishuWSClient(Credentials{AppID: "cli_a", AppSecret: "secret"}, dispatcher.NewEventDispatcher("", ""))
	raw := newFakeFeishuWSRawConnection()
	wrapper.raw = raw
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- wrapper.Start(ctx)
	}()
	<-raw.started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("websocket wrapper did not exit on context cancellation")
	}
	<-raw.closed
	if got := raw.closeCount.Load(); got != 1 {
		t.Fatalf("raw close count=%d, want 1", got)
	}
}

type fakeFeishuWSRawConnection struct {
	started    chan struct{}
	release    chan struct{}
	closed     chan struct{}
	err        error
	closeCount atomic.Int32
}

func newFakeFeishuWSRawConnection() *fakeFeishuWSRawConnection {
	return &fakeFeishuWSRawConnection{
		started: make(chan struct{}),
		release: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (f *fakeFeishuWSRawConnection) Start(ctx context.Context) error {
	close(f.started)
	select {
	case <-f.release:
		return f.err
	case <-f.closed:
		return errors.New("raw connection closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeFeishuWSRawConnection) Close() {
	f.closeCount.Add(1)
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
}

type generationWSRunner struct {
	started    chan struct{}
	disconnect chan struct{}
	done       chan struct{}
	attemptCtx context.Context
	closeCount atomic.Int32
}

func newGenerationWSRunner() *generationWSRunner {
	return &generationWSRunner{
		started:    make(chan struct{}),
		disconnect: make(chan struct{}),
		done:       make(chan struct{}),
	}
}

func (r *generationWSRunner) Start(ctx context.Context) error {
	r.attemptCtx = ctx
	close(r.started)
	defer close(r.done)
	select {
	case <-r.disconnect:
		return errors.New("websocket generation disconnected")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *generationWSRunner) Close() {
	r.closeCount.Add(1)
}

// TestAdapterRunClosesEachWSGeneration 验证退避重连的每一代都独立关闭并退出，最终取消不等待顽固连接。
func TestAdapterRunClosesEachWSGeneration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	created := make(chan *generationWSRunner, 3)
	adapter := NewAdapter(Credentials{AppID: "cli_a", AppSecret: "secret"})
	adapter.validate = func(context.Context, Credentials) error { return nil }
	adapter.reconnectWait = func(context.Context, time.Duration) error { return nil }
	adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
		runner := newGenerationWSRunner()
		created <- runner
		return runner
	}

	done := make(chan error, 1)
	go func() {
		done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
	}()

	first := <-created
	<-first.started
	close(first.disconnect)
	<-first.done

	second := <-created
	<-second.started
	if got := first.closeCount.Load(); got != 1 {
		t.Fatalf("first generation close count=%d, want 1", got)
	}
	select {
	case <-first.attemptCtx.Done():
	default:
		t.Fatal("first attempt context should be canceled before the next generation starts")
	}

	close(second.disconnect)
	<-second.done

	third := <-created
	<-third.started
	if got := second.closeCount.Load(); got != 1 {
		t.Fatalf("second generation close count=%d, want 1", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run error=%v, want nil after cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	<-third.done
	if got := third.closeCount.Load(); got != 1 {
		t.Fatalf("third generation close count=%d, want 1", got)
	}
}

type watchdogFakeRawConnection struct {
	started    chan struct{}
	closed     chan struct{}
	exited     chan struct{}
	closeOnce  sync.Once
	closeCount atomic.Int32
}

func newWatchdogFakeRawConnection() *watchdogFakeRawConnection {
	return &watchdogFakeRawConnection{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
		exited:  make(chan struct{}),
	}
}

func newWatchdogTestFeishuWSClient() *feishuWSClient {
	return &feishuWSClient{
		fatalCh:       make(chan error, 1),
		disconnected:  make(chan struct{}, 1),
		stopped:       make(chan struct{}),
		autoReconnect: false,
		watchdog:      newFeishuWSWatchdog(nil),
	}
}

func (f *watchdogFakeRawConnection) Start(ctx context.Context) error {
	close(f.started)
	defer close(f.exited)
	select {
	case <-f.closed:
		return errors.New("raw connection closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *watchdogFakeRawConnection) Close() {
	f.closeCount.Add(1)
	f.closeOnce.Do(func() { close(f.closed) })
}

func waitFeishuWSClientWatchdogExit(t *testing.T, done <-chan error, timeout time.Duration) error {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		t.Fatal("timed out waiting for websocket watchdog exit")
		return nil
	}
}

func startFeishuWSClientForWatchdogTest(t *testing.T) (*feishuWSClient, *watchdogFakeRawConnection, feishuWSSDKLogger, <-chan error) {
	t.Helper()
	raw := newWatchdogFakeRawConnection()
	wrapper := newWatchdogTestFeishuWSClient()
	if wrapper.watchdog == nil {
		t.Fatal("test websocket client did not initialize watchdog")
	}
	wrapper.raw = raw
	done := make(chan error, 1)
	go func() {
		done <- wrapper.Start(context.Background())
	}()
	<-raw.started
	logger := feishuWSSDKLogger{watchdog: wrapper.watchdog}
	return wrapper, raw, logger, done
}

func startWatchdogPingLoop(logger feishuWSSDKLogger) func() {
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(feishuWSWatchdogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				logger.Debug(context.Background(), "ping success")
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-done
		})
	}
}

func TestFeishuWSClientWatchdogExitsOnPongTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wrapper, raw, logger, done := startFeishuWSClientForWatchdogTest(t)
		wrapper.watchdog.onReady()
		logger.Debug(context.Background(), "ping success")
		stopPings := startWatchdogPingLoop(logger)
		defer stopPings()

		err := waitFeishuWSClientWatchdogExit(t, done, 2*time.Minute)
		if !errors.Is(err, errFeishuWSUnhealthy) || !strings.Contains(err.Error(), "pong_timeout") {
			t.Fatalf("Start error=%v, want feishu websocket unhealthy: pong_timeout", err)
		}
		select {
		case <-raw.closed:
		default:
			t.Fatal("raw connection was not closed on pong timeout")
		}
		<-raw.exited
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d, want 1", got)
		}
		wrapper.Close()
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d after repeated Close, want 1", got)
		}
		if _, _, _, _, stopped := feishuWatchdogSnapshot(wrapper.watchdog); !stopped {
			t.Fatal("watchdog was not stopped on pong timeout exit")
		}
	})
}

func TestFeishuWSClientWatchdogExitsOnPingWriteFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wrapper, raw, logger, done := startFeishuWSClientForWatchdogTest(t)
		wrapper.watchdog.onReady()
		logger.Warn(context.Background(), "ping failed, err: write tcp wss://open.feishu.cn/ws?access_key=secret-token&ticket=secret&conn_id=secret-conn&payload=secret-payload")

		err := waitFeishuWSClientWatchdogExit(t, done, 5*time.Second)
		if !errors.Is(err, errFeishuWSUnhealthy) || !strings.Contains(err.Error(), "ping_write_failed") {
			t.Fatalf("Start error=%v, want feishu websocket unhealthy: ping_write_failed", err)
		}
		for _, forbidden := range []string{"wss://", "secret-token", "secret-conn", "secret-payload", "payload", "token"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("Start error leaked %q: %v", forbidden, err)
			}
		}
		select {
		case <-raw.closed:
		default:
			t.Fatal("raw connection was not closed on ping write failure")
		}
		<-raw.exited
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d, want 1", got)
		}
		wrapper.Close()
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d after repeated Close, want 1", got)
		}
		if _, _, _, _, stopped := feishuWatchdogSnapshot(wrapper.watchdog); !stopped {
			t.Fatal("watchdog was not stopped on ping write failure exit")
		}
	})
}

func TestFeishuWSClientWatchdogConcurrentSignalsAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for round := 0; round < 8; round++ {
			raw := newWatchdogFakeRawConnection()
			wrapper := newWatchdogTestFeishuWSClient()
			wrapper.raw = raw
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- wrapper.Start(ctx)
			}()
			<-raw.started
			wrapper.watchdog.onReady()
			logger := feishuWSSDKLogger{watchdog: wrapper.watchdog}
			logger.Debug(context.Background(), "ping success")

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(5)
			go func() {
				defer wg.Done()
				<-start
				logger.Warn(context.Background(), "ping failed, err: dial wss://open.feishu.cn/ws?access_key=secret-token&conn_id=secret-conn")
			}()
			go func() {
				defer wg.Done()
				<-start
				logger.Debug(context.Background(), "receive pong")
			}()
			go func() {
				defer wg.Done()
				<-start
				wrapper.Close()
			}()
			go func() {
				defer wg.Done()
				<-start
				cancel()
			}()
			go func() {
				defer wg.Done()
				<-start
				wrapper.notifyDisconnected()
			}()
			close(start)
			wg.Wait()

			err := waitFeishuWSClientWatchdogExit(t, done, 5*time.Second)
			if err != nil {
				if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "wss://") {
					t.Fatalf("round %d leaked untrusted error details: %v", round, err)
				}
				switch {
				case errors.Is(err, context.Canceled),
					errors.Is(err, errFeishuWSDisconnected),
					errors.Is(err, errFeishuWSUnhealthy),
					err.Error() == "raw connection closed":
				default:
					t.Fatalf("round %d unexpected Start error: %v", round, err)
				}
			}
			<-raw.exited
			if got := raw.closeCount.Load(); got != 1 {
				t.Fatalf("round %d raw close count=%d, want 1", round, got)
			}
			wrapper.Close()
			if got := raw.closeCount.Load(); got != 1 {
				t.Fatalf("round %d raw close count=%d after repeated Close, want 1", round, got)
			}
			cancel()
		}
		synctest.Wait()
	})
}

func TestFeishuWSClientWatchdogExitSignalsWinDuringCheck(t *testing.T) {
	t.Run("context canceled", func(t *testing.T) {
		raw := newWatchdogFakeRawConnection()
		wrapper := newWatchdogTestFeishuWSClient()
		wrapper.raw = raw
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var armed atomic.Bool
		checkEntered := make(chan struct{})
		releaseCheck := make(chan struct{})
		var once sync.Once
		wrapper.watchdog.now = func() time.Time {
			if armed.Load() {
				once.Do(func() { close(checkEntered) })
				<-releaseCheck
			}
			return time.Now()
		}
		wrapper.watchdog.onReady()
		wrapper.watchdog.onPingFailed()
		armed.Store(true)

		exitCh := make(chan error, 1)
		go func() {
			exitCh <- wrapper.Start(ctx)
		}()
		<-raw.started
		<-checkEntered
		cancel()
		close(releaseCheck)

		err := waitFeishuWSClientWatchdogExit(t, exitCh, 5*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error=%v, want context.Canceled (never errFeishuWSUnhealthy)", err)
		}
		<-raw.exited
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d, want 1", got)
		}
		wrapper.Close()
		if got := raw.closeCount.Load(); got != 1 {
			t.Fatalf("raw close count=%d after repeated Close, want 1", got)
		}
	})

	readyCases := []struct {
		name      string
		trigger   func(*feishuWSClient)
		wantExit  func(error) bool
		wantLabel string
	}{
		{
			name:      "disconnected",
			trigger:   func(wrapper *feishuWSClient) { wrapper.notifyDisconnected() },
			wantExit:  func(err error) bool { return errors.Is(err, errFeishuWSDisconnected) },
			wantLabel: errFeishuWSDisconnected.Error(),
		},
		{
			name:      "closed",
			trigger:   func(wrapper *feishuWSClient) { wrapper.Close() },
			wantExit:  func(err error) bool { return err == nil },
			wantLabel: "nil",
		},
	}
	for _, tt := range readyCases {
		t.Run(tt.name, func(t *testing.T) {
			for round := 0; round < 20; round++ {
				raw := newWatchdogStubbornRawConnection()
				wrapper := newWatchdogTestFeishuWSClient()
				wrapper.raw = raw
				wrapper.watchdog.onReady()
				wrapper.watchdog.onPingFailed()
				tt.trigger(wrapper)

				exitCh := make(chan error, 1)
				go func() {
					exitCh <- wrapper.Start(context.Background())
				}()
				<-raw.started
				err := waitFeishuWSClientWatchdogExit(t, exitCh, 5*time.Second)
				close(raw.release)
				<-raw.exited
				if !tt.wantExit(err) {
					t.Fatalf("round %d Start error=%v, want %s (never errFeishuWSUnhealthy)", round, err, tt.wantLabel)
				}
				if got := raw.closeCount.Load(); got != 1 {
					t.Fatalf("round %d raw close count=%d, want 1", round, got)
				}
				wrapper.Close()
				if got := raw.closeCount.Load(); got != 1 {
					t.Fatalf("round %d raw close count=%d after repeated Close, want 1", round, got)
				}
			}
		})
	}
}

type watchdogStubbornRawConnection struct {
	started    chan struct{}
	release    chan struct{}
	exited     chan struct{}
	closeCount atomic.Int32
}

func newWatchdogStubbornRawConnection() *watchdogStubbornRawConnection {
	return &watchdogStubbornRawConnection{
		started: make(chan struct{}),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
	}
}

func (f *watchdogStubbornRawConnection) Start(context.Context) error {
	close(f.started)
	defer close(f.exited)
	<-f.release
	return nil
}

func (f *watchdogStubbornRawConnection) Close() {
	f.closeCount.Add(1)
}

type watchdogAdapterGeneration struct {
	wrapper *feishuWSClient
	raw     *watchdogFakeRawConnection
	logger  feishuWSSDKLogger
}

func TestAdapterRunReconnectsWatchdogUnhealthyWithControlledLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		oldOutput := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(oldOutput)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		created := make(chan *watchdogAdapterGeneration, 4)
		adapter := &Adapter{
			creds:         Credentials{AppID: "cli_a", AppSecret: "secret"},
			validate:      func(context.Context, Credentials) error { return nil },
			now:           time.Now,
			reconnectWait: waitForFeishuReconnect,
		}
		adapter.wsFactory = func(*dispatcher.EventDispatcher) wsRunner {
			raw := newWatchdogFakeRawConnection()
			wrapper := newWatchdogTestFeishuWSClient()
			wrapper.raw = raw
			created <- &watchdogAdapterGeneration{
				wrapper: wrapper,
				raw:     raw,
				logger:  feishuWSSDKLogger{watchdog: wrapper.watchdog},
			}
			return wrapper
		}
		done := make(chan error, 1)
		go func() {
			done <- adapter.Run(ctx, func(context.Context, platform.IncomingMessage, platform.Replier) {})
		}()

		first := <-created
		<-first.raw.started
		first.wrapper.watchdog.onReady()
		first.logger.Debug(context.Background(), "ping success")
		stopFirstPings := startWatchdogPingLoop(first.logger)
		defer stopFirstPings()

		secondTimer := time.NewTimer(2 * time.Minute)
		var second *watchdogAdapterGeneration
		select {
		case second = <-created:
			secondTimer.Stop()
		case <-secondTimer.C:
			t.Fatal("Adapter.Run did not reconnect after watchdog pong timeout")
		}
		stopFirstPings()
		<-second.raw.started
		if first.wrapper.watchdog == second.wrapper.watchdog {
			t.Fatal("reconnected generation reused the previous watchdog")
		}
		if got := first.raw.closeCount.Load(); got != 1 {
			t.Fatalf("first generation close count=%d, want 1", got)
		}
		if _, _, _, _, stopped := feishuWatchdogSnapshot(first.wrapper.watchdog); !stopped {
			t.Fatal("first generation watchdog was not stopped before reconnect")
		}

		second.wrapper.watchdog.onReady()
		second.logger.Debug(context.Background(), "ping success")
		second.logger.Warn(context.Background(), "ping failed, err: dial wss://open.feishu.cn/ws?access_key=secret-token&ticket=secret&conn_id=secret-conn&payload=secret-payload")

		thirdTimer := time.NewTimer(5 * time.Second)
		var third *watchdogAdapterGeneration
		select {
		case third = <-created:
			thirdTimer.Stop()
		case <-thirdTimer.C:
			t.Fatal("Adapter.Run did not reconnect after watchdog ping write failure")
		}
		<-third.raw.started
		if third.wrapper.watchdog == first.wrapper.watchdog || third.wrapper.watchdog == second.wrapper.watchdog {
			t.Fatal("third generation reused an earlier watchdog")
		}
		for i, generation := range []*watchdogAdapterGeneration{first, second} {
			if got := generation.raw.closeCount.Load(); got != 1 {
				t.Fatalf("generation %d close count=%d, want 1", i+1, got)
			}
		}

		third.wrapper.watchdog.onReady()
		third.logger.Debug(context.Background(), "ping success")
		pendingAt, missed, unhealthy, ready, stopped := feishuWatchdogSnapshot(third.wrapper.watchdog)
		if pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || !ready || stopped {
			t.Fatalf("third generation state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
		}

		first.logger.Warn(context.Background(), "ping failed, err: wss://open.feishu.cn/ws?access_key=secret-token&conn_id=secret-conn")
		first.logger.Debug(context.Background(), "receive pong")
		first.wrapper.notifyDisconnected()
		first.wrapper.Close()
		second.logger.Warn(context.Background(), "ping failed, err: wss://open.feishu.cn/ws?access_key=secret-token&conn_id=secret-conn")
		second.logger.Debug(context.Background(), "receive pong")
		second.wrapper.notifyDisconnected()
		second.wrapper.Close()

		pendingAt, missed, unhealthy, ready, stopped = feishuWatchdogSnapshot(third.wrapper.watchdog)
		if pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || !ready || stopped {
			t.Fatalf("earlier generation callbacks mutated third state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
		}
		for i, generation := range []*watchdogAdapterGeneration{first, second} {
			if got := generation.raw.closeCount.Load(); got != 1 {
				t.Fatalf("generation %d close count=%d after repeated Close, want 1", i+1, got)
			}
		}

		cancel()
		if err := waitFeishuWSClientWatchdogExit(t, done, 5*time.Second); err != nil {
			t.Fatalf("Run error=%v, want nil after cancellation", err)
		}
		<-first.raw.exited
		<-second.raw.exited
		<-third.raw.exited
		if got := third.raw.closeCount.Load(); got != 1 {
			t.Fatalf("third generation close count=%d, want 1", got)
		}
		third.wrapper.Close()
		if got := third.raw.closeCount.Load(); got != 1 {
			t.Fatalf("third generation close count=%d after repeated Close, want 1", got)
		}

		output := logs.String()
		if !strings.Contains(output, "feishu websocket unhealthy: pong_timeout") {
			t.Fatalf("logs missing controlled pong_timeout reason: %q", output)
		}
		if !strings.Contains(output, "feishu websocket unhealthy: ping_write_failed") {
			t.Fatalf("logs missing controlled ping_write_failed reason: %q", output)
		}
		for _, forbidden := range []string{"wss://", "access_key=", "secret", "conn_id=", "payload"} {
			if strings.Contains(output, forbidden) {
				t.Fatalf("logs leaked %q: %q", forbidden, output)
			}
		}
	})
}
