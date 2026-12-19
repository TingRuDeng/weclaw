package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/TingRuDeng/weclaw/config"
)

// ErrAgentSessionNotBound 表示当前消息窗口尚未绑定可继续的 Agent 会话。
var ErrAgentSessionNotBound = errors.New("Agent 会话未绑定")

// AgentInfo holds metadata about an agent for logging/debugging.
type AgentInfo struct {
	Name         string // e.g. "claude-acp", "claude", "gpt-4o"
	Type         string // e.g. "acp", "cli", "http"
	Model        string // e.g. "sonnet", "gpt-4o-mini"
	Effort       string // e.g. "medium", "high"
	Command      string // binary path, e.g. "/usr/local/bin/claude-agent-acp"
	LocalCommand string // 可选本地辅助命令；Claude 仅用于账号额度查询回退
	PID          int    // subprocess PID (0 if not applicable, e.g. http agent)
}

// String returns a human-readable summary for logging.
func (i AgentInfo) String() string {
	s := fmt.Sprintf("name=%s, type=%s, model=%s, command=%s", i.Name, i.Type, i.Model, i.Command)
	if i.Effort != "" {
		s += fmt.Sprintf(", effort=%s", i.Effort)
	}
	if i.PID > 0 {
		s += fmt.Sprintf(", pid=%d", i.PID)
	}
	return s
}

// defaultWorkspace returns ~/.weclaw/workspace as the default working directory.
func defaultWorkspace() string {
	home, err := config.DataDir()
	if err != nil {
		return os.TempDir()
	}
	dir := filepath.Join(home, "workspace")
	os.MkdirAll(dir, 0o755)
	return dir
}

// mergeEnv merges extra environment variables into the base environment.
func mergeEnv(base []string, extra map[string]string) ([]string, error) {
	if len(extra) == 0 {
		return base, nil
	}

	merged := append([]string(nil), base...)
	indexByKey := make(map[string]int, len(base))
	for i, entry := range merged {
		key, _, found := strings.Cut(entry, "=")
		if !found || key == "" {
			continue
		}
		indexByKey[key] = i
	}

	newKeys := make([]string, 0, len(extra))
	for key, value := range extra {
		if key == "" || strings.Contains(key, "=") {
			return nil, fmt.Errorf("invalid env key %q", key)
		}
		entry := key + "=" + value
		if idx, ok := indexByKey[key]; ok {
			merged[idx] = entry
			continue
		}
		newKeys = append(newKeys, key)
	}

	sort.Strings(newKeys)
	for _, key := range newKeys {
		merged = append(merged, key+"="+extra[key])
	}

	return merged, nil
}

// ImageInput 描述一张已转存到本地、可直接交给 Agent 读取的图片。
// Path 指向本次消息的私有副本；Digest 使用 sha256:<hex> 格式。
type ImageInput struct {
	Path      string
	Name      string
	MIMEType  string
	SizeBytes int64
	Digest    string
}

// MessageInput 是 Agent 可选多模态能力的输入。纯文本调用继续使用 Chat，
// 只有实现 MultimodalAgent 的 Agent 才会收到图片列表。
type MessageInput struct {
	Text   string
	Images []ImageInput
}

// HasImages 返回本次输入是否包含图片。
func (m MessageInput) HasImages() bool {
	return len(m.Images) > 0
}

// IsEmpty 返回本次输入是否既无文本也无图片。
func (m MessageInput) IsEmpty() bool {
	return strings.TrimSpace(m.Text) == "" && len(m.Images) == 0
}

