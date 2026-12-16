package mobile

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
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
	cfg := config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: origin,
		AllowInsecureHTTP: strings.HasPrefix(origin, "http://"),
	}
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
	parsed, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	return &mobileFixture{
		server: server, ts: ts, manager: manager, facade: facade,
		ag: ag, runs: runs, origin: origin, host: parsed.Host,
	}
}

func (f *mobileFixture) do(t *testing.T, method string, path string, headers map[string]string, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = f.host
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
