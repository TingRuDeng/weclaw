package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// piRPCStdoutClosedError 表示 Pi stdout 在客户端未关闭 stdin 时结束。
var piRPCStdoutClosedError = errors.New("Pi stdout 已关闭")

// piRPCResponseRecord 是一个命令响应；Data 保留命令专属结构。
type piRPCResponseRecord struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type piRPCCommandResult struct {
	Response piRPCResponseRecord
	Err      error
}

// piRPCCommandBroker 按命令 id 关联异步响应，并在进程退出时收敛全部等待者。
type piRPCCommandBroker struct {
	mu        sync.Mutex
	pending   map[string]chan piRPCCommandResult
	closed    bool
	closedErr error
}

func newPiRPCCommandBroker() *piRPCCommandBroker {
	return &piRPCCommandBroker{pending: make(map[string]chan piRPCCommandResult)}
}

// register 为一条命令创建一次性等待槽；broker 已关闭时立即返回退出错误。
func (b *piRPCCommandBroker) register(id string) (<-chan piRPCCommandResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, b.closedErr
	}
	ch := make(chan piRPCCommandResult, 1)
	b.pending[id] = ch
	return ch, nil
}

// resolve 把响应投递给对应等待者；未知或迟到 id 只记录诊断。
func (b *piRPCCommandBroker) resolve(response piRPCResponseRecord) {
	b.mu.Lock()
	ch, ok := b.pending[response.ID]
	if ok {
		delete(b.pending, response.ID)
	}
	b.mu.Unlock()
	if !ok {
		log.Printf("[pi_rpc] 忽略无法关联的命令响应 id=%q command=%q", response.ID, response.Command)
		return
	}
	select {
	case ch <- piRPCCommandResult{Response: response}:
	default:
	}
}

// cancel 移除等待槽；迟到的响应随后按未知 id 处理。
func (b *piRPCCommandBroker) cancel(id string) {
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
}

// close 唤醒全部挂起命令，后续注册立即失败。
func (b *piRPCCommandBroker) close(err error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.closedErr = err
	pending := b.pending
	b.pending = make(map[string]chan piRPCCommandResult)
	b.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- piRPCCommandResult{Err: err}:
		default:
		}
	}
}

// pendingCount 返回尚未完成的命令数，供空闲回收判定。
func (b *piRPCCommandBroker) pendingCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// piRPCStderrTail 只保留脱敏后的尾部诊断，不参与协议解析。
type piRPCStderrTail struct {
	mu      sync.Mutex
	buffer  []byte
	secrets []string
}

func newPiRPCStderrTail(env map[string]string) *piRPCStderrTail {
	tail := &piRPCStderrTail{}
	seen := make(map[string]struct{})
	const minSecretLength = 4
	add := func(value string) {
		if len(value) < minSecretLength {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		tail.secrets = append(tail.secrets, value)
	}
	// 继承环境只脱敏敏感 key，避免把大量无关系统变量当作替换串。
	for _, entry := range os.Environ() {
		key, value, found := strings.Cut(entry, "=")
		if found && piRPCSecretEnvKey(key) {
			add(value)
		}
	}
	// 显式注入给 Pi 的全部值都视为潜在凭据，不依赖 key 命名。
	for _, value := range env {
		if strings.TrimSpace(value) == "" {
			continue
		}
		add(value)
	}
	// 长值优先替换，避免短密钥先替换后留下可辨识片段。
	sort.SliceStable(tail.secrets, func(i, j int) bool {
		return len(tail.secrets[i]) > len(tail.secrets[j])
	})
	return tail
}

func piRPCSecretEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	return strings.Contains(upper, "TOKEN") ||
		strings.Contains(upper, "SECRET") ||
		strings.Contains(upper, "PASSWORD") ||
		strings.Contains(upper, "API_KEY") ||
		strings.Contains(upper, "APIKEY")
}

func (t *piRPCStderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buffer = append(t.buffer, p...)
	if len(t.buffer) > piRPCStderrTailBytes {
		t.buffer = append([]byte(nil), t.buffer[len(t.buffer)-piRPCStderrTailBytes:]...)
	}
	return len(p), nil
}

