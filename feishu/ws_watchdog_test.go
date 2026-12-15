package feishu

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type feishuWatchdogTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFeishuWatchdogTestClock() *feishuWatchdogTestClock {
	return &feishuWatchdogTestClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *feishuWatchdogTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *feishuWatchdogTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func feishuWatchdogSnapshot(w *feishuWSWatchdog) (pendingAt time.Time, missed int, unhealthy feishuWSHealthReason, ready, stopped bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pendingAt, w.missed, w.unhealthy, w.ready, w.stopped
}

func requireFeishuWatchdogHealthy(t *testing.T, w *feishuWSWatchdog) {
	t.Helper()
	reason, unhealthy := w.check()
	if unhealthy || reason != feishuWSHealthy {
		t.Fatalf("check=(%v, %v), want healthy", reason, unhealthy)
	}
}

func waitFeishuWatchdogVirtualTime(t *testing.T, d time.Duration) {
	t.Helper()
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	<-timer.C
}

func TestFeishuWSWatchdogIgnoresSignalsBeforeReadyAndAfterStop(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)

	w.onPing()
	w.onInbound()
	w.onPingFailed()
	pendingAt, missed, unhealthy, ready, stopped := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || ready || stopped {
		t.Fatalf("pre-ready state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
	}
	if len(w.wake) != 0 {
		t.Fatalf("wake len=%d, want 0 before ready", len(w.wake))
	}
	requireFeishuWatchdogHealthy(t, w)

	w.stop()
	w.onReady()
	w.onPing()
	w.onInbound()
	w.onPingFailed()
	pendingAt, missed, unhealthy, ready, stopped = feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || ready || !stopped {
		t.Fatalf("post-stop state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
	}
	if len(w.wake) != 0 {
		t.Fatalf("wake len=%d, want 0 after stop", len(w.wake))
	}
	requireFeishuWatchdogHealthy(t, w)
}

func TestFeishuWSWatchdogStopIgnoresCallbacksAndKeepsWakeOpen(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	w.stop()
	w.stop()

	w.onReady()
	w.onPing()
	w.onInbound()
	w.onPingFailed()
	pendingAt, missed, unhealthy, ready, stopped := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy || !ready || !stopped {
		t.Fatalf("post-stop state=(pending=%v missed=%d unhealthy=%v ready=%v stopped=%v)", pendingAt, missed, unhealthy, ready, stopped)
	}
	if len(w.wake) != 0 {
		t.Fatalf("wake len=%d, want 0 after stop callbacks", len(w.wake))
	}
	requireFeishuWatchdogHealthy(t, w)

	w.wake <- struct{}{}
	<-w.wake
}

func TestFeishuWSWatchdogSilentConnectionStaysHealthyFor24Hours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const step = 25 * time.Second
		w := newFeishuWSWatchdog(nil)
		w.onReady()
		for elapsed := time.Duration(0); elapsed < 24*time.Hour; elapsed += step {
			waitFeishuWatchdogVirtualTime(t, step)
			requireFeishuWatchdogHealthy(t, w)
		}
		pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
		if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
			t.Fatalf("silent state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
		}
	})
}

func TestFeishuWSWatchdogHealthyHeartbeatStaysHealthyFor24Hours(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	for step := 0; step < 24*60*12; step++ {
		clock.Advance(5 * time.Second)
		if step%4 == 0 {
			w.onPing()
		}
		if step%4 == 1 {
			w.onInbound()
		}
		requireFeishuWatchdogHealthy(t, w)
	}
	pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("heartbeat state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}
}

func TestFeishuWSWatchdogPongGraceBoundaryAndRepeatedCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newFeishuWSWatchdog(nil)
		w.onReady()
		w.onPing()

		waitFeishuWatchdogVirtualTime(t, 29*time.Second)
		requireFeishuWatchdogHealthy(t, w)
		pendingAt, missed, _, _, _ := feishuWatchdogSnapshot(w)
		if pendingAt.IsZero() || missed != 0 {
			t.Fatalf("at 29s state=(pending=%v missed=%d), want pending and no miss", pendingAt, missed)
		}

		waitFeishuWatchdogVirtualTime(t, time.Second)
		requireFeishuWatchdogHealthy(t, w)
		pendingAt, missed, _, _, _ = feishuWatchdogSnapshot(w)
		if !pendingAt.IsZero() || missed != 1 {
			t.Fatalf("at 30s state=(pending=%v missed=%d), want cleared pending and missed=1", pendingAt, missed)
		}

		requireFeishuWatchdogHealthy(t, w)
		waitFeishuWatchdogVirtualTime(t, 5*time.Second)
		requireFeishuWatchdogHealthy(t, w)
		_, missed, _, _, _ = feishuWatchdogSnapshot(w)
		if missed != 1 {
			t.Fatalf("repeated checks changed missed to %d, want 1", missed)
		}
	})
}

