package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestACPAgentRoutesToolUserInputRequestAndRespondsWithAnswers(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	turnCh := make(chan *codexTurnEvent, 1)
	observerID := a.registerTurnObserver("thread-1", turnCh)
	defer a.unregisterTurnObserver("thread-1", observerID, turnCh)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":62,"method":"item/tool/requestUserInput","params":{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","questions":[{"id":"mode","header":"执行方式","question":"请选择执行方式","options":[{"label":"快速","description":"优先速度"},{"label":"完整","description":"完整检查"}]}]}}`)

	var event *codexTurnEvent
	select {
	case event = <-turnCh:
	case <-time.After(time.Second):
		t.Fatalf("user input request was not routed; response=%s", output.String())
	}
	if event.UserInput == nil || event.TurnID != "turn-1" || event.ItemID != "item-1" {
		t.Fatalf("event=%#v", event)
	}
	request := event.UserInput.Request
	if request.RequestID != "62" || len(request.Questions) != 1 || request.Questions[0].Prompt != "请选择执行方式" {
		t.Fatalf("request=%#v", request)
	}
	ctx := ContextWithUserInputHandler(context.Background(), func(context.Context, UserInputRequest) (UserInputAnswers, error) {
		return UserInputAnswers{"mode": {"快速"}}, nil
	})
	if err := a.handleCodexUserInputEvent(ctx, event); err != nil {
		t.Fatalf("handleCodexUserInputEvent() error=%v", err)
	}

	var response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Result  struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || response.ID != 62 || response.Error != nil {
		t.Fatalf("response=%+v", response)
	}
	if got := response.Result.Answers["mode"].Answers; len(got) != 1 || got[0] != "快速" {
		t.Fatalf("answers=%#v", response.Result.Answers)
	}
	if pending := a.claimPendingCodexInteractions("thread-1"); len(pending) != 0 {
		t.Fatalf("pending interactions=%#v, want none after provider response", pending)
	}
	if brokers := a.turnInteractionBrokers["thread-1"]; len(brokers) != 0 {
		t.Fatalf("interaction brokers=%#v, want none after provider response", brokers)
	}
}

func TestACPAgentServerRequestResolvedSettlesPendingInteraction(t *testing.T) {
	a, _ := newACPServerRequestTestAgent(t)
	turnCh := make(chan *codexTurnEvent, 1)
	observerID := a.registerTurnObserver("thread-1", turnCh)
	defer a.unregisterTurnObserver("thread-1", observerID, turnCh)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":63,"method":"item/commandExecution/requestApproval","params":{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","startedAtMs":1,"command":"printf protocol-check","cwd":"/tmp","availableDecisions":["accept","decline"]}}`)

	var event *codexTurnEvent
	select {
	case event = <-turnCh:
	case <-time.After(time.Second):
		t.Fatal("approval request was not routed")
	}
	if event.Approval == nil || event.Approval.Request.Resolution == nil {
		t.Fatalf("approval event=%#v, want shared interaction resolution", event)
	}

	resolved := rpcResponse{
		Method: "serverRequest/resolved",
		Params: json.RawMessage(`{"threadId":"thread-1","requestId":63}`),
	}
	if !a.dispatchCodexNotification(resolved, "") {
		t.Fatal("serverRequest/resolved notification was not consumed")
	}
	select {
	case <-event.Approval.Request.Resolution.Done():
	case <-time.After(time.Second):
		t.Fatal("external resolution did not settle the pending approval")
	}
	if err := event.Approval.Request.Resolution.Err(); !errors.Is(err, ErrCodexInteractionResolvedExternally) {
		t.Fatalf("resolution error=%v, want ErrCodexInteractionResolvedExternally", err)
	}
	if pending := a.claimPendingCodexInteractions("thread-1"); len(pending) != 0 {
		t.Fatalf("pending interactions=%#v, want none after external resolution", pending)
	}
	if brokers := a.turnInteractionBrokers["thread-1"]; len(brokers) != 0 {
		t.Fatalf("interaction brokers=%#v, want none after external resolution", brokers)
	}
}

