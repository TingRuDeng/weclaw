//go:build darwin

package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	// 对应 macOS <sys/proc.h> 的进程状态与标志位。
	darwinProcStatZombie  = 5          // SZOMB
	darwinProcFlagExiting = 0x00002000 // P_WEXIT
)

func readCodexHostProcessArgs(pid int) (string, []string, error) {
	return readDarwinCodexHostProcessArgsWith(
		pid,
		func(pid int) ([]byte, error) { return unix.SysctlRaw("kern.procargs2", pid) },
		func(pid int) (*unix.KinfoProc, error) { return unix.SysctlKinfoProc("kern.proc.pid", pid) },
		func(pid int) error { return syscall.Kill(pid, 0) },
	)
}

func readDarwinCodexHostProcessArgsWith(pid int, readProcArgs func(int) ([]byte, error), readKinfo func(int) (*unix.KinfoProc, error), probeAlive func(int) error) (string, []string, error) {
	data, err := readProcArgs(pid)
	if err != nil {
		if !errors.Is(err, unix.EINVAL) || pid <= 0 {
			return "", nil, err
		}
		// macOS 对僵尸或正在退出的进程返回 EINVAL，但对跨用户/受 SIP 保护的存活进程也可能返回 EINVAL，
		// 因此只有内核状态明确证明进程已死亡时才降级为 ESRCH，其余情况保持 fail-closed。
		if darwinCodexHostProcessExited(pid, readKinfo, probeAlive) {
			return "", nil, syscall.ESRCH
		}
		return "", nil, err
	}
	if len(data) > codexHostSnapshotScanLimit {
		return "", nil, fmt.Errorf("原始参数超过 %d 字节", codexHostSnapshotScanLimit)
	}
	executable, args, _, err := parseDarwinProcessDetails(data)
	return executable, args, err
}

func darwinCodexHostProcessExited(pid int, readKinfo func(int) (*unix.KinfoProc, error), probeAlive func(int) error) bool {
	kinfo, kerr := readKinfo(pid)
	if kerr == nil && kinfo != nil {
		return kinfo.Proc.P_stat == darwinProcStatZombie || (kinfo.Proc.P_flag&darwinProcFlagExiting) != 0
	}
	if errors.Is(kerr, unix.ESRCH) || errors.Is(kerr, unix.ENOENT) {
		return true
	}
	return errors.Is(probeAlive(pid), syscall.ESRCH)
}

func parseDarwinCodexHostArgs(data []byte) ([]string, error) {
	_, args, _, err := parseDarwinProcessDetails(data)
	return args, err
}

func parseDarwinProcessArgs(data []byte) ([]string, int, error) {
	_, args, cursor, err := parseDarwinProcessDetails(data)
	return args, cursor, err
}

func parseDarwinProcessDetails(data []byte) (string, []string, int, error) {
	if len(data) < 4 {
		return "", nil, 0, fmt.Errorf("kern.procargs2 输出过短")
	}
	argc := int(binary.NativeEndian.Uint32(data[:4]))
	if argc <= 0 || argc > 1<<16 {
		return "", nil, 0, fmt.Errorf("kern.procargs2 argc=%d 无效", argc)
	}
	cursor := 4
	executableEnd := bytes.IndexByte(data[cursor:], 0)
	if executableEnd < 0 {
		return "", nil, 0, fmt.Errorf("kern.procargs2 缺少 executable 终止符")
	}
	executable := string(data[cursor : cursor+executableEnd])
	if executable == "" {
		return "", nil, 0, fmt.Errorf("kern.procargs2 executable 为空")
	}
	cursor += executableEnd + 1
	for cursor < len(data) && data[cursor] == 0 {
		cursor++
	}
	args := make([]string, 0, argc)
	for len(args) < argc {
		if cursor >= len(data) {
			return "", nil, 0, fmt.Errorf("kern.procargs2 argv 不完整")
		}
		argumentEnd := bytes.IndexByte(data[cursor:], 0)
		if argumentEnd < 0 {
			return "", nil, 0, fmt.Errorf("kern.procargs2 argv 缺少终止符")
		}
		args = append(args, string(data[cursor:cursor+argumentEnd]))
		cursor += argumentEnd + 1
	}
	return executable, args, cursor, nil
}

// parseDarwinProcessEnvironmentValue returns only the requested variable so
// callers never expose the rest of a process environment in logs or errors.
func parseDarwinProcessEnvironmentValue(data []byte, name string) (string, bool, error) {
	if name == "" || strings.ContainsAny(name, "=\x00") {
		return "", false, fmt.Errorf("invalid process environment variable name")
	}
	_, cursor, err := parseDarwinProcessArgs(data)
	if err != nil {
		return "", false, err
	}
	prefix := name + "="
	for cursor < len(data) {
		for cursor < len(data) && data[cursor] == 0 {
			cursor++
		}
		if cursor >= len(data) {
			break
		}
		entryEnd := bytes.IndexByte(data[cursor:], 0)
		if entryEnd < 0 {
			return "", false, fmt.Errorf("kern.procargs2 environment 缺少终止符")
		}
		entry := string(data[cursor : cursor+entryEnd])
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true, nil
		}
		cursor += entryEnd + 1
	}
	return "", false, nil
}
