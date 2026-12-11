package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
	"github.com/spf13/cobra"
)

const githubRepo = "TingRuDeng/weclaw"
const giteeRepo = "jimdeng891/weclaw"

var updateRestartFlag bool
var updateSourceFlag string
var updatePackageFlag string
var updateTargetFlag string

func init() {
	updateCmd.Flags().BoolVar(&updateRestartFlag, "restart", false, "更新后重启 WeClaw 服务（显式旧模式时同步协调受管 Codex Host）")
	updateCmd.Flags().BoolVar(&restartForceFlag, "force", false, "中断本地任务（仅显式旧模式会关闭 Codex App 并强制停止当前用户的 Codex Host）")
	updateCmd.Flags().StringVar(&updateSourceFlag, "source", "", "更新来源：auto、github 或 gitee（默认读取配置）")
	updateCmd.Flags().StringVar(&updatePackageFlag, "from-package", "", "从已封装的本地包目录更新，不查询远端版本、不重启")
	updateCmd.Flags().StringVar(&updateTargetFlag, "target", "", "本地包安装目标（仅用于 --from-package，默认当前程序）")
	rootCmd.AddCommand(updateCmd)
	rootCmd.AddCommand(versionCmd)
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "查看当前版本",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("weclaw %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
	},
}

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "更新 WeClaw",
	RunE:  runUpdate,
}

func runUpdate(cmd *cobra.Command, args []string) error {
	if updatePackageFlag != "" {
		if updateSourceFlag != "" || updateRestartFlag || restartForceFlag || os.Getenv("WECLAW_UPDATE_RELEASE_TAG") != "" {
			return fmt.Errorf("--from-package 不可与远端来源、版本覆盖或重启选项组合；安装后请显式执行 restart")
		}
		return installLocalPackage(cmd.Context(), updatePackageFlag, updateTargetFlag, defaultUpdateCompletionOps(), os.Stdout)
	}
	if updateTargetFlag != "" {
		return fmt.Errorf("--target 只能与 --from-package 一起使用")
	}
	fmt.Println("正在检查更新...")
	latest, overridden, err := updateReleaseTagOverride()
	if err != nil {
		return fmt.Errorf("检查目标版本失败: %w", err)
	}
	sources := []releaseSource{releaseSourceGitHub}
	if !overridden {
		cfg, loadErr := config.Load()
		if loadErr != nil {
			return fmt.Errorf("读取更新来源配置失败: %w", loadErr)
		}
		source, sourceErr := effectiveReleaseSource(updateSourceFlag, cfg.UpdateSource)
		if sourceErr != nil {
			return sourceErr
		}
		latest, sources, err = resolveLatestRelease(source, getLatestVersion, func() (string, error) {
			return getGiteeLatestVersionFromBase(giteeAPIBaseURL)
		})
		if err != nil {
			return fmt.Errorf("检查最新版本失败: %w", err)
		}
	}
	return finishUpdate(
		cmd.Context(), Version, latest, updateRestartFlag, restartForceFlag,
		func(version string) (updateTransaction, error) {
			return applyUpdateFromSources(version, sources)
		},
		defaultUpdateCompletionOps(), os.Stdout,
	)
}

func effectiveReleaseSource(flagValue string, configured string) (releaseSource, error) {
	if strings.TrimSpace(flagValue) != "" {
		return parseReleaseSource(flagValue)
	}
	return parseReleaseSource(configured)
}

type updateTransaction struct {
	commit func()
	// rollback 在提交前恢复旧二进制；对已替换的更新必须可重复安全调用。
	rollback func() error
	// start 由安装目标的新二进制独立执行 start；nil 时退回当前进程已预检的启动闭包。
	start func(context.Context) error
}

func (transaction updateTransaction) Commit() {
	if transaction.commit != nil {
		transaction.commit()
	}
}

