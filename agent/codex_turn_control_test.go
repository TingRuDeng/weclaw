package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestActiveTurnControlBroadcastReachesOwnerAndObservers(t *testing.T) {
	tests := []struct {
		name string
		run  func(*ACPAgent)
		kind string
	}{
		{name: "interrupt", run: func(a *ACPAgent) { a.interruptActiveTurns("runtime exited") }, kind: "interrupted"},
		{name: "fail", run: func(a *ACPAgent) { a.failActiveTurns("runtime failed") }, kind: "error"},
		{name: "app-server fail", run: func(a *ACPAgent) { a.failAppServerActiveTurns("client lost") }, kind: "interrupted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
			owner := make(chan *codexTurnEvent, 4)
			if !a.registerTurnChannel("thread-1", owner) {
				t.Fatal("failed to register turn owner")
			}
			first := make(chan *codexTurnEvent, 4)
			second := make(chan *codexTurnEvent, 4)
			firstID := a.registerTurnObserver("thread-1", first)
			secondID := a.registerTurnObserver("thread-1", second)
			defer a.unregisterTurnObserver("thread-1", firstID, first)
			defer a.unregisterTurnObserver("thread-1", secondID, second)

			test.run(a)

			for name, channel := range map[string]chan *codexTurnEvent{
				"owner": owner, "observer-1": first, "observer-2": second,
			} {
				select {
				case event := <-channel:
					if event == nil || event.Kind != test.kind || event.Text == "" {
						t.Fatalf("%s event=%#v, want kind=%q with reason", name, event, test.kind)
					}
				default:
					t.Fatalf("%s did not receive the control event", name)
				}
			}
		})
	}
}

func TestCollectAttachedCodexTurnReturnsDetachedAndUnregistersObserver(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, Cwd: t.TempDir(),
	})
	seedCodexAppServerThreadBinding(a, "conversation-1", "thread-1", false)
	a.markCodexThreadSubscribed("thread-1")
	a.rpcCall = codexThreadSnapshotRPC(t,
		json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active"}}}`),
		json.RawMessage(`{"data":[{"id":"turn-1","status":"inProgress"}],"nextCursor":null}`),
		map[string]json.RawMessage{"turn-1": json.RawMessage(`{"data":[],"nextCursor":null}`)},
	)
	ctx, detach := ContextWithCodexObserverDetach(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := a.watchCodexThreadWithReconcile(ctx, codexThreadWatchOptions{
			conversationID: "conversation-1", threadID: "thread-1", targetTurnID: "turn-1",
			onReady: func(CodexThreadObserverReady) error {
				close(ready)
				return nil
			},
		})
		done <- err
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("watch exited before ready: %v", err)
	}
	detach()
	if err := <-done; !errors.Is(err, ErrCodexObserverDetached) {
		t.Fatalf("watch error=%v, want ErrCodexObserverDetached", err)
	}
	a.notifyMu.Lock()
	observers := len(a.turnObservers["thread-1"])
	a.notifyMu.Unlock()
	if observers != 0 {
		t.Fatalf("observers remaining=%d, want detached observer unregistered", observers)
	}
}

func TestCodexTurnUnprovenExitsRetainUncertainWriterLease(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "observer detached", err: ErrCodexObserverDetached},
		{name: "input delivery unconfirmed", err: unconfirmedCodexInputDelivery(nil)},
		{name: "turn start acceptance failed", err: fmt.Errorf("%w: accept failed", errCodexTurnStartAcceptanceFailed)},
		{name: "interaction response failed", err: fmt.Errorf("%w: approval failed", errCodexInteractionResponseFailed)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, lease := newCodexTurnLeaseFixture(t, "thread-1")

			if !retainCodexTurnLeaseOnUnprovenExit(lease, test.err) {
				t.Fatalf("error=%v was not classified as a terminal-unproven exit", test.err)
			}
			exists, uncertain := a.codexOwners.writerLeaseStatus("thread-1")
			if !exists || !uncertain {
				t.Fatalf("lease exists=%v uncertain=%v, want retained uncertain lease", exists, uncertain)
			}
		})
	}
}

func TestCodexTurnDefiniteRejectionReleasesWriterLease(t *testing.T) {
	a, lease := newCodexTurnLeaseFixture(t, "thread-1")
	if retainCodexTurnLeaseOnUnprovenExit(lease, errors.New("permission denied")) {
		t.Fatal("definite rejection was classified as a terminal-unproven exit")
	}
	lease.finish()
	exists, _ := a.codexOwners.writerLeaseStatus("thread-1")
	if exists {
		t.Fatal("definite rejection kept the writer lease")
	}
}

