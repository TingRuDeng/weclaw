package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const codexInterruptTimeout = 5 * time.Second

func codexTurnIDFromStartResult(result json.RawMessage) string {
	var response struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(result, &response) != nil {
		return ""
	}
	return strings.TrimSpace(response.Turn.ID)
}

func codexTurnCancelChannelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// interruptCancelledCodexTurn uses an independent context to interrupt the
// remote turn. When turn/start was already issued without a turn ID, it waits
// for the start result and reports an unknown delivery instead of blocking on
// the turn ID channel or claiming a definite rejection.
func (a *ACPAgent) interruptCancelledCodexTurn(
	threadID string,
	turnID string,
	turnIDCh <-chan string,
	startIssued <-chan struct{},
	startResultCh <-chan error,
) error {
	if strings.TrimSpace(turnID) == "" {
		select {
		case turnID = <-turnIDCh:
		default:
		}
	}
	if strings.TrimSpace(turnID) == "" && codexTurnCancelChannelClosed(startIssued) {
		select {
		case turnID = <-turnIDCh:
		case <-startResultCh:
		case <-time.After(codexInterruptTimeout):
		}
	}
	if strings.TrimSpace(turnID) == "" {
		if codexTurnCancelChannelClosed(startIssued) {
			return fmt.Errorf("%w: turn/start 已发出但取消时仍无 turn ID", ErrCodexInputDeliveryUnknown)
		}
		return fmt.Errorf("turn id unavailable after cancellation")
	}
	interruptCtx, cancel := context.WithTimeout(context.Background(), codexInterruptTimeout)
	defer cancel()
	return a.InterruptCodexThread(interruptCtx, "", threadID, turnID)
}
