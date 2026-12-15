package feishu

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFeishuSDKLoggerDoesNotForwardUntrustedDetails(t *testing.T) {
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)
	logger := silentFeishuSDKLogger{}
	secret := "wss://example.invalid/connect?access_key=secret&ticket=secret"

	logger.Debug(context.Background(), "payload", secret)
	logger.Info(context.Background(), "connected", secret)
	logger.Warn(context.Background(), "warning", secret)
	logger.Error(context.Background(), "error", secret)

	if strings.Contains(logs.String(), "secret") || logs.Len() != 0 {
		t.Fatalf("SDK logger forwarded untrusted details: %q", logs.String())
	}
}

type feishuLoggerPoisonStringer struct {
	called *atomic.Bool
}

func (p feishuLoggerPoisonStringer) String() string {
	if p.called != nil {
		p.called.Store(true)
	}
	return "poison"
}

func newReadyFeishuWatchdogForLoggerTest() (*feishuWSWatchdog, *feishuWatchdogTestClock) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	return w, clock
}

func TestFeishuWSSDKLoggerMapsHeartbeatSignals(t *testing.T) {
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)
	ctx := context.Background()

	w, _ := newReadyFeishuWatchdogForLoggerTest()
	logger := feishuWSSDKLogger{watchdog: w}
	logger.Debug(ctx, "ping success")
	if pendingAt, _, _, _, _ := feishuWatchdogSnapshot(w); pendingAt.IsZero() {
		t.Fatal("ping success did not start pending pong wait")
	}
	logger.Debug(ctx, "receive pong")
	if pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w); !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("receive pong state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}

	w, _ = newReadyFeishuWatchdogForLoggerTest()
	logger = feishuWSSDKLogger{watchdog: w}
	w.onPing()
	logger.Debug(ctx, []interface{}{
		"receive message, message_type: event, message_id: msg-1, trace_id: trace-1, payload: {\"text\":\"ping failed, err: boom\"}",
		"[conn_id=secret-conn-id]",
	})
	pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("business frame state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}
	if len(w.wake) != 0 {
		t.Fatalf("business frame signaled wake: len=%d", len(w.wake))
	}

	w, clock := newReadyFeishuWatchdogForLoggerTest()
	logger = feishuWSSDKLogger{watchdog: w}
	w.onPing()
	clock.Advance(29 * time.Second)
	w.check()
	clock.Advance(time.Second)
	w.check()
	_, missed, _, _, _ = feishuWatchdogSnapshot(w)
	if missed != 1 {
		t.Fatalf("setup missed=%d, want 1", missed)
	}
	logger.Debug(ctx, "receive pong")
	if pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w); !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("pong reset state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}

	w, _ = newReadyFeishuWatchdogForLoggerTest()
	logger = feishuWSSDKLogger{watchdog: w}
	logger.Warn(ctx, "ping failed, err: write tcp wss://example.invalid/ws?access_key=token-secret")
	_, _, unhealthy, _, _ = feishuWatchdogSnapshot(w)
	if unhealthy != feishuWSPingWriteFailed {
		t.Fatalf("ping failed unhealthy=%v, want ping_write_failed", unhealthy)
	}
	if len(w.wake) != 1 {
		t.Fatalf("ping failed wake len=%d, want 1", len(w.wake))
	}

	if logs.Len() != 0 {
		t.Fatalf("SDK logger produced log output: %q", logs.String())
	}
}

func TestFeishuWSSDKLoggerIgnoresNearMatchesAndUntrustedArguments(t *testing.T) {
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)
	ctx := context.Background()

	w, _ := newReadyFeishuWatchdogForLoggerTest()
	logger := feishuWSSDKLogger{watchdog: w}
	logger.Debug(ctx, "ping success extra")
	logger.Debug(ctx, " receive pong")
	logger.Debug(ctx, "receive pong extra")
	logger.Debug(ctx, "ping failed, err: wrong level")
	logger.Debug(ctx, "wss://open.feishu.cn/ws?receive pong=true&access_key=secret")
	logger.Info(ctx, "ping success")
	logger.Info(ctx, "receive pong")
	logger.Warn(ctx, "receive message, message_type: event, payload: ping failed, err: body")
	logger.Warn(ctx, "get conn url failed, err: wss://open.feishu.cn/ws?receive pong=true")
	logger.Warn(ctx, "ping failed without expected prefix")
	logger.Error(ctx, "ping failed, err: secret")
	logger.Error(ctx, []interface{}{"ping success"})

	pendingAt, missed, unhealthy, ready, stopped := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || !ready || stopped {
		t.Fatalf("near matches mutated state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
	}
	if len(w.wake) != 0 {
		t.Fatalf("near matches signaled wake: len=%d", len(w.wake))
	}

	var poisonCalled atomic.Bool
	poison := feishuLoggerPoisonStringer{called: &poisonCalled}
	logger.Debug(ctx, poison)
	logger.Warn(ctx, poison)
	logger.Debug(ctx, []interface{}{poison})
	logger.Warn(ctx, []interface{}{"ping failed, err: slice"})
	logger.Debug(ctx, 42)
	logger.Warn(ctx)
	logger.Debug(ctx)
	feishuWSSDKLogger{}.Debug(ctx, "ping success")
	feishuWSSDKLogger{}.Warn(ctx, "ping failed, err: nil watchdog")

	if poisonCalled.Load() {
		t.Fatal("SDK logger invoked String() on untrusted argument")
	}
	pendingAt, missed, unhealthy, ready, stopped = feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || !ready || stopped {
		t.Fatalf("untrusted arguments mutated state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
	}
	if logs.Len() != 0 {
		t.Fatalf("SDK logger produced log output: %q", logs.String())
	}
}
