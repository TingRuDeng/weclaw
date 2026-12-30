package config

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxFeishuMessageAgeSeconds = int64(time.Duration(1<<63-1) / time.Second)

// Config holds the application configuration.
type Config struct {
	DefaultAgent         string                    `json:"default_agent"`
	APIAddr              string                    `json:"api_addr,omitempty"`
	APIToken             string                    `json:"api_token,omitempty"`
	APIAllowInsecureHTTP bool                      `json:"api_allow_insecure_http,omitempty"`
	Mobile               MobileConfig              `json:"mobile,omitempty"`
	UpdateSource         string                    `json:"update_source,omitempty"`
	SaveDir              string                    `json:"save_dir,omitempty"`
	LegacyAdminUsers     []string                  `json:"admin_users,omitempty"`           // 仅兼容保留旧配置；运行时忽略且不会自动迁移
	RateLimitPerMinute   int                       `json:"rate_limit_per_minute,omitempty"` // 每用户每分钟最多触发 agent 次数；0=不限流
	AuditLog             *bool                     `json:"audit_log,omitempty"`             // 是否记录审计日志；缺省=开启
	AuditLogPath         string                    `json:"audit_log_path,omitempty"`        // 审计日志路径；空=~/.weclaw/audit.log
	Progress             ProgressConfig            `json:"progress,omitempty"`
	Agents               map[string]AgentConfig    `json:"agents"`
	Platforms            map[string]PlatformConfig `json:"platforms,omitempty"`
}

// MobileConfig 保存手机控制面的独立监听、公网来源与 AI Runs 桥接配置。
type MobileConfig struct {
	Enabled            bool               `json:"enabled,omitempty"`
	Addr               string             `json:"addr,omitempty"`
	ExtraAddrs         []string           `json:"extra_addrs,omitempty"`
	PublicOrigin       string             `json:"public_origin,omitempty"`
	ExtraOrigins       []string           `json:"extra_origins,omitempty"`
	AllowInsecureHTTP  bool               `json:"allow_insecure_http,omitempty"`
	AutoBindPrivateIPs bool               `json:"auto_bind_private_ips,omitempty"`
	AIRuns             MobileAIRunsConfig `json:"ai_runs,omitempty"`
}

// MobileAIRunsConfig 控制只读 AI Runs 监控台桥接是否启用及是否允许按需拉起。
type MobileAIRunsConfig struct {
	Enabled   bool `json:"enabled,omitempty"`
	AutoStart bool `json:"auto_start,omitempty"`
}

// PlatformConfig 保存单个平台的启用状态、访问控制和展示覆盖配置。
type PlatformConfig struct {
	Enabled               *bool             `json:"enabled,omitempty"`
	AllowedUsers          []string          `json:"allowed_users,omitempty"`
	DefaultAgent          string            `json:"default_agent,omitempty"`
	Progress              *ProgressConfig   `json:"progress,omitempty"`
	MessageAggregationMs  *int              `json:"message_aggregation_ms,omitempty"`
	RequireMentionInGroup *bool             `json:"require_mention_in_group,omitempty"`
	Bots                  []FeishuBotConfig `json:"bots,omitempty"`
}

// FeishuBotConfig 描述单个飞书机器人入口，secret 只允许保存在凭证文件中。
type FeishuBotConfig struct {
	Name                  string          `json:"name"`
	DisplayName           string          `json:"display_name,omitempty"`
	Aliases               []string        `json:"aliases,omitempty"`
	AppID                 string          `json:"app_id"`
	AllowedUsers          []string        `json:"allowed_users,omitempty"`
	DefaultAgent          string          `json:"default_agent,omitempty"`
	Progress              *ProgressConfig `json:"progress,omitempty"`
	RequireMentionInGroup *bool           `json:"require_mention_in_group,omitempty"`
	MaxMessageAgeSeconds  *int64          `json:"max_message_age_seconds,omitempty"`
}

