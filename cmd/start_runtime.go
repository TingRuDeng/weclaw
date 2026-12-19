package cmd

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/api"
	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/ilink"
	"github.com/TingRuDeng/weclaw/internal/airuns"
	"github.com/TingRuDeng/weclaw/internal/antigravity"
	"github.com/TingRuDeng/weclaw/messaging"
	"github.com/TingRuDeng/weclaw/mobile"
	"github.com/TingRuDeng/weclaw/observability"
	"github.com/TingRuDeng/weclaw/platform"
)

type startRuntime struct {
	ctx             context.Context
	cancel          context.CancelFunc
	cfg             *config.Config
	handler         *messaging.Handler
	registry        *platform.Registry
	trace           *observability.Store
	drain           runtimeDrainer
	shutdownTimeout time.Duration
	configModTime   time.Time
	runBridgeFn     func() error
	shutdown        *runtimeShutdownDecision
	mobileServer    *mobile.Server
}

// runtimeShutdownDecision records the coordinated Host policy once and applies
// it at the single final Agent shutdown boundary.
type runtimeShutdownDecision struct {
	once     sync.Once
	stopHost bool
}

func (d *runtimeShutdownDecision) stop(handler *messaging.Handler) {
	if d == nil || handler == nil {
		return
	}
	d.once.Do(func() { handler.StopAgentsWithHostPolicy(d.stopHost) })
}

type runtimeDrainer interface {
	Drain(context.Context, bool) (messaging.RuntimeDrainResult, error)
}

type runtimeShutdownCoordinator interface {
	PrepareRuntimeRestart(context.Context, bool) (messaging.RuntimeRestartResult, error)
}

const defaultRuntimeShutdownTimeout = 10 * time.Second

type backgroundStartOps struct {
	loadAccounts             func() ([]*ilink.Credentials, error)
	persistPlatformSelection func(*config.Config, int) error
	runDaemon                func() error
}

// runBackgroundStart 在派生后台进程前完成凭据检查。
func runBackgroundStart(cfg *config.Config) error {
	fingerprint, err := claudePreflightFingerprint(cfg)
	if err != nil {
		return err
	}
	return runBackgroundStartWithOps(cfg, backgroundStartOps{
		loadAccounts: ilink.LoadAllCredentials,
		persistPlatformSelection: func(cfg *config.Config, count int) error {
			return persistLegacyWeChatSelection(cfg, count, config.Update)
		},
		runDaemon: func() error { return runDaemon(fingerprint) },
	})
}

// runBackgroundStartWithOps 保证凭据加载和 daemon 启动按失败边界顺序执行。
func runBackgroundStartWithOps(cfg *config.Config, ops backgroundStartOps) error {
	var accountCount int
	if needsWechatAccounts(cfg) {
		accounts, err := ops.loadAccounts()
		if err != nil {
			return fmt.Errorf("failed to load credentials: %w", err)
		}
		accountCount = len(accounts)
	}
	if ops.persistPlatformSelection != nil {
		if err := ops.persistPlatformSelection(cfg, accountCount); err != nil {
			return err
		}
	}
	selection := resolvePlatformSelection(cfg, accountCount)
	if selection.wechat && accountCount == 0 {
		return fmt.Errorf("未找到微信账号，请先运行 weclaw wechat login")
	}
	return ops.runDaemon()
}

// runForegroundStart 创建就绪通知器后进入前台服务主流程。
func runForegroundStart(cfg *config.Config) (retErr error) {
	notifier := newDaemonReadyNotifierFromEnv()
	defer notifier.NotifyError(&retErr)
	return runForegroundStartWithNotifier(cfg, notifier)
}

