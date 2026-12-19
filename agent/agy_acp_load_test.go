package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func sendAgyLoadUpdate(t *testing.T, a *ACPAgent, sessionID string, update map[string]interface{}) {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{
		"sessionId": sessionID,
		"update":    update,
	})
	if err != nil {
		t.Fatalf("marshal session/update: %v", err)
	}
	a.handleSessionUpdate(raw)
}

func sendAgyLoadText(t *testing.T, a *ACPAgent, sessionID string, updateType string, text string) {
	t.Helper()
	sendAgyLoadUpdate(t, a, sessionID, map[string]interface{}{
		"sessionUpdate": updateType,
		"content": map[string]interface{}{
			"type": "text",
			"text": text,
		},
	})
}

func sendAgyLoadTool(t *testing.T, a *ACPAgent, sessionID string, updateType string, toolCallID string) {
	t.Helper()
	sendAgyLoadUpdate(t, a, sessionID, map[string]interface{}{
		"sessionUpdate": updateType,
		"toolCallId":    toolCallID,
		"title":         "tool",
		"kind":          "read",
		"status":        "completed",
	})
}

func TestACPLoadCapabilityParsing(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
		wantErr bool
	}{
		{
			name: "sessionCapabilities.load",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{},"load":{}}}}`,
			want: true,
		},
		{
			name: "agentCapabilities.loadSession",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"loadSession":true}}`,
			want: true,
		},
		{
			name: "agentCapabilities.load_session",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"load_session":true}}`,
			want: true,
		},
		{
			name: "missing load",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}`,
			want: false,
		},
		{
			name: "explicit null load",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{},"load":null}}}`,
			want: false,
		},
		{
			name: "invalid load object",
			payload: `{"protocolVersion":1,"agentInfo":{"name":"generic-agent"},` +
				`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{},"load":false}}}`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := parseACPCapabilitySnapshot(json.RawMessage(tc.payload))
			if tc.wantErr {
				if err == nil || !containsAll(err.Error(), "sessionCapabilities.load", "JSON object") {
					t.Fatalf("error=%v, want load object validation error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse capabilities: %v", err)
			}
			if snapshot.Session.Load != tc.want {
				t.Fatalf("Session.Load=%v, want %v", snapshot.Session.Load, tc.want)
			}
		})
	}
}

func TestAgyACPLoadSyncsLatestReplyAcrossLargeReplay(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	var loadParams acpSessionResumeParams
	loadCalls := 0
	resumeCalls := 0
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			loadParams = params.(acpSessionResumeParams)
			// 400 条思考块已经超过实时通知通道的 256 缓冲，用于证明回放不丢帧。
			for i := 0; i < 400; i++ {
				sendAgyLoadText(t, agent, "session-1", "agent_thought_chunk", "思考")
			}
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "旧问题")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "旧答复")
			for i := 0; i < 10; i++ {
				sendAgyLoadTool(t, agent, "session-1", "tool_call", fmt.Sprintf("tool-%d", i))
			}
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "最新问题")
			sendAgyLoadText(t, agent, "session-1", "agent_thought_chunk", "最新思考")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "工具前旁白")
			sendAgyLoadTool(t, agent, "session-1", "tool_call", "tool-final")
			sendAgyLoadTool(t, agent, "session-1", "tool_call_update", "tool-final")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "最终答复第一段")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "\n第二段")
			sendAgyLoadUpdate(t, agent, "session-1", map[string]interface{}{
				"sessionUpdate": "available_commands_update", "availableCommands": []interface{}{},
			})
			sendAgyLoadUpdate(t, agent, "session-1", map[string]interface{}{
				"sessionUpdate": "usage_update", "size": 1, "used": 0,
			})
			sendAgyLoadUpdate(t, agent, "session-1", map[string]interface{}{
				"sessionUpdate": "session_info_update", "title": "latest",
			})
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		case "session/resume":
			resumeCalls++
			return nil, fmt.Errorf("session/resume must not be used when load is supported")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	reply, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")

	if err != nil {
		t.Fatalf("UseAgySessionWithLatestReply error: %v", err)
	}
	if reply != "最终答复第一段\n第二段" {
		t.Fatalf("reply=%q, want only latest final assistant text", reply)
	}
	if loadCalls != 1 || resumeCalls != 0 {
		t.Fatalf("load calls=%d resume calls=%d, want one load and no resume", loadCalls, resumeCalls)
	}
	if loadParams.SessionID != "session-1" || loadParams.Cwd != agyEncodedChineseCwd ||
		len(loadParams.McpServers) != 0 {
		t.Fatalf("session/load params=%#v, want original ProtocolCwd and empty mcpServers", loadParams)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("CurrentAgySession=(%q,%v)", sessionID, ok)
	}
	if cwd := agent.cwdForConversation("conversation-1"); cwd != agyLocalChineseCwd {
		t.Fatalf("conversation cwd=%q, want decoded %q", cwd, agyLocalChineseCwd)
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-pro" || config.Effort != "high" || config.Mode != "plan" {
		t.Fatalf("AgySessionConfig=(%#v,%v), want cached session/load config", config, ok)
	}
}

func TestAgyACPLoadReplaysAgainOnRepeatedSwitchToSameSession(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	loadCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "问题")
			reply := "第一次答复"
			if loadCalls == 2 {
				reply = "第二次答复"
			}
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", reply)
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	first, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")
	if err != nil || first != "第一次答复" {
		t.Fatalf("first switch=(%q,%v)", first, err)
	}
	if reusable, err := agent.reusableManagedACPSession("session-1", agyEncodedChineseCwd); err != nil || !reusable {
		t.Fatalf("reusableManagedACPSession=(%v,%v), want loaded session", reusable, err)
	}

	second, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")
	if err != nil || second != "第二次答复" {
		t.Fatalf("second switch=(%q,%v)", second, err)
	}
	if loadCalls != 2 {
		t.Fatalf("session/load calls=%d, want replay on every explicit switch", loadCalls)
	}
}

func TestAgyACPLoadReturnsEmptyWhenLatestTurnHasNoAssistantReply(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "旧问题")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "旧答复")
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "最新问题")
			sendAgyLoadText(t, agent, "session-1", "agent_thought_chunk", "只有思考")
			sendAgyLoadTool(t, agent, "session-1", "tool_call", "tool-latest")
			sendAgyLoadTool(t, agent, "session-1", "tool_call_update", "tool-latest")
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	reply, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")

	if err != nil {
		t.Fatalf("UseAgySessionWithLatestReply error: %v", err)
	}
	if reply != "" {
		t.Fatalf("reply=%q, want empty without latest assistant reply", reply)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("CurrentAgySession=(%q,%v), binding must still commit", sessionID, ok)
	}
}

func TestAgyACPLoadFallsBackToResumeWhenLoadUnsupported(t *testing.T) {
	agent := newAgyTestAgent(t)
	if err := agent.cacheAndValidateACPCapabilities(json.RawMessage(
		`{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server"},` +
			`"agentCapabilities":{"sessionCapabilities":{"list":{},"resume":{}}}}`,
	)); err != nil {
		t.Fatalf("cache capabilities: %v", err)
	}
	loadCalls := 0
	resumeCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/resume":
			resumeCalls++
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		case "session/load":
			loadCalls++
			return nil, fmt.Errorf("load must not be called")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	reply, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")

	if err != nil || reply != "" {
		t.Fatalf("fallback=(%q,%v), want empty reply and no error", reply, err)
	}
	if loadCalls != 0 || resumeCalls != 1 {
		t.Fatalf("load calls=%d resume calls=%d, want resume fallback only", loadCalls, resumeCalls)
	}
}

