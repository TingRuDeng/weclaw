package messaging

import (
	"context"
	"log"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TingRuDeng/weclaw/agent"
	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/internal/auththrottle"
	"github.com/TingRuDeng/weclaw/observability"
	"github.com/TingRuDeng/weclaw/platform"
)

// AgentFactory creates an agent by config name. Returns nil if the name is unknown.
type AgentFactory func(ctx context.Context, name string) agent.Agent

// AgentFactoryWithError preserves the concrete startup failure for callers that
// need to present an actionable recovery step instead of a generic unavailable
// message. NewHandler keeps the original AgentFactory API for embedders.
type AgentFactoryWithError func(ctx context.Context, name string) (agent.Agent, error)

// SaveDefaultFunc persists the default agent name to config file.
type SaveDefaultFunc func(name string) error

// ProgressChatAgent 支持在聊天过程中输出增量内容。
type ProgressChatAgent interface {
	ChatWithProgress(ctx context.Context, conversationID string, message string, onProgress func(delta string)) (string, error)
}

// AgentMeta holds static config info about an agent (for /status display).
type AgentMeta struct {
	Name    string
	Type    string // "acp", "cli", "http"
	Command string // binary path or endpoint
	Model   string
	Effort  string
	// CodexNativeClient leaves official daemon lifetime outside this service.
	CodexNativeClient bool
}

// Handler processes incoming WeChat messages and dispatches replies.
type Handler struct {
	mu                       sync.RWMutex
	agentsStopping           bool
	version                  string
	defaultName              string
	agents                   map[string]agent.Agent // name -> running agent
	agentStarts              map[string]*agentStartState
	agentMetas               []AgentMeta       // all configured agents (for /status)
	agentWorkDirs            map[string]string // agent name -> configured/runtime cwd
	customAliases            map[string]string // custom alias -> agent name (from config)
	factory                  AgentFactoryWithError
	saveDefault              SaveDefaultFunc
	saveDir                  string // directory to save images/files to
	rateLimiter              *userRateLimiter
	rateLimitPerMinute       int
	audit                    auditLogger
	startedAt                time.Time
	agentInvocations         atomic.Int64
	agentErrors              atomic.Int64
	lastDedupCleanup         atomic.Int64
	seenMsgs                 sync.Map // map[int64]time.Time — dedup by message_id
	progressConfig           config.ProgressConfig
	agentProgressConfigs     map[string]config.ProgressConfig
	platformProgressConfigs  map[string]config.ProgressConfig
	platformDefaultAgents    map[string]string
	platformAccessUpdater    func(platform.PlatformName, string, []string)
	platformRegistry         *platform.Registry
	sessions                 *sessionService
	workspaceRegistry        *workspaceRegistry
	seenTextMsgs             sync.Map // map[string]textDedupEntry — MessageID 为 0 时按文本去重与 reservation
	feishuIdentities         *feishuIdentityStore
	feishuIdentityMutationMu sync.Mutex
	feishuAuthCodeThrottle   *auththrottle.Throttle
	taskLocksMu              sync.Mutex
	taskLocks                map[string]*executionLock
	tasks                    taskService
	pendingApprovalsMu       sync.Mutex
	pendingApprovals         map[string]*pendingApproval
	resolvedApprovalCodes    map[string]time.Time
	yoloUsers                sync.Map // userID -> struct{}：开启自动放行(yolo)的用户
	codexLocalSessionDir     string
	codexBrowseMu            sync.Mutex
	codexBrowseWorkspaces    map[string]string
	codexTaskCardFocusMu     sync.Mutex
	codexTaskCardFocus       map[string]string
	feishuWorkspaceChoices   feishuWorkspaceChoiceStore
	feishuNavSnapshots       feishuNavigationSnapshotStore
	feishuAccountConfirms    feishuCodexAccountConfirmStore
	pendingTaskControls      pendingTaskControlStore
	serviceAdminMu           sync.Mutex
	serviceAdminExecutor     ServiceAdminCommandExecutor
	adminTimeout             time.Duration
	runtimeRestartMu         sync.Mutex
	runtimeRestartPrepared   bool
	runtimeRestartUnsafe     bool
	runtimeRestartController agent.CodexRestartController
	codexRestartFactory      func(string) (agent.CodexRestartController, error)
	runtimeRestartLease      *agent.CodexFrontendLease
	runtimeRestartResult     RuntimeRestartResult
	runtimeRestartStateFile  string
	codexCommandTimeout      time.Duration
	codexLockWaitTimeout     time.Duration
	codexControlTimeout      time.Duration
	codexFollowerMu          sync.Mutex
	codexFollower            *codexFollowerService
	// codexFollowerDeliveryMu 线性化主动观察端点的建立、撤销和实际投递。
	// 撤权或 /cx release 返回后，不允许较早取得的 follower 快照重新挂载或继续发送。
	codexFollowerDeliveryMu sync.RWMutex
	terminalOutboxMu        sync.RWMutex
	terminalOutbox          *terminalOutbox
	traceRecorder           observability.Recorder
	traceErrorMu            sync.Mutex
	lastTraceErrorAt        time.Time
	auditErrorMu            sync.Mutex
	lastAuditErrorAt        time.Time
	// antigravityMu 保护 /ag 内存绑定、单调 generation 与待提交正文缓存。
	// 锁顺序固定为 antigravityMu -> h.mu，持有 antigravityMu 时不调用观察器。
	antigravityMu        sync.Mutex
	antigravityClient    AntigravityClient
	antigravityBindings  map[string]*antigravityBinding
	antigravityNextGen   uint64
	antigravityPending   map[string]antigravityPendingNew
	antigravityNav       map[string]antigravityNavigationView
	controlOnce          sync.Once
	controlFacade        *ControlFacade
	mobileCodexRefsMu    sync.Mutex
	mobileCodexRefs      map[string]int
	mobileCodexRefAgents map[string]string
}

