package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	piRPCTestHelperEnv    = "WECLAW_TEST_PI_RPC_HELPER"
	piRPCTestScenarioEnv  = "WECLAW_TEST_PI_RPC_SCENARIO"
	piRPCTestSessionEnv   = "WECLAW_TEST_PI_RPC_SESSION_FILE"
	piRPCTestWorkspaceEnv = "WECLAW_TEST_PI_RPC_WORKSPACE"
	piRPCTestLogEnv       = "WECLAW_TEST_PI_RPC_LOG"
	piRPCTestFailModelEnv = "WECLAW_TEST_PI_RPC_FAIL_MODEL"
	piRPCTestLevelsEnv    = "WECLAW_TEST_PI_RPC_LEVELS"
)

type piRPCHelperCommand struct {
	ID                 string            `json:"id"`
	Type               string            `json:"type"`
	Message            string            `json:"message"`
	SessionPath        string            `json:"sessionPath"`
	Name               string            `json:"name"`
	Provider           string            `json:"provider"`
	ModelID            string            `json:"modelId"`
	Level              string            `json:"level"`
	CustomInstructions string            `json:"customInstructions"`
	Images             []json.RawMessage `json:"images"`
}

// TestPiRPCHelperProcess 是 Go 测试二进制内的 fake Pi 子进程入口。
// 测试通过 -test.run 精确启动本测试，并在场景完成后直接 os.Exit。
func TestPiRPCHelperProcess(t *testing.T) {
	if os.Getenv(piRPCTestHelperEnv) != "1" {
		return
	}
	runPiRPCHelper()
}