// EffectiveRequireMentionInGroup 返回飞书群聊 @ 触发规则，默认要求 @bot。
func (c PlatformConfig) EffectiveRequireMentionInGroup() bool {
	return boolValueDefault(c.RequireMentionInGroup, true)
}

// EffectiveRequireMentionInGroup 返回单个飞书机器人群聊 @ 触发规则，默认要求 @bot。
func (c FeishuBotConfig) EffectiveRequireMentionInGroup() bool {
	return boolValueDefault(c.RequireMentionInGroup, true)
}

// AgentConfig holds configuration for a single agent.
type AgentConfig struct {
	Type               string            `json:"type"`                             // "acp", "cli", "http", or "pi_rpc"
	Command            string            `json:"command,omitempty"`                // binary path (cli/acp type)
	LocalCommand       string            `json:"local_command,omitempty"`          // Claude 账号额度查询回退使用的原生命令
	Args               []string          `json:"args,omitempty"`                   // extra args for command (e.g. ["acp"] for cursor)
	Aliases            []string          `json:"aliases,omitempty"`                // custom trigger commands (e.g. ["gpt", "4o"])
	Cwd                string            `json:"cwd,omitempty"`                    // working directory (workspace)
	Env                map[string]string `json:"env,omitempty"`                    // extra environment variables (cli/acp type)
	Model              string            `json:"model,omitempty"`                  // model name
	Effort             string            `json:"effort,omitempty"`                 // Codex / Claude reasoning effort
	ThinkingLevel      string            `json:"thinking_level,omitempty"`         // Pi 原生思考深度：off / minimal / low / medium / high / xhigh / max
	PermissionLevel    string            `json:"permission_level,omitempty"`       // Codex 权限档位：default / auto_review / full_access
	ApprovalPolicy     string            `json:"approval_policy,omitempty"`        // Codex approvalPolicy 高级覆盖
	ApprovalReviewer   string            `json:"approval_reviewer,omitempty"`      // Codex approvalsReviewer 高级覆盖：user / auto_review
	SandboxMode        string            `json:"sandbox_mode,omitempty"`           // Codex sandbox：read-only / workspace-write / danger-full-access
	SystemPrompt       string            `json:"system_prompt,omitempty"`          // system prompt
	Endpoint           string            `json:"endpoint,omitempty"`               // API endpoint (http type)
	APIKey             string            `json:"api_key,omitempty"`                // HTTP Agent 密钥；只能写入配置文件和 Authorization header，禁止日志/审计明文输出
	Headers            map[string]string `json:"headers,omitempty"`                // extra HTTP headers (http type)
	MaxHistory         int               `json:"max_history,omitempty"`            // max history (http type)
	TimeoutSeconds     int               `json:"timeout_seconds,omitempty"`        // HTTP Agent 请求超时秒数；0=默认 180 秒
	Progress           *ProgressConfig   `json:"progress,omitempty"`               // 微信进度反馈配置
	AppServerSocket    string            `json:"app_server_socket,omitempty"`      // Codex 单一 app-server 的共享 Unix socket
	CodexHostMode      string            `json:"codex_host_mode,omitempty"`        // Codex Host：auto / native / daemon / managed / shared
	CodexMultiFrontend *bool             `json:"codex_multi_frontend,omitempty"`   // Codex App、受控 CLI 与消息平台是否强制共享同一官方服务
	CodexAutoUpdate    string            `json:"codex_auto_update,omitempty"`      // Codex CLI 自动更新：off / incompatible
	CodexAppDaemon     *bool             `json:"codex_app_reuse_daemon,omitempty"` // macOS Codex App 是否复用官方 daemon；nil 表示不管理
	RunAsUser          string            `json:"run_as_user,omitempty"`            // 以独立 Unix 用户运行 agent，做文件系统隔离
	RunAsEnv           []string          `json:"run_as_env,omitempty"`             // run_as_user 时需透传的环境变量名白名单
}

