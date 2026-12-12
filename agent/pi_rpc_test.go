package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// piRPCHelperSpec 描述一次 fake Pi 子进程启动。
type piRPCHelperSpec struct {
	t           *testing.T
	scenario    string
	sessionFile string
	workspace   string
	env         map[string]string
	levels      string
	idleTimeout time.Duration
}

func newPiRPCTestAgent(t *testing.T, spec piRPCHelperSpec) (*PiRPCAgent, string) {
	t.Helper()
	workspace := spec.workspace
	if workspace == "" {
		workspace = t.TempDir()
	}
	logPath := filepath.Join(t.TempDir(), "helper.log")
	sessionRoot := filepath.Join(t.TempDir(), "sessions")
	dirName, err := PiRPCSessionDirName(workspace)
	if err != nil {
		t.Fatal(err)
	}
	sessionFile := spec.sessionFile
	if sessionFile == "" {
		sessionFile = filepath.Join(sessionRoot, dirName, "session.jsonl")
	}
	env := map[string]string{
		piRPCTestHelperEnv:    "1",
		piRPCTestScenarioEnv:  spec.scenario,
		piRPCTestSessionEnv:   sessionFile,
		piRPCTestWorkspaceEnv: workspace,
		piRPCTestLogEnv:       logPath,
	}
	if spec.levels != "" {
		env[piRPCTestLevelsEnv] = spec.levels
	}
	for key, value := range spec.env {
		env[key] = value
	}
	idleTimeout := spec.idleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 30 * time.Second
	}
	agent := NewPiRPCAgent(PiRPCConfig{
		Name: "pi-test", Command: os.Args[0],
		Args: []string{"-test.run=^TestPiRPCHelperProcess$", "--"},
		Cwd:  workspace, SessionDir: sessionRoot, Env: env,
		IdleTimeout: idleTimeout,
	})
	t.Cleanup(func() { _ = agent.Stop() })
	return agent, logPath
}

func piRPCTestSessionPath(agent *PiRPCAgent, workspace string) string {
	root, _ := ResolvePiSessionRoot(agent.cfg.SessionDir)
	dirName, _ := PiRPCSessionDirName(workspace)
	return filepath.Join(root, dirName, "session.jsonl")
}

type piRPCUIAnswers struct {
	confirmOption string
	texts         map[string]string
}

func withPiRPCUIHandlers(ctx context.Context, answers piRPCUIAnswers) context.Context {
	ctx = ContextWithApprovalHandler(ctx, func(context.Context, ApprovalRequest) (string, error) {
		return answers.confirmOption, nil
	})
	return ContextWithUserInputHandler(ctx, func(_ context.Context, request UserInputRequest) (UserInputAnswers, error) {
		return UserInputAnswers{request.Questions[0].ID: []string{answers.texts[request.Questions[0].ID]}}, nil
	})
}

func TestPiRPCTransportStrictLFAndUnicodeSeparators(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "frames.log")
	records := make(chan json.RawMessage, 8)
	exit := make(chan error, 1)
	transport, err := startPiRPCTransport(PiRPCConfig{
		Command: os.Args[0], Args: []string{"-test.run=^TestPiRPCHelperProcess$", "--"},
		Cwd: t.TempDir(),
		Env: map[string]string{
			piRPCTestHelperEnv: "1", piRPCTestScenarioEnv: "strict-frames",
			piRPCTestLogEnv: logPath,
		},
	}, t.TempDir(), func(raw json.RawMessage) { records <- raw }, func(err error) { exit <- err })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		transport.closeStdin()
		_ = transport.waitDone(2 * time.Second)
	})
	var messageEnd, settled bool
	deadline := time.After(5 * time.Second)
	for !settled {
		select {
		case raw := <-records:
			var record struct {
				Type    string `json:"type"`
				Message struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(raw, &record) != nil {
				t.Fatalf("record is not valid JSON: %s", raw)
			}
			if record.Type == "message_end" {
				messageEnd = true
				if got := record.Message.Content[0].Text; got != "first\u2028second\u2029third" {
					t.Fatalf("text=%q, want Unicode separators preserved", got)
				}
			}
			if record.Type == "agent_settled" {
				settled = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for frames")
		}
	}
	if !messageEnd {
		t.Fatal("missing message_end")
	}
	transport.closeStdin()
	if err := transport.waitExit(5 * time.Second); err != nil {
		t.Fatalf("process did not exit cleanly: %v", err)
	}
}

func TestPiRPCBrokerCorrelatesOutOfOrderResponses(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "broker"})
	worker, err := agent.ensureWorker(context.Background(), "conv", true)
	if err != nil {
		t.Fatal(err)
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- worker.getStateExpecting(t, "first") }()
	go func() { second <- worker.getStateExpecting(t, "second") }()
	if err := <-second; err != nil {
		t.Fatalf("second: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("first: %v", err)
	}
}

