package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
)

type toolRequestUserInputParams struct {
	ThreadID  string                              `json:"threadId"`
	TurnID    string                              `json:"turnId"`
	ItemID    string                              `json:"itemId"`
	Questions []codexDesktopUserInputWireQuestion `json:"questions"`
}

type toolRequestUserInputAnswer struct {
	Answers []string `json:"answers"`
}

type toolRequestUserInputResult struct {
	Answers map[string]toolRequestUserInputAnswer `json:"answers"`
}

func (a *ACPAgent) prepareToolUserInputRequest(msg rpcResponse) (func(), error) {
	if msg.ID == nil {
		return nil, fmt.Errorf("user input server request has no id")
	}
	requestID := *msg.ID
	var params toolRequestUserInputParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return func() {
			if err := a.writeRPCServerError(requestID, rpcInvalidParams, "Invalid requestUserInput params"); err != nil {
				log.Printf("[acp] failed to respond to user input request: %v", err)
			}
		}, nil
	}
	threadID := strings.TrimSpace(params.ThreadID)
	turnID := strings.TrimSpace(params.TurnID)
	itemID := strings.TrimSpace(params.ItemID)
	request := UserInputRequest{RequestID: strconv.FormatInt(requestID, 10)}
	for _, wire := range params.Questions {
		request.Questions = append(request.Questions, UserInputQuestion{
			ID: strings.TrimSpace(wire.ID), Header: strings.TrimSpace(wire.Header),
			Prompt: firstNonEmpty(wire.Question, wire.Prompt), Options: wire.Options,
		})
	}
	if threadID == "" || turnID == "" || itemID == "" {
		return func() {
			if err := a.writeRPCServerError(requestID, rpcInvalidParams, "Invalid requestUserInput route"); err != nil {
				log.Printf("[acp] failed to respond to user input request: %v", err)
			}
		}, nil
	}
	if err := validateCodexDesktopQuestions(request); err != nil {
		return func() {
			if err := a.writeRPCServerError(requestID, rpcInvalidParams, "Invalid requestUserInput questions"); err != nil {
				log.Printf("[acp] failed to respond to user input request: %v", err)
			}
		}, nil
	}

	event := &codexTurnEvent{
		Kind: "user_input_request", TurnID: turnID, ItemID: itemID, Sequence: msg.Sequence,
		UserInput: &codexUserInputEvent{Request: request},
	}
	event.UserInput.Respond = func(_ context.Context, answers UserInputAnswers) error {
		if err := validateUserInputAnswers(request, answers); err != nil {
			return err
		}
		result := toolRequestUserInputResult{Answers: make(map[string]toolRequestUserInputAnswer, len(answers))}
		for questionID, values := range answers {
			result.Answers[questionID] = toolRequestUserInputAnswer{Answers: append([]string(nil), values...)}
		}
		err := a.writeRPCServerResponse(rpcServerResponse{
			JSONRPC: "2.0", ID: requestID, Result: result,
		})
		if err == nil {
			a.forgetPendingCodexInteraction(threadID, event)
		}
		return err
	}
	a.dispatchToTurnCh(threadID, event)
	return nil, nil
}
