package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRespondCodexApprovalRequestUsesDecisionResult(t *testing.T) {
	var out bytes.Buffer
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	a.stdin = nopWriteCloser{Buffer: &out}

	if err := a.respondPermissionRequest(json.RawMessage(`12`), "allow", permissionResponseDecision); err != nil {
		t.Fatalf("respondPermissionRequest error: %v", err)
	}

	var resp struct {
		Result struct {
			Decision string `json:"decision"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if resp.Result.Decision != "allow" {
		t.Fatalf("decision=%q, want allow; raw=%s", resp.Result.Decision, out.String())
	}
}

func TestResolvePermissionOptionUsesProtocolDeclineWhenOptionsMissing(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	called := false
	ctx := ContextWithApprovalHandler(context.Background(), func(context.Context, ApprovalRequest) (string, error) {
		called = true
		return "", fmt.Errorf("approval request has no options")
	})

	got := a.resolvePermissionOption(ctx, ApprovalRequest{})

	if got != "decline" {
		t.Fatalf("fallback option=%q, want decline", got)
	}
	if called {
		t.Fatal("approval handler was called for request without options")
	}
}

func TestDetachedObserverDoesNotSubmitDefaultApprovalDecision(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	ctx := ContextWithApprovalHandler(context.Background(), func(context.Context, ApprovalRequest) (string, error) {
		return "", ErrCodexObserverDetached
	})
	responded := false
	evt := &codexTurnEvent{Approval: &codexApprovalRequest{
		Request: ApprovalRequest{
			RequestID: "approval-1",
			Options:   []ApprovalOption{{ID: "allow", Name: "允许"}, {ID: "deny", Name: "拒绝"}},
		},
		Respond: func(context.Context, string) error {
			responded = true
			return nil
		},
	}}
	err := a.handleCodexApprovalEvent(ctx, evt)
	if !errors.Is(err, ErrCodexObserverDetached) {
		t.Fatalf("approval error=%v, want observer detached", err)
	}
	if responded {
		t.Fatal("detached observer submitted a default approval decision")
	}
}

func TestApprovalHandlerFailureDoesNotSubmitDefaultDecision(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	wantErr := errors.New("feishu approval card unavailable")
	ctx := ContextWithApprovalHandler(context.Background(), func(context.Context, ApprovalRequest) (string, error) {
		return "", wantErr
	})
	responded := false
	evt := &codexTurnEvent{Approval: &codexApprovalRequest{
		Request: ApprovalRequest{
			RequestID: "approval-1",
			Options:   []ApprovalOption{{ID: "allow", Name: "允许"}, {ID: "deny", Name: "拒绝"}},
		},
		Respond: func(context.Context, string) error {
			responded = true
			return nil
		},
	}}

	err := a.handleCodexApprovalEvent(ctx, evt)
	if !errors.Is(err, wantErr) {
		t.Fatalf("approval error=%v, want %v", err, wantErr)
	}
	if responded {
		t.Fatal("failed approval delivery submitted a default decision")
	}
}

func TestAppServerApprovalWaitsForFrontendObserver(t *testing.T) {
	var out bytes.Buffer
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	a.stdin = nopWriteCloser{Buffer: &out}
	raw := `{"jsonrpc":"2.0","id":11,"method":"item/commandExecution/requestApproval","params":{"threadId":"thread-pending","turnId":"turn-1","itemId":"call-1","toolCall":{"cmd":"apply_patch"},"options":[{"optionId":"allow_once","name":"Allow","kind":"allow"},{"optionId":"deny_once","name":"Deny","kind":"deny"}]}}`

	a.handlePermissionRequestAt(raw, 7)

	if out.Len() != 0 {
		t.Fatalf("unobserved approval wrote a provider response: %s", out.String())
	}
	pending := a.claimPendingCodexInteractions("thread-pending")
	if len(pending) != 1 {
		t.Fatalf("pending approvals=%d, want 1", len(pending))
	}
	evt := pending[0]
	if evt.TurnID != "turn-1" || evt.Sequence != 7 {
		t.Fatalf("pending event turn=%q sequence=%d, want turn-1/7", evt.TurnID, evt.Sequence)
	}
	ctx := ContextWithApprovalHandler(context.Background(), func(context.Context, ApprovalRequest) (string, error) {
		return "allow_once", nil
	})
	if err := a.handleCodexApprovalEvent(ctx, evt); err != nil {
		t.Fatalf("replayed approval response: %v", err)
	}
	if !strings.Contains(out.String(), `"decision":"allow_once"`) {
		t.Fatalf("provider response=%s, want allow_once", out.String())
	}
}

func TestSelectPermissionOptionUsesCodexFileChangeDecisionFallback(t *testing.T) {
	params := permissionRequestParams{
		AvailableDecisionsSnake: permissionDecisions{"accept", "cancel"},
	}

	got := selectPermissionOption(params, "deny")

	if got != "cancel" {
		t.Fatalf("fallback decision=%q, want cancel", got)
	}
}

func TestSelectPermissionOptionRejectsStandardACPAllowOnce(t *testing.T) {
	params := permissionRequestParams{
		Options: []permissionOption{
			{OptionID: "allow-once", Kind: "allow_once"},
			{OptionID: "reject-once", Kind: "reject_once"},
		},
	}

	got := selectPermissionOption(params, "deny")

	if got != "reject-once" {
		t.Fatalf("fallback option=%q, want reject-once", got)
	}
}

func TestSelectPermissionOptionDoesNotInventInvalidDenyDecision(t *testing.T) {
	params := permissionRequestParams{}

	got := selectPermissionOption(params, "deny")

	if got != "decline" {
		t.Fatalf("fallback decision=%q, want decline", got)
	}
}

func TestRespondLegacyPermissionRequestUsesOutcomeResult(t *testing.T) {
	var out bytes.Buffer
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	a.stdin = nopWriteCloser{Buffer: &out}

	if err := a.respondPermissionRequest(json.RawMessage(`7`), "allow_once", permissionResponseOutcome); err != nil {
		t.Fatalf("respondPermissionRequest error: %v", err)
	}

	var resp struct {
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if resp.Result.Outcome.Outcome != "selected" || resp.Result.Outcome.OptionID != "allow_once" {
		t.Fatalf("outcome=%#v, want selected allow_once; raw=%s", resp.Result.Outcome, out.String())
	}
}

func TestRespondLegacyPermissionRequestUsesCancelledOutcomeWithoutSafeOption(t *testing.T) {
	var out bytes.Buffer
	a := NewACPAgent(ACPAgentConfig{Command: "claude-agent-acp"})
	a.stdin = nopWriteCloser{Buffer: &out}

	if err := a.respondPermissionRequest(json.RawMessage(`9`), "decline", permissionResponseOutcome); err != nil {
		t.Fatalf("respondPermissionRequest error: %v", err)
	}

	var resp struct {
		Result struct {
			Outcome struct {
				Outcome string `json:"outcome"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if resp.Result.Outcome.Outcome != "cancelled" {
		t.Fatalf("outcome=%q, want cancelled; raw=%s", resp.Result.Outcome.Outcome, out.String())
	}
}

func TestReadLoopDispatchesCodexItemApprovalRequestToTurn(t *testing.T) {
	methods := []string{
		"item/fileChange/requestApproval",
		"item/commandExecution/requestApproval",
	}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
			turnCh := make(chan *codexTurnEvent, 1)
			a.notifyMu.Lock()
			a.turnCh["thread-item-approval"] = turnCh
			a.notifyMu.Unlock()

			raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":%q,"params":{"threadId":"thread-item-approval","turnId":"turn-1","itemId":"call-1","toolCall":{"cmd":"apply_patch"},"options":[{"optionId":"allow_once","name":"Allow","kind":"allow"},{"optionId":"deny_once","name":"Deny","kind":"deny"}]}}`, method)
			scanner := bufio.NewScanner(strings.NewReader(raw + "\n"))
			a.mu.Lock()
			a.scanner = scanner
			a.mu.Unlock()

			a.readLoop(scanner, nil, nil, 0)

			select {
			case evt := <-turnCh:
				assertApprovalEvent(t, evt)
			default:
				t.Fatal("approval request was not dispatched")
			}
		})
	}
}