func (w *piRPCWorker) getStateExpecting(t *testing.T, label string) error {
	t.Helper()
	_, err := w.call(context.Background(), map[string]any{"type": "get_state"})
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	return nil
}

func TestPiRPCBrokerIgnoresParseFailureWithoutID(t *testing.T) {
	records := make(chan json.RawMessage, 4)
	transport, err := startPiRPCTransport(PiRPCConfig{
		Command: os.Args[0], Args: []string{"-test.run=^TestPiRPCHelperProcess$", "--"},
		Cwd: t.TempDir(),
		Env: map[string]string{piRPCTestHelperEnv: "1", piRPCTestScenarioEnv: "parse"},
	}, t.TempDir(), func(raw json.RawMessage) { records <- raw }, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	transport.closeStdin()
	if err := transport.waitExit(5 * time.Second); err != nil {
		t.Fatalf("process exit: %v", err)
	}
	select {
	case raw := <-records:
		t.Fatalf("parse failure must not reach session events: %s", raw)
	default:
	}
}

func TestPiRPCStdoutEOFReleasesPendingBeforeProcessExit(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "eof-hang"})
	worker, err := agent.ensureWorker(context.Background(), "conv", false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	errCh := make(chan error, 1)
	go func() {
		_, err := worker.call(context.Background(), map[string]any{"type": "get_state"})
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "stdout 已关闭") {
			t.Fatalf("error=%v, want stdout closed error", err)
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("pending RPC must fail when stdout closes before process exit")
	}
	select {
	case <-worker.transportDone():
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not converge after stdout EOF")
	}
}

func TestPiRPCStdoutPollutionTerminatesPendingAndResidualProcess(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "pollute-hang"})
	worker, err := agent.ensureWorker(context.Background(), "conv", false)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := worker.call(context.Background(), map[string]any{"type": "get_state"})
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "非 JSON") {
			t.Fatalf("error=%v, want protocol pollution error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending RPC must fail on non-JSON stdout frame")
	}
	transport := worker.currentTransport()
	if transport == nil {
		t.Fatal("transport missing")
	}
	if !transport.waitDone(3 * time.Second) {
		t.Fatal("polluted worker process was not terminated")
	}
	if transport.processError() == nil {
		if !transport.wasKilled() {
			t.Fatal("residual process must be terminated after protocol pollution")
		}
	}
}

func TestPiRPCStdoutEOFFailsActiveRun(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "eof-during-run"})
	errCh := make(chan error, 1)
	go func() {
		_, err := agent.Chat(context.Background(), "conv", "hi")
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("active run must fail after stdout EOF")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not converge after stdout EOF")
	}
}

func TestPiRPCBrokerClosesPendingOnExit(t *testing.T) {
	broker := newPiRPCCommandBroker()
	waiter, err := broker.register("req-1")
	if err != nil {
		t.Fatal(err)
	}
	broker.close(errors.New("process exited"))
	result := <-waiter
	if result.Err == nil || !strings.Contains(result.Err.Error(), "process exited") {
		t.Fatalf("result=%+v, want process exit error", result)
	}
	if _, err := broker.register("req-2"); err == nil {
		t.Fatal("registering after close must fail")
	}
}

func TestPiRPCFrameLimitRejectsOversizeRecord(t *testing.T) {
	reader := bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", maxPiRPCFrameBytes+2)+"\n"), 1024)
	if _, err := readPiRPCJSONLine(reader); err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("error=%v, want frame limit rejection", err)
	}
}

func TestPiRPCBasicChatReturnsFinalText(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	reply, err := agent.Chat(context.Background(), "conv", "hi")
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if reply != "hello world" {
		t.Fatalf("reply=%q, want hello world", reply)
	}
	state, err := agent.PiSessionState(context.Background(), "conv")
	if err != nil {
		t.Fatal(err)
	}
	if state.SessionID != "session-test" || state.SessionFile == "" || state.ModelProvider != "test" {
		t.Fatalf("state=%+v, want settled session projection", state)
	}
	logs := readHelperLog(t, logPath)
	if !containsLine(logs, "new_session") || !containsLine(logs, "get_state") {
		t.Fatalf("logs=%v, want new_session and get_state", logs)
	}
}

