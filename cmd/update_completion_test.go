package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/fastclaw-ai/weclaw/config"
)

// TestCompleteUpdateWithoutRestartDoesNotRunPreparedStart 验证普通更新只预检，不启动服务。
func TestCompleteUpdateWithoutRestartDoesNotRunPreparedStart(t *testing.T) {
	started := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			return preparedStart{cfg: config.DefaultConfig(), run: func() error { started = true; return nil }}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error { return nil },
		running:    func() bool { return true },
		stop:       func() error { return nil },
		out:        &bytes.Buffer{},
	}
	if err := completeUpdate(context.Background(), false, false, ops); err != nil {
		t.Fatalf("completeUpdate error=%v", err)
	}
	if started {
		t.Fatal("普通更新不应启动服务")
	}
}

// TestCompleteUpdateRestartUsesValidatedStart 验证更新后重启严格按安全检查、停止、启动执行。
func TestCompleteUpdateRestartUsesValidatedStart(t *testing.T) {
	var calls []string
	cfg := config.DefaultConfig()
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{cfg: cfg, run: func() error { calls = append(calls, "start"); return nil }}, nil
		},
		ensureSafe: func(_ context.Context, force bool, got *config.Config) error {
			if !force || got != cfg {
				t.Fatal("安全检查未收到 force 或同一配置快照")
			}
			calls = append(calls, "safe")
			return nil
		},
		running: func() bool { calls = append(calls, "running"); return true },
		stop:    func() error { calls = append(calls, "stop"); return nil },
		out:     &bytes.Buffer{},
	}
	if err := completeUpdate(context.Background(), true, true, ops); err != nil {
		t.Fatalf("completeUpdate error=%v", err)
	}
	want := []string{"prepare", "safe", "running", "stop", "start"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

func TestCompleteUpdateForceDoesNotBypassCodexTerminationFailure(t *testing.T) {
	wantErr := errors.New("Codex Host 进程身份无法确认")
	var calls []string
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{cfg: config.DefaultConfig(), run: func() error {
				calls = append(calls, "start")
				return nil
			}}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "safe")
			return wantErr
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		running: func() bool { calls = append(calls, "running"); return true },
		stop:    func() error { calls = append(calls, "stop"); return nil },
		out:     &bytes.Buffer{},
	}

	if err := completeUpdate(context.Background(), true, true, ops); !errors.Is(err, wantErr) {
		t.Fatalf("completeUpdate force error=%v, want termination failure", err)
	}
	if got, want := strings.Join(calls, ","), "prepare,safe,cancel"; got != want {
		t.Fatalf("calls=%s, want %s", got, want)
	}
}

// TestCompleteUpdateSafetyFailureKeepsOldService 验证任务安全检查失败时不会停止旧服务。
func TestCompleteUpdateSafetyFailureKeepsOldService(t *testing.T) {
	wantErr := errors.New("存在运行中任务")
	stopped := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			return preparedStart{cfg: config.DefaultConfig(), run: func() error { return nil }}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error { return wantErr },
		running:    func() bool { t.Fatal("安全检查失败后不应读取运行状态"); return false },
		stop:       func() error { stopped = true; return nil },
		out:        &bytes.Buffer{},
	}
	err := completeUpdate(context.Background(), true, false, ops)
	if !errors.Is(err, wantErr) || stopped {
		t.Fatalf("error=%v stopped=%t, want safety failure without stop", err, stopped)
	}
}

func TestCompleteUpdateDoesNotCancelUnsupportedLegacyTransaction(t *testing.T) {
	cancelled := false
	rolledBack := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			return preparedStart{cfg: config.DefaultConfig()}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			return legacyRuntimeRestartError("v0.1.267")
		},
		cancelDrain: func(context.Context, *config.Config) error {
			cancelled = true
			return nil
		},
		out: &bytes.Buffer{},
	}

	err := completeUpdateWithRollback(context.Background(), true, false, ops, func() error {
		rolledBack = true
		return nil
	})

	if !errors.Is(err, errCoordinatedRestartUnsupported) || cancelled || !rolledBack {
		t.Fatalf("completeUpdate error=%v cancelled=%v rolledBack=%v", err, cancelled, rolledBack)
	}
}