func TestReadLoopDispatchesCodexPermissionsApprovalRequestToTurn(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	turnCh := make(chan *codexTurnEvent, 1)
	a.notifyMu.Lock()
	a.turnCh["thread-permissions"] = turnCh
	a.notifyMu.Unlock()

	raw := `{"jsonrpc":"2.0","id":61,"method":"item/permissions/requestApproval","params":{"threadId":"thread-permissions","turnId":"turn-1","itemId":"call-1","cwd":"/workspace","reason":"Select workspace root","permissions":{"fileSystem":{"write":["/workspace"]},"network":{"enabled":true}}}}`
	scanner := bufio.NewScanner(strings.NewReader(raw + "\n"))
	a.mu.Lock()
	a.scanner = scanner
	a.mu.Unlock()
	a.readLoop(scanner, nil, nil, 0)

	select {
	case evt := <-turnCh:
		if evt.Approval == nil || evt.Approval.ResponseFormat != permissionResponsePermissions {
			t.Fatalf("approval event=%#v, want permissions response", evt)
		}
		options := evt.Approval.Request.Options
		if len(options) != 2 || options[0].Kind != "allow" || options[1].Kind != "deny" {
			t.Fatalf("approval options=%#v, want allow/deny", options)
		}
	default:
		t.Fatal("permissions approval request was not dispatched")
	}
}