// piThinkingLevels 是本机 Pi 接受的思考深度集合。
var piThinkingLevels = map[string]struct{}{
	"off": {}, "minimal": {}, "low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {},
}

// ValidateThinkingLevel 校验 Pi 思考深度；空值表示沿用 Pi 或历史会话设置。
func (c AgentConfig) ValidateThinkingLevel() error {
	level := strings.TrimSpace(c.ThinkingLevel)
	if level == "" {
		return nil
	}
	if _, ok := piThinkingLevels[level]; !ok {
		return fmt.Errorf("thinking_level must be off, minimal, low, medium, high, xhigh, or max; got %q", c.ThinkingLevel)
	}
	return nil
}

// ValidatePiRPCAgentConfig 拒绝无法启动的原生 Pi 配置，并校验其思考深度。
func (c AgentConfig) ValidatePiRPCAgentConfig() error {
	if strings.ToLower(strings.TrimSpace(c.Type)) != "pi_rpc" {
		return nil
	}
	if strings.TrimSpace(c.Command) == "" {
		return fmt.Errorf("pi_rpc type requires command")
	}
	return c.ValidateThinkingLevel()
}

// EffectiveApprovalPolicy 返回 Codex ACP 会话使用的审批策略；未配置档位时使用 default。
func (c AgentConfig) EffectiveApprovalPolicy() string {
	if policy := strings.TrimSpace(c.ApprovalPolicy); policy != "" {
		return policy
	}
	switch normalizePermissionLevel(c.PermissionLevel) {
	case "", "default", "auto_review":
		return "on-request"
	case "full_access":
		return "never"
	default:
		return ""
	}
}

// EffectiveSandboxMode 返回 Codex ACP 会话使用的沙箱模式；未配置档位时使用 default。
func (c AgentConfig) EffectiveSandboxMode() string {
	if mode := strings.TrimSpace(c.SandboxMode); mode != "" {
		return mode
	}
	switch normalizePermissionLevel(c.PermissionLevel) {
	case "", "default", "auto_review":
		return "workspace-write"
	case "full_access":
		return "danger-full-access"
	default:
		return ""
	}
}

// EffectiveApprovalReviewer 返回 Codex app-server 的审批 reviewer；未配置档位时使用 default。
func (c AgentConfig) EffectiveApprovalReviewer() string {
	if reviewer := strings.TrimSpace(c.ApprovalReviewer); reviewer != "" {
		return reviewer
	}
	switch normalizePermissionLevel(c.PermissionLevel) {
	case "", "default":
		return "user"
	case "auto_review":
		return "auto_review"
	default:
		return ""
	}
}

// ValidateCodexPermissionConfig 在启动前拒绝旧权限档位，避免静默落到错误审批体验。
func (c AgentConfig) ValidateCodexPermissionConfig() error {
	level := normalizePermissionLevel(c.PermissionLevel)
	switch level {
	case "", "default", "auto_review", "full_access":
	default:
		return fmt.Errorf("invalid permission_level %q: use default, auto_review, or full_access", c.PermissionLevel)
	}
	reviewer := strings.TrimSpace(c.ApprovalReviewer)
	switch reviewer {
	case "", "user", "auto_review":
		return nil
	default:
		return fmt.Errorf("invalid approval_reviewer %q: use user or auto_review", c.ApprovalReviewer)
	}
}

// EffectiveCodexAutoUpdate 返回 Codex CLI 自动更新策略。未显式迁移的自定义
// Agent 保持关闭；NormalizeCodexRemoteFirst 会为原生 shared app-server 写入推荐值。
func (c AgentConfig) EffectiveCodexAutoUpdate() string {
	return normalizeCodexAutoUpdate(c.CodexAutoUpdate)
}

