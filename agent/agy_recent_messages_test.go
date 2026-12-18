package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestAgyACPSetSessionConfigUpdatesModeAndRejectsInvalid(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	options := agyConfigOptionsForTest("gemini-4-neon", "high", "default")
	if err := agent.cacheAgySessionConfigAt("session-1", options, 0); err != nil {
		t.Fatalf("cache config: %v", err)
	}
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.mu.Unlock()

	currentModel, currentEffort, currentMode := "gemini-4-neon", "high", "default"
	var calls []sessionConfigOptionParams
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/set_config_option" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		call := params.(sessionConfigOptionParams)
		calls = append(calls, call)
		switch call.ConfigID {
		case "model":
			currentModel = call.Value
		case "thought_level":
			currentEffort = call.Value
		case "mode":
			currentMode = call.Value
		default:
			return nil, fmt.Errorf("unexpected configId: %s", call.ConfigID)
		}
		return agyConfigEnvelopeForTest("", currentModel, currentEffort, currentMode), nil
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1",
	})
	if err == nil {
		t.Fatal("empty update must be rejected")
	}
	if len(calls) != 0 {
		t.Fatalf("empty update rpc calls=%#v", calls)
	}

	err = agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Mode: "not-a-mode",
	})
	var unsupported *AgySessionConfigUnsupportedError
	if !errors.As(err, &unsupported) || unsupported.ConfigID != "mode" ||
		unsupported.Value != "not-a-mode" {
		t.Fatalf("invalid mode error=%v, want mode unsupported error", err)
	}
	if len(calls) != 0 {
		t.Fatalf("invalid mode reached rpc: %#v", calls)
	}

	err = agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1",
		Model:          "gemini-4-pro",
		Effort:         "medium",
		Mode:           "plan",
	})
	if err != nil {
		t.Fatalf("SetAgySessionConfig mode update error: %v", err)
	}
	if len(calls) != 3 || calls[0].ConfigID != "model" ||
		calls[1].ConfigID != "thought_level" || calls[2].ConfigID != "mode" ||
		calls[2].Value != "plan" {
		t.Fatalf("rpc calls=%#v, want model/effort/mode in order", calls)
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-pro" || config.Effort != "medium" || config.Mode != "plan" {
		t.Fatalf("AgySessionConfig=(%#v,%v)", config, ok)
	}
	if strings.Join(config.ModeOptions, ",") != "default,accept-edits,auto,plan" {
		t.Fatalf("ModeOptions=%#v", config.ModeOptions)
	}
	if len(config.ModeChoices) != 4 || config.ModeChoices[3].Value != "plan" ||
		config.ModeChoices[3].Name != "Plan" {
		t.Fatalf("ModeChoices=%#v", config.ModeChoices)
	}
}

func TestAgyACPLoadRecentMessagesIsBoundedAndKeepsLatestReply(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			for index := 1; index <= 25; index++ {
				sendAgyLoadText(t, agent, "session-1", "user_message_chunk", fmt.Sprintf("u-%d", index))
				sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", fmt.Sprintf("a-%d", index))
			}
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	history, err := agent.UseAgySessionWithRecentMessages(context.Background(), "conversation-1", "session-1")
	if err != nil {
		t.Fatalf("UseAgySessionWithRecentMessages error: %v", err)
	}
	if history.HistoryComplete {
		t.Fatal("HistoryComplete=true, want false boundary")
	}
	if len(history.Messages) != agyRecentMessageLimit {
		t.Fatalf("messages=%d, want %d", len(history.Messages), agyRecentMessageLimit)
	}
	if history.Messages[0].Role != "user" || history.Messages[0].Text != "u-16" ||
		history.Messages[len(history.Messages)-1].Role != "assistant" ||
		history.Messages[len(history.Messages)-1].Text != "a-25" {
		t.Fatalf("bounded window=%#v", history.Messages)
	}
	if history.LatestReply != "a-25" {
		t.Fatalf("LatestReply=%q, want a-25", history.LatestReply)
	}
	if sessionID, ok := agent.CurrentAgySession("conversation-1"); !ok || sessionID != "session-1" {
		t.Fatalf("binding=(%q,%v)", sessionID, ok)
	}
}

