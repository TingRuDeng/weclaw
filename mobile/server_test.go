package mobile

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/internal/airuns"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/TingRuDeng/weclaw/messaging"
)

type mobileFakeAG struct {
	mu            sync.Mutex
	conversation  antigravity.Conversation
	baseline      antigravity.Baseline
	conversations []antigravity.Conversation
	listErr       error
	sent          []string
	getFn         func(ctx context.Context, id string) (antigravity.Conversation, antigravity.Baseline, error)
}

func (f *mobileFakeAG) Health(context.Context) (antigravity.Health, error) {
	return antigravity.Health{Status: "ok"}, nil
}

func (f *mobileFakeAG) ListConversations(context.Context) ([]antigravity.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]antigravity.Conversation(nil), f.conversations...), f.listErr
}

func (f *mobileFakeAG) GetConversation(ctx context.Context, id string) (antigravity.Conversation, antigravity.Baseline, error) {
	f.mu.Lock()
	fn := f.getFn
	conv := f.conversation
	baseline := f.baseline
	if conv.ID == "" {
		conv.ID = id
	}
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id)
	}
	return conv, baseline, nil
}

func (f *mobileFakeAG) setGetFn(fn func(ctx context.Context, id string) (antigravity.Conversation, antigravity.Baseline, error)) {
	f.mu.Lock()
	f.getFn = fn
	f.mu.Unlock()
}

func (f *mobileFakeAG) CreateConversation(context.Context, antigravity.CreateConversationRequest) (antigravity.Conversation, antigravity.Baseline, error) {
	return f.conversation, f.baseline, nil
}

func (f *mobileFakeAG) SendMessage(_ context.Context, _ string, content string) error {
	f.mu.Lock()
	f.sent = append(f.sent, content)
	f.mu.Unlock()
	return nil
}

func (f *mobileFakeAG) Observe(context.Context, string, string, int64) (antigravity.ObserveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return antigravity.ObserveResult{Conversation: f.conversation, NextFileID: f.baseline.FileID, NextOffset: f.baseline.Offset}, nil
}

type mobileFakeRuns struct {
	mu       sync.Mutex
	pollReq  airuns.PollRequest
	runID    string
	pollRaw  json.RawMessage
	pollErr  error
	diffRaw  json.RawMessage
	diffErr  error
	pollHits int
	diffHits int
}

func (f *mobileFakeRuns) Poll(_ context.Context, request airuns.PollRequest) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pollHits++
	f.pollReq = request
	return f.pollRaw, f.pollErr
}

func (f *mobileFakeRuns) Diff(_ context.Context, runID string) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffHits++
	f.runID = runID
	return f.diffRaw, f.diffErr
}

type mobileFixture struct {
	server  *Server
	ts      *httptest.Server
	manager *DeviceManager
	facade  *messaging.ControlFacade
	ag      *mobileFakeAG
	runs    *mobileFakeRuns
	origin  string
	host    string
}

func newMobileFixture(t *testing.T, origin string) *mobileFixture {
	t.Helper()
	return newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: origin,
		AllowInsecureHTTP: strings.HasPrefix(origin, "http://"),
	})
}

func newMobileFixtureWithConfig(t *testing.T, cfg config.MobileConfig) *mobileFixture {
	t.Helper()
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "mobile", "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	ag := &mobileFakeAG{
		conversation: antigravity.Conversation{ID: "conv-a", Title: "AG 任务", RunState: "RUN_STATE_IDLE"},
	}
	handler := messaging.NewHandler(nil, nil)
	handler.SetAntigravityClient(ag)
	facade := handler.ControlFacade()
	runs := &mobileFakeRuns{
		pollRaw: json.RawMessage(`{"selected":{"key":"run-a"},"runs":[]}`),
		diffRaw: json.RawMessage(`{"diffMode":"working-tree","truncated":false,"files":[]}`),
	}
	server, err := NewServer(normalized, facade, WithDeviceManager(manager), WithRunsClient(runs))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		ts.Close()
		server.Close()
		facade.Close()
	})
	parsed, err := url.Parse(normalized.PublicOrigin)
	if err != nil {
		t.Fatal(err)
	}
	return &mobileFixture{
		server: server, ts: ts, manager: manager, facade: facade,
		ag: ag, runs: runs, origin: normalized.PublicOrigin, host: parsed.Host,
	}
}

func (f *mobileFixture) do(t *testing.T, method string, path string, headers map[string]string, body string) *http.Response {
	t.Helper()
	return f.doWithHost(t, method, path, f.host, headers, body)
}

func (f *mobileFixture) doWithHost(t *testing.T, method string, path string, host string, headers map[string]string, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (f *mobileFixture) pairWeb(t *testing.T) (string, string, Device) {
	t.Helper()
	offer, err := f.manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{
		"Content-Type": "application/json", "Origin": f.origin,
	}, `{"code":"`+offer.Code+`","clientType":"web","platform":"web","deviceName":"iPhone PWA"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("web pair status=%d body=%s", resp.StatusCode, payload)
	}
	var payload struct {
		Device       Device                 `json:"device"`
		CSRFToken    string                 `json:"csrfToken"`
		Capabilities messaging.Capabilities `json:"capabilities"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.CSRFToken == "" || !payload.Capabilities.Send {
		t.Fatalf("web pair payload = %+v", payload)
	}
	rawSetCookie := resp.Header.Get("Set-Cookie")
	if rawSetCookie == "" {
		t.Fatal("web pair must set session cookie")
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("missing parsed cookie")
	}
	cookie := cookies[0]
	if strings.Contains(rawSetCookie, "deviceToken") {
		t.Fatal("cookie header leaked deviceToken")
	}
	return cookie.Name + "=" + cookie.Value, payload.CSRFToken, payload.Device
}

func (f *mobileFixture) pairNative(t *testing.T) (string, Device) {
	t.Helper()
	offer, err := f.manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{
		"Content-Type": "application/json",
	}, `{"secret":"`+offer.Secret+`","clientType":"native","platform":"harmony","deviceName":"Mate"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("native pair status=%d body=%s", resp.StatusCode, payload)
	}
	if len(resp.Cookies()) != 0 {
		t.Fatal("native pair must not set cookies")
	}
	var payload struct {
		Device      Device `json:"device"`
		DeviceToken string `json:"deviceToken"`
		CSRFToken   string `json:"csrfToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.DeviceToken == "" || payload.CSRFToken != "" {
		t.Fatalf("native pair payload = %+v", payload)
	}
	return payload.DeviceToken, payload.Device
}

