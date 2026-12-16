package mobile

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/messaging"
)

func newUIFixture(t *testing.T, aiRunsEnabled bool, withRuns bool) *mobileFixture {
	t.Helper()
	const origin = "https://mobile.example.com"
	cfg := config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:0", PublicOrigin: origin,
		AIRuns: config.MobileAIRunsConfig{Enabled: aiRunsEnabled},
	}
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewDeviceManager(normalized, WithDeviceStorePath(filepath.Join(t.TempDir(), "mobile", "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	handler := messaging.NewHandler(nil, nil)
	facade := handler.ControlFacade()
	options := []Option{WithDeviceManager(manager)}
	var runs *mobileFakeRuns
	if withRuns {
		runs = &mobileFakeRuns{
			pollRaw: json.RawMessage(`{"selected":{"key":"run-a"},"runs":[]}`),
			diffRaw: json.RawMessage(`{"diffMode":"working-tree","truncated":false,"files":[]}`),
		}
		options = append(options, WithRunsClient(runs))
	}
	server, err := NewServer(normalized, facade, options...)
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
		runs: runs, origin: origin, host: parsed.Host,
	}
}

func TestMobileStaticUIAssetsAndSecurityHeaders(t *testing.T) {
	f := newUIFixture(t, true, true)
	cases := []struct {
		path        string
		contentType string
		cache       string
		withCSP     bool
	}{
		{path: "/", contentType: "text/html; charset=utf-8", cache: "no-store", withCSP: true},
		{path: "/manifest.webmanifest", contentType: "application/manifest+json; charset=utf-8", cache: "no-store", withCSP: true},
		{path: "/static/app.js", contentType: "text/javascript; charset=utf-8", cache: "no-cache", withCSP: true},
		{path: "/static/bridge.js", contentType: "text/javascript; charset=utf-8", cache: "no-cache", withCSP: true},
		{path: "/static/render.js", contentType: "text/javascript; charset=utf-8", cache: "no-cache", withCSP: true},
		{path: "/static/state.js", contentType: "text/javascript; charset=utf-8", cache: "no-cache", withCSP: true},
		{path: "/static/app.css", contentType: "text/css; charset=utf-8", cache: "no-cache", withCSP: true},
		{path: "/static/icon.svg", contentType: "image/svg+xml", cache: "no-cache", withCSP: true},
	}
	const wantCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			resp := f.do(t, http.MethodGet, tc.path, nil, "")
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status=%d body=%s", tc.path, resp.StatusCode, body)
			}
			if got := resp.Header.Get("Content-Type"); got != tc.contentType {
				t.Fatalf("Content-Type=%q, want %q", got, tc.contentType)
			}
			if got := resp.Header.Get("Cache-Control"); got != tc.cache {
				t.Fatalf("Cache-Control=%q, want %q", got, tc.cache)
			}
			if tc.withCSP && resp.Header.Get("Content-Security-Policy") != wantCSP {
				t.Fatalf("CSP=%q", resp.Header.Get("Content-Security-Policy"))
			}
			if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("security headers=%v", resp.Header)
			}
			if tc.path == "/" {
				html := string(body)
				for _, want := range []string{`<meta name="color-scheme" content="light dark"`, `<div id="app"`, "/static/app.js", "/manifest.webmanifest"} {
					if !strings.Contains(html, want) {
						t.Fatalf("index.html missing %q", want)
					}
				}
			}
			if tc.path == "/manifest.webmanifest" {
				var manifest map[string]any
				if err := json.Unmarshal(body, &manifest); err != nil {
					t.Fatalf("manifest JSON error: %v", err)
				}
				if manifest["start_url"] != "/" {
					t.Fatalf("manifest start_url=%v", manifest["start_url"])
				}
			}
		})
	}

	resp := f.do(t, http.MethodHead, "/", nil, "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD / status=%d bodyLen=%d", resp.StatusCode, len(body))
	}
	resp = f.do(t, http.MethodHead, "/static/app.js", nil, "")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD /static/app.js status=%d bodyLen=%d", resp.StatusCode, len(body))
	}
}

func TestMobileStaticUINeverEmbedsTestsAndRejectsTraversal(t *testing.T) {
	f := newUIFixture(t, false, false)
	if _, err := fs.ReadFile(mobileStaticFS, "static/app.test.mjs"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("app.test.mjs must not be embedded, err=%v", err)
	}
	resp := f.do(t, http.MethodGet, "/static/app.test.mjs", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("app.test.mjs status=%d, want 404", resp.StatusCode)
	}
	for _, path := range []string{
		"/static/../server.go",
		"/static/%2e%2e/server.go",
		"/static/..%2fserver.go",
		"/static/./app.js",
		"/static/sub/../app.js",
		"/static/",
		"/static/unknown.js",
	} {
		req := httptest.NewRequest(http.MethodGet, "https://"+f.host+"/", nil)
		req.Host = f.host
		req.URL.Path = path
		rec := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status=%d, want 404", path, rec.Code)
		}
	}
}

