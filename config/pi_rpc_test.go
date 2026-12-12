package config

import (
	"reflect"
	"strings"
	"testing"
)

// TestPiRPCThinkingLevelValidation 验证原生 Pi 思考深度只接受 Pi 支持的档位。
func TestPiRPCThinkingLevelValidation(t *testing.T) {
	for _, level := range []string{"", "off", "minimal", "low", "medium", "high", "xhigh", "max"} {
		cfg := DefaultConfig()
		cfg.Agents["pi"] = AgentConfig{Type: "pi_rpc", Command: "pi", ThinkingLevel: level}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("thinking_level=%q rejected: %v", level, err)
		}
	}
	for _, level := range []string{"none", "turbo", "maximum", "HIGH"} {
		cfg := DefaultConfig()
		cfg.Agents["pi"] = AgentConfig{Type: "pi_rpc", Command: "pi", ThinkingLevel: level}
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "thinking_level") {
			t.Fatalf("thinking_level=%q error=%v, want thinking_level rejection", level, err)
		}
	}
}

// TestNonPiRPCAgentsIgnoreThinkingLevel 验证 acp/cli 的历史 thinking_level 不阻断加载。
func TestNonPiRPCAgentsIgnoreThinkingLevel(t *testing.T) {
	for _, agentType := range []string{"acp", "cli"} {
		cfg := DefaultConfig()
		cfg.Agents["legacy"] = AgentConfig{Type: agentType, Command: "legacy-agent", ThinkingLevel: "unsupported-legacy-value"}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s agent with historical thinking_level rejected: %v", agentType, err)
		}
	}
	cfg := DefaultConfig()
	cfg.Agents["pi"] = AgentConfig{Type: "pi_rpc", Command: "pi", ThinkingLevel: "unsupported-legacy-value"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "thinking_level") {
		t.Fatalf("pi_rpc error=%v, want thinking_level rejection", err)
	}
}

// TestPiRPCRequiresCommand 验证原生 Pi 配置不能缺少可执行命令。
func TestPiRPCRequiresCommand(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Agents["pi"] = AgentConfig{Type: "pi_rpc", Command: "  "}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "pi_rpc type requires command") {
		t.Fatalf("Validate() error=%v, want missing command rejection", err)
	}
}

// TestDetectPrefersNativePiBeforeACPAdapter 验证原生 Pi 候选排在 pi-acp 之前。
func TestDetectPrefersNativePiBeforeACPAdapter(t *testing.T) {
	withAgentDetection(t, map[string]string{
		"pi":     "/fake/bin/pi",
		"pi-acp": "/fake/bin/pi-acp",
	}, map[string]bool{
		"/fake/bin/pi\x00[--version]": true,
	})

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	pi := cfg.Agents["pi"]
	if pi.Type != "pi_rpc" || pi.Command != "/fake/bin/pi" {
		t.Fatalf("detected pi config=%#v, want native pi_rpc command", pi)
	}
}

// TestDetectFallsBackToPiACPWhenNativeProbeFails 验证原生探针失败时仍保留既有适配器候选。
func TestDetectFallsBackToPiACPWhenNativeProbeFails(t *testing.T) {
	withAgentDetection(t, map[string]string{
		"pi":     "/fake/bin/pi",
		"pi-acp": "/fake/bin/pi-acp",
	}, map[string]bool{
		"/fake/bin/pi\x00[--version]": false,
	})

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	pi := cfg.Agents["pi"]
	if pi.Type != "acp" || pi.Command != "/fake/bin/pi-acp" {
		t.Fatalf("detected pi config=%#v, want existing ACP adapter fallback", pi)
	}
}

// TestDetectPreservesExistingPiConfig 验证自动检测不覆盖用户已有的 pi 配置。
func TestDetectPreservesExistingPiConfig(t *testing.T) {
	withAgentDetection(t, map[string]string{"pi": "/fake/bin/pi"}, nil)

	cfg := DefaultConfig()
	existing := AgentConfig{Type: "acp", Command: "/custom/pi-acp", Model: "custom"}
	cfg.Agents["pi"] = existing
	DetectAndConfigure(cfg)

	if got := cfg.Agents["pi"]; !reflect.DeepEqual(got, existing) {
		t.Fatalf("existing pi config=%#v, want preserved %#v", got, existing)
	}
}