func TestACPAgentTerminalEventSettlesAndForgetsTurnInteractions(t *testing.T) {
	a, _ := newACPServerRequestTestAgent(t)
	turnCh := make(chan *codexTurnEvent, 2)
	observerID := a.registerTurnObserver("thread-1", turnCh)
	defer a.unregisterTurnObserver("thread-1", observerID, turnCh)

	request := &codexApprovalRequest{Request: ApprovalRequest{RequestID: "64"}}
	a.dispatchToTurnCh("thread-1", &codexTurnEvent{
		Kind: "approval_request", TurnID: "turn-1", Approval: request,
	})
	event := <-turnCh
	if event.Approval == nil || event.Approval.Request.Resolution == nil {
		t.Fatalf("approval event=%#v, want shared interaction resolution", event)
	}

	a.dispatchToTurnCh("thread-1", &codexTurnEvent{Kind: "completed", TurnID: "turn-1"})
	select {
	case <-event.Approval.Request.Resolution.Done():
	case <-time.After(time.Second):
		t.Fatal("turn terminal event did not settle the pending interaction")
	}
	if err := event.Approval.Request.Resolution.Err(); !errors.Is(err, ErrCodexTurnTerminal) {
		t.Fatalf("resolution error=%v, want ErrCodexTurnTerminal", err)
	}
	if pending := a.claimPendingCodexInteractions("thread-1"); len(pending) != 0 {
		t.Fatalf("pending interactions=%#v, want none after turn terminal", pending)
	}
	if brokers := a.turnInteractionBrokers["thread-1"]; len(brokers) != 0 {
		t.Fatalf("interaction brokers=%#v, want none after turn terminal", brokers)
	}
}

func TestCodexInteractionBrokerPrefersExternalResolutionOverResponderError(t *testing.T) {
	for _, test := range []struct {
		name       string
		resolveErr error
		wantErr    error
	}{
		{name: "resolved by another frontend", resolveErr: ErrCodexInteractionResolvedExternally, wantErr: ErrCodexInteractionResolvedExternally},
		{name: "turn became terminal", resolveErr: ErrCodexTurnTerminal, wantErr: ErrCodexTurnTerminal},
	} {
		t.Run(test.name, func(t *testing.T) {
			broker := newCodexInteractionBroker("thread-1", "turn-1", "approval\x00turn-1\x0063")
			responding := make(chan struct{})
			release := make(chan struct{})
			responderErr := errors.New("stale responder failure")
			done := make(chan error, 1)
			go func() {
				done <- broker.submit(context.Background(), func() error {
					close(responding)
					<-release
					return responderErr
				})
			}()
			select {
			case <-responding:
			case <-time.After(time.Second):
				t.Fatal("responder did not start")
			}

			broker.resolve(test.resolveErr)
			close(release)
			select {
			case err := <-done:
				if !errors.Is(err, test.wantErr) || errors.Is(err, responderErr) {
					t.Fatalf("submit error=%v, want authoritative resolution %v", err, test.wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("submit did not return after responder completed")
			}
		})
	}
}

func TestACPAgentRespondsToUnsupportedDynamicToolCall(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":60,"method":"item/tool/call","params":{"tool":"list_projects","arguments":{}}}`)

	var response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Result  struct {
			ContentItems []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"contentItems"`
			Success *bool `json:"success"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || response.ID != 60 {
		t.Fatalf("response identity=%+v", response)
	}
	if response.Error != nil {
		t.Fatalf("error=%+v, want dynamic tool failure result", response.Error)
	}
	if response.Result.Success == nil || *response.Result.Success {
		t.Fatalf("success=%v, want explicit false", response.Result.Success)
	}
	if len(response.Result.ContentItems) != 1 ||
		response.Result.ContentItems[0].Type != "inputText" ||
		!strings.Contains(response.Result.ContentItems[0].Text, "WeClaw") {
		t.Fatalf("contentItems=%+v", response.Result.ContentItems)
	}
}

func TestACPAgentDefersCodexAppDynamicToolCallForSharedDaemon(t *testing.T) {
	tests := []struct {
		name   string
		params string
	}{
		{
			name:   "namespace and tool",
			params: `{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","namespace":"codex_app","tool":"create_thread","arguments":{}}`,
		},
		{
			name:   "qualified tool name",
			params: `{"threadId":"thread-1","turnId":"turn-1","callId":"call-2","tool":"codex_app__create_thread","arguments":{}}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, output := newACPServerRequestTestAgent(t)
			a.codexHostMode = codexHostModeDaemon
			a.codexDesktopCoordination = true
			a.codexDesktopPresenceCall = func() (bool, bool) { return true, true }
			a.setCodexRuntimeMode(CodexRuntimeWeClaw)

			a.handleACPWireLine(`{"jsonrpc":"2.0","id":60,"method":"item/tool/call","params":` + test.params + `}`)
			if !a.dispatchCodexKnownNotification(rpcResponse{
				Method: "serverRequest/resolved",
				Params: json.RawMessage(`{"threadId":"thread-1","requestId":60}`),
			}, "") {
				t.Fatal("serverRequest/resolved notification was not consumed after deferred dynamic tool")
			}

			if got := output.Len(); got != 0 {
				t.Fatalf("shared daemon follower wrote %d bytes for Codex App dynamic tool: %s", got, output.String())
			}
		})
	}
}

func TestACPAgentDefersNativeChromeDynamicToolCallForSharedHost(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		namespace string
		tool      string
	}{
		{name: "shared host", mode: codexHostModeShared, namespace: "node_repl", tool: "js"},
		{name: "shared daemon", mode: codexHostModeDaemon, namespace: "node_repl", tool: "js"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, output := newACPServerRequestTestAgent(t)
			a.codexHostMode = test.mode
			a.codexDesktopCoordination = test.mode == codexHostModeDaemon
			a.codexDesktopPresenceCall = func() (bool, bool) { return true, true }
			a.setCodexRuntimeMode(CodexRuntimeWeClaw)

			a.handleACPWireLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":64,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-64","namespace":%q,"tool":%q,"arguments":{"code":"await browser.tabs.list()"}}}`, test.namespace, test.tool))
			if got := output.Len(); got != 0 {
				t.Fatalf("native Chrome dynamic tool was answered locally: %s", output.String())
			}
			if !a.dispatchCodexKnownNotification(rpcResponse{
				Method: "serverRequest/resolved",
				Params: json.RawMessage(`{"threadId":"thread-1","requestId":64}`),
			}, "") {
				t.Fatal("serverRequest/resolved notification was not consumed after deferred native Chrome tool")
			}
		})
	}
}