func TestMobileStaticUIBoundaryAndAPINotFound(t *testing.T) {
	f := newUIFixture(t, true, true)
	for _, path := range []string{"/api/send", "/api/config", "/api/mobile/pair", "/api/", "/unknown"} {
		resp := f.do(t, http.MethodGet, path, nil, "")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s status=%d body=%s, want 404", path, resp.StatusCode, body)
		}
	}
	request := func(method, path, host string, headers map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, f.ts.URL+path, nil)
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
	cases := []struct {
		name    string
		path    string
		host    string
		headers map[string]string
		status  int
	}{
		{name: "root forged host", path: "/", host: "evil.example.com", status: http.StatusForbidden},
		{name: "root forged forwarded host", path: "/", host: f.host, headers: map[string]string{"X-Forwarded-Host": "evil.example.com"}, status: http.StatusForbidden},
		{name: "root query token", path: "/?token=abc", host: f.host, status: http.StatusBadRequest},
		{name: "manifest query secret", path: "/manifest.webmanifest?secret=abc", host: f.host, status: http.StatusBadRequest},
		{name: "static query token", path: "/static/app.js?token=abc", host: f.host, status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := request(http.MethodGet, tc.path, tc.host, tc.headers)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestMobilePairAndSessionExposeAIRunsFeatureFlag(t *testing.T) {
	for _, tc := range []struct {
		name          string
		aiRunsEnabled bool
		withRuns      bool
		want          bool
	}{
		{name: "enabled with runs client", aiRunsEnabled: true, withRuns: true, want: true},
		{name: "enabled without runs client", aiRunsEnabled: true, withRuns: false, want: false},
		{name: "disabled with runs client", aiRunsEnabled: false, withRuns: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUIFixture(t, tc.aiRunsEnabled, tc.withRuns)
			offer, err := f.manager.CreatePair()
			if err != nil {
				t.Fatal(err)
			}
			var pairPayload struct {
				CSRFToken string          `json:"csrfToken"`
				Features  map[string]bool `json:"features"`
			}
			resp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{
				"Content-Type": "application/json", "Origin": f.origin,
			}, `{"code":"`+offer.Code+`","clientType":"web","platform":"web"}`)
			if err := json.NewDecoder(resp.Body).Decode(&pairPayload); err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("web pair status=%d", resp.StatusCode)
			}
			if got, ok := pairPayload.Features["aiRuns"]; !ok || got != tc.want {
				t.Fatalf("web pair features.aiRuns=%v ok=%v, want %v", got, ok, tc.want)
			}
			cookies := resp.Cookies()
			if len(cookies) == 0 {
				t.Fatal("web pair missing cookie")
			}
			cookie := cookies[0].Name + "=" + cookies[0].Value
			sessionResp := f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{"Cookie": cookie}, "")
			var sessionPayload struct {
				Features map[string]bool `json:"features"`
			}
			if err := json.NewDecoder(sessionResp.Body).Decode(&sessionPayload); err != nil {
				t.Fatal(err)
			}
			sessionResp.Body.Close()
			if sessionResp.StatusCode != http.StatusOK {
				t.Fatalf("web session status=%d", sessionResp.StatusCode)
			}
			if got, ok := sessionPayload.Features["aiRuns"]; !ok || got != tc.want {
				t.Fatalf("web session features.aiRuns=%v ok=%v, want %v", got, ok, tc.want)
			}

			nativeOffer, err := f.manager.CreatePair()
			if err != nil {
				t.Fatal(err)
			}
			var nativePair struct {
				DeviceToken string          `json:"deviceToken"`
				Features    map[string]bool `json:"features"`
			}
			nativeResp := f.do(t, http.MethodPost, "/mobile/v1/pair", map[string]string{
				"Content-Type": "application/json",
			}, `{"secret":"`+nativeOffer.Secret+`","clientType":"native","platform":"harmony"}`)
			if err := json.NewDecoder(nativeResp.Body).Decode(&nativePair); err != nil {
				t.Fatal(err)
			}
			nativeResp.Body.Close()
			if nativeResp.StatusCode != http.StatusOK || nativePair.DeviceToken == "" {
				t.Fatalf("native pair status=%d token=%q", nativeResp.StatusCode, nativePair.DeviceToken)
			}
			if got, ok := nativePair.Features["aiRuns"]; !ok || got != tc.want {
				t.Fatalf("native pair features.aiRuns=%v ok=%v, want %v", got, ok, tc.want)
			}
			nativeSession := f.do(t, http.MethodGet, "/mobile/v1/session", map[string]string{
				"Authorization": "Bearer " + nativePair.DeviceToken,
			}, "")
			var nativeSessionPayload struct {
				Features map[string]bool `json:"features"`
			}
			if err := json.NewDecoder(nativeSession.Body).Decode(&nativeSessionPayload); err != nil {
				t.Fatal(err)
			}
			nativeSession.Body.Close()
			if nativeSession.StatusCode != http.StatusOK {
				t.Fatalf("native session status=%d", nativeSession.StatusCode)
			}
			if got, ok := nativeSessionPayload.Features["aiRuns"]; !ok || got != tc.want {
				t.Fatalf("native session features.aiRuns=%v ok=%v, want %v", got, ok, tc.want)
			}
		})
	}
}