func runPiRPCHelper() {
	scenario := os.Getenv(piRPCTestScenarioEnv)
	if scenario == "strict-frames" {
		emitPiRPCHelperRaw(map[string]any{
			"type": "message_end",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]string{{"type": "text", "text": "first\u2028second\u2029third"}},
			},
		})
		emitPiRPCHelperRaw(map[string]any{"type": "agent_settled", "aborted": false})
		waitPiRPCHelperEOF()
		os.Exit(0)
	}
	if scenario == "parse" {
		emitPiRPCHelperRaw(map[string]any{
			"type": "response", "command": "parse", "success": false, "error": "bad frame",
		})
	}
	if scenario == "eof-hang" || scenario == "pollute-hang" || scenario == "eof-during-run" {
		handlePiRPCTerminalScenario(scenario)
		os.Exit(0)
	}
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	held := false
	waitingSteer := false
	activeSession := os.Getenv(piRPCTestSessionEnv)
	rotateCount := 0
	for {
		line, err := readPiRPCJSONLine(reader)
		if len(line) > 0 {
			var command piRPCHelperCommand
			if json.Unmarshal(line, &command) != nil {
				continue
			}
			helperLog(command.Type)
			switch command.Type {
			case "new_session":
				if scenario == "rotate" {
					rotateCount++
					base := strings.TrimSuffix(os.Getenv(piRPCTestSessionEnv), ".jsonl")
					activeSession = fmt.Sprintf("%s-new%d.jsonl", base, rotateCount)
				}
				createPiRPCHelperSessionFileAt(activeSession)
				held = false
				respondPiRPCHelper(command.ID, "new_session", map[string]any{"cancelled": false})
			case "switch_session":
				activeSession = command.SessionPath
				respondPiRPCHelper(command.ID, "switch_session", map[string]any{"cancelled": false})
			case "get_state":
				if scenario == "broker" {
					if !brokerReorder(command) {
						continue
					}
					continue
				}
				respondPiRPCHelper(command.ID, "get_state", piRPCHelperStateWithSession(activeSession))
			case "set_model":
				if os.Getenv(piRPCTestFailModelEnv) == "1" {
					respondPiRPCHelperError(command.ID, "set_model", "defaults must not override resumed session")
					continue
				}
				respondPiRPCHelper(command.ID, "set_model", map[string]any{
					"provider": command.Provider, "id": command.ModelID, "name": command.ModelID, "reasoning": true,
				})
			case "get_available_models":
				helperLog("models")
				respondPiRPCHelper(command.ID, "get_available_models", map[string]any{
					"models": []map[string]any{
						{"provider": "test", "id": "model-a", "name": "Model A", "reasoning": true},
						{"provider": "test", "id": "model-b", "name": "Model B", "reasoning": false},
					},
				})
			case "get_available_thinking_levels":
				respondPiRPCHelper(command.ID, "get_available_thinking_levels", map[string]any{
					"levels": piRPCHelperLevels(),
				})
			case "set_thinking_level":
				respondPiRPCHelper(command.ID, "set_thinking_level", nil)
			case "set_session_name":
				respondPiRPCHelper(command.ID, "set_session_name", nil)
			case "compact":
				respondPiRPCHelper(command.ID, "compact", map[string]any{"summary": "compacted summary"})
			case "clear_queue":
				if scenario == "clear-fail" {
					respondPiRPCHelperError(command.ID, "clear_queue", "clear failed")
					continue
				}
				respondPiRPCHelper(command.ID, "clear_queue", map[string]any{"steering": []string{}, "followUp": []string{}})
			case "abort":
				respondPiRPCHelper(command.ID, "abort", nil)
				if held {
					emitPiRPCHelperRaw(map[string]any{"type": "agent_settled", "aborted": true})
					held = false
				}
			case "steer":
				respondPiRPCHelper(command.ID, "steer", map[string]any{"disposition": "queued"})
				if waitingSteer {
					waitingSteer = false
					emitPiRPCHelperFinal("steered answer")
				}
			case "prompt":
				switch scenario {
				case "handled":
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "handled"})
				case "hold", "stop", "clear-fail":
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					emitPiRPCHelperRaw(map[string]any{"type": "agent_start"})
					held = true
				case "steer":
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					emitPiRPCHelperRaw(map[string]any{"type": "agent_start"})
					waitingSteer = true
				case "retry":
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					emitPiRPCHelperPartial("first attempt")
					emitPiRPCHelperRaw(map[string]any{"type": "agent_end", "messages": []any{}, "willRetry": true})
					emitPiRPCHelperRaw(map[string]any{
						"type": "auto_retry_start", "attempt": 1, "maxAttempts": 3, "delayMs": 1, "errorMessage": "overloaded",
					})
					emitPiRPCHelperRaw(map[string]any{
						"type": "auto_retry_end", "success": true, "attempt": 2,
					})
					emitPiRPCHelperFinal("final answer")
				case "ui", "ui-cancel":
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					runPiRPCHelperUI(scenario == "ui-cancel")
					emitPiRPCHelperFinal("ui complete")
				case "images":
					if !validatePiRPCHelperImages(command.Images) {
						respondPiRPCHelperError(command.ID, "prompt", "images invalid")
						continue
					}
					helperLog("images-ok")
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					emitPiRPCHelperFinal("image accepted")
				default:
					respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
					emitPiRPCHelperFinal("hello world")
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				helperLog("eof")
				os.Exit(0)
			}
			os.Exit(0)
		}
	}
}

var (
	brokerMu       sync.Mutex
	brokerHeld     []piRPCHelperCommand
	brokerReleased bool
)

// brokerReorder 缓存前两条 get_state，等第二条到达后按相反顺序各响应一次。
func brokerReorder(command piRPCHelperCommand) bool {
	brokerMu.Lock()
	defer brokerMu.Unlock()
	if brokerReleased {
		return true
	}
	brokerHeld = append(brokerHeld, command)
	if len(brokerHeld) < 2 {
		return false
	}
	brokerReleased = true
	respondPiRPCHelper(brokerHeld[1].ID, "get_state", piRPCHelperState())
	respondPiRPCHelper(brokerHeld[0].ID, "get_state", piRPCHelperState())
	return true
}

