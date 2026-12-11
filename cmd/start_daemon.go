package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/internal/securefile"
)

func resolveWeclawFile(name string) (string, error) {
	dir, err := config.DataDir()
	if err != nil {
		return "", fmt.Errorf("resolve WeClaw data directory: %w", err)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("WeClaw data directory must be absolute")
	}
	return filepath.Join(dir, name), nil
}

const (
	// gracefulStopTimeout 覆盖旧服务关闭排空、Host 协调与进程组回收，
	// 并严格大于运行时关闭超时 defaultRuntimeShutdownTimeout。
	gracefulStopTimeout  = 15 * time.Second
	gracefulStopInterval = 500 * time.Millisecond
	gracefulStopChecks   = int(gracefulStopTimeout / gracefulStopInterval)
	// daemonReadyTimeout 严格大于 start_runtime 恢复协调重启事务的 2 分钟预算，
	// 避免恢复尚未失败时父进程提前判定子进程启动超时。
	daemonReadyTimeout = 3 * time.Minute
	daemonReadyFDEnv   = "WECLAW_DAEMON_READY_FD"
)

// runDaemon 启动后台子进程；普通 start 只负责启动，不隐式停止既有服务。
func runDaemon(claudePreflightFingerprint string) error {
	if strings.TrimSpace(claudePreflightFingerprint) == "" {
		return fmt.Errorf("后台启动缺少 Claude 预检指纹")
	}
	launchLock, err := acquireDaemonLaunchLock()
	if err != nil {
		return err
	}
	defer launchLock.Close()

	runtimeLock, err := acquireRuntimeLock()
	if err != nil {
		return err
	}
	if err := runtimeLock.Close(); err != nil {
		return err
	}

	// 后台子进程 stdout/stderr 都写入统一日志文件。
	logPath, err := resolveWeclawFile("weclaw.log")
	if err != nil {
		return err
	}
	lf, err := securefile.OpenAppend(logPath)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}

	// 复用当前二进制启动真正的前台服务进程。
	exe, err := os.Executable()
	if err != nil {
		_ = lf.Close()
		return fmt.Errorf("find executable: %w", err)
	}

	readyR, readyW, err := os.Pipe()
	if err != nil {
		_ = lf.Close()
		return fmt.Errorf("create daemon readiness pipe: %w", err)
	}
	cmd := exec.Command(exe, "start", "-f")
	cmd.Env = append(daemonChildEnvironment(os.Environ(), claudePreflightFingerprint), daemonReadyFDEnv+"=3")
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.Stdout = lf
	cmd.Stderr = lf
	setSysProcAttr(cmd)

	// 就绪等待期间也捕获终止信号，避免父进程退出后留下尚未写 PID 的 start -f 子进程。
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	if err := cmd.Start(); err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		lf.Close()
		return fmt.Errorf("start daemon: %w", err)
	}
	_ = readyW.Close()

	pid := cmd.Process.Pid
	waitErr := waitDaemonReadyPipeWithSignals(readyR, pid, daemonReadyTimeout, signals)
	_ = readyR.Close()
	if waitErr != nil {
		lf.Close()
		abortDaemonStartup(cmd, pid)
		return waitErr
	}

	// 启动确认后释放子进程，避免父进程阻塞。
	if err := cmd.Process.Release(); err != nil {
		lf.Close()
		return fmt.Errorf("release daemon process: %w", err)
	}
	lf.Close()

	fmt.Printf("weclaw started in background (pid=%d)\n", pid)
	fmt.Printf("Log: %s\n", logPath)
	fmt.Printf("Stop: weclaw stop\n")
	return nil
}

func daemonChildEnvironment(base []string, claudePreflightFingerprint string) []string {
	result := make([]string, 0, len(base)+2)
	childPrefix := daemonChildEnv + "="
	preflightPrefix := daemonClaudePreflightEnv + "="
	readyPrefix := daemonReadyFDEnv + "="
	for _, entry := range base {
		if strings.HasPrefix(entry, childPrefix) || strings.HasPrefix(entry, preflightPrefix) || strings.HasPrefix(entry, readyPrefix) {
			continue
		}
		result = append(result, entry)
	}
	result = append(result,
		daemonChildEnv+"=1",
		daemonClaudePreflightEnv+"="+strings.TrimSpace(claudePreflightFingerprint),
	)
	return result
}

