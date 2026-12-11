package cmd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/messaging"
	"github.com/fastclaw-ai/weclaw/platform"
	"github.com/fastclaw-ai/weclaw/platform/platformtest"
)

type shutdownDrainStub struct {
	drained *atomic.Bool
}

type coordinatedShutdownStub struct {
	prepared   *atomic.Bool
	drained    *atomic.Bool
	forced     *atomic.Bool
	prepareErr error
	result     messaging.RuntimeRestartResult
}

func TestStartHandlerStatusShowsWeClawVersion(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	previousVersion := Version
	Version = "v9.8.7"
	t.Cleanup(func() { Version = previousVersion })

	handler := newStartHandlerWithTrace(config.DefaultConfig(), nil)
	reply := platformtest.NewReplier(platform.Capabilities{Text: true})
	registry := platform.NewRegistry([]platform.RegistryEntry{{
		Platform: &configReloadTestPlatform{name: platform.PlatformFeishu, account: "main"},
		Access:   platform.NewAccessControl([]string{"ou_user"}),
	}})
	msg, ok := registry.AuthorizeIncomingMessage(platform.IncomingMessage{
		Platform:  platform.PlatformFeishu,
		AccountID: "main",
		UserID:    "ou_user",
		ChatID:    "oc_chat",
		MessageID: "status-version",
		Text:      "/status",
	})
	if !ok {
		t.Fatal("failed to authorize status test message")
	}
	handler.HandleMessage(context.Background(), msg, reply)

	text := strings.Join(reply.TextsSnapshot(), "\n")
	if !strings.Contains(text, "版本: v9.8.7") {
		t.Fatalf("/status reply missing build version, got %q", text)
	}
}

func TestStartDefaultAgentCapturesInitialDefaultBeforeGoroutine(t *testing.T) {
	initialAgent, err := agent.NewHTTPAgent(agent.HTTPAgentConfig{Endpoint: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	handler := messaging.NewHandlerWithErrorFactory(func(_ context.Context, name string) (agent.Agent, error) {
		started <- name
		return initialAgent, nil
	}, nil)
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "first"
	cfg.Agents["first"] = config.AgentConfig{Type: "http", Endpoint: "https://example.invalid"}
	cfg.Agents["second"] = config.AgentConfig{Type: "http", Endpoint: "https://example.invalid"}

	done := startDefaultAgent(context.Background(), handler, cfg)
	cfg.DefaultAgent = "second"
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("startDefaultAgent did not finish")
	}

	if got := <-started; got != "first" {
		t.Fatalf("started agent=%q, want captured initial default", got)
	}
	if handler.AgentByName("first") == nil {
		t.Fatal("captured initial default agent was not registered")
	}
	if handler.AgentByName("second") != nil {
		t.Fatal("mutated config default must not start another agent")
	}
}

func (s shutdownDrainStub) Drain(context.Context, bool) (messaging.RuntimeDrainResult, error) {
	s.drained.Store(true)
	return messaging.RuntimeDrainResult{ActiveTasks: 1}, nil
}

func (s coordinatedShutdownStub) Drain(context.Context, bool) (messaging.RuntimeDrainResult, error) {
	if s.drained != nil {
		s.drained.Store(true)
	}
	return messaging.RuntimeDrainResult{}, nil
}

func (s coordinatedShutdownStub) PrepareRuntimeRestart(_ context.Context, force bool) (messaging.RuntimeRestartResult, error) {
	if s.prepared != nil {
		s.prepared.Store(true)
	}
	if s.forced != nil {
		s.forced.Store(force)
	}
	if s.result.Codex || s.result.HostShutdown != "" {
		return s.result, s.prepareErr
	}
	return messaging.RuntimeRestartResult{Codex: true}, s.prepareErr
}

func TestRunUntilShutdownDrainsTasksBeforeCancellingPlatforms(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var terminalized atomic.Bool
	platformStopped := make(chan bool, 1)
	runtime := startRuntime{
		ctx: ctx, cancel: cancel, drain: shutdownDrainStub{drained: &terminalized}, shutdownTimeout: time.Second,
		runBridgeFn: func() error {
			<-ctx.Done()
			platformStopped <- terminalized.Load()
			return nil
		},
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM
	if err := runtime.runUntilShutdown(signals); err != nil {
		t.Fatalf("runUntilShutdown: %v", err)
	}
	if drainedFirst := <-platformStopped; !drainedFirst {
		t.Fatal("platform context was cancelled before active task terminalized")
	}
}

func TestRunUntilShutdownCoordinatesCodexHostBeforeCancellingPlatforms(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var prepared atomic.Bool
	var drained atomic.Bool
	var forced atomic.Bool
	platformStopped := make(chan bool, 1)
	runtime := startRuntime{
		ctx:             ctx,
		cancel:          cancel,
		drain:           coordinatedShutdownStub{prepared: &prepared, drained: &drained, forced: &forced},
		shutdownTimeout: time.Second,
		runBridgeFn: func() error {
			<-ctx.Done()
			platformStopped <- prepared.Load()
			return nil
		},
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	if err := runtime.runUntilShutdown(signals); err != nil {
		t.Fatalf("runUntilShutdown: %v", err)
	}
	if preparedFirst := <-platformStopped; !preparedFirst {
		t.Fatal("platform context was cancelled before coordinated Codex Host shutdown")
	}
	if drained.Load() {
		t.Fatal("signal shutdown used generic task drain instead of the coordinated Host transaction")
	}
	if !forced.Load() {
		t.Fatal("external signal shutdown must preserve the existing forced task-drain behavior")
	}
}

func TestRunUntilShutdownPreservesHostAndStopsPlatformsWhenCoordinationFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var prepared atomic.Bool
	var drained atomic.Bool
	platformStopped := make(chan bool, 1)
	wantErr := errors.New("Host still has an active thread")
	runtime := startRuntime{
		ctx: ctx, cancel: cancel,
		drain:           coordinatedShutdownStub{prepared: &prepared, drained: &drained, prepareErr: wantErr},
		shutdownTimeout: time.Second,
		runBridgeFn: func() error {
			<-ctx.Done()
			platformStopped <- prepared.Load()
			return nil
		},
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })

	if err := runtime.runUntilShutdown(signals); err != nil {
		t.Fatalf("runUntilShutdown: %v", err)
	}
	if preparedFirst := <-platformStopped; !preparedFirst {
		t.Fatal("platform context was cancelled before failed Host coordination completed")
	}
	if drained.Load() {
		t.Fatal("failed coordinated shutdown must not fall back to generic task drain")
	}
	if got := logs.String(); !strings.Contains(got, "preserving Host") || !strings.Contains(got, wantErr.Error()) {
		t.Fatalf("shutdown log=%q, want preserved Host reason", got)
	}
}

func TestRunUntilShutdownCoordinatesCodexHostWhenBridgeStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var prepared atomic.Bool
	var forced atomic.Bool
	wantErr := errors.New("message bridge stopped")
	runtime := startRuntime{
		ctx: ctx, cancel: cancel,
		drain:           coordinatedShutdownStub{prepared: &prepared, forced: &forced},
		shutdownTimeout: time.Second,
		runBridgeFn:     func() error { return wantErr },
	}

	if err := runtime.runUntilShutdown(make(chan os.Signal)); !errors.Is(err, wantErr) {
		t.Fatalf("runUntilShutdown error=%v, want %v", err, wantErr)
	}
	if !prepared.Load() || !forced.Load() {
		t.Fatalf("bridge exit skipped coordinated shutdown: prepared=%v forced=%v", prepared.Load(), forced.Load())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("bridge exit did not cancel the runtime context")
	}
}

