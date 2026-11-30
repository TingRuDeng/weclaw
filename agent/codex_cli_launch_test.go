package agent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPrepareCodexCLILaunchRejectsCodexLiveTestPathBeforeSideEffects(t *testing.T) {
	runtimeRoot, err := createCodexDaemonLiveRuntimeRoot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeRoot) })
	codexHome := filepath.Join(runtimeRoot, "codex-home")
	managedCodex := codexDaemonManagedBinaryPath(codexHome)
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, Cwd: t.TempDir(),
		Env: map[string]string{"CODEX_HOME": codexHome}, CodexHostMode: "daemon",
	})
	var preflightCalled bool
	a.codexHostConflictPreflightCall = func(context.Context, int) error {
		preflightCalled = true
		return nil
	}
	var lifecycleCalled bool
	a.codexDaemonLifecycleCall = func(context.Context, string) (codexDaemonLifecycleOutput, error) {
		lifecycleCalled = true
		return codexDaemonLifecycleOutput{
			Status: "started", Backend: "pid", PID: 123,
			ManagedCodexPath: managedCodex, SocketPath: codexDaemonSocketPath(codexHome),
		}, nil
	}

	_, err = a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: true})
	if !errors.Is(err, errCodexLiveTestPathLeak) {
		t.Fatalf("PrepareCodexCLILaunch() error=%v, want live-test path rejection", err)
	}
	if preflightCalled || lifecycleCalled {
		t.Fatalf("live-test path reached Host side effects: preflight=%v lifecycle=%v", preflightCalled, lifecycleCalled)
	}
	controlDir := filepath.Dir(codexDaemonSocketPath(codexHome))
	if _, statErr := os.Lstat(controlDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("live-test path created control state before rejection: path=%s err=%v", controlDir, statErr)
	}
}

func TestPrepareCodexCLILaunchStartsOfficialDaemonAndPinsRemote(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	managedCodex := filepath.Join(home, "packages", "standalone", "current", "codex")
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"-c", "feature=true", "app-server", "--listen", "stdio://"},
		Cwd: t.TempDir(), Env: map[string]string{"CODEX_HOME": home}, CodexHostMode: "daemon",
	})
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
	var actions []string
	a.codexDaemonLifecycleCall = func(_ context.Context, action string) (codexDaemonLifecycleOutput, error) {
		actions = append(actions, action)
		return codexDaemonLifecycleOutput{
			Status: "started", Backend: "pid", PID: 123,
			ManagedCodexPath: managedCodex, SocketPath: codexDaemonSocketPath(home),
		}, nil
	}

	launch, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{
		Cwd: "/tmp/project", Args: []string{"resume", "thread-1"}, AllowHostStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actions, []string{"start"}) {
		t.Fatalf("lifecycle actions=%v, want start", actions)
	}
	wantArgs := []string{"-c", "feature=true", "--cd", "/tmp/project", "--remote", "unix://" + codexDaemonSocketPath(home), "resume", "thread-1"}
	if launch.Command != managedCodex || !reflect.DeepEqual(launch.Args, wantArgs) || launch.Cwd != "/tmp/project" {
		t.Fatalf("launch=%#v, want command=%q args=%#v cwd=/tmp/project", launch, managedCodex, wantArgs)
	}
	if !containsEnvValue(launch.Env, "CODEX_HOME", home) {
		t.Fatalf("launch env does not preserve CODEX_HOME: %#v", launch.Env)
	}
}

func TestPrepareCodexCLILaunchPreservesExplicitWorkingDirectory(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	managedCodex := filepath.Join(home, "packages", "standalone", "current", "codex")
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, Cwd: t.TempDir(),
		Env: map[string]string{"CODEX_HOME": home}, CodexHostMode: "daemon",
	})
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
	a.codexDaemonLifecycleCall = func(context.Context, string) (codexDaemonLifecycleOutput, error) {
		return codexDaemonLifecycleOutput{
			Status: "started", Backend: "pid", PID: 123,
			ManagedCodexPath: managedCodex, SocketPath: codexDaemonSocketPath(home),
		}, nil
	}

	launch, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{
		Cwd: "/tmp/default", Args: []string{"-C", "/tmp/override", "resume", "thread-1"}, AllowHostStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"--remote", "unix://" + codexDaemonSocketPath(home), "-C", "/tmp/override", "resume", "thread-1"}
	if !reflect.DeepEqual(launch.Args, wantArgs) {
		t.Fatalf("launch args=%#v, want explicit working directory without duplicate --cd: %#v", launch.Args, wantArgs)
	}
}

