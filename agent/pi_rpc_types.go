package agent

import (
	"context"
	"errors"
	"time"
)

// PiRPCConfig 描述一个原生 Pi RPC 后端。
// Command 为空时拒绝启动；Cwd 为空时使用 WeClaw 默认工作区。
type PiRPCConfig struct {
	Name          string
	Command       string
	Args          []string
	Cwd           string
	SessionDir    string
	Env           map[string]string
	Model         string
	ThinkingLevel string
	RunAsUser     string
	RunAsEnv      []string
	IdleTimeout   time.Duration
}

// PiRPCSessionState 是 Pi get_state 返回的当前会话投影。
type PiRPCSessionState struct {
	SessionID           string
	SessionFile         string
	SessionName         string
	Cwd                 string
	ModelProvider       string
	ModelID             string
	ModelName           string
	ThinkingLevel       string
	IsStreaming         bool
	IsCompacting        bool
	MessageCount        int
	PendingMessageCount int
}

// PiRPCSessionSummary 描述一个可从磁盘只读扫描到的历史会话。
type PiRPCSessionSummary struct {
	SessionID   string
	SessionFile string
	Cwd         string
	Name        string
	Preview     string
	UpdatedAt   time.Time
	Readable    bool
}

// PiRPCModel 是 Pi 可用模型的最小展示投影。
type PiRPCModel struct {
	Provider  string
	ID        string
	Name      string
	Reasoning bool
}

// PiRPCSessionAgent 暴露会话查询、切换、命名与压缩能力。
type PiRPCSessionAgent interface {
	PiSessionState(ctx context.Context, conversationID string) (PiRPCSessionState, error)
	NewPiSession(ctx context.Context, conversationID string) (PiRPCSessionState, error)
	SwitchPiSession(ctx context.Context, conversationID string, sessionPath string) (PiRPCSessionState, error)
	BindPiSession(conversationID string, workspaceRoot string, sessionPath string)
	ClearPiSession(conversationID string)
	ListPiSessions(workspaceRoot string) ([]PiRPCSessionSummary, error)
	RenamePiSession(ctx context.Context, conversationID string, name string) error
	CompactPiSession(ctx context.Context, conversationID string, customInstructions string) (string, error)
}

// PiRPCModelControlAgent 暴露模型与思考深度控制能力。
type PiRPCModelControlAgent interface {
	ListPiModels(ctx context.Context, conversationID string) ([]PiRPCModel, error)
	SetPiModel(ctx context.Context, conversationID string, provider string, modelID string) (PiRPCModel, error)
	ListPiThinkingLevels(ctx context.Context, conversationID string) ([]string, error)
	SetPiThinkingLevel(ctx context.Context, conversationID string, level string) error
	PiModelDefaults() (model string, thinkingLevel string)
}

// PiRPCTaskControlAgent 暴露运行中任务控制能力。
type PiRPCTaskControlAgent interface {
	SteerPi(ctx context.Context, conversationID string, input MessageInput) error
	StopPi(ctx context.Context, conversationID string) error
}

var (
	// ErrPiRPCSessionBusy 表示目标 sessionPath 正被另一个活跃 worker 写入。
	ErrPiRPCSessionBusy = errors.New("Pi 会话正由另一个任务使用")
	// ErrPiRPCWorkerUnusable 表示 worker 启动或历史会话恢复失败，当前不能写入。
	ErrPiRPCWorkerUnusable = errors.New("Pi worker 不可用")
	// ErrPiRPCInvalidSession 表示历史会话文件缺失、损坏、被符号链接替换或工作区不匹配。
	ErrPiRPCInvalidSession = errors.New("Pi 历史会话文件不可用")
)

const (
	defaultPiRPCIdleTimeout = 15 * time.Minute
	piRPCShutdownGrace      = 3 * time.Second
	piRPCWaitSettled        = 10 * time.Second
	piRPCControlTimeout     = 2 * time.Second
	maxPiRPCFrameBytes      = 16 * 1024 * 1024
	piRPCStderrTailBytes    = 4096
)