func TestACPAgentRejectsUnknownNodeReplDynamicTool(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	a.codexHostMode = codexHostModeShared
	a.codexDesktopPresenceCall = func() (bool, bool) { return true, true }
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":65,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-65","namespace":"node_repl","tool":"eval","arguments":{}}}`)

	var response struct {
		ID     int64 `json:"id"`
		Result struct {
			Success *bool `json:"success"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.ID != 65 || response.Result.Success == nil || *response.Result.Success {
		t.Fatalf("response=%+v, unknown node_repl tool must fail closed", response)
	}
}

func TestACPAgentRejectsNativeChromeDynamicToolWithoutAppFrontend(t *testing.T) {
	tests := []struct {
		name                string
		mode                string
		frontendPresent     bool
		desktopCoordination bool
	}{
		{name: "managed host", mode: codexHostModeManaged, frontendPresent: true, desktopCoordination: true},
		{name: "shared daemon without App", mode: codexHostModeDaemon, frontendPresent: false, desktopCoordination: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, output := newACPServerRequestTestAgent(t)
			a.codexHostMode = test.mode
			a.codexDesktopCoordination = test.desktopCoordination
			a.codexDesktopPresenceCall = func() (bool, bool) {
				return test.frontendPresent, test.frontendPresent
			}
			a.setCodexRuntimeMode(CodexRuntimeWeClaw)

			a.handleACPWireLine(`{"jsonrpc":"2.0","id":66,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-66","namespace":"node_repl","tool":"js","arguments":{}}}`)

			var response struct {
				ID     int64 `json:"id"`
				Result struct {
					ContentItems []struct {
						Text string `json:"text"`
					} `json:"contentItems"`
					Success *bool `json:"success"`
				} `json:"result"`
			}
			decodeACPServerResponse(t, output, &response)
			if response.ID != 66 || response.Result.Success == nil || *response.Result.Success {
				t.Fatalf("response=%+v, native Chrome tool must fail closed", response)
			}
			if len(response.Result.ContentItems) != 1 || !strings.Contains(response.Result.ContentItems[0].Text, "Codex App") {
				t.Fatalf("contentItems=%+v, want Codex App guidance", response.Result.ContentItems)
			}
		})
	}
}

func TestACPAgentRejectsCodexAppDynamicToolOnManagedHost(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	a.codexDesktopCoordination = true
	a.codexDesktopPresenceCall = func() (bool, bool) { return true, true }

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":63,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","namespace":"codex_app","tool":"create_thread","arguments":{}}}`)

	var response struct {
		ID     int64 `json:"id"`
		Result struct {
			Success *bool `json:"success"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.ID != 63 || response.Result.Success == nil || *response.Result.Success {
		t.Fatalf("response=%+v, managed Host must fail closed", response)
	}
}

