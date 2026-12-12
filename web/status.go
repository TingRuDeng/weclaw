package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/feishu"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/platform"
)

type platformStatus struct {
	Name               string `json:"name"`
	AccountID          string `json:"account_id,omitempty"`
	Enabled            bool   `json:"enabled"`
	CredentialsPresent bool   `json:"credentials_present"`
	AllowedUsersCount  int    `json:"allowed_users_count"`
}

type agentStatus struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	Command       string `json:"command,omitempty"`
	LocalCommand  string `json:"local_command,omitempty"`
	Model         string `json:"model,omitempty"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
}

type statusView struct {
	DaemonRunning bool             `json:"daemon_running"`
	Platforms     []platformStatus `json:"platforms"`
	Agents        []agentStatus    `json:"agents"`
}

func (s *Server) buildStatus() (statusView, error) {
	cfg, err := s.cfg.load()
	if err != nil {
		return statusView{}, fmt.Errorf("load config status: %w", err)
	}
	platforms, err := platformStatuses(cfg)
	if err != nil {
		return statusView{}, err
	}
	return statusView{
		DaemonRunning: daemonRunning(),
		Platforms:     platforms,
		Agents:        agentStatuses(cfg),
	}, nil
}

func platformStatuses(cfg *config.Config) ([]platformStatus, error) {
	wechatCfg := cfg.Platforms[string(platform.PlatformWeChat)]
	accounts, err := ilink.LoadAllCredentials()
	if err != nil {
		return nil, fmt.Errorf("load WeChat credential status: %w", err)
	}

	feishuCfg := cfg.Platforms[string(platform.PlatformFeishu)]
	wechatEnabled := false
	if wechatCfg.Enabled != nil {
		wechatEnabled = *wechatCfg.Enabled
	} else if (feishuCfg.Enabled == nil || !*feishuCfg.Enabled) && len(accounts) > 0 {
		wechatEnabled = true
	}
	statuses := []platformStatus{
		{
			Name:               string(platform.PlatformWeChat),
			Enabled:            wechatEnabled,
			CredentialsPresent: len(accounts) > 0,
			AllowedUsersCount:  len(wechatCfg.AllowedUsers),
		},
	}
	feishuStatuses, err := feishuPlatformStatuses(feishuCfg)
	if err != nil {
		return nil, err
	}
	return append(statuses, feishuStatuses...), nil
}

func feishuPlatformStatuses(feishuCfg config.PlatformConfig) ([]platformStatus, error) {
	enabled := feishuCfg.Enabled != nil && *feishuCfg.Enabled
	if len(feishuCfg.Bots) == 0 {
		return []platformStatus{{Name: string(platform.PlatformFeishu), Enabled: enabled}}, nil
	}
	statuses := make([]platformStatus, 0, len(feishuCfg.Bots))
	for _, bot := range feishuCfg.Bots {
		_, err := feishu.LoadCredentialsForBot(bot.Name)
		if err != nil && !errors.Is(err, feishu.ErrCredentialsNotFound) {
			return nil, fmt.Errorf("load Feishu bot %q credential status: %w", bot.Name, err)
		}
		statuses = append(statuses, platformStatus{
			Name:               string(platform.PlatformFeishu) + "/" + bot.Name,
			AccountID:          bot.AppID,
			Enabled:            enabled,
			CredentialsPresent: err == nil,
			AllowedUsersCount:  len(bot.AllowedUsers),
		})
	}
	return statuses, nil
}

func agentStatuses(cfg *config.Config) []agentStatus {
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]agentStatus, 0, len(names))
	for _, name := range names {
		ag := cfg.Agents[name]
		command := ag.Command
		if ag.Type == "http" {
			command = ag.Endpoint
		}
		out = append(out, agentStatus{
			Name: name, Type: ag.Type, Command: command, LocalCommand: ag.LocalCommand,
			Model: ag.Model, ThinkingLevel: ag.ThinkingLevel,
		})
	}
	return out
}

// daemonRunning 通过 pid 文件 + 信号 0 探测守护进程是否存活。
func daemonRunning() bool {
	data, err := os.ReadFile(filepath.Join(webDataDir(), "weclaw.pid"))
	if err != nil {
		return false
	}
	pid := parseRuntimePID(data)
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return processSignalMeansRunning(proc.Signal(syscall.Signal(0)))
}

func webDataDir() string {
	dir, _ := config.DataDir()
	return dir
}

func parseRuntimePID(data []byte) int {
	var state struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(data, &state) == nil && state.PID > 0 {
		return state.PID
	}
	var pid int
	_, _ = fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid)
	return pid
}

func processSignalMeansRunning(err error) bool {
	return err == nil || errors.Is(err, syscall.EPERM)
}