func TestRunUntilShutdownKeepsAPIOnlyRuntimeAliveUntilSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runtime := startRuntime{
		ctx:             ctx,
		cancel:          cancel,
		registry:        platform.NewRegistry(nil),
		shutdownTimeout: time.Second,
	}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- runtime.runUntilShutdown(signals) }()

	select {
	case err := <-done:
		t.Fatalf("API-only runtime exited before signal: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runUntilShutdown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("API-only runtime did not stop after signal")
	}
}

func TestSystemdServiceSignalsOnlyWeClawMainProcess(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "service", "weclaw.service"))
	if err != nil {
		t.Fatalf("read systemd service: %v", err)
	}
	text := string(unit)
	if !strings.Contains(text, "KillMode=process") {
		t.Fatal("systemd service must signal only the WeClaw main process so it can coordinate the Codex Host")
	}
}

func TestStopAllWeclawRemovesPidFileAfterProcessExit(t *testing.T) {
	exists := true
	removed := false
	var signals []syscall.Signal

	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) { return runtimeState{PID: 1234}, nil },
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error { return nil },
		processExists: func(pid int) bool {
			if pid != 1234 {
				t.Fatalf("processExists pid=%d, want 1234", pid)
			}
			return exists
		},
		signalPID: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sig)
			if sig == syscall.SIGTERM {
				exists = false
			}
			return nil
		},
		signalProcessGroup: func(int, syscall.Signal) error { return nil },
		removePIDFile: func() error {
			if exists {
				t.Fatal("进程仍存在时不应删除 pid 文件")
			}
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})

	if err != nil {
		t.Fatalf("stopAllWeclawWithOps error: %v", err)
	}
	if !removed {
		t.Fatal("进程退出后应删除 pid 文件")
	}
	if len(signals) != 1 || signals[0] != syscall.SIGTERM {
		t.Fatalf("signals=%v, want only SIGTERM", signals)
	}
}

func TestStopAllWeclawKillsProcessGroupAfterGracefulTimeout(t *testing.T) {
	existsChecks := 0
	removed := false
	var pidSignals []syscall.Signal
	var groupSignals []syscall.Signal

	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) { return runtimeState{PID: 1234}, nil },
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error { return nil },
		processExists: func(int) bool {
			existsChecks++
			return existsChecks <= gracefulStopChecks+1
		},
		signalPID: func(_ int, sig syscall.Signal) error {
			pidSignals = append(pidSignals, sig)
			return nil
		},
		signalProcessGroup: func(_ int, sig syscall.Signal) error {
			groupSignals = append(groupSignals, sig)
			return nil
		},
		removePIDFile: func() error {
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})

	if err != nil {
		t.Fatalf("stopAllWeclawWithOps error: %v", err)
	}
	if !removed {
		t.Fatal("强杀后确认退出时应删除 pid 文件")
	}
	if len(pidSignals) != 2 || pidSignals[0] != syscall.SIGTERM || pidSignals[1] != syscall.SIGKILL {
		t.Fatalf("pidSignals=%v, want SIGTERM then SIGKILL", pidSignals)
	}
	if len(groupSignals) != 1 || groupSignals[0] != syscall.SIGKILL {
		t.Fatalf("groupSignals=%v, want SIGKILL", groupSignals)
	}
}

func TestStopAllWeclawKeepsPidFileWhenProcessSurvivesKill(t *testing.T) {
	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) { return runtimeState{PID: 1234}, nil },
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error { return nil },
		processExists:              func(int) bool { return true },
		signalPID:                  func(int, syscall.Signal) error { return nil },
		signalProcessGroup:         func(int, syscall.Signal) error { return nil },
		removePIDFile: func() error {
			t.Fatal("进程仍存在时不应删除 pid 文件")
			return nil
		},
		sleep: func(time.Duration) {},
	})

	if err == nil {
		t.Fatal("stopAllWeclawWithOps error = nil, want process survival error")
	}
}

func TestStopAllWeclawRemovesStalePidFile(t *testing.T) {
	removed := false
	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) { return runtimeState{PID: 1234}, nil },
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error { return nil },
		processExists:              func(int) bool { return false },
		signalPID:                  func(int, syscall.Signal) error { return errors.New("不应发送信号") },
		signalProcessGroup:         func(int, syscall.Signal) error { return errors.New("不应发送信号") },
		removePIDFile: func() error {
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})

	if err != nil {
		t.Fatalf("stopAllWeclawWithOps error: %v", err)
	}
	if !removed {
		t.Fatal("陈旧 pid 文件应被删除")
	}
}

func TestProcessExistsTreatsPermissionDeniedAsRunning(t *testing.T) {
	if !processSignalMeansExists(syscall.EPERM) {
		t.Fatal("signal 0 返回 EPERM 时说明进程存在，不应视为过期 pid")
	}
}