func newCodexTurnLeaseFixture(t *testing.T, threadID string) (*ACPAgent, *codexWriterLease) {
	t.Helper()
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest(threadID, "route-1", 1)
	a.mu.Lock()
	a.started = true
	a.mu.Unlock()
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	if _, err := a.codexOwners.activateRuntime(request, CodexRuntimeWeClaw, CodexThreadState{
		ThreadID: threadID,
	}); err != nil {
		t.Fatal(err)
	}
	lease, err := a.codexOwners.beginTurn(request)
	if err != nil {
		t.Fatal(err)
	}
	return a, lease
}

func TestRunCodexTurnStripsAdmissionKeyAfterPermitRelease(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.mu.Lock()
	a.started = true
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	a.mu.Unlock()
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	if _, err := a.codexOwners.activateRuntime(request, CodexRuntimeWeClaw, CodexThreadState{
		ThreadID: "thread-1",
	}); err != nil {
		t.Fatal(err)
	}
	var turnStarted atomic.Bool
	var watchStarted atomic.Bool
	var admissionKeyLeaked atomic.Bool
	resumeCalls := 0
	a.rpcCall = func(ctx context.Context, method string, _ interface{}) (json.RawMessage, error) {
		hasAdmissionKey := ctx.Value(codexAdmittedTurnContextKey{}) != nil
		if turnStarted.Load() && method == "thread/resume" {
			if hasAdmissionKey {
				admissionKeyLeaked.Store(true)
			}
			watchStarted.Store(true)
		} else if watchStarted.Load() && method != "turn/start" && hasAdmissionKey {
			admissionKeyLeaked.Store(true)
		}
		switch method {
		case "thread/read":
			status := "idle"
			if turnStarted.Load() {
				status = "active"
			}
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"` + status + `"}}}`), nil
		case "thread/turns/list":
			if turnStarted.Load() {
				return json.RawMessage(`{"data":[{"id":"turn-1","status":"inProgress","items":[]}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[{"id":"turn-old","status":"completed","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[{"turnId":"turn-1","item":{"id":"user-1","type":"userMessage","text":"执行一次"}}],"nextCursor":null}`), nil
		case "thread/resume":
			resumeCalls++
			return json.RawMessage(`{"thread":{"id":"thread-1"}}`), nil
		case "turn/start":
			turnStarted.Store(true)
			return nil, ErrCodexInputDeliveryUnknown
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-1", "已完成")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "执行一次",
	})
	if err != nil || reply != "已完成" {
		t.Fatalf("reply=%q error=%v", reply, err)
	}
	if admissionKeyLeaked.Load() {
		t.Fatal("Watch/Subscribe received a context carrying the released admission key")
	}
	if resumeCalls == 0 {
		t.Fatal("observer subscription did not run after permit release")
	}
}

func TestRunCodexTurnUnconfirmedDeliveryRetainsUncertainLease(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.mu.Lock()
	a.started = true
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	a.mu.Unlock()
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-old","status":"completed","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			return nil, ErrCodexInputDeliveryUnknown
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "可能已写入但无法确认",
	})
	if !errors.Is(err, ErrCodexInputDeliveryUnconfirmed) {
		t.Fatalf("RunCodexTurn error=%v, want ErrCodexInputDeliveryUnconfirmed", err)
	}
	exists, uncertain := a.codexOwners.writerLeaseStatus("thread-1")
	if !exists || !uncertain {
		t.Fatalf("lease exists=%v uncertain=%v, want retained uncertain lease", exists, uncertain)
	}
}

func TestRunCodexTurnOnTurnStartedFailureRetainsUncertainLease(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	turnStarted := false
	a.mu.Lock()
	a.started = true
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	a.mu.Unlock()
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			status := "idle"
			if turnStarted {
				status = "active"
			}
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"` + status + `"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			turnStarted = true
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		case "turn/interrupt":
			return json.RawMessage(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "启动后确认失败",
		OnTurnStarted: func(CodexThreadRef, string) error {
			return errors.New("persist started turn failed")
		},
	})
	if !errors.Is(err, errCodexTurnStartAcceptanceFailed) {
		t.Fatalf("RunCodexTurn error=%v, want acceptance failure", err)
	}
	exists, uncertain := a.codexOwners.writerLeaseStatus("thread-1")
	if !exists || !uncertain {
		t.Fatalf("lease exists=%v uncertain=%v, want retained uncertain lease", exists, uncertain)
	}
}