func (transaction updateTransaction) Rollback() error {
	if transaction.rollback == nil {
		return nil
	}
	return transaction.rollback()
}

// finishUpdate 只在实际替换二进制或显式要求重启时执行启动预检。
func finishUpdate(
	ctx context.Context,
	current string,
	latest string,
	restart bool,
	force bool,
	apply func(string) (updateTransaction, error),
	completion updateCompletionOps,
	out io.Writer,
) error {
	if latest == current {
		fmt.Fprintf(out, "已是最新版本 (%s)\n", current)
		if !restart {
			return nil
		}
		return completeUpdate(ctx, true, force, completion)
	}
	if !stableUpdateReleaseTagPattern.MatchString(latest) {
		return fmt.Errorf("拒绝无效的目标版本 %q，必须是 vX.Y.Z 格式", latest)
	}
	if stableUpdateReleaseTagPattern.MatchString(current) {
		comparison, err := compareStableReleaseTags(current, latest)
		if err != nil {
			return fmt.Errorf("比较更新版本失败: %w", err)
		}
		if comparison > 0 {
			return fmt.Errorf("拒绝从 %s 降级到 %s", current, latest)
		}
	}
	if restart {
		return finishRestartUpdate(ctx, latest, force, apply, completion)
	}
	transaction, err := apply(latest)
	if err != nil {
		return err
	}
	if err := completeUpdateWithRollback(ctx, false, force, completion, transaction.Rollback); err != nil {
		return err
	}
	transaction.Commit()
	return nil
}

// finishRestartUpdate 把重启路径固定为：启动预检 -> 排空 -> 替换二进制 ->
// 停止旧服务 -> 由安装目标的新二进制独立启动。替换后任何失败、ctx 取消或
// SIGINT/SIGTERM 都在提交前恢复旧二进制，并在已排空时取消排空。
func finishRestartUpdate(
	ctx context.Context,
	latest string,
	force bool,
	apply func(string) (updateTransaction, error),
	ops updateCompletionOps,
) error {
	signals, stopInterrupts := updateInterruptChannel(ops)
	defer stopInterrupts()
	interrupts := newUpdateInterrupts(signals)

	prepared, err := ops.prepare(ctx)
	if err != nil {
		return err
	}
	if err := interrupts.check(ctx); err != nil {
		return err
	}
	if err := ops.ensureSafe(ctx, force, prepared.cfg); err != nil {
		if errors.Is(err, errCoordinatedRestartUnsupported) {
			return err
		}
		return compensateRestartDrain(err, ops.cancelDrain, prepared.cfg)
	}
	if err := interrupts.check(ctx); err != nil {
		return compensateRestartDrain(err, ops.cancelDrain, prepared.cfg)
	}
	transaction, err := apply(latest)
	if err != nil {
		return compensateRestartDrain(err, ops.cancelDrain, prepared.cfg)
	}
	if err := interrupts.check(ctx); err != nil {
		return abortDrainedUpdate(err, prepared, ops, transaction.Rollback)
	}
	if !ops.running() {
		if err := interrupts.check(ctx); err != nil {
			return abortDrainedUpdate(err, prepared, ops, transaction.Rollback)
		}
		transaction.Commit()
		fmt.Fprintln(ops.out, "更新完成；当前服务未运行，请执行 weclaw start。")
		return nil
	}
	if ops.isSystemd != nil && ops.isSystemd() {
		fmt.Fprintln(ops.out, "正在通过 systemd 重启新版本...")
		if ops.restartSystemd == nil {
			return abortDrainedUpdate(fmt.Errorf("systemd restart is unavailable"), prepared, ops, transaction.Rollback)
		}
		if err := ops.restartSystemd(); err != nil {
			return abortDrainedUpdate(fmt.Errorf("更新完成，但 systemd 重启失败: %w", err), prepared, ops, transaction.Rollback)
		}
		if err := interrupts.check(ctx); err != nil {
			return abortDrainedUpdate(err, prepared, ops, transaction.Rollback)
		}
		transaction.Commit()
		return nil
	}
	fmt.Fprintln(ops.out, "正在停止旧服务...")
	if err := ops.stop(); err != nil {
		log.Printf("停止旧服务失败：%v", err)
		cause := compensateRestartDrain(
			fmt.Errorf("更新完成，但停止旧服务失败: %w", err), ops.cancelDrain, prepared.cfg,
		)
		return recoverPreviousUpdate(prepared, ops, cause, transaction.Rollback)
	}
	if err := interrupts.check(ctx); err != nil {
		cause := compensateRestartDrain(err, ops.cancelDrain, prepared.cfg)
		return recoverPreviousUpdate(prepared, ops, cause, transaction.Rollback)
	}
	fmt.Fprintln(ops.out, "正在启动新版本...")
	startErr := interrupts.run(ctx, func(runCtx context.Context) error {
		return startUpdatedService(runCtx, prepared, transaction)
	})
	if interruptErr := interrupts.check(ctx); interruptErr != nil {
		if startErr != nil {
			return abortStartedUpdate(errors.Join(startErr, interruptErr), prepared, ops, transaction.Rollback)
		}
		return abortStartedUpdate(interruptErr, prepared, ops, transaction.Rollback)
	}
	if startErr != nil {
		log.Printf("启动新版本失败：%v", startErr)
		cause := compensateRestartDrain(
			fmt.Errorf("更新完成，但启动新服务失败: %w", startErr), ops.cancelDrain, prepared.cfg,
		)
		return recoverPreviousUpdate(prepared, ops, cause, transaction.Rollback)
	}
	transaction.Commit()
	return nil
}