// handlePiRPCTerminalScenario 模拟 stdout 提前结束或污染后进程继续存活，
// 让客户端必须自行收敛 pending 命令并清理残留进程。
func handlePiRPCTerminalScenario(scenario string) {
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	line, err := readPiRPCJSONLine(reader)
	if err != nil {
		return
	}
	var command piRPCHelperCommand
	if json.Unmarshal(line, &command) != nil {
		return
	}
	if scenario == "eof-during-run" {
		respondPiRPCHelper(command.ID, "prompt", map[string]any{"disposition": "started"})
		emitPiRPCHelperRaw(map[string]any{"type": "agent_start"})
	}
	if scenario == "pollute-hang" {
		_, _ = os.Stdout.WriteString("this is not json\n")
	} else {
		_ = os.Stdout.Close()
	}
	// 阻塞等待客户端清理残留进程；stdout 已关闭时不能再依赖协议事件。
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func waitPiRPCHelperEOF() {
	_, _ = io.Copy(io.Discard, os.Stdin)
	helperLog("eof")
}

func piRPCHelperState() map[string]any {
	return piRPCHelperStateWithSession(os.Getenv(piRPCTestSessionEnv))
}

func piRPCHelperStateWithSession(sessionFile string) map[string]any {
	return map[string]any{
		"model": map[string]any{
			"provider": "test", "id": "model-a", "name": "Model A", "reasoning": true,
		},
		"thinkingLevel": "medium", "isStreaming": false, "isCompacting": false,
		"sessionFile": sessionFile, "sessionId": "session-test",
		"messageCount": 1, "pendingMessageCount": 0,
	}
}

func piRPCHelperLevels() []string {
	raw := strings.TrimSpace(os.Getenv(piRPCTestLevelsEnv))
	if raw == "" {
		return []string{"off", "low", "medium", "high"}
	}
	return strings.Split(raw, ",")
}

func createPiRPCHelperSessionFile() {
	createPiRPCHelperSessionFileAt(os.Getenv(piRPCTestSessionEnv))
}

func createPiRPCHelperSessionFileAt(path string) {
	workspace := os.Getenv(piRPCTestWorkspaceEnv)
	if path == "" || workspace == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	header := map[string]any{
		"type": "session", "version": 3, "id": "session-test",
		"timestamp": "2024-12-03T14:00:00.000Z", "cwd": workspace,
	}
	payload, _ := json.Marshal(header)
	_ = os.WriteFile(path, append(payload, '\n'), 0o644)
}

func respondPiRPCHelper(id, command string, data any) {
	record := map[string]any{
		"id": id, "type": "response", "command": command, "success": true,
	}
	if data != nil {
		record["data"] = data
	}
	emitPiRPCHelperRaw(record)
}

func respondPiRPCHelperError(id, command, message string) {
	emitPiRPCHelperRaw(map[string]any{
		"id": id, "type": "response", "command": command, "success": false, "error": message,
	})
}

func emitPiRPCHelperRaw(record map[string]any) {
	payload, _ := json.Marshal(record)
	_, _ = os.Stdout.Write(append(payload, '\n'))
}

func emitPiRPCHelperPartial(text string) {
	emitPiRPCHelperRaw(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant", "content": []any{}}})
	emitPiRPCHelperRaw(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "text_start", "contentIndex": 0,
		},
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type": "text_end", "contentIndex": 0, "content": text,
		},
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "assistant", "content": []map[string]string{{"type": "text", "text": text}},
		},
	})
	emitPiRPCHelperRaw(map[string]any{"type": "turn_end", "message": map[string]any{"role": "assistant"}, "toolResults": []any{}})
}

func emitPiRPCHelperFinal(text string) {
	emitPiRPCHelperPartial(text)
	emitPiRPCHelperRaw(map[string]any{"type": "agent_end", "messages": []any{}, "willRetry": false})
	emitPiRPCHelperRaw(map[string]any{"type": "agent_settled", "aborted": false})
}

