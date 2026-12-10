package agent

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

type desktopSnapshotRequestRecord struct {
	thread   string
	epoch    uint64
	revision uint64
	token    uint64
}

func desktopSnapshotGap(store *codexDesktopStateStore, threadID string, revision uint64) codexDesktopStateUpdate {
	return desktopSnapshotGapAtEpoch(store, threadID, 1, revision)
}

func desktopSnapshotGapAtEpoch(
	store *codexDesktopStateStore,
	threadID string,
	epoch uint64,
	revision uint64,
) codexDesktopStateUpdate {
	update, _ := store.applyPatchSet(codexDesktopPatchSetSpec{
		threadID: threadID, epoch: epoch, baseRevision: 100, revision: revision,
	})
	return update
}

func TestCodexDesktopSnapshotRequestsCoalescePerThread(t *testing.T) {
	requests := make(chan desktopSnapshotRequestRecord, 8)
	store := newCodexDesktopStateStore(codexDesktopStateOptions{
		now: time.Now,
		requestSnapshot: func(threadID string, epoch uint64, revision uint64, token uint64) {
			requests <- desktopSnapshotRequestRecord{thread: threadID, epoch: epoch, revision: revision, token: token}
		},
	})

	if update := desktopSnapshotGap(store, "thread-1", 3); !update.NeedsSnapshot {
		t.Fatalf("update=%#v, want needs snapshot", update)
	}
	first := <-requests
	if first.thread != "thread-1" || first.revision != 3 {
		t.Fatalf("first request=%#v, want thread-1 revision 3", first)
	}
	desktopSnapshotGap(store, "thread-1", 7)
	select {
	case extra := <-requests:
		t.Fatalf("consecutive gap triggered duplicate request: %#v", extra)
	default:
	}
	store.mu.Lock()
	target, hasTarget := store.needsSnapshot["thread-1"]
	inFlight, hasInFlight := store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if !hasTarget || target.epoch != 1 || target.revision != 7 {
		t.Fatalf("needsSnapshot=%+v present=%t, want epoch 1 revision 7", target, hasTarget)
	}
	if !hasInFlight || inFlight.revision != 3 || inFlight.token != first.token {
		t.Fatalf("in-flight=%#v present=%t, want first request only", inFlight, hasInFlight)
	}

	desktopSnapshotGap(store, "thread-2", 11)
	second := <-requests
	if second.thread != "thread-2" || second.revision != 11 {
		t.Fatalf("second request=%#v, want independent thread-2 request", second)
	}
}

func TestCodexDesktopSnapshotFailureCleanupPreservesHigherRevision(t *testing.T) {
	requests := make(chan desktopSnapshotRequestRecord, 8)
	store := newCodexDesktopStateStore(codexDesktopStateOptions{
		now: time.Now,
		requestSnapshot: func(threadID string, epoch uint64, revision uint64, token uint64) {
			requests <- desktopSnapshotRequestRecord{thread: threadID, epoch: epoch, revision: revision, token: token}
		},
	})

	desktopSnapshotGap(store, "thread-1", 3)
	first := <-requests
	storage := func() (codexDesktopSnapshotTarget, bool, bool) {
		store.mu.Lock()
		defer store.mu.Unlock()
		target, ok := store.needsSnapshot["thread-1"]
		_, inFlight := store.snapshotRequests["thread-1"]
		return target, ok, inFlight
	}
	store.completeSnapshotRequest("thread-1", first.epoch, first.token, first.revision, true)
	if target, ok, inFlight := storage(); ok || inFlight {
		t.Fatalf("failed request cleanup target=%+v present=%t inFlight=%t, want cleared", target, ok, inFlight)
	}

	// 同一 revision 在失败后可以重新触发补拉。
	desktopSnapshotGap(store, "thread-1", 3)
	retry := <-requests
	if retry.revision != 3 || retry.token == first.token {
		t.Fatalf("retry=%#v, want a fresh request token", retry)
	}
	// 请求期间出现更高 revision：失败清理不得删除新目标。
	desktopSnapshotGap(store, "thread-1", 8)
	store.completeSnapshotRequest("thread-1", retry.epoch, retry.token, retry.revision, true)
	target, ok, inFlight := storage()
	if !ok || target.epoch != 1 || target.revision != 8 || inFlight {
		t.Fatalf("higher target after failure target=%+v present=%t inFlight=%t, want keep 8", target, ok, inFlight)
	}

	// 后续更高 revision 仍可再次触发。
	desktopSnapshotGap(store, "thread-1", 9)
	next := <-requests
	if next.revision != 9 {
		t.Fatalf("next request=%#v, want revision 9", next)
	}
	// 迟到的旧 token 不得清掉新请求。
	store.completeSnapshotRequest("thread-1", retry.epoch, retry.token, retry.revision, true)
	if target, ok, inFlight := storage(); !ok || target.epoch != 1 || target.revision != 9 || !inFlight {
		t.Fatalf("stale completion cleared new request target=%+v present=%t inFlight=%t", target, ok, inFlight)
	}
}