func TestFeishuWSWatchdogDelayedPongAndInboundResetMissed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newFeishuWSWatchdog(nil)
		w.onReady()
		w.onPing()
		for i := 0; i < 6; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		_, missed, _, _, _ := feishuWatchdogSnapshot(w)
		if missed != 1 {
			t.Fatalf("missed=%d, want 1 before inbound reset", missed)
		}

		w.onInbound()
		pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
		if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
			t.Fatalf("after inbound state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
		}

		w.onPing()
		for i := 0; i < 4; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		pendingAt, _, _, _, _ = feishuWatchdogSnapshot(w)
		if pendingAt.IsZero() {
			t.Fatal("pending was cleared before delayed pong arrived")
		}
		w.onInbound()
		pendingAt, missed, unhealthy, _, _ = feishuWatchdogSnapshot(w)
		if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
			t.Fatalf("after delayed pong state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
		}

		w.onPing()
		for i := 0; i < 6; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		_, missed, _, _, _ = feishuWatchdogSnapshot(w)
		if missed != 1 {
			t.Fatalf("missed=%d, want 1 before business frame reset", missed)
		}
		w.onInbound()
		_, missed, _, _, _ = feishuWatchdogSnapshot(w)
		if missed != 0 {
			t.Fatalf("business frame did not clear missed: %d", missed)
		}

		w.onPing()
		for i := 0; i < 6; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		_, missed, unhealthy, _, _ = feishuWatchdogSnapshot(w)
		if missed != 1 || unhealthy != feishuWSHealthy {
			t.Fatalf("after reset cycle state=(missed=%d unhealthy=%v), want missed=1 healthy", missed, unhealthy)
		}
	})
}

func TestFeishuWSWatchdogTwoConsecutiveMissedPongsTriggerPongTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newFeishuWSWatchdog(nil)
		w.onReady()
		w.onPing()
		for i := 0; i < 6; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		_, missed, _, _, _ := feishuWatchdogSnapshot(w)
		if missed != 1 {
			t.Fatalf("first cycle missed=%d, want 1", missed)
		}

		w.onPing()
		for i := 0; i < 5; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		waitFeishuWatchdogVirtualTime(t, 5*time.Second)
		reason, unhealthy := w.check()
		if !unhealthy || reason != feishuWSPongTimeout {
			t.Fatalf("check=(%v, %v), want pong_timeout unhealthy", reason, unhealthy)
		}
		if reason.String() != "pong_timeout" {
			t.Fatalf("reason.String()=%q, want pong_timeout", reason.String())
		}
		_, missed, stored, _, _ := feishuWatchdogSnapshot(w)
		if missed != 2 || stored != feishuWSPongTimeout {
			t.Fatalf("timeout state=(missed=%d unhealthy=%v), want missed=2 pong_timeout", missed, stored)
		}

		w.onInbound()
		w.onPing()
		w.onPingFailed()
		reason, unhealthy = w.check()
		if !unhealthy || reason != feishuWSPongTimeout {
			t.Fatalf("post-unhealthy callbacks changed state: check=(%v, %v)", reason, unhealthy)
		}
	})
}

