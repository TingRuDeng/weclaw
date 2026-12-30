package mobile

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TingRuDeng/weclaw/config"
)

func mobileTestConfig(origin string) config.MobileConfig {
	return config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:18012", PublicOrigin: origin,
		AllowInsecureHTTP: strings.HasPrefix(origin, "http://"),
	}
}

func TestDeviceStorePersistsOnlyHashWithPrivatePermissions(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "mobile", "devices.json")
	manager, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(storePath))
	if err != nil {
		t.Fatal(err)
	}
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	session, err := manager.ConsumePair(PairCredentials{Secret: offer.Secret}, "native", "harmony", "Mate")
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("store mode = %o, want 600", fileInfo.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(storePath))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("store dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), session.DeviceToken) {
		t.Fatal("raw device token must not be persisted")
	}
	var stored struct {
		Devices []struct {
			ID        string `json:"id"`
			TokenHash string `json:"token_hash"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Devices) != 1 || stored.Devices[0].TokenHash == "" ||
		len(stored.Devices[0].TokenHash) != 64 {
		t.Fatalf("stored devices = %#v", stored)
	}

	reloaded, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(storePath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.Authenticate(session.DeviceToken); err != nil {
		t.Fatalf("reloaded Authenticate err = %v", err)
	}
	if _, err := reloaded.Revoke(session.Device.ID); err != nil {
		t.Fatal(err)
	}
	afterRevoke, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(storePath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := afterRevoke.Authenticate(session.DeviceToken); !errors.Is(err, ErrDeviceRevoked) {
		t.Fatalf("reloaded revoked token err = %v, want ErrDeviceRevoked", err)
	}
}

func TestDeviceStoreRejectsSymlinkAndLoosePermissions(t *testing.T) {
	t.Run("symlink file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mobile")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte(`{"version":1,"devices":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "devices.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(link)); err == nil {
			t.Fatal("NewDeviceManager() error=nil, want symlink rejection")
		}
	})
	t.Run("loose file permissions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mobile", "devices.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"version":1,"devices":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(path)); err == nil {
			t.Fatal("NewDeviceManager() error=nil, want 0644 rejection")
		}
	})
	t.Run("symlink directory", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), "mobile")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(linkDir, "devices.json")
		if _, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"), WithDeviceStorePath(path)); err == nil {
			t.Fatal("NewDeviceManager() error=nil, want directory symlink rejection")
		}
	})
}

func TestDeviceAuthenticationExpiry(t *testing.T) {
	now := time.Now()
	manager, err := NewDeviceManager(mobileTestConfig("http://mobile.example.com"),
		WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")),
		WithDeviceClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	session, err := manager.ConsumePair(PairCredentials{Code: offer.Code}, "web", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if session.Device.ExpiresAt != now.Add(webHTTPDeviceTTL).UTC().Format(time.RFC3339) {
		t.Fatalf("http web device expiry = %q", session.Device.ExpiresAt)
	}
	now = now.Add(webHTTPDeviceTTL + time.Second)
	if _, err := manager.Authenticate(session.DeviceToken); !errors.Is(err, ErrDeviceExpired) {
		t.Fatalf("expired Authenticate err = %v, want ErrDeviceExpired", err)
	}
}

func TestCreatePairKeepsOnlyOneActiveRecord(t *testing.T) {
	manager, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"),
		WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	first, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ConsumePair(PairCredentials{Code: first.Code}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("old pair code err=%v, want invalid", err)
	}
	if _, err := manager.ConsumePair(PairCredentials{Secret: first.Secret}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("old pair secret err=%v, want invalid", err)
	}
	if _, err := manager.ConsumePair(PairCredentials{Code: second.Code}, "web", "", ""); err != nil {
		t.Fatalf("current pair code err=%v", err)
	}
	third, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := manager.ConsumePair(PairCredentials{Secret: "wrong"}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
			t.Fatalf("wrong attempt %d err=%v", i, err)
		}
	}
	if _, err := manager.ConsumePair(PairCredentials{Secret: third.Secret}, "web", "", ""); err != nil {
		t.Fatalf("current pair secret err=%v", err)
	}
	fourth, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		_, _ = manager.ConsumePair(PairCredentials{Secret: "wrong"}, "web", "", "")
	}
	if _, err := manager.ConsumePair(PairCredentials{Code: fourth.Code}, "web", "", ""); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("fifth wrong attempt must invalidate current pair: %v", err)
	}
}

