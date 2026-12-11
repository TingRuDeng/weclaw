package messaging

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/platform"
)

type staleIdleSubscriptionAgent struct {
	fakeAgent
	version       uint64
	active        bool
	unsubscribes  int
	readStateCall int
}

func (a *staleIdleSubscriptionAgent) CodexThreadSubscriptionVersion(string) uint64 {
	return a.version
}

func (a *staleIdleSubscriptionAgent) UnsubscribeCodexThread(context.Context, string) (bool, error) {
	a.unsubscribes++
	return true, nil
}

func (a *staleIdleSubscriptionAgent) UnsubscribeCodexThreadAtVersion(
	_ context.Context,
	_ string,
	version uint64,
) (bool, error) {
	if version != a.version {
		return false, nil
	}
	a.unsubscribes++
	return true, nil
}

func (a *staleIdleSubscriptionAgent) ReadCodexThreadState(context.Context, string, string) (agent.CodexThreadState, error) {
	a.readStateCall++
	return agent.CodexThreadState{ThreadID: "thread-1", Active: a.active}, nil
}

func (a *staleIdleSubscriptionAgent) WatchCodexThread(context.Context, string, string, func(string)) (string, error) {
	return "", nil
}

func (a *staleIdleSubscriptionAgent) SteerCodexThread(context.Context, string, string, string, string) error {
	return nil
}

func (a *staleIdleSubscriptionAgent) InterruptCodexThread(context.Context, string, string, string) error {
	return nil
}

func TestUnsubscribeCodexThreadIfUnusedLockedRejectsStaleSubscriptionVersion(t *testing.T) {
	h := newTestHandler()
	subscription := &staleIdleSubscriptionAgent{version: 2}
	if attempted, err := h.unsubscribeCodexThreadIfUnusedLocked(
		context.Background(), subscription, "thread-1", 1, "",
	); err != nil || attempted {
		t.Fatalf("stale version unsubscribe=(%v,%v), want blocked", attempted, err)
	}
	if subscription.unsubscribes != 0 {
		t.Fatalf("thread/unsubscribe calls=%d, want zero for stale idle snapshot", subscription.unsubscribes)
	}
	if attempted, err := h.unsubscribeCodexThreadIfUnusedLocked(
		context.Background(), subscription, "thread-1", 2, "",
	); err != nil || !attempted {
		t.Fatalf("current version unsubscribe=(%v,%v), want released", attempted, err)
	}
	if subscription.unsubscribes != 1 {
		t.Fatalf("thread/unsubscribe calls=%d, want one", subscription.unsubscribes)
	}
}

func TestFinalizeHeldCodexFollowerRecoveryDistinguishesExternalInterrupt(t *testing.T) {
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}
	tests := []struct {
		name         string
		entryStopped bool
		body         string
		wantStopped  bool
		wantText     []string
	}{
		{
			name:     "external interruption without stop intent",
			wantText: []string{"Codex 本地任务已中断。"},
		},
		{
			name:         "local stop intent preserved",
			entryStopped: true,
			wantStopped:  true,
			wantText:     []string{"任务已按请求停止。"},
		},
		{
			name:     "external interruption keeps final body",
			body:     "部分输出",
			wantText: []string{"部分输出", "Codex 本地任务已中断。"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outbox, err := newTerminalOutbox(t.TempDir()+"/outbox.json", platform.NewRegistry(nil))
			if err != nil {
				t.Fatal(err)
			}
			reference := testDurableStreamReference("card-1")
			entry, err := outbox.reserve(terminalOutboxDraft{
				Route: route, Stream: &reference, Text: "恢复中", Stopped: test.entryStopped,
			})
			if err != nil {
				t.Fatal(err)
			}
			snapshot := codexFollowerSnapshot{
				BindingKey: "binding-1",
				Revision:   1,
				Target: codexFrontendFollower{
					ThreadID: "thread-1", DeliveryRoute: route, WorkspaceRoot: t.TempDir(),
					AuthorizedIdentity: "user-1",
				},
			}
			state := externalCodexTaskState{CodexThreadState: agent.CodexThreadState{
				ThreadID: "thread-1", LastTurnID: "turn-1", LastTurnStatus: "interrupted",
				LastAgentMessageText: test.body,
			}}
			h := NewHandler(nil, nil)
			if err := h.finalizeHeldCodexFollowerRecovery(outbox, entry, snapshot, state); err != nil {
				t.Fatalf("finalizeHeldCodexFollowerRecovery: %v", err)
			}
			updated := outbox.entryLocked(entry.ID)
			if updated == nil {
				t.Fatal("staged recovery entry disappeared")
			}
			if updated.Stopped != test.wantStopped {
				t.Fatalf("stopped=%v, want %v", updated.Stopped, test.wantStopped)
			}
			for _, fragment := range test.wantText {
				if !strings.Contains(updated.Text, fragment) {
					t.Fatalf("text=%q, want fragment %q", updated.Text, fragment)
				}
			}
		})
	}
}

type versionBumpingFollowerAgent struct {
	*codexFollowerWatchAgent
	mu      sync.Mutex
	version uint64
}

func (a *versionBumpingFollowerAgent) CodexThreadSubscriptionVersion(string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.version
}

