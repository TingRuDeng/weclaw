package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunCodexTurnDoesNotRetryObservationRaceAfterAcceptedTurn(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	startCalls, steerCalls := 0, 0
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle"}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			startCalls++
			return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
		case "turn/steer":
			steerCalls++
			return nil, fmt.Errorf("unexpected turn/steer")
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	go func() {
		for {
			a.notifyMu.Lock()
			registered := a.turnCh[request.Ref.ThreadID] != nil || len(a.turnObservers[request.Ref.ThreadID]) > 0
			a.notifyMu.Unlock()
			if registered {
				a.dispatchToTurnCh(request.Ref.ThreadID, &codexTurnEvent{
					Kind: "error", TurnID: "turn-1", Text: "thread already has an active turn",
				})
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "同一条输入",
	})
	if err == nil || !strings.Contains(err.Error(), "already has an active turn") {
		t.Fatalf("reply=%q error=%v, want observation race error", reply, err)
	}
	if startCalls != 1 || steerCalls != 0 {
		t.Fatalf("start=%d steer=%d, accepted turn must not be redispatched", startCalls, steerCalls)
	}
}

func TestCodexTurnRejectedStateRaceClassificationIsWriteOnly(t *testing.T) {
	plain := fmt.Errorf("thread already has an active turn")
	if isCodexRejectedTurnStateRace(plain) {
		t.Fatal("plain non-write error must not be retryable")
	}
	classified := classifyCodexRejectedTurnStateRace("turn/start", plain)
	if !isCodexRejectedTurnStateRace(classified) {
		t.Fatalf("write rejection=%v, want structured race", classified)
	}
	unknown := fmt.Errorf("%w: thread already has an active turn", ErrCodexInputDeliveryUnknown)
	if isCodexRejectedTurnStateRace(classifyCodexRejectedTurnStateRace("turn/start", unknown)) {
		t.Fatal("unknown delivery must never be classified as retryable rejection")
	}
}

func TestRunCodexTurnUnknownSteerDeliveryTextDoesNotRedispatch(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	accepted := false
	steerCalls := 0
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-live","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			if accepted {
				return json.RawMessage(`{"data":[{"turnId":"turn-live","item":{"id":"user-extra","type":"userMessage","text":"补充约束"}}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			steerCalls++
			accepted = true
			return nil, fmt.Errorf("%w: thread already has an active turn", ErrCodexInputDeliveryUnknown)
		case "turn/start":
			return nil, fmt.Errorf("unexpected turn/start")
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-live", "补充已生效")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "补充约束",
	})
	if err != nil || reply != "补充已生效" || steerCalls != 1 {
		t.Fatalf("reply=%q steerCalls=%d error=%v, unknown delivery must confirm once", reply, steerCalls, err)
	}
}