func TestRemovePIDFileTreatsMissingFileAsClean(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())

	if err := removePIDFile(); err != nil {
		t.Fatalf("removePIDFile error=%v，缺失 pid 文件应视为已清理", err)
	}
}

func TestStopAllWeclawDoesNotSignalWhenRuntimeLockIsFree(t *testing.T) {
	removed := false
	signaled := false
	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) { return runtimeState{PID: 1234}, nil },
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error { return nil },
		processExists:              func(int) bool { return true },
		runtimeLockBusy:            func() bool { return false },
		signalPID:                  func(int, syscall.Signal) error { signaled = true; return nil },
		signalProcessGroup: func(int, syscall.Signal) error {
			signaled = true
			return nil
		},
		removePIDFile: func() error {
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})

	if err != nil {
		t.Fatalf("stopAllWeclawWithOps error: %v", err)
	}
	if signaled {
		t.Fatal("runtime lock 已释放时不应向 pid 文件里的进程发信号")
	}
	if !removed {
		t.Fatal("runtime lock 已释放时应清理陈旧 pid 文件")
	}
}

// TestStopAndDaemonTimeoutBudgetsDoNotInvert 验证等待预算严格覆盖恢复与关闭预算。
func TestStopAndDaemonTimeoutBudgetsDoNotInvert(t *testing.T) {
	const recoveryBudget = 2 * time.Minute
	if daemonReadyTimeout <= recoveryBudget {
		t.Fatalf("daemonReadyTimeout=%s, want > recovery budget %s", daemonReadyTimeout, recoveryBudget)
	}
	if gracefulStopTimeout <= defaultRuntimeShutdownTimeout {
		t.Fatalf("gracefulStopTimeout=%s, want > shutdown timeout %s", gracefulStopTimeout, defaultRuntimeShutdownTimeout)
	}
	if got := time.Duration(gracefulStopChecks) * gracefulStopInterval; got != gracefulStopTimeout {
		t.Fatalf("graceful stop polling=%s, want %s", got, gracefulStopTimeout)
	}
}

// TestInspectProcessIdentityCurrentProcess 验证平台内核读取路径对当前进程可用，
// 测试不依赖 /bin/ps 或外部命令。
func TestInspectProcessIdentityCurrentProcess(t *testing.T) {
	info, err := inspectProcessIdentityByPID(os.Getpid())
	if err != nil {
		t.Fatalf("inspectProcessIdentityByPID: %v", err)
	}
	if info.UID != uint32(os.Geteuid()) {
		t.Fatalf("UID=%d, want %d", info.UID, os.Geteuid())
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if !sameExecutablePath(exe, info.Exe) {
		t.Fatalf("Exe=%q, want %q", info.Exe, exe)
	}
	if info.StartedAt.IsZero() || time.Since(info.StartedAt) < 0 {
		t.Fatalf("StartedAt=%s, want past process start time", info.StartedAt)
	}
}

// TestStopAllWeclawRefusesSignalWhenIdentityMismatch 验证身份核验失败时不发送
// SIGTERM、保留 pid 文件并返回可诊断错误。
func TestStopAllWeclawRefusesSignalWhenIdentityMismatch(t *testing.T) {
	wantErr := errors.New("可执行文件不匹配")
	signaled := false
	removed := false
	verifyCalls := 0
	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) {
			return runtimeState{PID: 1234, Exe: "/opt/weclaw/weclaw"}, nil
		},
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			verifyCalls++
			return processIdentityInfo{}, wantErr
		},
		processExists: func(int) bool { return true },
		signalPID: func(int, syscall.Signal) error {
			signaled = true
			return nil
		},
		signalProcessGroup: func(int, syscall.Signal) error {
			signaled = true
			return nil
		},
		removePIDFile: func() error {
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("stopAllWeclawWithOps error=%v, want identity mismatch", err)
	}
	if signaled || removed || verifyCalls != 1 {
		t.Fatalf("signaled=%t removed=%t verifyCalls=%d, want no signal and kept pid file", signaled, removed, verifyCalls)
	}
}

// TestStopAllWeclawSecondIdentityCheckBlocksSIGKILL 验证宽限期结束后重新核验身份，
// 身份变化时不再发送 SIGKILL 且保留 pid 文件。
func TestStopAllWeclawSecondIdentityCheckBlocksSIGKILL(t *testing.T) {
	wantErr := errors.New("PID 已复用")
	verifyCalls := 0
	var pidSignals []syscall.Signal
	var groupSignals []syscall.Signal
	removed := false
	err := stopAllWeclawWithOps(stopProcessOps{
		readState: func() (runtimeState, error) {
			return runtimeState{PID: 1234, Exe: "/opt/weclaw/weclaw"}, nil
		},
		verifyProcessIdentity: func(runtimeState) (processIdentityInfo, error) {
			verifyCalls++
			return processIdentityInfo{UID: uint32(os.Geteuid()), Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}, nil
		},
		verifyProcessIdentityAfter: func(runtimeState, processIdentityInfo) error {
			verifyCalls++
			return wantErr
		},
		processExists: func(int) bool { return true },
		signalPID: func(_ int, sig syscall.Signal) error {
			pidSignals = append(pidSignals, sig)
			return nil
		},
		signalProcessGroup: func(_ int, sig syscall.Signal) error {
			groupSignals = append(groupSignals, sig)
			return nil
		},
		removePIDFile: func() error {
			removed = true
			return nil
		},
		sleep: func(time.Duration) {},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("stopAllWeclawWithOps error=%v, want second identity failure", err)
	}
	if verifyCalls != 2 {
		t.Fatalf("verifyCalls=%d, want 2", verifyCalls)
	}
	if len(pidSignals) != 1 || pidSignals[0] != syscall.SIGTERM {
		t.Fatalf("pidSignals=%v, want only initial SIGTERM", pidSignals)
	}
	if len(groupSignals) != 0 || removed {
		t.Fatalf("groupSignals=%v removed=%t, want no SIGKILL and kept pid file", groupSignals, removed)
	}
}

func TestVerifyProcessIdentityMatchesKernelIdentity(t *testing.T) {
	uid := uint32(os.Geteuid())
	now := time.Now()
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", StartedAt: now}
	info := processIdentityInfo{
		UID:       uid,
		Name:      "weclaw",
		Exe:       "/opt/weclaw/weclaw",
		StartedAt: now.Add(time.Millisecond),
	}
	if err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return info, nil
	}, uid); err != nil {
		t.Fatalf("verifyProcessIdentityWith error=%v", err)
	}
}

