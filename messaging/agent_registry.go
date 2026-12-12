package messaging

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
)

// agentStartState 合并同名 agent 的并发启动请求，避免重复拉起外部进程。
type agentStartState struct {
	done chan struct{}
	ag   agent.Agent
	err  error
}

// SetDefaultAgentName selects the default without starting its runtime.
func (h *Handler) SetDefaultAgentName(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.defaultName = name
}

// SetDefaultAgent 设置已经启动完成的默认 agent。
func (h *Handler) SetDefaultAgent(name string, ag agent.Agent) {
	h.bindCodexThreadArchiveEvents(ag)
	h.bindCodexThreadActivityEvents(ag)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.defaultName = name
	h.agents[name] = ag
	log.Printf("[handler] default agent ready: %s (%s)", name, ag.Info())
}

// RegisterInitialDefaultAgent 注册启动时初始化的默认 agent，但不覆盖用户或
// 软配置热重载已经切换到的其他默认 agent。
func (h *Handler) RegisterInitialDefaultAgent(name string, ag agent.Agent) {
	h.bindCodexThreadArchiveEvents(ag)
	h.bindCodexThreadActivityEvents(ag)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agents[name] = ag
	if h.defaultName != "" && h.defaultName != name {
		log.Printf("[handler] agent ready without replacing current default %q: %s (%s)", h.defaultName, name, ag.Info())
		return
	}
	h.defaultName = name
	log.Printf("[handler] initial default agent ready: %s (%s)", name, ag.Info())
}

// AgentByName 返回已启动的 agent；软配置热重载只切换已存在实例。
func (h *Handler) AgentByName(name string) agent.Agent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.agents[name]
}

// EnsureAgentStarted 启动或复用指定 agent，供后台预热与消息按需启动共享同一条路径。
func (h *Handler) EnsureAgentStarted(ctx context.Context, name string) (agent.Agent, error) {
	return h.getAgent(ctx, name)
}

// StopAgents stops every process-owning Agent currently held by the handler.
// It is used at startup and shutdown boundaries where no platform work may
// continue; stateless HTTP/CLI agents simply do not implement Stop.
func (h *Handler) StopAgents() {
	h.stopAgents(true)
}

// StopAgentsWithHostPolicy stops process-owning Agents while selecting whether
// a coordinated Codex shared Host is stopped. With stopHost=false, Agents that
// expose the host policy only release their local client connection so the
// Host retained by the restart transaction keeps serving other frontends.
func (h *Handler) StopAgentsWithHostPolicy(stopHost bool) {
	h.stopAgents(stopHost)
}

func (h *Handler) stopAgents(stopHost bool) {
	h.mu.Lock()
	h.agentsStopping = true
	names := make([]string, 0, len(h.agents))
	for name := range h.agents {
		names = append(names, name)
	}
	sort.Strings(names)
	agents := make([]agent.Agent, 0, len(names))
	for _, name := range names {
		agents = append(agents, h.agents[name])
	}
	h.mu.Unlock()
	for index := len(agents) - 1; index >= 0; index-- {
		if !stopHost {
			if policy, ok := agents[index].(interface{ StopWithHostPolicy(bool) }); ok {
				policy.StopWithHostPolicy(false)
				continue
			}
		}
		if stopper, ok := agents[index].(interface{ Stop() }); ok {
			stopper.Stop()
		}
	}
}

