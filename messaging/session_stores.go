package messaging

// sessionService 收拢 Handler 的会话状态仓库归属；各 store 继续自行维护锁和持久化事务。
type sessionService struct {
	agent         *agentSessionStore
	codex         *codexSessionStore
	codexAttempts *codexInputAttemptStore
	claude        *claudeSessionStore
	pi            *piSessionStore
	agy           *agySessionStore
}

func newSessionService() *sessionService {
	return &sessionService{
		agent:         newAgentSessionStore(),
		codex:         newCodexSessionStore(),
		codexAttempts: newCodexInputAttemptStore(),
		claude:        newClaudeSessionStore(),
		pi:            newPiSessionStore(),
		agy:           newAgySessionStore(),
	}
}

func (h *Handler) ensureSessionService() *sessionService {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions == nil {
		h.sessions = newSessionService()
	}
	return h.sessions
}

func (h *Handler) ensureAgentSessions() *agentSessionStore {
	return h.ensureSessionService().agent
}

// SetAgentSessionFile 设置会话级默认 Agent 的持久化文件。
func (h *Handler) SetAgentSessionFile(filePath string) error {
	return h.ensureAgentSessions().SetFilePath(filePath)
}

func (h *Handler) ensureCodexSessions() *codexSessionStore {
	return h.ensureSessionService().codex
}

// SetCodexSessionFile 设置 Codex workspace/thread 列表的持久化文件。
func (h *Handler) SetCodexSessionFile(filePath string) {
	service := h.ensureSessionService()
	service.codex.SetFilePath(filePath)
	service.codexAttempts.SetFilePath(codexInputAttemptFileForSession(filePath))
}

func (h *Handler) ensureCodexInputAttempts() *codexInputAttemptStore {
	return h.ensureSessionService().codexAttempts
}

func (h *Handler) ensureFeishuIdentities() *feishuIdentityStore {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.feishuIdentities == nil {
		h.feishuIdentities = newFeishuIdentityStore()
	}
	return h.feishuIdentities
}

// SetFeishuIdentityFile 设置飞书自动发现身份的持久化文件。
func (h *Handler) SetFeishuIdentityFile(filePath string) {
	h.ensureFeishuIdentities().SetFilePath(filePath)
}

func (h *Handler) ensureClaudeSessions() *claudeSessionStore {
	return h.ensureSessionService().claude
}

// SetClaudeSessionFile 设置 Claude workspace/session 列表的持久化文件。
func (h *Handler) SetClaudeSessionFile(filePath string) error {
	return h.ensureClaudeSessions().SetFilePath(filePath)
}

func (h *Handler) ensurePiSessions() *piSessionStore {
	return h.ensureSessionService().pi
}

// SetPiSessionFile 设置原生 Pi 窗口/会话绑定的持久化文件；只载入内存，不启动子进程。
func (h *Handler) SetPiSessionFile(filePath string) error {
	return h.ensurePiSessions().SetFilePath(filePath)
}

func (h *Handler) ensureAgySessions() *agySessionStore {
	return h.ensureSessionService().agy
}

// SetAgySessionFile 设置 Agy 窗口绑定文件；只载入内存，不启动子进程。
func (h *Handler) SetAgySessionFile(filePath string) error {
	return h.ensureAgySessions().SetFilePath(filePath)
}

func (h *Handler) ensureWorkspaceRegistry() *workspaceRegistry {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.workspaceRegistry == nil {
		h.workspaceRegistry = newWorkspaceRegistry()
	}
	return h.workspaceRegistry
}

// SetWorkspaceRegistryFile 设置独立的工作空间导航覆盖层状态文件。
func (h *Handler) SetWorkspaceRegistryFile(filePath string) error {
	return h.ensureWorkspaceRegistry().SetFilePath(filePath)
}