func TestPiRPCNewSessionAppliesConfiguredDefaults(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	agent.cfg.Model = "test/model-a"
	agent.cfg.ThinkingLevel = "high"
	if _, err := agent.NewPiSession(context.Background(), "conv"); err != nil {
		t.Fatal(err)
	}
	logs := readHelperLog(t, logPath)
	if !containsLine(logs, "set_model") || !containsLine(logs, "set_thinking_level") {
		t.Fatalf("logs=%v, want defaults applied on new session", logs)
	}
}

func TestPiRPCModelsBeforeFirstChatStillCreatesSession(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	if _, err := agent.ListPiModels(context.Background(), "conv"); err != nil {
		t.Fatal(err)
	}
	state, err := agent.PiSessionState(context.Background(), "conv")
	if err != nil {
		t.Fatalf("PiSessionState error: %v", err)
	}
	if state.SessionFile == "" {
		t.Fatal("first state query after model listing must create and bind a session")
	}
	reply, err := agent.Chat(context.Background(), "conv", "hi")
	if err != nil || reply != "hello world" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
}

func TestPiRPCConcurrentStateQueriesCreateOneSession(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	var wg sync.WaitGroup
	for index := 0; index < 4; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := agent.PiSessionState(context.Background(), "conv"); err != nil {
				t.Errorf("PiSessionState error: %v", err)
			}
		}()
	}
	wg.Wait()
	reply, err := agent.Chat(context.Background(), "conv", "hi")
	if err != nil || reply != "hello world" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
}

func TestPiRPCStderrTailMasksEveryConfiguredEnvValue(t *testing.T) {
	t.Setenv("PI_TEST_SECRET_TOKEN", "env-secret-value")
	tail := newPiRPCStderrTail(map[string]string{
		"PI_AUTH":     "custom-auth-value",
		"CUSTOM_CRED": "custom-cred-value",
		"SHORT":       "abc",
	})
	_, _ = tail.Write([]byte("boom env-secret-value custom-auth-value custom-cred-value abc"))
	got := tail.String()
	for _, secret := range []string{"env-secret-value", "custom-auth-value", "custom-cred-value"} {
		if strings.Contains(got, secret) {
			t.Fatalf("stderr tail leaked configured value %q: %q", secret, got)
		}
	}
	if !strings.Contains(got, "abc") {
		t.Fatalf("stderr tail must keep values below minimum length: %q", got)
	}
}

func TestPiRPCStderrTailMasksCurrentEnvironmentSecrets(t *testing.T) {
	t.Setenv("PI_TEST_SECRET_TOKEN", "env-secret-value")
	tail := newPiRPCStderrTail(map[string]string{"PI_EXTRA_API_KEY": "cfg-secret-value"})
	_, _ = tail.Write([]byte("boom env-secret-value and cfg-secret-value"))
	got := tail.String()
	if strings.Contains(got, "env-secret-value") || strings.Contains(got, "cfg-secret-value") {
		t.Fatalf("stderr tail leaked secret: %q", got)
	}
}

func TestPiRPCHandledDispositionSkipsSettledWait(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "handled"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		reply, err := agent.Chat(context.Background(), "conv", "/skill:test")
		if err != nil || reply != "" {
			t.Errorf("Chat reply=%q err=%v, want empty handled result", reply, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handled disposition must not wait for agent_settled")
	}
}

func TestPiRPCChatConsumesUntilAgentSettledAfterRetry(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "retry"})
	var events []ProgressEvent
	reply, err := agent.ChatWithProgressEvents(context.Background(), "conv", "retry please", func(event ProgressEvent) {
		events = append(events, event)
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if reply != "final answer" {
		t.Fatalf("reply=%q, want final answer after retry", reply)
	}
	var retried bool
	for _, event := range events {
		if strings.Contains(event.Summary, "自动重试") {
			retried = true
		}
	}
	if !retried {
		t.Fatalf("events=%+v, want auto retry progress", events)
	}
}

func TestPiRPCExtensionUIAnswersDialogsAndCancelsWithoutHandlers(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "ui"})
	ctx := withPiRPCUIHandlers(context.Background(), piRPCUIAnswers{
		confirmOption: "allow",
		texts: map[string]string{
			"ui-select": "B", "ui-input": "free text", "ui-editor": "line1\nline2",
		},
	})
	if _, err := agent.Chat(ctx, "conv", "interact"); err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	waitForHelperLog(t, logPath, "ui-confirm-allow")
	logs := readHelperLog(t, logPath)
	for _, want := range []string{"ui-confirm-allow", "ui-select-b", "ui-input-text", "ui-editor-text"} {
		if !containsLine(logs, want) {
			t.Fatalf("logs=%v, missing %s", logs, want)
		}
	}
	if containsLine(logs, "ui-invalid") {
		t.Fatalf("logs=%v, response shape invalid", logs)
	}
}