func TestPrepareCodexCLILaunchUsesVerifiedManagedHost(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-managed-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	command := filepath.Join(home, "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(command), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(home, "runtime", "codex.sock")
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	a := NewACPAgent(ACPAgentConfig{
		Command: command, Args: []string{"-c", "feature=true", "app-server", "--listen", "stdio://"},
		Cwd: "/tmp/default", AppServerSocket: socketPath, CodexHostMode: "managed",
	})
	preflightCalls := 0
	a.codexHostConflictPreflightCall = func(context.Context, int) error {
		preflightCalls++
		return nil
	}

	launch, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{
		Cwd: "/tmp/project", Args: []string{"resume", "thread-1"}, AllowHostStart: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{
		"-c", "feature=true", "--cd", "/tmp/project", "--remote", "unix://" + socketPath,
		"resume", "thread-1",
	}
	if launch.Command != command || !reflect.DeepEqual(launch.Args, wantArgs) || launch.SocketPath != socketPath {
		t.Fatalf("launch=%#v, want command=%q args=%#v socket=%q", launch, command, wantArgs, socketPath)
	}
	if preflightCalls != 1 {
		t.Fatalf("managed Host preflight calls=%d, want 1", preflightCalls)
	}
}

func TestPrepareCodexCLILaunchRejectsManagedHostStartupWithoutService(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, CodexHostMode: "managed",
	})
	_, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: true})
	if err == nil || !strings.Contains(err.Error(), "WeClaw") {
		t.Fatalf("error=%v, want running WeClaw requirement", err)
	}
}

func TestPrepareCodexCLILaunchDoesNotStartSecondHostForRunningService(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	managedCodex := filepath.Join(home, "packages", "standalone", "current", "codex")
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, Env: map[string]string{"CODEX_HOME": home}, CodexHostMode: "daemon",
	})
	a.codexDaemonLifecycleCall = func(context.Context, string) (codexDaemonLifecycleOutput, error) {
		t.Fatal("lifecycle command must not run when a live WeClaw service has no official socket")
		return codexDaemonLifecycleOutput{}, nil
	}

	_, err = a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: false})
	if err == nil || !strings.Contains(err.Error(), "WeClaw") {
		t.Fatalf("error=%v, want second-host rejection", err)
	}
}

func TestPrepareCodexCLILaunchAllowsVerifiedDaemonWhenDesktopIsPresent(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	managedCodex := filepath.Join(home, "packages", "standalone", "current", "codex")
	if err := os.MkdirAll(filepath.Dir(managedCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedCodex, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	socketPath := codexDaemonSocketPath(home)
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, Env: map[string]string{"CODEX_HOME": home},
		CodexHostMode: "daemon", CodexDesktopBridge: true,
	})
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
	a.desktopProbe = &codexDesktopOwnerProbeFake{socketExists: true, processExists: true}
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	a.codexDaemonLifecycleCall = func(_ context.Context, action string) (codexDaemonLifecycleOutput, error) {
		if action != "version" {
			t.Fatalf("daemon lifecycle action=%q, want version", action)
		}
		output := testCodexDaemonOutput("running", "pid", socketPath)
		output.ManagedCodexPath = managedCodex
		return output, nil
	}
	a.codexDaemonMetadataCall = testCodexDaemonMetadata

	launch, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: false})
	if err != nil || launch.SocketPath != socketPath {
		t.Fatalf("launch=%#v error=%v", launch, err)
	}
	a.setCodexRuntimeMode(CodexRuntimeUnknown)
	if _, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: false}); err == nil || !strings.Contains(err.Error(), "Codex App") {
		t.Fatalf("unknown authority error=%v, want ambiguous Host rejection", err)
	}
}

func TestPrepareCodexCLILaunchRejectsRemoteOverride(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}, CodexHostMode: "daemon"})
	_, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{
		Args: []string{"--remote", "unix:///tmp/other.sock"}, AllowHostStart: true,
	})
	if err == nil || !strings.Contains(err.Error(), "--remote") {
		t.Fatalf("error=%v, want remote override rejection", err)
	}
}