// ValidateCodexAutoUpdateConfig 拒绝未知策略，避免把拼写错误静默当成关闭。
func (c AgentConfig) ValidateCodexAutoUpdateConfig() error {
	switch policy := c.EffectiveCodexAutoUpdate(); policy {
	case "", "off", "incompatible":
		return nil
	default:
		return fmt.Errorf("invalid codex_auto_update %q: use off or incompatible", c.CodexAutoUpdate)
	}
}

// EffectiveCodexHostMode 返回 Codex 接入策略；标准 auto 使用原生客户端。
func (c AgentConfig) EffectiveCodexHostMode() string {
	mode := normalizeCodexHostMode(c.CodexHostMode)
	if mode == "" {
		return "auto"
	}
	return mode
}

// EffectiveCodexMultiFrontend retains the explicit legacy sharing gate;
// native clients preserve the raw flag without enforcing a global topology.
func (c AgentConfig) EffectiveCodexMultiFrontend() bool {
	if c.UsesNativeCodexClient() {
		return false
	}
	return boolValueDefault(c.CodexMultiFrontend, false)
}

// UsesNativeCodexClient identifies the default protocol client without App
// startup or global Host ownership. Legacy hints remain round-trip compatible.
func (c AgentConfig) UsesNativeCodexClient() bool {
	mode := c.EffectiveCodexHostMode()
	return c.Type == "acp" && isNativeCodexAppServerConfig(c) &&
		(mode == "auto" || mode == "native") &&
		strings.TrimSpace(c.AppServerSocket) == "" && strings.TrimSpace(c.RunAsUser) == ""
}

// ValidateCodexMultiFrontendConfig 拒绝会让共享意图降级或分裂 Host 的组合。
func (c AgentConfig) ValidateCodexMultiFrontendConfig() error {
	if !c.EffectiveCodexMultiFrontend() {
		return nil
	}
	if strings.ToLower(strings.TrimSpace(c.Type)) != "acp" || !isNativeCodexAppServerConfig(c) {
		return fmt.Errorf("codex_multi_frontend requires native Codex ACP app-server")
	}
	switch mode := normalizeCodexHostMode(c.CodexHostMode); mode {
	case "", "auto", "daemon", "shared":
	case "managed":
		return fmt.Errorf("codex_multi_frontend cannot be combined with codex_host_mode managed")
	default:
		return fmt.Errorf("codex_multi_frontend requires codex_host_mode auto, daemon, or shared")
	}
	if strings.TrimSpace(c.AppServerSocket) != "" {
		return fmt.Errorf("codex_multi_frontend cannot be combined with app_server_socket")
	}
	if strings.TrimSpace(c.RunAsUser) != "" {
		return fmt.Errorf("codex_multi_frontend cannot be combined with run_as_user")
	}
	if c.CodexAppDaemon != nil && !*c.CodexAppDaemon {
		return fmt.Errorf("codex_multi_frontend cannot be combined with codex_app_reuse_daemon false")
	}
	return nil
}

// ValidateCodexHostModeConfig 拒绝 daemon 与自定义 socket/run_as_user 混用；
// 官方 daemon 的 socket 与 Unix 用户命名空间由 CODEX_HOME 决定。
func (c AgentConfig) ValidateCodexHostModeConfig() error {
	switch mode := c.EffectiveCodexHostMode(); mode {
	case "auto", "managed":
		return nil
	case "native", "daemon", "shared":
		if mode == "shared" && c.CodexAppDaemon != nil && !*c.CodexAppDaemon {
			return fmt.Errorf("codex_host_mode shared cannot disable codex_app_reuse_daemon")
		}
		if strings.TrimSpace(c.AppServerSocket) != "" {
			return fmt.Errorf("codex_host_mode %s cannot be combined with app_server_socket", mode)
		}
		if strings.TrimSpace(c.RunAsUser) != "" {
			return fmt.Errorf("codex_host_mode %s cannot be combined with run_as_user", mode)
		}
		return nil
	default:
		return fmt.Errorf("invalid codex_host_mode %q: use auto, native, daemon, managed, or shared", c.CodexHostMode)
	}
}

