package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/platform"
)

func TestTerminalOutboxEvictsDeliveredParentWithOnlyDeadLetterSupersedes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	outbox, err := newTerminalOutbox(path, platform.NewRegistry(nil))
	if err != nil {
		t.Fatal(err)
	}
	outbox.maxEntries = 2
	base := time.Date(2026, 8, 8, 10, 0, 0, 0, time.UTC)
	outbox.now = func() time.Time { return base }
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}

	zombie, err := outbox.enqueue(terminalOutboxDraft{Route: route, Text: "已完成结果"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.enqueue(terminalOutboxDraft{Route: route, Text: "仍待投递"}); err != nil {
		t.Fatal(err)
	}
	outbox.mu.Lock()
	stored := outbox.entryLocked(zombie.ID)
	stored.TextDelivered = true
	pending := testPendingStreamSupersede("00000000-0000-4000-8000-000000000201", route, "card-old", base)
	pending.DeadLetter = true
	pending.DeadLetterAt = base
	stored.PendingSupersedes = []pendingStreamSupersede{pending}
	if err := outbox.persistLocked(); err != nil {
		outbox.mu.Unlock()
		t.Fatal(err)
	}
	outbox.mu.Unlock()

	fresh, err := outbox.reserve(terminalOutboxDraft{Route: route, Text: "新终态"})
	if err != nil {
		t.Fatalf("reserve at capacity with dead-letter supersede zombie: %v", err)
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if len(outbox.entries) != outbox.maxEntries || outbox.entryLocked(zombie.ID) != nil ||
		outbox.entryLocked(fresh.ID) == nil {
		t.Fatalf("entries after zombie eviction=%#v", outbox.entries)
	}
}

type blockingCheckpointReplier struct {
	*outboxTestReplier
	checkpointEntered chan struct{}
	checkpointRelease chan struct{}
	textStarted       chan time.Time
	textDeadline      chan time.Time
}

func (r *blockingCheckpointReplier) DeliverTerminal(ctx context.Context, checkpoint platform.TerminalCheckpoint) error {
	close(r.checkpointEntered)
	select {
	case <-r.checkpointRelease:
	case <-ctx.Done():
		return ctx.Err()
	}
	return r.outboxTestReplier.DeliverTerminal(ctx, checkpoint)
}

func (r *blockingCheckpointReplier) SendResultIdempotent(
	ctx context.Context,
	_ platform.TerminalResult,
	_ string,
) error {
	deadline, _ := ctx.Deadline()
	r.textStarted <- time.Now()
	r.textDeadline <- deadline
	<-ctx.Done()
	return ctx.Err()
}

func TestTerminalOutboxTextStageTimeoutStartsAfterCheckpointDone(t *testing.T) {
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}
	base := newOutboxTestReplier(route)
	reply := &blockingCheckpointReplier{
		outboxTestReplier: base,
		checkpointEntered: make(chan struct{}),
		checkpointRelease: make(chan struct{}),
		textStarted:       make(chan time.Time, 1),
		textDeadline:      make(chan time.Time, 1),
	}
	outbox, err := newTerminalOutbox(filepath.Join(t.TempDir(), "outbox.json"), platform.NewRegistry(nil))
	if err != nil {
		t.Fatal(err)
	}
	outbox.deliveryTimeout = 300 * time.Millisecond
	checkpoint := &platform.TerminalCheckpoint{Kind: "test.terminal.v1", Payload: json.RawMessage(`{"card_id":"card-1"}`)}
	entry, err := outbox.enqueue(terminalOutboxDraft{
		Route: route, Checkpoint: checkpoint, Text: "最终结果", RichResult: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if entry.Route.Platform != platform.PlatformFeishu || !entry.RichResult || entry.Checkpoint == nil || entry.CheckpointDelivered {
		t.Fatalf("entry=%#v, want Feishu rich result with undelivered checkpoint", entry)
	}
	done := make(chan error, 1)
	go func() { done <- outbox.attempt(context.Background(), entry.ID, reply) }()
	<-reply.checkpointEntered
	// Block the checkpoint for most of one delivery budget, then measure the
	// text stage's own budget from its actual start. A timeout created before
	// checkpointDone would leave less than a third of the budget.
	time.Sleep(200 * time.Millisecond)
	releasedAt := time.Now()
	close(reply.checkpointRelease)
	textStartedAt := <-reply.textStarted
	textDeadline := <-reply.textDeadline
	if textStartedAt.Before(releasedAt) {
		t.Fatalf("text started at %s before checkpoint release %s", textStartedAt, releasedAt)
	}
	if !textDeadline.After(releasedAt) {
		t.Fatalf("text deadline=%s, want budget starting after checkpoint release %s", textDeadline, releasedAt)
	}
	if remaining := textDeadline.Sub(textStartedAt); remaining < 2*outbox.deliveryTimeout/3 {
		t.Fatalf("text budget remaining=%s, want an independent full budget", remaining)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("terminal attempt did not finish after text timeout")
	}
}

func TestTerminalOutboxAttachNotReadyBackoffStaysInMemory(t *testing.T) {
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}
	reply := newOutboxTestReplier(route)
	path := filepath.Join(t.TempDir(), "outbox.json")
	outbox, err := newTerminalOutbox(path, newOutboxTestRegistry(route, reply))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 8, 8, 10, 0, 0, 0, time.UTC)
	now := base
	outbox.now = func() time.Time { return now }
	entry, err := outbox.enqueue(terminalOutboxDraft{Route: route, Text: "等待 attach"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 4; attempt++ {
		if err := outbox.deferDelivery(entry.ID, "attach_not_ready"); err != nil {
			t.Fatal(err)
		}
		outbox.mu.Lock()
		got := outbox.entryLocked(entry.ID).NextAttempt
		outbox.mu.Unlock()
		want := now.Add(terminalOutboxBackoff(attempt))
		if !got.Equal(want) {
			t.Fatalf("attempt %d NextAttempt=%s, want %s", attempt, got, want)
		}
		now = now.Add(time.Second)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("attach_not_ready deferral persisted to disk")
	}

	if err := outbox.attempt(context.Background(), entry.ID, reply); err != nil {
		t.Fatalf("delivery after attach ready: %v", err)
	}
	outbox.mu.Lock()
	remaining := len(outbox.attachDeferrals)
	entryRemaining := outbox.entryLocked(entry.ID) != nil
	outbox.mu.Unlock()
	if remaining != 0 || entryRemaining {
		t.Fatalf("attach deferrals=%d entryRemaining=%v, want cleared after success", remaining, entryRemaining)
	}
}

func TestTerminalOutboxAttachNotReadyBackoffClearsOnRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	outbox, err := newTerminalOutbox(path, platform.NewRegistry(nil))
	if err != nil {
		t.Fatal(err)
	}
	route := platform.DeliveryRoute{Platform: platform.PlatformFeishu, AccountID: "cli_a", ChatID: "oc_chat"}
	entry, err := outbox.enqueue(terminalOutboxDraft{Route: route, Text: "删除后退避应清空"})
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.deferDelivery(entry.ID, "attach_not_ready"); err != nil {
		t.Fatal(err)
	}
	if err := outbox.removeDelivered(entry.ID); err != nil {
		t.Fatal(err)
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if len(outbox.attachDeferrals) != 0 {
		t.Fatalf("attach deferrals=%#v, want cleared on removal", outbox.attachDeferrals)
	}
}