func TestPrepareCodexCLILaunchRejectsConfiguredRemoteOverride(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"--remote=unix:///tmp/other.sock", "app-server"}, CodexHostMode: "daemon",
	})
	_, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: true})
	if err == nil || !strings.Contains(err.Error(), "--remote") {
		t.Fatalf("error=%v, want configured remote override rejection", err)
	}
}

func TestValidateCodexCLIFrontendArgsRejectsIndependentCommands(t *testing.T) {
	for _, args := range [][]string{
		{"e", "prompt"},
		{"review"},
		{"remote-control", "start"},
		{"app"},
		{"--", "exec", "prompt"},
	} {
		if err := validateCodexCLIFrontendArgs(args); err == nil {
			t.Fatalf("args=%#v should be rejected", args)
		}
	}
	for _, args := range [][]string{
		nil,
		{"-C", "/tmp/project"},
		{"resume", "thread-1"},
		{"fork", "thread-1"},
		{"archive", "thread-1"},
	} {
		if err := validateCodexCLIFrontendArgs(args); err != nil {
			t.Fatalf("args=%#v error=%v, want interactive CLI allowance", args, err)
		}
	}
}

func TestPrepareCodexCLIHostRejectsDesktopAuthority(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}, CodexHostMode: "daemon"})
	a.setCodexRuntimeMode(CodexRuntimeDesktop)

	_, err := a.PrepareCodexCLIHost(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Codex App") {
		t.Fatalf("error=%v, want Desktop authority rejection", err)
	}
}

func TestPrepareCodexCLIHostUsesRunningManagedHost(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "wc-codex-managed-service-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	socketPath := filepath.Join(home, "codex.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"}, AppServerSocket: socketPath,
		CodexHostMode: "managed",
	})
	a.mu.Lock()
	a.started = true
	a.mu.Unlock()
	a.setCodexRuntimeMode(CodexRuntimeWeClaw)
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }

	host, err := a.PrepareCodexCLIHost(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if host.SocketPath != socketPath {
		t.Fatalf("host socket=%q, want %q", host.SocketPath, socketPath)
	}
}

func containsEnvValue(env []string, key string, value string) bool {
	want := key + "=" + value
	for _, item := range env {
		if item == want {
			return true
		}
	}
	return false
}

func TestOfficialDaemonLayoutsSupportedInCLILaunchAndConflictHelpers(t *testing.T) {
	home := newShortCodexHome(t)
	cliCodex := filepath.Join(home, "packages", "standalone", "current", "bin", "codex")
	daemonCodex := filepath.Join(home, "packages", "app-server-daemon", "current", "bin", "codex")
	for _, p := range []string{cliCodex, daemonCodex} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socketPath := codexDaemonSocketPath(home)
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	a := NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server"},
		Env: map[string]string{"CODEX_HOME": home}, CodexHostMode: "daemon",
	})
	a.codexHostConflictPreflightCall = func(context.Context, int) error { return nil }
	a.codexDaemonLifecycleCall = func(context.Context, string) (codexDaemonLifecycleOutput, error) {
		output := testCodexDaemonOutput("running", "pid", socketPath)
		output.ManagedCodexPath = daemonCodex
		return output, nil
	}
	a.codexDaemonMetadataCall = testCodexDaemonMetadata

	launch, err := a.PrepareCodexCLILaunch(context.Background(), CodexCLILaunchOptions{AllowHostStart: false})
	if err != nil || launch.SocketPath != socketPath {
		t.Fatalf("PrepareCodexCLILaunch with app-server-daemon binary failed: launch=%#v err=%v", launch, err)
	}

	layouts := []string{
		filepath.Join(home, "packages", "standalone", "current", "codex"),
		cliCodex,
		daemonCodex,
	}
	for _, bin := range layouts {
		proc := codexHostProcessSnapshot{
			Executable: bin,
			Command:    bin + " app-server --listen unix://socket",
			Args:       []string{bin, "app-server", "--listen", "unix://socket"},
		}
		gotHome, ok := codexOfficialDaemonHomeFromProcess(proc)
		if !ok || filepath.Clean(gotHome) != filepath.Clean(home) {
			t.Fatalf("codexOfficialDaemonHomeFromProcess(%q)=(%q,%v), want (%q,true)", bin, gotHome, ok, home)
		}
		if kind := codexHostProcessKind(proc.Command); kind != "Codex official daemon" {
			t.Fatalf("codexHostProcessKind(%q)=%q, want Codex official daemon", bin, kind)
		}
	}
}
