package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/decision"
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
	if reply, handled := s.judgeSelectiveConditionsDecision(ctx, acct, last.ChatID, ids, sb.String(), conds); handled {
		return reply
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


const selectiveSpecificPersonMaxProb = 0.4

// judgeSelectiveConditionsDecision evaluates each configured condition line
// plus a specific-person gate using the configured decision model.
// Returns (reply, true) when the decision model handled the batch, or
// (false, false) when disabled or errored so the caller falls back to the
// existing utility-model judge.
func (s *Service) judgeSelectiveConditionsDecision(ctx context.Context, acct *Account, chatID int64, ids []int, batchText, conds string) (reply bool, handled bool) {
	dec := s.decisionService()
	if dec == nil {
		return false, false
	}
	cfg := dec.Config()
	if dec.Override == nil && (cfg.Provider == decision.ProviderOff || !cfg.SelectiveReply) {
		return false, false
	}
	if dec.Override != nil && !cfg.SelectiveReply {
		return false, false
	}
	var condLines []string
	for _, raw := range strings.Split(conds, "\n") {
		if line := strings.TrimSpace(raw); line != "" {
			condLines = append(condLines, line)
		}
	}
	if len(condLines) == 0 {
		return false, false
	}
	qs := make(map[string]decision.Question, len(condLines)+1)
	for i, line := range condLines {
		qs[fmt.Sprintf("cond_%d", i+1)] = decision.Question{
			Type:         "noul",
			Instructions: fmt.Sprintf("這批群組訊息是否明確符合以下允許助理回覆的條件：「%s」？", line),
			NoulCriteria: &decision.NoulCriteria{
				True:  "訊息明確符合此條件，屬於應該由助理回覆的情況",
				False: "不符合此條件，或只是人類間的閒聊、簡短附和、一般狀態更新，或有疑慮",
			},
		}
	}
	qs["specific_person"] = decision.Question{
		Type:         "noul",
		Instructions: "這批群組訊息是否正在明確詢問、呼叫或指派給群組裡的某位特定真人（而不是公開詢問整個群組或回報給大家）？",
		NoulCriteria: &decision.NoulCriteria{
			True:  "訊息點名、回覆或指派給某位特定成員",
			False: "沒有指定特定真人，而是向全群提問、回報異常或詢問系統功能",
		},
	}
	resp, err := dec.Decide(ctx, decision.Request{
		State:     "群組聊天訊息：\n" + batchText + "\n已設定的回覆條件：\n" + conds,
		Questions: qs,
	})
	if err != nil {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, fmt.Sprintf("selective_decision: decision provider=%s failed (%v), falling back to utility judge", cfg.Provider, err))
		}
		return false, false
	}
	maxProb := -1.0
	bestIdx := 0
	for i := range condLines {
		if ans, ok := resp.Answers[fmt.Sprintf("cond_%d", i+1)]; ok && ans.Noul > maxProb {
			maxProb = ans.Noul
			bestIdx = i + 1
		}
	}
	personAns, hasPerson := resp.Answers["specific_person"]
	if maxProb < 0 || !hasPerson {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, fmt.Sprintf("selective_decision: decision provider=%s returned incomplete answers, falling back", resp.Provider))
		}
		return false, false
	}
	shouldReply := maxProb >= cfg.ReplyThreshold && personAns.Noul < selectiveSpecificPersonMaxProb
	decisionLabel := "ignore"
	if shouldReply {
		decisionLabel = "reply"
	}
	s.logSelective(acct.ID, chatID, ids, decisionLabel, fmt.Sprintf(
		"decision provider=%s model=%s max_cond=%.3f (cond#%d, thresh=%.2f) specific_person=%.3f (<%.2f)",
		resp.Provider, resp.Model, maxProb, bestIdx, cfg.ReplyThreshold, personAns.Noul, selectiveSpecificPersonMaxProb))
	return shouldReply, true
}
