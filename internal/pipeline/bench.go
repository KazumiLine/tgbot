package pipeline

import (
	"context"
	"fmt"

	"tgagent/internal/core"
)

// ProcessMessageSync is the synchronous, headless counterpart of
// OnMessage for benchmark drivers (cmd/benchadapter): same
// accepted-chat gate, memory recording, operator-command handling
// and agent pipeline, but the caller blocks until the reply has
// been sent through BridgeFor and receives the reply text/error
// directly instead of going through the debounce queue.
//
// Differences from OnMessage, by design:
//   - no debounce/batching: one message per call, processed now;
//   - event-triggered routines are not fired (scheduler side
//     effect, not part of the reply path; a bench store seeds no
//     routines anyway).
//
// Operator commands (記住/approve/…) are handled exactly as in
// OnMessage; a pure command's confirmation goes through the bridge
// and the returned text is "". A 「記住」 message that also carries an
// immediate request saves the memory and runs the agent on the
// request part, exactly as in OnMessage.
func (s *Service) ProcessMessageSync(ctx context.Context, msg core.IncomingMessage) (string, error) {
	acct, err := s.LoadAccount(msg.AccountID)
	if err != nil {
		return "", err
	}
	if !acct.Enabled {
		return "", fmt.Errorf("account %s disabled", msg.AccountID)
	}
	if msg.SenderID != 0 && acct.OperatorUserID != 0 && msg.SenderID == acct.OperatorUserID {
		msg.IsOperator = true
	}
	pol := s.policy(msg.AccountID, msg.ChatID)
	if !msg.IsOperator && (!pol.Found || !pol.Accepted) {
		return "", fmt.Errorf("chat %d not accepted for account %s", msg.ChatID, msg.AccountID)
	}
	_ = s.Memory.RecordWithMeta(msg.AccountID, msg.ChatID, msg.ChatType, msg.SenderID, msg.SenderName,
		"user", msg.Text, msg.MsgID, msg.ReplyToID, msg.ReplyQuote, msg.MediaPath, msg.MediaMIME)
	if s.Memory != nil && msg.SenderID > 0 {
		_ = s.Memory.TouchPersonSeen(msg.AccountID, msg.SenderID, msg.SenderName, msg.SenderUsername)
	}

	if msg.IsOperator {
		if consumed, rest := s.handleOperatorMemory(msg); consumed {
			s.markConsumed(msg)
			s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
			return "", nil
		} else if rest != "" {
			msg.Text = rest
		}
	}
	if msg.IsOperator && msg.ChatType == "private" {
		if handled := s.handleOperatorCommand(msg); handled {
			s.markConsumed(msg)
			s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
			return "", nil
		}
	}
	if s.matchAskReply(msg) {
		s.markConsumed(msg)
		s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
		return "", nil
	}
	// processSession is synchronous and sends the reply through the
	// bridge; the bench caller reads it from the fake bridge. ctx is
	// accepted for interface stability; processSession owns its job
	// budget context exactly as in production.
	_ = ctx
	s.processSession([]core.IncomingMessage{msg}, pol, nil, nil)
	return "", nil
}
