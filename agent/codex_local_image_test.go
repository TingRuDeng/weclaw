package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func localImageTestInput(t *testing.T) (string, ImageInput) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.png")
	data := append([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, []byte("image-body")...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write image fixture: %v", err)
	}
	sum := sha256.Sum256(data)
	return path, ImageInput{
		Path: path, Name: "input.png", MIMEType: "image/png",
		SizeBytes: int64(len(data)), Digest: "sha256:" + hex.EncodeToString(sum[:]),
	}
}

func assertLocalImageInput(t *testing.T, inputs []codexUserInput, text string, imagePath string) {
	t.Helper()
	if len(inputs) != 2 {
		t.Fatalf("codex inputs=%#v, want text and localImage", inputs)
	}
	if inputs[0].Type != "text" || inputs[0].Text != text {
		t.Fatalf("first input=%#v, want text %q", inputs[0], text)
	}
	if inputs[1].Type != "localImage" || inputs[1].Path != imagePath {
		t.Fatalf("second input=%#v, want localImage %q", inputs[1], imagePath)
	}
}

func TestCodexTurnStartSendsLocalImageInputs(t *testing.T) {
	imagePath, image := localImageTestInput(t)
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var captured []codexUserInput
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"idle","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-old","status":"completed","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/start":
			captured = params.(codexTurnStartParams).Input
			a.notifyMu.Lock()
			turnCh := a.turnCh["thread-1"]
			a.notifyMu.Unlock()
			if turnCh == nil {
				return nil, fmt.Errorf("missing turn channel for thread-1")
			}
			turnCh <- &codexTurnEvent{TurnID: "turn-new", ItemID: "answer", Delta: "完成"}
			turnCh <- &codexTurnEvent{Kind: "completed", TurnID: "turn-new"}
			return json.RawMessage(`{"turn":{"id":"turn-new"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "看图", Images: []ImageInput{image},
	})
	if err != nil || reply != "完成" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	assertLocalImageInput(t, captured, "看图", imagePath)
}

func TestCodexTurnSteerSendsLocalImageInputs(t *testing.T) {
	imagePath, image := localImageTestInput(t)
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	var captured []codexUserInput
	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			return json.RawMessage(`{"thread":{"id":"thread-1","status":{"type":"active","activeFlags":[]}}}`), nil
		case "thread/turns/list":
			return json.RawMessage(`{"data":[{"id":"turn-live","status":"inProgress","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[],"nextCursor":null}`), nil
		case "turn/steer":
			p := params.(map[string]interface{})
			captured = p["input"].([]codexUserInput)
			dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-live", "补充完成")
			return json.RawMessage(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "看图", Images: []ImageInput{image},
	})
	if err != nil || reply != "补充完成" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	assertLocalImageInput(t, captured, "看图", imagePath)
}

func TestCodexDesktopStartTurnSendsLocalImageInputs(t *testing.T) {
	imagePath, image := localImageTestInput(t)
	a, caller := desktopRuntimeTestAgent(t)
	claimDesktopRemoteControl(t, a)
	caller.onCall = func(method string) {
		if method != "thread-follower-start-turn" {
			return
		}
		a.dispatchToTurnCh("thread-1", &codexTurnEvent{TurnID: "turn-1", ItemID: "item-1", Delta: "完成"})
		a.dispatchToTurnCh("thread-1", &codexTurnEvent{Kind: "completed", TurnID: "turn-1"})
	}
	caller.result = json.RawMessage(`{"turn":{"id":"turn-1"}}`)

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: desktopRuntimeRequest(), Message: "看图", Images: []ImageInput{image},
	})
	if err != nil || reply != "完成" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	if len(caller.calls) != 1 || caller.calls[0].method != "thread-follower-start-turn" {
		t.Fatalf("calls=%#v", caller.calls)
	}
	payload := caller.calls[0].params.(codexDesktopStartTurnPayload)
	assertLocalImageInput(t, payload.TurnStartParams.Input, "看图", imagePath)
}

func TestCodexDesktopSteerTurnSendsLocalImageInputs(t *testing.T) {
	imagePath, image := localImageTestInput(t)
	caller := &codexDesktopActionCaller{result: json.RawMessage(`{}`)}
	actions := newCodexDesktopActions(caller, func() string { return "sender" })

	err := actions.steerTurn(context.Background(), codexDesktopSteerTurnSpec{
		ConversationID: "thread-1", ExpectedTurnID: "turn-1",
		Input: buildCodexUserInputs("看图", []ImageInput{image}),
	})
	if err != nil {
		t.Fatalf("steerTurn() error = %v", err)
	}
	if len(caller.calls) != 1 || caller.calls[0].method != "thread-follower-steer-turn" {
		t.Fatalf("calls=%#v", caller.calls)
	}
	payload := caller.calls[0].params.(codexDesktopSteerTurnPayload)
	assertLocalImageInput(t, payload.Input, "看图", imagePath)
}

func TestCodexInputMessageDigestKeepsTextOnlyAlgorithm(t *testing.T) {
	want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("第一行\n第二行")))
	if got := codexInputMessageDigest("  第一行\r\n第二行  "); got != want {
		t.Fatalf("text-only digest=%q, want %q", got, want)
	}
	if got := codexTurnInputDigest("  第一行\r\n第二行  ", nil); got != want {
		t.Fatalf("no-image structured digest=%q, want backward-compatible %q", got, want)
	}
}