func TestFeishuWSWatchdogHighFrequencyPingsDoNotOverwritePendingStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newFeishuWSWatchdog(nil)
		w.onReady()
		w.onPing()
		pendingStart, _, _, _, _ := feishuWatchdogSnapshot(w)
		if pendingStart.IsZero() {
			t.Fatal("ping did not set pending start")
		}

		for i := 1; i < 6; i++ {
			waitFeishuWatchdogVirtualTime(t, 5*time.Second)
			w.onPing()
			pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
			if !pendingAt.Equal(pendingStart) {
				t.Fatalf("ping %d moved pending start from %v to %v", i, pendingStart, pendingAt)
			}
			if missed != 0 || unhealthy != feishuWSHealthy {
				t.Fatalf("ping %d state=(missed=%d unhealthy=%v)", i, missed, unhealthy)
			}
			requireFeishuWatchdogHealthy(t, w)
		}

		waitFeishuWatchdogVirtualTime(t, 5*time.Second)
		requireFeishuWatchdogHealthy(t, w)
		_, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
		if missed != 1 || unhealthy != feishuWSHealthy {
			t.Fatalf("after 30s from first ping state=(missed=%d unhealthy=%v), want missed=1 healthy", missed, unhealthy)
		}
	})
}

func TestFeishuWSWatchdogDynamicLongIntervalDoesNotTriggerTimeout(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	w.onPing()

	clock.Advance(time.Hour)
	w.onInbound()
	pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("after 1h inbound state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}
	requireFeishuWatchdogHealthy(t, w)

	w.onPing()
	clock.Advance(time.Hour)
	requireFeishuWatchdogHealthy(t, w)
	pendingAt, missed, unhealthy, _, _ = feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("after 1h check state=(pending=%v missed=%d unhealthy=%v)", pendingAt, missed, unhealthy)
	}
}

func TestFeishuWSWatchdogPingWriteFailedImmediatelyUnhealthy(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	w.onPing()

	w.onPingFailed()
	_, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
	if missed != 0 || unhealthy != feishuWSPingWriteFailed {
		t.Fatalf("ping failed state=(missed=%d unhealthy=%v)", missed, unhealthy)
	}
	select {
	case <-w.wake:
	default:
		t.Fatal("ping failure did not signal wake")
	}
	reason, isUnhealthy := w.check()
	if !isUnhealthy || reason != feishuWSPingWriteFailed {
		t.Fatalf("check=(%v, %v), want ping_write_failed unhealthy", reason, isUnhealthy)
	}
	if reason.String() != "ping_write_failed" {
		t.Fatalf("reason.String()=%q, want ping_write_failed", reason.String())
	}

	w.onPingFailed()
	w.onInbound()
	w.onPing()
	reason, isUnhealthy = w.check()
	if !isUnhealthy || reason != feishuWSPingWriteFailed {
		t.Fatalf("post-failure callbacks changed state: check=(%v, %v)", reason, isUnhealthy)
	}
}

func TestFeishuWSWatchdogClockJumpDetected(t *testing.T) {
	const threshold = 30 * time.Second
	tests := []struct {
		name        string
		wallElapsed time.Duration
		monoElapsed time.Duration
		threshold   time.Duration
		want        bool
	}{
		{name: "normal elapsed", wallElapsed: 5 * time.Second, monoElapsed: 5 * time.Second, threshold: threshold, want: false},
		{name: "below threshold", wallElapsed: 29 * time.Second, monoElapsed: 29 * time.Second, threshold: threshold, want: false},
		{name: "mono elapsed at threshold", wallElapsed: 0, monoElapsed: threshold, threshold: threshold, want: true},
		{name: "suspend one hour", wallElapsed: time.Hour, monoElapsed: time.Hour, threshold: threshold, want: true},
		{name: "wall forward jump", wallElapsed: time.Hour, monoElapsed: time.Second, threshold: threshold, want: true},
		{name: "wall backward jump", wallElapsed: -time.Hour, monoElapsed: time.Second, threshold: threshold, want: true},
		{name: "wall forward below threshold", wallElapsed: 29 * time.Second, monoElapsed: 0, threshold: threshold, want: false},
		{name: "wall backward below threshold", wallElapsed: -29 * time.Second, monoElapsed: 0, threshold: threshold, want: false},
		{name: "wall forward exact threshold", wallElapsed: threshold, monoElapsed: 0, threshold: threshold, want: true},
		{name: "custom threshold", wallElapsed: 10 * time.Second, monoElapsed: 0, threshold: 10 * time.Second, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := feishuClockJumpDetected(tt.wallElapsed, tt.monoElapsed, tt.threshold); got != tt.want {
				t.Fatalf("feishuClockJumpDetected(%v, %v, %v)=%v, want %v", tt.wallElapsed, tt.monoElapsed, tt.threshold, got, tt.want)
			}
		})
	}
}