func TestPiRPCExtensionUICancelsAllDialogsWithoutHandlers(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "ui-cancel"})
	if _, err := agent.Chat(context.Background(), "conv", "interact"); err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	waitForHelperLog(t, logPath, "ui-editor-cancelled")
	logs := readHelperLog(t, logPath)
	for _, want := range []string{"ui-confirm-cancelled", "ui-select-cancelled", "ui-input-cancelled", "ui-editor-cancelled"} {
		if !containsLine(logs, want) {
			t.Fatalf("logs=%v, missing %s", logs, want)
		}
	}
}

func TestPiRPCImagesAreEncodedAndFailuresAreErrors(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "images"})
	imagePath := filepath.Join(t.TempDir(), "tiny.png")
	if err := os.WriteFile(imagePath, tinyPNGBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	reply, err := agent.ChatInput(context.Background(), "conv", MessageInput{
		Text: "look", Images: []ImageInput{{Path: imagePath, Name: "tiny.png"}},
	})
	if err != nil {
		t.Fatalf("ChatInput error: %v", err)
	}
	if reply != "image accepted" {
		t.Fatalf("reply=%q, want image accepted", reply)
	}
	if !containsLine(readHelperLog(t, logPath), "images-ok") {
		t.Fatalf("logs=%v, want base64 image payload", readHelperLog(t, logPath))
	}
	if _, err := agent.ChatInput(context.Background(), "conv2", MessageInput{
		Text: "missing", Images: []ImageInput{{Path: filepath.Join(t.TempDir(), "missing.png")}},
	}); err == nil || !strings.Contains(err.Error(), "读取 Pi 图片") {
		t.Fatalf("error=%v, want explicit image read failure", err)
	}
}

func TestPiRPCBindResumesSessionWithoutOverridingDefaults(t *testing.T) {
	workspace := t.TempDir()
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{
		t: t, scenario: "basic", workspace: workspace,
		env: map[string]string{piRPCTestFailModelEnv: "1"},
	})
	agent.cfg.Model = "test/model-a"
	agent.cfg.ThinkingLevel = "high"
	sessionPath := piRPCTestSessionPath(agent, workspace)
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "existing", "cwd": workspace,
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(sessionPath, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	agent.BindPiSession("conv", workspace, sessionPath)
	if _, err := agent.Chat(context.Background(), "conv", "continue"); err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	logs := readHelperLog(t, logPath)
	if !containsLine(logs, "switch_session") {
		t.Fatalf("logs=%v, want switch_session on resume", logs)
	}
	if containsLine(logs, "set_model") || containsLine(logs, "set_thinking_level") {
		t.Fatalf("logs=%v, config defaults must not override resumed session", logs)
	}
}

func TestPiRPCBindRejectsMismatchedHeaderAndStaysUnwritable(t *testing.T) {
	workspace := t.TempDir()
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic", workspace: workspace})
	sessionPath := piRPCTestSessionPath(agent, workspace)
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "existing", "cwd": t.TempDir(),
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(sessionPath, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	agent.BindPiSession("conv", workspace, sessionPath)
	if _, err := agent.Chat(context.Background(), "conv", "continue"); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("error=%v, want workspace mismatch rejection", err)
	}
}

func TestPiRPCStopPiReturnsClearQueueFailureAfterAbort(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "clear-fail"})
	done := make(chan error, 1)
	go func() {
		_, err := agent.Chat(context.Background(), "conv", "hold")
		done <- err
	}()
	waitForHelperLog(t, logPath, "prompt")
	err := agent.StopPi(context.Background(), "conv")
	if err == nil || !strings.Contains(err.Error(), "clear_queue") {
		t.Fatalf("StopPi error=%v, want clear_queue failure", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopPi did not converge after clear_queue failure")
	}
	logs := readHelperLog(t, logPath)
	if !containsLine(logs, "abort") {
		t.Fatalf("logs=%v, abort must run after clear_queue failure", logs)
	}
}

