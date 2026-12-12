package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
)

const (
	cmdPiRPCHelperEnv     = "WECLAW_TEST_CMD_PI_RPC_HELPER"
	cmdPiRPCHelperCaseEnv = "WECLAW_TEST_CMD_PI_RPC_CASE"
	cmdPiRPCHelperLogEnv  = "WECLAW_TEST_CMD_PI_RPC_LOG"
)

// TestCmdPiRPCHelperProcess 是 cmd 包内的 fake Pi 入口。
func TestCmdPiRPCHelperProcess(t *testing.T) {
	if os.Getenv(cmdPiRPCHelperEnv) != "1" {
		return
	}
	runCmdPiRPCHelper()
}

func runCmdPiRPCHelper() {
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		os.Exit(1)
	}
	var command struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &command) != nil || command.Type != "get_state" {
		os.Exit(1)
	}
	cmdHelperLog("get_state")
	switch os.Getenv(cmdPiRPCHelperCaseEnv) {
	case "pollute":
		_, _ = os.Stdout.WriteString("not json\n")
	case "fail":
		writeCmdPiRPCResponse(map[string]any{
			"id": command.ID, "type": "response", "command": "get_state", "success": false, "error": "boom",
		})
	case "hang":
		time.Sleep(30 * time.Second)
	case "trailing":
		writeCmdPiRPCResponse(map[string]any{
			"id": command.ID, "type": "response", "command": "get_state", "success": true,
			"data": map[string]any{"sessionId": "s", "thinkingLevel": "medium"},
		})
		_, _ = os.Stdout.WriteString("late pollution\n")
	default:
		writeCmdPiRPCResponse(map[string]any{
			"id": command.ID, "type": "response", "command": "get_state", "success": true,
			"data": map[string]any{"sessionId": "s", "thinkingLevel": "medium"},
		})
	}
	_, _ = reader.ReadBytes('\n')
	cmdHelperLog("eof")
	os.Exit(0)
}

func writeCmdPiRPCResponse(record map[string]any) {
	payload, _ := json.Marshal(record)
	_, _ = os.Stdout.Write(append(payload, '\n'))
}

func cmdHelperLog(entry string) {
	path := strings.TrimSpace(os.Getenv(cmdPiRPCHelperLogEnv))
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = file.WriteString(entry + "\n")
	_ = file.Close()
}

func cmdPiRPCConfig(t *testing.T, helperCase string) (agent.PiRPCConfig, string) {
	t.Helper()
	workspace := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "helper.log")
	return agent.PiRPCConfig{
		Name: "pi", Command: os.Args[0],
		Args: []string{"-test.run=^TestCmdPiRPCHelperProcess$", "--"},
		Cwd:  workspace, SessionDir: filepath.Join(t.TempDir(), "sessions"),
		Env: map[string]string{
			cmdPiRPCHelperEnv:     "1",
			cmdPiRPCHelperCaseEnv: helperCase,
			cmdPiRPCHelperLogEnv:  logPath,
		},
	}, logPath
}

func TestProbePiRPCVerifiesJSONLAndGracefulExit(t *testing.T) {
	cfg, logPath := cmdPiRPCConfig(t, "ok")
	if err := agent.ProbePiRPC(context.Background(), cfg); err != nil {
		t.Fatalf("ProbePiRPC error: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "get_state") || !strings.Contains(string(data), "eof") {
		t.Fatalf("log=%q, want get_state and stdin EOF", data)
	}
}

func TestProbePiRPCRejectsNonJSONLStdout(t *testing.T) {
	cfg, _ := cmdPiRPCConfig(t, "pollute")
	err := agent.ProbePiRPC(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "污染") {
		t.Fatalf("error=%v, want non-JSONL rejection", err)
	}
}

func TestProbePiRPCRejectsTrailingStdoutPollution(t *testing.T) {
	cfg, _ := cmdPiRPCConfig(t, "trailing")
	err := agent.ProbePiRPC(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "污染") {
		t.Fatalf("error=%v, want trailing pollution rejection", err)
	}
}

func TestProbePiRPCRejectsFailedResponse(t *testing.T) {
	cfg, _ := cmdPiRPCConfig(t, "fail")
	err := agent.ProbePiRPC(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error=%v, want get_state failure propagation", err)
	}
}

func TestProbePiRPCRejectsMissingWorkspace(t *testing.T) {
	cfg, _ := cmdPiRPCConfig(t, "ok")
	cfg.Cwd = filepath.Join(t.TempDir(), "missing", "\x00")
	err := agent.ProbePiRPC(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("error=%v, want workspace rejection", err)
	}
}

func TestCreateAgentByNameBuildsLazyPiRPC(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["pi"] = config.AgentConfig{
		Type: "pi_rpc", Command: "pi", Model: "test/model", ThinkingLevel: "high",
	}
	created, err := createAgentByNameWithError(context.Background(), cfg, "pi")
	if err != nil {
		t.Fatalf("createAgentByNameWithError error: %v", err)
	}
	pi, ok := created.(*agent.PiRPCAgent)
	if !ok {
		t.Fatalf("agent=%T, want *agent.PiRPCAgent", created)
	}
	if model, level := pi.PiModelDefaults(); model != "test/model" || level != "high" {
		t.Fatalf("defaults=%q/%q, want config values", model, level)
	}
	if agentInfo := pi.Info(); agentInfo.Type != "pi_rpc" || agentInfo.Command != "pi" {
		t.Fatalf("Info()=%+v, want lazy pi_rpc metadata", agentInfo)
	}
}

func TestDoctorReportsPiRPCProbeFailureAndSuccess(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["pi"] = config.AgentConfig{Type: "pi_rpc", Command: "pi"}
	cfg.Agents["pi2"] = config.AgentConfig{Type: "pi_rpc", Command: "pi2"}
	deps := testDoctorDeps()
	var probed []string
	deps.piRPCProbe = func(_ context.Context, name string, _ config.AgentConfig) error {
		probed = append(probed, name)
		if name == "pi2" {
			return errPiRPCProbeTest
		}
		return nil
	}
	results := runDoctorChecks(cfg, deps)
	okResult, ok := findResult(results, `agent "pi" pi_rpc probe`)
	if !ok || okResult.Status != doctorOK {
		t.Fatalf("result=%+v found=%v, want ok probe", okResult, ok)
	}
	failResult, ok := findResult(results, `agent "pi2" pi_rpc probe`)
	if !ok || failResult.Status != doctorFail {
		t.Fatalf("result=%+v found=%v, want failed probe", failResult, ok)
	}
	if len(probed) != 2 {
		t.Fatalf("probed=%v, want both pi_rpc agents", probed)
	}
}

func TestDoctorTreatsPiRPCRunAsUser(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["pi"] = config.AgentConfig{Type: "pi_rpc", Command: "pi", RunAsUser: "alice"}
	deps := testDoctorDeps()
	deps.piRPCProbe = func(context.Context, string, config.AgentConfig) error { return nil }
	deps.sudoProbe = func(user string) error {
		if user != "alice" {
			t.Fatalf("user=%q", user)
		}
		return nil
	}
	results := runDoctorChecks(cfg, deps)
	if result, ok := findResult(results, `agent "pi" run_as_user=alice`); !ok || result.Status != doctorOK {
		t.Fatalf("result=%+v found=%v, want run_as_user check", result, ok)
	}
}

var errPiRPCProbeTest = &piRPCProbeTestError{}

type piRPCProbeTestError struct{}

func (*piRPCProbeTestError) Error() string { return "probe failed" }