// abortStartedUpdate 在独立启动完成后命中中断时先停止新服务，再恢复旧二进制与旧服务。
func abortStartedUpdate(cause error, prepared preparedStart, ops updateCompletionOps, rollback func() error) error {
	if ops.stop != nil {
		if stopErr := ops.stop(); stopErr != nil {
			cause = errors.Join(cause, fmt.Errorf("停止新启动的服务失败: %w", stopErr))
		}
	}
	cause = compensateRestartDrain(cause, ops.cancelDrain, prepared.cfg)
	if rollback != nil {
		if err := rollback(); err != nil {
			return errors.Join(cause, fmt.Errorf("恢复旧版本失败: %w", err))
		}
		fmt.Fprintln(ops.out, "更新未完成；已恢复旧版本。")
	}
	if ops.running != nil && ops.running() {
		return errors.Join(cause, fmt.Errorf("新启动的服务仍在运行，请手动停止后执行 weclaw start"))
	}
	if prepared.run != nil {
		fmt.Fprintln(ops.out, "正在恢复旧版本服务...")
		if err := prepared.run(); err != nil {
			return errors.Join(cause, fmt.Errorf("旧版本已恢复，但原服务重新启动失败: %w", err))
		}
		fmt.Fprintln(ops.out, "旧版本服务已恢复运行。")
	}
	return cause
}

// abortDrainedUpdate 在旧服务尚未停止时取消排空并恢复旧二进制。
func abortDrainedUpdate(cause error, prepared preparedStart, ops updateCompletionOps, rollback func() error) error {
	cause = compensateRestartDrain(cause, ops.cancelDrain, prepared.cfg)
	return rollbackUpdatedBinary(cause, rollback, ops.out)
}

// updateInterrupts 保存 Commit 前已到达的终止信号，并在独立启动期间取消 runCtx。
type updateInterrupts struct {
	signals    <-chan os.Signal
	mu         sync.Mutex
	pending    os.Signal
	hasPending bool
}

func newUpdateInterrupts(signals <-chan os.Signal) *updateInterrupts {
	return &updateInterrupts{signals: signals}
}