// TestRestartUpdatedServiceDoesNotStartStoppedService 验证更新前未运行时不会意外启动服务。
func TestRestartUpdatedServiceDoesNotStartStoppedService(t *testing.T) {
	started := false
	prepared := preparedStart{run: func() error { started = true; return nil }}
	ops := updateCompletionOps{
		running: func() bool { return false },
		stop:    func() error { t.Fatal("未运行时不应停止"); return nil },
		out:     &bytes.Buffer{},
	}
	if err := restartUpdatedService(prepared, ops); err != nil {
		t.Fatalf("restartUpdatedService error=%v", err)
	}
	if started {
		t.Fatal("更新前未运行时不应自动启动")
	}
}

// TestRestartUpdatedServiceReturnsStartError 验证已停止旧服务后启动失败会显式返回。
func TestRestartUpdatedServiceReturnsStartError(t *testing.T) {
	wantErr := errors.New("启动失败")
	prepared := preparedStart{run: func() error { return wantErr }}
	ops := updateCompletionOps{
		running: func() bool { return true },
		stop:    func() error { return nil },
		out:     &bytes.Buffer{},
	}
	err := restartUpdatedService(prepared, ops)
	if !errors.Is(err, wantErr) {
		t.Fatalf("restartUpdatedService error=%v, want %v", err, wantErr)
	}
}

func TestFinishUpdateRestartFailureRestoresPreviousVersionAndService(t *testing.T) {
	wantErr := errors.New("new version failed to start")
	var calls []string
	running := true
	rolledBack := false
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{
				cfg: config.DefaultConfig(),
				run: func() error {
					if !rolledBack {
						calls = append(calls, "start-new")
						return wantErr
					}
					calls = append(calls, "start-old")
					running = true
					return nil
				},
			}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "safe")
			return nil
		},
		running: func() bool {
			calls = append(calls, "running")
			return running
		},
		stop: func() error {
			calls = append(calls, "stop")
			running = false
			return nil
		},
		out: &bytes.Buffer{},
	}
	transaction := updateTransaction{
		commit: func() { committed = true },
		rollback: func() error {
			calls = append(calls, "rollback")
			rolledBack = true
			return nil
		},
	}

	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			return transaction, nil
		},
		ops,
		&bytes.Buffer{},
	)

	if !errors.Is(err, wantErr) {
		t.Fatalf("finishUpdate error=%v, want %v", err, wantErr)
	}
	wantCalls := []string{"prepare", "safe", "apply", "running", "stop", "start-new", "rollback", "running", "start-old"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls=%v, want %v", calls, wantCalls)
	}
	if !rolledBack || committed || !running {
		t.Fatalf("rolledBack=%t committed=%t running=%t, want recovered old service", rolledBack, committed, running)
	}
}

func TestFinishUpdatePreflightFailureDoesNotReplaceBinary(t *testing.T) {
	wantErr := errors.New("preflight failed")
	applied := false
	rolledBack := false
	stopped := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) { return preparedStart{}, wantErr },
		ensureSafe: func(context.Context, bool, *config.Config) error {
			t.Fatal("preflight failure must stop before safety check")
			return nil
		},
		running: func() bool { t.Fatal("preflight failure must not inspect service"); return false },
		stop:    func() error { stopped = true; return nil },
		out:     &bytes.Buffer{},
	}

	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			applied = true
			return updateTransaction{rollback: func() error { rolledBack = true; return nil }}, nil
		},
		ops,
		&bytes.Buffer{},
	)

	if !errors.Is(err, wantErr) || applied || rolledBack || stopped {
		t.Fatalf("error=%v applied=%t rolledBack=%t stopped=%t, want preflight failure before replacement",
			err, applied, rolledBack, stopped)
	}
}