// waitDaemonReadyPipeWithSignals 在等待就绪时响应终止信号；收到信号后返回错误，
// 由调用方终止子进程并清理运行态。
func waitDaemonReadyPipeWithSignals(r *os.File, pid int, timeout time.Duration, signals <-chan os.Signal) error {
	if signals == nil {
		return waitDaemonReadyPipe(r, pid, timeout)
	}
	result := make(chan error, 1)
	go func() {
		result <- waitDaemonReadyPipe(r, pid, timeout)
	}()
	select {
	case err := <-result:
		return err
	case sig := <-signals:
		if sig == nil {
			return fmt.Errorf("weclaw 后台子进程 pid=%d 启动期间被中断", pid)
		}
		return fmt.Errorf("weclaw 后台子进程 pid=%d 启动期间收到 %s 信号", pid, sig)
	}
}

// abortDaemonStartup 终止启动失败的子进程、回收等待并清理它可能已写入的运行态。
func abortDaemonStartup(cmd *exec.Cmd, pid int) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if cmd != nil {
		_ = cmd.Wait()
	}
	_ = removeRuntimeStateIfPID(pid)
}

// waitDaemonReadyPipe 通过父子匿名管道等待后台子进程完成锁、PID、配置与 API 监听初始化。
func waitDaemonReadyPipe(r *os.File, pid int, timeout time.Duration) error {
	if r == nil {
		return fmt.Errorf("weclaw 后台子进程 pid=%d 缺少启动就绪管道", pid)
	}
	if timeout > 0 {
		_ = r.SetReadDeadline(time.Now().Add(timeout))
	}
	line, err := bufio.NewReader(r).ReadString('\n')
	trimmed := strings.TrimSpace(line)
	if trimmed == "ok" {
		return nil
	}
	if strings.HasPrefix(trimmed, "err:") {
		detail := strings.TrimSpace(strings.TrimPrefix(trimmed, "err:"))
		if detail == "" {
			detail = "unknown startup error"
		}
		return fmt.Errorf("weclaw 后台子进程 pid=%d 启动失败: %s", pid, detail)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("weclaw 后台子进程 pid=%d 已退出，未完成启动", pid)
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("weclaw 后台子进程 pid=%d 未在超时内完成启动", pid)
		}
		return fmt.Errorf("weclaw 后台子进程 pid=%d 读取启动状态失败: %w", pid, err)
	}
	return fmt.Errorf("weclaw 后台子进程 pid=%d 返回无效启动状态 %q", pid, trimmed)
}

type daemonReadyNotifier struct {
	file *os.File
}

func newDaemonReadyNotifierFromEnv() *daemonReadyNotifier {
	raw := strings.TrimSpace(os.Getenv(daemonReadyFDEnv))
	_ = os.Unsetenv(daemonReadyFDEnv)
	if raw == "" {
		return nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd)
	file := os.NewFile(uintptr(fd), "weclaw-daemon-ready")
	if file == nil {
		return nil
	}
	return &daemonReadyNotifier{file: file}
}

func (n *daemonReadyNotifier) NotifyReady() {
	if n == nil || n.file == nil {
		return
	}
	_, _ = n.file.Write([]byte("ok\n"))
	_ = n.file.Close()
	n.file = nil
}

func (n *daemonReadyNotifier) NotifyError(errPtr *error) {
	if n == nil || n.file == nil {
		return
	}
	msg := "startup terminated unexpectedly"
	if errPtr != nil && *errPtr != nil {
		msg = singleLineDaemonError((*errPtr).Error())
	}
	_, _ = n.file.Write([]byte("err:" + msg + "\n"))
	_ = n.file.Close()
	n.file = nil
}

func singleLineDaemonError(msg string) string {
	msg = strings.ReplaceAll(msg, "\r", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "unknown startup error"
	}
	return msg
}

type daemonPIDWriteProcess struct {
	kill    func() error
	wait    func() error
	release func() error
}

// handleDaemonPIDWriteResult 在 pid 文件写入失败时回收刚启动的进程，避免后台服务失控。
func handleDaemonPIDWriteResult(writeErr error, proc daemonPIDWriteProcess) error {
	if writeErr == nil {
		if proc.release != nil {
			return proc.release()
		}
		return nil
	}
	if proc.kill != nil {
		_ = proc.kill()
	}
	if proc.wait != nil {
		_ = proc.wait()
	}
	return fmt.Errorf("write pid file: %w", writeErr)
}