func (u *updateInterrupts) record(sig os.Signal) {
	if u == nil {
		return
	}
	u.mu.Lock()
	if !u.hasPending {
		u.pending = sig
		u.hasPending = true
	}
	u.mu.Unlock()
}

// poll 非阻塞读取一个信号并记录，供所有 Commit 前检查复用。
func (u *updateInterrupts) poll() bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.hasPending {
		return true
	}
	if u.signals == nil {
		return false
	}
	select {
	case sig, ok := <-u.signals:
		if !ok {
			return false
		}
		u.pending = sig
		u.hasPending = true
		return true
	default:
		return false
	}
}

func (u *updateInterrupts) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("更新在提交前被取消: %w", err)
	}
	if u.poll() {
		u.mu.Lock()
		sig := u.pending
		u.mu.Unlock()
		if sig == nil {
			return fmt.Errorf("更新在提交前被中断")
		}
		return fmt.Errorf("更新在提交前收到 %s 信号", sig)
	}
	return nil
}

// run 在独立启动期间监听信号；收到信号时记录、取消 runCtx 并等待启动返回。
func (u *updateInterrupts) run(ctx context.Context, start func(context.Context) error) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- start(runCtx)
	}()
	if u == nil || u.signals == nil {
		return <-done
	}
	select {
	case err := <-done:
		return err
	case sig, ok := <-u.signals:
		if !ok {
			return <-done
		}
		u.record(sig)
		cancel()
		return <-done
	}
}

// updateInterruptChannel 只在重启路径监听终止信号；测试可注入固定通道。
func updateInterruptChannel(ops updateCompletionOps) (<-chan os.Signal, func()) {
	if ops.interrupts != nil {
		return ops.interrupts, func() {}
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	return signals, func() { signal.Stop(signals) }
}

// startUpdatedService 优先运行安装目标的新二进制，使其重新加载配置并自行计算
// Claude 预检指纹；没有安装目标时退回当前进程已预检的启动闭包。
func startUpdatedService(ctx context.Context, prepared preparedStart, transaction updateTransaction) error {
	if transaction.start != nil {
		return transaction.start(ctx)
	}
	return prepared.run()
}

// startInstalledDaemon 独立执行安装目标的新二进制 start，不继承旧进程的
// daemon 子进程标记、就绪管道或已计算的 Claude 预检指纹。
func startInstalledDaemon(ctx context.Context, executable string) error {
	cmd := newInstalledDaemonCommand(ctx, executable)
	cmd.Env = independentDaemonEnvironment(os.Environ())
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("执行 %s start: %w", executable, err)
	}
	return nil
}

// newInstalledDaemonCommand 让取消先发 SIGTERM 给启动器，并保留 5s 回收窗口；
// 启动器需要机会清理已派生但尚未写 PID 的 start -f 后台子进程。
func newInstalledDaemonCommand(ctx context.Context, executable string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, "start")
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// independentDaemonEnvironment 剥离旧进程的 daemon 运行态，让新二进制重新完成
// 预检并向自己的后台子进程传递新指纹。
func independentDaemonEnvironment(base []string) []string {
	result := make([]string, 0, len(base))
	prefixes := []string{
		daemonClaudePreflightEnv + "=",
		daemonChildEnv + "=",
		daemonReadyFDEnv + "=",
	}
	for _, entry := range base {
		skip := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(entry, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			result = append(result, entry)
		}
	}
	return result
}

func compareStableReleaseTags(left string, right string) (int, error) {
	parse := func(tag string) ([3]int, error) {
		var version [3]int
		if !stableUpdateReleaseTagPattern.MatchString(tag) {
			return version, fmt.Errorf("版本 %q 必须是 vX.Y.Z 格式", tag)
		}
		if _, err := fmt.Sscanf(tag, "v%d.%d.%d", &version[0], &version[1], &version[2]); err != nil {
			return version, fmt.Errorf("解析版本 %q: %w", tag, err)
		}
		return version, nil
	}
	leftVersion, err := parse(left)
	if err != nil {
		return 0, err
	}
	rightVersion, err := parse(right)
	if err != nil {
		return 0, err
	}
	for index := range leftVersion {
		if leftVersion[index] < rightVersion[index] {
			return -1, nil
		}
		if leftVersion[index] > rightVersion[index] {
			return 1, nil
		}
	}
	return 0, nil
}

