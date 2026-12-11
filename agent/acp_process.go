package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	acpKillGrace      = 5 * time.Second
	acpStartupTimeout = 2 * time.Minute
)

// Start launches the ACP subprocess；并发调用会等待同一次初始化结果。
func (a *ACPAgent) Start(ctx context.Context) (err error) {
	leader, done, stopSeq := a.beginACPStart()
	if !leader {
		if done == nil {
			return nil
		}
		return a.waitACPStart(ctx, done)
	}
	// ACPAgent is a shared runtime. Once a caller becomes the startup leader,
	// cancellation of that frontend request must not tear down the Host for
	// other waiters. A fixed owner timeout (plus Stop cancellation) bounds the lifecycle.
	startupCtx, cancelStartup := context.WithTimeout(context.WithoutCancel(ctx), acpStartupTimeout)
	a.mu.Lock()
	stoppedBeforeSet := a.stopRequested != stopSeq
	if !stoppedBeforeSet {
		a.startCancel = cancelStartup
	}
	a.mu.Unlock()
	if stoppedBeforeSet {
		cancelStartup()
	}
	defer cancelStartup()
	defer func() {
		err = a.finishACPStart(err, stopSeq)
	}()
	if err := a.validateCodexLiveTestPathIsolation(); err != nil {
		return err
	}
	if err := a.applyCodexAppDaemonReusePreference(startupCtx); err != nil {
		return err
	}
	if selected, selectErr := a.tryStartCodexDesktopRuntime(startupCtx); selectErr != nil {
		return selectErr
	} else if selected {
		log.Printf("[acp] using Codex App Desktop IPC; shared app-server not started")
		return nil
	}
	if a.codexDesktopCoordination {
		a.setCodexRuntimeMode(CodexRuntimeUnknown)
	}
	for attempt := 1; attempt <= codexCompatibilityUpdateThreshold; attempt++ {
		startErr := a.startACPProcess(startupCtx)
		if startErr == nil {
			a.resetCodexCompatibilityFailures()
			return nil
		}
		retryAfterUpdate, updateErr := a.maybeAutoUpdateCodexCLI(startupCtx, startErr)
		if updateErr != nil {
			return errors.Join(startErr, updateErr)
		}
		if retryAfterUpdate {
			if err := a.startACPProcess(startupCtx); err != nil {
				return errors.Join(
					fmt.Errorf("Codex CLI 自动更新后 app-server 仍无法启动: %w", err),
					ErrCodexCLIAutoUpdateFailed,
				)
			}
			a.resetCodexCompatibilityFailures()
			return nil
		}
		if a.codexAutoUpdate != "incompatible" || !isCodexCLICompatibilityFailure(startErr) ||
			attempt == codexCompatibilityUpdateThreshold {
			return startErr
		}
		if err := a.waitCodexCompatibilityRetry(startupCtx); err != nil {
			return errors.Join(startErr, err)
		}
	}
	return fmt.Errorf("Codex app-server 启动未收敛")
}

func (a *ACPAgent) startACPProcess(ctx context.Context) error {
	pid, err := a.launchACPSubprocess(ctx)
	if err != nil {
		return err
	}
	_, err = a.initializeACPSubprocess(ctx, pid)
	if err != nil {
		return a.failACPStartup(pid, err)
	}
	if a.protocol == protocolCodexAppServer {
		a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	}
	log.Printf("[acp] initialized (pid=%d, protocol=%s)", pid, a.protocol)
	return nil
}

