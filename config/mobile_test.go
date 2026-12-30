package config

import (
	"strings"
	"testing"
)

func TestMobileConfigValidationDefaultsAndNormalization(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mobile = MobileConfig{
		Enabled:      true,
		PublicOrigin: "https://mobile.example.com/",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if cfg.Mobile.Addr != "127.0.0.1:18012" {
		t.Fatalf("Addr = %q, want default loopback", cfg.Mobile.Addr)
	}
	if cfg.Mobile.PublicOrigin != "https://mobile.example.com" {
		t.Fatalf("PublicOrigin = %q, want normalized", cfg.Mobile.PublicOrigin)
	}
	if got := cfg.EffectiveMobileAddr(); got != "127.0.0.1:18012" {
		t.Fatalf("EffectiveMobileAddr() = %q", got)
	}
}

func TestMobileConfigRejectsUnsafeAddressesAndOrigins(t *testing.T) {
	cases := []struct {
		name string
		cfg  MobileConfig
		want string
	}{
		{
			name: "wildcard ipv4",
			cfg:  MobileConfig{Enabled: true, Addr: "0.0.0.0:18012", PublicOrigin: "https://m.example.com"},
			want: "wildcard",
		},
		{
			name: "wildcard ipv6",
			cfg:  MobileConfig{Enabled: true, Addr: "[::]:18012", PublicOrigin: "https://m.example.com"},
			want: "wildcard",
		},
		{
			name: "empty host",
			cfg:  MobileConfig{Enabled: true, Addr: ":18012", PublicOrigin: "https://m.example.com"},
			want: "wildcard",
		},
		{
			name: "non loopback requires insecure opt in",
			cfg:  MobileConfig{Enabled: true, Addr: "192.168.1.10:18012", PublicOrigin: "https://m.example.com"},
			want: "allow_insecure_http",
		},
		{
			name: "invalid port",
			cfg:  MobileConfig{Enabled: true, Addr: "127.0.0.1:abc", PublicOrigin: "https://m.example.com"},
			want: "port",
		},
		{
			name: "missing public origin",
			cfg:  MobileConfig{Enabled: true},
			want: "public_origin",
		},
		{
			name: "origin path",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "https://m.example.com/app"},
			want: "public_origin",
		},
		{
			name: "origin query",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "https://m.example.com?a=1"},
			want: "public_origin",
		},
		{
			name: "origin fragment",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "https://m.example.com#x"},
			want: "public_origin",
		},
		{
			name: "origin userinfo",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "https://user@m.example.com"},
			want: "public_origin",
		},
		{
			name: "http origin requires opt in",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "http://m.example.com"},
			want: "allow_insecure_http",
		},
		{
			name: "auto start requires enabled",
			cfg:  MobileConfig{Enabled: true, PublicOrigin: "https://m.example.com", AIRuns: MobileAIRunsConfig{AutoStart: true}},
			want: "auto_start",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Mobile = tc.cfg
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMobileConfigAllowedCompatibilityModes(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mobile = MobileConfig{
		Enabled: true, Addr: "192.168.1.10:18012", PublicOrigin: "http://mobile.example.com",
		AllowInsecureHTTP: true, AIRuns: MobileAIRunsConfig{Enabled: true, AutoStart: true},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestMobileDisabledDoesNotAffectValidation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mobile = MobileConfig{
		Enabled: false, Addr: "0.0.0.0:18012", PublicOrigin: "not-an-origin",
		AIRuns: MobileAIRunsConfig{AutoStart: true},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled mobile config must not affect validation: %v", err)
	}
}

func TestMobileConfigExtraAddressesAndOriginsNormalization(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mobile = MobileConfig{
		Enabled:           true,
		Addr:              "127.0.0.1:18012",
		ExtraAddrs:        []string{"127.0.0.1:18012", "192.168.1.10:18012", "192.168.1.10:18012", "[2001:0DB8::1]:18012"},
		PublicOrigin:      "https://mobile.example.com/",
		ExtraOrigins:      []string{"https://MOBILE.example.com", "https://tail.example.com/", "https://tail.example.com", "https://lan.example.com"},
		AllowInsecureHTTP: true,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if cfg.Mobile.Addr != "127.0.0.1:18012" {
		t.Fatalf("Addr = %q", cfg.Mobile.Addr)
	}
	wantAddrs := []string{"192.168.1.10:18012", "[2001:db8::1]:18012"}
	if len(cfg.Mobile.ExtraAddrs) != len(wantAddrs) {
		t.Fatalf("ExtraAddrs = %#v, want %#v", cfg.Mobile.ExtraAddrs, wantAddrs)
	}
	for index, want := range wantAddrs {
		if cfg.Mobile.ExtraAddrs[index] != want {
			t.Fatalf("ExtraAddrs[%d] = %q, want %q", index, cfg.Mobile.ExtraAddrs[index], want)
		}
	}
	if cfg.Mobile.PublicOrigin != "https://mobile.example.com" {
		t.Fatalf("PublicOrigin = %q", cfg.Mobile.PublicOrigin)
	}
	wantOrigins := []string{"https://tail.example.com", "https://lan.example.com"}
	if len(cfg.Mobile.ExtraOrigins) != len(wantOrigins) {
		t.Fatalf("ExtraOrigins = %#v, want %#v", cfg.Mobile.ExtraOrigins, wantOrigins)
	}
	for index, want := range wantOrigins {
		if cfg.Mobile.ExtraOrigins[index] != want {
			t.Fatalf("ExtraOrigins[%d] = %q, want %q", index, cfg.Mobile.ExtraOrigins[index], want)
		}
	}
	allAddrs := cfg.Mobile.AllAddrs()
	if len(allAddrs) != 3 || allAddrs[0] != "127.0.0.1:18012" {
		t.Fatalf("AllAddrs() = %#v", allAddrs)
	}
	allOrigins := cfg.Mobile.AllOrigins()
	if len(allOrigins) != 3 || allOrigins[0] != "https://mobile.example.com" {
		t.Fatalf("AllOrigins() = %#v", allOrigins)
	}
}

func TestMobileConfigRejectsUnsafeExtraEntries(t *testing.T) {
	base := func() MobileConfig {
		return MobileConfig{Enabled: true, PublicOrigin: "https://mobile.example.com"}
	}
	cases := []struct {
		name string
		cfg  MobileConfig
		want string
	}{
		{
			name: "extra wildcard ipv4",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{"0.0.0.0:18012"}
				return cfg
			}(),
			want: "wildcard",
		},
		{
			name: "extra wildcard ipv6",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{"[::]:18012"}
				return cfg
			}(),
			want: "wildcard",
		},
		{
			name: "extra empty host",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{":18012"}
				return cfg
			}(),
			want: "wildcard",
		},
		{
			name: "extra non loopback requires insecure opt in",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{"192.168.1.10:18012"}
				return cfg
			}(),
			want: "allow_insecure_http",
		},
		{
			name: "extra invalid port",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{"127.0.0.1:abc"}
				return cfg
			}(),
			want: "port",
		},
		{
			name: "extra empty address",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraAddrs = []string{""}
				return cfg
			}(),
			want: "host:port",
		},
		{
			name: "extra origin path",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraOrigins = []string{"https://tail.example.com/app"}
				return cfg
			}(),
			want: "extra_origins",
		},
		{
			name: "extra origin query",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraOrigins = []string{"https://tail.example.com?a=1"}
				return cfg
			}(),
			want: "extra_origins",
		},
		{
			name: "extra origin userinfo",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraOrigins = []string{"https://user@tail.example.com"}
				return cfg
			}(),
			want: "extra_origins",
		},
		{
			name: "extra http origin requires opt in",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraOrigins = []string{"http://tail.example.com"}
				return cfg
			}(),
			want: "allow_insecure_http",
		},
		{
			name: "extra origin scheme mismatch with https primary",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.AllowInsecureHTTP = true
				cfg.ExtraOrigins = []string{"http://tail.example.com"}
				return cfg
			}(),
			want: "scheme",
		},
		{
			name: "extra origin scheme mismatch with http primary",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.AllowInsecureHTTP = true
				cfg.PublicOrigin = "http://mobile.example.com"
				cfg.ExtraOrigins = []string{"https://tail.example.com"}
				return cfg
			}(),
			want: "scheme",
		},
		{
			name: "extra origin empty",
			cfg: func() MobileConfig {
				cfg := base()
				cfg.ExtraOrigins = []string{""}
				return cfg
			}(),
			want: "extra_origins",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Mobile = tc.cfg
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMobileConfigNormalizesDefaultOriginPortsAndDeduplicates(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mobile = MobileConfig{
		Enabled:      true,
		PublicOrigin: "https://mobile.example.com:443/",
		ExtraOrigins: []string{
			"https://mobile.example.com",
			"https://tail.example.com:443",
			"https://TAIL.example.com",
			"https://lan.example.com:8443",
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if cfg.Mobile.PublicOrigin != "https://mobile.example.com" {
		t.Fatalf("PublicOrigin = %q, want https://mobile.example.com", cfg.Mobile.PublicOrigin)
	}
	wantExtra := []string{"https://tail.example.com", "https://lan.example.com:8443"}
	if len(cfg.Mobile.ExtraOrigins) != len(wantExtra) {
		t.Fatalf("ExtraOrigins = %#v, want %#v", cfg.Mobile.ExtraOrigins, wantExtra)
	}
	for index, want := range wantExtra {
		if cfg.Mobile.ExtraOrigins[index] != want {
			t.Fatalf("ExtraOrigins[%d] = %q, want %q", index, cfg.Mobile.ExtraOrigins[index], want)
		}
	}
	allOrigins := cfg.Mobile.AllOrigins()
	if len(allOrigins) != 3 || allOrigins[0] != "https://mobile.example.com" ||
		allOrigins[1] != "https://tail.example.com" || allOrigins[2] != "https://lan.example.com:8443" {
		t.Fatalf("AllOrigins() = %#v", allOrigins)
	}

	httpCfg := DefaultConfig()
	httpCfg.Mobile = MobileConfig{
		Enabled:           true,
		AllowInsecureHTTP: true,
		PublicOrigin:      "http://192.168.1.10:80/",
		ExtraOrigins:      []string{"http://192.168.1.10", "http://[::1]:80", "http://[::1]"},
	}
	if err := httpCfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if httpCfg.Mobile.PublicOrigin != "http://192.168.1.10" {
		t.Fatalf("PublicOrigin = %q, want http://192.168.1.10", httpCfg.Mobile.PublicOrigin)
	}
	if len(httpCfg.Mobile.ExtraOrigins) != 1 || httpCfg.Mobile.ExtraOrigins[0] != "http://[::1]" {
		t.Fatalf("ExtraOrigins = %#v, want [http://[::1]]", httpCfg.Mobile.ExtraOrigins)
	}
}

func TestMobileConfigAutoBindPrivateIPsValidation(t *testing.T) {
	t.Run("valid http configuration", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mobile = MobileConfig{
			Enabled:            true,
			Addr:               "127.0.0.1:18012",
			PublicOrigin:       "http://192.168.1.10:18012/",
			AllowInsecureHTTP:  true,
			AutoBindPrivateIPs: true,
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if !cfg.Mobile.AutoBindPrivateIPs {
			t.Fatal("AutoBindPrivateIPs = false, want true")
		}
		if cfg.Mobile.PublicOrigin != "http://192.168.1.10:18012" {
			t.Fatalf("PublicOrigin = %q", cfg.Mobile.PublicOrigin)
		}
	})
	t.Run("defaults to false and keeps legacy validation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mobile = MobileConfig{
			Enabled:      true,
			PublicOrigin: "https://mobile.example.com",
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if cfg.Mobile.AutoBindPrivateIPs {
			t.Fatal("AutoBindPrivateIPs default = true, want false")
		}
	})
	cases := []struct {
		name string
		cfg  MobileConfig
		want string
	}{
		{
			name: "requires allow insecure http",
			cfg: MobileConfig{
				Enabled: true, PublicOrigin: "http://192.168.1.10:18012", AutoBindPrivateIPs: true,
			},
			want: "auto_bind_private_ips requires allow_insecure_http=true",
		},
		{
			name: "requires http public origin",
			cfg: MobileConfig{
				Enabled: true, PublicOrigin: "https://mobile.example.com",
				AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
			},
			want: "auto_bind_private_ips requires an http public_origin",
		},
		{
			name: "public origin still required",
			cfg: MobileConfig{
				Enabled: true, AllowInsecureHTTP: true, AutoBindPrivateIPs: true,
			},
			want: "public_origin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Mobile = tc.cfg
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