func applyUpdateFromSources(latest string, sources []releaseSource) (updateTransaction, error) {
	fmt.Printf("当前版本: %s -> 最新版本: %s\n", Version, latest)
	filename, err := releaseAssetNameForRuntime(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return updateTransaction{}, err
	}

	fmt.Printf("正在下载 %s/%s...\n", latest, filename)
	tmpFile, err := tryReleaseSources(sources, func(source releaseSource) (string, error) {
		assetPath, err := downloadReleaseAssetFromSource(source, latest, filename)
		if err != nil {
			return "", err
		}
		if err := verifyReleaseAssetChecksumFromSource(source, latest, filename, assetPath); err != nil {
			_ = os.Remove(assetPath)
			return "", fmt.Errorf("校验发布文件摘要失败: %w", err)
		}
		return assetPath, nil
	})
	if err != nil {
		return updateTransaction{}, fmt.Errorf("下载失败: %w", err)
	}
	defer os.Remove(tmpFile)
	exePath, err := os.Executable()
	if err != nil {
		return updateTransaction{}, fmt.Errorf("定位当前可执行文件失败: %w", err)
	}
	if resolved, err := resolveSymlink(exePath); err == nil {
		exePath = resolved
	}
	if err := validateUpdateTargetMatchesRuntime(exePath); err != nil {
		return updateTransaction{}, err
	}

	transaction, err := installBinaryWithRollback(tmpFile, exePath)
	if err != nil {
		return updateTransaction{}, fmt.Errorf("替换可执行文件失败: %w", err)
	}
	transaction.start = func(ctx context.Context) error {
		return startInstalledDaemon(ctx, exePath)
	}
	fmt.Printf("已更新到 %s\n", latest)
	return transaction, nil
}

type updateCompletionOps struct {
	prepare        func(context.Context) (preparedStart, error)
	ensureSafe     func(context.Context, bool, *config.Config) error
	running        func() bool
	stop           func() error
	isSystemd      func() bool
	restartSystemd func() error
	cancelDrain    func(context.Context, *config.Config) error
	interrupts     <-chan os.Signal
	out            io.Writer
}

// defaultUpdateCompletionOps 复用正式启动预检，并保留更新命令原有的运行状态语义。
func defaultUpdateCompletionOps() updateCompletionOps {
	return updateCompletionOps{
		prepare: func(ctx context.Context) (preparedStart, error) {
			return prepareConfiguredStart(ctx, runBackgroundStart)
		},
		ensureSafe:     beginRestartDrainWithConfigOptions,
		running:        weclawIsRunningForRestart,
		stop:           stopAllWeclaw,
		isSystemd:      isSystemdManagedRuntime,
		restartSystemd: restartSystemdService,
		cancelDrain:    cancelRestartDrain,
		out:            os.Stdout,
	}
}

// completeUpdate 根据重启选项把预检错误转换为警告或停止前硬失败。
func completeUpdate(ctx context.Context, restart bool, force bool, ops updateCompletionOps) error {
	return completeUpdateWithRollback(ctx, restart, force, ops, nil)
}