func TestPiRPCSteerAndStopUseQueueProtocol(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "steer"})
	done := make(chan error, 1)
	go func() {
		_, err := agent.Chat(context.Background(), "conv", "start")
		done <- err
	}()
	waitForHelperLog(t, logPath, "prompt")
	if err := agent.SteerPi(context.Background(), "conv", MessageInput{Text: "change direction"}); err != nil {
		t.Fatalf("SteerPi error: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Chat error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("steer did not settle run")
	}
	if !containsLine(readHelperLog(t, logPath), "steer") {
		t.Fatal("missing steer command")
	}

	stopAgent, stopLog := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "stop"})
	stopDone := make(chan error, 1)
	go func() {
		_, err := stopAgent.Chat(context.Background(), "conv", "hold")
		stopDone <- err
	}()
	waitForHelperLog(t, stopLog, "prompt")
	if err := stopAgent.StopPi(context.Background(), "conv"); err != nil {
		t.Fatalf("StopPi error: %v", err)
	}
	<-stopDone
	logs := readHelperLog(t, stopLog)
	if !containsLine(logs, "clear_queue") || !containsLine(logs, "abort") {
		t.Fatalf("logs=%v, want clear_queue and abort", logs)
	}
}

func TestPiRPCIdleReclaimKeepsBindingAndRestartsLazily(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic", idleTimeout: 80 * time.Millisecond})
	if _, err := agent.Chat(context.Background(), "conv", "hi"); err != nil {
		t.Fatal(err)
	}
	sessionPath := agent.bindingSnapshot("conv").sessionPath
	waitForHelperLog(t, logPath, "eof")
	if sessionPath == "" {
		t.Fatal("idle reclaim must keep session binding")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		agent.managerMu.Lock()
		registered := agent.workers["conv"] != nil
		agent.managerMu.Unlock()
		if !registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker still registered after idle reclaim")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := agent.Chat(context.Background(), "conv", "again"); err != nil {
		t.Fatalf("lazy restart error: %v", err)
	}
	if !containsLine(readHelperLog(t, logPath), "switch_session") {
		t.Fatalf("logs=%v, want switch_session after restart", readHelperLog(t, logPath))
	}
}

func TestPiRPCStopClosesAllWorkers(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	if _, err := agent.Chat(context.Background(), "conv-a", "hi"); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Chat(context.Background(), "conv-b", "hi"); err != nil {
		t.Fatal(err)
	}
	if err := agent.Stop(); err != nil {
		t.Fatalf("Stop error: %v", err)
	}
	count := 0
	for _, entry := range readHelperLog(t, logPath) {
		if entry == "eof" {
			count++
		}
	}
	if count < 2 {
		t.Fatalf("eof count=%d, want both workers closed", count)
	}
	if _, err := agent.Chat(context.Background(), "conv-a", "after stop"); err == nil {
		t.Fatal("Chat after Stop must fail")
	}
}

func TestPiRPCWriterConflictRejectsActiveRunAndAllowsIdleTakeover(t *testing.T) {
	workspace := t.TempDir()
	spec := piRPCHelperSpec{t: t, scenario: "stop", workspace: workspace}
	first, firstLog := newPiRPCTestAgent(t, spec)
	second, secondLog := newPiRPCTestAgent(t, spec)
	second.cfg.SessionDir = first.cfg.SessionDir
	sessionPath := piRPCTestSessionPath(first, workspace)
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "shared", "cwd": workspace,
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(sessionPath, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	first.BindPiSession("conv", workspace, sessionPath)
	second.BindPiSession("conv", workspace, sessionPath)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = first.Chat(context.Background(), "conv", "hold")
	}()
	waitForHelperLog(t, firstLog, "prompt")
	if _, err := second.SwitchPiSession(context.Background(), "conv", sessionPath); !errors.Is(err, ErrPiRPCSessionBusy) {
		t.Fatalf("error=%v, want ErrPiRPCSessionBusy while first run active", err)
	}
	if err := first.StopPi(context.Background(), "conv"); err != nil {
		t.Fatal(err)
	}
	<-done
	if _, err := second.SwitchPiSession(context.Background(), "conv", sessionPath); err != nil {
		t.Fatalf("idle takeover error: %v", err)
	}
	if !containsLine(readHelperLog(t, secondLog), "switch_session") {
		t.Fatal("second worker did not take over idle session")
	}
}

