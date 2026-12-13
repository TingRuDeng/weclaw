package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// rpcID 保留 JSON-RPC id 的线上表示。WeClaw 发出的请求仍使用整型 id，但
// 对端可以在服务端请求中使用字符串 id，并期望响应保持完全相同的类型。
type rpcID struct {
	present bool
	raw     json.RawMessage
}

func (id rpcID) Present() bool {
	return id.present
}

func (id rpcID) IsNull() bool {
	return id.present && bytes.Equal(bytes.TrimSpace(id.raw), []byte("null"))
}

func (id rpcID) Raw() json.RawMessage {
	raw := bytes.TrimSpace(id.raw)
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func (id rpcID) Int64() (int64, bool) {
	if !id.present || id.IsNull() {
		return 0, false
	}
	var value int64
	if err := json.Unmarshal(id.raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func (id rpcID) DisplayString() string {
	return id.displayString()
}

func (id rpcID) displayString() string {
	if !id.present || id.IsNull() {
		return ""
	}
	raw := bytes.TrimSpace(id.raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return ""
		}
		return value
	}
	return string(raw)
}

func rpcIDDisplayString(raw json.RawMessage) string {
	var id rpcID
	if err := json.Unmarshal(raw, &id); err != nil {
		return ""
	}
	return id.displayString()
}

func (id rpcID) MarshalJSON() ([]byte, error) {
	raw := bytes.TrimSpace(id.raw)
	if !id.present || len(raw) == 0 {
		return []byte("null"), nil
	}
	return append([]byte(nil), raw...), nil
}

func (id *rpcID) UnmarshalJSON(data []byte) error {
	if id == nil {
		return fmt.Errorf("JSON-RPC id receiver is nil")
	}
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 {
		return fmt.Errorf("JSON-RPC id is empty")
	}
	switch raw[0] {
	case '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("invalid JSON-RPC string id: %w", err)
		}
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var value json.Number
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("invalid JSON-RPC numeric id: %w", err)
		}
	case 'n':
		if !bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("JSON-RPC id must be a string, number, or null")
		}
	default:
		return fmt.Errorf("JSON-RPC id must be a string, number, or null")
	}
	id.present = true
	id.raw = append(json.RawMessage(nil), raw...)
	return nil
}

type rpcRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int64       `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC  string          `json:"jsonrpc"`
	ID       rpcID           `json:"id"`
	Method   string          `json:"method,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *rpcError       `json:"error,omitempty"`
	Params   json.RawMessage `json:"params,omitempty"`
	Sequence uint64          `json:"-"`
	Cause    error           `json:"-"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type rpcMessageKind uint8

const (
	rpcMessageNotification rpcMessageKind = iota
	rpcMessageResponse
	rpcMessageRequest
)

func marshalRPCRequest(id int64, method string, params interface{}) ([]byte, error) {
	return json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
}

func marshalRPCNotification(method string, params interface{}) ([]byte, error) {
	return json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func unmarshalRPCMessage(line string) (rpcResponse, rpcMessageKind, error) {
	var message rpcResponse
	if err := json.Unmarshal([]byte(line), &message); err != nil {
		return rpcResponse{}, rpcMessageNotification, err
	}
	if message.ID.Present() {
		if message.Method != "" {
			return message, rpcMessageRequest, nil
		}
		return message, rpcMessageResponse, nil
	}
	return message, rpcMessageNotification, nil
}