func completeUpdateWithRollback(
	ctx context.Context,
	restart bool,
	force bool,
	ops updateCompletionOps,
	rollback func() error,
) error {
	prepared, err := ops.prepare(ctx)
	if err != nil {
		if restart || rollback != nil {
			return rollbackUpdatedBinary(err, rollback, ops.out)
		}
		fmt.Fprintf(ops.out, "警告：Claude ACP 依赖预检失败：%v\n", err)
		fmt.Fprintln(ops.out, "更新完成；修复依赖后运行 weclaw restart。")
		return nil
	}
	if !restart {
		fmt.Fprintln(ops.out, "更新完成；准备就绪后运行 weclaw restart。")
		return nil
	}
	if err := ops.ensureSafe(ctx, force, prepared.cfg); err != nil {
		if errors.Is(err, errCoordinatedRestartUnsupported) {
			return rollbackUpdatedBinary(err, rollback, ops.out)
		}
		return rollbackUpdatedBinary(compensateRestartDrain(err, ops.cancelDrain, prepared.cfg), rollback, ops.out)
	}
	return restartUpdatedServiceWithRollback(prepared, ops, rollback)
}

// restartUpdatedService 仅在旧服务实际运行时执行停止与已预检启动闭包。
func restartUpdatedService(prepared preparedStart, ops updateCompletionOps) error {
	return restartUpdatedServiceWithRollback(prepared, ops, nil)
}

func restartUpdatedServiceWithRollback(prepared preparedStart, ops updateCompletionOps, rollback func() error) error {
	if !ops.running() {
		fmt.Fprintln(ops.out, "更新完成；当前服务未运行，请执行 weclaw start。")
		return nil
	}
	if ops.isSystemd != nil && ops.isSystemd() {
		fmt.Fprintln(ops.out, "正在通过 systemd 重启新版本...")
		if ops.restartSystemd == nil {
			return rollbackUpdatedBinary(
				compensateRestartDrain(fmt.Errorf("systemd restart is unavailable"), ops.cancelDrain, prepared.cfg),
				rollback, ops.out,
			)
		}
		if err := ops.restartSystemd(); err != nil {
			return rollbackUpdatedBinary(
				compensateRestartDrain(fmt.Errorf("更新完成，但 systemd 重启失败: %w", err), ops.cancelDrain, prepared.cfg),
				rollback, ops.out,
			)
		}
		return nil
	}
	fmt.Fprintln(ops.out, "正在停止旧服务...")
	if err := ops.stop(); err != nil {
		log.Printf("停止旧服务失败：%v", err)
		cause := compensateRestartDrain(
			fmt.Errorf("更新完成，但停止旧服务失败: %w", err), ops.cancelDrain, prepared.cfg,
		)
		return recoverPreviousUpdate(prepared, ops, cause, rollback)
	}
	fmt.Fprintln(ops.out, "正在启动新版本...")
	if err := prepared.run(); err != nil {
		log.Printf("启动新版本失败：%v", err)
		return recoverPreviousUpdate(prepared, ops, fmt.Errorf("更新完成，但启动新服务失败: %w", err), rollback)
	}
	return nil
}

func rollbackUpdatedBinary(cause error, rollback func() error, out io.Writer) error {
	if rollback == nil {
		return cause
	}
	if err := rollback(); err != nil {
		return errors.Join(cause, fmt.Errorf("恢复旧版本失败: %w", err))
	}
	fmt.Fprintln(out, "更新未完成；已恢复旧版本。")
	return cause
}

func recoverPreviousUpdate(prepared preparedStart, ops updateCompletionOps, cause error, rollback func() error) error {
	if rollback == nil {
		return cause
	}
	if err := rollback(); err != nil {
		return errors.Join(cause, fmt.Errorf("恢复旧版本失败: %w", err))
	}
	if ops.running() {
		fmt.Fprintln(ops.out, "已恢复旧版本可执行文件；原服务仍在运行。")
		return cause
	}
	fmt.Fprintln(ops.out, "已恢复旧版本，正在重新启动原服务...")
	if err := prepared.run(); err != nil {
		return errors.Join(cause, fmt.Errorf("旧版本已恢复，但原服务重新启动失败: %w", err))
	}
	fmt.Fprintln(ops.out, "旧版本服务已恢复运行。")
	return cause
}
