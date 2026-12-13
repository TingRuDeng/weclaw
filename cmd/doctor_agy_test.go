package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/fastclaw-ai/weclaw/config"
)

func TestDoctorRejectsNonACPAgyBackend(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["agy"] = config.AgentConfig{Type: "cli", Command: "agy"}
	deps := testDoctorDeps()
	probeCalled := false
	deps.agyACPProbe = func(context.Context, string, config.AgentConfig) error {
		probeCalled = true
		return nil
	}

	result, ok := findResult(runDoctorChecks(cfg, deps), `agent "agy" ACP capabilities`)

	if !ok || result.Status != doctorFail || !strings.Contains(result.Detail, "ACP") {
		t.Fatalf("result=%+v found=%v, want blocking non-ACP failure", result, ok)
	}
	if probeCalled {
		t.Fatal("non-ACP agy backend must not run the ACP probe")
	}
}

func TestDoctorReportsAgyACPProbeFailure(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["agy"] = config.AgentConfig{Type: "acp", Command: "agy", Args: []string{"acp"}}
	deps := testDoctorDeps()
	deps.agyACPProbe = func(context.Context, string, config.AgentConfig) error {
		return context.DeadlineExceeded
	}

	result, ok := findResult(runDoctorChecks(cfg, deps), `agent "agy" ACP capabilities`)

	if !ok || result.Status != doctorFail || !strings.Contains(result.Detail, "deadline exceeded") {
		t.Fatalf("result=%+v found=%v, want blocking initialize failure", result, ok)
	}
}

func TestDoctorReportsVerifiedAgyACPInitialize(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents["agy"] = config.AgentConfig{Type: "acp", Command: "agy", Args: []string{"acp"}}
	deps := testDoctorDeps()
	deps.agyACPProbe = func(context.Context, string, config.AgentConfig) error {
		return nil
	}

	result, ok := findResult(runDoctorChecks(cfg, deps), `agent "agy" ACP capabilities`)

	if !ok || result.Status != doctorOK {
		t.Fatalf("result=%+v found=%v, want successful initialize probe", result, ok)
	}
	if result.Detail != "agy acp initialize verified; session list/resume not probed" {
		t.Fatalf("detail=%q, must not claim unprobed session capabilities", result.Detail)
	}
}

func TestProbeAgyACPStopsAfterStartFailure(t *testing.T) {
	fake := &fakeDoctorACPClient{startErr: context.DeadlineExceeded}
	err := probeClaudeACP(doctorACPProbeRequest{
		ctx: context.Background(), name: "agy", agentCfg: config.AgentConfig{},
		factory: func(string, config.AgentConfig) doctorACPClient { return fake },
	})
	if err == nil || fake.started != 1 || fake.stopped != 1 {
		t.Fatalf("error=%v started=%d stopped=%d", err, fake.started, fake.stopped)
	}
}