func TestMobileRejectsLocalAPIAndForgedRequests(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	for _, path := range []string{
		"/api/send", "/api/runtime/restart/prepare", "/api/codex/accounts",
		"/api/traces", "/api/terminal-outbox/state", "/api/config",
	} {
		resp := f.do(t, http.MethodGet, path, nil, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s status=%d, want 404", path, resp.StatusCode)
		}
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		host    string
		path    string
		status  int
	}{
		{name: "forged host", headers: map[string]string{}, host: "evil.example.com", path: "/mobile/v1/session", status: http.StatusForbidden},
		{name: "forged origin", headers: map[string]string{"Origin": "https://evil.example.com"}, path: "/mobile/v1/session", status: http.StatusForbidden},
		{name: "forged forwarded host", headers: map[string]string{"X-Forwarded-Host": "evil.example.com"}, path: "/mobile/v1/session", status: http.StatusForbidden},
		{name: "query token", headers: map[string]string{}, path: "/mobile/v1/session?token=abc", status: http.StatusBadRequest},
		{name: "query device token", headers: map[string]string{}, path: "/mobile/v1/session?deviceToken=abc", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, f.ts.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = f.host
			if req.Host == "" {
				req.Host = f.host
			}
			if tc.host != "" {
				req.Host = tc.host
			} else if tc.name != "forged host" {
				req.Host = f.host
			}
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestPairWebNativeAuthBindingAndCSRF(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	cookie, csrf, webDevice := f.pairWeb(t)
	if webDevice.ClientType != "web" {
		t.Fatalf("device = %+v", webDevice)
	}

	// HTTPS Cookie attributes.
	offer, _ := f.manager.CreatePair()
	rawResp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{"Content-Type": "application/json"},
		`{"secret":"`+offer.Secret+`","clientType":"web"}`)
	rawCookie := rawResp.Header.Get("Set-Cookie")
	rawResp.Body.Close()
	for _, want := range []string{"__Host-weclaw-mobile=", "Path=/", "HttpOnly", "Secure", "SameSite=Strict", "Max-Age=2592000"} {
		if !strings.Contains(rawCookie, want) {
			t.Fatalf("Set-Cookie = %q, missing %q", rawCookie, want)
		}
	}

	// Session read for web.
	resp := f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Cookie": cookie}, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"csrfToken"`) {
		t.Fatalf("web session status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}

	// Strict credential binding: web cookie cannot use Bearer, native token cannot use Cookie.
	webToken := strings.TrimPrefix(cookie, "__Host-weclaw-mobile=")
	resp = f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Authorization": "Bearer " + webToken}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("web token via bearer status=%d, want 401", resp.StatusCode)
	}
	nativeToken, nativeDevice := f.pairNative(t)
	if nativeDevice.ClientType != "native" || nativeDevice.Platform != "harmony" {
		t.Fatalf("native device = %+v", nativeDevice)
	}
	resp = f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Authorization": "Bearer " + nativeToken}, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"csrfToken"`) {
		t.Fatalf("native session status=%d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("native response must not allow credentials")
	}
	resp = f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Cookie": "__Host-weclaw-mobile=" + nativeToken}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("native token via cookie status=%d, want 401", resp.StatusCode)
	}
	resp = f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{
		"Authorization": "Bearer " + nativeToken, "Cookie": cookie,
	}, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("mixed credentials status=%d, want 401", resp.StatusCode)
	}

	// Web write guards.
	messagePath := "/mobile/v1/sessions/antigravity/conv-a/messages"
	writeHeaders := func(origin, csrfValue, contentType string) map[string]string {
		headers := map[string]string{"Cookie": cookie}
		if origin != "" {
			headers["Origin"] = origin
		}
		if csrfValue != "" {
			headers[csrfHeader] = csrfValue
		}
		if contentType != "" {
			headers["Content-Type"] = contentType
		}
		return headers
	}
	cases := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{name: "missing origin", headers: writeHeaders("", csrf, "application/json"), status: http.StatusForbidden},
		{name: "wrong origin", headers: writeHeaders("https://evil.example.com", csrf, "application/json"), status: http.StatusForbidden},
		{name: "missing csrf", headers: writeHeaders(f.origin, "", "application/json"), status: http.StatusForbidden},
		{name: "wrong content type", headers: writeHeaders(f.origin, csrf, "text/plain"), status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.do(t, http.MethodPost, messagePath, tc.headers, `{"text":"hi","clientMessageId":"m1"}`)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
	resp = f.do(t, http.MethodPost, messagePath, writeHeaders(f.origin, csrf, "application/json"),
		`{"text":"hi","clientMessageId":"m1"}`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("valid web send status=%d body=%s", resp.StatusCode, body)
	}

	// DELETE session revokes and clears cookie.
	resp = f.do(t, http.MethodDelete, "/mobile/v1/session", writeHeaders(f.origin, csrf, ""), "")
	rawClear := resp.Header.Get("Set-Cookie")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(rawClear, "Max-Age=0") {
		t.Fatalf("delete session status=%d cookie=%q", resp.StatusCode, rawClear)
	}
	resp = f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Cookie": cookie}, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "session_revoked") {
		t.Fatalf("revoked session status=%d body=%s", resp.StatusCode, body)
	}
}

func TestHTTPCompatibilityCookieNameAndTTL(t *testing.T) {
	f := newMobileFixture(t, "http://mobile.example.com")
	offer, err := f.manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{"Content-Type": "application/json"},
		`{"secret":"`+offer.Secret+`","clientType":"web"}`)
	rawCookie := resp.Header.Get("Set-Cookie")
	resp.Body.Close()
	if !strings.Contains(rawCookie, "weclaw-mobile=") || strings.Contains(rawCookie, "__Host-") {
		t.Fatalf("http cookie = %q", rawCookie)
	}
	if strings.Contains(rawCookie, "Secure") || !strings.Contains(rawCookie, "Max-Age=604800") {
		t.Fatalf("http cookie attributes = %q", rawCookie)
	}
}

func TestPairAtomicSingleConsumeAttemptsExpiryAndSharedRecord(t *testing.T) {
	cfg := config.MobileConfig{Enabled: true, PublicOrigin: "https://mobile.example.com"}
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := manager.ConsumePair(PairCredentials{Code: offer.Code}, "native", "harmony", "Mate")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent pair successes = %d, want 1", successes)
	}
	if _, err := manager.ConsumePair(PairCredentials{Secret: offer.Secret}, "native", "", ""); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("secret after code consumption err=%v, want invalid", err)
	}

	// Four failures keep record, fifth invalidates it.
	offer, _ = manager.CreatePair()
	for i := 0; i < 4; i++ {
		if _, err := manager.ConsumePair(PairCredentials{Secret: "wrong"}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
			t.Fatalf("wrong attempt %d err=%v", i, err)
		}
	}
	if _, err := manager.ConsumePair(PairCredentials{Code: offer.Code}, "web", "", ""); err != nil {
		t.Fatalf("correct code after 4 failures err=%v", err)
	}
	offer, _ = manager.CreatePair()
	for i := 0; i < 5; i++ {
		_, _ = manager.ConsumePair(PairCredentials{Secret: "wrong"}, "web", "", "")
	}
	if _, err := manager.ConsumePair(PairCredentials{Secret: offer.Secret}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("record must be invalidated after 5 failures, err=%v", err)
	}

	// Expiry with injected clock.
	now := time.Now()
	expiring, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "devices-exp.json")),
		WithDeviceClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	expireOffer, _ := expiring.CreatePair()
	now = now.Add(5*time.Minute + time.Second)
	if _, err := expiring.ConsumePair(PairCredentials{Secret: expireOffer.Secret}, "web", "", ""); !errors.Is(err, ErrPairExpired) {
		t.Fatalf("expired pair err=%v, want ErrPairExpired", err)
	}
}

func TestPairThrottleReturnsRateLimited(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	var last *http.Response
	for i := 0; i < 11; i++ {
		if last != nil {
			last.Body.Close()
		}
		last = f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{"Content-Type": "application/json"},
			`{"secret":"wrong-secret"}`)
	}
	defer last.Body.Close()
	if last.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th pair attempt status=%d, want 429", last.StatusCode)
	}
}