// runForegroundStartWithNotifier 依次准备状态、账号、Agent、平台与服务运行时，并在服务监听后回报就绪。
func runForegroundStartWithNotifier(cfg *config.Config, notifier *daemonReadyNotifier) error {
	runtimeLock, err := acquireRuntimeLock()
	if err != nil {
		return err
	}
	defer runtimeLock.Close()
	if err := writeCurrentRuntimeState(currentServiceMode()); err != nil {
		return fmt.Errorf("write runtime state: %w", err)
	}
	defer func() { _ = removeRuntimeStateIfPID(os.Getpid()) }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	accounts, err := loadStartAccounts(cfg)
	if err != nil {
		return err
	}
	if err := detectStartAgents(cfg); err != nil {
		return err
	}
	traceStore := newStartTraceStore()
	handler := newStartHandlerWithTrace(cfg, traceStore)
	if agClient, err := antigravity.NewClient(""); err != nil {
		log.Printf("Antigravity sidecar client unavailable: %v", err)
	} else {
		handler.SetAntigravityClient(agClient)
	}
	backgroundStarts := make([]<-chan struct{}, 0, 2)
	// Early startup failures retain the existing default of stopping every
	// process-owning Agent. A coordinated shutdown overwrites the policy with
	// the Host decision carried by PrepareRuntimeRestart.
	shutdown := &runtimeShutdownDecision{stopHost: true}
	defer func() {
		cancel()
		waitCtx, waitCancel := context.WithTimeout(context.Background(), defaultRuntimeShutdownTimeout)
		defer waitCancel()
		timedOut := false
		for _, done := range backgroundStarts {
			select {
			case <-done:
			case <-waitCtx.Done():
				timedOut = true
			}
			if timedOut {
				break
			}
		}
		if timedOut {
			log.Printf("Timed out waiting for startup Agent cleanup: %v", waitCtx.Err())
		}
		shutdown.stop(handler)
	}()
	recoveryCtx, recoveryCancel := context.WithTimeout(ctx, 2*time.Minute)
	if err := handler.RecoverRuntimeRestart(recoveryCtx); err != nil {
		recoveryCancel()
		return fmt.Errorf("恢复协调重启事务失败: %w", err)
	}
	recoveryCancel()
	if done, err := startCodexAppDaemonReuseAgentWithDone(ctx, handler, cfg); err != nil {
		return err
	} else {
		backgroundStarts = append(backgroundStarts, done)
	}
	backgroundStarts = append(backgroundStarts, startDefaultAgent(ctx, handler, cfg))
	registry, err := newStartRegistry(accounts, cfg, handler)
	if err != nil {
		return err
	}
	// 开放入站前用磁盘最新权限覆盖启动预检快照，避免启动窗口内撤销的用户继续生效。
	configModTime, err := applyStartupPlatformAccess(registry)
	if err != nil {
		return fmt.Errorf("应用磁盘最新平台权限失败: %w", err)
	}
	handler.SetPlatformRegistry(registry)
	handler.SetPlatformAccessUpdater(latestPlatformAccessUpdater(registry))
	runtime := startRuntime{
		ctx: ctx, cancel: cancel, cfg: cfg, handler: handler, registry: registry, trace: traceStore,
		drain: handler, shutdownTimeout: defaultRuntimeShutdownTimeout, configModTime: configModTime,
		shutdown: shutdown,
	}
	if err := runtime.startServices(); err != nil {
		return err
	}
	notifier.NotifyReady()
	return runtime.runUntilShutdown(signals)
}

type startAgentEnsurer interface {
	EnsureAgentStarted(context.Context, string) (agent.Agent, error)
}

// startCodexAppDaemonReuseAgent 在严格共享模式下同步验证唯一 Host；兼容配置
// 仍沿用后台预热，避免改变旧版启动可用性。
func startCodexAppDaemonReuseAgent(ctx context.Context, handler startAgentEnsurer, cfg *config.Config) error {
	_, err := startCodexAppDaemonReuseAgentWithDone(ctx, handler, cfg)
	return err
}

func startCodexAppDaemonReuseAgentWithDone(ctx context.Context, handler startAgentEnsurer, cfg *config.Config) (<-chan struct{}, error) {
	done := make(chan struct{})
	if cfg != nil {
		if agentCfg, ok := cfg.Agents["codex"]; ok && agentCfg.EffectiveCodexMultiFrontend() {
			log.Printf("Preparing required Codex shared Host...")
			if _, err := handler.EnsureAgentStarted(ctx, "codex"); err != nil {
				close(done)
				return done, fmt.Errorf("启动 Codex 多前端共享失败: %w", err)
			}
			close(done)
			return done, nil
		}
	}
	if !shouldWarmCodexAppDaemonReuse(cfg) {
		close(done)
		return done, nil
	}
	go func() {
		defer close(done)
		log.Printf("Preparing Codex App daemon reuse in background...")
		if _, err := handler.EnsureAgentStarted(ctx, "codex"); err != nil {
			log.Printf("Failed to prepare Codex App daemon reuse: %v", err)
		}
	}()
	return done, nil
}

