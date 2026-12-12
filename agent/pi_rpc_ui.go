package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// piRPCExtensionUIRequest 是 Pi 扩展 UI 子协议中本后端会处理的方法集合。
type piRPCExtensionUIRequest struct {
	Type        string   `json:"type"`
	ID          string   `json:"id"`
	Method      string   `json:"method"`
	Title       string   `json:"title"`
	Message     string   `json:"message"`
	Options     []string `json:"options"`
	Placeholder string   `json:"placeholder"`
	Prefill     string   `json:"prefill"`
	NotifyType  string   `json:"notifyType"`
	StatusKey   string   `json:"statusKey"`
	StatusText  string   `json:"statusText"`
}

// handleExtensionUI 在独立 goroutine 中处理阻塞对话，避免阻塞 stdout 排空。
func (w *piRPCWorker) handleExtensionUI(raw json.RawMessage) {
	var request piRPCExtensionUIRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return
	}
	request.ID = strings.TrimSpace(request.ID)
	request.Method = strings.TrimSpace(request.Method)
	if request.ID == "" {
		return
	}
	switch request.Method {
	case "notify", "setStatus":
		w.emitExtensionStatus(request)
		return
	case "setWidget", "setTitle", "set_editor_text":
		return
	case "confirm", "select", "input", "editor":
	default:
		return
	}
	run := w.currentRun()
	if run == nil {
		go w.sendExtensionUICancelled(run, request.ID)
		return
	}
	if !run.claimUIRequest(request.ID) {
		return
	}
	w.mu.Lock()
	w.uiPending++
	w.uiActive.Add(1)
	w.stopIdleLocked()
	w.mu.Unlock()
	go func() {
		defer func() {
			w.mu.Lock()
			w.uiPending--
			w.mu.Unlock()
			w.uiActive.Add(-1)
			w.armIdle()
		}()
		w.bridgeExtensionUIDialog(run, request)
	}()
}

func (w *piRPCWorker) emitExtensionStatus(request piRPCExtensionUIRequest) {
	run := w.currentRun()
	if run == nil {
		return
	}
	summary := strings.TrimSpace(request.Message)
	if request.Method == "setStatus" {
		summary = strings.TrimSpace(request.StatusText)
		if summary == "" {
			return
		}
	}
	if summary == "" {
		return
	}
	state := ProgressStateRunning
	if lower := strings.ToLower(strings.TrimSpace(request.NotifyType)); lower == "error" {
		state = ProgressStateFailed
	} else if lower == "warning" {
		state = ProgressStatePending
	}
	run.emit(ProgressEvent{
		ID: request.ID, Kind: ProgressKindStatus, State: state,
		Summary: summary, Text: summary,
	})
}

func (w *piRPCWorker) bridgeExtensionUIDialog(run *piRPCRun, request piRPCExtensionUIRequest) {
	if run == nil || run.uiCtx.Err() != nil {
		w.sendExtensionUICancelled(run, request.ID)
		return
	}
	var response map[string]any
	var err error
	switch request.Method {
	case "confirm":
		response, err = w.bridgeConfirm(run.uiCtx, request)
	case "select", "input", "editor":
		response, err = w.bridgeUserInput(run.uiCtx, request)
	}
	if err != nil {
		response = map[string]any{"type": "extension_ui_response", "id": request.ID, "cancelled": true}
	}
	if response == nil {
		response = map[string]any{"type": "extension_ui_response", "id": request.ID, "cancelled": true}
	}
	w.writeExtensionUIResponse(run, response)
}

func (w *piRPCWorker) bridgeConfirm(ctx context.Context, request piRPCExtensionUIRequest) (map[string]any, error) {
	handler := approvalHandlerFromContext(ctx)
	if handler == nil {
		return nil, fmt.Errorf("缺少审批处理器")
	}
	toolCall, _ := json.Marshal(map[string]string{
		"title": request.Title, "message": request.Message,
	})
	option, err := handler(ctx, ApprovalRequest{
		RequestID: request.ID,
		ToolCall:  toolCall,
		Context: ApprovalContext{
			Operation: request.Title,
			Reason:    request.Message,
		},
		Options: []ApprovalOption{
			{ID: "allow", Name: "允许", Kind: "allow"},
			{ID: "deny", Name: "拒绝", Kind: "deny"},
		},
	})
	if err != nil {
		return nil, err
	}
	confirmed := piRPCApprovalConfirmed(option)
	return map[string]any{
		"type": "extension_ui_response", "id": request.ID, "confirmed": confirmed,
	}, nil
}

func piRPCApprovalConfirmed(option string) bool {
	switch strings.ToLower(strings.TrimSpace(option)) {
	case "allow", "approved", "approve", "yes", "true", "confirm", "accept", "1":
		return true
	default:
		return false
	}
}

func (w *piRPCWorker) bridgeUserInput(ctx context.Context, request piRPCExtensionUIRequest) (map[string]any, error) {
	handler := userInputHandlerFromContext(ctx)
	if handler == nil {
		return nil, fmt.Errorf("缺少用户输入处理器")
	}
	options := make([]UserInputOption, 0, len(request.Options))
	for _, option := range request.Options {
		options = append(options, UserInputOption{Label: option})
	}
	prompt := request.Title
	if strings.TrimSpace(prompt) == "" {
		prompt = request.Message
	}
	answers, err := handler(ctx, UserInputRequest{
		RequestID: request.ID,
		Questions: []UserInputQuestion{{
			ID: request.ID, Header: request.Title, Prompt: prompt, Options: options,
		}},
	})
	if err != nil {
		return nil, err
	}
	values := answers[request.ID]
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		return map[string]any{
			"type": "extension_ui_response", "id": request.ID, "value": value,
		}, nil
	}
	return nil, fmt.Errorf("用户输入为空")
}

func (w *piRPCWorker) sendExtensionUICancelled(run *piRPCRun, id string) {
	w.writeExtensionUIResponse(run, map[string]any{
		"type": "extension_ui_response", "id": id, "cancelled": true,
	})
}

// claimUIRequest 保证同一 dialog 请求只提交一次响应。
func (r *piRPCRun) claimUIRequest(id string) bool {
	r.uiMu.Lock()
	defer r.uiMu.Unlock()
	if r.uiSeen == nil {
		r.uiSeen = make(map[string]struct{})
	}
	if _, exists := r.uiSeen[id]; exists {
		return false
	}
	r.uiSeen[id] = struct{}{}
	return true
}

func (w *piRPCWorker) writeExtensionUIResponse(run *piRPCRun, response map[string]any) {
	if run != nil && run.uiCtx.Err() != nil {
		response = map[string]any{
			"type": "extension_ui_response", "id": response["id"], "cancelled": true,
		}
	}
	w.mu.Lock()
	transport := w.transport
	closed := w.closed
	w.mu.Unlock()
	if transport == nil || closed {
		return
	}
	if err := transport.writeJSON(response); err != nil {
		return
	}
}
