package agent

import (
	"context"
	"testing"
)

func TestCodexMobileApprovalSubmitHookUsesResponderOnce(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	respondCalls := 0
	respondedOption := ""
	evt := &codexTurnEvent{
		TurnID: "turn-1",
		Approval: &codexApprovalRequest{
			Request: ApprovalRequest{
				RequestID: "approval-mobile",
				Options:   []ApprovalOption{{ID: "allow", Name: "Allow"}, {ID: "deny", Name: "Deny"}},
			},
			Respond: func(_ context.Context, optionID string) error {
				respondCalls++
				respondedOption = optionID
				return nil
			},
		},
	}
	ctx := ContextWithApprovalHandler(context.Background(), func(ctx context.Context, req ApprovalRequest) (string, error) {
		if req.Submit == nil {
			t.Fatal("approval request missing broker submit hook")
		}
		if err := req.Submit(ctx, "allow"); err != nil {
			return "", err
		}
		return "allow", nil
	})
	if err := a.handleCodexApprovalEvent(ctx, evt); err != nil {
		t.Fatalf("handleCodexApprovalEvent() error = %v", err)
	}
	if respondCalls != 1 || respondedOption != "allow" {
		t.Fatalf("respond calls=%d option=%q, want one allow submission", respondCalls, respondedOption)
	}
}

func TestCodexMobileUserInputSubmitHookUsesResponderOnce(t *testing.T) {
	a := NewACPAgent(ACPAgentConfig{Command: "codex", Args: []string{"app-server"}})
	respondCalls := 0
	var responded UserInputAnswers
	evt := &codexTurnEvent{
		TurnID: "turn-1",
		UserInput: &codexUserInputEvent{
			Request: UserInputRequest{
				RequestID: "input-mobile",
				Questions: []UserInputQuestion{{ID: "q1", Prompt: "选择", Options: []UserInputOption{{Label: "A"}, {Label: "B"}}}},
			},
			Respond: func(_ context.Context, answers UserInputAnswers) error {
				respondCalls++
				responded = answers
				return nil
			},
		},
	}
	ctx := ContextWithUserInputHandler(context.Background(), func(ctx context.Context, req UserInputRequest) (UserInputAnswers, error) {
		if req.Submit == nil {
			t.Fatal("user input request missing broker submit hook")
		}
		answers := UserInputAnswers{"q1": {"A"}}
		if err := req.Submit(ctx, answers); err != nil {
			return nil, err
		}
		return answers, nil
	})
	if err := a.handleCodexUserInputEvent(ctx, evt); err != nil {
		t.Fatalf("handleCodexUserInputEvent() error = %v", err)
	}
	if respondCalls != 1 || len(responded["q1"]) != 1 || responded["q1"][0] != "A" {
		t.Fatalf("respond calls=%d answers=%#v, want one A answer", respondCalls, responded)
	}
}
