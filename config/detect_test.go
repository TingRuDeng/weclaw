package config

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLookPath_InPath verifies that lookPath finds binaries already in PATH.
func TestLookPath_InPath(t *testing.T) {
	p, err := lookPath("ls")
	if err != nil {
		t.Fatalf("expected to find ls, got error: %v", err)
	}
	if p == "" {
		t.Fatal("expected non-empty path for ls")
	}
}

// TestLookPath_NotExist verifies that lookPath returns an error for missing binaries.
func TestLookPath_NotExist(t *testing.T) {
	_, err := lookPath("nonexistent-binary-xyz-12345")
	if err == nil {
		t.Fatal("expected error for nonexistent binary")
	}
}

// TestLookPath_LoginShellTimeout 验证登录 shell 兜底探测受超时限制。
func TestLookPath_LoginShellTimeout(t *testing.T) {
	// 使用不存在的二进制，确保进入登录 shell 兜底路径。
	const missing = "nonexistent-binary-timeout-xyz"

	origTimeout := loginShellLookupTimeout
	origCommand := loginShellWhichCommand
	t.Cleanup(func() {
		loginShellLookupTimeout = origTimeout
		loginShellWhichCommand = origCommand
	})

	loginShellLookupTimeout = 200 * time.Millisecond
	loginShellWhichCommand = func(ctx context.Context, _ string, _ string) *exec.Cmd {
		// 模拟 shell rc 卡住且远超探测超时时间。
		return exec.CommandContext(ctx, "sleep", "30")
	}

	start := time.Now()
	_, err := lookPath(missing)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error when login shell times out")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("lookPath did not honor login-shell timeout: took %s", elapsed)
	}
}

// TestLoginShellWhichCommandPassesBinaryAsArg 验证登录 shell 兜底探测不把用户配置的 command 拼进脚本文本。
func TestLoginShellWhichCommandPassesBinaryAsArg(t *testing.T) {
	const binary = "missing; echo injected"

	cmd := loginShellWhichCommand(context.Background(), "zsh", binary)

	if len(cmd.Args) < 5 {
		t.Fatalf("login shell args=%#v, want script plus binary argument", cmd.Args)
	}
	if got := cmd.Args[len(cmd.Args)-1]; got != binary {
		t.Fatalf("binary arg=%q, want %q; args=%#v", got, binary, cmd.Args)
	}
	script := cmd.Args[3]
	if script == "" || script == "which "+binary {
		t.Fatalf("script=%q, want parameterized command lookup", script)
	}
}

