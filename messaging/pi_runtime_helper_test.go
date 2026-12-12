package messaging

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	piRuntimeHelperEnv       = "WECLAW_TEST_PI_RUNTIME_HELPER"
	piRuntimeScenarioEnv     = "WECLAW_TEST_PI_RUNTIME_SCENARIO"
	piRuntimeSessionEnv      = "WECLAW_TEST_PI_RUNTIME_SESSION"
	piRuntimeWorkspaceEnv    = "WECLAW_TEST_PI_RUNTIME_WORKSPACE"
	piRuntimeMarkerEnv       = "WECLAW_TEST_PI_RUNTIME_MARKER"
	piRuntimeLogEnv          = "WECLAW_TEST_PI_RUNTIME_LOG"
	piRuntimeResumeTargetEnv = "WECLAW_TEST_PI_RUNTIME_RESUME_TARGET"
)

// TestPiRuntimeHelperProcess 是 messaging 包内 fake Pi 子进程入口。
func TestPiRuntimeHelperProcess(t *testing.T) {
	if os.Getenv(piRuntimeHelperEnv) != "1" {
		return
	}
	runPiRuntimeHelper()
}

type piRuntimeHelperCommand struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	SessionPath string `json:"sessionPath"`
}

func runPiRuntimeHelper() {
	piRuntimeHelperLog("start")
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	scenario := os.Getenv(piRuntimeScenarioEnv)
	activeSession := os.Getenv(piRuntimeSessionEnv)
	held := false
	for {
		line, err := piRuntimeReadLine(reader)
		if len(line) > 0 {
			var command piRuntimeHelperCommand
			if json.Unmarshal(line, &command) == nil {
				piRuntimeHelperLog(command.Type)
				switch command.Type {
				case "new_session":
					piRuntimeWriteSessionFile(activeSession)
					piRuntimeRespond(command.ID, "new_session", map[string]any{"cancelled": false})
				case "switch_session":
					activeSession = command.SessionPath
					piRuntimeWriteSessionFile(activeSession)
					piRuntimeRespond(command.ID, "switch_session", map[string]any{"cancelled": false})
				case "get_state":
					piRuntimeRespond(command.ID, "get_state", map[string]any{
						"model":         map[string]any{"provider": "test", "id": "model-a", "name": "Model A", "reasoning": true},
						"thinkingLevel": "medium", "isStreaming": false, "isCompacting": false,
						"sessionFile": activeSession, "sessionId": "runtime-session",
						"messageCount": 1, "pendingMessageCount": 0,
					})
				case "get_available_thinking_levels":
					piRuntimeRespond(command.ID, "get_available_thinking_levels", map[string]any{"levels": []string{"off", "low", "medium", "high"}})
				case "set_thinking_level", "set_model", "set_session_name":
					piRuntimeRespond(command.ID, command.Type, nil)
				case "clear_queue":
					piRuntimeRespond(command.ID, "clear_queue", map[string]any{"steering": []string{}, "followUp": []string{}})
				case "abort":
					piRuntimeRespond(command.ID, "abort", nil)
					if held {
						piRuntimeEmit(map[string]any{"type": "agent_settled", "aborted": true})
						held = false
					}
				case "prompt":
					piRuntimeRespond(command.ID, "prompt", map[string]any{"disposition": "started"})
					piRuntimeEmit(map[string]any{"type": "agent_start"})
					if scenario == "stop" {
						held = true
						continue
					}
					if scenario == "ui" {
						runPiRuntimeUI(reader, activeSession)
						continue
					}
					piRuntimeEmit(map[string]any{
						"type": "message_end",
						"message": map[string]any{
							"role": "assistant", "content": []map[string]string{{"type": "text", "text": "runtime reply"}},
						},
					})
					piRuntimeEmit(map[string]any{"type": "agent_end", "messages": []any{}, "willRetry": false})
					piRuntimeEmit(map[string]any{"type": "agent_settled", "aborted": false})
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				piRuntimeHelperLog("eof")
				os.Exit(0)
			}
			os.Exit(0)
		}
	}
}

// runPiRuntimeUI 依次发出 approval 和 select 请求，并在等待响应时处理 get_state。
func runPiRuntimeUI(reader *bufio.Reader, activeSession string) {
	requests := []struct {
		id      string
		request map[string]any
		want    func(piRuntimeUIResponse) bool
	}{
		{"ui-confirm", map[string]any{
			"type": "extension_ui_request", "id": "ui-confirm", "method": "confirm",
			"title": "Allow?", "message": "run command",
		}, func(response piRuntimeUIResponse) bool { return response.Confirmed }},
		{"ui-select", map[string]any{
			"type": "extension_ui_request", "id": "ui-select", "method": "select",
			"title": "Pick", "options": []string{"A", "B"},
		}, func(response piRuntimeUIResponse) bool { return response.Value == "A" }},
	}
	for _, item := range requests {
		piRuntimeEmit(item.request)
		response, ok := piRuntimeReadUIResponse(reader, item.id, activeSession)
		if !ok || !item.want(response) {
			piRuntimeHelperLog("ui-invalid")
			return
		}
		piRuntimeHelperLog("ui-" + item.id)
	}
	piRuntimeEmit(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "assistant", "content": []map[string]string{{"type": "text", "text": "ui reply"}},
		},
	})
	piRuntimeEmit(map[string]any{"type": "agent_end", "messages": []any{}, "willRetry": false})
	piRuntimeEmit(map[string]any{"type": "agent_settled", "aborted": false})
}