// TestVerifyProcessIdentityKeepsLegacyPidCompatibility 验证旧版纯数字 PID 文件
// 必须读到可信的 weclaw 可执行路径，不能只凭 comm 名称放行。
func TestVerifyProcessIdentityKeepsLegacyPidCompatibility(t *testing.T) {
	uid := uint32(os.Geteuid())
	state := runtimeState{PID: 42}
	if err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Name: "weclaw", Exe: "/opt/weclaw/weclaw"}, nil
	}, uid); err != nil {
		t.Fatalf("legacy weclaw executable rejected: %v", err)
	}
	if err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Name: "weclaw-evil", Exe: "/tmp/evil"}, nil
	}, uid); err == nil {
		t.Fatal("legacy pid with unmatched executable must be rejected")
	}
	if err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Name: "weclaw"}, nil
	}, uid); err == nil {
		t.Fatal("legacy pid without readable executable path must be rejected")
	}
}

// TestVerifyProcessIdentityRejectsCommLieWithMismatchedExe 验证即使 comm 伪装成
// weclaw-*，已读到的真实可执行路径不匹配时仍必须拒绝。
func TestVerifyProcessIdentityRejectsCommLieWithMismatchedExe(t *testing.T) {
	uid := uint32(os.Geteuid())
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}
	err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{
			UID: uid, Name: "weclaw-helper", Exe: "/tmp/weclaw-helper", StartedAt: state.StartedAt,
		}, nil
	}, uid)
	if err == nil {
		t.Fatal("comm prefix must not bypass a mismatched executable path")
	}
}

// TestVerifyProcessIdentityAfterGraceRejectsPIDReuse 验证宽限期内 PID 换主时，
// 第二次强杀核验会因可执行路径或内核启动时间变化而阻断。
func TestVerifyProcessIdentityAfterGraceRejectsPIDReuse(t *testing.T) {
	uid := uint32(os.Geteuid())
	startedAt := time.Now().Add(-time.Minute)
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", KernelStartedAt: startedAt}
	first := processIdentityInfo{UID: uid, Exe: "/opt/weclaw/weclaw", StartedAt: startedAt}

	err := verifyProcessIdentityAfterGraceWith(state, first, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Exe: "/tmp/other", StartedAt: startedAt}, nil
	}, uid)
	if err == nil || !strings.Contains(err.Error(), "可执行文件") {
		t.Fatalf("changed executable error=%v, want rejection", err)
	}
	err = verifyProcessIdentityAfterGraceWith(state, first, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Exe: "/opt/weclaw/weclaw", StartedAt: startedAt.Add(time.Second)}, nil
	}, uid)
	if err == nil || !strings.Contains(err.Error(), "启动时间") {
		t.Fatalf("changed start time error=%v, want rejection", err)
	}
	if err := verifyProcessIdentityAfterGraceWith(state, first, func(int) (processIdentityInfo, error) {
		return first, nil
	}, uid); err != nil {
		t.Fatalf("unchanged identity rejected: %v", err)
	}
}

// TestKernelStartTimeLongUptimeDoesNotOverflow 验证长 uptime 的 tick 换算不再溢出 int64。
func TestKernelStartTimeLongUptimeDoesNotOverflow(t *testing.T) {
	boot := time.Unix(1700000000, 0)
	const days = 3 * 365
	const linuxClockTicks = 100
	ticks := uint64(days*24*60*60) * linuxClockTicks
	got := kernelStartTime(boot, ticks, linuxClockTicks)
	want := boot.Add(days * 24 * time.Hour)
	if !got.Equal(want) {
		t.Fatalf("kernel start=%s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

// TestVerifyProcessIdentityAcceptsSlowPreflight 验证慢预检后写出的 StartedAt
// 与内核启动时间偏差很大时，同源 KernelStartedAt 仍能让服务正常通过核验。
func TestVerifyProcessIdentityAcceptsSlowPreflight(t *testing.T) {
	uid := uint32(os.Geteuid())
	kernelStartedAt := time.Now().Add(-2 * time.Minute)
	state := runtimeState{
		PID: 42, Exe: "/opt/weclaw/weclaw",
		StartedAt: kernelStartedAt.Add(2 * time.Minute), KernelStartedAt: kernelStartedAt,
	}
	if err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Exe: state.Exe, StartedAt: kernelStartedAt}, nil
	}, uid); err != nil {
		t.Fatalf("slow preflight identity rejected: %v", err)
	}
}

func TestVerifyProcessIdentityRejectsDifferentUserAndStartTime(t *testing.T) {
	uid := uint32(os.Geteuid())
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}
	err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid + 1, Exe: state.Exe, StartedAt: state.StartedAt}, nil
	}, uid)
	if err == nil || !strings.Contains(err.Error(), "UID") {
		t.Fatalf("UID mismatch error=%v, want rejection", err)
	}
	err = verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Exe: state.Exe, StartedAt: state.StartedAt.Add(time.Minute)}, nil
	}, uid)
	if err == nil || !strings.Contains(err.Error(), "启动时间") {
		t.Fatalf("start time mismatch error=%v, want rejection", err)
	}
}

func TestVerifyProcessIdentityAcceptsReplacedBinaryDeletedSuffix(t *testing.T) {
	uid := uint32(os.Geteuid())
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", StartedAt: time.Now()}
	err := verifyProcessIdentityWith(state, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{
			UID:       uid,
			Exe:       "/opt/weclaw/weclaw (deleted)",
			StartedAt: state.StartedAt,
		}, nil
	}, uid)
	if err != nil {
		t.Fatalf("identity after replacement rejected: %v", err)
	}
}

func TestReadRuntimeStateSupportsLegacyPidFile(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	path := mustResolveWeclawFile(t, "weclaw.pid")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create weclaw dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("1234"), 0o600); err != nil {
		t.Fatalf("write legacy pid: %v", err)
	}

	state, err := readRuntimeState()

	if err != nil {
		t.Fatalf("readRuntimeState error: %v", err)
	}
	if state.PID != 1234 {
		t.Fatalf("PID=%d, want 1234", state.PID)
	}
}

