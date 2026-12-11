//go:build linux

package cmd

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// linuxClockTicksPerSecond 是 Linux 用户态时钟频率；所有支持架构的 USER_HZ 都是 100。
const linuxClockTicksPerSecond = 100

// inspectProcessIdentityByPID 从 /proc 读取实时 UID、comm、可执行文件与启动时间。
func inspectProcessIdentityByPID(pid int) (processIdentityInfo, error) {
	if pid <= 0 {
		return processIdentityInfo{}, fmt.Errorf("无效 pid %d", pid)
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return processIdentityInfo{}, err
	}
	uid, err := linuxProcessUID(string(status))
	if err != nil {
		return processIdentityInfo{}, err
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return processIdentityInfo{}, err
	}
	name, startTicks, err := parseLinuxProcessStat(string(stat))
	if err != nil {
		return processIdentityInfo{}, err
	}
	bootTime, err := linuxBootTime()
	if err != nil {
		return processIdentityInfo{}, err
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		exe = ""
	}
	return processIdentityInfo{
		UID:       uid,
		Name:      name,
		Exe:       exe,
		StartedAt: kernelStartTime(bootTime, startTicks, linuxClockTicksPerSecond),
	}, nil
}

func linuxProcessUID(status string) (uint32, error) {
	for _, line := range strings.Split(status, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "Uid:" {
			continue
		}
		uid, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("解析进程 UID %q: %w", fields[1], err)
		}
		return uint32(uid), nil
	}
	return 0, fmt.Errorf("进程状态缺少 Uid 字段")
}

// parseLinuxProcessStat 解析 comm 之后的字段，starttime 是第 22 个字段。
func parseLinuxProcessStat(stat string) (string, uint64, error) {
	open := strings.IndexByte(stat, '(')
	close := strings.LastIndexByte(stat, ')')
	if open < 0 || close <= open {
		return "", 0, fmt.Errorf("进程 stat 格式无效")
	}
	name := stat[open+1 : close]
	fields := strings.Fields(stat[close+1:])
	const startTicksIndex = 19
	if len(fields) <= startTicksIndex {
		return "", 0, fmt.Errorf("进程 stat 缺少 starttime 字段")
	}
	startTicks, err := strconv.ParseUint(fields[startTicksIndex], 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("解析进程 starttime %q: %w", fields[startTicksIndex], err)
	}
	return name, startTicks, nil
}

func linuxBootTime() (time.Time, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "btime" {
			continue
		}
		seconds, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("解析内核启动时间 %q: %w", fields[1], err)
		}
		return time.Unix(seconds, 0), nil
	}
	return time.Time{}, fmt.Errorf("/proc/stat 缺少 btime 字段")
}