func TestAgyACPLoadRecentMessagesCapsSingleAndTotalBytes(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		switch method {
		case "session/list":
			return json.RawMessage(fmt.Sprintf(
				`{"sessions":[{"sessionId":"session-1","cwd":%q}]}`, agyEncodedChineseCwd,
			)), nil
		case "session/load":
			sendAgyLoadText(t, agent, "session-1", "user_message_chunk", strings.Repeat("u", 100<<10))
			sendAgyLoadText(t, agent, "session-1", "agent_message_chunk", strings.Repeat("a", 200<<10))
			return agyConfigEnvelopeForTest("session-1", "gemini-4-pro", "high", "plan"), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	history, err := agent.UseAgySessionWithRecentMessages(context.Background(), "conversation-1", "session-1")
	if err != nil {
		t.Fatalf("UseAgySessionWithRecentMessages error: %v", err)
	}
	total := 0
	for _, message := range history.Messages {
		if len(message.Text) > agyRecentMessageMaxBytes {
			t.Fatalf("message bytes=%d, want <= %d", len(message.Text), agyRecentMessageMaxBytes)
		}
		total += len(message.Text)
	}
	if total > agyRecentHistoryMaxBytes {
		t.Fatalf("total bytes=%d, want <= %d", total, agyRecentHistoryMaxBytes)
	}
	if len(history.LatestReply) > agyRecentMessageMaxBytes {
		t.Fatalf("latest reply bytes=%d, want bounded", len(history.LatestReply))
	}
}

func TestAgyACPSetSessionConfigModeFailureNamesModeAndWrapsCause(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	options := agyConfigOptionsForTest("gemini-4-neon", "low", "default")
	if err := agent.cacheAgySessionConfigAt("session-1", options, 0); err != nil {
		t.Fatalf("cache config: %v", err)
	}
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.mu.Unlock()
	cause := errors.New("mode write boom")
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method != "session/set_config_option" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		return nil, cause
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Mode: "plan",
	})
	if err == nil {
		t.Fatal("mode update failure was not reported")
	}
	message := err.Error()
	if !strings.Contains(message, "mode") {
		t.Fatalf("error=%q, want mode field", message)
	}
	if strings.Contains(message, "effort") || strings.Contains(message, "思考强度") {
		t.Fatalf("mode-only error=%q must not mention effort", message)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error=%v, want wrapped cause", err)
	}
}

func TestAgyACPSetSessionConfigModeFailureReportsPartialCompletion(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	options := agyConfigOptionsForTest("gemini-4-neon", "low", "default")
	if err := agent.cacheAgySessionConfigAt("session-1", options, 0); err != nil {
		t.Fatalf("cache config: %v", err)
	}
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.mu.Unlock()
	cause := errors.New("mode write boom")
	currentModel, currentEffort, currentMode := "gemini-4-neon", "low", "default"
	agent.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		if method != "session/set_config_option" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		call := params.(sessionConfigOptionParams)
		switch call.ConfigID {
		case "model":
			currentModel = call.Value
			return agyConfigEnvelopeForTest("", currentModel, currentEffort, currentMode), nil
		case "mode":
			return nil, cause
		default:
			return nil, fmt.Errorf("unexpected configId: %s", call.ConfigID)
		}
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Model: "gemini-4-pro", Mode: "plan",
	})
	if err == nil {
		t.Fatal("partial mode update failure was not reported")
	}
	message := err.Error()
	for _, want := range []string{
		"Agy session 配置部分完成", "模型已更新", "执行模式更新失败",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("partial error=%q, missing %q", message, want)
		}
	}
	if strings.Contains(message, "思考强度更新失败") {
		t.Fatalf("partial error=%q inaccurately blames effort", message)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error=%v, want wrapped cause", err)
	}
	config, ok := agent.AgySessionConfig("conversation-1")
	if !ok || config.Model != "gemini-4-pro" || config.Mode != "default" {
		t.Fatalf("config=%+v ok=%v, want model updated and mode unchanged", config, ok)
	}
}

func TestAgyACPSetSessionConfigBindingChangeWrapsNotBound(t *testing.T) {
	agent := newReadyAgyTestAgent(t)
	options := agyConfigOptionsForTest("gemini-4-neon", "low", "default")
	if err := agent.cacheAgySessionConfigAt("session-1", options, 0); err != nil {
		t.Fatalf("cache config: %v", err)
	}
	agent.mu.Lock()
	agent.sessions["conversation-1"] = "session-1"
	agent.mu.Unlock()
	agent.rpcCall = func(_ context.Context, method string, _ interface{}) (json.RawMessage, error) {
		if method != "session/set_config_option" {
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
		agent.ClearAgySession("conversation-1")
		return agyConfigEnvelopeForTest("", "gemini-4-pro", "low", "default"), nil
	}

	err := agent.SetAgySessionConfig(context.Background(), AgySessionConfigUpdate{
		ConversationID: "conversation-1", Model: "gemini-4-pro",
	})
	if err == nil || !errors.Is(err, ErrAgentSessionNotBound) {
		t.Fatalf("binding change error=%v, want wrapped ErrAgentSessionNotBound", err)
	}
	if !strings.Contains(err.Error(), "绑定") || !strings.Contains(err.Error(), "变化") {
		t.Fatalf("binding change error=%q, want clear binding drift message", err)
	}
}
