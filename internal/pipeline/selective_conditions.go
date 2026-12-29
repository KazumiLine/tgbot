package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/decision"
)

const (
	selectiveRecentWindow  = 60 * time.Second
	selectiveRecentMaxMsgs = 6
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

func parseMemoryTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// selectiveRecentContext returns recent group messages within the last ~60s
// excluding messages already present in msgs, so debounce splits (e.g. an
// image followed by text or an @mention followed by an anomaly report) are
// evaluated with their immediate conversational context.
func (s *Service) selectiveRecentContext(acct *Account, chatID int64, msgs []core.IncomingMessage, now time.Time) string {
	if s.Memory == nil || acct == nil {
		return ""
	}
	recent, err := s.Memory.Recent(acct.ID, chatID, 12)
	if err != nil || len(recent) == 0 {
		return ""
	}
	batchIDs := make(map[int]bool, len(msgs))
	for _, m := range msgs {
		if m.MsgID > 0 {
			batchIDs[m.MsgID] = true
		}
	}
	var lines []string
	for _, e := range recent {
		if e.TGMsgID > 0 && batchIDs[e.TGMsgID] {
			continue
		}
		text := strings.TrimSpace(e.Content)
		if text == "" {
			continue
		}
		if t, ok := parseMemoryTime(e.CreatedAt); ok {
			if age := now.Sub(t); age > selectiveRecentWindow || age < -5*time.Second {
				continue
			}
		}
		var who string
		if e.Role == "assistant" {
			who = acct.Name + " (assistant)"
		} else {
			who = s.speakerName(acct.ID, e.SenderID, e.Sender)
			if acct.OperatorUserID != 0 && e.SenderID == acct.OperatorUserID {
				who += " (operator)"
			}
		}
		lines = append(lines, fmt.Sprintf("%s: %s", who, text))
	}
	if len(lines) > selectiveRecentMaxMsgs {
		lines = lines[len(lines)-selectiveRecentMaxMsgs:]
	}
	return strings.Join(lines, "\n")
}

func (s *Service) operatorIdentity(acct *Account) (displayName, username string) {
	if s.Memory == nil || acct == nil || acct.OperatorUserID == 0 {
		return "", ""
	}
	p, err := s.Memory.GetPerson(acct.ID, acct.OperatorUserID)
	if err != nil || p == nil {
		return "", ""
	}
	return strings.TrimSpace(p.DisplayName), strings.TrimPrefix(strings.TrimSpace(p.Username), "@")
}

func formatOperatorSelectiveNote(opName, opUser string) string {
	switch {
	case opName != "" && opUser != "":
		return fmt.Sprintf(
			"群組系統管理員（本助理的操作者）為：%s（@%s）。成員回報系統異常、故障或請排查時順便 @%s，屬於回報系統問題，助理可以直接協助排查回覆，不算指派給無關真人。",
			opName, opUser, opUser)
	case opUser != "":
		return fmt.Sprintf(
			"群組系統管理員（本助理的操作者）帳號為 @%s。成員回報系統異常、故障或請排查時順便 @%s，屬於回報系統問題，助理可以直接協助排查回覆，不算指派給無關真人。",
			opUser, opUser)
	case opName != "":
		return fmt.Sprintf(
			"群組系統管理員（本助理的操作者）為：%s。成員回報系統異常、故障或請排查時順便提及或點名系統管理員，屬於回報系統問題，助理可以直接協助排查回覆，不算指派給無關真人。",
			opName)
	default:
		return "成員回報系統異常、故障或請排查時順便點名系統管理員（operator），屬於回報系統問題，助理可以直接協助排查回覆，不算指派給無關真人。"
	}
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
	batchText := strings.TrimRight(sb.String(), "\n")
	recentCtx := s.selectiveRecentContext(acct, last.ChatID, msgs, time.Now())
	opName, opUser := s.operatorIdentity(acct)

	if reply, handled := s.judgeSelectiveConditionsDecision(ctx, acct, last.ChatID, ids, batchText, recentCtx, opName, opUser, conds); handled {
		return reply
	}
	system := "You decide whether an AI assistant in a selective group chat should respond to messages that do NOT @mention it and do NOT reply to it. " +
		"The administrator configured these conditions for replying:\n" + conds + "\n\n" +
		formatOperatorSelectiveNote(opName, opUser) + "\n\n" +
		"Answer reply ONLY when a message in the current batch CLEARLY satisfies at least one configured condition. " +
		"If no condition is clearly satisfied, or there is any doubt, answer ignore. " +
		"Human-to-human conversation, banter and status updates are ignore unless a configured condition clearly covers them. " +
		`Output exactly one JSON object and nothing else: {"decision":"reply"|"ignore","reason":"short reason, mention the matched condition"}`
	userInput := batchText
	if recentCtx != "" {
		userInput = "【近 60 秒群組前文（僅供脈絡參考，非本批新訊息）】\n" + recentCtx + "\n\n【本批新訊息】\n" + batchText
	}
	out, err := s.generateUtility(ctx, acct, system, userInput)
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
func (s *Service) judgeSelectiveConditionsDecision(ctx context.Context, acct *Account, chatID int64, ids []int, batchText, recentCtx, opName, opUser, conds string) (reply bool, handled bool) {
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

	opRef := "系統管理員"
	if opUser != "" {
		opRef = "@" + opUser + "（系統管理員）"
	}

	qs := make(map[string]decision.Question, len(condLines)+1)
	for i, line := range condLines {
		qs[fmt.Sprintf("cond_%d", i+1)] = decision.Question{
			Type: "noul",
			Instructions: fmt.Sprintf(
				"【本批新訊息】（可參考前文脈絡）是否符合以下允許助理回覆的條件：「%s」？（只判斷本批新訊息本身是否需要助理回覆；若是回報系統異常、無法操作、結果錯誤或詢問系統/服務狀態，就算同時點名 %s 也算符合。）",
				line, opRef),
			NoulCriteria: &decision.NoulCriteria{
				True:  "本批新訊息明確在回報系統異常、故障、無法操作、結果不一致、請排查問題、詢問系統或服務運作狀態，或提出功能修改/維護需求",
				False: "只是閒聊、附和（如「好」「👌」）、催進度（如「目前進度如何」）、只有 @點名沒有問題內容、純圖片無文字說明，或操作者自己說「我看一下」在向他人確認細節",
			},
		}
	}
	qs["specific_person"] = decision.Question{
		Type: "noul",
		Instructions: fmt.Sprintf(
			"【本批新訊息】是否正在點名或指派給特定真人進行一般對話、催進度或交辦私事（而非回報系統異常/請排查系統問題）？注意：如果訊息是在回報系統異常、BUG 或請排查系統問題，即使同時點名 %s，仍應判為 False。",
			opRef),
		NoulCriteria: &decision.NoulCriteria{
			True:  "單純點名特定真人（如只發 @某人、催問進度、或點名非管理員同事）且沒有在回報系統異常或請排查系統問題",
			False: "沒有指定特定真人，或正在回報系統異常/請排查系統問題（即使同時點名了系統管理員）",
		},
	}

	var stateParts []string
	stateParts = append(stateParts, formatOperatorSelectiveNote(opName, opUser))
	if recentCtx != "" {
		stateParts = append(stateParts, "【近 60 秒群組前文（僅供脈絡參考，非本批新訊息）】\n"+recentCtx)
	}
	stateParts = append(stateParts, "【本批新訊息】\n"+batchText)
	stateParts = append(stateParts, "【已設定的回覆條件】\n"+conds)

	resp, err := dec.Decide(ctx, decision.Request{
		State:     strings.Join(stateParts, "\n\n"),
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