func TestAgyACPLoadFallsBackWithoutReplayWhenPromptChannelActive(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.markManagedACPSessionLoaded("session-1", agyEncodedChineseCwd)
	live := make(chan *sessionUpdate, 8)
	approval := make(chan *codexTurnEvent, 1)
	if !agent.registerLegacySessionChannels("session-1", live, approval) {
		t.Fatal("failed to register active prompt channels")
	}
	defer agent.unregisterLegacySessionChannels("session-1", live, approval)

	loadCalls := 0
	resumeCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			return nil, fmt.Errorf("load must not run while prompt channel is active")
		case "session/resume":
			resumeCalls++
			return nil, fmt.Errorf("resume must not run for an already loaded session")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	reply, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")

	if err != nil || reply != "" {
		t.Fatalf("fallback=(%q,%v), want empty reply and no error", reply, err)
	}
	if loadCalls != 0 || resumeCalls != 0 {
		t.Fatalf("load calls=%d resume calls=%d, want no replay or resume", loadCalls, resumeCalls)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("binding=(%q,%v), want committed session-1", sessionID, ok)
	}

	sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "实时答复")
	select {
	case update := <-live:
		if update == nil || update.SessionUpdate != "agent_message_chunk" {
			t.Fatalf("live update=%#v", update)
		}
	default:
		t.Fatal("live session/update was swallowed while a prompt channel was active")
	}
}

