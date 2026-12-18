package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/TingRuDeng/weclaw/internal/airuns"
	"github.com/TingRuDeng/weclaw/internal/auththrottle"
	"github.com/TingRuDeng/weclaw/messaging"
	"github.com/google/uuid"
)

const (
	maxPairRequestBytes    = 64 << 10
	maxMessageRequestBytes = 1 << 20
	inboxPollInterval      = 500 * time.Millisecond
)

type pairRequest struct {
	PairID     string `json:"pairId,omitempty"`
	Secret     string `json:"secret,omitempty"`
	Code       string `json:"code,omitempty"`
	ClientType string `json:"clientType,omitempty"`
	Platform   string `json:"platform,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	var request pairRequest
	if !decodeJSONRequest(w, r, &request, maxPairRequestBytes) {
		return
	}
	if strings.TrimSpace(request.Secret) == "" && strings.TrimSpace(request.Code) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "需要配对密钥或短码")
		return
	}
	clientKey := auththrottle.ClientKey(r)
	if s.pairThrottle.Blocked(clientKey) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "配对尝试过于频繁，请稍后再试")
		return
	}
	session, err := s.manager.ConsumePair(PairCredentials{
		PairID: request.PairID, Secret: request.Secret, Code: request.Code,
	}, request.ClientType, request.Platform, request.DeviceName)
	if err != nil {
		s.pairThrottle.Fail(clientKey)
		switch {
		case errors.Is(err, ErrPairExpired), errors.Is(err, ErrPairConsumed):
			writeAPIError(w, http.StatusUnauthorized, "session_expired", "配对凭据已过期或已使用")
		case errors.Is(err, ErrPairInvalid), errors.Is(err, ErrInvalidClientType):
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "配对凭据无效")
		default:
			writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "配对服务暂不可用")
		}
		return
	}
	s.pairThrottle.Reset(clientKey)
	capabilities := messaging.FullMobileCapabilities()
	features := s.featureFlags()
	if session.Device.ClientType == "web" {
		s.setSessionCookie(w, session.DeviceToken)
		writeJSON(w, http.StatusOK, map[string]any{
			"device": session.Device, "csrfToken": session.CSRFToken, "capabilities": capabilities,
			"features": features,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device": session.Device, "deviceToken": session.DeviceToken, "capabilities": capabilities,
		"features": features,
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	payload := map[string]any{
		"device": auth.Device, "expiresAt": auth.Device.ExpiresAt,
		"capabilities": messaging.FullMobileCapabilities(), "features": s.featureFlags(),
	}
	if auth.Device.ClientType == "web" {
		payload["csrfToken"] = auth.CSRFToken
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) featureFlags() map[string]bool {
	return map[string]bool{"aiRuns": s.cfg.AIRuns.Enabled && s.runs != nil}
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if _, err := s.manager.Revoke(auth.Device.ID); err != nil {
		if errors.Is(err, ErrDeviceNotFound) {
			writeAPIError(w, http.StatusUnauthorized, "session_revoked", "设备会话已吊销")
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "吊销设备失败")
		return
	}
	if auth.Device.ClientType == "web" {
		s.clearSessionCookie(w)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	writeJSON(w, http.StatusOK, s.control.ListInbox(ctx))
}

func (s *Server) handleInboxEvents(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	connection, connCtx, cleanup, apiErr := s.registerSSEConnection(r, auth.Device)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	defer cleanup()
	initialCtx, cancelInitial := context.WithTimeout(connCtx, mobileRESTTimeout)
	snapshot := s.control.ListInbox(initialCtx)
	cancelInitial()
	if connection.reasonText() != "" {
		writeSSEStoppedError(w, connection)
		return
	}
	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream; charset=utf-8")
	headers.Set("Cache-Control", "no-cache, no-store")
	headers.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	writer := newSSEWriter(w, s.generation)
	lastPayload, _ := marshalCompact(snapshot)
	if err := writer.writeEvent("snapshot", snapshot, writer.nextEventID()); err != nil {
		return
	}
	ticker := time.NewTicker(inboxPollInterval)
	defer ticker.Stop()
	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-connection.stop:
			_ = writer.writeEvent("session.revoked", map[string]any{
				"deviceId": auth.Device.ID, "reason": connection.reasonText(),
			}, writer.nextEventID())
			return
		case <-heartbeat.C:
			if err := writer.heartbeat(); err != nil {
				return
			}
		case <-ticker.C:
			pollCtx, cancelPoll := context.WithTimeout(connCtx, 5*time.Second)
			next := s.control.ListInbox(pollCtx)
			cancelPoll()
			payload, err := marshalCompact(next)
			if err != nil || bytes.Equal(payload, lastPayload) {
				continue
			}
			lastPayload = payload
			if err := writer.writeEvent("inbox.updated", next, writer.nextEventID()); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleSessionSnapshot(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	id := strings.TrimSpace(r.PathValue("id"))
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	snapshot, err := s.control.SessionSnapshot(ctx, kind, id)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	id := strings.TrimSpace(r.PathValue("id"))
	connection, connCtx, cleanup, apiErr := s.registerSSEConnection(r, auth.Device)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	defer cleanup()
	subscribeCtx, cancelSubscribe := context.WithTimeout(connCtx, mobileRESTTimeout)
	snapshot, events, unsubscribe, err := s.control.SubscribeSession(subscribeCtx, kind, id)
	cancelSubscribe()
	if err != nil {
		if connection.reasonText() != "" || connCtx.Err() != nil {
			writeSSEStoppedError(w, connection)
			return
		}
		writeError(w, mapControlError(err))
		return
	}
	defer unsubscribe()

	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream; charset=utf-8")
	headers.Set("Cache-Control", "no-cache, no-store")
	headers.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	writer := newSSEWriter(w, s.generation)
	if err := writer.writeEvent("snapshot", snapshot, writer.nextEventID()); err != nil {
		return
	}
	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-connection.stop:
			_ = writer.writeEvent("session.revoked", map[string]any{
				"deviceId": auth.Device.ID, "reason": connection.reasonText(),
			}, writer.nextEventID())
			return
		case <-heartbeat.C:
			if err := writer.heartbeat(); err != nil {
				return
			}
		case event, open := <-events:
			if !open {
				return
			}
			if err := writer.writeEvent(event.Type, event.Data, writer.nextEventID()); err != nil {
				return
			}
		}
	}
}

func (s *Server) registerSSEConnection(r *http.Request, device Device) (*sseConnection, context.Context, func(), *apiError) {
	ctx, cancel := context.WithCancel(r.Context())
	connection := s.hub.register(device.ID)
	connection.setCancel(cancel)
	if _, err := s.manager.RegisterConnection(device.ID, connection); err != nil {
		connection.closeWithReason("revoked")
		s.hub.unregister(connection)
		cancel()
		if errors.Is(err, ErrDeviceExpired) {
			return nil, nil, nil, newAPIError(http.StatusUnauthorized, "session_expired", "设备会话已过期")
		}
		return nil, nil, nil, newAPIError(http.StatusUnauthorized, "session_revoked", "设备会话已吊销")
	}
	expiresAt, err := time.Parse(time.RFC3339, device.ExpiresAt)
	if err != nil {
		connection.closeWithReason("expired")
		s.manager.UnregisterConnection(device.ID, connection)
		s.hub.unregister(connection)
		cancel()
		return nil, nil, nil, newAPIError(http.StatusUnauthorized, "session_expired", "设备会话已过期")
	}
	timer := time.AfterFunc(time.Until(expiresAt), func() {
		connection.closeWithReason("expired")
	})
	cleanup := func() {
		timer.Stop()
		s.manager.UnregisterConnection(device.ID, connection)
		s.hub.unregister(connection)
		cancel()
	}
	return connection, ctx, cleanup, nil
}

func writeSSEStoppedError(w http.ResponseWriter, connection *sseConnection) {
	if connection != nil && connection.reasonText() == "expired" {
		writeAPIError(w, http.StatusUnauthorized, "session_expired", "设备会话已过期")
		return
	}
	writeAPIError(w, http.StatusUnauthorized, "session_revoked", "设备会话已吊销")
}

type messageRequest struct {
	Text            string `json:"text,omitempty"`
	Message         string `json:"message,omitempty"`
	Content         string `json:"content,omitempty"`
	Input           string `json:"input,omitempty"`
	ClientMessageID string `json:"clientMessageId,omitempty"`
}

func (s *Server) handleSessionMessage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	var request messageRequest
	if !decodeJSONRequest(w, r, &request, maxMessageRequestBytes) {
		return
	}
	text := firstNonEmptyString(request.Text, request.Message, request.Content, request.Input)
	if strings.TrimSpace(text) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "消息正文不能为空")
		return
	}
	clientMessageID := strings.TrimSpace(request.ClientMessageID)
	if clientMessageID == "" {
		clientMessageID = uuid.NewString()
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	id := strings.TrimSpace(r.PathValue("id"))
	ctx, cancel := s.nextMessageContext(r)
	defer cancel()
	result, err := s.control.SendMessage(ctx, kind, id, text, clientMessageID)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

type interruptRequest struct {
	ExpectedTurnID    string `json:"expectedTurnId,omitempty"`
	ExpectedSessionID string `json:"expectedSessionId,omitempty"`
}

func decodeOptionalJSONRequest(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) bool {
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求正文过大或读取失败")
		return false
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求只能包含一个 JSON 值")
		return false
	}
	return true
}

func (s *Server) handleSessionInterrupt(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	var request interruptRequest
	if !decodeOptionalJSONRequest(w, r, &request, maxPairRequestBytes) {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	if kind == "" {
		kind = messaging.ControlKindCodex
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "会话 ID 必填")
		return
	}
	expected := ""
	switch kind {
	case messaging.ControlKindCodex:
		expected = strings.TrimSpace(request.ExpectedTurnID)
		if expected == "" {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "expectedTurnId 必填")
			return
		}
	case messaging.ControlKindAgy:
		expected = firstNonEmptyString(request.ExpectedSessionID, request.ExpectedTurnID)
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "不支持的会话类型")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	if err := s.control.InterruptSession(ctx, kind, id, expected); err != nil {
		writeError(w, mapControlError(err))
		return
	}
	payload := map[string]any{"accepted": true, "turnId": firstNonEmptyString(expected, id)}
	if kind == messaging.ControlKindAgy {
		payload["sessionId"] = id
	}
	writeJSON(w, http.StatusAccepted, payload)
}

type interactionSubmitRequest struct {
	OptionID string              `json:"optionId,omitempty"`
	Option   string              `json:"option,omitempty"`
	Decision string              `json:"decision,omitempty"`
	Response string              `json:"response,omitempty"`
	Answers  map[string][]string `json:"answers,omitempty"`
}

func (s *Server) handleSessionInteraction(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	var request interactionSubmitRequest
	if !decodeJSONRequest(w, r, &request, maxMessageRequestBytes) {
		return
	}
	response := messaging.InteractionResponse{
		OptionID: firstNonEmptyString(request.OptionID, request.Option, request.Decision, request.Response),
		Answers:  request.Answers,
	}
	if strings.TrimSpace(response.OptionID) == "" && len(response.Answers) == 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "需要审批选项或问答回答")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	if kind == "" {
		kind = messaging.ControlKindCodex
	}
	id := strings.TrimSpace(r.PathValue("id"))
	interactionID := strings.TrimSpace(r.PathValue("interactionId"))
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	if err := s.control.RespondSessionInteraction(ctx, kind, id, interactionID, response); err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleCodexInterrupt 保留旧 Codex 专用处理器名，兼容历史调用路径。
func (s *Server) handleCodexInterrupt(w http.ResponseWriter, r *http.Request) {
	s.handleSessionInterrupt(w, r)
}

// handleCodexInteraction 保留旧 Codex 专用处理器名，兼容历史调用路径。
func (s *Server) handleCodexInteraction(w http.ResponseWriter, r *http.Request) {
	s.handleSessionInteraction(w, r)
}

type agyCreateSessionRequest struct {
	Workspace string `json:"workspace,omitempty"`
	Path      string `json:"path,omitempty"`
}

func (s *Server) handleAgyWorkspaces(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	workspaces, err := s.control.ListAgyWorkspaces(ctx)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	if workspaces == nil {
		workspaces = []messaging.AgyWorkspaceCandidate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": workspaces})
}

func (s *Server) handleAgyCreateSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	var request agyCreateSessionRequest
	if !decodeJSONRequest(w, r, &request, maxPairRequestBytes) {
		return
	}
	workspace := firstNonEmptyString(request.Workspace, request.Path)
	if workspace == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "workspace 必填")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	snapshot, err := s.control.CreateAgySession(ctx, workspace)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) handleAgySessionConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	view, err := s.control.GetAgySessionConfig(ctx, id)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAgyUpdateSessionConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.control == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "控制面暂不可用")
		return
	}
	var patch messaging.AgySessionConfigPatch
	if !decodeJSONRequest(w, r, &patch, maxPairRequestBytes) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	view, err := s.control.UpdateAgySessionConfig(ctx, id, patch)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.runs == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
		return
	}
	allowed := map[string]bool{
		"scope": true, "workspace": true, "conversationId": true, "task": true, "selectedRunKey": true,
	}
	query := r.URL.Query()
	for key, values := range query {
		if !allowed[key] {
			continue
		}
		if len(values) > 1 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "查询参数不能重复")
			return
		}
	}
	request := airuns.PollRequest{
		Scope: query.Get("scope"), Workspace: query.Get("workspace"),
		ConversationID: query.Get("conversationId"), Task: query.Get("task"),
		SelectedRunKey: query.Get("selectedRunKey"),
	}
	if strings.EqualFold(strings.TrimSpace(request.Scope), "global") &&
		strings.TrimSpace(request.ConversationID) != "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "scope=global 不能与 conversationId 同时使用")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	raw, err := s.runs.Poll(ctx, request)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Server) handleRunDiff(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	if s.runs == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
		return
	}
	if len(r.URL.Query()) > 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "Diff 入口不接受查询参数")
		return
	}
	runID := strings.TrimSpace(r.PathValue("runId"))
	if runID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "runId 必填")
		return
	}
	ctx, cancel := s.nextRESTContext(r)
	defer cancel()
	raw, err := s.runs.Diff(ctx, runID)
	if err != nil {
		writeError(w, mapControlError(err))
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func marshalCompact(value any) ([]byte, error) {
	return json.Marshal(value)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