// TestLookPath_LoginShellFallback reproduces the daemon scenario:
// PATH is stripped to system-only dirs (no nvm), so exec.LookPath fails,
// but lookPath resolves claude via login shell fallback.
func TestLookPath_LoginShellFallback(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fullPath := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fullPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	profile := []byte(`export PATH="$HOME/bin:$PATH"` + "\n")
	for _, name := range []string{".zshrc", ".bash_profile"} {
		if err := os.WriteFile(filepath.Join(home, name), profile, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("ZDOTDIR", home)
	t.Setenv("PATH", "/usr/bin:/bin")

	_, err := exec.LookPath("claude")
	if err == nil {
		t.Fatal("claude unexpectedly found in stripped PATH")
	}

	p, err := lookPath("claude")
	if err != nil {
		t.Fatalf("lookPath should find claude via login shell, got: %v", err)
	}
	if p != fullPath {
		t.Logf("resolved path differs: direct=%s, login-shell=%s (acceptable)", fullPath, p)
	}
	t.Logf("lookPath resolved claude via login shell: %s", p)
}

// TestDetectAndConfigure_StrippedPath 验证只有原生 Claude CLI 时不会注册远程后端。
func TestDetectAndConfigure_StrippedPath(t *testing.T) {
	withAgentDetection(t, map[string]string{"claude": "/fake/bin/claude"}, nil)

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	if _, ok := cfg.Agents["claude"]; ok {
		t.Fatal("Claude CLI must not be detected as a remote backend")
	}
}

func TestDetectAndConfigureDoesNotFallbackToCodexExec(t *testing.T) {
	paths := map[string]string{"codex": "/fake/bin/codex"}
	probes := map[string]bool{
		"/fake/bin/codex\x00[app-server --help]": false,
	}
	withAgentDetection(t, paths, probes)

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	if codex, ok := cfg.Agents["codex"]; ok {
		t.Fatalf("Codex config=%#v, want no legacy codex exec fallback", codex)
	}
}

func TestOpenclawACPConfigKeepsSecretsOutOfArgs(t *testing.T) {
	cfg := openclawACPConfig(openclawACPConfigRequest{
		command: "openclaw", gatewayURL: "ws://127.0.0.1:18789", token: "secret-token",
	})
	joined := strings.Join(cfg.Args, " ")
	if strings.Contains(joined, "secret-token") || strings.Contains(joined, "--token") {
		t.Fatalf("args expose token: %#v", cfg.Args)
	}
	if cfg.Env["OPENCLAW_GATEWAY_TOKEN"] != "secret-token" {
		t.Fatalf("env=%#v, want gateway token", cfg.Env)
	}
	passwordCfg := openclawACPConfig(openclawACPConfigRequest{
		command: "openclaw", gatewayURL: "ws://127.0.0.1:18789", password: "secret-password",
	})
	if strings.Contains(strings.Join(passwordCfg.Args, " "), "secret-password") ||
		passwordCfg.Env["OPENCLAW_GATEWAY_PASSWORD"] != "secret-password" {
		t.Fatalf("password config=%#v, want secret only in env", passwordCfg)
	}
}

// TestLoginShellBatchWhichCommandPassesBinariesAsArgs 验证批量探测通过位置参数传递二进制名，不拼入脚本文本。
func TestLoginShellBatchWhichCommandPassesBinariesAsArgs(t *testing.T) {
	binaries := []string{"missing; echo injected", "claude-agent-acp"}

	cmd := loginShellBatchWhichCommand(context.Background(), "zsh", binaries)

	if len(cmd.Args) != 4+len(binaries) {
		t.Fatalf("login shell args=%#v, want script, separator, and %d binaries", cmd.Args, len(binaries))
	}
	script := cmd.Args[2]
	if !strings.Contains(script, `"$@"`) {
		t.Fatalf("script=%q, want positional parameter lookup", script)
	}
	for _, binary := range binaries {
		if strings.Contains(script, binary) {
			t.Fatalf("script=%q contains binary %q", script, binary)
		}
	}
	for index, binary := range binaries {
		if got := cmd.Args[4+index]; got != binary {
			t.Fatalf("binary arg[%d]=%q, want %q; args=%#v", index, got, binary, cmd.Args)
		}
	}
}

// TestDetectConfiguredAgentsBatchesLoginShellLookups 验证多个未安装候选只触发一次登录 shell，
// 并忽略 shell 噪声、alias 与非绝对路径。
func TestDetectConfiguredAgentsBatchesLoginShellLookups(t *testing.T) {
	restoreDetectLookPath := detectLookPath
	restoreBatchCommand := loginShellBatchWhichCommand
	restoreWhichCommand := loginShellWhichCommand
	t.Cleanup(func() {
		detectLookPath = restoreDetectLookPath
		loginShellBatchWhichCommand = restoreBatchCommand
		loginShellWhichCommand = restoreWhichCommand
	})
	detectLookPath = nil
	t.Setenv("WECLAW_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENCLAW_GATEWAY_URL", "")
	t.Setenv("OPENCLAW_GATEWAY_TOKEN", "")
	t.Setenv("OPENCLAW_GATEWAY_PASSWORD", "")
	t.Setenv("PATH", t.TempDir())

	batchCalls := 0
	var batchBinaries []string
	output := strings.Join([]string{
		"Welcome to zsh",
		"__WECLAW_BIN__\tagent\t/fake/bin/agent",
		"__WECLAW_BIN__\tkimi\talias kimi='kimi --acp'",
		"__WECLAW_BIN__\tqwen\trelative/bin/qwen",
		"__WECLAW_BIN__\tclaude-agent-acp\t/fake/bin/claude-agent-acp",
		"__WECLAW_BIN__\tclaude\t/fake/bin/claude",
		"__WECLAW_BIN__\tunrequested\t/fake/bin/unrequested",
	}, "\n") + "\n"
	loginShellBatchWhichCommand = func(ctx context.Context, _ string, binaries []string) *exec.Cmd {
		batchCalls++
		batchBinaries = append([]string(nil), binaries...)
		return exec.CommandContext(ctx, "/bin/sh", "-c", `printf '%s' "$1"`, "_", output)
	}
	loginShellCalls := 0
	loginShellWhichCommand = func(ctx context.Context, _, _ string) *exec.Cmd {
		loginShellCalls++
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 1")
	}

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	if batchCalls != 1 {
		t.Fatalf("batch login shell calls=%d, want 1; binaries=%#v", batchCalls, batchBinaries)
	}
	if loginShellCalls != 0 {
		t.Fatalf("per-binary login shell calls=%d, want 0", loginShellCalls)
	}
	if len(batchBinaries) < 2 {
		t.Fatalf("batch binaries=%#v, want all missing candidates", batchBinaries)
	}
	if got := cfg.Agents["cursor"].Command; got != "/fake/bin/agent" {
		t.Fatalf("cursor command=%q, want batch-resolved absolute path", got)
	}
	claude := cfg.Agents["claude"]
	if claude.Command != "/fake/bin/claude-agent-acp" || claude.LocalCommand != "/fake/bin/claude" {
		t.Fatalf("claude config=%#v, want batch-resolved adapter and local command", claude)
	}
	if _, ok := cfg.Agents["kimi"]; ok {
		t.Fatal("alias output must not register kimi")
	}
	if _, ok := cfg.Agents["qwen"]; ok {
		t.Fatal("relative output must not register qwen")
	}
}

// TestDetectedLocalCommandUsesTestLookup 验证本地回退命令委托测试注入的解析函数。
func TestDetectedLocalCommandUsesTestLookup(t *testing.T) {
	restore := detectLookPath
	t.Cleanup(func() { detectLookPath = restore })
	detectLookPath = func(binary string) (string, error) {
		if binary == "claude" {
			return "/fake/bin/claude", nil
		}
		return "", fmt.Errorf("not found: %s", binary)
	}

	if got := detectedLocalCommand("claude"); got != "/fake/bin/claude" {
		t.Fatalf("detectedLocalCommand(claude)=%q, want injected lookup result", got)
	}
	if got := detectedLocalCommand("codex"); got != "" {
		t.Fatalf("detectedLocalCommand(codex)=%q, want empty", got)
	}
}

// TestDetectConfiguredAgentsSkipsLoginShellWhenAllBinariesInPath 验证 PATH 命中全部候选时不做登录 shell 探测。
func TestDetectConfiguredAgentsSkipsLoginShellWhenAllBinariesInPath(t *testing.T) {
	restoreDetectLookPath := detectLookPath
	restoreBatchCommand := loginShellBatchWhichCommand
	t.Cleanup(func() {
		detectLookPath = restoreDetectLookPath
		loginShellBatchWhichCommand = restoreBatchCommand
	})
	detectLookPath = nil
	t.Setenv("WECLAW_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENCLAW_GATEWAY_URL", "")
	t.Setenv("OPENCLAW_GATEWAY_TOKEN", "")
	t.Setenv("OPENCLAW_GATEWAY_PASSWORD", "")

	binDir := t.TempDir()
	binaries := make([]string, 0, len(agentCandidates)+1)
	seen := make(map[string]struct{})
	for _, candidate := range agentCandidates {
		if _, ok := seen[candidate.Binary]; ok {
			continue
		}
		seen[candidate.Binary] = struct{}{}
		binaries = append(binaries, candidate.Binary)
	}
	if _, ok := seen["claude"]; !ok {
		binaries = append(binaries, "claude")
	}
	for _, binary := range binaries {
		path := filepath.Join(binDir, binary)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)

	batchCalls := 0
	loginShellBatchWhichCommand = func(ctx context.Context, _ string, _ []string) *exec.Cmd {
		batchCalls++
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 1")
	}

	cfg := DefaultConfig()
	DetectAndConfigure(cfg)

	if batchCalls != 0 {
		t.Fatalf("batch login shell calls=%d, want 0 when PATH resolves every candidate", batchCalls)
	}
	if got := cfg.Agents["kimi"].Command; got != filepath.Join(binDir, "kimi") {
		t.Fatalf("kimi command=%q, want PATH-resolved executable", got)
	}
}

func withAgentDetection(t *testing.T, paths map[string]string, probes map[string]bool) {
	t.Helper()
	oldLookPath := detectLookPath
	oldCommandProbe := detectCommandProbe
	detectLookPath = func(binary string) (string, error) {
		path, ok := paths[binary]
		if !ok {
			return "", fmt.Errorf("not found: %s", binary)
		}
		return path, nil
	}
	detectCommandProbe = func(binary string, args []string) bool {
		key := binary + "\x00" + fmt.Sprint(args)
		allowed, ok := probes[key]
		return !ok || allowed
	}
	t.Cleanup(func() {
		detectLookPath = oldLookPath
		detectCommandProbe = oldCommandProbe
	})
}