func TestCreatePairQRURLIncludesExtraOrigins(t *testing.T) {
	manager, err := NewDeviceManager(config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:18012",
		PublicOrigin: "https://mobile.example.com",
		ExtraOrigins: []string{"https://tail.example.com", "https://lan.example.com"},
	}, WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "https://mobile.example.com/#pair=" + offer.Secret
	if !strings.HasPrefix(offer.QRURL, prefix) {
		t.Fatalf("QRURL = %q, want prefix %q", offer.QRURL, prefix)
	}
	beforeFragment := strings.SplitN(offer.QRURL, "#", 2)[0]
	if strings.Contains(beforeFragment, "?") || strings.Contains(beforeFragment, "&") {
		t.Fatalf("QRURL query leaked outside fragment: %q", offer.QRURL)
	}
	fragment := strings.TrimPrefix(offer.QRURL, prefix)
	values, err := url.ParseQuery(strings.TrimPrefix(fragment, "&"))
	if err != nil {
		t.Fatal(err)
	}
	if values.Get("origins") != "https://tail.example.com,https://lan.example.com" {
		t.Fatalf("origins = %q", values.Get("origins"))
	}
}

func TestCreatePairQRURLKeepsLegacyFormatWithoutExtraOrigins(t *testing.T) {
	manager, err := NewDeviceManager(mobileTestConfig("https://mobile.example.com"),
		WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://mobile.example.com/#pair=" + offer.Secret; offer.QRURL != want {
		t.Fatalf("QRURL = %q, want %q", offer.QRURL, want)
	}
}

func TestSetDynamicOriginsNormalizesDedupesSortsAndStaysInMemory(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "mobile", "devices.json")
	manager, err := NewDeviceManager(mobileTestConfig("http://mobile.example.com"),
		WithDeviceStorePath(storePath))
	if err != nil {
		t.Fatal(err)
	}
	manager.SetDynamicOrigins([]string{
		"http://192.168.1.20:18012/",
		"HTTP://192.168.1.10:18012",
		"http://192.168.1.10:18012",
		"http://192.168.1.5:80",
		"https://TAIL.example.com:443/",
		"not-an-origin",
		"http://user@tail.example.com",
		"http://tail.example.com/path",
		"",
	})
	want := []string{
		"http://192.168.1.10:18012",
		"http://192.168.1.20:18012",
		"http://192.168.1.5",
		"https://tail.example.com",
	}
	manager.mu.Lock()
	got := append([]string(nil), manager.dynamicOrigins...)
	manager.mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dynamicOrigins = %#v, want %#v", got, want)
	}
	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetDynamicOrigins persisted store file: stat err = %v", err)
	}
	manager.SetDynamicOrigins(nil)
	manager.mu.Lock()
	got = append([]string(nil), manager.dynamicOrigins...)
	manager.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("dynamicOrigins after clear = %#v, want empty", got)
	}
}

func TestCreatePairQRURLMergesExtraAndDynamicOrigins(t *testing.T) {
	manager, err := NewDeviceManager(config.MobileConfig{
		Enabled: true, Addr: "127.0.0.1:18012",
		PublicOrigin:      "http://mobile.example.com",
		ExtraOrigins:      []string{"http://tail.example.com", "http://lan.example.com"},
		AllowInsecureHTTP: true,
	}, WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	manager.SetDynamicOrigins([]string{
		"http://192.168.1.20:18012",
		"http://192.168.1.10:18012",
		"http://MOBILE.example.com",
		"http://TAIL.example.com:80/",
	})
	offer, err := manager.CreatePair()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "http://mobile.example.com/#pair=" + offer.Secret
	if !strings.HasPrefix(offer.QRURL, prefix) {
		t.Fatalf("QRURL = %q, want prefix %q", offer.QRURL, prefix)
	}
	fragment := strings.TrimPrefix(offer.QRURL, prefix)
	values, err := url.ParseQuery(strings.TrimPrefix(fragment, "&"))
	if err != nil {
		t.Fatal(err)
	}
	want := "http://tail.example.com,http://lan.example.com,http://192.168.1.10:18012,http://192.168.1.20:18012"
	if values.Get("origins") != want {
		t.Fatalf("origins = %q, want %q", values.Get("origins"), want)
	}
}

func TestCreatePairConcurrentDynamicOriginUpdates(t *testing.T) {
	manager, err := NewDeviceManager(mobileTestConfig("http://mobile.example.com"),
		WithDeviceStorePath(filepath.Join(t.TempDir(), "devices.json")))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for index := 0; index < 20; index++ {
				manager.SetDynamicOrigins([]string{
					"http://192.168.1.10:18012",
					"http://192.168.1.20:18012",
				})
				if _, err := manager.CreatePair(); err != nil {
					t.Errorf("CreatePair() error = %v", err)
				}
			}
		}(worker)
	}
	wg.Wait()
}