func TestWriteRuntimeStatePersistsExecutableIdentity(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())

	err := writeRuntimeState(runtimeState{
		PID:       1234,
		Exe:       "/tmp/weclaw",
		Version:   "test-version",
		Mode:      "foreground",
		StartedAt: time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("writeRuntimeState error: %v", err)
	}

	state, err := readRuntimeState()
	if err != nil {
		t.Fatalf("readRuntimeState error: %v", err)
	}
	if state.PID != 1234 || state.Exe != "/tmp/weclaw" || state.Mode != "foreground" {
		t.Fatalf("state=%+v, want persisted pid/exe/mode", state)
	}
	info, err := os.Stat(mustResolveWeclawFile(t, "weclaw.pid"))
	if err != nil {
		t.Fatalf("stat runtime state: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("runtime state mode=%#o, want 0600", got)
	}
}

func TestCurrentServiceModeDetectsSystemdInvocation(t *testing.T) {
	t.Setenv(daemonChildEnv, "")
	t.Setenv("INVOCATION_ID", "test-systemd-invocation")
	if got := currentServiceMode(); got != "systemd" {
		t.Fatalf("currentServiceMode=%q, want systemd", got)
	}
}

func TestWriteRuntimeStateRejectsSymlinkAndPreservesTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	target := filepath.Join(home, "runtime-target")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, mustResolveWeclawFile(t, "weclaw.pid")); err != nil {
		t.Fatalf("create runtime state symlink: %v", err)
	}

	err := writeRuntimeState(runtimeState{PID: 1234})
	if err == nil {
		t.Error("writeRuntimeState error = nil, want symlink rejection")
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read target: %v", readErr)
	}
	if got := string(data); got != "original" {
		t.Fatalf("target=%q, want original", got)
	}
}

func TestReadRuntimeStateRejectsSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	target := filepath.Join(home, "runtime-target")
	if err := os.WriteFile(target, []byte("1234"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, mustResolveWeclawFile(t, "weclaw.pid")); err != nil {
		t.Fatalf("create runtime state symlink: %v", err)
	}

	if _, err := readRuntimeState(); err == nil {
		t.Fatal("readRuntimeState error = nil, want symlink rejection")
	}
}

func TestAcquireRuntimeLockRejectsSymlinkAndPreservesTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	target := filepath.Join(home, "lock-target")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, mustResolveWeclawFile(t, "weclaw.lock")); err != nil {
		t.Fatalf("create runtime lock symlink: %v", err)
	}

	lock, err := acquireRuntimeLock()
	if err == nil {
		if lock != nil {
			_ = lock.Close()
		}
		t.Error("acquireRuntimeLock error = nil, want symlink rejection")
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read target: %v", readErr)
	}
	if got := string(data); got != "original" {
		t.Fatalf("target=%q, want original", got)
	}
}

func TestRuntimeStateWriteFailsClosedWhenDataDirUnavailable(t *testing.T) {
	t.Setenv("WECLAW_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := config.DataDir(); err == nil {
		t.Skip("platform still resolves a home directory without HOME or USERPROFILE")
	}
	workingDir := t.TempDir()
	if err := os.Chmod(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workingDir)
	decoy := filepath.Join(workingDir, "weclaw.pid")
	if err := os.WriteFile(decoy, []byte("do-not-touch"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeRuntimeState(runtimeState{PID: 1234}); err == nil {
		t.Error("writeRuntimeState error = nil, want data-dir resolution failure")
	}
	data, err := os.ReadFile(decoy)
	if err != nil {
		t.Fatalf("read decoy: %v", err)
	}
	if got := string(data); got != "do-not-touch" {
		t.Fatalf("decoy=%q, want unchanged", got)
	}
	info, err := os.Stat(workingDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("working directory mode=%#o, want 0755", got)
	}
}

func TestRuntimeLockFailsClosedWhenDataDirUnavailable(t *testing.T) {
	t.Setenv("WECLAW_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := config.DataDir(); err == nil {
		t.Skip("platform still resolves a home directory without HOME or USERPROFILE")
	}
	workingDir := t.TempDir()
	if err := os.Chmod(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workingDir)

	lock, err := acquireRuntimeLock()
	if err == nil {
		if lock != nil {
			_ = lock.Close()
		}
		t.Error("acquireRuntimeLock error = nil, want data-dir resolution failure")
	}
	if _, statErr := os.Lstat(filepath.Join(workingDir, "weclaw.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("runtime lock created in working directory: %v", statErr)
	}
	info, statErr := os.Stat(workingDir)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("working directory mode=%#o, want 0755", got)
	}
}

func TestRemoveRuntimeStateFailsClosedWhenDataDirUnavailable(t *testing.T) {
	t.Setenv("WECLAW_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := config.DataDir(); err == nil {
		t.Skip("platform still resolves a home directory without HOME or USERPROFILE")
	}
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	decoy := filepath.Join(workingDir, "weclaw.pid")
	if err := os.WriteFile(decoy, []byte("do-not-remove"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := removeRuntimeState(); err == nil {
		t.Error("removeRuntimeState error = nil, want data-dir resolution failure")
	}
	data, err := os.ReadFile(decoy)
	if err != nil {
		t.Fatalf("read decoy: %v", err)
	}
	if got := string(data); got != "do-not-remove" {
		t.Fatalf("decoy=%q, want unchanged", got)
	}
}

func TestFeishuDedupStateFileFailsClosedWhenDataDirUnavailable(t *testing.T) {
	t.Setenv("WECLAW_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := config.DataDir(); err == nil {
		t.Skip("platform still resolves a home directory without HOME or USERPROFILE")
	}

	if path, err := feishuDedupStateFile("cli_test"); err == nil || path != "" {
		t.Fatalf("feishuDedupStateFile=(%q, %v), want empty path and data-dir error", path, err)
	}
}

func TestAcquireRuntimeLockRejectsSecondHolder(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())

	first, err := acquireRuntimeLock()
	if err != nil {
		t.Fatalf("first acquireRuntimeLock error: %v", err)
	}
	defer first.Close()

	second, err := acquireRuntimeLock()
	if err == nil {
		_ = second.Close()
		t.Fatal("second acquireRuntimeLock error = nil, want already running")
	}
	if !strings.Contains(err.Error(), "weclaw 已在运行") {
		t.Fatalf("error=%v, want running hint", err)
	}
}

func mustResolveWeclawFile(t *testing.T, name string) string {
	t.Helper()
	path, err := resolveWeclawFile(name)
	if err != nil {
		t.Fatalf("resolve WeClaw file %q: %v", name, err)
	}
	return path
}

func TestAcquireDaemonLaunchLockRejectsSecondLauncher(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())

	first, err := acquireDaemonLaunchLock()
	if err != nil {
		t.Fatalf("first acquireDaemonLaunchLock error: %v", err)
	}
	defer first.Close()

	second, err := acquireDaemonLaunchLock()
	if err == nil {
		_ = second.Close()
		t.Fatal("second acquireDaemonLaunchLock error = nil, want already starting")
	}
	if !strings.Contains(err.Error(), "weclaw 正在启动") {
		t.Fatalf("error=%v, want starting hint", err)
	}
}

func TestHandleDaemonPIDWriteFailureStopsStartedProcess(t *testing.T) {
	stopped := false
	released := false
	err := handleDaemonPIDWriteResult(errors.New("write failed"), daemonPIDWriteProcess{
		kill: func() error {
			stopped = true
			return nil
		},
		wait: func() error {
			return nil
		},
		release: func() error {
			released = true
			return nil
		},
	})

	if err == nil {
		t.Fatal("handleDaemonPIDWriteResult error = nil, want write failure")
	}
	if !stopped {
		t.Fatal("pid 写入失败时应停止已启动进程")
	}
	if released {
		t.Fatal("pid 写入失败时不应 release 失控进程")
	}
}

func TestWaitDaemonReadyPipeResults(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		go func() {
			_, _ = w.Write([]byte("ok\n"))
			_ = w.Close()
		}()
		if err := waitDaemonReadyPipe(r, 1234, time.Second); err != nil {
			t.Fatalf("waitDaemonReadyPipe error = %v, want nil", err)
		}
	})

	t.Run("error message", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		go func() {
			_, _ = w.Write([]byte("err:listen tcp 127.0.0.1:18011: address in use\n"))
			_ = w.Close()
		}()
		err = waitDaemonReadyPipe(r, 1234, time.Second)
		if err == nil || !strings.Contains(err.Error(), "address in use") {
			t.Fatalf("error = %v, want piped error detail", err)
		}
	})

	t.Run("premature EOF", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		_ = w.Close()
		err = waitDaemonReadyPipe(r, 1234, time.Second)
		if err == nil || !strings.Contains(err.Error(), "已退出") {
			t.Fatalf("error = %v, want exit hint", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		err = waitDaemonReadyPipe(r, 1234, 40*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "未在超时内完成启动") {
			t.Fatalf("error = %v, want timeout error", err)
		}
	})
}

