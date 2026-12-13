package config

import (
	"reflect"
	"testing"
)

func TestDetectAndConfigureRegistersAgyWithoutStealingDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENCLAW_GATEWAY_URL", "")
	t.Setenv("OPENCLAW_GATEWAY_TOKEN", "")
	t.Setenv("OPENCLAW_GATEWAY_PASSWORD", "")
	withAgentDetection(t, map[string]string{"agy": "/fake/bin/agy"}, nil)

	cfg := DefaultConfig()
	if !DetectAndConfigure(cfg) {
		t.Fatal("DetectAndConfigure reported no change after detecting agy")
	}

	agy, ok := cfg.Agents["agy"]
	if !ok {
		t.Fatal("agy was not auto-detected")
	}
	if agy.Type != "acp" || agy.Command != "/fake/bin/agy" || agy.Model != "" {
		t.Fatalf("agy config=%#v, want acp backend without default model", agy)
	}
	if !reflect.DeepEqual(agy.Args, []string{"acp"}) {
		t.Fatalf("agy args=%#v, want [acp]", agy.Args)
	}
	if cfg.DefaultAgent == "agy" {
		t.Fatal("agy must not become the default agent")
	}
	for _, name := range defaultOrder {
		if name == "agy" {
			t.Fatal("agy must not appear in defaultOrder")
		}
	}
}
