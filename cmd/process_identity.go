package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// processStartTimeTolerance 吸收运行态写入时间与内核启动时间之间的调度延迟，
// 同时仍能识别 PID 被其它进程复用。
const (
	processStartTimeTolerance       = 5 * time.Second
	processKernelStartTimeTolerance = 10 * time.Millisecond
)

// processIdentityInfo 是停止路径需要的实时内核身份快照。
type processIdentityInfo struct {
	UID       uint32
	Name      string
	Exe       string
	StartedAt time.Time
}

// processIdentityInspector 读取指定 PID 的实时身份；测试注入该函数以避免依赖真实进程。
type processIdentityInspector func(pid int) (processIdentityInfo, error)

var inspectProcessIdentity processIdentityInspector = inspectProcessIdentityByPID

// verifyProcessIdentity 核验运行态记录仍指向当前用户拥有的同一 weclaw 进程，
// 并返回本次核验使用的实时身份快照，供宽限期后的第二次强杀核验复用。
func verifyProcessIdentity(state runtimeState) (processIdentityInfo, error) {
	return inspectAndVerifyProcessIdentity(state, inspectProcessIdentity, uint32(os.Geteuid()))
}

// verifyProcessIdentityWith 只校验运行态中存在的期望字段；旧版纯数字 PID 文件
// 缺少 Exe/StartedAt 时仍要求可读到 weclaw 可执行路径且 UID 一致。
func verifyProcessIdentityWith(
	state runtimeState,
	inspect processIdentityInspector,
	currentUID uint32,
) error {
	_, err := inspectAndVerifyProcessIdentity(state, inspect, currentUID)
	return err
}

func inspectAndVerifyProcessIdentity(
	state runtimeState,
	inspect processIdentityInspector,
	currentUID uint32,
) (processIdentityInfo, error) {
	if state.PID <= 0 {
		return processIdentityInfo{}, fmt.Errorf("运行态缺少有效 PID")
	}
	if inspect == nil {
		return processIdentityInfo{}, fmt.Errorf("缺少进程身份读取入口")
	}
	info, err := inspect(state.PID)
	if err != nil {
		return processIdentityInfo{}, fmt.Errorf("读取 pid=%d 的内核身份失败: %w", state.PID, err)
	}
	if err := verifyProcessIdentityInfo(state, info, currentUID); err != nil {
		return processIdentityInfo{}, err
	}
	return info, nil
}

func verifyProcessIdentityInfo(state runtimeState, info processIdentityInfo, currentUID uint32) error {
	if info.UID != currentUID {
		return fmt.Errorf("pid=%d 属于 UID %d，当前用户 UID 为 %d", state.PID, info.UID, currentUID)
	}
	expectedExe := strings.TrimSpace(state.Exe)
	actualExe := strings.TrimSpace(info.Exe)
	if expectedExe != "" {
		if actualExe == "" {
			return fmt.Errorf("运行态期望可执行文件 %s，但无法读取 pid=%d 的可执行文件路径", expectedExe, state.PID)
		}
		if !sameExecutablePath(expectedExe, actualExe) {
			return fmt.Errorf("运行态期望可执行文件 %s，但 pid=%d 实际为 %s", expectedExe, state.PID, actualExe)
		}
	} else if actualExe == "" || !isWeclawExecutablePath(actualExe) {
		// 旧版纯数字 PID 缺少期望路径时，必须读到可信的 weclaw 可执行路径；
		// comm 名称前缀不能单独作为放行依据。
		return fmt.Errorf("旧版运行态缺少可执行文件，但 pid=%d 的可执行路径 %q 不属于 weclaw", state.PID, actualExe)
	}
	if !state.KernelStartedAt.IsZero() {
		if info.StartedAt.IsZero() {
			return fmt.Errorf("运行态期望内核启动时间 %s，但无法读取 pid=%d 的启动时间", state.KernelStartedAt.Format(time.RFC3339Nano), state.PID)
		}
		delta := info.StartedAt.Sub(state.KernelStartedAt)
		if delta < 0 {
			delta = -delta
		}
		if delta > processKernelStartTimeTolerance {
			return fmt.Errorf("运行态内核启动时间 %s 与 pid=%d 实际启动时间 %s 不一致",
				state.KernelStartedAt.Format(time.RFC3339Nano), state.PID, info.StartedAt.Format(time.RFC3339Nano))
		}
	} else if !state.StartedAt.IsZero() {
		if info.StartedAt.IsZero() {
			return fmt.Errorf("运行态期望启动时间 %s，但无法读取 pid=%d 的启动时间", state.StartedAt.Format(time.RFC3339Nano), state.PID)
		}
		delta := info.StartedAt.Sub(state.StartedAt)
		if delta < 0 {
			delta = -delta
		}
		if delta > processStartTimeTolerance {
			return fmt.Errorf("运行态启动时间 %s 与 pid=%d 实际启动时间 %s 相差过大",
				state.StartedAt.Format(time.RFC3339Nano), state.PID, info.StartedAt.Format(time.RFC3339Nano))
		}
	}
	return nil
}