type piRuntimeUIResponse struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Confirmed bool   `json:"confirmed"`
	Cancelled bool   `json:"cancelled"`
	Value     string `json:"value"`
}

func piRuntimeReadUIResponse(reader *bufio.Reader, wantID string, activeSession string) (piRuntimeUIResponse, bool) {
	for {
		line, err := piRuntimeReadLine(reader)
		if err != nil {
			return piRuntimeUIResponse{}, false
		}
		var command piRuntimeHelperCommand
		if json.Unmarshal(line, &command) == nil && command.Type == "get_state" {
			piRuntimeRespond(command.ID, "get_state", map[string]any{
				"model":         map[string]any{"provider": "test", "id": "model-a", "name": "Model A", "reasoning": true},
				"thinkingLevel": "medium", "isStreaming": false, "isCompacting": false,
				"sessionFile": activeSession, "sessionId": "runtime-session",
				"messageCount": 1, "pendingMessageCount": 0,
			})
			continue
		}
		var response piRuntimeUIResponse
		if json.Unmarshal(line, &response) != nil || response.Type != "extension_ui_response" || response.ID != wantID {
			continue
		}
		return response, true
	}
}

func piRuntimeReadLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadBytes('\n')
	if len(line) == 0 {
		return nil, err
	}
	return []byte(strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")), err
}

func piRuntimeWriteSessionFile(path string) {
	workspace := os.Getenv(piRuntimeWorkspaceEnv)
	if strings.TrimSpace(path) == "" || strings.TrimSpace(workspace) == "" {
		return
	}
	_ = os.MkdirAll(piRuntimeDir(path), 0o755)
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "runtime-session", "cwd": workspace,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
	_ = os.WriteFile(path, append(header, '\n'), 0o644)
}

func piRuntimeDir(path string) string {
	if index := strings.LastIndexByte(path, '/'); index > 0 {
		return path[:index]
	}
	return "."
}

func piRuntimeRespond(id string, command string, data any) {
	record := map[string]any{"id": id, "type": "response", "command": command, "success": true}
	if data != nil {
		record["data"] = data
	}
	piRuntimeEmit(record)
}

func piRuntimeEmit(record map[string]any) {
	payload, _ := json.Marshal(record)
	_, _ = os.Stdout.Write(append(payload, '\n'))
}

func piRuntimeHelperLog(entry string) {
	if path := strings.TrimSpace(os.Getenv(piRuntimeLogEnv)); path != "" {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = file.WriteString(entry + "\n")
			_ = file.Close()
		}
	}
	if path := strings.TrimSpace(os.Getenv(piRuntimeMarkerEnv)); path != "" {
		_ = os.WriteFile(path, []byte("started"), 0o644)
	}
}
