package messaging

import (
	"context"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/internal/auththrottle"
)

// NewHandler creates a new message handler.
func NewHandler(factory AgentFactory, saveDefault SaveDefaultFunc) *Handler {
	var wrapped AgentFactoryWithError
	if factory != nil {
		wrapped = func(ctx context.Context, name string) (agent.Agent, error) {
			return factory(ctx, name), nil
		}
	}
	return newHandler(wrapped, saveDefault)
}

// NewHandlerWithErrorFactory creates a handler whose on-demand Agent startup
// keeps the original error for user-visible recovery guidance.
func NewHandlerWithErrorFactory(factory AgentFactoryWithError, saveDefault SaveDefaultFunc) *Handler {
	return newHandler(factory, saveDefault)
}

func newHandler(factory AgentFactoryWithError, saveDefault SaveDefaultFunc) *Handler {
	return &Handler{
		version:                 "dev",
		agents:                  make(map[string]agent.Agent),
		agentStarts:             make(map[string]*agentStartState),
		agentWorkDirs:           make(map[string]string),
		factory:                 factory,
		saveDefault:             saveDefault,
		progressConfig:          config.DefaultProgressConfig(),
		agentProgressConfigs:    make(map[string]config.ProgressConfig),
		platformProgressConfigs: make(map[string]config.ProgressConfig),
		platformDefaultAgents:   make(map[string]string),
		sessions:                newSessionService(),
		workspaceRegistry:       newWorkspaceRegistry(),
		feishuIdentities:        newFeishuIdentityStore(),
		feishuAuthCodeThrottle:  auththrottle.New(),
		taskLocks:               make(map[string]*executionLock),
		pendingApprovals:        make(map[string]*pendingApproval),
		resolvedApprovalCodes:   make(map[string]time.Time),
		codexLocalSessionDir:    defaultCodexLocalSessionDir(),
		codexBrowseWorkspaces:   make(map[string]string),
		codexTaskCardFocus:      make(map[string]string),
		serviceAdminExecutor:    defaultServiceAdminCommandExecutor,
		adminTimeout:            adminCommandTimeout,
		codexCommandTimeout:     defaultCodexSessionCommandTimeout,
		codexLockWaitTimeout:    defaultCodexSessionLockWaitTimeout,
		codexControlTimeout:     defaultCodexThreadControlTimeout,
		startedAt:               time.Now(),
	}
}