func (a *versionBumpingFollowerAgent) UnsubscribeCodexThreadAtVersion(
	ctx context.Context,
	threadID string,
	version uint64,
) (bool, error) {
	if version != a.CodexThreadSubscriptionVersion(threadID) {
		return false, nil
	}
	return a.codexFollowerWatchAgent.UnsubscribeCodexThread(ctx, threadID)
}

func (a *versionBumpingFollowerAgent) ReadCodexThreadState(
	ctx context.Context,
	conversationID string,
	threadID string,
) (agent.CodexThreadState, error) {
	// A new turn subscribing on the same connection bumps the version between
	// the idle snapshot and the unsubscribe decision.
	a.mu.Lock()
	a.version++
	a.mu.Unlock()
	return a.codexFollowerWatchAgent.ReadCodexThreadState(ctx, conversationID, threadID)
}

func TestInactiveFollowerUnsubscribeBlockedByNewSubscriptionVersion(t *testing.T) {
	h, base, registry, snapshot, watchDone := newCodexFollowerFixture(t, agent.CodexThreadState{
		ThreadID: "thread-local", LastTurnID: "turn-done", LastTurnStatus: "completed",
	})
	defer close(watchDone)
	ag := &versionBumpingFollowerAgent{codexFollowerWatchAgent: base}
	h.SetDefaultAgent("codex", ag)

	if err := h.reconcileCodexFollower(context.Background(), registry, snapshot); err != nil {
		t.Fatalf("reconcileCodexFollower() error=%v", err)
	}
	threads, operations := ag.threadHandoffSnapshot()
	if len(threads) != 0 || len(operations) != 0 {
		t.Fatalf("threads=%v operations=%v, stale idle snapshot must not unsubscribe a newly subscribed thread", threads, operations)
	}
	if _, ok := h.ensureCodexSessions().followerSnapshot(snapshot.BindingKey); !ok {
		t.Fatal("blocked unsubscribe removed the durable follower binding")
	}
}

type blockingInactiveFollowerAgent struct {
	*codexFollowerWatchAgent
	mu          sync.Mutex
	version     uint64
	active      bool
	readCalls   int
	blockOnRead int
	readEntered chan struct{}
	readRelease chan struct{}
	readOnce    sync.Once
}

func (a *blockingInactiveFollowerAgent) CodexThreadSubscriptionVersion(string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.version
}

func (a *blockingInactiveFollowerAgent) UnsubscribeCodexThreadAtVersion(
	ctx context.Context,
	threadID string,
	version uint64,
) (bool, error) {
	if version != a.CodexThreadSubscriptionVersion(threadID) {
		return false, nil
	}
	return a.codexFollowerWatchAgent.UnsubscribeCodexThread(ctx, threadID)
}

func (a *blockingInactiveFollowerAgent) ReadCodexThreadState(
	_ context.Context,
	_ string,
	threadID string,
) (agent.CodexThreadState, error) {
	a.mu.Lock()
	a.readCalls++
	block := a.readCalls == a.blockOnRead
	active := a.active && a.readCalls >= a.blockOnRead
	a.mu.Unlock()
	if block {
		a.readOnce.Do(func() { close(a.readEntered) })
		<-a.readRelease
	}
	return agent.CodexThreadState{ThreadID: threadID, Active: active}, nil
}

func TestInactiveFollowerUnsubscribeReadsOutsideThreadControlAndDeliveryLocks(t *testing.T) {
	h, base, registry, snapshot, watchDone := newCodexFollowerFixture(t, agent.CodexThreadState{
		ThreadID: "thread-local", LastTurnID: "turn-done", LastTurnStatus: "completed",
	})
	defer close(watchDone)
	ag := &blockingInactiveFollowerAgent{
		codexFollowerWatchAgent: base,
		active:                  true,
		// The first read resolves the inactive snapshot. The second read is the
		// helper's authoritative idle recheck.
		blockOnRead: 2,
		readEntered: make(chan struct{}),
		readRelease: make(chan struct{}),
	}
	h.SetDefaultAgent("codex", ag)
	done := make(chan error, 1)
	go func() {
		done <- h.reconcileCodexFollower(context.Background(), registry, snapshot)
	}()
	select {
	case <-ag.readEntered:
	case err := <-done:
		t.Fatalf("idle reconcile returned before the blocked read: %v", err)
	}

	// The RPC is blocked after inactive reconciliation. The global delivery
	// write lock must already be available because the follower read lock was
	// released before the helper.
	if !h.codexFollowerDeliveryMu.TryLock() {
		t.Fatal("follower delivery read lock is still held while idle unsubscribe blocks")
	}
	h.codexFollowerDeliveryMu.Unlock()

	// The same thread's control lock must also be available because the RPC is
	// executed outside the thread control critical section.
	controlDone := make(chan error, 1)
	go func() {
		unlock, err := h.lockCodexThreadControlContext(context.Background(), snapshot.Target.ThreadID)
		if err != nil {
			controlDone <- err
			return
		}
		unlock()
		controlDone <- nil
	}()
	select {
	case err := <-controlDone:
		if err != nil {
			t.Fatalf("lock thread control: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("thread control lock is held across ReadCodexThreadState")
	}

	close(ag.readRelease)
	if err := <-done; err != nil {
		t.Fatalf("reconcileCodexFollower: %v", err)
	}
	threads, operations := ag.threadHandoffSnapshot()
	if len(threads) != 0 || len(operations) != 0 {
		t.Fatalf("threads=%v operations=%v, active thread must not be unsubscribed", threads, operations)
	}
}