func TestAgyACPPromptRejectsConcurrentSessionLoadReplay(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.sessionGenerations["conversation-1"] = agent.legacyRuntimeGeneration
	agent.started = true
	agent.mu.Unlock()
	agent.markManagedACPSessionLoaded("session-1", agyEncodedChineseCwd)

	entered := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	loadCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			close(entered)
			<-release
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "问题")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "回放答复")
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		case "session/prompt":
			sendLegacyTestReply(t, agent, legacyTestReply{sessionID: "session-1", text: "实时回复"})
			return json.RawMessage(`{"ok":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	loadDone := make(chan error, 1)
	go func() {
		_, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")
		loadDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("session/load did not start")
	}

	if reply, err := agent.Chat(context.Background(), "conversation-1", "hello"); err == nil ||
		!strings.Contains(err.Error(), "active prompt") {
		t.Fatalf("concurrent Chat=(%q,%v), want active-prompt rejection", reply, err)
	}

	released = true
	close(release)
	if err := <-loadDone; err != nil {
		t.Fatalf("session/load failed: %v", err)
	}
	if loadCalls != 1 {
		t.Fatalf("session/load calls=%d, want one", loadCalls)
	}

	reply, err := agent.Chat(context.Background(), "conversation-1", "hello again")
	if err != nil || reply != "实时回复" {
		t.Fatalf("Chat after load=(%q,%v), want prompt success", reply, err)
	}
}

func TestAgyACPLoadFailureKeepsOldBindingAndReply(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-old"
	agent.mu.Unlock()
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", "问题")
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", "不能泄露")
			return nil, fmt.Errorf("load rejected")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	reply, err := agent.UseAgySessionWithLatestReply(context.Background(), "conversation-1", "session-1")

	if err == nil || !containsAll(err.Error(), "session/load", "load rejected") {
		t.Fatalf("error=%v, want load rejection", err)
	}
	if reply != "" {
		t.Fatalf("reply=%q, failure must not return collected text", reply)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-old" {
		t.Fatalf("binding=(%q,%v), want old binding", sessionID, ok)
	}
}

func TestAgyReplayLatestReplyCollectorTrimsAndKeepsPreToolReply(t *testing.T) {
	collector := &agyReplayLatestReplyCollector{}
	collector.Observe(&sessionUpdate{
		SessionUpdate: "user_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"问题"}`),
	})
	collector.Observe(&sessionUpdate{
		SessionUpdate: "agent_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"  过渡旁白  "}`),
	})
	collector.Observe(&sessionUpdate{SessionUpdate: "tool_call"})
	if got := collector.LatestReply(); got != "过渡旁白" {
		t.Fatalf("reply after tool=%q, want pre-tool narration preserved", got)
	}
	collector.Observe(&sessionUpdate{
		SessionUpdate: "user_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"下一问"}`),
	})
	if got := collector.LatestReply(); got != "" {
		t.Fatalf("reply after new user=%q, want cleared", got)
	}
	collector.Observe(&sessionUpdate{
		SessionUpdate: "agent_message_chunk",
		Content:       json.RawMessage(`{"type":"text","text":"  最终  "}`),
	})
	if got := collector.LatestReply(); got != "最终" {
		t.Fatalf("reply=%q, want trimmed final text", got)
	}
	if strings.Contains(collector.LatestReply(), "旁白") {
		t.Fatal("collector leaked earlier narration")
	}
}

func TestAgyRefreshSessionRestartsGenerationAndLoadsOnce(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	loadCalls := 0
	resumeCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q,"title":"日报"}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		case "session/resume":
			resumeCalls++
			return nil, fmt.Errorf("session/resume must not be used when load is supported")
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}
	agent.mu.Lock()
	generationBefore := agent.legacyRuntimeGeneration
	agent.started = true
	agent.mu.Unlock()

	if err := agent.RefreshAgySession(context.Background(), "conversation-1", "session-1"); err != nil {
		t.Fatalf("RefreshAgySession error: %v", err)
	}

	if loadCalls != 1 || resumeCalls != 0 {
		t.Fatalf("load calls=%d resume calls=%d, want one load", loadCalls, resumeCalls)
	}
	if !agent.IsAgySessionLoadedInRuntime("session-1") {
		t.Fatal("refreshed session was not marked loaded in new generation")
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("binding=(%q,%v), want session-1", sessionID, ok)
	}
	agent.mu.Lock()
	generationAfter := agent.legacyRuntimeGeneration
	started := agent.started
	agent.mu.Unlock()
	if generationAfter <= generationBefore {
		t.Fatalf("generation=%d, want > %d", generationAfter, generationBefore)
	}
	if started {
		t.Fatal("Stop was not called before the stubbed reload")
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-pro" || config.Effort != "high" || config.Mode != "plan" {
		t.Fatalf("config=(%#v,%v), want refreshed session/load config", config, ok)
	}
}