func TestCodexDesktopSnapshotSuccessWaitsForAppliedRevision(t *testing.T) {
	requests := make(chan desktopSnapshotRequestRecord, 4)
	store := newCodexDesktopStateStore(codexDesktopStateOptions{
		now: time.Now,
		requestSnapshot: func(threadID string, epoch uint64, revision uint64, token uint64) {
			requests <- desktopSnapshotRequestRecord{thread: threadID, epoch: epoch, revision: revision, token: token}
		},
	})
	desktopSnapshotGap(store, "thread-1", 5)
	request := <-requests
	store.completeSnapshotRequest("thread-1", request.epoch, request.token, request.revision, false)
	store.mu.Lock()
	_, pending := store.needsSnapshot["thread-1"]
	store.mu.Unlock()
	if !pending {
		t.Fatal("successful request without applied snapshot dropped the target")
	}
	if _, err := store.applySnapshot(codexDesktopSnapshotSpec{
		threadID: "thread-1", epoch: 1, revision: 5, raw: desktopStateFixture("thread-1", "idle"),
	}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	_, pending = store.needsSnapshot["thread-1"]
	store.mu.Unlock()
	if pending {
		t.Fatal("applied snapshot should clear needsSnapshot")
	}
}

func TestCodexDesktopSnapshotRecoveryDoesNotBlockBroadcastWorker(t *testing.T) {
	broadcasts := make(chan string, 4)
	historyRequests := make(chan codexDesktopEnvelope, 4)
	releaseHistory := make(chan struct{})
	historyServed := make(chan struct{})
	dial := codexDesktopTestDial(t, func(conn net.Conn, _ int) {
		serveCodexDesktopTestInitialize(t, conn, "desktop-client")
		writeCodexDesktopTestEnvelope(t, conn, desktopGapBroadcast(t, "thread-1", 11))
		writeCodexDesktopTestEnvelope(t, conn, desktopGapBroadcast(t, "thread-2", 21))
		requests := make([]codexDesktopEnvelope, 0, 2)
		for len(requests) < 2 {
			request, err := readCodexDesktopTestEnvelopeRaw(conn)
			if err != nil {
				return
			}
			requests = append(requests, request)
			historyRequests <- request
		}
		<-releaseHistory
		for _, request := range requests {
			_ = writeCodexDesktopTestSuccessRaw(conn, request.RequestID, map[string]uint64{"revision": 100})
		}
		close(historyServed)
	})
	runtime := &codexDesktopRuntime{tracked: map[string]bool{"thread-1": true, "thread-2": true}}
	options := codexDesktopTestOptions(dial)
	options.requestTimeout = 2 * time.Second
	options.onBroadcast = func(epoch uint64, envelope codexDesktopEnvelope) {
		runtime.handleBroadcast(epoch, envelope)
		broadcasts <- codexDesktopBroadcastThreadID(envelope)
	}
	client := newCodexDesktopClient(options)
	runtime.client = client
	runtime.state = runtime.newDesktopState(client, nil)
	defer func() { _ = client.Close() }()
	if err := client.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case threadID := <-broadcasts:
			seen[threadID] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("snapshot recovery blocked broadcast worker: seen=%v", seen)
		}
	}
	for i := 0; i < 2; i++ {
		select {
		case <-historyRequests:
		case <-time.After(2 * time.Second):
			t.Fatal("snapshot recovery request was not issued")
		}
	}
	close(releaseHistory)
	select {
	case <-historyServed:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot recovery request was not served")
	}
}

func readCodexDesktopTestEnvelopeRaw(conn net.Conn) (codexDesktopEnvelope, error) {
	payload, err := readCodexDesktopFrame(conn)
	if err != nil {
		return codexDesktopEnvelope{}, err
	}
	return decodeCodexDesktopEnvelope(payload)
}

func writeCodexDesktopTestSuccessRaw(conn net.Conn, requestID string, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	envelope, err := encodeCodexDesktopEnvelope(codexDesktopEnvelope{
		Type: codexDesktopEnvelopeResponse, RequestID: requestID,
		ResultType: codexDesktopResultSuccess, Result: payload,
	})
	if err != nil {
		return err
	}
	return writeCodexDesktopFrame(conn, envelope)
}

