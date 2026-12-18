package mobile

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/internal/airuns"
	"github.com/TingRuDeng/weclaw/internal/auththrottle"
	"github.com/TingRuDeng/weclaw/messaging"
)

const (
	mobileReadHeaderTimeout = 5 * time.Second
	mobileIdleTimeout       = 60 * time.Second
	mobileRESTTimeout       = 20 * time.Second
	mobileMessageTimeout    = 30 * time.Second
)

// RunsClient 是手机端只读协作大盘所需的窄接口。
type RunsClient interface {
	Poll(ctx context.Context, request airuns.PollRequest) (json.RawMessage, error)
	Diff(ctx context.Context, runID string) (json.RawMessage, error)
}

// Option 调整手机服务依赖，便于运行时注入共享管理器与本地测试替身。
type Option func(*Server)

func WithDeviceManager(manager *DeviceManager) Option {
	return func(s *Server) {
		if manager != nil {
			s.manager = manager
		}
	}
}

func WithRunsClient(client RunsClient) Option {
	return func(s *Server) { s.runs = client }
}

func WithControlFacade(facade *messaging.ControlFacade) Option {
	return func(s *Server) {
		if facade != nil {
			s.control = facade
		}
	}
}

func WithPairThrottle(throttle *auththrottle.Throttle) Option {
	return func(s *Server) {
		if throttle != nil {
			s.pairThrottle = throttle
		}
	}
}

// Server 是 /mobile/v1/* 独立监听服务，不持有本机高敏 API 控制器。
type Server struct {
	cfg          config.MobileConfig
	manager      *DeviceManager
	control      *messaging.ControlFacade
	runs         RunsClient
	originURL    *url.URL
	publicOrigin string
	secureOrigin bool
	addr         string
	pairThrottle *auththrottle.Throttle

	hub             *sseHub
	onRevokeCancel  func()
	generation      string
	handlerInstance http.Handler
}

// NewServer 构造手机控制面服务，并在同一设备存储上注册吊销事件。
func NewServer(cfg config.MobileConfig, control *messaging.ControlFacade, options ...Option) (*Server, error) {
	normalized, origin, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: normalized, control: control, originURL: origin,
		publicOrigin: normalized.PublicOrigin, secureOrigin: origin.Scheme == "https",
		addr: normalized.Addr, pairThrottle: auththrottle.New(), hub: newSSEHub(),
	}
	for _, option := range options {
		option(s)
	}
	if s.manager == nil {
		manager, err := NewDeviceManager(normalized)
		if err != nil {
			return nil, err
		}
		s.manager = manager
	}
	rawGeneration := make([]byte, 8)
	if _, err := rand.Read(rawGeneration); err != nil {
		return nil, fmt.Errorf("generate mobile stream generation: %w", err)
	}
	s.generation = fmt.Sprintf("%d", binary.BigEndian.Uint64(rawGeneration)&0x7fffffffffffffff)
	s.onRevokeCancel = s.manager.OnRevoke(func(deviceID string) {
		s.hub.revokeDevice(deviceID)
	})
	s.handlerInstance = s.routes()
	return s, nil
}

// Handler 返回仅包含 /mobile/v1/* 的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	if s == nil {
		return http.NotFoundHandler()
	}
	return s.handlerInstance
}

// Listen 同步绑定配置的监听地址。
func (s *Server) Listen() (net.Listener, error) {
	if s == nil {
		return nil, fmt.Errorf("mobile server is nil")
	}
	return net.Listen("tcp", s.addr)
}

