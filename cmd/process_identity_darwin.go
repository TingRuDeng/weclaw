//go:build darwin

package cmd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// inspectProcessIdentityByPID 通过 kern.proc.pid 与 kern.procargs2 读取实时身份。
func inspectProcessIdentityByPID(pid int) (processIdentityInfo, error) {
	if pid <= 0 {
		return processIdentityInfo{}, fmt.Errorf("无效 pid %d", pid)
	}
	kinfo, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return processIdentityInfo{}, err
	}
	startedAt := time.Unix(kinfo.Proc.P_starttime.Sec, int64(kinfo.Proc.P_starttime.Usec)*1000)
	exe, err := darwinProcessExecutable(pid)
	if err != nil {
		exe = ""
	}
	return processIdentityInfo{
		UID:       kinfo.Eproc.Ucred.Uid,
		Name:      string(bytes.TrimRight(kinfo.Proc.P_comm[:], "\x00")),
		Exe:       exe,
		StartedAt: startedAt,
	}, nil
}

// darwinProcessExecutable 解析 kern.procargs2：前 4 字节为 argc，随后是可执行文件路径。
func darwinProcessExecutable(pid int) (string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", err
	}
	if len(raw) < 4 {
		return "", fmt.Errorf("kern.procargs2 返回长度不足: %d", len(raw))
	}
	if binary.LittleEndian.Uint32(raw[:4]) == 0 {
		return "", fmt.Errorf("kern.procargs2 缺少参数")
	}
	payload := raw[4:]
	end := bytes.IndexByte(payload, 0)
	if end <= 0 {
		return "", fmt.Errorf("kern.procargs2 缺少可执行文件路径")
	}
	return string(payload[:end]), nil
}