func (a *ACPAgent) launchACPSubprocess(ctx context.Context) (int, error) {
	if a.usesCodexSharedHost() {
		return a.launchCodexHostClient(ctx)
	}
	a.wireDispatchMu.Lock()
	defer a.wireDispatchMu.Unlock()
	a.mu.Lock()
	// A message/request context only bounds startup and individual RPCs. The
	// shared ClaudeHost must survive that frontend request and is stopped solely
	// through ACPAgent.Stop or a real process exit.
	hostCtx := context.WithoutCancel(ctx)
	cmd := exec.CommandContext(hostCtx, a.command, a.args...)
	cmd.Dir = a.cwd
	if command, cmdArgs := a.runAs.wrapCommand(a.command, a.args); command != a.command {
		cmd = exec.CommandContext(hostCtx, command, cmdArgs...)
		cmd.Dir = a.cwd
	}
	configureACPProcess(cmd)
	if len(a.env) > 0 {
		cmdEnv, err := mergeEnv(os.Environ(), a.env)
		if err != nil {
			a.mu.Unlock()
			return 0, fmt.Errorf("build acp env: %w", err)
		}
		cmd.Env = cmdEnv
	}
	a.stderr = &acpStderrWriter{prefix: "[acp-stderr]"}
	cmd.Stderr = a.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		a.mu.Unlock()
		return 0, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		a.mu.Unlock()
		return 0, fmt.Errorf("create stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		a.mu.Unlock()
		return 0, fmt.Errorf("start acp agent %s: %w", a.command, err)
	}
	a.cmd = cmd
	a.stdin = stdin
	scanner := newACPScanner(stdout)
	a.scanner = scanner
	processDone := make(chan error, 1)
	a.acpProcessDone = processDone
	a.wireEpoch++
	epoch := a.wireEpoch
	a.started = true
	pid := cmd.Process.Pid
	a.mu.Unlock()
	go a.readLoop(scanner, cmd, processDone, epoch)
	log.Printf("[acp] started subprocess (command=%s, pid=%d)", a.command, pid)
	return pid, nil
}

func (a *ACPAgent) initializeACPSubprocess(ctx context.Context, pid int) (json.RawMessage, error) {
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	log.Printf("[acp] sending initialize handshake (pid=%d, protocol=%s)...", pid, a.protocol)
	if a.protocol == protocolCodexAppServer {
		result, err := a.rpc(initCtx, "initialize", codexInitializeParams())
		if err != nil {
			return nil, err
		}
		return result, a.notify("initialized", nil)
	}
	result, err := a.rpc(initCtx, "initialize", initParams{
		ProtocolVersion: acpProtocolVersion,
		ClientCapabilities: clientCapabilities{
			FS: &fsCapabilities{ReadTextFile: true, WriteTextFile: true},
		},
	})
	if err != nil {
		return nil, err
	}
	return result, a.cacheAndValidateACPCapabilities(result)
}

func (a *ACPAgent) failACPStartup(pid int, startErr error) error {
	if a.usesCodexSharedHost() {
		connection, cmd, done := a.disconnectCodexHostClient(true)
		if connection != nil {
			_ = connection.Close()
		}
		stopCodexHostProcess(cmd, done)
		a.failRuntimeWaiters("Codex app-server startup failed")
		if stderr := a.stderrSnapshot(); stderr != nil {
			if detail := stderr.LastError(); detail != "" {
				return fmt.Errorf("agent startup failed (pid=%d): %w; stderr: %s", pid, startErr, detail)
			}
		}
		return fmt.Errorf("agent startup failed (pid=%d): %w", pid, startErr)
	}
	a.wireDispatchMu.Lock()
	a.mu.Lock()
	a.started = false
	stdin := a.stdin
	cmd := a.cmd
	processDone := a.acpProcessDone
	a.stdin = nil
	a.cmd = nil
	a.scanner = nil
	a.acpProcessDone = nil
	a.wireEpoch++
	a.mu.Unlock()
	a.wireDispatchMu.Unlock()
	stopACPProcess(stdin, cmd, processDone)
	a.failRuntimeWaiters("ACP runtime startup failed")
	if stderr := a.stderrSnapshot(); stderr != nil {
		if detail := stderr.LastError(); detail != "" {
			return fmt.Errorf("agent startup failed (pid=%d): %w; stderr: %s", pid, startErr, detail)
		}
	}
	base := strings.ToLower(filepath.Base(a.command))
	if base == "claude" {
		return fmt.Errorf("agent startup failed (pid=%d): %w; claude CLI does not support ACP directly, set type to \"cli\" or install claude-agent-acp", pid, startErr)
	}
	return fmt.Errorf("agent startup failed (pid=%d): %w", pid, startErr)
}