// EffectiveCodexAppDaemon enables App startup management only in legacy modes.
func (c AgentConfig) EffectiveCodexAppDaemon() bool {
	if c.UsesNativeCodexClient() {
		return false
	}
	return c.EffectiveCodexMultiFrontend() || boolValueDefault(c.CodexAppDaemon, false)
}

// ValidateCodexAppDaemonConfig 拒绝无法共享官方 control socket 的组合。
// false 只表示撤销 WeClaw 管理的 App 启动环境，因此不限制其它 Host 模式。
func (c AgentConfig) ValidateCodexAppDaemonConfig() error {
	if !c.EffectiveCodexAppDaemon() {
		return nil
	}
	if !isNativeCodexAppServerConfig(c) {
		return fmt.Errorf("codex_app_reuse_daemon requires native codex app-server")
	}
	if mode := c.EffectiveCodexHostMode(); mode != "auto" && mode != "daemon" && mode != "shared" {
		return fmt.Errorf("codex_app_reuse_daemon requires codex_host_mode auto, daemon, or shared")
	}
	if strings.TrimSpace(c.AppServerSocket) != "" {
		return fmt.Errorf("codex_app_reuse_daemon cannot be combined with app_server_socket")
	}
	if strings.TrimSpace(c.RunAsUser) != "" {
		return fmt.Errorf("codex_app_reuse_daemon cannot be combined with run_as_user")
	}
	return nil
}

func normalizeCodexHostMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	return strings.ReplaceAll(mode, "-", "_")
}

func normalizeCodexAutoUpdate(policy string) string {
	policy = strings.ToLower(strings.TrimSpace(policy))
	return strings.ReplaceAll(policy, "-", "_")
}

func normalizePermissionLevel(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	return strings.ReplaceAll(level, "-", "_")
}

// BuildAliasMap builds a map from custom alias to agent name from all agent configs.
// It logs warnings for conflicts: duplicate aliases and aliases shadowing agent keys.
func BuildAliasMap(agents map[string]AgentConfig) map[string]string {
	// Built-in commands that cannot be overridden
	reserved := map[string]bool{
		"info": true, "help": true, "new": true, "clear": true, "cwd": true,
	}

	m := make(map[string]string)
	for name, cfg := range agents {
		for _, alias := range cfg.Aliases {
			if reserved[alias] {
				log.Printf("[config] WARNING: alias %q for agent %q conflicts with built-in command, ignored", alias, name)
				continue
			}
			if existing, ok := m[alias]; ok {
				log.Printf("[config] WARNING: alias %q is defined by both %q and %q, using %q", alias, existing, name, name)
			}
			m[alias] = name
		}
	}

	// Warn if a custom alias shadows an agent key
	for alias, target := range m {
		if _, isAgent := agents[alias]; isAgent && alias != target {
			log.Printf("[config] WARNING: alias %q (-> %q) shadows agent key %q", alias, target, alias)
		}
	}

	return m
}

// DefaultConfig returns an empty configuration.
func DefaultConfig() *Config {
	return &Config{
		UpdateSource: "auto",
		Progress:     DefaultProgressConfig(),
		Agents:       make(map[string]AgentConfig),
		Platforms:    make(map[string]PlatformConfig),
	}
}

// boolValueDefault 读取可选布尔值，缺省时返回业务安全默认值。
func boolValueDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