func runPiRPCHelperUI(cancel bool) {
	steps := []struct {
		id      string
		request map[string]any
	}{
		{"ui-confirm", map[string]any{"type": "extension_ui_request", "id": "ui-confirm", "method": "confirm", "title": "Allow?", "message": "run command"}},
		{"ui-select", map[string]any{"type": "extension_ui_request", "id": "ui-select", "method": "select", "title": "Pick", "options": []string{"A", "B"}}},
		{"ui-input", map[string]any{"type": "extension_ui_request", "id": "ui-input", "method": "input", "title": "Input", "placeholder": "type"}},
		{"ui-editor", map[string]any{"type": "extension_ui_request", "id": "ui-editor", "method": "editor", "title": "Edit", "prefill": "prefill"}},
	}
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	for _, step := range steps {
		emitPiRPCHelperRaw(step.request)
		response, ok := readPiRPCHelperUIResponse(reader, step.id)
		if !ok {
			return
		}
		switch step.id {
		case "ui-confirm":
			if cancel {
				helperLog("ui-confirm-cancelled")
			} else if response.Confirmed {
				helperLog("ui-confirm-allow")
			} else {
				helperLog("ui-confirm-denied")
			}
		case "ui-select":
			if cancel {
				helperLog("ui-select-cancelled")
			} else if response.Value == "B" {
				helperLog("ui-select-b")
			}
		case "ui-input":
			if cancel {
				helperLog("ui-input-cancelled")
			} else if response.Value == "free text" {
				helperLog("ui-input-text")
			}
		case "ui-editor":
			if cancel {
				helperLog("ui-editor-cancelled")
			} else if response.Value == "line1\nline2" {
				helperLog("ui-editor-text")
			}
		}
	}
	emitPiRPCHelperRaw(map[string]any{
		"type": "extension_ui_request", "id": "ui-notify", "method": "notify",
		"message": "notice text", "notifyType": "info",
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "extension_ui_request", "id": "ui-status", "method": "setStatus",
		"statusKey": "ext", "statusText": "status text",
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "extension_ui_request", "id": "ui-widget", "method": "setWidget", "widgetLines": []string{"ignored"},
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "extension_ui_request", "id": "ui-title", "method": "setTitle", "title": "ignored",
	})
	emitPiRPCHelperRaw(map[string]any{
		"type": "extension_ui_request", "id": "ui-text", "method": "set_editor_text", "text": "ignored",
	})
}

// readPiRPCHelperUIResponse 等待目标 UI 响应；期间穿插的 get_state 立即响应，
// 避免客户端在等待 dialog 时又被状态查询阻塞。
func readPiRPCHelperUIResponse(reader *bufio.Reader, wantID string) (struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Cancelled bool   `json:"cancelled"`
	Confirmed bool   `json:"confirmed"`
	Value     string `json:"value"`
}, bool) {
	type response struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		Cancelled bool   `json:"cancelled"`
		Confirmed bool   `json:"confirmed"`
		Value     string `json:"value"`
	}
	for {
		line, err := readPiRPCJSONLine(reader)
		if err != nil {
			return response{}, false
		}
		var command piRPCHelperCommand
		if json.Unmarshal(line, &command) == nil && command.Type == "get_state" {
			respondPiRPCHelper(command.ID, "get_state", piRPCHelperState())
			continue
		}
		var parsed response
		if json.Unmarshal(line, &parsed) != nil || parsed.Type != "extension_ui_response" || parsed.ID != wantID {
			helperLog("ui-invalid")
			continue
		}
		return parsed, true
	}
}

func validatePiRPCHelperImages(images []json.RawMessage) bool {
	if len(images) != 1 {
		return false
	}
	var image struct {
		Type     string `json:"type"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	}
	if json.Unmarshal(images[0], &image) != nil {
		return false
	}
	return image.Type == "image" && image.MimeType == "image/png" && base64DecodeLen(image.Data) > 8
}

func base64DecodeLen(value string) int {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return 0
	}
	return len(decoded)
}

func helperLog(entry string) {
	path := strings.TrimSpace(os.Getenv(piRPCTestLogEnv))
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(file, entry)
	_ = file.Close()
}

func readHelperLog(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}