func (a *ACPAgent) beginACPStart() (bool, <-chan struct{}, uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting {
		return false, a.startDone, a.stopRequested
	}
	if a.started {
		return false, nil, a.stopRequested
	}
	a.starting = true
	a.startDone = make(chan struct{})
	a.startErr = nil
	return true, a.startDone, a.stopRequested
}

func (a *ACPAgent) waitACPStart(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.startErr
	}
}

func (a *ACPAgent) finishACPStart(startErr error, stopSeq uint64) error {
	a.mu.Lock()
	stoppedDuringStart := a.stopRequested != stopSeq
	a.startCancel = nil
	if stoppedDuringStart && startErr == nil {
		startErr = context.Canceled
	}
	if startErr == nil && !a.started && a.codexRuntimeMode != CodexRuntimeDesktop {
		startErr = fmt.Errorf("ACP runtime exited during startup")
	}
	needsCleanup := stoppedDuringStart && (a.started || a.stdin != nil || a.cmd != nil || a.hostCmd != nil)
	a.starting = false
	a.startErr = startErr
	done := a.startDone
	a.startDone = nil
	a.mu.Unlock()
	if needsCleanup {
		a.cleanupStartedRuntimeOnStop()
	}
	if done != nil {
		close(done)
	}
	return startErr
}

func (a *ACPAgent) cleanupStartedRuntimeOnStop() {
	if a.desktopRuntime != nil {
		_ = a.desktopRuntime.disconnect()
	}
	if a.codexRuntimeModeSnapshot() == CodexRuntimeDesktop {
		a.setCodexRuntimeMode(CodexRuntimeUnknown)
	}
	if a.usesCodexSharedHost() {
		connection, cmd, done := a.disconnectCodexHostClient(true)
		if connection != nil {
			_ = connection.Close()
		}
		stopCodexHostProcess(cmd, done)
		return
	}
	a.wireDispatchMu.Lock()
	a.mu.Lock()
	stdin := a.stdin
	cmd := a.cmd
	processDone := a.acpProcessDone
	a.started = false
	a.stdin = nil
	a.cmd = nil
	a.scanner = nil
	a.acpProcessDone = nil
	a.wireEpoch++
	a.mu.Unlock()
	a.wireDispatchMu.Unlock()
	stopACPProcess(stdin, cmd, processDone)
}

// stopACPProcess 关闭 ACP 子进程资源；启动失败和显式 Stop 都必须容忍 readLoop 已经清理状态。
func stopACPProcess(stdin io.Closer, cmd *exec.Cmd, processDone ...<-chan error) {
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		if cmd.Cancel != nil {
			_ = cmd.Cancel()
		} else {
			_ = cmd.Process.Kill()
		}
		if len(processDone) > 0 && processDone[0] != nil {
			waitForReapedACPProcess(cmd, processDone[0])
			return
		}
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		timer := time.NewTimer(acpKillGrace)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
			sweepProcessGroup(cmd)
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(acpKillGrace):
		}
	}
}

func waitForReapedACPProcess(cmd *exec.Cmd, done <-chan error) {
	timer := time.NewTimer(acpKillGrace)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		sweepProcessGroup(cmd)
		_ = cmd.Process.Kill()
	}
	select {
	case <-done:
	case <-time.After(acpKillGrace):
	}
}

// configureACPProcess 让长生命周期 ACP runtime 独立成组，Stop/ctx 取消时可回收整棵进程树。
func configureACPProcess(cmd *exec.Cmd) {
	configureProcessGroup(cmd)
	cmd.Cancel = gracefulCancel(cmd)
	cmd.WaitDelay = acpKillGrace
}

func codexInitializeParams() map[string]interface{} {
	return map[string]interface{}{
		"clientInfo": map[string]string{"name": "weclaw", "version": "0.3.0"},
		"capabilities": map[string]interface{}{
			"experimentalApi": true,
		},
	}
}

// newACPScanner 创建 ACP stdout 读取器；Codex MCP 启动状态可能输出较大的单行 JSON。
func newACPScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, acpScannerInitialBufferSize), acpScannerMaxTokenSize)
	return scanner
}