func TestRevokeClosesActiveSSEAndRejectsRequests(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	token, device := f.pairNative(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+"/mobile/v1/inbox/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = f.host
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		resp.Header.Get("X-Accel-Buffering") != "no" ||
		!strings.Contains(resp.Header.Get("Cache-Control"), "no-cache") {
		t.Fatalf("SSE headers = %#v", resp.Header)
	}
	reader := bufio.NewReader(resp.Body)
	if event := readSSEEvent(t, reader); event != "snapshot" {
		t.Fatalf("first SSE event = %q, want snapshot", event)
	}
	// Revoke from the local manager path, mirroring the API revoke endpoint.
	if _, err := f.manager.Revoke(device.ID); err != nil {
		t.Fatal(err)
	}
	eventCh := make(chan string, 1)
	go func() {
		event, err := readSSEEventErr(reader)
		if err == nil {
			eventCh <- event
			return
		}
		eventCh <- "closed"
	}()
	select {
	case event := <-eventCh:
		if event != "session.revoked" && event != "closed" {
			t.Fatalf("revoke SSE event = %q", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE connection did not close after device revoke")
	}
	check := f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Authorization": "Bearer " + token}, "")
	body, _ := io.ReadAll(check.Body)
	check.Body.Close()
	if check.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "session_revoked") {
		t.Fatalf("revoked device request status=%d body=%s", check.StatusCode, body)
	}
}

func TestSSERevokeAbortsBlockedSnapshotWithoutBusinessSnapshot(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	token, device := f.pairNative(t)
	entered := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	f.ag.setGetFn(func(ctx context.Context, id string) (antigravity.Conversation, antigravity.Baseline, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case canceled <- struct{}{}:
		default:
		}
		return antigravity.Conversation{}, antigravity.Baseline{}, ctx.Err()
	})
	type responseResult struct {
		resp *http.Response
		err  error
	}
	responseCh := make(chan responseResult, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, f.ts.URL+"/mobile/v1/sessions/antigravity/conv-a/events", nil)
		if err != nil {
			responseCh <- responseResult{err: err}
			return
		}
		req.Host = f.host
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		responseCh <- responseResult{resp: resp, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot read did not start")
	}
	if _, err := f.manager.Revoke(device.ID); err != nil {
		t.Fatal(err)
	}
	var result responseResult
	select {
	case result = <-responseCh:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE request was not aborted by revoke")
	}
	if result.err != nil {
		t.Fatalf("request error = %v", result.err)
	}
	defer result.resp.Body.Close()
	body, _ := io.ReadAll(result.resp.Body)
	if result.resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s, want 401", result.resp.StatusCode, body)
	}
	if strings.Contains(string(body), "event: snapshot") || strings.Contains(result.resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("revoked snapshot request leaked business snapshot: headers=%v body=%s", result.resp.Header, body)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("snapshot context was not canceled by revoke")
	}
}

func TestSSEExpiryClosesStreamAndRejectsSession(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	token, device := f.pairNative(t)
	expiresAt := time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339)
	f.manager.mu.Lock()
	f.manager.devices[device.ID].Device.ExpiresAt = expiresAt
	f.manager.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+"/mobile/v1/inbox/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = f.host
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	if event := readSSEEvent(t, reader); event != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", event)
	}
	eventCh := make(chan string, 1)
	go func() {
		event, err := readSSEEventErr(reader)
		if err != nil {
			eventCh <- "closed"
			return
		}
		eventCh <- event
	}()
	select {
	case event := <-eventCh:
		if event != "session.revoked" && event != "closed" {
			t.Fatalf("expiry event = %q", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expired SSE stream did not close")
	}
	check := f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Authorization": "Bearer " + token}, "")
	body, _ := io.ReadAll(check.Body)
	check.Body.Close()
	if check.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "session_expired") {
		t.Fatalf("expired session status=%d body=%s", check.StatusCode, body)
	}
}