// verifyProcessIdentityAfterGrace 在 SIGKILL 前复核实时身份仍与首次快照一致。
func verifyProcessIdentityAfterGrace(state runtimeState, first processIdentityInfo) error {
	return verifyProcessIdentityAfterGraceWith(state, first, inspectProcessIdentity, uint32(os.Geteuid()))
}

func verifyProcessIdentityAfterGraceWith(
	state runtimeState,
	first processIdentityInfo,
	inspect processIdentityInspector,
	currentUID uint32,
) error {
	if inspect == nil {
		return fmt.Errorf("缺少进程身份读取入口")
	}
	info, err := inspect(state.PID)
	if err != nil {
		return fmt.Errorf("读取 pid=%d 的内核身份失败: %w", state.PID, err)
	}
	if info.UID != currentUID || info.UID != first.UID {
		return fmt.Errorf("pid=%d 的 UID 在宽限期内从 %d 变为 %d", state.PID, first.UID, info.UID)
	}
	if !sameExecutablePath(first.Exe, info.Exe) {
		return fmt.Errorf("pid=%d 的可执行文件在宽限期内从 %q 变为 %q", state.PID, first.Exe, info.Exe)
	}
	if first.StartedAt.IsZero() || info.StartedAt.IsZero() {
		return fmt.Errorf("pid=%d 缺少可比较的内核启动时间", state.PID)
	}
	if !info.StartedAt.Equal(first.StartedAt) {
		return fmt.Errorf("pid=%d 的内核启动时间在宽限期内从 %s 变为 %s",
			state.PID, first.StartedAt.Format(time.RFC3339Nano), info.StartedAt.Format(time.RFC3339Nano))
	}
	return verifyProcessIdentityInfo(state, info, currentUID)
}

// kernelStartTime 先除后乘换算 tick，避免长 uptime 的 tick 值乘以纳秒数溢出 int64。
func kernelStartTime(bootTime time.Time, ticks uint64, ticksPerSecond uint64) time.Time {
	if ticksPerSecond == 0 {
		return bootTime
	}
	seconds := ticks / ticksPerSecond
	remainder := ticks % ticksPerSecond
	offset := time.Duration(seconds)*time.Second +
		time.Duration(remainder)*(time.Second/time.Duration(ticksPerSecond))
	return bootTime.Add(offset)
}

// currentProcessKernelStartedAt 读取当前进程的内核启动时间；读取失败时返回零值。
func currentProcessKernelStartedAt() time.Time {
	info, err := inspectProcessIdentity(os.Getpid())
	if err != nil || info.StartedAt.IsZero() {
		return time.Time{}
	}
	return info.StartedAt
}

// sameExecutablePath 解析两侧符号链接并移除 Linux 在二进制被替换后追加的
// " (deleted)" 后缀，使更新替换后仍能识别仍在运行的旧进程。
func sameExecutablePath(expected string, actual string) bool {
	expected = trimDeletedExecutableSuffix(strings.TrimSpace(expected))
	actual = trimDeletedExecutableSuffix(strings.TrimSpace(actual))
	if expected == "" || actual == "" {
		return false
	}
	if resolved, err := resolveSymlink(expected); err == nil {
		expected = resolved
	}
	if resolved, err := resolveSymlink(actual); err == nil {
		actual = resolved
	}
	return filepath.Clean(expected) == filepath.Clean(actual)
}

func trimDeletedExecutableSuffix(path string) string {
	const suffix = " (deleted)"
	if strings.HasSuffix(path, suffix) {
		return strings.TrimSuffix(path, suffix)
	}
	return path
}

func isWeclawProcessIdentity(info processIdentityInfo) bool {
	return isWeclawExecutablePath(info.Exe) || isWeclawProcessName(info.Name)
}

// isWeclawExecutablePath 接受正式安装的 weclaw 及明确的发布产物名；
// 先剥离 Linux 原子替换后的 " (deleted)" 后缀再取 basename。
func isWeclawExecutablePath(path string) bool {
	path = trimDeletedExecutableSuffix(strings.TrimSpace(path))
	base := strings.ToLower(filepath.Base(path))
	base = strings.TrimSuffix(base, ".exe")
	return base == "weclaw" || isWeclawReleaseName(base)
}

// isWeclawReleaseName 只接受 weclaw_<os>_<arch> / weclaw-<os>-<arch>。
func isWeclawReleaseName(base string) bool {
	for _, separator := range []string{"_", "-"} {
		parts := strings.Split(base, separator)
		if len(parts) != 3 || parts[0] != "weclaw" {
			continue
		}
		if (parts[1] == "darwin" || parts[1] == "linux") && (parts[2] == "arm64" || parts[2] == "amd64") {
			return true
		}
	}
	return false
}

// isWeclawProcessName 只接受 weclaw 或明确的发布产物名，拒绝任意同名开头程序。
func isWeclawProcessName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimSuffix(name, ".exe")
	return name == "weclaw" || isWeclawReleaseName(name)
}
