package agent

import (
	"encoding/json"
	"log"
)

func (a *ACPAgent) handleSessionUpdate(params json.RawMessage) {
	a.handleSessionUpdateAt(params, a.wireSequence.Add(1))
}

func (a *ACPAgent) handleSessionUpdateAt(params json.RawMessage, sequence uint64) {
	var p sessionUpdateParams
	if err := json.Unmarshal(params, &p); err != nil {
		log.Printf("[acp] failed to parse session/update: %v", err)
		return
	}
	p.Update.Sequence = sequence
	claudeACP := a.isClaudeACP()
	agyACP := a.IsAgyACP()
	if p.Update.SessionUpdate == "config_option_update" && claudeACP {
		if err := a.cacheClaudeSessionConfigAt(p.SessionID, p.Update.ConfigOptions, sequence); err != nil {
			log.Printf("[acp] ignored invalid config_option_update (session=%s): %v", p.SessionID, err)
		}
	}
	if p.Update.SessionUpdate == "config_option_update" && agyACP {
		if err := a.cacheAgySessionConfigAt(p.SessionID, p.Update.ConfigOptions, sequence); err != nil {
			log.Printf("[acp] ignored invalid Agy config_option_update (session=%s): %v", p.SessionID, err)
		}
	}
	if claudeACP {
		if err := a.cacheClaudeSessionMetadataUpdate(p.SessionID, p.Update); err != nil {
			log.Printf("[acp] cached invalid Claude session metadata update (session=%s): %v", p.SessionID, err)
		}
	}

	a.notifyMu.Lock()
	observer, replaying := a.loadReplayObservers[p.SessionID]
	a.notifyMu.Unlock()
	if replaying {
		if observer != nil && observer.fn != nil {
			observer.fn(&p.Update)
		}
		return
	}

	// Only log non-streaming events (skip chunks to reduce noise)
	switch p.Update.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		// skip — too noisy
	default:
		log.Printf("[acp] session/update (session=%s, type=%s)", p.SessionID, p.Update.SessionUpdate)
	}

	a.notifyMu.Lock()
	ch, ok := a.notifyCh[p.SessionID]
	a.notifyMu.Unlock()

	if ok {
		select {
		case ch <- &p.Update:
		default:
			log.Printf("[acp] notification channel full, dropping update (session=%s)", p.SessionID)
		}
	}
}

// acpLoadReplayObserver 用唯一指针身份保护注销，避免旧事务误删后来者。
type acpLoadReplayObserver struct {
	fn func(*sessionUpdate)
}

// registerLoadReplayObserver 让 session/load 的回放事件绕过有界实时通道，
// 同步交给单次 load 事务的归约器。实时 prompt 通道或另一回放存在时拒绝注册。
func (a *ACPAgent) registerLoadReplayObserver(
	sessionID string,
	observer func(*sessionUpdate),
) (func(), bool) {
	return a.registerLoadReplayObserverAllowRefresh(sessionID, observer, false)
}

func (a *ACPAgent) registerRefreshLoadReplayObserver(
	sessionID string,
	observer func(*sessionUpdate),
) (func(), bool) {
	return a.registerLoadReplayObserverAllowRefresh(sessionID, observer, true)
}

func (a *ACPAgent) registerLoadReplayObserverAllowRefresh(
	sessionID string,
	observer func(*sessionUpdate),
	allowRefresh bool,
) (func(), bool) {
	a.notifyMu.Lock()
	if a.runtimeRefreshInProgress && !allowRefresh {
		a.notifyMu.Unlock()
		return nil, false
	}
	if _, exists := a.notifyCh[sessionID]; exists {
		a.notifyMu.Unlock()
		return nil, false
	}
	if _, exists := a.turnCh[sessionID]; exists {
		a.notifyMu.Unlock()
		return nil, false
	}
	if _, replaying := a.loadReplayObservers[sessionID]; replaying {
		a.notifyMu.Unlock()
		return nil, false
	}
	if a.loadReplayObservers == nil {
		a.loadReplayObservers = make(map[string]*acpLoadReplayObserver)
	}
	entry := &acpLoadReplayObserver{fn: observer}
	a.loadReplayObservers[sessionID] = entry
	a.notifyMu.Unlock()
	unregister := func() {
		a.notifyMu.Lock()
		if a.loadReplayObservers[sessionID] == entry {
			delete(a.loadReplayObservers, sessionID)
		}
		a.notifyMu.Unlock()
	}
	return unregister, true
}