func TestPiRPCConcurrentTakeoverSerializesOnOneSessionPath(t *testing.T) {
	workspace := t.TempDir()
	spec := piRPCHelperSpec{t: t, scenario: "basic", workspace: workspace}
	agents := make([]*PiRPCAgent, 3)
	for index := range agents {
		agents[index], _ = newPiRPCTestAgent(t, spec)
		agents[index].cfg.SessionDir = agents[0].cfg.SessionDir
	}
	sessionPath := piRPCTestSessionPath(agents[0], workspace)
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "shared", "cwd": workspace,
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(sessionPath, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(agents))
	for _, current := range agents {
		current.BindPiSession("conv", workspace, sessionPath)
		wg.Add(1)
		go func(a *PiRPCAgent) {
			defer wg.Done()
			_, err := a.SwitchPiSession(context.Background(), "conv", sessionPath)
			errs <- err
		}(current)
	}
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		if !errors.Is(err, ErrPiRPCSessionBusy) {
			t.Fatalf("unexpected takeover error: %v", err)
		}
	}
	if succeeded == 0 {
		t.Fatal("no worker took over the idle session")
	}
}

func TestPiRPCSetThinkingLevelRejectsUnsupported(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic", levels: "off,low,medium"})
	err := agent.SetPiThinkingLevel(context.Background(), "conv", "high")
	if err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("error=%v, want unsupported level rejection", err)
	}
	if err := agent.SetPiThinkingLevel(context.Background(), "conv", "low"); err != nil {
		t.Fatalf("supported level error: %v", err)
	}
}

func TestPiRPCModelsRenameCompactAndState(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic"})
	models, err := agent.ListPiModels(context.Background(), "conv")
	if err != nil || len(models) != 2 || models[0].Provider != "test" {
		t.Fatalf("models=%+v err=%v", models, err)
	}
	model, err := agent.SetPiModel(context.Background(), "conv", "test", "model-b")
	if err != nil || model.ID != "model-b" {
		t.Fatalf("model=%+v err=%v", model, err)
	}
	if err := agent.RenamePiSession(context.Background(), "conv", "renamed"); err != nil {
		t.Fatal(err)
	}
	summary, err := agent.CompactPiSession(context.Background(), "conv", "focus")
	if err != nil || summary != "compacted summary" {
		t.Fatalf("summary=%q err=%v", summary, err)
	}
	if model, level := agent.PiModelDefaults(); model != "" || level != "" {
		t.Fatalf("defaults=%q/%q, want empty", model, level)
	}
}

