package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
)

func msgIDsOf(msgs []core.IncomingMessage) []int {
	var ids []int
	for _, m := range msgs {
		if m.MsgID > 0 {
			ids = append(ids, m.MsgID)
		}
	}
	return ids
}

func truncateLog(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// logSelective records every selective-reply decision with its reason so
// unexpected replies (or silences) can be diagnosed from the admin Logs page.
func (s *Service) logSelective(accountID string, chatID int64, ids []int, decision, reason string) {
	if s.Store == nil {
		return
	}
	s.Store.LogChat("info", accountID, chatID, fmt.Sprintf(
		"selective_decision chat=%d msgs=%v decision=%s reason=%s", chatID, ids, decision, truncateLog(reason, 400)))
}

// markTurn sets the turn state of incoming messages (pending -> silent /
// replied). Only rows still pending are changed.
func (s *Service) markTurn(accountID string, chatID int64, ids []int, state string) {
	if s.Memory == nil || len(ids) == 0 {
		return
	}
	s.Memory.SetTurnState(accountID, chatID, ids, state, true)
}

func (s *Service) markConsumed(msg core.IncomingMessage) {
	s.markTurn(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "silent")
}

// judgeSelectiveConditions decides whether a selective-group batch that
// does NOT address the assistant may be answered. Default is no:
//   - no configured conditions -> ignore (no model call)
//   - decision model error -> ignore
//   - anything other than an explicit {"decision":"reply"} -> ignore
//
// The result and reason are written to app_logs.
func (s *Service) judgeSelectiveConditions(ctx context.Context, acct *Account, msgs []core.IncomingMessage, pol chatPolicy) bool {
	last := msgs[len(msgs)-1]
	ids := msgIDsOf(msgs)
	conds := strings.TrimSpace(pol.SelectiveConditions)
	if conds == "" {
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", "not addressed (no @mention, no reply to assistant) and no selective reply conditions configured")
		return false
	}
	var sb strings.Builder
	for _, m := range msgs {
		who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
		if m.IsOperator {
			who += " (operator)"
		}
		fmt.Fprintf(&sb, "%s: %s", who, m.Text)
		if rc := s.judgeReplyContext(m); rc != "" {
			fmt.Fprintf(&sb, " %s", rc)
		}
		if m.Edited {
			sb.WriteString(" [edited]")
		}
		sb.WriteString("\n")
	}
	system := "You decide whether an AI assistant in a selective group chat should respond to messages that do NOT @mention it and do NOT reply to it. " +
		"The administrator configured these conditions for replying:\n" + conds + "\n\n" +
		"Answer reply ONLY when a message in the batch CLEARLY satisfies at least one configured condition. " +
		"If no condition is clearly satisfied, or there is any doubt, answer ignore. " +
		"Human-to-human conversation, banter and status updates are ignore unless a configured condition clearly covers them. " +
		`Output exactly one JSON object and nothing else: {"decision":"reply"|"ignore","reason":"short reason, mention the matched condition"}`
	out, err := s.generateUtility(ctx, acct, system, sb.String())
	if err != nil {
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", "condition judge error: "+err.Error())
		return false
	}
	decision, reason, ok := parseConditionDecision(out)
	if !ok {
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", "condition judge returned a non-explicit answer: "+truncateLog(out, 200))
		return false
	}
	if decision != "reply" {
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", "conditions not satisfied: "+reason)
		return false
	}
	s.logSelective(acct.ID, last.ChatID, ids, "reply", "configured condition satisfied: "+reason)
	return true
}

// parseConditionDecision accepts only an explicit JSON decision of
// "reply" or "ignore" (optionally wrapped in a code fence).
func parseConditionDecision(out string) (decision, reason string, ok bool) {
	t := strings.TrimSpace(out)
	t = strings.TrimPrefix(t, "```json")
	t = strings.TrimPrefix(t, "```")
	t = strings.TrimSuffix(strings.TrimSpace(t), "```")
	t = strings.TrimSpace(t)
	start, end := strings.Index(t, "{"), strings.LastIndex(t, "}")
	if start < 0 || end <= start {
		return "", "", false
	}
	var d struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(t[start:end+1]), &d); err != nil {
		return "", "", false
	}
	switch strings.ToLower(strings.TrimSpace(d.Decision)) {
	case "reply":
		return "reply", d.Reason, true
	case "ignore":
		return "ignore", d.Reason, true
	}
	return "", "", false
}