// Serve 在 ln 上提供服务，并在 ctx 取消时关闭所有 SSE 连接后优雅退出。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("mobile listener is nil")
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: mobileReadHeaderTimeout,
		IdleTimeout:       mobileIdleTimeout,
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			s.hub.closeAll()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			cancel()
		case <-done:
		}
	}()
	log.Printf("[mobile] listening on %s", ln.Addr().String())
	err := srv.Serve(ln)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close 关闭活跃 SSE 并解除吊销监听。
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	if s.hub != nil {
		s.hub.closeAll()
	}
	if s.onRevokeCancel != nil {
		s.onRevokeCancel()
		s.onRevokeCancel = nil
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mobile/v1/pair", s.handlePair)
	mux.HandleFunc("GET /mobile/v1/session", s.handleSession)
	mux.HandleFunc("DELETE /mobile/v1/session", s.handleDeleteSession)
	mux.HandleFunc("GET /mobile/v1/inbox", s.handleInbox)
	mux.HandleFunc("GET /mobile/v1/inbox/events", s.handleInboxEvents)
	mux.HandleFunc("GET /mobile/v1/sessions/{kind}/{id}", s.handleSessionSnapshot)
	mux.HandleFunc("GET /mobile/v1/sessions/{kind}/{id}/events", s.handleSessionEvents)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/messages", s.handleSessionMessage)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/interrupt", s.handleSessionInterrupt)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/interactions/{interactionId}", s.handleSessionInteraction)
	mux.HandleFunc("GET /mobile/v1/agy/workspaces", s.handleAgyWorkspaces)
	mux.HandleFunc("POST /mobile/v1/agy/sessions", s.handleAgyCreateSession)
	mux.HandleFunc("GET /mobile/v1/sessions/agy/{id}/config", s.handleAgySessionConfig)
	mux.HandleFunc("PATCH /mobile/v1/sessions/agy/{id}/config", s.handleAgyUpdateSessionConfig)
	mux.HandleFunc("GET /mobile/v1/runs", s.handleRuns)
	mux.HandleFunc("GET /mobile/v1/runs/{runId}/diff", s.handleRunDiff)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.applySecurityHeaders(w, r)
		requestPath := r.URL.Path
		if requestPath == "/api" || strings.HasPrefix(requestPath, "/api/") {
			writeAPIError(w, http.StatusNotFound, "session_not_found", "接口不存在")
			return
		}
		if s.isStaticUIPath(requestPath) {
			if err := s.validateRequestBoundary(r); err != nil {
				writeError(w, err)
				return
			}
			s.handleStaticUI(w, r)
			return
		}
		if !strings.HasPrefix(requestPath, "/mobile/v1/") {
			writeAPIError(w, http.StatusNotFound, "session_not_found", "接口不存在")
			return
		}
		if err := s.validateRequestBoundary(r); err != nil {
			writeError(w, err)
			return
		}
		mux.ServeHTTP(&mobileErrorWriter{ResponseWriter: w, path: r.URL.Path}, r)
	})
}

type mobileErrorWriter struct {
	http.ResponseWriter
	path          string
	headerWritten bool
	intercepted   bool
}

func (w *mobileErrorWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *mobileErrorWriter) WriteHeader(status int) {
	if w.headerWritten {
		return
	}
	w.headerWritten = true
	if (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) &&
		!strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		w.intercepted = true
		w.Header().Set("Content-Type", "application/json")
		w.ResponseWriter.WriteHeader(status)
		code := "session_not_found"
		message := "接口不存在"
		if status == http.StatusMethodNotAllowed {
			code = "invalid_request"
			message = "请求方法不允许"
		}
		_ = json.NewEncoder(w.ResponseWriter).Encode(map[string]any{
			"error": map[string]any{"code": code, "message": message, "retryable": false},
		})
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mobileErrorWriter) Write(payload []byte) (int, error) {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	if w.intercepted {
		return len(payload), nil
	}
	return w.ResponseWriter.Write(payload)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) validateRequestBoundary(r *http.Request) error {
	if hasQueryToken(r.URL.Query()) {
		return newAPIError(http.StatusBadRequest, "invalid_request", "禁止在 URL 查询参数中携带 Token")
	}
	if !strings.EqualFold(strings.TrimSpace(r.Host), s.originURL.Host) {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "Host 与公网 Origin 不匹配")
	}
	if err := validateForwardedHeaders(r, s.originURL); err != nil {
		return err
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "Origin 头非法")
	}
	if len(origins) == 1 {
		origin := strings.TrimSpace(origins[0])
		if !strings.EqualFold(origin, s.publicOrigin) {
			return newAPIError(http.StatusForbidden, "origin_forbidden", "Origin 与公网 Origin 不匹配")
		}
	}
	return nil
}