func TestRemoveRuntimeStateIfPIDChecksOwnership(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	if err := writeRuntimeState(runtimeState{PID: 4321, Exe: "/tmp/weclaw"}); err != nil {
		t.Fatal(err)
	}
	if err := removeRuntimeStateIfPID(9999); err != nil {
		t.Fatalf("removeRuntimeStateIfPID(non-matching) = %v", err)
	}
	pid, err := readPid()
	if err != nil || pid != 4321 {
		t.Fatalf("pid=%d err=%v after non-matching cleanup, want 4321", pid, err)
	}
	if err := removeRuntimeStateIfPID(4321); err != nil {
		t.Fatalf("removeRuntimeStateIfPID(matching) = %v", err)
	}
	if _, err := readPid(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readPid after matching cleanup err = %v, want IsNotExist", err)
	}
}

// TestRunForegroundStartNotifiesDaemonReadyPipeOnLockFailure 验证薄包装入口在早期锁失败时写出管道错误。
func TestRunForegroundStartNotifiesDaemonReadyPipeOnLockFailure(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	lock, err := acquireRuntimeLock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	t.Setenv(daemonReadyFDEnv, strconv.Itoa(int(w.Fd())))
	if err := runForegroundStart(config.DefaultConfig()); err == nil {
		_ = w.Close()
		t.Fatal("runForegroundStart error=nil, want runtime lock failure")
	}
	_ = w.Close()
	line, readErr := bufio.NewReader(r).ReadString('\n')
	if readErr != nil && line == "" {
		t.Fatalf("read readiness pipe: %v", readErr)
	}
	if !strings.HasPrefix(strings.TrimSpace(line), "err:") {
		t.Fatalf("readiness line=%q, want piped error", line)
	}
}

const startSubprocessHelperEnv = "WECLAW_TEST_START_SUBPROCESS_HELPER"

// TestStartSubprocessReportsPortConflictBeforeReadyTimeout 验证前台子进程在端口冲突时
// 通过就绪管道立即返回 bind 错误，而不是等待超时。
func TestStartSubprocessReportsPortConflictBeforeReadyTimeout(t *testing.T) {
	if os.Getenv(startSubprocessHelperEnv) == "1" {
		foregroundFlag = true
		if err := runStart(startCmd, nil); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg := config.DefaultConfig()
	cfg.APIAddr = occupied.Addr().String()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	fingerprint, err := claudePreflightFingerprint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dataDir, err := config.DataDir()
	if err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestStartSubprocessReportsPortConflictBeforeReadyTimeout$")
	cmd.Env = startSubprocessEnvironment(os.Environ(), map[string]string{
		"WECLAW_HOME":            dataDir,
		startSubprocessHelperEnv: "1",
		daemonChildEnv:           "1",
		daemonClaudePreflightEnv: fingerprint,
		daemonReadyFDEnv:         "3",
	})
	cmd.ExtraFiles = []*os.File{w}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	_ = w.Close()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() {
		select {
		case <-waited:
		default:
			_ = cmd.Process.Kill()
			<-waited
		}
	})

	started := time.Now()
	waitErr := waitDaemonReadyPipe(r, cmd.Process.Pid, 10*time.Second)
	elapsed := time.Since(started)

	if waitErr == nil {
		t.Fatalf("waitDaemonReadyPipe error=nil, want bind failure; subprocess output=%q", output.String())
	}
	if !strings.Contains(waitErr.Error(), "address already in use") {
		t.Fatalf("waitDaemonReadyPipe error=%v, want address already in use; subprocess output=%q", waitErr, output.String())
	}
	if strings.Contains(waitErr.Error(), "未在超时内完成启动") {
		t.Fatalf("waitDaemonReadyPipe error=%v, want immediate bind failure", waitErr)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("waitDaemonReadyPipe elapsed=%s, want far below the readiness timeout", elapsed)
	}
	if _, err := readPid(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readPid after failed start error=%v, want no leftover pid file", err)
	}
}