// FormatPathFallbackText 为不支持多模态的 Agent 生成显式路径文本。
// 文本保持原样；有图时额外列出每张图片的文件名和本地路径。
func (m MessageInput) FormatPathFallbackText() string {
	if len(m.Images) == 0 {
		return m.Text
	}
	var builder strings.Builder
	if text := strings.TrimSpace(m.Text); text != "" {
		builder.WriteString(text)
		builder.WriteString("\n\n")
	}
	if len(m.Images) == 1 {
		builder.WriteString("用户发送了一张图片，请查看并分析：\n")
	} else {
		fmt.Fprintf(&builder, "用户发送了 %d 张图片，请查看并分析：\n", len(m.Images))
	}
	for index, image := range m.Images {
		if len(m.Images) > 1 {
			fmt.Fprintf(&builder, "%d. ", index+1)
		}
		name := strings.TrimSpace(image.Name)
		if name == "" {
			name = filepath.Base(image.Path)
		}
		builder.WriteString("文件名：")
		builder.WriteString(name)
		builder.WriteString("\n本地路径：")
		builder.WriteString(image.Path)
		if index < len(m.Images)-1 {
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

// MultimodalAgent 接收纯文本与本地图片的组合输入。
type MultimodalAgent interface {
	ChatInput(ctx context.Context, conversationID string, input MessageInput) (string, error)
}

// MultimodalProgressAgent 在接收多模态输入的同时输出结构化进度事件。
type MultimodalProgressAgent interface {
	ChatInputWithProgressEvents(ctx context.Context, conversationID string, input MessageInput, onProgress func(ProgressEvent)) (string, error)
}

// Agent is the interface for AI chat agents.
type Agent interface {
	// Chat sends a message to the agent and returns the response.
	// conversationID is used to maintain conversation history per user.
	Chat(ctx context.Context, conversationID string, message string) (string, error)

	// ResetSession clears the existing session for the given conversationID and
	// starts a new one. Returns the new session ID if immediately available
	// (ACP mode), or an empty string if the ID will be assigned on next Chat
	// (CLI mode) or is not applicable (HTTP mode).
	ResetSession(ctx context.Context, conversationID string) (string, error)

	// Info returns metadata about this agent.
	Info() AgentInfo

	// SetCwd changes the working directory for subsequent operations.
	SetCwd(cwd string)
}

// CodexThreadAgent 暴露 Codex app-server 的 thread 控制能力。
type CodexThreadAgent interface {
	CurrentCodexThread(conversationID string) (string, bool)
	UseCodexThread(ctx context.Context, conversationID string, threadID string) error
	ClearCodexThread(conversationID string)
}

// CodexThreadArchiveAgent 暴露 Codex app-server 的可恢复归档能力。
type CodexThreadArchiveAgent interface {
	ArchiveCodexThread(ctx context.Context, threadID string) error
}

// CodexThreadRenameAgent 暴露 Codex app-server 的权威 thread 名称修改能力。
type CodexThreadRenameAgent interface {
	RenameCodexThread(ctx context.Context, threadID string, name string) error
}

// CodexThreadArchiveEventSource 把 app-server 的外部归档事件同步给 frontend 状态层。
type CodexThreadArchiveEventSource interface {
	SetCodexThreadArchivedHandler(handler func(threadID string))
}

// CodexThreadActivityEventSource 通知消息前端某个已绑定 thread 的
// turn 或交互状态发生变化。通知只用于唤醒持久 follower，不携带写入授权。
type CodexThreadActivityEventSource interface {
	SetCodexThreadActivityHandler(handler func(threadID string))
}

// CodexThreadMessage 表示 Codex thread 历史中的单条用户或助手可见消息。
type CodexThreadMessage struct {
	ID     string
	Role   string
	Text   string
	TurnID string
}

// CodexThreadState 描述 app-server 或 Desktop 持有的 Codex thread 当前运行态。
type CodexThreadState struct {
	ThreadID             string
	ThreadStatus         string
	Model                string
	Effort               string
	Active               bool
	ActiveTurnID         string
	LastTurnID           string
	LastTurnStatus       string
	LastTurnError        string
	WaitingOnApproval    bool
	WaitingOnUserInput   bool
	Preview              string
	LastAgentMessageText string
	RecentMessages       []CodexThreadMessage
	// LastTurnBodyLoaded 区分已完整读取的空正文和只读取元数据的状态。
	LastTurnBodyLoaded bool
}

// CodexThreadRuntimeAgent 暴露 Codex App 已运行 thread 的接管能力。
type CodexThreadRuntimeAgent interface {
	ReadCodexThreadState(ctx context.Context, conversationID string, threadID string) (CodexThreadState, error)
	WatchCodexThread(ctx context.Context, conversationID string, threadID string, onProgress func(delta string)) (string, error)
	SteerCodexThread(ctx context.Context, conversationID string, threadID string, turnID string, message string) error
	InterruptCodexThread(ctx context.Context, conversationID string, threadID string, turnID string) error
}

// CodexThreadValidationAgent verifies that the one authoritative Host can read
// a selected thread without subscribing it or loading turn history.
type CodexThreadValidationAgent interface {
	ValidateCodexThread(ctx context.Context, conversationID string, threadID string) (CodexThreadState, error)
}

// CodexThreadProgressSnapshotAgent 原子读取活动 turn 状态及当前可回放的用户可见进度。
// 消息前端可用它初始化首张任务卡，再由 watcher 继续消费同一 turn 的增量事件。
type CodexThreadProgressSnapshotAgent interface {
	ReadCodexThreadProgressSnapshot(ctx context.Context, conversationID string, threadID string) (CodexThreadState, []ProgressEvent, error)
}

// CodexThreadHistoryAgent 按受控上限读取 Codex thread 最近多轮用户/助手可见消息。
type CodexThreadHistoryAgent interface {
	ReadCodexThreadRecentMessages(ctx context.Context, conversationID string, threadID string, maxTurns int) ([]CodexThreadMessage, error)
}

// CodexStructuredThreadRuntimeAgent 为已运行的 Codex turn 提供结构化观察事件。
type CodexStructuredThreadRuntimeAgent interface {
	WatchCodexThreadEvents(ctx context.Context, conversationID string, threadID string, onProgress func(ProgressEvent)) (string, error)
}

// CodexExpectedThreadRuntimeAgent 在建立观察器时固定目标 turn，防止 observer
// 启动前发生 turn rollover 后把新任务写入旧任务的幂等投递槽。
type CodexExpectedThreadRuntimeAgent interface {
	WatchCodexThreadForTurn(ctx context.Context, conversationID string, threadID string, turnID string, onProgress func(string)) (string, error)
}

// CodexExpectedStructuredThreadRuntimeAgent 是带结构化进度的目标 turn 观察能力。
type CodexExpectedStructuredThreadRuntimeAgent interface {
	WatchCodexThreadEventsForTurn(ctx context.Context, conversationID string, threadID string, turnID string, onProgress func(ProgressEvent)) (string, error)
}

// CodexThreadObserverReady identifies the exact Host generation and turn whose
// history watermark has been established before live event consumption starts.
type CodexThreadObserverReady struct {
	ThreadID          string
	TurnID            string
	RuntimeGeneration uint64
}

// CodexReadyExpectedStructuredThreadRuntimeAgent exposes an explicit readiness
// handshake for durable message frontends. Returning an error from onReady
// detaches the newly registered observer before it can project stale events.
type CodexReadyExpectedStructuredThreadRuntimeAgent interface {
	WatchCodexThreadEventsForTurnReady(
		ctx context.Context,
		conversationID string,
		threadID string,
		turnID string,
		onReady func(CodexThreadObserverReady) error,
		onProgress func(ProgressEvent),
	) (string, error)
}

// ConversationWorkspaceAgent 允许 Agent 为单个 conversation 固定工作目录。
type ConversationWorkspaceAgent interface {
	SetConversationCwd(conversationID string, cwd string)
}

// ClaudeSession 描述 Claude ACP 返回的一个可恢复会话。
type ClaudeSession struct {
	ID        string
	Cwd       string
	Title     string
	UpdatedAt string
	Config    ClaudeSessionConfig
}

// ClaudeSessionConfig 描述 Claude session 当前模型与推理强度。
type ClaudeSessionConfig struct {
	Model  string
	Effort string
}

// ClaudeSessionCatalogAgent 暴露 Claude ACP 的会话目录能力。
type ClaudeSessionCatalogAgent interface {
	ListClaudeSessions(ctx context.Context) ([]ClaudeSession, error)
}

// ClaudeSessionAgent 暴露 Claude session 的绑定与清理能力。
type ClaudeSessionAgent interface {
	CurrentClaudeSession(conversationID string) (string, bool)
	UseClaudeSession(ctx context.Context, conversationID string, sessionID string) error
	ClearClaudeSession(conversationID string)
}

// ClaudeSessionRenameAgent 通过当前共享 ClaudeHost 修改权威 session 名称。
type ClaudeSessionRenameAgent interface {
	RenameClaudeSession(ctx context.Context, sessionID string, name string) error
}

// ClaudeHostStatus describes the one process-resident ACP host shared by all
// WeClaw frontends. Bindings are frontend state; the host lifecycle is not.
type ClaudeHostStatus struct {
	Mode       string
	Started    bool
	PID        int
	Generation uint64
}

// ClaudeHostRuntimeAgent exposes the shared host lifecycle without granting a
// frontend permission to start an independent writer.
type ClaudeHostRuntimeAgent interface {
	ClaudeHostStatus() ClaudeHostStatus
}

// ClaudeSessionConfigUpdate 描述一次当前 Claude session 配置更新。
type ClaudeSessionConfigUpdate struct {
	ConversationID string
	Model          string
	Effort         string
}

// ClaudeSessionConfigAgent 暴露 Claude session 配置查询和更新能力。
type ClaudeSessionConfigAgent interface {
	ClaudeSessionConfig(conversationID string) (ClaudeSessionConfig, bool)
	SetClaudeSessionConfig(ctx context.Context, update ClaudeSessionConfigUpdate) error
}

// ACPSessionEntry 描述标准 ACP session/list 返回的一条会话目录记录。
// ProtocolCwd 保留服务端原始 cwd（Agy 可能已百分号编码），用于原样回传
// session/resume；LocalCwd 是解码后的本地路径，用于展示与工作区匹配。
type ACPSessionEntry struct {
	ID          string
	ProtocolCwd string
	LocalCwd    string
	Title       string
	UpdatedAt   string
}

// AgyACPSessionAgent 暴露 Agy ACP 的会话目录与绑定能力。
type AgyACPSessionAgent interface {
	IsAgyACP() bool
	ListAgySessions(ctx context.Context) ([]ACPSessionEntry, error)
	UseAgySession(ctx context.Context, conversationID string, sessionID string) error
	CurrentAgySession(conversationID string) (string, bool)
	ClearAgySession(conversationID string)
	NewAgySession(ctx context.Context, conversationID string, localCwd string) (string, error)
}

// AgyACPSessionHistoryAgent 通过标准 ACP session/load 绑定会话并返回最新已落盘答复。
type AgyACPSessionHistoryAgent interface {
	UseAgySessionWithLatestReply(ctx context.Context, conversationID string, sessionID string) (string, error)
}

// AgyLoadedMessage 表示 Agy session/load 回放得到的一条用户或助手消息。
type AgyLoadedMessage struct {
	Role string
	Text string
}

// AgyLoadedHistory 表示有界近期消息回放结果；HistoryComplete 恒为 false，
// 因为标准 ACP session/load 不承诺提供完整历史，控制面只使用末尾有界窗口。
type AgyLoadedHistory struct {
	Messages        []AgyLoadedMessage
	LatestReply     string
	HistoryComplete bool
}

// AgyACPSessionRecentHistoryAgent 通过标准 ACP session/load 绑定会话并返回有界近期消息。
type AgyACPSessionRecentHistoryAgent interface {
	UseAgySessionWithRecentMessages(ctx context.Context, conversationID string, sessionID string) (AgyLoadedHistory, error)
}

// AgyACPSessionRestoreAgent 供分片 2 在重启后恢复 pending_resume 绑定。
type AgyACPSessionRestoreAgent interface {
	RestoreAgySessionBinding(conversationID string, sessionID string, protocolCwd string) error
}

// AgyACPSessionRefreshAgent 暴露 Agy 会话在当前受管 ACP runtime 中的加载态与受控刷新。
type AgyACPSessionRefreshAgent interface {
	IsAgySessionLoadedInRuntime(sessionID string) bool
	RefreshAgySession(ctx context.Context, conversationID string, sessionID string) error
}

// AgyModelStatus 表示后续新建 Agy ACP session 使用的显式默认配置。
type AgyModelStatus struct {
	Model  string
	Effort string
}

// AgyModel 表示 Agy session configOptions 公布的一个模型选项。
type AgyModel struct {
	ID            string
	Name          string
	Description   string
	EffortOptions []string
}

// AgyConfigChoice 描述一个 configOptions 选项值及其展示信息。
type AgyConfigChoice struct {
	Value       string
	Name        string
	Description string
}

// AgySessionConfig 是当前绑定 Agy session 的只读配置快照。
type AgySessionConfig struct {
	Model         string
	Effort        string
	Mode          string
	ModelOptions  []string
	EffortOptions []string
	ModeOptions   []string
	// Choices 保留 configOptions 公布的展示名与说明，兼容旧调用方只读取选项值。
	ModelChoices  []AgyConfigChoice
	EffortChoices []AgyConfigChoice
	ModeChoices   []AgyConfigChoice
}

// AgySessionConfigUpdate 只更新当前绑定 session 的模型、思考强度与模式。
type AgySessionConfigUpdate struct {
	ConversationID string
	Model          string
	Effort         string
	Mode           string
}

// AgyACPModelAgent 暴露 Agy 的模型与 session configOptions 控制能力。
type AgyACPModelAgent interface {
	AgyModelStatus() AgyModelStatus
	SetAgyModel(model string, effort string)
	ResetAgyModel()
	ListAgyModels(ctx context.Context) ([]AgyModel, error)
	AgySessionConfig(conversationID string) (AgySessionConfig, bool)
	SetAgySessionConfig(ctx context.Context, update AgySessionConfigUpdate) error
}

// ClaudeModelStatus 表示当前 WeClaw 传给 Claude Code 的模型配置。
type ClaudeModelStatus struct {
	Model  string
	Effort string
}

// ClaudeModel 表示 Claude Code 可展示的一个模型选项。
type ClaudeModel struct {
	ID            string
	Name          string
	Alias         string
	Description   string
	EffortOptions []string
}

// ClaudeModelAgent 暴露 Claude Code 的模型配置查询能力。
type ClaudeModelAgent interface {
	ClaudeModelStatus() ClaudeModelStatus
	ListClaudeModels(ctx context.Context) ([]ClaudeModel, error)
}

// ClaudeModelControlAgent 暴露 Claude 运行时模型和推理强度切换能力。
type ClaudeModelControlAgent interface {
	ClaudeModelAgent
	SetClaudeModel(model string, effort string)
}

// ClaudeModelResetAgent 清除后续新建 Claude session 的显式默认配置。
type ClaudeModelResetAgent interface {
	ResetClaudeModel()
}

// ClaudeQuota 表示 Claude Code 登录账号的额度快照。
type ClaudeQuota struct {
	SubscriptionType    string
	RateLimitsAvailable bool
	Limits              []ClaudeRateLimit
	ExtraUsage          *ClaudeExtraUsage
}

// ClaudeRateLimit 表示一个 Claude 订阅额度窗口。
type ClaudeRateLimit struct {
	ID          string
	Name        string
	UsedPercent *float64
	ResetsAt    string
}

// ClaudeExtraUsage 表示 Claude 订阅的额外用量状态。
type ClaudeExtraUsage struct {
	Enabled      bool
	UsedPercent  *float64
	MonthlyLimit *float64
	UsedCredits  *float64
	Currency     string
}

// ClaudeQuotaAgent 暴露 Claude Code 登录账号的额度查询能力。
type ClaudeQuotaAgent interface {
	ReadClaudeQuota(ctx context.Context) (ClaudeQuota, error)
}

const (
	// CodexServiceTierFast 是当前 model/list 为用户可见 Fast 档返回的规范 ID。
	CodexServiceTierFast     = "priority"
	CodexServiceTierStandard = "default"
)

// CodexModelStatus 表示当前 WeClaw 传给新建 Codex thread 的默认配置。
type CodexModelStatus struct {
	Model       string
	Effort      string
	ServiceTier string
}

// CodexServiceTier 表示 Codex model/list 返回的一个速度档位。
type CodexServiceTier struct {
	ID          string
	Name        string
	Description string
}

// CodexModel 表示 Codex app-server 暴露的一个可用模型。
type CodexModel struct {
	ID            string
	Name          string
	EffortOptions []string
	ServiceTiers  []CodexServiceTier
	Default       bool
}

// CodexModelAgent 暴露 Codex app-server 的模型查询能力。
type CodexModelAgent interface {
	CodexModelStatus() CodexModelStatus
	ListCodexModels(ctx context.Context) ([]CodexModel, error)
}

// CodexModelControlAgent 暴露 Codex 运行时模型/推理强度切换能力。
type CodexModelControlAgent interface {
	CodexModelAgent
	SetCodexModel(model string, effort string)
}

// CodexFastControlAgent 暴露新建 Codex thread 的 Fast 默认值切换能力。
type CodexFastControlAgent interface {
	CodexModelAgent
	SetCodexServiceTier(serviceTier string)
}

// CodexThreadConfig 表示单个 Codex thread 对后续 turn 生效的运行配置。
type CodexThreadConfig struct {
	Model            string
	Effort           string
	ServiceTier      string
	ServiceTierKnown bool
}

// CodexThreadConfigUpdate 只更新显式字段，避免不同运行设置互相覆盖。
type CodexThreadConfigUpdate struct {
	ConversationID string
	ThreadID       string
	Model          string
	Effort         string
	// ServiceTier 为 nil 时保持不变；priority（兼容 fast）表示 Fast，default 表示明确切回标准。
	ServiceTier *string
}

// CodexThreadConfigAgent 通过 app-server 管理单个 thread 的运行配置。
type CodexThreadConfigAgent interface {
	CodexThreadConfig(context.Context, string, string) (CodexThreadConfig, error)
	SetCodexThreadConfig(context.Context, CodexThreadConfigUpdate) error
}

// CodexQuota 表示 Codex app-server 返回的账号额度快照。
type CodexQuota struct {
	Limits []CodexRateLimit
}

// CodexRateLimit 表示一个按 limit_id 区分的 Codex 额度桶。
type CodexRateLimit struct {
	ID          string
	Name        string
	PlanType    string
	ReachedType string
	Primary     *CodexRateLimitWindow
	Secondary   *CodexRateLimitWindow
	Credits     *CodexCredits
}

// CodexRateLimitWindow 表示一个时间窗口内的额度使用比例。
type CodexRateLimitWindow struct {
	UsedPercent        int
	ResetsAt           *int64
	WindowDurationMins *int64
}

// CodexCredits 表示账号余额类额度状态。
type CodexCredits struct {
	Balance    string
	HasCredits bool
	Unlimited  bool
}

// CodexQuotaAgent 暴露 Codex app-server 的账号额度查询能力。
type CodexQuotaAgent interface {
	ReadCodexQuota(ctx context.Context) (CodexQuota, error)
}