func TestFinishUpdateWithoutRestartStillRollsBackPreflightFailure(t *testing.T) {
	wantErr := errors.New("preflight failed")
	rolledBack := false
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) { return preparedStart{}, wantErr },
		ensureSafe: func(context.Context, bool, *config.Config) error {
			t.Fatal("preflight failure must stop before safety check")
			return nil
		},
		running: func() bool { t.Fatal("preflight failure must not inspect service"); return false },
		stop:    func() error { t.Fatal("preflight failure must not stop service"); return nil },
		out:     &bytes.Buffer{},
	}

	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", false, false,
		func(string) (updateTransaction, error) {
			return updateTransaction{
				commit:   func() { committed = true },
				rollback: func() error { rolledBack = true; return nil },
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)

	if !errors.Is(err, wantErr) || !rolledBack || committed {
		t.Fatalf("error=%v rolledBack=%t committed=%t, want rollback without commit", err, rolledBack, committed)
	}
}

// TestFinishUpdateRestartPreparesAndDrainsBeforeApplying 验证重启路径先完成启动
// 预检与排空，再替换二进制，最后由安装目标的新二进制独立启动。
func TestFinishUpdateRestartPreparesAndDrainsBeforeApplying(t *testing.T) {
	var calls []string
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{
				cfg: config.DefaultConfig(),
				run: func() error { calls = append(calls, "start-legacy"); return nil },
			}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		running: func() bool { calls = append(calls, "running"); return true },
		stop:    func() error { calls = append(calls, "stop"); return nil },
		out:     &bytes.Buffer{},
	}
	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			return updateTransaction{
				commit: func() { calls = append(calls, "commit"); committed = true },
				start: func(context.Context) error {
					calls = append(calls, "start-installed")
					return nil
				},
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)
	if err != nil {
		t.Fatalf("finishUpdate error=%v", err)
	}
	want := []string{"prepare", "drain", "apply", "running", "stop", "start-installed", "commit"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
	if !committed {
		t.Fatal("independent start success must commit the update")
	}
}