func (t *piRPCStderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := string(t.buffer)
	for _, secret := range t.secrets {
		text = strings.ReplaceAll(text, secret, "***")
	}
	return strings.TrimSpace(text)
}

// piRPCTransport 管理一个 Pi 子进程的严格 JSONL 传输。
// 锁序：writeMu 只串行化 stdin 写入，不覆盖读取、等待或回调。
type piRPCTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	writeMu     sync.Mutex
	writeClosed bool

	broker   *piRPCCommandBroker
	onRecord func(json.RawMessage)
	onExit   func(error)

	stderrTail  *piRPCStderrTail
	processDone chan struct{}
	exitMu      sync.Mutex
	exitErr     error
	exitOnce    sync.Once
	killed      atomic.Bool
}

// startPiRPCTransport 启动子进程并持续排空 stdout/stderr。
func startPiRPCTransport(cfg PiRPCConfig, cwd string, onRecord func(json.RawMessage), onExit func(error)) (*piRPCTransport, error) {
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		return nil, fmt.Errorf("Pi 命令为空")
	}
	args := append([]string(nil), cfg.Args...)
	sessionDir := strings.TrimSpace(cfg.SessionDir)
	if sessionDir != "" && !piRPCArgPresent(args, "--session-dir") {
		args = append(args, "--session-dir", sessionDir)
	}
	if !piRPCArgPresent(args, "--mode") {
		args = append(args, "--mode", "rpc")
	}
	spec := runAsUserSpec{User: cfg.RunAsUser, PreserveEnv: cfg.RunAsEnv}
	command, args = spec.wrapCommand(command, args)

	cmd := exec.Command(command, args...)
	cmd.Dir = cwd
	env, err := mergeEnv(os.Environ(), cfg.Env)
	if err != nil {
		return nil, err
	}
	cmd.Env = env
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 Pi stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 Pi stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 Pi stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 Pi RPC: %w", err)
	}

	transport := &piRPCTransport{
		cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr,
		broker: newPiRPCCommandBroker(), onRecord: onRecord, onExit: onExit,
		stderrTail: newPiRPCStderrTail(cfg.Env), processDone: make(chan struct{}),
	}
	go transport.readStdout()
	go transport.drainStderr()
	go transport.waitProcess()
	return transport, nil
}

func piRPCArgPresent(args []string, name string) bool {
	for _, arg := range args {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// readStdout 持续读取严格 JSONL；EOF、读错误或协议污染都会收敛全部 pending
// 命令并通知 worker。关闭 stdin 后的预期 EOF 不追加信号，异常 EOF 会清理残留进程。
func (t *piRPCTransport) readStdout() {
	reader := bufio.NewReaderSize(t.stdout, 64*1024)
	for {
		line, err := readPiRPCJSONLine(reader)
		if len(line) > 0 {
			if len(bytes.TrimSpace(line)) > 0 {
				if recordErr := t.handleRecord(append([]byte(nil), line...)); recordErr != nil {
					t.signalTerminal(recordErr)
					_ = signalProcessGroup(t.cmd, syscall.SIGKILL)
					return
				}
			}
		}
		if err != nil {
			terminalErr := error(nil)
			if errors.Is(err, io.EOF) {
				terminalErr = fmt.Errorf("Pi stdout 已关闭")
			} else {
				terminalErr = fmt.Errorf("读取 Pi stdout: %w", err)
			}
			t.signalTerminal(terminalErr)
			if !errors.Is(err, io.EOF) || !t.stdinClosed() {
				_ = signalProcessGroup(t.cmd, syscall.SIGKILL)
			}
			return
		}
	}
}

// handleRecord 解析一条 stdout 记录；非 JSON 污染或无法解析的响应属于终止
// 级协议错误，合法 parse 失败仍作为协议内诊断处理。
func (t *piRPCTransport) handleRecord(raw []byte) error {
	var head struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return fmt.Errorf("Pi stdout 包含非 JSON 记录: %w", err)
	}
	if head.Type != "response" {
		if t.onRecord != nil {
			t.onRecord(raw)
		}
		return nil
	}
	var response piRPCResponseRecord
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("Pi stdout 包含无法解析的响应: %w", err)
	}
	if strings.TrimSpace(response.ID) == "" {
		if response.Command == "parse" && !response.Success {
			log.Printf("[pi_rpc] Pi 解析命令失败: %s", response.Error)
			return nil
		}
		log.Printf("[pi_rpc] 忽略无 id 的响应 command=%q success=%v", response.Command, response.Success)
		return nil
	}
	t.broker.resolve(response)
	return nil
}