func hasQueryToken(values url.Values) bool {
	for key := range values {
		lower := strings.ToLower(strings.TrimSpace(key))
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "auth") || lower == "key" {
			return true
		}
	}
	return false
}

func validateForwardedHeaders(r *http.Request, origin *url.URL) error {
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); value != "" &&
		!strings.EqualFold(value, origin.Host) {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "转发 Host 头与公网 Origin 不匹配")
	}
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); value != "" &&
		!strings.EqualFold(value, origin.Scheme) {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "转发协议头与公网 Origin 不匹配")
	}
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Port")); value != "" {
		expected := origin.Port()
		if expected == "" {
			if origin.Scheme == "https" {
				expected = "443"
			} else {
				expected = "80"
			}
		}
		if value != expected {
			return newAPIError(http.StatusForbidden, "origin_forbidden", "转发端口头与公网 Origin 不匹配")
		}
	}
	return nil
}

func (s *Server) hasExpectedOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	return origin != "" && strings.EqualFold(origin, s.publicOrigin)
}

func (s *Server) nextRESTContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), mobileRESTTimeout)
}

func (s *Server) nextMessageContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), mobileMessageTimeout)
}

func decodeJSONRequest(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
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

func mapControlError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, messaging.ErrControlInvalidRequest):
		return newAPIError(http.StatusBadRequest, "invalid_request", "请求参数无效")
	case errors.Is(err, messaging.ErrControlSessionNotFound):
		return newAPIError(http.StatusNotFound, "session_not_found", "会话不存在")
	case errors.Is(err, messaging.ErrControlRunNotFound):
		return newAPIError(http.StatusNotFound, "run_not_found", "任务记录不存在")
	case errors.Is(err, messaging.ErrTurnChanged):
		return newAPIError(http.StatusConflict, "turn_changed", "活动 turn 已变化")
	case errors.Is(err, messaging.ErrInteractionResolved):
		return newAPIError(http.StatusConflict, "interaction_resolved", "交互已解决或已过期")
	case errors.Is(err, messaging.ErrInteractionSubmitFailed):
		return newAPIError(http.StatusServiceUnavailable, "daemon_unavailable", "Codex 交互提交失败")
	case errors.Is(err, messaging.ErrConversationBusy):
		return newAPIError(http.StatusConflict, "conversation_busy", "会话当前忙碌")
	case errors.Is(err, messaging.ErrDeliveryUnknown):
		return newAPIError(http.StatusConflict, "delivery_unknown", "消息交付结果未知")
	case errors.Is(err, messaging.ErrRuntimeNotControllable):
		return newAPIError(http.StatusConflict, "conversation_busy", "当前运行时不可控")
	case errors.Is(err, messaging.ErrControlWorkspaceForbidden):
		return newAPIError(http.StatusForbidden, "workspace_forbidden", "工作空间未授权")
	case errors.Is(err, messaging.ErrControlSidecarUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "sidecar_unavailable", "Antigravity sidecar 不可用")
	case errors.Is(err, messaging.ErrControlDaemonUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "daemon_unavailable", "Codex daemon 不可用")
	case errors.Is(err, messaging.ErrControlAgyUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "agy_unavailable", "Agy 不可用")
	case errors.Is(err, messaging.ErrControlAIRunsUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
	case errors.Is(err, messaging.ErrControlRuntimeDraining):
		return newAPIError(http.StatusServiceUnavailable, "runtime_draining", "服务正在排空")
	case errors.Is(err, airuns.ErrRunNotFound):
		return newAPIError(http.StatusNotFound, "run_not_found", "任务记录不存在")
	case errors.Is(err, airuns.ErrWorkspaceForbidden):
		return newAPIError(http.StatusForbidden, "workspace_forbidden", "工作空间未授权")
	case errors.Is(err, airuns.ErrUnavailable), errors.Is(err, airuns.ErrUnsafeMetadata), errors.Is(err, airuns.ErrUnsafeInstall):
		return newAPIError(http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
	default:
		return newAPIError(http.StatusServiceUnavailable, "runtime_draining", "服务暂不可用")
	}
}