func readSSEEvent(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	event, err := readSSEEventErr(reader)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func readSSEEventErr(reader *bufio.Reader) (string, error) {
	event := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" {
				return event, nil
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
}

func TestRunsEndpointsWhitelistErrorsAndDiffQueryGuard(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	token, _ := f.pairNative(t)
	auth := map[string]string{"Authorization": "Bearer " + token}
	resp := f.do(t, http.MethodGet,
		"/mobile/v1/runs?scope=all&workspace=w&conversationId=c&task=t&selectedRunKey=run-a&consoleHeightPx=999",
		auth, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"selected"`) {
		t.Fatalf("runs status=%d body=%s", resp.StatusCode, body)
	}
	if f.runs.pollReq.Scope != "all" || f.runs.pollReq.Workspace != "w" ||
		f.runs.pollReq.ConversationID != "c" || f.runs.pollReq.Task != "t" ||
		f.runs.pollReq.SelectedRunKey != "run-a" {
		t.Fatalf("poll request = %+v", f.runs.pollReq)
	}

	resp = f.do(t, http.MethodGet, "/mobile/v1/runs/run-a/diff?repo=evil&baseRef=x", auth, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || f.runs.diffHits != 0 {
		t.Fatalf("diff forbidden query status=%d hits=%d", resp.StatusCode, f.runs.diffHits)
	}
	resp = f.do(t, http.MethodGet, "/mobile/v1/runs/run-a/diff", auth, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || f.runs.runID != "run-a" || !strings.Contains(string(body), `"diffMode"`) {
		t.Fatalf("diff status=%d runID=%q body=%s", resp.StatusCode, f.runs.runID, body)
	}

	f.runs.pollErr = airuns.ErrRunNotFound
	resp = f.do(t, http.MethodGet, "/mobile/v1/runs", auth, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "run_not_found") {
		t.Fatalf("run_not_found status=%d body=%s", resp.StatusCode, body)
	}
	f.runs.pollErr = nil
	f.runs.diffErr = airuns.ErrWorkspaceForbidden
	resp = f.do(t, http.MethodGet, "/mobile/v1/runs/run-a/diff", auth, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "workspace_forbidden") {
		t.Fatalf("workspace_forbidden status=%d body=%s", resp.StatusCode, body)
	}
	f.runs.diffErr = airuns.ErrUnavailable
	resp = f.do(t, http.MethodGet, "/mobile/v1/runs/run-a/diff", auth, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ai_runs_unavailable status=%d", resp.StatusCode)
	}
}

func newMobileListenServer(t *testing.T, cfg config.MobileConfig) *Server {
	t.Helper()
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(normalized, nil, WithDeviceManager(manager))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func TestMobileMultiOriginRequestBoundary(t *testing.T) {
	f := newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		PublicOrigin: "https://mobile.example.com",
		ExtraOrigins: []string{"https://tail.example.com"},
	})
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		status  int
	}{
		{
			name:   "extra host accepted",
			host:   "tail.example.com",
			status: http.StatusUnauthorized,
		},
		{
			name:    "extra host with matching origin accepted",
			host:    "tail.example.com",
			headers: map[string]string{"Origin": "https://tail.example.com"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "primary origin cannot target extra host",
			host:    "tail.example.com",
			headers: map[string]string{"Origin": "https://mobile.example.com"},
			status:  http.StatusForbidden,
		},
		{
			name:    "extra origin cannot target primary host",
			host:    "mobile.example.com",
			headers: map[string]string{"Origin": "https://tail.example.com"},
			status:  http.StatusForbidden,
		},
		{
			name: "extra forwarded headers match extra host",
			host: "tail.example.com",
			headers: map[string]string{
				"X-Forwarded-Host": "tail.example.com", "X-Forwarded-Proto": "https", "X-Forwarded-Port": "443",
			},
			status: http.StatusUnauthorized,
		},
		{
			name:    "primary forwarded host rejected on extra host",
			host:    "tail.example.com",
			headers: map[string]string{"X-Forwarded-Host": "mobile.example.com"},
			status:  http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.doWithHost(t, http.MethodGet, "/mobile/v1/session", tc.host, tc.headers, "")
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestHasExpectedOriginMatchesRequestHost(t *testing.T) {
	f := newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		PublicOrigin: "https://mobile.example.com",
		ExtraOrigins: []string{"https://tail.example.com"},
	})
	req := httptest.NewRequest(http.MethodPost, "https://tail.example.com/mobile/v1/session", nil)
	req.Host = "tail.example.com"
	req.Header.Set("Origin", "https://tail.example.com")
	if !f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = false for matching extra host and origin")
	}
	req.Header.Set("Origin", "https://mobile.example.com")
	if f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = true for origin belonging to another host")
	}
	req.Host = "mobile.example.com"
	req.Header.Set("Origin", "https://tail.example.com")
	if f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = true for mismatched extra origin")
	}
}

func TestListenAllSkipsUnavailableExtraAddr(t *testing.T) {
	probe, probeErr := net.Listen("tcp", "192.0.2.1:0")
	if probeErr == nil {
		_ = probe.Close()
		t.Skip("environment allows binding TEST-NET address")
	}
	if !errors.Is(probeErr, syscall.EADDRNOTAVAIL) {
		t.Skipf("environment returned non-EADDRNOTAVAIL error: %v", probeErr)
	}
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:        []string{"192.0.2.1:0"},
		PublicOrigin:      "https://mobile.example.com",
		AllowInsecureHTTP: true,
	})
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatalf("ListenAll() error = %v", err)
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	if len(listeners) != 1 {
		t.Fatalf("len(listeners) = %d, want 1", len(listeners))
	}
}

func TestListenAllClosesOpenedListenersOnExtraBindError(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:   []string{"127.0.0.1:" + strconv.Itoa(port)},
		PublicOrigin: "https://mobile.example.com",
	})
	listeners, err := server.ListenAll()
	if err == nil {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		t.Fatal("ListenAll() error = nil, want extra bind error")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("ListenAll() error = %v, want EADDRINUSE", err)
	}
	if len(listeners) != 0 {
		t.Fatalf("listeners = %#v, want none", listeners)
	}
}

func TestListenAllMainBindErrorFails(t *testing.T) {
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:   []string{"127.0.0.1:0"},
		PublicOrigin: "https://mobile.example.com",
	})
	server.addrs = []string{"127.0.0.1:notaport", "127.0.0.1:0"}
	listeners, err := server.ListenAll()
	if err == nil {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		t.Fatal("ListenAll() error = nil, want main bind error")
	}
	if len(listeners) != 0 {
		t.Fatalf("listeners = %#v, want none", listeners)
	}
}

func TestServeAllServesEveryListenerAndShutsDown(t *testing.T) {
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:   []string{"localhost:0"},
		PublicOrigin: "https://mobile.example.com",
		ExtraOrigins: []string{"https://tail.example.com"},
	})
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 2 {
		t.Fatalf("len(listeners) = %d, want 2", len(listeners))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()
	for index, host := range []string{"mobile.example.com", "tail.example.com"} {
		req, err := http.NewRequest(http.MethodGet, "http://"+listeners[index].Addr().String()+"/mobile/v1/session", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("listener %d request error = %v", index, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("listener %d status = %d, want 401", index, resp.StatusCode)
		}
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeAll() did not exit after context cancellation")
	}
}

func TestServeAllReturnsListenerErrorAndShutsDownPeers(t *testing.T) {
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:   []string{"localhost:0"},
		PublicOrigin: "https://mobile.example.com",
	})
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 2 {
		t.Fatalf("len(listeners) = %d, want 2", len(listeners))
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(context.Background(), listeners) }()
	_ = listeners[0].Close()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("ServeAll() error = nil, want listener error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeAll() did not exit after listener error")
	}
	conn, dialErr := net.DialTimeout("tcp", listeners[1].Addr().String(), time.Second)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatal("peer listener still accepting after ServeAll error shutdown")
	}
}

func TestServeAllListenerBindingMatching(t *testing.T) {
	t.Run("custom listeners bypass ListenAll", func(t *testing.T) {
		const extraAddr = "192.0.2.40:0"
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:0",
			ExtraAddrs:        []string{extraAddr},
			PublicOrigin:      "http://mobile.example.com",
			AllowInsecureHTTP: true,
		})
		extraAttempted := make(chan struct{}, 1)
		server.listenFn = func(network, address string) (net.Listener, error) {
			if address == extraAddr {
				select {
				case extraAttempted <- struct{}{}:
				default:
				}
				return nil, &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
			}
			return net.Listen(network, address)
		}
		server.extraRebindInterval = 5 * time.Millisecond

		mainLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		extraLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			_ = mainLn.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = mainLn.Close()
			_ = extraLn.Close()
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- server.ServeAll(ctx, []net.Listener{mainLn, extraLn}) }()

		assertMobileRootOK(t, mainLn.Addr().String())
		assertMobileRootOK(t, extraLn.Addr().String())
		select {
		case <-extraAttempted:
			t.Fatal("bound custom extra addr triggered duplicate rebind")
		case <-time.After(30 * time.Millisecond):
		}

		_ = extraLn.Close()
		select {
		case <-extraAttempted:
		case <-time.After(2 * time.Second):
			t.Fatal("custom extra addr was not retried after listener failure")
		}
		assertMobileRootOK(t, mainLn.Addr().String())

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("ServeAll() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ServeAll() did not exit after context cancellation")
		}
	})

	t.Run("reordered ListenAll listeners keep extra ownership", func(t *testing.T) {
		const extraAddr = "localhost:0"
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:0",
			ExtraAddrs:        []string{extraAddr},
			PublicOrigin:      "http://mobile.example.com",
			AllowInsecureHTTP: true,
		})
		var extraCalls atomic.Int32
		extraAttempted := make(chan struct{}, 1)
		server.listenFn = func(network, address string) (net.Listener, error) {
			if address == extraAddr && extraCalls.Add(1) > 1 {
				select {
				case extraAttempted <- struct{}{}:
				default:
				}
				return nil, &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
			}
			return net.Listen(network, address)
		}
		server.extraRebindInterval = 5 * time.Millisecond

		listeners, err := server.ListenAll()
		if err != nil {
			t.Fatalf("ListenAll() error = %v", err)
		}
		if len(listeners) != 2 {
			t.Fatalf("len(listeners) = %d, want 2", len(listeners))
		}
		mainLn, extraLn := listeners[0], listeners[1]
		t.Cleanup(func() {
			_ = mainLn.Close()
			_ = extraLn.Close()
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		// 重排后附加监听器在首位，仍应按 listener 归属识别为主服务之外的附加监听器。
		go func() { errCh <- server.ServeAll(ctx, []net.Listener{extraLn, mainLn}) }()

		assertMobileRootOK(t, mainLn.Addr().String())
		assertMobileRootOK(t, extraLn.Addr().String())
		select {
		case <-extraAttempted:
			t.Fatal("bound reordered extra addr triggered duplicate rebind")
		case <-time.After(30 * time.Millisecond):
		}

		_ = extraLn.Close()
		select {
		case <-extraAttempted:
		case <-time.After(2 * time.Second):
			t.Fatal("reordered extra addr was not retried after listener failure")
		}
		assertMobileRootOK(t, mainLn.Addr().String())

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("ServeAll() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ServeAll() did not exit after context cancellation")
		}
	})
}

func getMobileRoot(addr, host string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	client := &http.Client{Timeout: 2 * time.Second}
	return client.Do(req)
}

func assertMobileRootOK(t *testing.T, addr string) {
	t.Helper()
	resp, err := getMobileRoot(addr, "mobile.example.com")
	if err != nil {
		t.Fatalf("GET / on %s error = %v", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / on %s status = %d, want 200", addr, resp.StatusCode)
	}
	if got := resp.Header.Get("X-WeClaw-Mobile"); got != "1" {
		t.Fatalf("GET / on %s X-WeClaw-Mobile = %q, want 1", addr, got)
	}
}

func TestServeAllRebindsExtraAddrWhenItBecomesAvailable(t *testing.T) {
	const extraAddr = "192.0.2.10:0"
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:        []string{extraAddr},
		PublicOrigin:      "http://mobile.example.com",
		AllowInsecureHTTP: true,
	})
	var attempts atomic.Int32
	extraReady := make(chan string, 1)
	server.listenFn = func(network, address string) (net.Listener, error) {
		if address != extraAddr {
			return net.Listen(network, address)
		}
		if attempts.Add(1) <= 2 {
			return nil, &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			select {
			case extraReady <- ln.Addr().String():
			default:
			}
		}
		return ln, err
	}
	server.extraRebindInterval = 5 * time.Millisecond

	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatalf("ListenAll() error = %v", err)
	}
	if len(listeners) != 1 {
		t.Fatalf("len(listeners) = %d, want 1", len(listeners))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()

	var extraListenAddr string
	select {
	case extraListenAddr = <-extraReady:
	case <-time.After(2 * time.Second):
		t.Fatal("extra addr was not rebound after EADDRNOTAVAIL")
	}
	assertMobileRootOK(t, extraListenAddr)
	if attempts.Load() < 3 {
		t.Fatalf("extra bind attempts = %d, want at least 3", attempts.Load())
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after context cancellation")
	}
}

func TestServeAllExtraListenerFailureKeepsMainAndRebinds(t *testing.T) {
	const extraAddr = "192.0.2.20:0"
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:        []string{extraAddr},
		PublicOrigin:      "http://mobile.example.com",
		AllowInsecureHTTP: true,
	})
	var attempts atomic.Int32
	rebound := make(chan string, 1)
	server.listenFn = func(network, address string) (net.Listener, error) {
		if address != extraAddr {
			return net.Listen(network, address)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		if attempts.Add(1) > 1 {
			select {
			case rebound <- ln.Addr().String():
			default:
			}
		}
		return ln, nil
	}
	server.extraRebindInterval = 5 * time.Millisecond

	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatalf("ListenAll() error = %v", err)
	}
	if len(listeners) != 2 {
		t.Fatalf("len(listeners) = %d, want 2", len(listeners))
	}
	mainAddr := listeners[0].Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()

	assertMobileRootOK(t, mainAddr)
	assertMobileRootOK(t, listeners[1].Addr().String())
	_ = listeners[1].Close()

	assertMobileRootOK(t, mainAddr)
	var reboundAddr string
	select {
	case reboundAddr = <-rebound:
	case <-time.After(2 * time.Second):
		t.Fatal("extra addr was not rebound after listener failure")
	}
	assertMobileRootOK(t, mainAddr)
	assertMobileRootOK(t, reboundAddr)
	if attempts.Load() < 2 {
		t.Fatalf("extra bind attempts = %d, want at least 2", attempts.Load())
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after context cancellation")
	}
}

func TestServeAllRebindCancelRaceClosesListener(t *testing.T) {
	const extraAddr = "192.0.2.30:0"
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		ExtraAddrs:        []string{extraAddr},
		PublicOrigin:      "http://mobile.example.com",
		AllowInsecureHTTP: true,
	})
	var attempts atomic.Int32
	bindEntered := make(chan struct{}, 1)
	bindGate := make(chan struct{})
	boundListener := make(chan net.Listener, 1)
	server.listenFn = func(network, address string) (net.Listener, error) {
		if address != extraAddr {
			return net.Listen(network, address)
		}
		if attempts.Add(1) == 1 {
			return nil, &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
		}
		select {
		case bindEntered <- struct{}{}:
		default:
		}
		<-bindGate
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		select {
		case boundListener <- ln:
		default:
		}
		return ln, nil
	}
	server.extraRebindInterval = 5 * time.Millisecond

	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatalf("ListenAll() error = %v", err)
	}
	if len(listeners) != 1 {
		t.Fatalf("len(listeners) = %d, want 1", len(listeners))
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()

	select {
	case <-bindEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("extra rebind did not start")
	}
	cancel()
	close(bindGate)
	var ln net.Listener
	select {
	case ln = <-boundListener:
	case <-time.After(2 * time.Second):
		t.Fatal("extra listener was not created")
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after cancellation race")
	}
	acceptErr := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		acceptErr <- err
	}()
	select {
	case err := <-acceptErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("rebound listener Accept() error = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rebound listener leaked after ServeAll returned")
	}
}

func TestMobileStaticUIRootProbeMarkerOnHeadAndGet(t *testing.T) {
	f := newMobileFixture(t, "https://mobile.example.com")
	resp := f.do(t, http.MethodHead, "/", nil, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD / status=%d bodyLen=%d", resp.StatusCode, len(body))
	}
	if got := resp.Header.Get("X-WeClaw-Mobile"); got != "1" {
		t.Fatalf("HEAD / X-WeClaw-Mobile = %q, want 1", got)
	}
	resp = f.do(t, http.MethodGet, "/", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status=%d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-WeClaw-Mobile"); got != "1" {
		t.Fatalf("GET / X-WeClaw-Mobile = %q, want 1", got)
	}
}

func TestMobileRequestBoundaryAcceptsDefaultPorts(t *testing.T) {
	f := newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		PublicOrigin: "https://mobile.example.com:443",
		ExtraOrigins: []string{"https://tail.example.com:443"},
	})
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		status  int
	}{
		{
			name:   "primary host without port",
			host:   "mobile.example.com",
			status: http.StatusUnauthorized,
		},
		{
			name:   "primary host with default port",
			host:   "mobile.example.com:443",
			status: http.StatusUnauthorized,
		},
		{
			name:    "host explicit default port origin without port",
			host:    "mobile.example.com:443",
			headers: map[string]string{"Origin": "https://mobile.example.com"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "host without port origin explicit default port",
			host:    "mobile.example.com",
			headers: map[string]string{"Origin": "https://mobile.example.com:443"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "extra host explicit default port with matching origin",
			host:    "tail.example.com:443",
			headers: map[string]string{"Origin": "https://tail.example.com:443"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "cross origin extra host with primary origin",
			host:    "tail.example.com:443",
			headers: map[string]string{"Origin": "https://mobile.example.com:443"},
			status:  http.StatusForbidden,
		},
		{
			name:    "cross origin primary host with extra origin",
			host:    "mobile.example.com",
			headers: map[string]string{"Origin": "https://tail.example.com"},
			status:  http.StatusForbidden,
		},
		{
			name: "forwarded host explicit default port accepted",
			host: "mobile.example.com:443",
			headers: map[string]string{
				"X-Forwarded-Host": "mobile.example.com:443", "X-Forwarded-Proto": "https", "X-Forwarded-Port": "443",
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "forwarded port mismatch rejected",
			host: "mobile.example.com:443",
			headers: map[string]string{
				"X-Forwarded-Host": "mobile.example.com", "X-Forwarded-Proto": "https", "X-Forwarded-Port": "80",
			},
			status: http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.doWithHost(t, http.MethodGet, "/mobile/v1/session", tc.host, tc.headers, "")
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestMobileRequestBoundaryAcceptsHTTPDefaultPort(t *testing.T) {
	f := newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		AllowInsecureHTTP: true,
		PublicOrigin:      "http://192.168.1.10:80",
	})
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		status  int
	}{
		{
			name:   "host without port",
			host:   "192.168.1.10",
			status: http.StatusUnauthorized,
		},
		{
			name:   "host explicit port 80",
			host:   "192.168.1.10:80",
			status: http.StatusUnauthorized,
		},
		{
			name:    "origin explicit port 80",
			host:    "192.168.1.10:80",
			headers: map[string]string{"Origin": "http://192.168.1.10:80"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "origin without port",
			host:    "192.168.1.10",
			headers: map[string]string{"Origin": "http://192.168.1.10"},
			status:  http.StatusUnauthorized,
		},
		{
			name:    "https origin rejected for http host",
			host:    "192.168.1.10:80",
			headers: map[string]string{"Origin": "https://192.168.1.10"},
			status:  http.StatusForbidden,
		},
		{
			name: "forwarded port 80 accepted",
			host: "192.168.1.10:80",
			headers: map[string]string{
				"X-Forwarded-Host": "192.168.1.10:80", "X-Forwarded-Proto": "http", "X-Forwarded-Port": "80",
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "forwarded port 443 rejected",
			host: "192.168.1.10:80",
			headers: map[string]string{
				"X-Forwarded-Host": "192.168.1.10", "X-Forwarded-Proto": "http", "X-Forwarded-Port": "443",
			},
			status: http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.doWithHost(t, http.MethodGet, "/mobile/v1/session", tc.host, tc.headers, "")
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestHasExpectedOriginNormalizesDefaultPorts(t *testing.T) {
	f := newMobileFixtureWithConfig(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0",
		PublicOrigin: "https://mobile.example.com:443",
		ExtraOrigins: []string{"https://tail.example.com:443"},
	})
	req := httptest.NewRequest(http.MethodPost, "https://tail.example.com/mobile/v1/session", nil)
	req.Host = "tail.example.com:443"
	req.Header.Set("Origin", "https://tail.example.com:443")
	if !f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = false for explicit default ports")
	}
	req.Host = "tail.example.com"
	req.Header.Set("Origin", "https://tail.example.com")
	if !f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = false for normalized default ports")
	}
	req.Host = "tail.example.com:443"
	req.Header.Set("Origin", "https://mobile.example.com:443")
	if f.server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = true for cross-origin default port header")
	}
}

type dynamicIPState struct {
	mu        sync.Mutex
	ips       []netip.Addr
	err       error
	scans     int
	errorScan int
}

func (s *dynamicIPState) set(ips ...netip.Addr) {
	s.mu.Lock()
	s.ips = append([]netip.Addr(nil), ips...)
	s.err = nil
	s.mu.Unlock()
}

func (s *dynamicIPState) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *dynamicIPState) list() ([]netip.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scans++
	if s.err != nil {
		s.errorScan++
		return nil, s.err
	}
	return append([]netip.Addr(nil), s.ips...), nil
}

func (s *dynamicIPState) errorScans() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errorScan
}

func waitForMobileCondition(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if condition() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func dynamicBindingSnapshot(server *Server) map[string]*dynamicBinding {
	server.stateMu.Lock()
	defer server.stateMu.Unlock()
	result := make(map[string]*dynamicBinding, len(server.dynamicBindings))
	for addr, binding := range server.dynamicBindings {
		result[addr] = binding
	}
	return result
}

func dynamicOriginSnapshot(server *Server) []string {
	server.stateMu.Lock()
	defer server.stateMu.Unlock()
	origins := make([]string, 0, len(server.dynamicOrigins))
	for origin := range server.dynamicOrigins {
		origins = append(origins, origin)
	}
	return origins
}

func managerDynamicOriginSnapshot(manager *DeviceManager) []string {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return append([]string(nil), manager.dynamicOrigins...)
}

func mobileRequestStatus(addr, host string, headers map[string]string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/mobile/v1/session", nil)
	if err != nil {
		return 0, err
	}
	req.Host = host
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func TestListenAllDynamicPrivateIPs(t *testing.T) {
	t.Run("binds available and skips failed dynamic addr", func(t *testing.T) {
		state := &dynamicIPState{}
		state.set(netip.MustParseAddr("10.0.0.10"), netip.MustParseAddr("10.0.0.11"))
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
			AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
		})
		server.listPrivateIPsFn = state.list
		server.listenFn = func(network, address string) (net.Listener, error) {
			switch {
			case strings.HasPrefix(address, "10.0.0.11:"):
				return nil, &net.OpError{Op: "listen", Net: "tcp", Err: syscall.EADDRNOTAVAIL}
			case strings.HasPrefix(address, "10.0.0.10:"):
				return net.Listen("tcp", "127.0.0.1:0")
			default:
				return net.Listen(network, address)
			}
		}
		listeners, err := server.ListenAll()
		if err != nil {
			t.Fatalf("ListenAll() error = %v", err)
		}
		defer func() {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		}()
		if len(listeners) != 2 {
			t.Fatalf("len(listeners) = %d, want 2", len(listeners))
		}
		port, err := listenerPort(listeners[0])
		if err != nil {
			t.Fatal(err)
		}
		dynamicAddr := net.JoinHostPort("10.0.0.10", port)
		origin, _, err := dynamicOriginForAddr(dynamicAddr)
		if err != nil {
			t.Fatal(err)
		}
		bindings := dynamicBindingSnapshot(server)
		if len(bindings) != 1 || bindings[dynamicAddr] == nil {
			t.Fatalf("dynamicBindings = %#v, want only %s", bindings, dynamicAddr)
		}
		if origins := dynamicOriginSnapshot(server); len(origins) != 1 || origins[0] != origin {
			t.Fatalf("dynamicOrigins = %#v, want [%s]", origins, origin)
		}
		if got := managerDynamicOriginSnapshot(server.manager); len(got) != 1 || got[0] != origin {
			t.Fatalf("manager dynamic origins = %#v, want [%s]", got, origin)
		}
		server.stateMu.Lock()
		dynamicBindingCount := 0
		for _, binding := range server.listenerBindings {
			if binding.dynamic {
				dynamicBindingCount++
			}
		}
		server.stateMu.Unlock()
		if dynamicBindingCount != 1 {
			t.Fatalf("dynamic listenerBindings = %d, want 1", dynamicBindingCount)
		}
	})

	t.Run("static config addresses take priority", func(t *testing.T) {
		port := reserveLoopbackPort(t)
		portText := strconv.Itoa(port)
		extraAddr := net.JoinHostPort("192.168.1.10", portText)
		state := &dynamicIPState{}
		state.set(netip.MustParseAddr("192.168.1.10"), netip.MustParseAddr("127.0.0.1"))
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:" + portText,
			ExtraAddrs:        []string{extraAddr},
			PublicOrigin:      "http://mobile.example.com",
			AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
		})
		server.listPrivateIPsFn = state.list
		server.listenFn = func(network, address string) (net.Listener, error) {
			if address == extraAddr {
				return net.Listen("tcp", "127.0.0.1:0")
			}
			return net.Listen(network, address)
		}
		listeners, err := server.ListenAll()
		if err != nil {
			t.Fatalf("ListenAll() error = %v", err)
		}
		defer func() {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		}()
		if len(listeners) != 2 {
			t.Fatalf("len(listeners) = %d, want 2 static listeners", len(listeners))
		}
		if bindings := dynamicBindingSnapshot(server); len(bindings) != 0 {
			t.Fatalf("dynamicBindings = %#v, want none for static addresses", bindings)
		}
		if origins := managerDynamicOriginSnapshot(server.manager); len(origins) != 0 {
			t.Fatalf("manager dynamic origins = %#v, want none", origins)
		}
	})
}

func TestServeAllDynamicPrivateIPLifecycle(t *testing.T) {
	state := &dynamicIPState{}
	state.set(netip.MustParseAddr("10.0.0.5"))
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
		AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
	})
	server.listPrivateIPsFn = state.list
	server.extraRebindInterval = 5 * time.Millisecond
	server.listenFn = func(network, address string) (net.Listener, error) {
		if strings.HasPrefix(address, "10.0.0.") {
			return net.Listen("tcp", "127.0.0.1:0")
		}
		return net.Listen(network, address)
	}
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	port, err := listenerPort(listeners[0])
	if err != nil {
		t.Fatal(err)
	}
	addr5 := net.JoinHostPort("10.0.0.5", port)
	origin5, _, err := dynamicOriginForAddr(addr5)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()

	var lnAddr5 string
	waitForMobileCondition(t, "dynamic 10.0.0.5 serving", func() bool {
		bindings := dynamicBindingSnapshot(server)
		binding := bindings[addr5]
		if binding == nil || binding.listener == nil {
			return false
		}
		lnAddr5 = binding.listener.Addr().String()
		status, err := mobileRequestStatus(lnAddr5, addr5, nil)
		return err == nil && status == http.StatusUnauthorized
	})
	if status, err := mobileRequestStatus(lnAddr5, addr5, map[string]string{"Origin": origin5}); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("dynamic matching origin status = %d err = %v, want 401", status, err)
	}
	if status, err := mobileRequestStatus(lnAddr5, addr5, map[string]string{"Origin": "http://evil.example.com"}); err != nil || status != http.StatusForbidden {
		t.Fatalf("dynamic mismatched origin status = %d err = %v, want 403", status, err)
	}
	if status, err := mobileRequestStatus(lnAddr5, "mobile.example.com", map[string]string{"Origin": origin5}); err != nil || status != http.StatusForbidden {
		t.Fatalf("dynamic origin against public host status = %d err = %v, want 403", status, err)
	}
	if status, err := mobileRequestStatus(lnAddr5, addr5, map[string]string{
		"X-Forwarded-Host": addr5, "X-Forwarded-Proto": "http", "X-Forwarded-Port": port,
	}); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("dynamic matching forwarded headers status = %d err = %v, want 401", status, err)
	}
	if status, err := mobileRequestStatus(lnAddr5, addr5, map[string]string{
		"X-Forwarded-Host": addr5, "X-Forwarded-Proto": "http", "X-Forwarded-Port": "443",
	}); err != nil || status != http.StatusForbidden {
		t.Fatalf("dynamic mismatched forwarded port status = %d err = %v, want 403", status, err)
	}

	state.set(netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6"))
	addr6 := net.JoinHostPort("10.0.0.6", port)
	origin6, _, err := dynamicOriginForAddr(addr6)
	if err != nil {
		t.Fatal(err)
	}
	var lnAddr6 string
	waitForMobileCondition(t, "dynamic 10.0.0.6 added", func() bool {
		bindings := dynamicBindingSnapshot(server)
		binding := bindings[addr6]
		if binding == nil || binding.listener == nil {
			return false
		}
		lnAddr6 = binding.listener.Addr().String()
		status, err := mobileRequestStatus(lnAddr6, addr6, nil)
		return err == nil && status == http.StatusUnauthorized
	})
	if origins := managerDynamicOriginSnapshot(server.manager); len(origins) != 2 ||
		origins[0] != origin5 || origins[1] != origin6 {
		t.Fatalf("manager dynamic origins = %#v, want [%s %s]", origins, origin5, origin6)
	}

	state.setErr(errors.New("interface snapshot failed"))
	waitForMobileCondition(t, "scan error observed", func() bool {
		return state.errorScans() > 0
	})
	if bindings := dynamicBindingSnapshot(server); len(bindings) != 2 {
		t.Fatalf("dynamicBindings after scan error = %#v, want 2 retained", bindings)
	}
	if origins := managerDynamicOriginSnapshot(server.manager); len(origins) != 2 {
		t.Fatalf("manager dynamic origins after scan error = %#v, want 2 retained", origins)
	}
	if status, err := mobileRequestStatus(lnAddr5, addr5, nil); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("retained dynamic listener status = %d err = %v, want 401", status, err)
	}

	oldBinding := dynamicBindingSnapshot(server)[addr5]
	if oldBinding == nil || oldBinding.listener == nil {
		t.Fatal("missing dynamic binding before removal")
	}
	state.set(netip.MustParseAddr("10.0.0.6"))
	waitForMobileCondition(t, "dynamic 10.0.0.5 removed", func() bool {
		bindings := dynamicBindingSnapshot(server)
		_, has5 := bindings[addr5]
		_, has6 := bindings[addr6]
		return !has5 && has6
	})
	if origins := managerDynamicOriginSnapshot(server.manager); len(origins) != 1 || origins[0] != origin6 {
		t.Fatalf("manager dynamic origins after removal = %#v, want [%s]", origins, origin6)
	}
	acceptErr := make(chan error, 1)
	go func() {
		_, err := oldBinding.listener.Accept()
		acceptErr <- err
	}()
	select {
	case err := <-acceptErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("removed dynamic listener Accept() error = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("removed dynamic listener was not closed")
	}
	if status, err := mobileRequestStatus(lnAddr6, addr5, map[string]string{"Origin": origin5}); err != nil || status != http.StatusForbidden {
		t.Fatalf("removed dynamic origin status = %d err = %v, want 403", status, err)
	}

	state.set()
	waitForMobileCondition(t, "all dynamic bindings removed", func() bool {
		return len(dynamicBindingSnapshot(server)) == 0 &&
			len(managerDynamicOriginSnapshot(server.manager)) == 0
	})
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after context cancellation")
	}
	if origins := managerDynamicOriginSnapshot(server.manager); len(origins) != 0 {
		t.Fatalf("manager dynamic origins after stop = %#v, want empty", origins)
	}
}

func TestDynamicServeListenerAbnormalExitRemovesBinding(t *testing.T) {
	state := &dynamicIPState{}
	state.set(netip.MustParseAddr("10.0.0.7"))
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
		AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
	})
	handler := messaging.NewHandler(nil, nil)
	facade := handler.ControlFacade()
	t.Cleanup(facade.Close)
	server.control = facade
	server.listPrivateIPsFn = state.list
	server.extraRebindInterval = 5 * time.Millisecond
	server.listenFn = func(network, address string) (net.Listener, error) {
		if strings.HasPrefix(address, "10.0.0.") {
			return net.Listen("tcp", "127.0.0.1:0")
		}
		return net.Listen(network, address)
	}
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	port, err := listenerPort(listeners[0])
	if err != nil {
		t.Fatal(err)
	}
	addr7 := net.JoinHostPort("10.0.0.7", port)
	binding := dynamicBindingSnapshot(server)[addr7]
	if binding == nil || binding.listener == nil {
		t.Fatal("missing dynamic binding for 10.0.0.7")
	}
	state.setErr(errors.New("scan failed"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()
	waitForMobileCondition(t, "dynamic 10.0.0.7 serving", func() bool {
		status, err := mobileRequestStatus(binding.listener.Addr().String(), addr7, nil)
		return err == nil && status == http.StatusUnauthorized
	})
	offer, err := server.manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	session, err := server.manager.ConsumePair(PairCredentials{Secret: offer.Secret}, "native", "harmony", "Mate")
	if err != nil {
		t.Fatal(err)
	}
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet,
		"http://"+binding.listener.Addr().String()+"/mobile/v1/inbox/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Host = addr7
	sseReq.Header.Set("Authorization", "Bearer "+session.DeviceToken)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("dynamic SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseReader := bufio.NewReader(sseResp.Body)
	if event := readSSEEvent(t, sseReader); event != "snapshot" {
		t.Fatalf("dynamic SSE first event = %q, want snapshot", event)
	}
	if err := binding.listener.Close(); err != nil {
		t.Fatal(err)
	}
	waitForMobileCondition(t, "abnormal dynamic listener cleanup", func() bool {
		return len(dynamicBindingSnapshot(server)) == 0 &&
			len(dynamicOriginSnapshot(server)) == 0 &&
			len(managerDynamicOriginSnapshot(server.manager)) == 0
	})
	sseClosed := make(chan string, 1)
	go func() {
		if _, err := readSSEEventErr(sseReader); err != nil {
			sseClosed <- "closed"
			return
		}
		sseClosed <- "event"
	}()
	select {
	case result := <-sseClosed:
		if result != "closed" {
			t.Fatalf("dynamic SSE remained open after abnormal listener exit: %s", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old dynamic SSE connection remained open after abnormal listener exit")
	}
	assertMobileRootOK(t, listeners[0].Addr().String())
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after context cancellation")
	}
}

func TestServeAllDynamicBindCancelRaceClosesListener(t *testing.T) {
	state := &dynamicIPState{}
	state.set()
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
		AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
	})
	server.listPrivateIPsFn = state.list
	server.extraRebindInterval = 5 * time.Millisecond
	bindEntered := make(chan struct{}, 1)
	bindGate := make(chan struct{})
	boundListener := make(chan net.Listener, 1)
	server.listenFn = func(network, address string) (net.Listener, error) {
		if !strings.HasPrefix(address, "10.0.0.") {
			return net.Listen(network, address)
		}
		select {
		case bindEntered <- struct{}{}:
		default:
		}
		<-bindGate
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		select {
		case boundListener <- ln:
		default:
		}
		return ln, nil
	}
	listeners, err := server.ListenAll()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- server.ServeAll(ctx, listeners) }()
	state.set(netip.MustParseAddr("10.0.0.8"))
	select {
	case <-bindEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("dynamic bind did not start")
	}
	cancel()
	close(bindGate)
	var ln net.Listener
	select {
	case ln = <-boundListener:
	case <-time.After(2 * time.Second):
		t.Fatal("dynamic listener was not created")
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeAll() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeAll() did not exit after cancellation race")
	}
	acceptErr := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		acceptErr <- err
	}()
	select {
	case err := <-acceptErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("cancel-race dynamic listener Accept() error = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel-race dynamic listener leaked")
	}
	if len(dynamicBindingSnapshot(server)) != 0 || len(dynamicOriginSnapshot(server)) != 0 ||
		len(managerDynamicOriginSnapshot(server.manager)) != 0 {
		t.Fatal("cancel-race dynamic state was not cleaned")
	}
}

func TestCloseClearsDynamicOriginsAndStopsDynamicServers(t *testing.T) {
	t.Run("before ServeAll closes dynamic listeners", func(t *testing.T) {
		state := &dynamicIPState{}
		state.set(netip.MustParseAddr("10.0.0.9"))
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
			AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
		})
		server.listPrivateIPsFn = state.list
		server.listenFn = func(network, address string) (net.Listener, error) {
			if strings.HasPrefix(address, "10.0.0.") {
				return net.Listen("tcp", "127.0.0.1:0")
			}
			return net.Listen(network, address)
		}
		listeners, err := server.ListenAll()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		}()
		port, err := listenerPort(listeners[0])
		if err != nil {
			t.Fatal(err)
		}
		addr9 := net.JoinHostPort("10.0.0.9", port)
		binding := dynamicBindingSnapshot(server)[addr9]
		if binding == nil || binding.listener == nil {
			t.Fatal("missing dynamic binding for 10.0.0.9")
		}
		if err := server.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if len(dynamicBindingSnapshot(server)) != 0 || len(dynamicOriginSnapshot(server)) != 0 ||
			len(managerDynamicOriginSnapshot(server.manager)) != 0 {
			t.Fatal("Close() did not clear dynamic state")
		}
		acceptErr := make(chan error, 1)
		go func() {
			_, err := binding.listener.Accept()
			acceptErr <- err
		}()
		select {
		case err := <-acceptErr:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("closed dynamic listener Accept() error = %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close() did not close dynamic listener")
		}
		var wg sync.WaitGroup
		server.syncDynamicAddrs(&wg)
		if len(dynamicBindingSnapshot(server)) != 0 {
			t.Fatal("syncDynamicAddrs added binding after Close()")
		}
	})

	t.Run("while serving shuts down dynamic server and blocks additions", func(t *testing.T) {
		state := &dynamicIPState{}
		state.set(netip.MustParseAddr("10.0.0.9"))
		server := newMobileListenServer(t, config.MobileConfig{
			Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
			AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
		})
		server.listPrivateIPsFn = state.list
		server.extraRebindInterval = 5 * time.Millisecond
		server.listenFn = func(network, address string) (net.Listener, error) {
			if strings.HasPrefix(address, "10.0.0.") {
				return net.Listen("tcp", "127.0.0.1:0")
			}
			return net.Listen(network, address)
		}
		listeners, err := server.ListenAll()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		}()
		port, err := listenerPort(listeners[0])
		if err != nil {
			t.Fatal(err)
		}
		addr9 := net.JoinHostPort("10.0.0.9", port)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- server.ServeAll(ctx, listeners) }()
		var dynamicAddr string
		waitForMobileCondition(t, "dynamic 10.0.0.9 serving before Close", func() bool {
			binding := dynamicBindingSnapshot(server)[addr9]
			if binding == nil || binding.listener == nil {
				return false
			}
			dynamicAddr = binding.listener.Addr().String()
			status, err := mobileRequestStatus(dynamicAddr, addr9, nil)
			return err == nil && status == http.StatusUnauthorized
		})
		if err := server.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		waitForMobileCondition(t, "Close shuts down dynamic server", func() bool {
			_, err := mobileRequestStatus(dynamicAddr, addr9, nil)
			return err != nil && len(dynamicBindingSnapshot(server)) == 0
		})
		state.set(netip.MustParseAddr("10.0.0.10"))
		time.Sleep(30 * time.Millisecond)
		if len(dynamicBindingSnapshot(server)) != 0 ||
			len(managerDynamicOriginSnapshot(server.manager)) != 0 {
			t.Fatal("dynamic binding added after Close()")
		}
		assertMobileRootOK(t, listeners[0].Addr().String())
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("ServeAll() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ServeAll() did not exit after context cancellation")
		}
	})
}

func TestDynamicOriginDefaultPortNormalizationAndSnapshot(t *testing.T) {
	server := newMobileListenServer(t, config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: "http://mobile.example.com",
		AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
	})
	dynamicOrigin, err := url.Parse("http://192.168.1.10")
	if err != nil {
		t.Fatal(err)
	}
	server.stateMu.Lock()
	server.dynamicOrigins["http://192.168.1.10"] = dynamicOrigin
	server.stateMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "http://192.168.1.10:80/mobile/v1/session", nil)
	req.Host = "192.168.1.10:80"
	req.Header.Set("Origin", "http://192.168.1.10:80")
	if err := server.validateRequestBoundary(req); err != nil {
		t.Fatalf("validateRequestBoundary() error = %v", err)
	}
	if !server.hasExpectedOrigin(req) {
		t.Fatal("hasExpectedOrigin() = false for dynamic default port")
	}
	req.Header.Set("X-Forwarded-Host", "192.168.1.10")
	req.Header.Set("X-Forwarded-Proto", "http")
	req.Header.Set("X-Forwarded-Port", "80")
	if err := server.validateRequestBoundary(req); err != nil {
		t.Fatalf("validateRequestBoundary() forwarded port 80 error = %v", err)
	}
	req.Header.Set("X-Forwarded-Port", "443")
	if err := server.validateRequestBoundary(req); err == nil {
		t.Fatal("validateRequestBoundary() accepted mismatched forwarded port")
	}
	req = httptest.NewRequest(http.MethodGet, "http://192.168.1.10:81/mobile/v1/session", nil)
	req.Host = "192.168.1.10:81"
	if err := server.validateRequestBoundary(req); err == nil {
		t.Fatal("validateRequestBoundary() accepted non-origin port")
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := 0; index < 100; index++ {
				request := httptest.NewRequest(http.MethodGet, "http://192.168.1.10:80/mobile/v1/session", nil)
				request.Host = "192.168.1.10:80"
				_ = server.matchedOriginForHost(request)
				_ = server.hasExpectedOrigin(request)
				_ = server.validateRequestBoundary(request)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for index := 0; index < 100; index++ {
			server.stateMu.Lock()
			if index%2 == 0 {
				server.dynamicOrigins = map[string]*url.URL{"http://192.168.1.10": dynamicOrigin}
			} else {
				server.dynamicOrigins = map[string]*url.URL{}
			}
			server.stateMu.Unlock()
		}
	}()
	wg.Wait()
}