func TestCodexDesktopSnapshotRequestCancelsOnDisconnect(t *testing.T) {
	dialStarted := make(chan struct{})
	dialCanceled := make(chan struct{})
	client := newCodexDesktopClient(codexDesktopClientOptions{
		dial: func(ctx context.Context) (net.Conn, error) {
			close(dialStarted)
			<-ctx.Done()
			close(dialCanceled)
			return nil, ctx.Err()
		},
		requestID:        func() string { return "request-1" },
		requestTimeout:   2 * time.Second,
		discoveryTimeout: 2 * time.Second,
	})
	runtime := &codexDesktopRuntime{client: client}
	runtime.state = runtime.newDesktopState(client, nil)

	desktopSnapshotGapAtEpoch(runtime.state, "thread-1", client.Epoch(), 4)
	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot request did not start")
	}
	if err := runtime.disconnect(); err != nil {
		t.Fatalf("disconnect error=%v", err)
	}
	select {
	case <-dialCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect did not cancel snapshot request context")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.state.mu.Lock()
		_, inFlight := runtime.state.snapshotRequests["thread-1"]
		_, needs := runtime.state.needsSnapshot["thread-1"]
		runtime.state.mu.Unlock()
		if !inFlight && !needs {
			_ = client.Close()
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("canceled snapshot request did not clear state")
}

func desktopGapBroadcast(t *testing.T, threadID string, revision uint64) codexDesktopEnvelope {
	t.Helper()
	params, err := json.Marshal(codexDesktopStateParams{
		ConversationID: threadID,
		Change: codexDesktopStateChange{
			Type: "patches", BaseRevision: revision - 2, Revision: revision,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return codexDesktopEnvelope{
		Type: codexDesktopEnvelopeBroadcast, Method: "thread-stream-state-changed",
		Version: 11, Params: params,
	}
}

func TestCodexDesktopSnapshotEpochIsolation(t *testing.T) {
	requests := make(chan desktopSnapshotRequestRecord, 8)
	store := newCodexDesktopStateStore(codexDesktopStateOptions{
		now: time.Now,
		requestSnapshot: func(threadID string, epoch uint64, revision uint64, token uint64) {
			requests <- desktopSnapshotRequestRecord{thread: threadID, epoch: epoch, revision: revision, token: token}
		},
	})

	// epoch 1 的 gap 已发起请求但尚未返回。
	desktopSnapshotGapAtEpoch(store, "thread-1", 1, 5)
	old := <-requests
	if old.epoch != 1 || old.revision != 5 {
		t.Fatalf("old request=%+v, want epoch 1 revision 5", old)
	}

	// 断连重连到 epoch 2，同 revision gap 必须立刻发起新请求。
	desktopSnapshotGapAtEpoch(store, "thread-1", 2, 5)
	fresh := <-requests
	if fresh.epoch != 2 || fresh.revision != 5 || fresh.token == old.token {
		t.Fatalf("fresh request=%+v, want new epoch 2 token", fresh)
	}

	// 旧 epoch 的失败回调晚到，不得清掉新连接的目标或在途请求。
	store.completeSnapshotRequest("thread-1", old.epoch, old.token, old.revision, true)
	store.mu.Lock()
	target, hasTarget := store.needsSnapshot["thread-1"]
	inFlight, hasInFlight := store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if !hasTarget || target.epoch != 2 || target.revision != 5 {
		t.Fatalf("needsSnapshot=%+v present=%t, stale callback must keep epoch 2 target", target, hasTarget)
	}
	if !hasInFlight || inFlight.token != fresh.token || inFlight.epoch != 2 {
		t.Fatalf("in-flight=%+v present=%t, stale callback must keep epoch 2 request", inFlight, hasInFlight)
	}

	// epoch 2 快照到达后目标被清理，新连接恢复完成。
	if _, err := store.applySnapshot(codexDesktopSnapshotSpec{
		threadID: "thread-1", epoch: 2, revision: 5, raw: desktopStateFixture("thread-1", "idle"),
	}); err != nil {
		t.Fatal(err)
	}
	store.completeSnapshotRequest("thread-1", fresh.epoch, fresh.token, fresh.revision, false)
	store.mu.Lock()
	_, hasTarget = store.needsSnapshot["thread-1"]
	_, hasInFlight = store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if hasTarget || hasInFlight {
		t.Fatalf("epoch 2 recovery left target=%t inFlight=%t", hasTarget, hasInFlight)
	}
}

func TestCodexDesktopCancelSnapshotRequestsInvalidatesOldEpoch(t *testing.T) {
	store := newCodexDesktopStateStore(codexDesktopStateOptions{
		now:             time.Now,
		requestSnapshot: func(string, uint64, uint64, uint64) {},
	})
	runtime := &codexDesktopRuntime{state: store}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.snapshotCtx, runtime.snapshotCancel, runtime.snapshotEpoch = ctx, cancel, 1

	desktopSnapshotGapAtEpoch(store, "thread-1", 1, 7)
	store.mu.Lock()
	_, inFlight := store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if !inFlight {
		t.Fatal("epoch 1 request was not registered")
	}

	runtime.cancelSnapshotRequests()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("cancelSnapshotRequests did not cancel old context")
	}
	store.mu.Lock()
	_, inFlight = store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if inFlight {
		t.Fatal("cancelSnapshotRequests did not invalidate old epoch request")
	}

	// 重连后的首个同 revision gap 立即触发 epoch 2 请求。
	desktopSnapshotGapAtEpoch(store, "thread-1", 2, 7)
	store.mu.Lock()
	request, ok := store.snapshotRequests["thread-1"]
	store.mu.Unlock()
	if !ok || request.epoch != 2 {
		t.Fatalf("request=%+v present=%t, want fresh epoch 2 request", request, ok)
	}
}