func processExists(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return processSignalMeansExists(p.Signal(syscall.Signal(0)))
}

func processSignalMeansExists(err error) bool {
	return err == nil || errors.Is(err, syscall.EPERM)
}

type stopProcessOps struct {
	readState                  func() (runtimeState, error)
	verifyProcessIdentity      func(runtimeState) (processIdentityInfo, error)
	verifyProcessIdentityAfter func(runtimeState, processIdentityInfo) error
	processExists              func(int) bool
	runtimeLockBusy            func() bool
	signalPID                  func(int, syscall.Signal) error
	signalProcessGroup         func(int, syscall.Signal) error
	removePIDFile              func() error
	sleep                      func(time.Duration)
}

func stopAllWeclaw() error {
	return stopAllWeclawWithOps(defaultStopProcessOps())
}

func defaultStopProcessOps() stopProcessOps {
	return stopProcessOps{
		readState:                  readRuntimeState,
		verifyProcessIdentity:      verifyProcessIdentity,
		verifyProcessIdentityAfter: verifyProcessIdentityAfterGrace,
		processExists:              processExists,
		runtimeLockBusy:            runtimeLockBusy,
		signalPID:                  signalPID,
		signalProcessGroup:         signalProcessGroup,
		removePIDFile:              removePIDFile,
		sleep:                      time.Sleep,
	}
}

// removePIDFile 清理运行态文件；服务进程可能已在退出 defer 中先删掉它。
func removePIDFile() error {
	path, err := resolveWeclawFile("weclaw.pid")
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// stopAllWeclawWithOps 只停止 pid 文件指向的目标，避免按命令行扫描误杀其他进程。
// SIGTERM 前与宽限期结束 SIGKILL 前都基于实时内核信息核验配置中的进程身份；
// 核验失败时不发送任何信号、保留 pid 文件并返回可诊断错误。
func stopAllWeclawWithOps(ops stopProcessOps) error {
	if ops.readState == nil {
		return fmt.Errorf("停止 weclaw 缺少运行态读取入口")
	}
	state, err := ops.readState()
	if err != nil {
		return nil
	}
	pid := state.PID
	if !ops.processExists(pid) {
		return ops.removePIDFile()
	}
	if ops.runtimeLockBusy != nil && !ops.runtimeLockBusy() {
		return ops.removePIDFile()
	}
	if ops.verifyProcessIdentity == nil {
		return fmt.Errorf("拒绝停止 weclaw pid=%d：缺少进程身份核验", pid)
	}
	verified, err := ops.verifyProcessIdentity(state)
	if err != nil {
		return fmt.Errorf("拒绝停止 weclaw pid=%d：进程身份核验失败: %w", pid, err)
	}
	_ = ops.signalPID(pid, syscall.SIGTERM)
	if waitProcessExit(pid, ops) {
		return ops.removePIDFile()
	}

	verifyAfter := ops.verifyProcessIdentityAfter
	if verifyAfter == nil {
		verifyAfter = func(state runtimeState, first processIdentityInfo) error {
			return verifyProcessIdentityAfterGrace(state, first)
		}
	}
	if err := verifyAfter(state, verified); err != nil {
		return fmt.Errorf("拒绝强制停止 weclaw pid=%d：宽限期后进程身份核验失败: %w", pid, err)
	}
	_ = ops.signalProcessGroup(pid, syscall.SIGKILL)
	_ = ops.signalPID(pid, syscall.SIGKILL)
	if waitProcessExit(pid, ops) {
		return ops.removePIDFile()
	}
	return fmt.Errorf("weclaw process pid=%d did not exit", pid)
}

// runtimeLockBusy 用运行锁确认 pid 文件是否仍指向真实 WeClaw 服务。
func runtimeLockBusy() bool {
	lock, err := acquireRuntimeLock()
	if err != nil {
		return true
	}
	_ = lock.Close()
	return false
}

func waitProcessExit(pid int, ops stopProcessOps) bool {
	for i := 0; i < gracefulStopChecks; i++ {
		ops.sleep(gracefulStopInterval)
		if !ops.processExists(pid) {
			return true
		}
	}
	return false
}

func signalPID(pid int, sig syscall.Signal) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(sig)
}