// SetPlatformRegistry 绑定运行中的账号级访问控制注册表，供远程授权变更立即生效。
func (h *Handler) SetPlatformRegistry(registry *platform.Registry) {
	h.mu.Lock()
	if registry == nil {
		h.platformAccessUpdater = nil
	} else {
		h.platformAccessUpdater = registry.UpdateAccessForAccount
	}
	h.platformRegistry = registry
	h.mu.Unlock()
}

// SetPlatformAccessUpdater 注入运行时账号权限刷新器。正式服务使用从磁盘最新配置
// 重建访问控制的实现，避免并发 CLI 或热重载用旧快照覆盖撤销结果。
func (h *Handler) SetPlatformAccessUpdater(update func(platform.PlatformName, string, []string)) {
	h.mu.Lock()
	h.platformAccessUpdater = update
	h.mu.Unlock()
}

// SetVersion 注入当前 WeClaw 构建版本，供聊天内置 /status 展示。
func (h *Handler) SetVersion(version string) {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	h.mu.Lock()
	h.version = version
	h.mu.Unlock()
}

// SetTraceRecorder 配置固定字段的诊断 Trace；写入失败不得改变消息业务终态。
func (h *Handler) SetTraceRecorder(recorder observability.Recorder) {
	h.traceRecorder = recorder
}

const (
	pendingCodexPreviewRunes = 120
	pendingApprovalTimeout   = 5 * time.Minute
	// 状态探测是实时通知丢失时的补偿路径；保持短间隔可让另一前端的
	// 审批在飞书卡片上快速收敛，同时避免每个待审批请求持续高频刷新。
	pendingApprovalStateProbeInterval = 2 * time.Second
	feishuSessionMetadataKey          = "feishu_session_key"
)

var ansiEscapePattern = regexp.MustCompile(`\x1B\[[0-?]*[ -/]*[@-~]`)

// HandleMessage processes a single platform-agnostic incoming message.
func (h *Handler) HandleMessage(ctx context.Context, incoming platform.IncomingMessage, reply platform.Replier) {
	if reply == nil {
		log.Printf("[handler] received message from %s without replier", incoming.UserID)
		return
	}
	if !incoming.HasAuthorizedAccess() {
		log.Printf("[handler] rejected message without Registry access grant")
		return
	}
	h.handlePlatformMessage(ctx, incoming, reply)
}

// HandlePlatformMessage 保留给旧测试和外部调用点，内部统一转到 HandleMessage。
func (h *Handler) HandlePlatformMessage(ctx context.Context, incoming platform.IncomingMessage, reply platform.Replier) {
	h.HandleMessage(ctx, incoming, reply)
}

func (h *Handler) handlePlatformMessage(ctx context.Context, msg platform.IncomingMessage, replyWriter platform.Replier) {
	routeUserID := platformMessageRouteUserID(msg)
	trace := newPlatformMessageTrace(msg, routeUserID)
	ctx = observability.ContextWithTrace(ctx, trace)
	h.recordTraceStage(trace, "message.received", "received", traceSummaryForIncoming(msg, platformMessageText(msg)))
	if h.isDuplicatePlatformMessage(msg) {
		h.recordTraceStage(trace, "message.duplicate", "dropped", "duplicate platform message")
		return
	}
	runtime := platformMessageRuntime{
		ctx: ctx,
		msg: msg, reply: replyWriter, routeUserID: routeUserID,
		routeIsGroup: platformMessageIsGroup(msg, routeUserID),
		text:         strings.TrimSpace(platformMessageText(msg)), trace: trace,
	}
	// 默认引用覆盖本消息的同步处理；异步任务在转交前 retain，终态 release。
	defer func() { runtime.releaseImageLease() }()
	if h.handlePlatformRawCommand(runtime) {
		return
	}
	runtime, ready := h.preparePlatformMessage(runtime)
	if !ready {
		return
	}
	defer h.releaseTextMessageReservation(runtime.textDedupReservation)
	h.dispatchPlatformMessage(runtime)
}