// Validate 检查配置中会影响运行时安全边界的字段。
func (c *Config) Validate() error {
	if c == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(c.UpdateSource)) {
	case "", "auto", "github", "gitee":
	default:
		return fmt.Errorf("update_source must be auto, github, or gitee; got %q", c.UpdateSource)
	}
	if err := validateProgressConfig("progress", &c.Progress); err != nil {
		return err
	}
	for name, agentCfg := range c.Agents {
		if err := validateProgressConfig(fmt.Sprintf("agent %q progress", name), agentCfg.Progress); err != nil {
			return err
		}
		if agentCfg.MaxHistory < 0 {
			return fmt.Errorf("agent %q: max_history must be >= 0", name)
		}
		if agentCfg.TimeoutSeconds < 0 {
			return fmt.Errorf("agent %q: timeout_seconds must be >= 0", name)
		}
		if err := agentCfg.ValidatePiRPCAgentConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		if err := agentCfg.ValidateCodexPermissionConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		if err := agentCfg.ValidateCodexAutoUpdateConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		if err := agentCfg.ValidateCodexMultiFrontendConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		if err := agentCfg.ValidateCodexHostModeConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		if err := agentCfg.ValidateCodexAppDaemonConfig(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
	}
	for name, platformCfg := range c.Platforms {
		if err := validateProgressConfig(fmt.Sprintf("platform %q progress", name), platformCfg.Progress); err != nil {
			return err
		}
		for _, bot := range platformCfg.Bots {
			if err := validateProgressConfig(fmt.Sprintf("platform %q bot %q progress", name, bot.Name), bot.Progress); err != nil {
				return err
			}
		}
	}
	if err := validateFeishuPlatformConfig(c.Platforms["feishu"]); err != nil {
		return err
	}
	if c.Mobile.Enabled {
		normalized, _, err := c.Mobile.normalize()
		if err != nil {
			return err
		}
		c.Mobile = normalized
		if c.Mobile.AIRuns.AutoStart && !c.Mobile.AIRuns.Enabled {
			return fmt.Errorf("mobile.ai_runs.auto_start requires mobile.ai_runs.enabled=true")
		}
	}
	return nil
}

// normalize 返回传入规范化后的移动端配置副本。
func (m MobileConfig) normalize() (MobileConfig, *url.URL, error) {
	if m.AutoBindPrivateIPs && !m.AllowInsecureHTTP {
		return MobileConfig{}, nil, fmt.Errorf("mobile.auto_bind_private_ips requires allow_insecure_http=true")
	}
	addr, err := normalizeMobileAddr(m.Addr, "127.0.0.1:18012", m.AllowInsecureHTTP)
	if err != nil {
		return MobileConfig{}, nil, fmt.Errorf("mobile.addr %w", err)
	}
	m.Addr = addr
	seenAddrs := map[string]struct{}{addr: {}}
	extraAddrs := make([]string, 0, len(m.ExtraAddrs))
	for index, raw := range m.ExtraAddrs {
		extraAddr, err := normalizeMobileAddr(raw, "", m.AllowInsecureHTTP)
		if err != nil {
			return MobileConfig{}, nil, fmt.Errorf("mobile.extra_addrs[%d] %w", index, err)
		}
		if _, exists := seenAddrs[extraAddr]; exists {
			continue
		}
		seenAddrs[extraAddr] = struct{}{}
		extraAddrs = append(extraAddrs, extraAddr)
	}
	if len(extraAddrs) == 0 {
		m.ExtraAddrs = nil
	} else {
		m.ExtraAddrs = extraAddrs
	}

	publicOrigin, origin, err := normalizeMobileOrigin(m.PublicOrigin, m.AllowInsecureHTTP)
	if err != nil {
		return MobileConfig{}, nil, fmt.Errorf("mobile.public_origin %w", err)
	}
	if publicOrigin == "" {
		return MobileConfig{}, nil, fmt.Errorf("mobile.public_origin is required when mobile is enabled")
	}
	if m.AutoBindPrivateIPs && !strings.EqualFold(origin.Scheme, "http") {
		return MobileConfig{}, nil, fmt.Errorf("mobile.auto_bind_private_ips requires an http public_origin")
	}
	m.PublicOrigin = publicOrigin
	seenOrigins := map[string]struct{}{strings.ToLower(publicOrigin): {}}
	extraOrigins := make([]string, 0, len(m.ExtraOrigins))
	for index, raw := range m.ExtraOrigins {
		extraOrigin, parsed, err := normalizeMobileOrigin(raw, m.AllowInsecureHTTP)
		if err != nil {
			return MobileConfig{}, nil, fmt.Errorf("mobile.extra_origins[%d] %w", index, err)
		}
		if extraOrigin == "" {
			return MobileConfig{}, nil, fmt.Errorf("mobile.extra_origins[%d] must not be empty", index)
		}
		if !strings.EqualFold(parsed.Scheme, origin.Scheme) {
			return MobileConfig{}, nil, fmt.Errorf("mobile.extra_origins[%d] scheme must match mobile.public_origin", index)
		}
		key := strings.ToLower(extraOrigin)
		if _, exists := seenOrigins[key]; exists {
			continue
		}
		seenOrigins[key] = struct{}{}
		extraOrigins = append(extraOrigins, extraOrigin)
	}
	if len(extraOrigins) == 0 {
		m.ExtraOrigins = nil
	} else {
		m.ExtraOrigins = extraOrigins
	}
	return m, origin, nil
}