func shouldWarmCodexAppDaemonReuse(cfg *config.Config) bool {
	if runtime.GOOS != "darwin" || cfg == nil {
		return false
	}
	agentCfg, ok := cfg.Agents["codex"]
	if !ok || !agentCfg.EffectiveCodexAppDaemon() || !isCodexAppServerAgent(agentCfg) {
		return false
	}
	mode := agentCfg.EffectiveCodexHostMode()
	return (mode == "auto" || mode == "daemon" || mode == "shared") &&
		strings.TrimSpace(agentCfg.AppServerSocket) == "" && strings.TrimSpace(agentCfg.RunAsUser) == ""
}

// loadStartAccounts 加载微信账号；缺少显式启用微信的凭证时直接失败。
func loadStartAccounts(cfg *config.Config) ([]*ilink.Credentials, error) {
	if !needsWechatAccounts(cfg) {
		return nil, nil
	}
	accounts, err := ilink.LoadAllCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to load credentials: %w", err)
	}
	if err := persistLegacyWeChatSelection(cfg, len(accounts), config.Update); err != nil {
		return nil, err
	}
	selection := resolvePlatformSelection(cfg, len(accounts))
	if !selection.wechat || len(accounts) > 0 {
		return accounts, nil
	}
	return nil, fmt.Errorf("未找到微信账号，请先运行 weclaw wechat login")
}

// detectStartAgents 自动探测 Agent，并在保存后再次验证 Claude ACP 配置。
// 后台子进程复用父进程的探测结果，跳过重复的全量自动探测。
func detectStartAgents(cfg *config.Config) error {
	detect := config.DetectAndConfigure
	if os.Getenv(daemonChildEnv) == "1" {
		detect = func(*config.Config) bool { return false }
	}
	changed := false
	var committed *config.Config
	if err := config.Update(func(latest *config.Config) error {
		changed = detect(latest)
		if err := latest.ValidateClaudeACPAgents(); err != nil {
			return err
		}
		if _, preflighted := cfg.Agents["claude"]; !preflighted {
			if _, appeared := latest.Agents["claude"]; appeared {
				return fmt.Errorf("Claude 配置在启动预检后发生变化，请重新执行 weclaw start")
			}
		} else {
			resolvedChanged, err := applyPreflightedClaudeConfig(cfg, latest)
			if err != nil {
				return err
			}
			changed = resolvedChanged || changed
		}
		committed = latest
		return nil
	}); err != nil {
		return err
	}
	if committed != nil {
		*cfg = *committed
	}
	if changed {
		path, _ := config.ConfigPath()
		log.Printf("Auto-detected agents saved to %s", path)
	}
	return nil
}

func newStartHandlerWithTrace(cfg *config.Config, traceStore *observability.Store) *messaging.Handler {
	var protocolTrace observability.ProtocolRecorder
	if traceStore != nil && codexProtocolTraceEnabled() {
		protocolTrace = traceStore
	}
	logAvailableAgents(cfg)
	handler := messaging.NewHandlerWithErrorFactory(func(ctx context.Context, name string) (agent.Agent, error) {
		return createAgentByNameWithError(ctx, cfg, name, protocolTrace)
	}, saveDefaultAgent)
	handler.SetVersion(Version)
	handler.SetTraceRecorder(traceStore)
	handler.SetCodexRestartFactory(func(name string) (agent.CodexRestartController, error) {
		selected, ok := cfg.Agents[name]
		if !ok || !selected.UsesNativeCodexClient() {
			return nil, fmt.Errorf("原生 Codex 维护配置不可用")
		}
		return newACPAgentFromConfig(name, selected, protocolTrace), nil
	})
	configureHandlerMetadata(handler, cfg)
	configureHandlerState(handler)
	configureHandlerAccess(handler, cfg)
	return handler
}