func TestACPAgentRejectsCodexAppDynamicToolWithoutFrontend(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	a.codexHostMode = codexHostModeDaemon
	a.codexDesktopCoordination = true
	a.codexDesktopPresenceCall = func() (bool, bool) { return false, false }
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":61,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","namespace":"codex_app","tool":"create_thread","arguments":{}}}`)

	var response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Result  struct {
			ContentItems []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"contentItems"`
			Success *bool `json:"success"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || response.ID != 61 || response.Result.Success == nil {
		t.Fatalf("response=%+v, want an explicit dynamic tool failure", response)
	}
	if *response.Result.Success {
		t.Fatal("dynamic tool unexpectedly succeeded without a Codex App frontend")
	}
	if len(response.Result.ContentItems) != 1 ||
		!strings.Contains(response.Result.ContentItems[0].Text, "Codex App") ||
		!strings.Contains(response.Result.ContentItems[0].Text, "/cx new") {
		t.Fatalf("contentItems=%+v, want actionable Codex App and /cx new guidance", response.Result.ContentItems)
	}
}

func TestACPAgentRejectsMalformedCodexAppDynamicToolCall(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	a.codexHostMode = codexHostModeDaemon
	a.codexDesktopCoordination = true
	a.codexDesktopPresenceCall = func() (bool, bool) { return true, true }
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)

	// An empty tool name must fail closed even when an App process is present.
	a.handleACPWireLine(`{"jsonrpc":"2.0","id":62,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","namespace":"codex_app","tool":"","arguments":{}}}`)

	var response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Result  struct {
			Success *bool `json:"success"`
		} `json:"result"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || response.ID != 62 || response.Result.Success == nil || *response.Result.Success {
		t.Fatalf("response=%+v, want fail-closed result", response)
	}
}

func TestACPAgentRejectsUnknownServerRequest(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":61,"method":"future/request","params":{}}`)

	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int64           `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *rpcError       `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || response.ID != 61 {
		t.Fatalf("response identity=%+v", response)
	}
	if response.Error == nil || response.Error.Code != -32601 {
		t.Fatalf("error=%+v, want JSON-RPC method-not-found", response.Error)
	}
	if len(response.Result) != 0 {
		t.Fatalf("result=%s, want no result", response.Result)
	}
}

func TestACPAgentRejectsUnknownServerRequestWithStringID(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":"unknown-1","method":"unsupported/method","params":{}}`)

	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *rpcError       `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if response.JSONRPC != "2.0" || string(response.ID) != `"unknown-1"` {
		t.Fatalf("response identity=%+v", response)
	}
	if response.Error == nil || response.Error.Code != rpcMethodNotFound {
		t.Fatalf("error=%+v, want JSON-RPC method-not-found", response.Error)
	}
}

func TestACPAgentRoutesStringIDToolUserInputRequestAndPreservesID(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)
	turnCh := make(chan *codexTurnEvent, 1)
	observerID := a.registerTurnObserver("thread-1", turnCh)
	defer a.unregisterTurnObserver("thread-1", observerID, turnCh)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":"input-1","method":"item/tool/requestUserInput","params":{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","questions":[{"id":"mode","header":"执行方式","question":"请选择执行方式","options":[{"label":"快速"}]}]}}`)

	var event *codexTurnEvent
	select {
	case event = <-turnCh:
	case <-time.After(time.Second):
		t.Fatalf("string-id user input request was not routed; response=%s", output.String())
	}
	if event.UserInput == nil || event.UserInput.Request.RequestID != "input-1" {
		t.Fatalf("user input event=%#v, want RequestID input-1", event)
	}
	ctx := ContextWithUserInputHandler(context.Background(), func(context.Context, UserInputRequest) (UserInputAnswers, error) {
		return UserInputAnswers{"mode": {"快速"}}, nil
	})
	if err := a.handleCodexUserInputEvent(ctx, event); err != nil {
		t.Fatalf("handleCodexUserInputEvent() error=%v", err)
	}

	var response struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"input-1"` || response.Error != nil {
		t.Fatalf("response=%+v", response)
	}
	if got := response.Result.Answers["mode"].Answers; len(got) != 1 || got[0] != "快速" {
		t.Fatalf("answers=%#v", response.Result.Answers)
	}
}

func TestACPAgentStringIDToolUserInputInvalidParamsReturnsInvalidParams(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":"input-bad","method":"item/tool/requestUserInput","params":"not-an-object"}`)

	var response struct {
		ID    json.RawMessage `json:"id"`
		Error *rpcError       `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"input-bad"` {
		t.Fatalf("response id=%s, want raw JSON string %q", response.ID, "input-bad")
	}
	if response.Error == nil || response.Error.Code != rpcInvalidParams {
		t.Fatalf("error=%+v, want -32602 invalid params", response.Error)
	}
}