// getAgent 返回已运行的 agent；未启动时按需创建，且创建过程不持有 Handler 全局锁。
func (h *Handler) getAgent(ctx context.Context, name string) (agent.Agent, error) {
	h.mu.RLock()
	ag, ok := h.agents[name]
	factory := h.factory
	h.mu.RUnlock()
	if ok {
		return ag, nil
	}

	if factory == nil {
		return nil, fmt.Errorf("agent %q not found and no factory configured", name)
	}

	h.mu.Lock()
	if ag, ok := h.agents[name]; ok {
		h.mu.Unlock()
		return ag, nil
	}
	if start, ok := h.agentStarts[name]; ok {
		h.mu.Unlock()
		return waitAgentStart(ctx, name, start)
	}
	start := &agentStartState{done: make(chan struct{})}
	h.agentStarts[name] = start
	h.mu.Unlock()

	log.Printf("[handler] starting agent %q on demand...", name)
	ag, start.err = factory(ctx, name)
	if start.err == nil && ag != nil {
		h.bindCodexThreadArchiveEvents(ag)
		h.bindCodexThreadActivityEvents(ag)
	}

	h.mu.Lock()
	stopping := h.agentsStopping
	stopCreated := false
	stored := false
	existingAgent := false
	if existing, ok := h.agents[name]; ok {
		existingAgent = true
		ag = existing
		if stopping {
			start.err = fmt.Errorf("handler is stopping")
		} else {
			start.err = nil
		}
	} else if start.err == nil && ag != nil && !stopping {
		h.agents[name] = ag
		stored = true
	} else if start.err == nil && ag != nil && stopping {
		start.err = fmt.Errorf("handler is stopping")
		stopCreated = true
	}
	if ag != nil && start.err != nil && !stored && !existingAgent {
		stopCreated = true
	}
	if start.err == nil && ag == nil {
		start.err = fmt.Errorf("agent %q not available", name)
	} else if start.err == nil {
		start.ag = ag
	}
	delete(h.agentStarts, name)
	close(start.done)
	h.mu.Unlock()
	if stopCreated && ag != nil {
		if stopper, ok := ag.(interface{ Stop() }); ok {
			stopper.Stop()
		}
	}

	if start.err != nil {
		return nil, start.err
	}
	log.Printf("[handler] agent started on demand: %s (%s)", name, ag.Info())
	return ag, nil
}

// waitAgentStart 等待同名 agent 的首个启动请求完成。
func waitAgentStart(ctx context.Context, name string, start *agentStartState) (agent.Agent, error) {
	select {
	case <-start.done:
		if start.err != nil {
			return nil, start.err
		}
		if start.ag == nil {
			return nil, fmt.Errorf("agent %q not available", name)
		}
		return start.ag, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("agent %q start wait canceled: %w", name, ctx.Err())
	}
}

// isKnownAgent checks if a name corresponds to a configured agent.
func (h *Handler) isKnownAgent(name string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if _, ok := h.agents[name]; ok {
		return true
	}
	for _, meta := range h.agentMetas {
		if meta.Name == name {
			return true
		}
	}
	return false
}

// agentAliases maps short aliases to agent config names.
var agentAliases = map[string]string{
	"cc": "claude",
	"cx": "codex",
	"oc": "openclaw",
	"cs": "cursor",
	"km": "kimi",
	"gm": "gemini",
	"pi": "pi",
	"cp": "copilot",
	"dr": "droid",
	"if": "iflow",
	"kr": "kiro",
	"qw": "qwen",
}

// resolveAlias returns the full agent name for an alias, or the original name if no alias matches.
// Checks custom aliases (from config) first, then built-in aliases.
func (h *Handler) resolveAlias(name string) string {
	h.mu.RLock()
	custom := h.customAliases
	h.mu.RUnlock()
	if custom != nil {
		if full, ok := custom[name]; ok {
			return full
		}
	}
	if full, ok := agentAliases[name]; ok {
		return full
	}
	return name
}

// parseCommand checks if text starts with "/" or "@" followed by agent name(s).
// Supports multiple agents: "@cc @cx hello" returns (["claude","codex"], "hello").
// Returns (agentNames, actualMessage). Aliases are resolved automatically.
// If no command prefix, returns (nil, originalText).
func (h *Handler) parseCommand(text string) ([]string, string) {
	if !strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "@") {
		return nil, text
	}

	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil, text
	}

	var names []string
	messageStart := len(text)
	for _, field := range fields {
		if !strings.HasPrefix(field, "/") && !strings.HasPrefix(field, "@") {
			messageStart = strings.Index(text, field)
			break
		}

		token, ok := h.parseAgentToken(field)
		if !ok {
			return nil, text
		}
		names = append(names, token)
		messageStart = len(text)
	}

	rest := strings.TrimSpace(text[messageStart:])
	seen := make(map[string]bool)
	unique := names[:0]
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}

	return unique, rest
}

// parseAgentToken 只接受独立的 /agent 或 @agent token，避免把绝对路径拆成多个 Agent。
func (h *Handler) parseAgentToken(field string) (string, bool) {
	if len(field) <= 1 {
		return "", false
	}
	token := field[1:]
	if strings.ContainsAny(token, "/@") {
		return "", false
	}
	return h.resolveAlias(token), true
}

// runningAgent 只返回已启动的 Agent，供撤权和排空路径避免懒启动新子进程。
func (h *Handler) runningAgent(name string) agent.Agent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.agents[strings.TrimSpace(name)]
}
