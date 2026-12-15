package feishu

import (
	"errors"
	"sync"
	"time"
)

const (
	feishuWSPongGrace        = 30 * time.Second
	feishuWSMaxMissedPongs   = 2
	feishuWSWatchdogInterval = 5 * time.Second
	feishuWSSuspendGap       = 30 * time.Second
)

var errFeishuWSUnhealthy = errors.New("feishu websocket unhealthy")

type feishuWSHealthReason int

const (
	feishuWSHealthy feishuWSHealthReason = iota
	feishuWSPingWriteFailed
	feishuWSPongTimeout
)

func (r feishuWSHealthReason) String() string {
	switch r {
	case feishuWSPingWriteFailed:
		return "ping_write_failed"
	case feishuWSPongTimeout:
		return "pong_timeout"
	default:
		return "healthy"
	}
}

type feishuWSWatchdog struct {
	mu         sync.Mutex
	ready      bool
	stopped    bool
	pendingAt  time.Time
	missed     int
	lastCheck  time.Time
	unhealthy  feishuWSHealthReason
	wake       chan struct{}
	now        func() time.Time
	pongGrace  time.Duration
	maxMissed  int
	suspendGap time.Duration
}

func newFeishuWSWatchdog(now func() time.Time) *feishuWSWatchdog {
	if now == nil {
		now = time.Now
	}
	return &feishuWSWatchdog{
		wake:       make(chan struct{}, 1),
		now:        now,
		pongGrace:  feishuWSPongGrace,
		maxMissed:  feishuWSMaxMissedPongs,
		suspendGap: feishuWSSuspendGap,
	}
}

func feishuClockJumpDetected(wallElapsed, monoElapsed, threshold time.Duration) bool {
	gap := wallElapsed - monoElapsed
	return gap.Abs() >= threshold || monoElapsed >= threshold
}

func (w *feishuWSWatchdog) resetIfClockJumpedLocked(now time.Time) {
	if !w.lastCheck.IsZero() {
		monoElapsed := now.Sub(w.lastCheck)
		wallElapsed := now.Round(0).Sub(w.lastCheck.Round(0))
		if feishuClockJumpDetected(wallElapsed, monoElapsed, w.suspendGap) {
			w.pendingAt = time.Time{}
			w.missed = 0
		}
	}
	w.lastCheck = now
}

func (w *feishuWSWatchdog) settlePendingLocked(now time.Time) (feishuWSHealthReason, bool) {
	if w.stopped {
		return feishuWSHealthy, false
	}
	if w.unhealthy != feishuWSHealthy {
		return w.unhealthy, true
	}
	if !w.ready {
		return feishuWSHealthy, false
	}
	w.resetIfClockJumpedLocked(now)
	if !w.pendingAt.IsZero() && now.Sub(w.pendingAt) >= w.pongGrace {
		w.pendingAt = time.Time{}
		w.missed++
		if w.missed >= w.maxMissed {
			w.unhealthy = feishuWSPongTimeout
			return w.unhealthy, true
		}
	}
	return feishuWSHealthy, false
}

func (w *feishuWSWatchdog) onReady() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.ready {
		return
	}
	w.ready = true
	w.lastCheck = w.now()
}

func (w *feishuWSWatchdog) onPing() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ready || w.stopped || w.unhealthy != feishuWSHealthy {
		return
	}
	now := w.now()
	if _, unhealthy := w.settlePendingLocked(now); unhealthy {
		w.signalWake()
		return
	}
	if w.pendingAt.IsZero() {
		w.pendingAt = now
	}
}

func (w *feishuWSWatchdog) onInbound() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ready || w.stopped || w.unhealthy != feishuWSHealthy {
		return
	}
	w.resetIfClockJumpedLocked(w.now())
	w.pendingAt = time.Time{}
	w.missed = 0
}

func (w *feishuWSWatchdog) onPingFailed() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ready || w.stopped || w.unhealthy != feishuWSHealthy {
		return
	}
	w.unhealthy = feishuWSPingWriteFailed
	w.signalWake()
}

func (w *feishuWSWatchdog) check() (feishuWSHealthReason, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.settlePendingLocked(w.now())
}

func (w *feishuWSWatchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
}

func (w *feishuWSWatchdog) signalWake() {
	if w.wake == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}
