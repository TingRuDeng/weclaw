package messaging

import "errors"

const (
	ControlKindCodex         = "codex"
	ControlKindAntigravity   = "antigravity"
	ControlAttentionNone     = "none"
	ControlAttentionApproval = "approval"
	ControlAttentionInput    = "user_input"
	ControlAttentionDesktop  = "await_desktop"
	ControlStateIdle         = "idle"
	ControlStateRunning      = "running"
	ControlStateCancelling   = "cancelling"
	ControlStateFailed       = "failed"
	ControlStateUnavailable  = "unavailable"
)

var (
	ErrControlSessionNotFound    = errors.New("control session not found")
	ErrControlRunNotFound        = errors.New("run not found")
	ErrTurnChanged               = errors.New("active turn changed")
	ErrInteractionResolved       = errors.New("interaction already resolved")
	ErrConversationBusy          = errors.New("conversation is busy")
	ErrDeliveryUnknown           = errors.New("delivery result is unknown")
	ErrRuntimeNotControllable    = errors.New("runtime is not controllable")
	ErrControlInvalidRequest     = errors.New("invalid request")
	ErrControlWorkspaceForbidden = errors.New("workspace is forbidden")
	ErrControlSidecarUnavailable = errors.New("antigravity sidecar unavailable")
	ErrControlDaemonUnavailable  = errors.New("codex daemon unavailable")
	ErrControlAIRunsUnavailable  = errors.New("ai runs unavailable")
	ErrControlRuntimeDraining    = errors.New("runtime is draining")
	ErrInteractionSubmitFailed   = errors.New("codex interaction submit failed")
)

// Capabilities 描述当前会话允许手机端执行的控制动作。
type Capabilities struct {
	Send      bool   `json:"send"`
	Interrupt bool   `json:"interrupt"`
	Respond   bool   `json:"respond"`
	Reason    string `json:"reason,omitempty"`
}

// FullMobileCapabilities 是手机设备会话建立时的整体能力声明。
func FullMobileCapabilities() Capabilities {
	return Capabilities{Send: true, Interrupt: true, Respond: true}
}

// SourceHealth 描述收件箱单个来源的可用性与稳定错误码。
type SourceHealth struct {
	Status    string `json:"status"`
	Available bool   `json:"available"`
	ErrorCode string `json:"error_code,omitempty"`
}

// InboxSnapshot 是手机收件箱的聚合视图。
type InboxSnapshot struct {
	Sources map[string]SourceHealth `json:"sources"`
	Items   []InboxItem             `json:"items"`
}

// InboxItem 是单个 Codex / Antigravity 会话的轻量摘要。
type InboxItem struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	State     string `json:"state"`
	Attention string `json:"attention"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// InteractionOption 是审批或结构化问答的合法选项。
type InteractionOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Kind  string `json:"kind,omitempty"`
}

// InteractionQuestion 是 Codex 结构化问答中的单个问题。
type InteractionQuestion struct {
	ID      string              `json:"id"`
	Header  string              `json:"header,omitempty"`
	Prompt  string              `json:"prompt,omitempty"`
	Options []InteractionOption `json:"options,omitempty"`
}

// Interaction 是可由手机端回答的 Codex 审批或问答交互。
type Interaction struct {
	ID        string                `json:"id"`
	Kind      string                `json:"kind"`
	Prompt    string                `json:"prompt,omitempty"`
	Options   []InteractionOption   `json:"options,omitempty"`
	Questions []InteractionQuestion `json:"questions,omitempty"`
	TurnID    string                `json:"turnId,omitempty"`
}

// SessionMessage 是会话快照中的单条历史或最新对话消息。
type SessionMessage struct {
	ID     string `json:"id,omitempty"`
	Role   string `json:"role"`
	Text   string `json:"text"`
	TurnID string `json:"turnId,omitempty"`
}

// SessionSnapshot 是单个会话的权威快照。
type SessionSnapshot struct {
	Kind         string           `json:"kind"`
	ID           string           `json:"id"`
	Title        string           `json:"title,omitempty"`
	Workspace    string           `json:"workspace,omitempty"`
	State        string           `json:"state"`
	Attention    string           `json:"attention"`
	RunState     string           `json:"runState,omitempty"`
	UpdatedAt    string           `json:"updatedAt,omitempty"`
	LatestReply  string           `json:"latestReply,omitempty"`
	Messages     []SessionMessage `json:"messages,omitempty"`
	Progress     []string         `json:"progress,omitempty"`
	ActiveTurnID string           `json:"activeTurnId,omitempty"`
	Interactions []Interaction    `json:"interactions,omitempty"`
	Capabilities Capabilities     `json:"capabilities"`
	AwaitDesktop bool             `json:"awaitDesktop,omitempty"`
	Respondable  bool             `json:"respondable"`
}

// SessionEvent 是 ControlFacade 推送给手机 SSE 的增量事件。
type SessionEvent struct {
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

// SendResult 是消息受理后的稳定结果，供 clientMessageId 去重复用。
type SendResult struct {
	Accepted        bool   `json:"accepted"`
	Action          string `json:"action"`
	TurnID          string `json:"turnId,omitempty"`
	ClientMessageID string `json:"clientMessageId,omitempty"`
	Duplicate       bool   `json:"duplicate,omitempty"`
}

// InteractionResponse 是手机端提交的审批选项或结构化问答回答。
type InteractionResponse struct {
	OptionID string              `json:"optionId,omitempty"`
	Answers  map[string][]string `json:"answers,omitempty"`
}