func TestRespondCodexPermissionsApprovalReturnsGrantedSubset(t *testing.T) {
	var out bytes.Buffer
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	a.stdin = nopWriteCloser{Buffer: &out}
	requested := json.RawMessage(`{"fileSystem":{"write":["/workspace"]},"network":{"enabled":true}}`)

	if err := a.respondPermissionRequest(json.RawMessage(`61`), "allow", permissionResponsePermissions, requested); err != nil {
		t.Fatalf("respondPermissionRequest error: %v", err)
	}

	var resp struct {
		Result struct {
			Permissions json.RawMessage `json:"permissions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if string(resp.Result.Permissions) != string(requested) {
		t.Fatalf("permissions=%s, want %s", resp.Result.Permissions, requested)
	}
}

type nopWriteCloser struct {
	*bytes.Buffer
}

func (n nopWriteCloser) Close() error {
	return nil
}

func assertApprovalEvent(t *testing.T, evt *codexTurnEvent) {
	t.Helper()
	if evt.Approval == nil {
		t.Fatal("approval event missing")
	}
	if string(evt.Approval.ID) != "11" {
		t.Fatalf("approval id=%s, want 11", evt.Approval.ID)
	}
	if len(evt.Approval.Request.Options) != 2 || evt.Approval.Request.Options[0].ID != "allow_once" {
		t.Fatalf("approval options=%#v", evt.Approval.Request.Options)
	}
}

func TestCodexTurnStartUsesUntrustedApprovalPolicyWithHandler(t *testing.T) {
	ctx := ContextWithApprovalHandler(context.Background(), func(context.Context, ApprovalRequest) (string, error) {
		return "allow", nil
	})
	a := NewACPAgent(ACPAgentConfig{
		Command: "codex",
		Args:    []string{"app-server", "--listen", "stdio://"},
		Cwd:     t.TempDir(),
	})
	var turnApprovalPolicy string
	var threadSandbox string
	var turnSandboxType string

	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/start":
			p, ok := params.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("unexpected thread/start params type %T", params)
			}
			threadSandbox, _ = p["sandbox"].(string)
			return json.RawMessage(`{"thread":{"id":"thread-approval"}}`), nil
		case "turn/start":
			p, ok := params.(codexTurnStartParams)
			if !ok {
				return nil, fmt.Errorf("unexpected turn/start params type %T", params)
			}
			turnApprovalPolicy = p.ApprovalPolicy
			sandbox, _ := p.SandboxPolicy.(map[string]interface{})
			turnSandboxType, _ = sandbox["type"].(string)
			a.notifyMu.Lock()
			ch := a.turnCh[p.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "ok"}
			ch <- &codexTurnEvent{Kind: "completed"}
			return json.RawMessage(`{"ok":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	createCodexThreadForTest(t, ctx, a, "conversation-approval")
	if _, err := a.chatCodexAppServer(codexAppServerTurnOptions{ctx: ctx, conversationID: "conversation-approval", message: "hello"}); err != nil {
		t.Fatalf("chatCodexAppServer error: %v", err)
	}
	if turnApprovalPolicy != "untrusted" {
		t.Fatalf("turn approval policy=%q, want untrusted", turnApprovalPolicy)
	}
	if threadSandbox != "workspace-write" || turnSandboxType != "workspaceWrite" {
		t.Fatalf("default sandbox thread=%q turn=%q, want workspace-write/workspaceWrite", threadSandbox, turnSandboxType)
	}
}

func TestCodexAppServerUsesConfiguredApprovalAndSandbox(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command:        "codex",
		Args:           []string{"app-server", "--listen", "stdio://"},
		Cwd:            t.TempDir(),
		ApprovalPolicy: "on-request",
		SandboxMode:    "workspace-write",
	})
	var threadApprovalPolicy string
	var threadApprovalReviewer string
	var threadSandbox string
	var turnApprovalPolicy string
	var turnApprovalReviewer string
	var turnSandboxType string

	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/start":
			p, ok := params.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("unexpected thread/start params type %T", params)
			}
			threadApprovalPolicy, _ = p["approvalPolicy"].(string)
			threadApprovalReviewer, _ = p["approvalsReviewer"].(string)
			threadSandbox, _ = p["sandbox"].(string)
			return json.RawMessage(`{"thread":{"id":"thread-configured"}}`), nil
		case "turn/start":
			p, ok := params.(codexTurnStartParams)
			if !ok {
				return nil, fmt.Errorf("unexpected turn/start params type %T", params)
			}
			turnApprovalPolicy = p.ApprovalPolicy
			turnApprovalReviewer = p.ApprovalsReviewer
			sandbox, _ := p.SandboxPolicy.(map[string]interface{})
			turnSandboxType, _ = sandbox["type"].(string)
			a.notifyMu.Lock()
			ch := a.turnCh[p.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "ok"}
			ch <- &codexTurnEvent{Kind: "completed"}
			return json.RawMessage(`{"ok":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	createCodexThreadForTest(t, context.Background(), a, "conversation-configured")
	if _, err := a.chatCodexAppServer(codexAppServerTurnOptions{ctx: context.Background(), conversationID: "conversation-configured", message: "hello"}); err != nil {
		t.Fatalf("chatCodexAppServer error: %v", err)
	}
	if threadApprovalPolicy != "on-request" || turnApprovalPolicy != "on-request" {
		t.Fatalf("approval policies thread=%q turn=%q, want on-request", threadApprovalPolicy, turnApprovalPolicy)
	}
	if threadApprovalReviewer != "" || turnApprovalReviewer != "" {
		t.Fatalf("approval reviewers thread=%q turn=%q, want empty", threadApprovalReviewer, turnApprovalReviewer)
	}
	if threadSandbox != "workspace-write" || turnSandboxType != "workspaceWrite" {
		t.Fatalf("sandbox thread=%q turn=%q, want workspace-write/workspaceWrite", threadSandbox, turnSandboxType)
	}
}

func TestCodexAppServerUsesConfiguredApprovalReviewer(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{
		Command:          "codex",
		Args:             []string{"app-server", "--listen", "stdio://"},
		Cwd:              t.TempDir(),
		ApprovalPolicy:   "on-request",
		ApprovalReviewer: "auto_review",
		SandboxMode:      "workspace-write",
	})
	var threadApprovalReviewer string
	var turnApprovalReviewer string

	a.rpcCall = func(_ context.Context, method string, params interface{}) (json.RawMessage, error) {
		switch method {
		case "thread/start":
			p, ok := params.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("unexpected thread/start params type %T", params)
			}
			threadApprovalReviewer, _ = p["approvalsReviewer"].(string)
			return json.RawMessage(`{"thread":{"id":"thread-reviewer"}}`), nil
		case "turn/start":
			p, ok := params.(codexTurnStartParams)
			if !ok {
				return nil, fmt.Errorf("unexpected turn/start params type %T", params)
			}
			turnApprovalReviewer = p.ApprovalsReviewer
			a.notifyMu.Lock()
			ch := a.turnCh[p.ThreadID]
			a.notifyMu.Unlock()
			ch <- &codexTurnEvent{Delta: "ok"}
			ch <- &codexTurnEvent{Kind: "completed"}
			return json.RawMessage(`{"ok":true}`), nil
		default:
			return nil, fmt.Errorf("unexpected rpc method: %s", method)
		}
	}

	createCodexThreadForTest(t, context.Background(), a, "conversation-reviewer")
	if _, err := a.chatCodexAppServer(codexAppServerTurnOptions{ctx: context.Background(), conversationID: "conversation-reviewer", message: "hello"}); err != nil {
		t.Fatalf("chatCodexAppServer error: %v", err)
	}
	if threadApprovalReviewer != "auto_review" || turnApprovalReviewer != "auto_review" {
		t.Fatalf("approval reviewers thread=%q turn=%q, want auto_review", threadApprovalReviewer, turnApprovalReviewer)
	}
}