// normalizeMobileAddr 校验单个监听地址并按 IP 字符串规范化。
func normalizeMobileAddr(raw, defaultAddr string, allowInsecureHTTP bool) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		value = defaultAddr
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil || strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("must be host:port; got %q", value)
	}
	portNumber, portErr := strconv.Atoi(port)
	if portErr != nil || portNumber < 0 || portNumber > 65535 {
		return "", fmt.Errorf("has an invalid port")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("must not use a wildcard host")
	}
	if ip, parseErr := netip.ParseAddr(strings.Trim(host, "[]")); parseErr == nil {
		if ip.IsUnspecified() {
			return "", fmt.Errorf("must not use a wildcard host")
		}
		host = ip.String()
	}
	if !isMobileLoopbackHost(host) && !allowInsecureHTTP {
		return "", fmt.Errorf("non-loopback addr requires allow_insecure_http=true")
	}
	return net.JoinHostPort(host, strconv.Itoa(portNumber)), nil
}

// normalizeMobileOrigin 校验单个 http(s) Origin；空值返回空字符串供调用方决定是否必填。
func normalizeMobileOrigin(raw string, allowInsecureHTTP bool) (string, *url.URL, error) {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if value == "" {
		return "", nil, nil
	}
	origin, err := url.Parse(value)
	if err != nil || origin.Opaque != "" || origin.User != nil || origin.Host == "" ||
		origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" ||
		(origin.Scheme != "http" && origin.Scheme != "https") {
		return "", nil, fmt.Errorf("must be an http(s) origin without path, query, fragment, or userinfo")
	}
	if strings.Contains(value, "?") || strings.Contains(value, "#") {
		return "", nil, fmt.Errorf("must not contain query or fragment")
	}
	if origin.Scheme == "http" && !allowInsecureHTTP {
		return "", nil, fmt.Errorf("requires allow_insecure_http=true")
	}
	defaultPort := ""
	switch origin.Scheme {
	case "https":
		defaultPort = "443"
	case "http":
		defaultPort = "80"
	}
	if defaultPort != "" && origin.Port() == defaultPort {
		origin.Host = strings.TrimSuffix(origin.Host, ":"+defaultPort)
	}
	canonical := origin.Scheme + "://" + origin.Host
	return canonical, origin, nil
}