func TestCodexImageInputDigestIncludesOrderedMetadata(t *testing.T) {
	path, image := localImageTestInput(t)
	first := codexTurnInputDigest("看图", []ImageInput{image})
	second := codexTurnInputDigest("看图", []ImageInput{{
		Path: path, Name: image.Name, MIMEType: image.MIMEType,
		SizeBytes: image.SizeBytes, Digest: image.Digest,
	}})
	if first != second {
		t.Fatalf("stable digest mismatch: %q != %q", first, second)
	}
	changed := codexTurnInputDigest("看图", []ImageInput{{
		Path: path, Name: image.Name, MIMEType: "image/gif",
		SizeBytes: image.SizeBytes, Digest: image.Digest,
	}})
	if changed == first {
		t.Fatal("MIME metadata must participate in the digest")
	}
	content, err := json.Marshal([]map[string]string{
		{"type": "text", "text": "看图"},
		{"type": "localImage", "path": path},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := codexThreadItem{Type: "userMessage", Content: content}
	digests, ok := codexThreadItemInputDigests(item)
	if !ok {
		t.Fatal("snapshot item should be verifiable")
	}
	matched := false
	for _, digest := range digests {
		if digest == first {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("snapshot digests=%#v, want %q", digests, first)
	}
}

func TestCodexUnknownImageStartStaysUnconfirmedWithoutLocalImageEvidence(t *testing.T) {
	_, image := localImageTestInput(t)
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	startCalls := 0
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			status := "idle"
			if startCalls > 0 {
				status = "active"
			}
			return json.RawMessage(fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":%q,"activeFlags":[]}}}`, status)), nil
		case "thread/turns/list":
			if startCalls > 0 {
				return json.RawMessage(`{"data":[{"id":"turn-new","status":"inProgress","items":[]}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[{"id":"turn-old","status":"completed","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(`{"data":[{"turnId":"turn-new","item":{"id":"user-new","type":"userMessage","text":"看图"}}],"nextCursor":null}`), nil
		case "turn/start":
			startCalls++
			return nil, ErrCodexInputDeliveryUnknown
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}

	_, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "看图", Images: []ImageInput{image},
	})
	if err == nil || !errors.Is(err, ErrCodexInputDeliveryUnconfirmed) || startCalls != 1 {
		t.Fatalf("error=%v startCalls=%d, want fail-closed unconfirmed and exactly one write", err, startCalls)
	}
}

func TestCodexUnknownImageStartConfirmsSnapshotLocalImage(t *testing.T) {
	path, image := localImageTestInput(t)
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		StateFile: filepath.Join(t.TempDir(), "state.json"),
	})
	request := remoteCodexRuntimeRequest("thread-1", "route-1", 1)
	a.threads[request.Ref.ConversationID] = request.Ref.ThreadID
	startCalls := 0
	var content []byte
	content, err := json.Marshal([]map[string]string{
		{"type": "text", "text": "看图"},
		{"type": "localImage", "path": path},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/read":
			status := "idle"
			if startCalls > 0 {
				status = "active"
			}
			return json.RawMessage(fmt.Sprintf(`{"thread":{"id":"thread-1","status":{"type":%q,"activeFlags":[]}}}`, status)), nil
		case "thread/turns/list":
			if startCalls > 0 {
				return json.RawMessage(`{"data":[{"id":"turn-new","status":"inProgress","items":[]}],"nextCursor":null}`), nil
			}
			return json.RawMessage(`{"data":[{"id":"turn-old","status":"completed","items":[]}],"nextCursor":null}`), nil
		case "thread/items/list":
			return json.RawMessage(fmt.Sprintf(
				`{"data":[{"turnId":"turn-new","item":{"id":"user-new","type":"userMessage","content":%s}}],"nextCursor":null}`, content,
			)), nil
		case "turn/start":
			startCalls++
			return nil, ErrCodexInputDeliveryUnknown
		default:
			return nil, fmt.Errorf("unexpected rpc method %s", method)
		}
	}
	dispatchCodexRuntimeTestCompletion(a, "thread-1", "turn-new", "已确认并完成")

	reply, err := a.RunCodexTurn(context.Background(), CodexTurnRequest{
		Runtime: request, Message: "看图", Images: []ImageInput{image},
	})
	if err != nil || reply != "已确认并完成" || startCalls != 1 {
		t.Fatalf("reply=%q startCalls=%d err=%v", reply, startCalls, err)
	}
}