func TestAgyRefreshSessionRejectsActivePromptOrReplayWithoutStopping(t *testing.T) {
	t.Run("active prompt", func(t *testing.T) {
		agent := newReadyAgyTestAgent(t)
		agent.mu.Lock()
		agent.started = true
		agent.mu.Unlock()
		live := make(chan *sessionUpdate, 4)
		approval := make(chan *codexTurnEvent, 1)
		if !agent.registerLegacySessionChannels("session-1", live, approval) {
			t.Fatal("failed to register active prompt channels")
		}
		defer agent.unregisterLegacySessionChannels("session-1", live, approval)
		agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
			return nil, fmt.Errorf("rpc must not be called: %s", method)
		}
		assertAgyRefreshRejectedWithoutStop(t, agent)
	})

	t.Run("active replay", func(t *testing.T) {
		agent := newReadyAgyTestAgent(t)
		agent.mu.Lock()
		agent.started = true
		agent.mu.Unlock()
		unregister, ok := agent.registerLoadReplayObserver("session-1", func(*sessionUpdate) {})
		if !ok {
			t.Fatal("failed to register replay observer")
		}
		defer unregister()
		agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
			return nil, fmt.Errorf("rpc must not be called: %s", method)
		}
		assertAgyRefreshRejectedWithoutStop(t, agent)
	})
}

func assertAgyRefreshRejectedWithoutStop(t *testing.T, agent *ACPAgent) {
	t.Helper()
	agent.mu.Lock()
	stopBefore := agent.stopRequested
	agent.mu.Unlock()
	err := agent.RefreshAgySession(context.Background(), "conversation-1", "session-1")
	if err == nil || !containsAll(strings.ToLower(err.Error()), "busy", "active prompt") {
		t.Fatalf("RefreshAgySession error=%v, want busy active-prompt rejection", err)
	}
	agent.mu.Lock()
	started := agent.started
	stopAfter := agent.stopRequested
	agent.mu.Unlock()
	if !started || stopAfter != stopBefore {
		t.Fatalf("started=%v stopRequested=%d->%d, active runtime must not be stopped", started, stopBefore, stopAfter)
	}
}

func TestAgyRefreshSessionRetriesLoadAfterStopFailure(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.mu.Lock()
	agent.started = true
	agent.mu.Unlock()
	loadCalls := 0
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			loadCalls++
			if loadCalls == 1 {
				return nil, fmt.Errorf("session/load failed after stop")
			}
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}
	if err := agent.RefreshAgySession(context.Background(), "conversation-1", "session-1"); err == nil {
		t.Fatal("first RefreshAgySession must fail on session/load error")
	}
	if err := agent.RefreshAgySession(context.Background(), "conversation-1", "session-1"); err != nil {
		t.Fatalf("retry RefreshAgySession error: %v", err)
	}
	if loadCalls != 2 || !agent.IsAgySessionLoadedInRuntime("session-1") {
		t.Fatalf("load calls=%d loaded=%v, want retry reload success", loadCalls, agent.IsAgySessionLoadedInRuntime("session-1"))
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("binding=(%q,%v), want session-1", sessionID, ok)
	}
}

func TestAgyRefreshSessionLatchRejectsConcurrentRegistration(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.mu.Lock()
	agent.started = true
	agent.mu.Unlock()
	entered := make(chan struct{})
	release := make(chan struct{})
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- agent.RefreshAgySession(context.Background(), "conversation-1", "session-1")
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not reach runtime reload")
	}
	live := make(chan *sessionUpdate, 4)
	approval := make(chan *codexTurnEvent, 1)
	if agent.registerLegacySessionChannels("session-1", live, approval) {
		agent.unregisterLegacySessionChannels("session-1", live, approval)
		t.Fatal("prompt registration must be rejected while refresh is in progress")
	}
	if unregister, ok := agent.registerLoadReplayObserver("session-1", func(*sessionUpdate) {}); ok {
		unregister()
		t.Fatal("replay registration must be rejected while refresh is in progress")
	}
	turnEvents := make(chan *codexTurnEvent, 1)
	if agent.registerTurnChannel("thread-1", turnEvents) {
		t.Fatal("turn channel registration must be rejected while refresh is in progress")
	}
	if observerID := agent.registerTurnObserver("thread-1", turnEvents); observerID != 0 {
		t.Fatal("turn observer registration must be rejected while refresh is in progress")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("RefreshAgySession error: %v", err)
	}
	if !agent.registerLegacySessionChannels("session-1", live, approval) {
		t.Fatal("prompt registration must succeed once refresh finishes")
	}
	agent.unregisterLegacySessionChannels("session-1", live, approval)
}