// TestFinishUpdateRestartApplyFailureCancelsDrainWithoutStoppingService 验证替换
// 失败时只恢复排空，不停止仍在运行的旧服务。
func TestFinishUpdateRestartApplyFailureCancelsDrainWithoutStoppingService(t *testing.T) {
	wantErr := errors.New("replace failed")
	var calls []string
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{cfg: config.DefaultConfig()}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		running: func() bool { t.Fatal("apply failure must not inspect service"); return false },
		stop:    func() error { t.Fatal("apply failure must not stop service"); return nil },
		out:     &bytes.Buffer{},
	}
	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			return updateTransaction{}, wantErr
		},
		ops,
		&bytes.Buffer{},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("finishUpdate error=%v, want %v", err, wantErr)
	}
	want := []string{"prepare", "drain", "apply", "cancel"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

// TestFinishUpdateRestartCancelAfterApplyRollsBackAndCancelsDrain 验证 ctx 在替换后
// 取消时恢复旧二进制并取消已开始的排空。
func TestFinishUpdateRestartCancelAfterApplyRollsBackAndCancelsDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls []string
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{cfg: config.DefaultConfig()}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		running: func() bool { t.Fatal("canceled update must not inspect service"); return false },
		stop:    func() error { t.Fatal("canceled update must not stop service"); return nil },
		out:     &bytes.Buffer{},
	}
	err := finishUpdate(
		ctx, "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			cancel()
			return updateTransaction{
				commit:   func() { committed = true },
				rollback: func() error { calls = append(calls, "rollback"); return nil },
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("finishUpdate error=%v, want context.Canceled", err)
	}
	if committed {
		t.Fatal("canceled update must not commit the replacement")
	}
	want := []string{"prepare", "drain", "apply", "cancel", "rollback"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

// TestFinishUpdateRestartSignalAfterApplyRollsBackAndCancelsDrain 验证 SIGTERM 在
// 替换后到达时同样恢复旧二进制并取消排空。
func TestFinishUpdateRestartSignalAfterApplyRollsBackAndCancelsDrain(t *testing.T) {
	interrupts := make(chan os.Signal, 1)
	var calls []string
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{cfg: config.DefaultConfig()}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		interrupts: interrupts,
		running:    func() bool { return true },
		stop:       func() error { t.Fatal("signaled update must not stop service"); return nil },
		out:        &bytes.Buffer{},
	}
	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			interrupts <- syscall.SIGTERM
			return updateTransaction{
				commit:   func() { committed = true },
				rollback: func() error { calls = append(calls, "rollback"); return nil },
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), syscall.SIGTERM.String()) {
		t.Fatalf("finishUpdate error=%v, want SIGTERM cancellation", err)
	}
	if committed {
		t.Fatal("signaled update must not commit the replacement")
	}
	want := []string{"prepare", "drain", "apply", "cancel", "rollback"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

// TestFinishUpdateRestartStartFailureRestoresOldBinaryAndService 验证替换后新二进制
// 启动失败时恢复旧二进制并重新启动原服务。
func TestFinishUpdateRestartStartFailureRestoresOldBinaryAndService(t *testing.T) {
	wantErr := errors.New("new binary cannot start")
	running := true
	committed := false
	var calls []string
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{
				cfg: config.DefaultConfig(),
				run: func() error { calls = append(calls, "start-old"); running = true; return nil },
			}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		running: func() bool { calls = append(calls, "running"); return running },
		stop: func() error {
			calls = append(calls, "stop")
			running = false
			return nil
		},
		out: &bytes.Buffer{},
	}
	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			return updateTransaction{
				commit:   func() { committed = true },
				rollback: func() error { calls = append(calls, "rollback"); return nil },
				start: func(context.Context) error {
					calls = append(calls, "start-installed")
					return wantErr
				},
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("finishUpdate error=%v, want %v", err, wantErr)
	}
	if committed || !running {
		t.Fatalf("committed=%t running=%t, want restored old service", committed, running)
	}
	want := []string{
		"prepare", "drain", "apply", "running", "stop", "start-installed",
		"cancel", "rollback", "running", "start-old",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

func TestIndependentDaemonEnvironmentStripsOldPreflight(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		daemonClaudePreflightEnv + "=sha256:old",
		daemonChildEnv + "=1",
		daemonReadyFDEnv + "=3",
		"HOME=/tmp/home",
	}
	got := independentDaemonEnvironment(base)
	want := []string{"PATH=/usr/bin", "HOME=/tmp/home"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment=%v, want %v", got, want)
	}
}

// TestFinishUpdateRestartSignalDuringIndependentStartRollsBack 验证独立启动期间
// 收到 SIGTERM 时不提交替换，先停止新服务再恢复旧二进制与旧服务。
func TestFinishUpdateRestartSignalDuringIndependentStartRollsBack(t *testing.T) {
	interrupts := make(chan os.Signal, 1)
	running := true
	var calls []string
	committed := false
	ops := updateCompletionOps{
		prepare: func(context.Context) (preparedStart, error) {
			calls = append(calls, "prepare")
			return preparedStart{
				cfg: config.DefaultConfig(),
				run: func() error {
					calls = append(calls, "restart-old")
					running = true
					return nil
				},
			}, nil
		},
		ensureSafe: func(context.Context, bool, *config.Config) error {
			calls = append(calls, "drain")
			return nil
		},
		cancelDrain: func(context.Context, *config.Config) error {
			calls = append(calls, "cancel")
			return nil
		},
		interrupts: interrupts,
		running:    func() bool { return running },
		stop: func() error {
			calls = append(calls, "stop")
			running = false
			return nil
		},
		out: &bytes.Buffer{},
	}
	err := finishUpdate(
		context.Background(), "v0.1.1", "v0.1.2", true, false,
		func(string) (updateTransaction, error) {
			calls = append(calls, "apply")
			return updateTransaction{
				commit:   func() { committed = true },
				rollback: func() error { calls = append(calls, "rollback"); return nil },
				start: func(ctx context.Context) error {
					calls = append(calls, "start")
					running = true
					interrupts <- syscall.SIGTERM
					<-ctx.Done()
					return ctx.Err()
				},
			}, nil
		},
		ops,
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), syscall.SIGTERM.String()) {
		t.Fatalf("finishUpdate error=%v, want SIGTERM cancellation", err)
	}
	if committed {
		t.Fatal("interrupted independent start must not commit the replacement")
	}
	want := []string{"prepare", "drain", "apply", "stop", "start", "stop", "cancel", "rollback", "restart-old"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}
