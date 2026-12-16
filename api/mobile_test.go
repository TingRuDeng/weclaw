package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/mobile"
)

func newMobileAPITestServer(t *testing.T) (*Server, *mobile.DeviceManager) {
	t.Helper()
	cfg := config.MobileConfig{Enabled: true, PublicOrigin: "https://mobile.example.com"}
	normalized, _, err := cfg.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := mobile.NewDeviceManager(normalized,
		mobile.WithDeviceStorePath(filepath.Join(t.TempDir(), "mobile", "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer("127.0.0.1:0", WithToken("secret-token"), WithMobileDeviceManager(manager))
	return server, manager
}

func TestAPIMobilePairDevicesRevokeLocalControl(t *testing.T) {
	server, manager := newMobileAPITestServer(t)
	ts := httptest.NewServer(server.handler())
	defer ts.Close()

	request := func(method string, path string, token string, payload any) *http.Response {
		t.Helper()
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequest(method, ts.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("X-WeClaw-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := request(http.MethodPost, "/api/mobile/pair", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pair status=%d, want 401", resp.StatusCode)
	}
	resp = request(http.MethodPost, "/api/mobile/pair", "secret-token", nil)
	var offer mobile.PairOffer
	if err := json.NewDecoder(resp.Body).Decode(&offer); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || offer.PairID == "" || len(offer.Code) != 8 ||
		offer.Secret == "" || !strings.HasPrefix(offer.QRURL, "https://mobile.example.com/#pair=") {
		t.Fatalf("pair response status=%d offer=%+v", resp.StatusCode, offer)
	}
	session, err := manager.ConsumePair(mobile.PairCredentials{Secret: offer.Secret}, "native", "harmony", "Mate")
	if err != nil {
		t.Fatal(err)
	}

	resp = request(http.MethodGet, "/api/mobile/devices", "secret-token", nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("devices status=%d", resp.StatusCode)
	}
	if strings.Contains(string(raw), session.DeviceToken) || strings.Contains(string(raw), "token_hash") ||
		!strings.Contains(string(raw), session.Device.ID) {
		t.Fatalf("devices payload leaked secrets or missed metadata: %s", raw)
	}

	resp = request(http.MethodDelete, "/api/mobile/devices/"+session.Device.ID, "secret-token", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d", resp.StatusCode)
	}
	if _, err := manager.Authenticate(session.DeviceToken); !errorsIsRevoked(err) {
		t.Fatalf("revoked token err=%v", err)
	}
	resp = request(http.MethodDelete, "/api/mobile/devices/"+session.Device.ID, "secret-token", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent revoke status=%d", resp.StatusCode)
	}
	resp = request(http.MethodDelete, "/api/mobile/devices/missing", "secret-token", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing device revoke status=%d, want 404", resp.StatusCode)
	}

	// POST alias accepts {"id": ...}.
	offer2, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	session2, err := manager.ConsumePair(mobile.PairCredentials{Code: offer2.Code}, "native", "ios", "iPhone")
	if err != nil {
		t.Fatal(err)
	}
	resp = request(http.MethodPost, "/api/mobile/devices/revoke", "secret-token", map[string]string{"id": session2.Device.ID})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST revoke status=%d", resp.StatusCode)
	}
}

func TestAPIMobileDisabledReturnsUnavailable(t *testing.T) {
	server := NewServer("127.0.0.1:0")
	ts := httptest.NewServer(server.handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/mobile/devices")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled mobile status=%d, want 503", resp.StatusCode)
	}
}

func errorsIsRevoked(err error) bool {
	return err == mobile.ErrDeviceRevoked
}
