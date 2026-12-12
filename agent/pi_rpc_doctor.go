package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	piRPCDoctorResponseTimeout = 20 * time.Second
	piRPCDoctorExitTimeout     = 5 * time.Second
)

// ProbePiRPC 以 `--mode rpc --no-session` 启动配置命令，发送 get_state，
// 验证 stdout 全部是合法 JSONL、响应成功，并通过关闭 stdin 确认优雅退出。
func ProbePiRPC(ctx context.Context, cfg PiRPCConfig) error {
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		return fmt.Errorf("Pi 命令为空")
	}
	workspace := strings.TrimSpace(cfg.Cwd)
	if workspace == "" {
		workspace = defaultWorkspace()
	}
	if err := checkPiRPCDoctorDir(workspace, "workspace", true); err != nil {
		return err
	}
	root, err := ResolvePiSessionRoot(cfg.SessionDir)
	if err != nil {
		return err
	}
	if err := checkPiRPCDoctorDir(root, "session root", false); err != nil {
		return err
	}

	args := append([]string(nil), cfg.Args...)
	if !piRPCArgPresent(args, "--mode") {
		args = append(args, "--mode", "rpc")
	}
	if !piRPCArgPresent(args, "--no-session") {
		args = append(args, "--no-session")
	}
	spec := runAsUserSpec{User: cfg.RunAsUser, PreserveEnv: cfg.RunAsEnv}
	command, args = spec.wrapCommand(command, args)
	cmd := exec.Command(command, args...)
	cmd.Dir = workspace
	env, err := mergeEnv(os.Environ(), cfg.Env)
	if err != nil {
		return err
	}
	cmd.Env = env
	configureProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("创建 Pi 探针 stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("创建 Pi 探针 stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("创建 Pi 探针 stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 Pi 探针: %w", err)
	}
	tail := newPiRPCStderrTail(cfg.Env)
	go func() { _, _ = io.Copy(tail, stderr) }()
	if _, err := fmt.Fprint(stdin, `{"id":"doctor","type":"get_state"}`+"\n"); err != nil {
		_ = signalProcessGroup(cmd, syscall.SIGKILL)
		return fmt.Errorf("写入 Pi 探针 get_state: %w", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	finished := false
	defer func() {
		if finished {
			return
		}
		_ = stdin.Close()
		_ = signalProcessGroup(cmd, syscall.SIGKILL)
	}()

	probeCtx, cancel := context.WithTimeout(ctx, piRPCDoctorResponseTimeout)
	defer cancel()
	responseReady := make(chan error, 1)
	readerDone := make(chan error, 1)
	go func() {
		readerDone <- readPiRPCDoctorResponse(stdout, responseReady, func() {
			_ = stdin.Close()
		})
	}()
	select {
	case err := <-responseReady:
		if err != nil {
			return err
		}
	case err := <-readerDone:
		finished = true
		if err == nil {
			return nil
		}
		return fmt.Errorf("%w%s", err, piRPCDoctorDiagnosticSuffix(tail.String()))
	case err := <-waitCh:
		finished = true
		return fmt.Errorf("Pi 在 get_state 前退出: %v%s", err, piRPCDoctorDiagnosticSuffix(tail.String()))
	case <-probeCtx.Done():
		return fmt.Errorf("等待 Pi get_state 响应: %w%s", probeCtx.Err(), piRPCDoctorDiagnosticSuffix(tail.String()))
	}

	select {
	case err := <-readerDone:
		finished = true
		if err != nil {
			return fmt.Errorf("%w%s", err, piRPCDoctorDiagnosticSuffix(tail.String()))
		}
	case <-probeCtx.Done():
		_ = signalProcessGroup(cmd, syscall.SIGKILL)
		<-waitCh
		finished = true
		return fmt.Errorf("等待 Pi 优雅退出: %w", probeCtx.Err())
	case <-time.After(piRPCDoctorExitTimeout):
		_ = signalProcessGroup(cmd, syscall.SIGTERM)
		exitTimer := time.NewTimer(2 * time.Second)
		defer exitTimer.Stop()
		select {
		case err := <-readerDone:
			finished = true
			if err != nil {
				return fmt.Errorf("Pi 收到 SIGTERM 后 stdout 异常: %w", err)
			}
		case <-exitTimer.C:
			_ = signalProcessGroup(cmd, syscall.SIGKILL)
			<-waitCh
			finished = true
			return fmt.Errorf("Pi 未在 stdin EOF 后优雅退出")
		}
	}
	select {
	case err := <-waitCh:
		finished = true
		if err != nil {
			return fmt.Errorf("Pi 退出失败: %v%s", err, piRPCDoctorDiagnosticSuffix(tail.String()))
		}
		return nil
	case <-probeCtx.Done():
		_ = signalProcessGroup(cmd, syscall.SIGKILL)
		<-waitCh
		finished = true
		return fmt.Errorf("等待 Pi 进程退出: %w", probeCtx.Err())
	}
}

// checkPiRPCDoctorDir 以只读方式校验目录；session 根目录不存在时只检查父目录可读，
// 因为 Pi 会在首次会话时自行创建。
func checkPiRPCDoctorDir(path, label string, requireExists bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("Pi %s 路径为空", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) && !requireExists {
			ancestor := filepath.Dir(path)
			for {
				ancestorInfo, ancestorErr := os.Stat(ancestor)
				if ancestorErr == nil {
					if !ancestorInfo.IsDir() {
						return fmt.Errorf("Pi %s 的最近祖先不是目录: %s", label, ancestor)
					}
					if _, readErr := os.ReadDir(ancestor); readErr != nil {
						return fmt.Errorf("Pi %s 的最近可读祖先不可读: %w", label, readErr)
					}
					return nil
				}
				if !os.IsNotExist(ancestorErr) {
					return fmt.Errorf("Pi %s 路径不可读: %w", label, ancestorErr)
				}
				parent := filepath.Dir(ancestor)
				if parent == ancestor {
					return fmt.Errorf("Pi %s 路径没有可读祖先: %s", label, path)
				}
				ancestor = parent
			}
		}
		return fmt.Errorf("Pi %s 不可读: %w", label, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("Pi %s 不是目录: %s", label, path)
	}
	if _, err := os.ReadDir(path); err != nil {
		return fmt.Errorf("Pi %s 不可读: %w", label, err)
	}
	return nil
}

func piRPCDoctorDiagnosticSuffix(diagnostic string) string {
	if strings.TrimSpace(diagnostic) == "" {
		return ""
	}
	return "; stderr: " + diagnostic
}

// readPiRPCDoctorResponse 持续排空并对每一行做严格 JSONL 校验；收到成功
// get_state 后通知调用方关闭 stdin，然后读到 EOF 以确认没有后续污染。
func readPiRPCDoctorResponse(stdout io.Reader, responseReady chan<- error, onResponse func()) error {
	reader := bufio.NewReaderSize(stdout, 64*1024)
	sawResponse := false
	signalReady := func(err error) {
		if responseReady == nil {
			return
		}
		select {
		case responseReady <- err:
		default:
		}
	}
	for {
		line, err := readPiRPCJSONLine(reader)
		if len(line) > 0 {
			if len(bytes.TrimSpace(line)) == 0 {
				signalReady(fmt.Errorf("Pi 探针 stdout 包含空行，不是合法 JSONL"))
				return fmt.Errorf("Pi 探针 stdout 包含空行，不是合法 JSONL")
			}
			var record struct {
				Type    string `json:"type"`
				ID      string `json:"id"`
				Command string `json:"command"`
				Success bool   `json:"success"`
				Error   string `json:"error"`
			}
			if jsonErr := json.Unmarshal(line, &record); jsonErr != nil {
				signalReady(fmt.Errorf("Pi 探针 stdout 包含非 JSONL 污染: %w", jsonErr))
				return fmt.Errorf("Pi 探针 stdout 包含非 JSONL 污染: %w", jsonErr)
			}
			if record.Type == "response" && record.Command == "get_state" {
				if !record.Success {
					err := fmt.Errorf("Pi get_state 失败: %s", strings.TrimSpace(record.Error))
					signalReady(err)
					return err
				}
				if !sawResponse {
					sawResponse = true
					signalReady(nil)
					if onResponse != nil {
						onResponse()
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if sawResponse {
					return nil
				}
				return fmt.Errorf("Pi 在返回 get_state 响应前关闭 stdout")
			}
			return fmt.Errorf("读取 Pi 探针 stdout: %w", err)
		}
	}
}