func TestPiRPCListSessionsReadOnlyScan(t *testing.T) {
	workspace := t.TempDir()
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic", workspace: workspace})
	root, _ := ResolvePiSessionRoot(agent.cfg.SessionDir)
	dirName, _ := PiRPCSessionDirName(workspace)
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePiSession := func(name, id, text string) string {
		path := filepath.Join(dir, name)
		lines := []string{
			fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q,"timestamp":"2024-12-03T14:00:00.000Z"}`, id, workspace),
			`{"type":"session_info","id":"a","parentId":null,"timestamp":"2024-12-03T14:01:00.000Z","name":"Named"}`,
			fmt.Sprintf(`{"type":"message","id":"b","parentId":"a","timestamp":"2024-12-03T14:02:00.000Z","message":{"role":"user","content":%q,"timestamp":1}}`, text),
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	newer := writePiSession("newer.jsonl", "newer", "second prompt")
	older := writePiSession("older.jsonl", "older", "first prompt")
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte("{not json}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(older, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	summaries, err := agent.ListPiSessions(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 {
		t.Fatalf("summaries=%+v, want valid sessions only", summaries)
	}
	if summaries[0].SessionFile != newer || summaries[0].Name != "Named" || summaries[0].Preview != "second prompt" {
		t.Fatalf("newest summary=%+v", summaries[0])
	}
	if summaries[1].SessionFile != older {
		t.Fatalf("second summary=%+v, want older", summaries[1])
	}
	for _, path := range []string{newer, older, bad} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "compacted") || strings.Contains(string(data), `"type":"custom"`) {
			t.Fatalf("list modified session file %s", path)
		}
	}
}

func TestPiRPCValidateSessionPathRejectsSymlinkEscape(t *testing.T) {
	workspace := t.TempDir()
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "escape.jsonl")
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "escape", "cwd": workspace,
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(outsideFile, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.jsonl")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := ValidatePiSessionPath(root, workspace, link); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("error=%v, want symlink rejection", err)
	}
	dirName, _ := PiRPCSessionDirName(workspace)
	nested := filepath.Join(root, dirName)
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(nested, "valid.jsonl")
	if err := os.WriteFile(valid, append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePiSessionPath(root, workspace, valid); err != nil {
		t.Fatalf("valid session rejected: %v", err)
	}
	if err := ValidatePiSessionPath(root, workspace, filepath.Join(root, "..", "escape.jsonl")); err == nil {
		t.Fatal("path traversal must be rejected")
	}
}

func TestPiRPCValidateSessionPathRejectsDirectorySymlink(t *testing.T) {
	workspace := t.TempDir()
	root := t.TempDir()
	outsideDir := t.TempDir()
	header, _ := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": "linked", "cwd": workspace,
		"timestamp": "2024-12-03T14:00:00.000Z",
	})
	if err := os.WriteFile(filepath.Join(outsideDir, "linked.jsonl"), append(header, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(root, "linked")
	if err := os.Symlink(outsideDir, linkedDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	target := filepath.Join(linkedDir, "linked.jsonl")
	if err := ValidatePiSessionPath(root, workspace, target); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("error=%v, want directory symlink rejection", err)
	}
}

func TestPiRPCListSessionsOpensEachFileOnce(t *testing.T) {
	workspace := t.TempDir()
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "basic", workspace: workspace})
	root, _ := ResolvePiSessionRoot(agent.cfg.SessionDir)
	dirName, _ := PiRPCSessionDirName(workspace)
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(dir, "single-open.jsonl")
	openCount := 0
	piRPCSessionOpenHook = func(displayPath string) {
		if filepath.Base(displayPath) == filepath.Base(sessionPath) {
			openCount++
		}
	}
	t.Cleanup(func() { piRPCSessionOpenHook = nil })
	lines := []string{
		fmt.Sprintf(`{"type":"session","version":3,"id":"once","cwd":%q,"timestamp":"2024-12-03T14:00:00.000Z"}`, workspace),
		`{"type":"session_info","id":"a","parentId":null,"timestamp":"2024-12-03T14:01:00.000Z","name":"Once"}`,
		`{"type":"message","id":"b","parentId":"a","timestamp":"2024-12-03T14:02:00.000Z","message":{"role":"user","content":"preview","timestamp":1}}`,
	}
	if err := os.WriteFile(sessionPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, err := agent.ListPiSessions(workspace)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("summaries=%+v err=%v", summaries, err)
	}
	if summaries[0].Name != "Once" || summaries[0].Preview != "preview" {
		t.Fatalf("summary=%+v, want metadata from the opened handle", summaries[0])
	}
	if openCount != 1 {
		t.Fatalf("openCount=%d, want exactly one open per session file", openCount)
	}
	openCount = 0
	if err := ValidatePiSessionPath(root, workspace, sessionPath); err != nil {
		t.Fatal(err)
	}
	if openCount != 1 {
		t.Fatalf("ValidatePiSessionPath openCount=%d, want exactly one open", openCount)
	}
	// 删除路径后，已打开句柄仍能读到完整内容证明没有按路径二次重开。
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootHandle.Close()
	relative, err := filepath.Rel(root, sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	file, err := openPiSessionFile(rootHandle, relative, sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sessionPath); err != nil {
		t.Fatal(err)
	}
	header, err := readPiSessionHeader(file)
	if err != nil || header.ID != "once" {
		t.Fatalf("header=%+v err=%v, want read from already opened handle", header, err)
	}
	_ = file.Close()
}

func TestPiRPCResolveSessionRootPrecedence(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "/tmp/env-sessions")
	t.Setenv("PI_CODING_AGENT_DIR", "/tmp/agent-dir")
	root, err := ResolvePiSessionRoot("/tmp/configured")
	if err != nil || root != "/tmp/configured" {
		t.Fatalf("root=%q err=%v", root, err)
	}
	root, err = ResolvePiSessionRoot("")
	if err != nil || root != "/tmp/env-sessions" {
		t.Fatalf("root=%q err=%v", root, err)
	}
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	root, err = ResolvePiSessionRoot("")
	if err != nil || root != "/tmp/agent-dir/sessions" {
		t.Fatalf("root=%q err=%v", root, err)
	}
}

func TestPiRPCUIRequestsRespondOnceAndIgnoreWidgets(t *testing.T) {
	agent, logPath := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "ui"})
	var statuses, thoughts []ProgressEvent
	ctx := withPiRPCUIHandlers(context.Background(), piRPCUIAnswers{
		confirmOption: "deny",
		texts: map[string]string{
			"ui-select": "A", "ui-input": "text", "ui-editor": "editor",
		},
	})
	_, err := agent.ChatWithProgressEvents(ctx, "conv", "interact", func(event ProgressEvent) {
		switch event.Kind {
		case ProgressKindStatus:
			statuses = append(statuses, event)
		case ProgressKindThought:
			thoughts = append(thoughts, event)
		}
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	logs := readHelperLog(t, logPath)
	if !containsLine(logs, "ui-confirm-denied") {
		t.Fatalf("logs=%v, want denied confirm response", logs)
	}
	var notices int
	for _, event := range statuses {
		if strings.Contains(event.Summary, "notice text") || strings.Contains(event.Summary, "status text") {
			notices++
		}
		if strings.Contains(event.Summary, "ignored") {
			t.Fatalf("widget/title/editor text must be ignored: %+v", event)
		}
	}
	if notices != 2 {
		t.Fatalf("status events=%+v, want notify and setStatus", statuses)
	}
	_ = thoughts
}

func TestPiRPCProjectionIgnoresSensitiveToolPayloads(t *testing.T) {
	var events []ProgressEvent
	run := newPiRPCRun(context.Background(), func(event ProgressEvent) { events = append(events, event) })
	projectPiRPCEvent(run, json.RawMessage(`{"type":"tool_execution_start","toolCallId":"t1","toolName":"bash","args":{"command":"curl -H 'Authorization: Bearer secret'"}}`))
	projectPiRPCEvent(run, json.RawMessage(`{"type":"tool_execution_end","toolCallId":"t1","toolName":"bash","result":{"content":[{"type":"text","text":"secret output"}]},"isError":false,"durationMs":12}`))
	projectPiRPCEvent(run, json.RawMessage(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_end","contentIndex":0,"content":"internal reasoning"}}`))
	if len(events) != 3 {
		t.Fatalf("events=%+v, want tool start/end and thought", events)
	}
	for _, event := range events {
		combined := event.Summary + event.Detail + event.Text
		if strings.Contains(combined, "secret") || strings.Contains(combined, "Authorization") {
			t.Fatalf("progress event leaked tool payload: %+v", event)
		}
	}
	if events[2].Kind != ProgressKindThought || events[2].Text != "internal reasoning" {
		t.Fatalf("thought event=%+v", events[2])
	}
}

