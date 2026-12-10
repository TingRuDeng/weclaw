package agent

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
)

func TestHandleCodexErrorIgnoresEmptyPayload(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex"})
	turnCh := make(chan *codexTurnEvent, 1)
	a.turnCh["thread-1"] = turnCh

	a.handleCodexError(json.RawMessage(`{}`))

	select {
	case evt := <-turnCh:
		t.Fatalf("空 error 不应终止 turn，实际收到 %#v", evt)
	default:
	}
}

func TestHandleCodexErrorDoesNotUseStaleGenericStderr(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex"})
	a.stderr = &acpStderrWriter{prefix: "[test]"}
	_, _ = a.stderr.Write([]byte("2026-07-10T08:23:31Z ERROR Failed to run pre-sampling compact"))
	turnCh := make(chan *codexTurnEvent, 1)
	a.turnCh["thread-1"] = turnCh

	a.handleCodexError(json.RawMessage(`{}`))

	select {
	case evt := <-turnCh:
		t.Fatalf("普通陈旧 stderr 不应终止 turn，实际收到 %#v", evt)
	default:
	}
}

func TestHandleCodexErrorIgnoresReconnectObject(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex"})
	a.stderr = &acpStderrWriter{prefix: "[test]"}
	_, _ = a.stderr.Write([]byte("2026-07-10T08:23:31Z ERROR Failed to run pre-sampling compact"))
	turnCh := make(chan *codexTurnEvent, 1)
	a.turnCh["thread-1"] = turnCh
	payload := `{"error":{"message":"Reconnecting... 3/5","codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":null}},"additionalDetails":"stream disconnected before completion: websocket closed by server"}}`

	a.handleCodexError(json.RawMessage(payload))

	select {
	case evt := <-turnCh:
		t.Fatalf("重连 error 不应终止 turn，实际收到 %#v", evt)
	default:
	}
}

func TestReadLoopConsumesCodexWarningWithoutUserProgress(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex"})
	turnCh := make(chan *codexTurnEvent, 2)
	a.turnCh["thread-1"] = turnCh
	raw := `{"method":"warning","params":{"threadId":"thread-1","message":"Falling back from WebSockets to HTTPS transport. stream disconnected before completion"}}`
	scanner := bufio.NewScanner(strings.NewReader(raw + "\n"))
	a.scanner = scanner

	a.readLoop(scanner, nil, nil, 0)

	event := <-turnCh
	if event.Kind != "interrupted" || event.Text != "ACP runtime exited" {
		t.Fatalf("event=%#v, want only runtime terminal", event)
	}
	select {
	case extra := <-turnCh:
		t.Fatalf("warning leaked into user progress: %#v", extra)
	default:
	}
}

func TestFormatCodexTurnErrorIncludesAdditionalDetails(t *testing.T) {
	raw := json.RawMessage(`{"message":"request failed","codexErrorInfo":"TransportError","additionalDetails":"request id: req-123"}`)

	got := formatCodexTurnError(raw)

	if !containsAll(got, "request failed", "TransportError", "req-123") {
		t.Fatalf("formatCodexTurnError=%q，期望保留 additionalDetails", got)
	}
}

func TestHandleCodexWarningDoesNotEmitUserProgress(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex"})
	turnCh := make(chan *codexTurnEvent, 1)
	a.notifyMu.Lock()
	a.turnCh["thread-1"] = turnCh
	a.notifyMu.Unlock()

	a.handleCodexWarning(json.RawMessage(`{"threadId":"thread-1","message":"Authorization: Bearer private-token"}`))

	select {
	case event := <-turnCh:
		t.Fatalf("warning leaked into user progress: %#v", event)
	default:
	}
}