func startSubprocessEnvironment(base []string, overrides map[string]string) []string {
	result := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		if strings.HasPrefix(name, "WECLAW_") {
			continue
		}
		result = append(result, entry)
	}
	for name, value := range overrides {
		result = append(result, name+"="+value)
	}
	return result
}

func TestDaemonReadyNotifierFromEnv(t *testing.T) {
	t.Setenv(daemonReadyFDEnv, "")
	if notifier := newDaemonReadyNotifierFromEnv(); notifier != nil {
		t.Fatalf("notifier=%v, want nil when env unset", notifier)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	t.Cleanup(func() { _ = w.Close() })
	notifier := &daemonReadyNotifier{file: w}
	notifier.NotifyReady()
	if err := waitDaemonReadyPipe(r, 123, time.Second); err != nil {
		t.Fatalf("waitDaemonReadyPipe after NotifyReady error = %v", err)
	}

	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rErr.Close()
	t.Cleanup(func() { _ = wErr.Close() })
	errNotifier := &daemonReadyNotifier{file: wErr}
	retErr := errors.New("bind failed\non line 2")
	errNotifier.NotifyError(&retErr)
	waitErr := waitDaemonReadyPipe(rErr, 456, time.Second)
	if waitErr == nil || !strings.Contains(waitErr.Error(), "bind failed on line 2") {
		t.Fatalf("waitErr = %v, want single-line piped error", waitErr)
	}
}

type countingCodexShutdownAgent struct {
	stops    atomic.Int32
	detaches atomic.Int32
}

func (a *countingCodexShutdownAgent) Chat(context.Context, string, string) (string, error) {
	return "", nil
}

func (a *countingCodexShutdownAgent) ResetSession(context.Context, string) (string, error) {
	return "", nil
}

func (a *countingCodexShutdownAgent) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "codex", Type: "acp", Command: "codex"}
}

func (a *countingCodexShutdownAgent) SetCwd(string) {}

func (a *countingCodexShutdownAgent) Stop() { a.stops.Add(1) }

func (a *countingCodexShutdownAgent) StopWithHostPolicy(stopHost bool) {
	if stopHost {
		a.stops.Add(1)
		return
	}
	a.detaches.Add(1)
}

func TestRuntimeShutdownDecisionDetachesClientWhenHostIsRetained(t *testing.T) {
	handler := messaging.NewHandler(nil, nil)
	codex := &countingCodexShutdownAgent{}
	handler.SetDefaultAgent("codex", codex)

	decision := &runtimeShutdownDecision{stopHost: false}
	decision.stop(handler)

	if got := codex.detaches.Load(); got != 1 {
		t.Fatalf("detach calls=%d, want one client-only detach", got)
	}
	if got := codex.stops.Load(); got != 0 {
		t.Fatalf("stop calls=%d, retained Host must not be stopped", got)
	}
}

func TestRuntimeShutdownDecisionStopsManagedHostWhenAuthorized(t *testing.T) {
	handler := messaging.NewHandler(nil, nil)
	codex := &countingCodexShutdownAgent{}
	handler.SetDefaultAgent("codex", codex)

	decision := &runtimeShutdownDecision{stopHost: true}
	decision.stop(handler)

	if got := codex.stops.Load(); got != 1 {
		t.Fatalf("stop calls=%d, want the authorized managed Host stop", got)
	}
	if got := codex.detaches.Load(); got != 0 {
		t.Fatalf("detach calls=%d, authorized stop must stop the Host", got)
	}
}

func TestRunUntilShutdownRecordsHostPolicyFromCoordination(t *testing.T) {
	tests := []struct {
		name       string
		prepareErr error
		result     messaging.RuntimeRestartResult
		wantStop   bool
	}{
		{
			name:     "committed managed stop",
			result:   messaging.RuntimeRestartResult{HostShutdown: messaging.RuntimeHostShutdownStopManaged},
			wantStop: true,
		},
		{
			name:     "retained host",
			result:   messaging.RuntimeRestartResult{HostShutdown: messaging.RuntimeHostShutdownDetachClient},
			wantStop: false,
		},
		{
			name:       "coordination failure",
			prepareErr: errors.New("host retained"),
			wantStop:   false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			decision := &runtimeShutdownDecision{stopHost: true}
			runtime := startRuntime{
				ctx: ctx, cancel: cancel,
				drain:           coordinatedShutdownStub{prepareErr: test.prepareErr, result: test.result},
				shutdownTimeout: time.Second,
				runBridgeFn:     func() error { return nil },
				shutdown:        decision,
			}
			if err := runtime.runUntilShutdown(make(chan os.Signal)); err != nil {
				t.Fatalf("runUntilShutdown: %v", err)
			}
			if decision.stopHost != test.wantStop {
				t.Fatalf("stopHost=%v, want %v", decision.stopHost, test.wantStop)
			}
		})
	}
}

// TestWriteCurrentRuntimeStateUsesKernelStartTime 验证运行态写入同源内核启动时间，
// 慢预检不会让新记录与内核启动时间产生 >5s 偏差。
func TestWriteCurrentRuntimeStateUsesKernelStartTime(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	kernel := currentProcessKernelStartedAt()
	if kernel.IsZero() {
		t.Skip("process kernel start time is unavailable in this environment")
	}
	if err := writeCurrentRuntimeState("foreground"); err != nil {
		t.Fatalf("writeCurrentRuntimeState: %v", err)
	}
	state, err := readRuntimeState()
	if err != nil {
		t.Fatalf("readRuntimeState: %v", err)
	}
	if state.KernelStartedAt.IsZero() {
		t.Fatal("runtime state must record kernel_started_at")
	}
	for name, got := range map[string]time.Time{"started_at": state.StartedAt, "kernel_started_at": state.KernelStartedAt} {
		delta := got.Sub(kernel)
		if delta < 0 {
			delta = -delta
		}
		if delta > processKernelStartTimeTolerance {
			t.Fatalf("%s=%s differs from kernel start %s", name, got.Format(time.RFC3339Nano), kernel.Format(time.RFC3339Nano))
		}
	}
}