func newStartTraceStore() *observability.Store {
	path := observability.DefaultPath()
	store, err := observability.NewStore(observability.StoreOptions{
		Path: path, IncludeProtocolPayload: envBool("WECLAW_CODEX_PROTOCOL_TRACE_PAYLOAD"),
	})
	if err != nil {
		log.Printf("[trace] disabled: %v", err)
		return nil
	}
	return store
}

func codexProtocolTraceEnabled() bool {
	return envBool("WECLAW_CODEX_PROTOCOL_TRACE") || envBool("WECLAW_CODEX_PROTOCOL_TRACE_PAYLOAD")
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// logAvailableAgents 记录可用 Agent，便于确认自动探测结果。
func logAvailableAgents(cfg *config.Config) {
	if len(cfg.Agents) == 0 {
		return
	}
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	log.Printf("Available agents: %v (default: %s)", names, cfg.DefaultAgent)
}

// configureHandlerMetadata 配置 Agent 元数据、工作目录和进度策略。
func configureHandlerMetadata(handler *messaging.Handler, cfg *config.Config) {
	metas := make([]messaging.AgentMeta, 0, len(cfg.Agents))
	workDirs := make(map[string]string, len(cfg.Agents))
	for name, agCfg := range cfg.Agents {
		command := agCfg.Command
		if agCfg.Type == "http" {
			command = agCfg.Endpoint
		}
		metas = append(metas, messaging.AgentMeta{
			Name: name, Type: agCfg.Type, Command: command, Model: agCfg.Model, Effort: agCfg.Effort,
			CodexNativeClient: agCfg.UsesNativeCodexClient(),
		})
		if agCfg.Cwd != "" {
			workDirs[name] = agCfg.Cwd
		}
	}
	handler.SetAgentMetas(metas)
	handler.SetAgentWorkDirs(workDirs)
	handler.SetProgressConfig(cfg.Progress)
	handler.SetAgentProgressConfigs(extractAgentProgressConfigs(cfg.Agents))
	handler.SetPlatformProgressConfigs(extractPlatformProgressConfigs(cfg.Platforms))
	handler.SetPlatformDefaultAgents(extractPlatformDefaultAgents(cfg.Platforms))
	handler.SetCustomAliases(config.BuildAliasMap(cfg.Agents))
}

// configureHandlerState 装载路由、Codex、Claude 与飞书身份状态文件。
func configureHandlerState(handler *messaging.Handler) {
	if err := handler.SetAgentSessionFile(messaging.DefaultAgentSessionFile()); err != nil {
		log.Printf("加载会话 Agent 状态失败：%v", err)
	}
	handler.SetCodexSessionFile(messaging.DefaultCodexSessionFile())
	handler.SetFeishuIdentityFile(messaging.DefaultFeishuIdentityFile())
	if err := handler.SetClaudeSessionFile(messaging.DefaultClaudeSessionFile()); err != nil {
		log.Printf("加载 Claude 会话状态失败：%v", err)
	}
	if err := handler.SetPiSessionFile(messaging.DefaultPiSessionFile()); err != nil {
		log.Printf("加载 Pi 会话绑定失败：%v", err)
	}
	if err := handler.SetAgySessionFile(messaging.DefaultAgySessionFile()); err != nil {
		log.Printf("加载 Agy 会话绑定失败：%v", err)
	}
	if err := handler.SetWorkspaceRegistryFile(messaging.DefaultWorkspaceRegistryFile()); err != nil {
		log.Printf("加载工作空间登记状态失败：%v", err)
	}
}

// configureHandlerAccess 配置文件保存、限流与审计。
func configureHandlerAccess(handler *messaging.Handler, cfg *config.Config) {
	if cfg.SaveDir != "" {
		handler.SetSaveDir(cfg.SaveDir)
		log.Printf("Image save directory: %s", cfg.SaveDir)
	}
	if len(cfg.LegacyAdminUsers) > 0 {
		log.Printf("WARNING: legacy admin_users is ignored (%d entries); access is granted only by each platform or bot allowed_users and is not migrated automatically", len(cfg.LegacyAdminUsers))
	}
	handler.SetRateLimitPerMinute(cfg.RateLimitPerMinute)
	if cfg.RateLimitPerMinute > 0 {
		log.Printf("Rate limit: %d agent invocations per user per minute", cfg.RateLimitPerMinute)
	}
	configureHandlerAudit(handler, cfg)
}

// configureHandlerAudit 按配置启用文件审计日志。
func configureHandlerAudit(handler *messaging.Handler, cfg *config.Config) {
	if cfg.AuditLog != nil && !*cfg.AuditLog {
		return
	}
	auditPath := cfg.AuditLogPath
	if auditPath == "" {
		auditPath = messaging.DefaultAuditLogPath()
	}
	handler.SetAuditLogger(messaging.NewFileAuditLogger(auditPath))
	log.Printf("Audit log: %s", auditPath)
}

// startDefaultAgent 后台初始化默认 Agent，使平台监听无需等待握手完成。
func startDefaultAgent(ctx context.Context, handler *messaging.Handler, cfg *config.Config) <-chan struct{} {
	done := make(chan struct{})
	initialDefault := strings.TrimSpace(cfg.DefaultAgent)
	if selected, ok := cfg.Agents[initialDefault]; ok && selected.UsesNativeCodexClient() {
		handler.SetDefaultAgentName(initialDefault)
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if initialDefault == "" {
			log.Println("No default agent configured, staying in echo mode")
			return
		}
		log.Printf("Initializing default agent %q in background...", initialDefault)
		ag, err := handler.EnsureAgentStarted(ctx, initialDefault)
		if err != nil {
			log.Printf("Failed to initialize default agent %q, staying in echo mode: %v", initialDefault, err)
			return
		}
		handler.RegisterInitialDefaultAgent(initialDefault, ag)
	}()
	return done
}

// newStartRegistry 创建供主动发送、入站消息和身份观察共享的平台注册表。
func newStartRegistry(accounts []*ilink.Credentials, cfg *config.Config, handler *messaging.Handler) (*platform.Registry, error) {
	return buildPlatformRegistry(accounts, cfg,
		platform.WithIdentityObserver(handler.ObserveFeishuIdentity),
		platform.WithDenyNoticeProvider(handler.ObserveDeniedIdentity),
	)
}

// startServices 启动热加载、HTTP API 与重启完成通知。
func (runtime *startRuntime) startServices() error {
	if err := runtime.handler.StartTerminalOutbox(runtime.ctx, runtime.registry, messaging.DefaultTerminalOutboxFile()); err != nil {
		return fmt.Errorf("start terminal outbox: %w", err)
	}
	if err := runtime.handler.StartCodexFollowerReconciler(runtime.ctx, runtime.registry); err != nil {
		return fmt.Errorf("start Codex follower reconciler: %w", err)
	}
	go runSoftConfigReloader(runtime.ctx, runtime.handler, runtime.registry, runtime.configModTime)
	var mobileManager *mobile.DeviceManager
	var mobileServer *mobile.Server
	if runtime.cfg.Mobile.Enabled {
		manager, err := mobile.NewDeviceManager(runtime.cfg.Mobile)
		if err != nil {
			return fmt.Errorf("prepare mobile device manager: %w", err)
		}
		mobileManager = manager
		var runsClient mobile.RunsClient
		if runtime.cfg.Mobile.AIRuns.Enabled {
			allowed := make([]string, 0, len(runtime.cfg.Agents))
			for _, agentCfg := range runtime.cfg.Agents {
				if cwd := strings.TrimSpace(agentCfg.Cwd); cwd != "" {
					allowed = append(allowed, cwd)
				}
			}
			client, err := airuns.NewClient(airuns.Options{
				Enabled: true, AutoStart: runtime.cfg.Mobile.AIRuns.AutoStart,
				AllowedWorkspaces: allowed,
			})
			if err != nil {
				return fmt.Errorf("prepare ai runs client: %w", err)
			}
			runsClient = client
		}
		server, err := mobile.NewServer(runtime.cfg.Mobile, runtime.handler.ControlFacade(),
			mobile.WithDeviceManager(manager), mobile.WithRunsClient(runsClient))
		if err != nil {
			return fmt.Errorf("prepare mobile server: %w", err)
		}
		listeners, err := server.ListenAll()
		if err != nil {
			return fmt.Errorf("listen mobile server: %w", err)
		}
		mobileServer = server
		go func() {
			if err := server.ServeAll(runtime.ctx, listeners); err != nil {
				log.Printf("Mobile server error: %v", err)
			}
		}()
	}
	apiOptions := []api.Option{
		api.WithToken(runtime.cfg.APIToken),
		api.WithAllowInsecureHTTP(runtime.cfg.APIAllowInsecureHTTP),
		api.WithRegistry(runtime.registry),
		api.WithRuntimeStatusProvider(runtime.handler),
		api.WithRuntimeRestartController(runtime.handler),
		api.WithCodexAccountController(runtime.handler),
		api.WithCodexCLIHostController(runtime.handler),
		api.WithTraceQueryProvider(runtime.trace),
		api.WithTerminalOutboxController(runtime.handler),
	}
	if mobileManager != nil {
		apiOptions = append(apiOptions, api.WithMobileDeviceManager(mobileManager))
	}
	apiServer := api.NewServer(runtime.apiAddress(), apiOptions...)
	ln, err := apiServer.Listen()
	if err != nil {
		return err
	}
	go func() {
		if err := apiServer.Serve(runtime.ctx, ln); err != nil {
			log.Printf("API server error: %v", err)
		}
	}()
	go runtime.handler.DeliverPendingRestartNotifications(runtime.ctx, runtime.registry, Version)
	runtime.mobileServer = mobileServer
	return nil
}

// apiAddress 按命令行参数优先级解析 API 监听地址。
func (runtime startRuntime) apiAddress() string {
	if apiAddrFlag != "" {
		return apiAddrFlag
	}
	return runtime.cfg.APIAddr
}

// runBridge 运行平台消息桥，并在所有平台退出后结束前台进程。
func (runtime startRuntime) runBridge() error {
	if runtime.registry == nil || len(runtime.registry.RegisteredAccounts()) == 0 {
		log.Printf("No messaging platform enabled; API-only service is running. Restart WeClaw after configuring a platform.")
		<-runtime.ctx.Done()
		return nil
	}
	log.Printf("Starting message bridge...")
	if err := runtime.registry.Run(runtime.ctx, runtime.handler.HandleMessage); err != nil {
		return err
	}
	log.Println("All platforms stopped")
	return nil
}

func (runtime startRuntime) runUntilShutdown(signals <-chan os.Signal) error {
	bridge := runtime.runBridge
	if runtime.runBridgeFn != nil {
		bridge = runtime.runBridgeFn
	}
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- bridge()
	}()
	var bridgeErr error
	bridgeFinished := false
	select {
	case bridgeErr = <-bridgeDone:
		bridgeFinished = true
		log.Printf("Message bridge stopped; coordinating runtime shutdown...")
	case sig := <-signals:
		log.Printf("Received %s, draining active tasks before shutdown...", sig)
	}

	timeout := runtime.shutdownTimeout
	if timeout <= 0 {
		timeout = defaultRuntimeShutdownTimeout
	}
	if coordinator, ok := runtime.drain.(runtimeShutdownCoordinator); ok {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
		result, err := coordinator.PrepareRuntimeRestart(shutdownCtx, true)
		cancel()
		if runtime.shutdown != nil {
			runtime.shutdown.stopHost = err == nil && result.StopsManagedHost()
		}
		if err != nil {
			log.Printf("Coordinated Codex Host shutdown was not completed; preserving Host: %v", err)
		} else if result.RemainingTasks > 0 {
			log.Printf("Coordinated shutdown timed out with %d task(s); startup recovery will close persisted cards", result.RemainingTasks)
		}
	} else if runtime.drain != nil {
		drainCtx, cancel := context.WithTimeout(context.Background(), timeout)
		result, err := runtime.drain.Drain(drainCtx, true)
		cancel()
		if err != nil {
			log.Printf("Graceful task drain failed: %v", err)
		} else if result.RemainingTasks > 0 {
			log.Printf("Graceful task drain timed out with %d task(s); startup recovery will close persisted cards", result.RemainingTasks)
		}
	}
	if runtime.cancel != nil {
		runtime.cancel()
	}
	if runtime.mobileServer != nil {
		_ = runtime.mobileServer.Close()
	}
	if runtime.handler != nil {
		if facade := runtime.handler.ControlFacade(); facade != nil {
			facade.Close()
		}
		runtime.handler.StopAntigravityObservers()
	}
	if bridgeFinished {
		return bridgeErr
	}
	return <-bridgeDone
}