func TestPiRPCNewSessionDoesNotReusePreviousWriter(t *testing.T) {
	agent, _ := newPiRPCTestAgent(t, piRPCHelperSpec{t: t, scenario: "rotate"})
	if _, err := agent.Chat(context.Background(), "conv", "hi"); err != nil {
		t.Fatal(err)
	}
	first := agent.bindingSnapshot("conv").sessionPath
	state, err := agent.NewPiSession(context.Background(), "conv")
	if err != nil {
		t.Fatal(err)
	}
	if state.SessionFile == "" {
		t.Fatal("new session state missing file")
	}
	piSessionWriters.mu.Lock()
	_, stillOwned := piSessionWriters.owners[first]
	piSessionWriters.mu.Unlock()
	if stillOwned {
		t.Fatal("new session must release previous writer claim")
	}
}

func TestPiRPCAbsentSessionDirDoesNotBlockDoctor(t *testing.T) {
	workspace := t.TempDir()
	cfg := PiRPCConfig{
		Name: "pi", Command: os.Args[0],
		Args: []string{"-test.run=^TestPiRPCHelperProcess$", "--"},
		Cwd:  workspace, SessionDir: filepath.Join(t.TempDir(), "missing", "sessions"),
		Env: map[string]string{
			piRPCTestHelperEnv: "1", piRPCTestScenarioEnv: "basic",
			piRPCTestLogEnv: filepath.Join(t.TempDir(), "helper.log"),
		},
	}
	if err := ProbePiRPC(context.Background(), cfg); err != nil {
		t.Fatalf("ProbePiRPC error=%v, want missing session root tolerated", err)
	}
	if _, err := os.Stat(cfg.SessionDir); !os.IsNotExist(err) {
		t.Fatalf("doctor probe created session root: %v", err)
	}
}

func TestPiRPCTestHelperNotRunWithoutEnv(t *testing.T) {
	if os.Getenv(piRPCTestHelperEnv) == "1" {
		t.Skip("helper child")
	}
	if _, err := buildPiRPCImages(nil); err != nil {
		t.Fatal(err)
	}
}

func tinyPNGBytes() []byte {
	return mustDecodeBase64("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
}

func mustDecodeBase64(value string) []byte {
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return data
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

func waitForHelperLog(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if containsLine(readHelperLog(t, path), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("helper log %s missing %q: %v", path, want, readHelperLog(t, path))
}
