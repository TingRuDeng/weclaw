package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

type piRPCAssistantMessageEvent struct {
	Type         string          `json:"type"`
	ContentIndex int             `json:"contentIndex"`
	Delta        string          `json:"delta"`
	Content      string          `json:"content"`
	ToolName     string          `json:"toolName"`
	ID           string          `json:"id"`
	ToolCall     json.RawMessage `json:"toolCall"`
	Reason       string          `json:"reason"`
	Error        string          `json:"error"`
}

type piRPCWireEvent struct {
	Type                  string                      `json:"type"`
	AssistantMessageEvent *piRPCAssistantMessageEvent `json:"assistantMessageEvent"`
	Message               json.RawMessage             `json:"message"`
	ToolCallID            string                      `json:"toolCallId"`
	ToolName              string                      `json:"toolName"`
	IsError               bool                        `json:"isError"`
	DurationMs            *int64                      `json:"durationMs"`
	Reason                string                      `json:"reason"`
	Source                string                      `json:"source"`
	Aborted               bool                        `json:"aborted"`
	WillRetry             bool                        `json:"willRetry"`
	Attempt               int                         `json:"attempt"`
	MaxAttempts           int                         `json:"maxAttempts"`
	DelayMs               int                         `json:"delayMs"`
	ErrorMessage          string                      `json:"errorMessage"`
	FinalError            string                      `json:"finalError"`
	Success               *bool                       `json:"success"`
	Level                 string                      `json:"level"`
	Name                  string                      `json:"name"`
}

// projectPiRPCEvent 把 Pi 会话事件投影为文本重建和结构化进展。
// 工具参数与结果原文不进入 ProgressEvent，只保留工具名、状态和耗时。
func projectPiRPCEvent(run *piRPCRun, raw json.RawMessage) {
	var event piRPCWireEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return
	}
	switch event.Type {
	case "message_start":
		if piRPCMessageRole(event.Message) == "assistant" {
			run.blocks = make(map[int]*piRPCContentBlock)
		}
	case "message_update":
		projectPiRPCMessageUpdate(run, event.AssistantMessageEvent)
	case "message_end":
		if text := piRPCMessageText(event.Message); strings.TrimSpace(text) != "" &&
			piRPCMessageRole(event.Message) == "assistant" {
			run.finalText = text
		}
		run.blocks = make(map[int]*piRPCContentBlock)
	case "turn_end":
		if text := piRPCMessageText(event.Message); strings.TrimSpace(text) != "" &&
			piRPCMessageRole(event.Message) == "assistant" {
			run.finalText = text
		}
	case "tool_execution_start":
		run.emit(ProgressEvent{
			ID: event.ToolCallID, Kind: ProgressKindTool, State: ProgressStateRunning,
			Summary: fmt.Sprintf("工具 %s", piRPCToolName(event.ToolName)), Detail: "开始",
		})
	case "tool_execution_update":
		run.emit(ProgressEvent{
			ID: event.ToolCallID, Kind: ProgressKindTool, State: ProgressStateRunning,
			Summary: fmt.Sprintf("工具 %s", piRPCToolName(event.ToolName)), Detail: "运行中",
		})
	case "tool_execution_end":
		state := ProgressStateCompleted
		detail := "完成"
		if event.IsError {
			state = ProgressStateFailed
			detail = "失败"
		}
		if event.DurationMs != nil {
			detail = fmt.Sprintf("%s（%dms）", detail, *event.DurationMs)
		}
		run.emit(ProgressEvent{
			ID: event.ToolCallID, Kind: ProgressKindTool, State: state,
			Summary: fmt.Sprintf("工具 %s", piRPCToolName(event.ToolName)), Detail: detail,
		})
	case "compaction_start":
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: ProgressStateRunning,
			Summary: "压缩上下文", Detail: event.Reason,
		})
	case "compaction_end":
		state := ProgressStateCompleted
		detail := event.Reason
		switch {
		case event.Aborted:
			detail = "已取消"
		case strings.TrimSpace(event.ErrorMessage) != "":
			state = ProgressStateFailed
			detail = event.ErrorMessage
		case event.WillRetry:
			state = ProgressStatePending
			detail = "压缩完成，准备重试"
		}
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: state, Summary: "压缩上下文", Detail: detail,
		})
	case "auto_retry_start":
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: ProgressStateRunning,
			Summary: fmt.Sprintf("自动重试 %d/%d", event.Attempt, event.MaxAttempts),
			Detail:  event.ErrorMessage,
		})
	case "auto_retry_end":
		state := ProgressStateCompleted
		detail := fmt.Sprintf("第 %d 次", event.Attempt)
		if event.Success != nil && !*event.Success {
			state = ProgressStateFailed
			if strings.TrimSpace(event.FinalError) != "" {
				detail = event.FinalError
			}
		}
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: state, Summary: "自动重试", Detail: detail,
		})
	case "summarization_retry_scheduled":
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: ProgressStateRunning,
			Summary: fmt.Sprintf("摘要重试 %d/%d", event.Attempt, event.MaxAttempts),
			Detail:  event.ErrorMessage,
		})
	case "summarization_retry_attempt_start":
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: ProgressStateRunning,
			Summary: "摘要重试", Detail: event.Source,
		})
	case "summarization_retry_finished":
		run.emit(ProgressEvent{
			Kind: ProgressKindStatus, State: ProgressStateCompleted, Summary: "摘要重试完成",
		})
	case "session_info_changed":
		if strings.TrimSpace(event.Name) != "" {
			run.emit(ProgressEvent{
				Kind: ProgressKindStatus, State: ProgressStateCompleted,
				Summary: "会话名称更新", Detail: event.Name,
			})
		}
	case "thinking_level_changed":
		if strings.TrimSpace(event.Level) != "" {
			run.emit(ProgressEvent{
				Kind: ProgressKindStatus, State: ProgressStateCompleted,
				Summary: "思考深度更新", Detail: event.Level,
			})
		}
	}
}

func projectPiRPCMessageUpdate(run *piRPCRun, update *piRPCAssistantMessageEvent) {
	if update == nil {
		return
	}
	switch update.Type {
	case "text_start":
		run.blocks[update.ContentIndex] = &piRPCContentBlock{kind: "text"}
	case "text_delta":
		block := piRPCBlockAt(run, update.ContentIndex, "text")
		block.text += update.Delta
	case "text_end":
		block := piRPCBlockAt(run, update.ContentIndex, "text")
		block.text = update.Content
		if strings.TrimSpace(block.text) != "" {
			run.emit(ProgressEvent{
				Kind: ProgressKindGenerating, State: ProgressStateCompleted,
				Summary: "生成回复", Text: block.text,
			})
		}
	case "thinking_start":
		run.blocks[update.ContentIndex] = &piRPCContentBlock{kind: "thinking"}
	case "thinking_delta":
		block := piRPCBlockAt(run, update.ContentIndex, "thinking")
		block.text += update.Delta
	case "thinking_end":
		block := piRPCBlockAt(run, update.ContentIndex, "thinking")
		block.text = update.Content
		if strings.TrimSpace(block.text) != "" {
			run.emit(ProgressEvent{
				Kind: ProgressKindThought, State: ProgressStateCompleted,
				Summary: "思考过程", Text: block.text,
			})
		}
	}
}

func piRPCBlockAt(run *piRPCRun, index int, kind string) *piRPCContentBlock {
	block := run.blocks[index]
	if block == nil || block.kind != kind {
		block = &piRPCContentBlock{kind: kind}
		run.blocks[index] = block
	}
	return block
}

func piRPCToolName(name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return "工具"
}
