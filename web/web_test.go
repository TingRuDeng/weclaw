package web

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

func TestFrontendDoesNotRenderServerDataWithInnerHTML(t *testing.T) {
	data, err := fs.ReadFile(staticFS, "static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "innerHTML") {
		t.Fatal("app.js must use DOM text nodes instead of innerHTML")
	}
}

func TestFrontendShowsClaudeACPAndLocalHandoffState(t *testing.T) {
	data, err := fs.ReadFile(staticFS, "static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "a.local_command") || !strings.Contains(text, "原生额度命令") {
		t.Fatal("配置面板未展示 Claude ACP 原生额度命令状态")
	}
}

func TestLegacyWorkspaceRootsConfigIsNotExposed(t *testing.T) {
	for _, name := range []string{"static/index.html", "static/app.js"} {
		data, err := fs.ReadFile(staticFS, name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, legacy := range []string{"allowed_workspace_roots", "workspace-roots", "受限兼容入口允许的工作目录根"} {
			if strings.Contains(text, legacy) {
				t.Fatalf("%s still exposes legacy workspace roots config %q", name, legacy)
			}
		}
	}
}

func TestWebHTTPServerHasSlowClientTimeouts(t *testing.T) {
	srv := newHTTPServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("timeouts=%+v, want all server timeouts configured", srv)
	}
}

func TestWebDataDirUsesWECLAWHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WECLAW_HOME", home)
	if got := webDataDir(); got != home {
		t.Fatalf("webDataDir=%q, want %q", got, home)
	}
}

func TestProcessSignalMeansRunningOnEPERM(t *testing.T) {
	if !processSignalMeansRunning(syscall.EPERM) || processSignalMeansRunning(errors.New("missing")) {
		t.Fatal("EPERM should mean running and unrelated errors should not")
	}
}

func TestParseRuntimePIDSupportsJSONAndLegacyFormat(t *testing.T) {
	if got := parseRuntimePID([]byte(`{"pid":123,"mode":"background"}`)); got != 123 {
		t.Fatalf("json pid=%d, want 123", got)
	}
	if got := parseRuntimePID([]byte("456\n")); got != 456 {
		t.Fatalf("legacy pid=%d, want 456", got)
	}
}

func TestValidateRequiresExplicitInsecureHTTPForNonLoopback(t *testing.T) {
	if err := NewServer(Options{Addr: "0.0.0.0:39282"}).Validate(); err == nil {
		t.Fatal("non-loopback without token must fail Validate")
	}
	if err := NewServer(Options{Addr: "127.0.0.1:39282"}).Validate(); err != nil {
		t.Fatalf("loopback should be allowed: %v", err)
	}
	if err := NewServer(Options{Addr: "0.0.0.0:39282", Token: "t"}).Validate(); err == nil {
		t.Fatal("non-loopback plain HTTP must require an explicit insecure opt-in")
	}
	if err := NewServer(Options{Addr: "0.0.0.0:39282", Token: "t", AllowInsecureHTTP: true}).Validate(); err != nil {
		t.Fatalf("explicit insecure non-loopback listener should be allowed: %v", err)
	}
	if err := NewServer(Options{Addr: "0.0.0.0:39282", AllowInsecureHTTP: true}).Validate(); err == nil {
		t.Fatal("insecure non-loopback listener without token must still fail")
	}
}

func TestServerListenFailsWhenPortOccupiedAndServeWorksOnPreboundListener(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	conflictSrv := NewServer(Options{Addr: occupied.Addr().String(), Token: "secret"})
	if _, err := conflictSrv.Listen(); err == nil {
		t.Fatal("Listen must fail before opening browser when address is already in use")
	}

	srv := NewServer(Options{Addr: "127.0.0.1:0", Token: "secret"})
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen(:0) error: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/status")
	if err != nil {
		cancel()
		t.Fatalf("GET /api/status failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		cancel()
		t.Fatalf("status=%d, want 401 when token required", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
}

func TestAuthMiddleware(t *testing.T) {
	s := NewServer(Options{Addr: "127.0.0.1:39282", Token: "secret"})
	mux := http.NewServeMux()
	s.routes(mux)
	h := s.guard(mux)

	// 无 token → 401
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: want 401 got %d", rec.Code)
	}
	// 跨站 Origin → 403
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("X-WeClaw-Token", "secret")
	req.Header.Set("Origin", "http://evil.example.com")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: want 403 got %d", rec.Code)
	}
	for _, origin := range []string{
		"https://127.0.0.1:39282",
		"http://user:password@127.0.0.1:39282",
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.Header.Set("X-WeClaw-Token", "secret")
		req.Header.Set("Origin", origin)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("unsafe origin %q: want 403 got %d", origin, rec.Code)
		}
	}

	// URL query 中的 token 会进入日志和历史，不能作为 API 凭证。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status?token=secret", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query token: want 401 got %d", rec.Code)
	}
}

