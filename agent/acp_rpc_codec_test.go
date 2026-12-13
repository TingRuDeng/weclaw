package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMarshalRPCRequest(t *testing.T) {
	data, err := marshalRPCRequest(7, "session/prompt", map[string]string{"sessionId": "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	var request rpcRequest
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if request.JSONRPC != "2.0" || request.ID != 7 || request.Method != "session/prompt" {
		t.Fatalf("request=%+v", request)
	}
	if params, ok := request.Params.(map[string]interface{}); !ok || params["sessionId"] != "session-1" {
		t.Fatalf("params=%#v", request.Params)
	}
}

func TestMarshalRPCNotificationOmitsIDAndEmptyParams(t *testing.T) {
	data, err := marshalRPCNotification("session/cancel", nil)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, `"id"`) || strings.Contains(text, `"params"`) {
		t.Fatalf("notification=%s, want no id or empty params", text)
	}
}

func TestUnmarshalRPCMessageClassifiesResponseNotificationAndRequest(t *testing.T) {
	tests := []struct {
		name string
		line string
		kind rpcMessageKind
	}{
		{
			name: "response",
			line: `{"jsonrpc":"2.0","id":3,"result":{"ok":true}}`,
			kind: rpcMessageResponse,
		},
		{
			name: "string id response",
			line: `{"jsonrpc":"2.0","id":"7","result":{"ok":true}}`,
			kind: rpcMessageResponse,
		},
		{
			name: "null id response",
			line: `{"jsonrpc":"2.0","id":null,"result":{"ok":true}}`,
			kind: rpcMessageResponse,
		},
		{
			name: "notification",
			line: `{"jsonrpc":"2.0","method":"session/update","params":{"value":1}}`,
			kind: rpcMessageNotification,
		},
		{
			name: "approval server request",
			line: `{"jsonrpc":"2.0","id":4,"method":"session/request_permission","params":{}}`,
			kind: rpcMessageRequest,
		},
		{
			name: "string id approval server request",
			line: `{"jsonrpc":"2.0","id":"agy-permission-1","method":"session/request_permission","params":{}}`,
			kind: rpcMessageRequest,
		},
		{
			name: "dynamic tool server request",
			line: `{"jsonrpc":"2.0","id":5,"method":"item/tool/call","params":{"tool":"list_projects"}}`,
			kind: rpcMessageRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message, kind, err := unmarshalRPCMessage(test.line)
			if err != nil {
				t.Fatal(err)
			}
			if kind != test.kind {
				t.Fatalf("kind=%v, want %v; message=%+v", kind, test.kind, message)
			}
		})
	}
}

func TestRPCIDPreservesWireTypeAndExtractsValues(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantNull    bool
		wantInt     int64
		wantIntOK   bool
		wantDisplay string
		wantRaw     string
	}{
		{name: "string", raw: `"agy-permission-1"`, wantDisplay: "agy-permission-1", wantRaw: `"agy-permission-1"`},
		{name: "string number", raw: `"7"`, wantDisplay: "7", wantRaw: `"7"`},
		{name: "integer", raw: `7`, wantInt: 7, wantIntOK: true, wantDisplay: "7", wantRaw: "7"},
		{name: "negative integer", raw: `-12`, wantInt: -12, wantIntOK: true, wantDisplay: "-12", wantRaw: "-12"},
		{name: "null", raw: `null`, wantNull: true, wantRaw: "null"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var id rpcID
			if err := json.Unmarshal([]byte(test.raw), &id); err != nil {
				t.Fatal(err)
			}
			if !id.Present() {
				t.Fatal("id should be present")
			}
			if id.IsNull() != test.wantNull {
				t.Fatalf("IsNull()=%t, want %t", id.IsNull(), test.wantNull)
			}
			if got, ok := id.Int64(); ok != test.wantIntOK || got != test.wantInt {
				t.Fatalf("Int64()=(%d,%t), want (%d,%t)", got, ok, test.wantInt, test.wantIntOK)
			}
			if got := id.DisplayString(); got != test.wantDisplay {
				t.Fatalf("DisplayString()=%q, want %q", got, test.wantDisplay)
			}
			if got := string(id.Raw()); got != test.wantRaw {
				t.Fatalf("Raw()=%s, want %s", got, test.wantRaw)
			}
			data, err := json.Marshal(id)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(data); got != test.wantRaw {
				t.Fatalf("MarshalJSON()=%s, want %s", got, test.wantRaw)
			}
		})
	}
}

func TestRPCIDZeroValueMarshalsAsNullAndIsNotPresent(t *testing.T) {
	var id rpcID
	if id.Present() || id.IsNull() {
		t.Fatalf("zero id present=%t null=%t, want false/false", id.Present(), id.IsNull())
	}
	if raw := id.Raw(); len(raw) != 0 {
		t.Fatalf("zero id Raw()=%s, want empty", raw)
	}
	data, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "null" {
		t.Fatalf("zero id marshal=%s, want null", data)
	}
}

func TestRPCIDRejectsNonStringNumberOrNullValues(t *testing.T) {
	for _, raw := range []string{`{}`, `[]`, `true`, `false`} {
		t.Run(raw, func(t *testing.T) {
			var id rpcID
			if err := json.Unmarshal([]byte(raw), &id); err == nil {
				t.Fatalf("id %s unexpectedly accepted: %+v", raw, id)
			}
			if _, _, err := unmarshalRPCMessage(`{"jsonrpc":"2.0","id":` + raw + `,"method":"session/request_permission","params":{}}`); err == nil {
				t.Fatalf("message with id %s unexpectedly accepted", raw)
			}
		})
	}
}

func TestUnmarshalRPCMessageRejectsMalformedJSON(t *testing.T) {
	if _, _, err := unmarshalRPCMessage(`{"jsonrpc":`); err == nil {
		t.Fatal("malformed JSON should fail")
	}
}
