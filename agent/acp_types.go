package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var ErrACPFrameTooLarge = errors.New("ACP protocol frame exceeds safe limit")

const (
	acpProtocolVersion            = 1
	acpScannerInitialBufferSize   = 4 * 1024 * 1024
	acpScannerMaxTokenSize        = 64 * 1024 * 1024
	acpUnhandledMethodLogInterval = 5 * time.Minute
)

type initParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities clientCapabilities `json:"clientCapabilities"`
}

type clientCapabilities struct {
	FS *fsCapabilities `json:"fs,omitempty"`
}

type fsCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type acpInitializeResult struct {
	ProtocolVersion   int                    `json:"protocolVersion"`
	AgentInfo         acpInitializeAgentInfo `json:"agentInfo"`
	AgentCapabilities acpAgentCapabilities   `json:"agentCapabilities"`
}

type acpInitializeAgentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

type acpAgentCapabilities struct {
	// Session 保留原始声明，便于区分字段缺失与显式空对象，并兼容
	// Agy 使用的 session_capabilities 下划线键。
	Session          json.RawMessage                 `json:"sessionCapabilities"`
	SessionSnake     json.RawMessage                 `json:"session_capabilities"`
	LoadSession      bool                            `json:"loadSession"`
	LoadSessionSnake bool                            `json:"load_session"`
	Prompt           acpInitializePromptCapabilities `json:"promptCapabilities"`
}

type acpInitializePromptCapabilities struct {
	Image bool `json:"image"`
}

type acpInitializeSessionCapabilities struct {
	List   json.RawMessage `json:"list"`
	Resume json.RawMessage `json:"resume"`
	Load   json.RawMessage `json:"load"`
}

type newSessionParams struct {
	Cwd        string        `json:"cwd"`
	McpServers []interface{} `json:"mcpServers"`
}

type newSessionResult struct {
	SessionID     string                   `json:"sessionId"`
	ConfigOptions []acpSessionConfigOption `json:"configOptions,omitempty"`
}

type acpSessionConfigOption struct {
	ID           string                   `json:"id"`
	Name         string                   `json:"name,omitempty"`
	Category     string                   `json:"category,omitempty"`
	Type         string                   `json:"type,omitempty"`
	CurrentValue interface{}              `json:"currentValue,omitempty"`
	Options      []acpSessionConfigChoice `json:"options,omitempty"`
}

type acpSessionConfigChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type sessionConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type promptParams struct {
	SessionID string        `json:"sessionId"`
	Prompt    []promptEntry `json:"prompt"`
}

type promptEntry struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type sessionUpdateParams struct {
	SessionID string        `json:"sessionId"`
	Update    sessionUpdate `json:"update"`
}

type sessionUpdate struct {
	SessionUpdate     string                   `json:"sessionUpdate"`
	Content           json.RawMessage          `json:"content,omitempty"`
	Title             string                   `json:"title,omitempty"`
	MessageID         string                   `json:"messageId,omitempty"`
	Kind              string                   `json:"kind,omitempty"`
	Status            string                   `json:"status,omitempty"`
	ToolCallID        string                   `json:"toolCallId,omitempty"`
	Entries           []acpPlanEntry           `json:"entries,omitempty"`
	ConfigOptions     []acpSessionConfigOption `json:"configOptions,omitempty"`
	AvailableCommands []acpAvailableCommand    `json:"availableCommands,omitempty"`
	// For agent_message_chunk
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
	// Sequence 是当前 ACP 连接上的单调 wire 序号，不参与 JSON 编解码。
	Sequence uint64 `json:"-"`
}

type acpAvailableCommand struct {
	Name        string                    `json:"name"`
	Description string                    `json:"description,omitempty"`
	Input       *acpAvailableCommandInput `json:"input,omitempty"`
}

type acpAvailableCommandInput struct {
	Hint string `json:"hint,omitempty"`
}

type acpPlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"`
	Status   string `json:"status"`
}

type permissionRequestParams struct {
	SessionID               string              `json:"sessionId,omitempty"`
	ThreadID                string              `json:"threadId,omitempty"`
	TurnID                  string              `json:"turnId,omitempty"`
	ToolCall                json.RawMessage     `json:"toolCall"`
	Command                 permissionCommand   `json:"command,omitempty"`
	Cwd                     string              `json:"cwd,omitempty"`
	Reason                  string              `json:"reason,omitempty"`
	Permissions             json.RawMessage     `json:"permissions,omitempty"`
	Options                 []permissionOption  `json:"options"`
	AvailableDecisions      permissionDecisions `json:"availableDecisions,omitempty"`
	AvailableDecisionsSnake permissionDecisions `json:"available_decisions,omitempty"`
}

type permissionCommand []string

type permissionDecisions []string

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type permissionResponseFormat string

const (
	permissionResponseOutcome     permissionResponseFormat = "outcome"
	permissionResponseDecision    permissionResponseFormat = "decision"
	permissionResponsePermissions permissionResponseFormat = "permissions"
)

const (
	protocolLegacyACP      = "legacy_acp"
	protocolCodexAppServer = "codex_app_server"
)

const acpPersistedStateVersion = 3

type acpPersistedState struct {
	Version      int                           `json:"version"`
	Protocol     string                        `json:"protocol"`
	Sessions     map[string]string             `json:"sessions,omitempty"`
	Threads      map[string]string             `json:"threads,omitempty"`
	LiveBindings map[string]CodexThreadBinding `json:"liveBindings,omitempty"`
	Updated      string                        `json:"updatedAt,omitempty"`
}

type codexTurnStartParams struct {
	ThreadID          string           `json:"threadId"`
	ApprovalPolicy    string           `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer string           `json:"approvalsReviewer,omitempty"`
	Input             []codexUserInput `json:"input"`
	SandboxPolicy     interface{}      `json:"sandboxPolicy,omitempty"`
	Model             string           `json:"model,omitempty"`
	Effort            string           `json:"effort,omitempty"`
	Cwd               string           `json:"cwd,omitempty"`
}

type codexUserInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
}

// buildCodexUserInputs 按文本在前、图片按发送顺序在后构造统一的 Codex 输入。
func buildCodexUserInputs(message string, images []ImageInput) []codexUserInput {
	inputs := make([]codexUserInput, 0, len(images)+1)
	if strings.TrimSpace(message) != "" {
		inputs = append(inputs, codexUserInput{Type: "text", Text: message})
	}
	for _, image := range images {
		path := strings.TrimSpace(image.Path)
		if path == "" {
			continue
		}
		inputs = append(inputs, codexUserInput{Type: "localImage", Path: path})
	}
	return inputs
}

type codexTurnEvent struct {
	Kind         string
	TurnID       string
	ItemID       string
	MessagePhase string
	Sequence     uint64
	// DesktopEpoch 和 DesktopRevision 只用于 Desktop 初始快照与实时增量的切换水位；
	// 不映射为用户可见的 Agent sequence。
	DesktopEpoch      uint64
	DesktopRevision   uint64
	Delta             string
	Text              string
	Progress          *ProgressEvent
	Approval          *codexApprovalRequest
	UserInput         *codexUserInputEvent
	interactionBroker *codexInteractionBroker
}

type codexApprovalRequest struct {
	ID                   json.RawMessage
	ResponseFormat       permissionResponseFormat
	RequestedPermissions json.RawMessage
	Request              ApprovalRequest
	Respond              func(context.Context, string) error
}