// AllAddrs 返回主监听地址与全部附加地址，主地址始终在首位。
func (m MobileConfig) AllAddrs() []string {
	primary := strings.TrimSpace(m.Addr)
	if primary == "" {
		primary = "127.0.0.1:18012"
	}
	addrs := []string{primary}
	for _, raw := range m.ExtraAddrs {
		if addr := strings.TrimSpace(raw); addr != "" {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// AllOrigins 返回主公网 Origin 与全部附加 Origin，主 Origin 始终在首位。
func (m MobileConfig) AllOrigins() []string {
	primary := strings.TrimRight(strings.TrimSpace(m.PublicOrigin), "/")
	origins := make([]string, 0, 1+len(m.ExtraOrigins))
	if primary != "" {
		origins = append(origins, primary)
	}
	for _, raw := range m.ExtraOrigins {
		if origin := strings.TrimRight(strings.TrimSpace(raw), "/"); origin != "" {
			origins = append(origins, origin)
		}
	}
	return origins
}

// Normalize 返回补全默认监听地址并规范化 Origin 的移动端配置。
func (m MobileConfig) Normalize() (MobileConfig, *url.URL, error) {
	return m.normalize()
}

// EffectiveMobileAddr 返回移动端服务实际监听地址，未配置时使用回环默认端口。
func (c Config) EffectiveMobileAddr() string {
	addr := strings.TrimSpace(c.Mobile.Addr)
	if addr == "" {
		return "127.0.0.1:18012"
	}
	return addr
}

func isMobileLoopbackHost(host string) bool {
	if strings.EqualFold(strings.Trim(host, "[]"), "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && ip.IsLoopback()
}

func validateProgressConfig(scope string, cfg *ProgressConfig) error {
	if cfg != nil && cfg.StreamTimelineLimit != nil && *cfg.StreamTimelineLimit < 0 {
		return fmt.Errorf("%s: stream_timeline_limit must be >= 0", scope)
	}
	return nil
}

func validateFeishuPlatformConfig(platformCfg PlatformConfig) error {
	if hasLegacyFeishuConfig(platformCfg) {
		return fmt.Errorf("platforms.feishu legacy single-bot fields are not supported; use platforms.feishu.bots")
	}
	if platformCfg.Enabled != nil && *platformCfg.Enabled && len(platformCfg.Bots) == 0 {
		return fmt.Errorf("platforms.feishu.bots is required when feishu is enabled")
	}
	seenNames := make(map[string]struct{}, len(platformCfg.Bots))
	seenAppIDs := make(map[string]struct{}, len(platformCfg.Bots))
	for _, bot := range platformCfg.Bots {
		name := strings.TrimSpace(bot.Name)
		appID := strings.TrimSpace(bot.AppID)
		if name == "" {
			return fmt.Errorf("platforms.feishu.bots contains empty bot name")
		}
		if appID == "" {
			return fmt.Errorf("platforms.feishu.bots[%q] app_id is required", name)
		}
		if bot.MaxMessageAgeSeconds != nil && *bot.MaxMessageAgeSeconds < 0 {
			return fmt.Errorf("platforms.feishu.bots[%q] max_message_age_seconds must be >= 0", name)
		}
		if bot.MaxMessageAgeSeconds != nil && *bot.MaxMessageAgeSeconds > maxFeishuMessageAgeSeconds {
			return fmt.Errorf("platforms.feishu.bots[%q] max_message_age_seconds must be <= %d", name, maxFeishuMessageAgeSeconds)
		}
		if _, ok := seenNames[name]; ok {
			return fmt.Errorf("duplicate feishu bot name %q", name)
		}
		if _, ok := seenAppIDs[appID]; ok {
			return fmt.Errorf("duplicate feishu bot app_id %q", appID)
		}
		seenNames[name] = struct{}{}
		seenAppIDs[appID] = struct{}{}
	}
	if err := validateFeishuBotReferences(platformCfg.Bots); err != nil {
		return err
	}
	return nil
}

func hasLegacyFeishuConfig(platformCfg PlatformConfig) bool {
	return len(platformCfg.AllowedUsers) > 0 ||
		strings.TrimSpace(platformCfg.DefaultAgent) != "" ||
		platformCfg.Progress != nil ||
		platformCfg.RequireMentionInGroup != nil
}