func (t *piRPCTransport) drainStderr() {
	_, _ = io.Copy(t.stderrTail, t.stderr)
}

func (t *piRPCTransport) waitProcess() {
	err := t.cmd.Wait()
	t.exitMu.Lock()
	t.exitErr = err
	t.exitMu.Unlock()
	close(t.processDone)
	reason := err
	if tail := t.stderrTail.String(); tail != "" {
		if reason != nil {
			reason = fmt.Errorf("%w; stderr: %s", reason, tail)
		} else {
			reason = fmt.Errorf("Pi stderr: %s", tail)
		}
	}
	if reason == nil {
		reason = piRPCStdoutClosedError
	}
	t.signalTerminal(reason)
}

// signalTerminal 幂等关闭 broker 并通知 worker；读取端与进程退出端共享同一通知。
func (t *piRPCTransport) signalTerminal(reason error) {
	if reason == nil {
		reason = piRPCStdoutClosedError
	}
	t.broker.close(reason)
	t.exitOnce.Do(func() {
		if t.onExit != nil {
			t.onExit(reason)
		}
	})
}

// stdinClosed 报告写入端是否已关闭，用于区分优雅关闭后的预期 EOF。
func (t *piRPCTransport) stdinClosed() bool {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return t.writeClosed
}

// writeJSON 在 writeMu 内写入一条完整 JSON 记录与 LF。
func (t *piRPCTransport) writeJSON(value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("编码 Pi 命令: %w", err)
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.writeClosed {
		return fmt.Errorf("Pi stdin 已关闭")
	}
	payload = append(payload, '\n')
	if _, err := t.stdin.Write(payload); err != nil {
		return fmt.Errorf("写入 Pi stdin: %w", err)
	}
	return nil
}

// closeStdin 幂等关闭写入端，触发 Pi 的优雅退出。
func (t *piRPCTransport) closeStdin() {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.writeClosed {
		return
	}
	t.writeClosed = true
	_ = t.stdin.Close()
}

// waitDone 等待进程退出并报告是否在超时前完成，不区分退出码。
func (t *piRPCTransport) waitDone(timeout time.Duration) bool {
	if timeout <= 0 {
		<-t.processDone
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-t.processDone:
		return true
	case <-timer.C:
		return false
	}
}

// waitExit 等待进程退出；超时返回错误但保留进程供后续信号升级。
func (t *piRPCTransport) waitExit(timeout time.Duration) error {
	if !t.waitDone(timeout) {
		return fmt.Errorf("等待 Pi 退出超时 (%s)", timeout)
	}
	if err := t.processError(); err != nil {
		return err
	}
	return nil
}

func (t *piRPCTransport) processError() error {
	t.exitMu.Lock()
	defer t.exitMu.Unlock()
	return t.exitErr
}

// terminate 先向进程组发送 SIGTERM，等待无果后再强杀。
func (t *piRPCTransport) terminate(termWait, killWait time.Duration) {
	_ = signalProcessGroup(t.cmd, syscall.SIGTERM)
	if t.waitDone(termWait) {
		return
	}
	t.killed.Store(true)
	_ = signalProcessGroup(t.cmd, syscall.SIGKILL)
	_ = t.waitDone(killWait)
}

func (t *piRPCTransport) wasKilled() bool {
	return t.killed.Load()
}