func TestACPAgentStringIDDynamicToolFailurePreservesID(t *testing.T) {
	a, output := newACPServerRequestTestAgent(t)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":"tool-1","method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","tool":"list_projects","arguments":{}}}`)

	var response struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Success *bool `json:"success"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	decodeACPServerResponse(t, output, &response)
	if string(response.ID) != `"tool-1"` || response.Error != nil {
		t.Fatalf("response=%+v", response)
	}
	if response.Result.Success == nil || *response.Result.Success {
		t.Fatalf("success=%v, want explicit false", response.Result.Success)
	}
}

func TestACPAgentStringIDResponseDoesNotMatchIntegerPending(t *testing.T) {
	a, _ := newACPServerRequestTestAgent(t)
	pendingCh := a.pending.register(7)

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":"7","result":{"source":"string"}}`)
	select {
	case response := <-pendingCh:
		t.Fatalf("string id unexpectedly matched integer pending request: %#v", response)
	default:
	}

	a.handleACPWireLine(`{"jsonrpc":"2.0","id":7,"result":{"source":"number"}}`)
	select {
	case response := <-pendingCh:
		id, ok := response.ID.Int64()
		if !ok || id != 7 {
			t.Fatalf("delivered response id=%+v, want integer 7", response.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("integer response did not match integer pending request")
	}
}

func newACPServerRequestTestAgent(t *testing.T) (*ACPAgent, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	a := NewACPAgent(ACPAgentConfig{
		Command:   "codex",
		Args:      []string{"app-server"},
		Cwd:       root,
		StateFile: filepath.Join(root, "state.json"),
	})
	output := &bytes.Buffer{}
	a.mu.Lock()
	a.stdin = acpServerRequestTestWriteCloser{Buffer: output}
	a.mu.Unlock()
	t.Cleanup(func() {
		a.mu.Lock()
		a.stdin = nil
		a.mu.Unlock()
	})
	return a, output
}

func decodeACPServerResponse(t *testing.T, output *bytes.Buffer, response interface{}) {
	t.Helper()
	data := bytes.TrimSpace(output.Bytes())
	if len(data) == 0 {
		t.Fatal("server request received no JSON-RPC response")
	}
	if err := json.Unmarshal(data, response); err != nil {
		t.Fatalf("response json: %v; raw=%s", err, data)
	}
}

type acpServerRequestTestWriteCloser struct {
	*bytes.Buffer
}

func (acpServerRequestTestWriteCloser) Close() error {
	return nil
}

type blockingServerReplyWriteCloser struct {
	writeEntered chan struct{}
	once         sync.Once
	closed       chan struct{}
	closeOnce    sync.Once
}

func (b *blockingServerReplyWriteCloser) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.writeEntered) })
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockingServerReplyWriteCloser) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func TestHandleCurrentACPWireLineDoesNotDeadlockStopOnBlockingServerReply(t *testing.T) {
	a, _ := newACPServerRequestTestAgent(t)
	blocker := &blockingServerReplyWriteCloser{
		writeEntered: make(chan struct{}),
		closed:       make(chan struct{}),
	}
	scanner := newACPScanner(strings.NewReader(""))
	a.mu.Lock()
	a.stdin = blocker
	a.scanner = scanner
	a.wireEpoch = 1
	a.started = true
	a.mu.Unlock()

	dispatchDone := make(chan bool, 1)
	go func() {
		dispatchDone <- a.handleCurrentACPWireLine(scanner, 1, `{"jsonrpc":"2.0","id":77,"method":"unknown/serverMethod","params":{}}`)
	}()

	select {
	case <-blocker.writeEntered:
	case <-time.After(time.Second):
		t.Fatal("outbound server-request reply did not enter Write")
	}

	stopDone := make(chan struct{})
	go func() {
		a.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		_ = blocker.Close()
		t.Fatal("Stop deadlocked on wireDispatchMu while server-request reply blocked on Write")
	}
	if ok := <-dispatchDone; !ok {
		t.Fatal("handleCurrentACPWireLine unexpectedly returned false")
	}
}