func TestAuthMiddlewareRejectsNonLoopbackHostWithoutToken(t *testing.T) {
	s := NewServer(Options{Addr: "127.0.0.1:39282"})
	mux := http.NewServeMux()
	s.routes(mux)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "weclaw.attacker.example"
	rec := httptest.NewRecorder()
	s.guard(mux).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%q, want forbidden", rec.Code, rec.Body.String())
	}
}

func TestWebResponsesSetSensitiveSecurityHeaders(t *testing.T) {
	s := NewServer(Options{Addr: "127.0.0.1:39282", Token: "secret"})
	mux := http.NewServeMux()
	s.routes(mux)
	rec := httptest.NewRecorder()
	s.guard(mux).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	for header, want := range map[string]string{
		"Cache-Control":          "no-store",
		"Referrer-Policy":        "no-referrer",
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Fatalf("%s=%q, want %q", header, got, want)
		}
	}
}

func TestFrontendKeepsTokenOutOfQRURL(t *testing.T) {
	data, err := fs.ReadFile(staticFS, "static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "&token=") || strings.Contains(text, "?token=") {
		t.Fatal("app.js must not place the web token in request URLs")
	}
	for _, required := range []string{"window.location.hash", "X-WeClaw-Token", "URL.createObjectURL"} {
		if !strings.Contains(text, required) {
			t.Fatalf("secure token/QR flow missing %q", required)
		}
	}
}

func TestWeChatLoginSessionIsolation(t *testing.T) {
	store := newWechatLoginStore()
	id := store.begin("qr-content-1")
	if store.statusOf(id) != "waiting" {
		t.Fatal("new session should be waiting")
	}
	if store.statusOf("bogus-id") != "expired" {
		t.Fatal("unknown login_id must not leak; expected expired")
	}
	if store.qrContentOf("bogus-id") != "" {
		t.Fatal("unknown login_id must not leak qr content")
	}
	// 过期清理
	store.now = func() time.Time { return time.Now().Add(wechatLoginTTL + time.Minute) }
	if store.statusOf(id) != "expired" {
		t.Fatal("expired session should report expired")
	}
}

func TestWeChatLoginStartExpiresPreviousSession(t *testing.T) {
	store := newWechatLoginStore()
	first := store.begin("qr-content-1")
	firstContext := store.contextOf(first)
	second := store.begin("qr-content-2")
	select {
	case <-firstContext.Done():
	case <-time.After(time.Second):
		t.Fatal("previous login poll context was not canceled")
	}
	if got := store.statusOf(first); got != "expired" {
		t.Fatalf("previous login status=%q", got)
	}
	if got := store.statusOf(second); got != "waiting" {
		t.Fatalf("current login status=%q", got)
	}
	store.setStatus(first, "confirmed")
	if got := store.statusOf(first); got != "expired" {
		t.Fatalf("late previous callback changed terminal status to %q", got)
	}
}

func TestWeChatLoginStatusRemainsReadableWhileCredentialsSave(t *testing.T) {
	store := newWechatLoginStore()
	id := store.begin("qr-content")
	started := make(chan struct{})
	release := make(chan struct{})
	store.save = func(*ilink.Credentials) error {
		close(started)
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- store.complete(id, &ilink.Credentials{ILinkBotID: "bot-1"}) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("credential save did not start")
	}
	store.now = func() time.Time { return time.Now().Add(wechatLoginTTL + time.Minute) }
	statusDone := make(chan string, 1)
	go func() { statusDone <- store.statusOf(id) }()
	select {
	case status := <-statusDone:
		if status == "expired" || status == "confirmed" {
			t.Fatalf("status while saving=%q", status)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("credential file IO blocked login status reads")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("credential save did not finish")
	}
}