// TestIsWeclawExecutablePathStripsDeletedSuffixAndRejectsLookalikes 验证原子替换后的
// " (deleted)" 路径仍被识别，同时拒绝仅同名开头的无关程序。
func TestIsWeclawExecutablePathStripsDeletedSuffixAndRejectsLookalikes(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/usr/local/bin/weclaw", true},
		{"/usr/local/bin/weclaw (deleted)", true},
		{"/usr/local/bin/weclaw.exe", true},
		{"/usr/local/bin/weclaw_darwin_arm64", true},
		{"/usr/local/bin/weclaw-linux-amd64", true},
		{"/usr/local/bin/weclaw_darwin_arm64 (deleted)", true},
		{"/usr/local/bin/weclaw-helper", false},
		{"/usr/local/bin/weclaw_other", false},
		{"/usr/local/bin/weclaw_evil_amd64", false},
		{"/usr/local/bin/weclaw_darwin_riscv64", false},
	}
	for _, tc := range cases {
		if got := isWeclawExecutablePath(tc.path); got != tc.want {
			t.Fatalf("isWeclawExecutablePath(%q)=%v, want %v", tc.path, got, tc.want)
		}
	}
}

// TestWriteCurrentRuntimeStateLeavesKernelStartZeroWhenUnavailable 验证内核启动时间
// 读取失败时不把 time.Now() 冒充为 KernelStartedAt。
func TestWriteCurrentRuntimeStateLeavesKernelStartZeroWhenUnavailable(t *testing.T) {
	original := inspectProcessIdentity
	inspectProcessIdentity = func(int) (processIdentityInfo, error) {
		return processIdentityInfo{}, errors.New("inspect failed")
	}
	t.Cleanup(func() { inspectProcessIdentity = original })
	t.Setenv("WECLAW_HOME", t.TempDir())

	if err := writeCurrentRuntimeState("foreground"); err != nil {
		t.Fatalf("writeCurrentRuntimeState: %v", err)
	}
	state, err := readRuntimeState()
	if err != nil {
		t.Fatalf("readRuntimeState: %v", err)
	}
	if !state.KernelStartedAt.IsZero() {
		t.Fatalf("KernelStartedAt=%s, want zero when kernel start is unavailable", state.KernelStartedAt.Format(time.RFC3339Nano))
	}
	if state.StartedAt.IsZero() {
		t.Fatal("StartedAt must fall back to a non-zero timestamp")
	}
}

// TestVerifyProcessIdentityAfterGraceRejectsTickDifference 验证 SIGKILL 前复核
// 要求内核启动时间精确相等，相邻 1 tick 的差异也会被拒绝。
func TestVerifyProcessIdentityAfterGraceRejectsTickDifference(t *testing.T) {
	uid := uint32(os.Geteuid())
	startedAt := time.Now()
	state := runtimeState{PID: 42, Exe: "/opt/weclaw/weclaw", KernelStartedAt: startedAt}
	first := processIdentityInfo{UID: uid, Exe: "/opt/weclaw/weclaw", StartedAt: startedAt}
	err := verifyProcessIdentityAfterGraceWith(state, first, func(int) (processIdentityInfo, error) {
		return processIdentityInfo{UID: uid, Exe: "/opt/weclaw/weclaw", StartedAt: startedAt.Add(10 * time.Millisecond)}, nil
	}, uid)
	if err == nil || !strings.Contains(err.Error(), "启动时间") {
		t.Fatalf("tick difference error=%v, want rejection", err)
	}
}

// TestWaitDaemonReadyPipeReturnsOnSignal 验证就绪等待可被终止信号打断，
// 而不是一直阻塞到超时。
func TestWaitDaemonReadyPipeReturnsOnSignal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- waitDaemonReadyPipeWithSignals(r, 1234, 5*time.Second, signals)
	}()
	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), syscall.SIGTERM.String()) {
			t.Fatalf("wait error=%v, want SIGTERM interruption", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waitDaemonReadyPipeWithSignals did not return after signal")
	}
}

// TestAbortDaemonStartupKillsChildAndRemovesState 验证启动失败清理会终止子进程、
// 回收等待并删除该 PID 的运行态文件。
func TestAbortDaemonStartupKillsChildAndRemovesState(t *testing.T) {
	t.Setenv("WECLAW_HOME", t.TempDir())
	cmd := exec.Command(os.Args[0], "-test.run=^TestDaemonStartupCleanupHelper$")
	cmd.Env = append(os.Environ(), "WECLAW_TEST_DAEMON_STARTUP_SLEEP=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	pid := cmd.Process.Pid
	if err := writeRuntimeState(runtimeState{PID: pid, Exe: "/tmp/weclaw", StartedAt: time.Now()}); err != nil {
		t.Fatalf("write runtime state: %v", err)
	}

	abortDaemonStartup(cmd, pid)

	if cmd.ProcessState == nil {
		t.Fatal("child process was not waited")
	}
	if _, err := readRuntimeState(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime state still present after cleanup: %v", err)
	}
}

// TestDaemonStartupCleanupHelper 在设置了环境变量时作为阻塞子进程运行。
func TestDaemonStartupCleanupHelper(t *testing.T) {
	if os.Getenv("WECLAW_TEST_DAEMON_STARTUP_SLEEP") != "1" {
		return
	}
	select {}
}

// TestNewInstalledDaemonCommandConfiguresCancel 验证独立启动器取消时先发 SIGTERM
// 并保留回收窗口。
func TestNewInstalledDaemonCommandConfiguresCancel(t *testing.T) {
	cmd := newInstalledDaemonCommand(context.Background(), "/tmp/weclaw")
	if cmd.Cancel == nil {
		t.Fatal("installed daemon command must configure Cancel")
	}
	if cmd.WaitDelay != 5*time.Second {
		t.Fatalf("WaitDelay=%s, want 5s", cmd.WaitDelay)
	}
}