func TestFeishuWSWatchdogSuspendClearsMissedWithoutImmediateReconnect(t *testing.T) {
	clock := newFeishuWatchdogTestClock()
	w := newFeishuWSWatchdog(clock.Now)
	w.onReady()
	w.onPing()
	for i := 0; i < 6; i++ {
		clock.Advance(5 * time.Second)
		requireFeishuWatchdogHealthy(t, w)
	}
	_, missed, _, _, _ := feishuWatchdogSnapshot(w)
	if missed != 1 {
		t.Fatalf("pre-suspend missed=%d, want 1", missed)
	}

	clock.Advance(time.Hour)
	requireFeishuWatchdogHealthy(t, w)
	pendingAt, missed, unhealthy, _, _ := feishuWatchdogSnapshot(w)
	if !pendingAt.IsZero() || missed != 0 || unhealthy != feishuWSHealthy {
		t.Fatalf("post-suspend state=(pending=%v missed=%d unhealthy=%v), want reset", pendingAt, missed, unhealthy)
	}

	w.onPing()
	for i := 0; i < 6; i++ {
		clock.Advance(5 * time.Second)
		requireFeishuWatchdogHealthy(t, w)
	}
	_, missed, unhealthy, _, _ = feishuWatchdogSnapshot(w)
	if missed != 1 || unhealthy != feishuWSHealthy {
		t.Fatalf("post-suspend first miss state=(missed=%d unhealthy=%v), want missed=1 healthy", missed, unhealthy)
	}
}

func TestFeishuWSWatchdogStopSuppressesRecordedUnhealthyState(t *testing.T) {
	t.Run("ping_write_failed", func(t *testing.T) {
		clock := newFeishuWatchdogTestClock()
		w := newFeishuWSWatchdog(clock.Now)
		w.onReady()
		w.onPingFailed()
		if reason, unhealthy := w.check(); !unhealthy || reason != feishuWSPingWriteFailed {
			t.Fatalf("pre-stop check=(%v, %v), want ping_write_failed unhealthy", reason, unhealthy)
		}

		w.stop()
		reason, unhealthy := w.check()
		if unhealthy || reason != feishuWSHealthy {
			t.Fatalf("post-stop check=(%v, %v), want healthy", reason, unhealthy)
		}
	})

	t.Run("pong_timeout", func(t *testing.T) {
		clock := newFeishuWatchdogTestClock()
		w := newFeishuWSWatchdog(clock.Now)
		w.onReady()
		w.onPing()
		for i := 0; i < 6; i++ {
			clock.Advance(5 * time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		w.onPing()
		for i := 0; i < 5; i++ {
			clock.Advance(5 * time.Second)
			requireFeishuWatchdogHealthy(t, w)
		}
		clock.Advance(5 * time.Second)
		if reason, unhealthy := w.check(); !unhealthy || reason != feishuWSPongTimeout {
			t.Fatalf("pre-stop check=(%v, %v), want pong_timeout unhealthy", reason, unhealthy)
		}

		w.stop()
		reason, unhealthy := w.check()
		if unhealthy || reason != feishuWSHealthy {
			t.Fatalf("post-stop check=(%v, %v), want healthy", reason, unhealthy)
		}
	})
}
