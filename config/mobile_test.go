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