// Stop terminates the subprocess and cancels any in-flight Start.
func (a *ACPAgent) Stop() {
	a.stop(false)
}

// StopWithHostPolicy stops this Agent. When stopHost is false and the Agent
// owns a Codex shared Host client, only the local client connection is
// released; a Host retained by an outer restart transaction keeps running.
// Other ACP runtimes always stop because their process is this client's child.
func (a *ACPAgent) StopWithHostPolicy(stopHost bool) {
	a.stop(!stopHost)
}

func (a *ACPAgent) stop(keepCodexHost bool) {
	a.mu.Lock()
	a.stopRequested++
	cancelStart := a.startCancel
	var startDone <-chan struct{}
	if a.starting {
		startDone = a.startDone
	}
	a.mu.Unlock()
	if cancelStart != nil {
		cancelStart()
	}
	if startDone != nil {
		timer := time.NewTimer(acpKillGrace)
		select {
		case <-startDone:
		case <-timer.C:
		}
		timer.Stop()
	}
	if a.desktopRuntime != nil {
		_ = a.desktopRuntime.disconnect()
	}
	if a.codexRuntimeModeSnapshot() == CodexRuntimeDesktop {
		a.setCodexRuntimeMode(CodexRuntimeUnknown)
	}
	if a.usesCodexSharedHost() {
		connection, cmd, done := a.disconnectCodexHostClient(!keepCodexHost)
		if keepCodexHost {
			if connection != nil {
				_ = connection.Close()
			}
			a.failRuntimeWaiters("Codex app-server client stopped")
			return
		}
		if connection == nil && cmd == nil {
			a.failRuntimeWaiters("Codex app-server client stopped")
			return
		}
		if connection != nil {
			_ = connection.Close()
		}
		stopCodexHostProcess(cmd, done)
		a.failRuntimeWaiters("Codex app-server client stopped")
		return
	}
	a.wireDispatchMu.Lock()
	a.mu.Lock()
	if !a.started && a.stdin == nil && a.cmd == nil {
		a.mu.Unlock()
		a.wireDispatchMu.Unlock()
		a.failRuntimeWaiters("ACP runtime stopped")
		return
	}
	stdin := a.stdin
	cmd := a.cmd
	processDone := a.acpProcessDone
	a.started = false
	a.stdin = nil
	a.cmd = nil
	a.scanner = nil
	a.acpProcessDone = nil
	a.wireEpoch++
	a.mu.Unlock()
	a.wireDispatchMu.Unlock()

	stopACPProcess(stdin, cmd, processDone)
	a.failRuntimeWaiters("ACP runtime stopped")
}

// ensureStarted 确保重置会话前有可写的真实 runtime；测试桩直接走 rpcCall。
func (a *ACPAgent) ensureStarted(ctx context.Context) error {
	if a.rpcCall != nil {
		return nil
	}
	a.mu.Lock()
	started := a.started && !a.starting
	a.mu.Unlock()
	if started {
		return nil
	}
	return a.Start(ctx)
}

// isRuntimeStarted 在锁内读取 ACP 运行时状态，避免 readLoop 清理状态时并发读写。
func (a *ACPAgent) isRuntimeStarted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.started && !a.starting
}

// runtimePID 返回当前子进程 PID；运行时已退出时返回 0 供日志使用。
func (a *ACPAgent) runtimePID() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.usesCodexSharedHost() {
		if a.hostCmd == nil || a.hostCmd.Process == nil {
			return 0
		}
		return a.hostCmd.Process.Pid
	}
	if a.cmd == nil || a.cmd.Process == nil {
		return 0
	}
	return a.cmd.Process.Pid
}

// ClaudeHostStatus reports the singleton legacy ACP runtime shared by every
// Claude frontend in this WeClaw service process.
func (a *ACPAgent) ClaudeHostStatus() ClaudeHostStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	pid := 0
	if a.cmd != nil && a.cmd.Process != nil {
		pid = a.cmd.Process.Pid
	}
	return ClaudeHostStatus{
		Mode: "shared_acp_host", Started: a.started && !a.starting,
		PID: pid, Generation: a.legacyRuntimeGeneration,
	}
}
