package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// SessionMode values returned by the unified context-selection decision call.
const (
	SessionModeReact       = "react"
	SessionModePlanExecute = "plan_execute"
)

// ContextSelectionResult is the structured output of the single decision call
// that combines relevance judgement, context selection, attachment hints, and
// execution mode choice (react vs plan_execute).
type ContextSelectionResult struct {
	ShouldHandle         bool   `json:"should_handle"`
	SelectedMessageIDs   []int  `json:"selected_message_ids"`
	AttachmentsToInspect []int  `json:"attachments_to_inspect"`
	Mode                 string `json:"mode"`
	// DispatchMode is the merged dispatcher verdict (Phase 2 §6.1):
	// "dispatch" runs the restricted foreground dispatcher instead of
	// the direct path. Empty/"direct" keeps existing behavior.
	DispatchMode string `json:"dispatch_mode,omitempty"`
	// ToolCategories hints tool categories for this turn; when present
	// the tool selector narrows deterministically by category instead
	// of spending its own model call (merged judgment, no fixed tax).
	ToolCategories []string `json:"tool_categories,omitempty"`
	TaskSummary    string   `json:"task_summary"`
	// AckText is a short casual first-person opener (in the chat's language
	// and tone) used as the start message of longer sessions.
	AckText  string `json:"ack_text,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Fallback bool   `json:"-"`
}

// contextSelectionTimeout bounds the single context-selection decision call.
var contextSelectionTimeout = 15 * time.Second

// entryHasAttachment reports whether a stored message carries attachment metadata
// (file or image tag, or media path) without downloading anything.
func entryHasAttachment(e memory.Entry) bool {
	if e.MediaPath != "" || e.MediaMIME != "" {
		return true
	}
	return strings.Contains(e.Content, "[檔案附件:") || strings.Contains(e.Content, "[圖片附件:")
}

// gatherContextCandidates pulls the last lookbackN messages plus all messages
// in reply chains referenced by the new batch (up to depth 5, cycle-safe),
// deduplicated and ordered chronologically. Never downloads media.
func (s *Service) gatherContextCandidates(accountID string, chatID int64, batch []core.IncomingMessage, lookbackN int) []memory.Entry {
	if lookbackN <= 0 {
		lookbackN = DefaultLookbackCount
	}
	byTG := map[int]memory.Entry{}
	var noTG []memory.Entry

	addEntry := func(e memory.Entry) {
		if e.TGMsgID > 0 {
			if _, exists := byTG[e.TGMsgID]; !exists {
				byTG[e.TGMsgID] = e
			}
			return
		}
		noTG = append(noTG, e)
	}

	if s.Memory != nil {
		if recent, err := s.Memory.Recent(accountID, chatID, lookbackN); err == nil {
			for _, e := range recent {
				addEntry(e)
			}
		}
	}

	for _, m := range batch {
		if m.MsgID > 0 {
			if _, exists := byTG[m.MsgID]; !exists {
				addEntry(memory.Entry{
					Role:       "user",
					Sender:     m.SenderName,
					SenderID:   m.SenderID,
					Content:    m.Text,
					TGMsgID:    m.MsgID,
					ReplyToID:  m.ReplyToID,
					ReplyQuote: m.ReplyQuote,
					MediaPath:  m.MediaPath,
					MediaMIME:  m.MediaMIME,
				})
			}
		}
	}

	if s.Memory != nil {
		queue := make([]int, 0, len(batch)*2)
		visited := map[int]bool{}
		for _, m := range batch {
			if m.ReplyToID > 0 && !visited[m.ReplyToID] {
				queue = append(queue, m.ReplyToID)
			}
		}
		for _, e := range byTG {
			if e.ReplyToID > 0 && !visited[e.ReplyToID] {
				queue = append(queue, e.ReplyToID)
			}
		}
		for depth := 0; depth < 5 && len(queue) > 0; depth++ {
			var next []int
			for _, id := range queue {
				if id <= 0 || visited[id] {
					continue
				}
				visited[id] = true
				if e, already := byTG[id]; already {
					if e.ReplyToID > 0 && !visited[e.ReplyToID] {
						next = append(next, e.ReplyToID)
					}
					continue
				}
				ref, err := s.Memory.FindByTGMsgID(accountID, chatID, id)
				if err != nil || ref == nil {
					continue
				}
				addEntry(*ref)
				if ref.ReplyToID > 0 && !visited[ref.ReplyToID] {
					next = append(next, ref.ReplyToID)
				}
			}
			queue = next
		}
	}

	out := make([]memory.Entry, 0, len(byTG)+len(noTG))
	for _, e := range byTG {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != 0 && out[j].ID != 0 && out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].TGMsgID < out[j].TGMsgID
	})
	out = append(out, noTG...)
	return out
}

func extractFirstJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	fence := strings.Repeat("`", 3)
	if strings.HasPrefix(s, fence) {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, fence); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return ""
}

// parseContextSelectionJSON parses the decision model's JSON output into a
// ContextSelectionResult. Returns ok=false when the output is invalid or
// missing a relevance decision so callers can fall back safely.
func parseContextSelectionJSON(raw string, validIDs, attachmentIDs map[int]bool) (ContextSelectionResult, bool) {
	obj := extractFirstJSONObject(raw)
	if obj == "" {
		return ContextSelectionResult{}, false
	}
	var probe struct {
		ShouldHandle         *bool    `json:"should_handle"`
		Decision             string   `json:"decision"`
		SelectedMessageIDs   []int    `json:"selected_message_ids"`
		AttachmentsToInspect []int    `json:"attachments_to_inspect"`
		Mode                 string   `json:"mode"`
		DispatchMode         string   `json:"dispatch_mode"`
		ToolCategories       []string `json:"tool_categories"`
		TaskSummary          string   `json:"task_summary"`
		AckText              string   `json:"ack_text"`
		Reason               string   `json:"reason"`
	}
	if err := json.Unmarshal([]byte(obj), &probe); err != nil {
		return ContextSelectionResult{}, false
	}

	var shouldHandle bool
	if probe.ShouldHandle != nil {
		shouldHandle = *probe.ShouldHandle
	} else if d := strings.ToLower(strings.TrimSpace(probe.Decision)); d == "reply" || d == "ignore" {
		shouldHandle = d == "reply"
	} else {
		return ContextSelectionResult{}, false
	}

	mode := SessionModeReact
	switch strings.ToLower(strings.TrimSpace(probe.Mode)) {
	case "plan_execute", "plan-execute", "plan", "plan_exec":
		mode = SessionModePlanExecute
	}

	var selIDs []int
	seenSel := map[int]bool{}
	for _, id := range probe.SelectedMessageIDs {
		if id > 0 && !seenSel[id] && (len(validIDs) == 0 || validIDs[id]) {
			seenSel[id] = true
			selIDs = append(selIDs, id)
		}
	}

	var attIDs []int
	seenAtt := map[int]bool{}
	for _, id := range probe.AttachmentsToInspect {
		if id > 0 && !seenAtt[id] && (len(attachmentIDs) == 0 || attachmentIDs[id]) {
			seenAtt[id] = true
			attIDs = append(attIDs, id)
		}
	}

	dispatchMode := ""
	if strings.ToLower(strings.TrimSpace(probe.DispatchMode)) == "dispatch" {
		dispatchMode = "dispatch"
	}
	var toolCats []string
	seenCat := map[string]bool{}
	for _, c := range probe.ToolCategories {
		c = strings.ToLower(strings.TrimSpace(c))
		switch c {
		case "chat", "telegram", "host", "browser", "cursor", "wallet", "mcp":
			if !seenCat[c] {
				seenCat[c] = true
				toolCats = append(toolCats, c)
			}
		}
	}
	return ContextSelectionResult{
		ShouldHandle:         shouldHandle,
		SelectedMessageIDs:   selIDs,
		AttachmentsToInspect: attIDs,
		Mode:                 mode,
		DispatchMode:         dispatchMode,
		ToolCategories:       toolCats,
		TaskSummary:          strings.TrimSpace(probe.TaskSummary),
		AckText:              sanitizeAckText(probe.AckText),
		Reason:               strings.TrimSpace(probe.Reason),
	}, true
}

func defaultBatchIDs(batch []core.IncomingMessage, candidates []memory.Entry) []int {
	seen := map[int]bool{}
	var ids []int
	for _, m := range batch {
		if m.MsgID > 0 && !seen[m.MsgID] {
			seen[m.MsgID] = true
			ids = append(ids, m.MsgID)
		}
		if m.ReplyToID > 0 && !seen[m.ReplyToID] {
			seen[m.ReplyToID] = true
			ids = append(ids, m.ReplyToID)
		}
	}
	if len(ids) == 0 {
		for _, c := range candidates {
			if c.TGMsgID > 0 && !seen[c.TGMsgID] {
				seen[c.TGMsgID] = true
				ids = append(ids, c.TGMsgID)
			}
		}
	}
	return ids
}

// selectContextAndDecide performs the single unified decision call:
//  1. Gathers last N messages + reply chains + long-term memory + reply strategy.
//  2. Asks the decision/utility model ONCE for should_handle, selected_message_ids,
//     attachments_to_inspect (metadata only, no downloads), mode (react | plan_execute),
//     and task_summary.
//  3. Falls back safely if the model errors or returns invalid output.
func (s *Service) selectContextAndDecide(ctx context.Context, acct *Account, pol chatPolicy, batch []core.IncomingMessage, directlyAddressed bool) (*ContextSelectionResult, []memory.Entry) {
	last := batch[len(batch)-1]
	lookback := pol.LookbackCount
	if lookback <= 0 {
		lookback = DefaultLookbackCount
	}
	candidates := s.gatherContextCandidates(acct.ID, last.ChatID, batch, lookback)

	validIDs := map[int]bool{}
	attachmentIDs := map[int]bool{}
	for _, c := range candidates {
		if c.TGMsgID > 0 {
			validIDs[c.TGMsgID] = true
			if entryHasAttachment(c) {
				attachmentIDs[c.TGMsgID] = true
			}
		}
	}

	fallback := func(shouldHandle bool, reason string) (*ContextSelectionResult, []memory.Entry) {
		return &ContextSelectionResult{
			ShouldHandle:       shouldHandle,
			SelectedMessageIDs: defaultBatchIDs(batch, candidates),
			Mode:               SessionModeReact,
			Reason:             reason,
			Fallback:           true,
		}, candidates
	}

	var sys strings.Builder
	sys.WriteString("You are the chat trigger & context-selection decision model for a Telegram AI assistant.\n")
	sys.WriteString("Given the chat's reply strategy, recent message history (including reply chains and attachment metadata only), long-term memory, and the newly arrived message batch, return ONE strict JSON object with no extra text:\n")
	sys.WriteString(`{"should_handle":true,"selected_message_ids":[1,2],"attachments_to_inspect":[],"mode":"react","dispatch_mode":"direct","tool_categories":["chat"],"task_summary":"簡短任務摘要","ack_text":"好，我看一下","reason":"簡短原因"}` + "\n\n")
	sys.WriteString("Rules:\n")
	sys.WriteString("- should_handle: true only if this batch is relevant to the assistant and requires handling; false for unrelated human chatter.\n")
	if directlyAddressed {
		sys.WriteString("- The batch directly addresses the assistant (@mention, reply to assistant, or button): should_handle MUST be true.\n")
	} else if !pol.Selective {
		sys.WriteString("- This chat is non-selective: should_handle should be true unless messages are completely empty.\n")
	} else if strings.TrimSpace(pol.SelectiveConditions) != "" {
		sys.WriteString("- This is a selective group chat. The admin configured these conditions for replying when not directly addressed:\n")
		sys.WriteString(strings.TrimSpace(pol.SelectiveConditions) + "\n")
		sys.WriteString("- Only set should_handle=true if the new messages clearly satisfy one of the configured conditions; otherwise set should_handle=false.\n")
	} else {
		sys.WriteString("- This is a selective chat. Default to should_handle=false when in doubt; do not chime in on unrelated human-to-human chatter.\n")
	}
	if strings.TrimSpace(pol.Rules) != "" {
		sys.WriteString("- Chat reply strategy / rules:\n" + strings.TrimSpace(pol.Rules) + "\n")
	}
	sys.WriteString("- selected_message_ids: pick only the msg_ids from the candidate messages actually needed as context for this task.\n")
	sys.WriteString("- If the new batch references an ongoing/paused task or a previously delivered document (by name or implicitly), selected_message_ids MUST include the candidate messages that opened that task, delivered that document, or last updated its list/chapters/lines, even if they are not the most recent messages.\n")
	sys.WriteString("- attachments_to_inspect: list msg_ids of attachments (files/images) that the session may need to download and read (do NOT assume their contents).\n")
	sys.WriteString("- mode: choose \"react\" for quick/simple questions or single-step lookups; choose \"plan_execute\" for multi-step investigations, debugging, cross-checking multiple sources, or tasks expected to take a while.\n")
	sys.WriteString("- dispatch_mode: \"dispatch\" only when the request is explicitly long-running/background work the user does not need answered inline (research, monitoring, batch processing, 做完告訴我）; otherwise \"direct\". When in doubt choose \"direct\".\n")
	sys.WriteString("- tool_categories: tool categories this turn likely needs, from [chat, telegram, host, browser, cursor, wallet, mcp]; chat is always included. Omit or use [\"chat\"] for pure conversation.\n")
	sys.WriteString("- task_summary: short Traditional Chinese (Taiwan) summary (<= 30 chars) of what needs to be done.\n")
	sys.WriteString("- ack_text: a short casual first-person sentence (<= 25 chars) the assistant would type to acknowledge the request before starting a longer task, in the same language and tone the chat uses (usually Traditional Chinese, Taiwan), like a real person typing in Telegram. Examples: 「好，我重開一下 SurferCloud 的登入頁」「好，我看一下」「等我一下，我來弄」. No emoji, no status symbols, no prefixes like 「開始處理：」, no markdown.\n")

	var user strings.Builder
	user.WriteString("[聊天室資訊]\n")
	fmt.Fprintf(&user, "chat_type=%s selective=%v sampling_mode=%s directly_addressed=%v\n\n",
		last.ChatType, pol.Selective, pol.SamplingMode, directlyAddressed)

	elider := s.newHistoryElider(acct.ID, last.ChatID, last.ChatType, "context-select")
	if len(candidates) > 0 {
		user.WriteString("[候選歷史訊息（含回覆鏈與附件中繼資料）]\n")
		for _, c := range candidates {
			who := c.Sender
			if c.Role == "assistant" {
				who = "assistant"
			} else {
				who = s.speakerName(acct.ID, c.SenderID, c.Sender)
				if acct.OperatorUserID != 0 && c.SenderID == acct.OperatorUserID {
					who += " (operator)"
				}
			}
			line := fmt.Sprintf("msg_id=%d [%s]: %s", c.TGMsgID, who, truncateRunes(elider.elide(strings.TrimSpace(c.Content)), 420))
			if c.ReplyToID > 0 {
				line += fmt.Sprintf(" [reply_to=%d]", c.ReplyToID)
			}
			if c.MediaPath != "" || c.MediaMIME != "" {
				line += fmt.Sprintf(" [media_mime=%s]", c.MediaMIME)
			}
			user.WriteString(line + "\n")
		}
		user.WriteString("\n")
	}

	user.WriteString("[本次觸發的新訊息]\n")
	for _, m := range batch {
		who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
		if m.IsOperator {
			who += " (operator)"
		}
		fmt.Fprintf(&user, "msg_id=%d %s: %s", m.MsgID, who, strings.TrimSpace(m.Text))
		if rc := s.judgeReplyContext(m); rc != "" {
			fmt.Fprintf(&user, " %s", rc)
		}
		user.WriteString("\n")
	}

	if s.Memory != nil {
		// G5: the selection judge gets the same injection plan as
		// the main turn; format rules are irrelevant to judging and
		// must not leak back through this side path.
		plan := classifyTask(turnQueryText(last, batch))
		if mems := s.prefixMemories(acct, last.ChatID, last.ChatType); len(mems) > 0 {
			user.WriteString("\n[現行規則與長期記憶（優先於舊值）]\n")
			shown := 0
			for _, m := range mems {
				if shown >= 8 {
					break
				}
				if !plan.injectFormat && classifyRule(m).format {
					continue
				}
				user.WriteString("- " + truncateRunes(memoryLine(m), 160) + "\n")
				shown++
			}
		}
		if rb := s.retrievedMemoryBlockPlan(ctx, acct, last.ChatID, last.ChatType, turnQueryText(last, batch), plan); rb != "" {
			user.WriteString("\n" + truncateRunes(rb, 800) + "\n")
		}
	}

	dctx, cancel := context.WithTimeout(ctx, contextSelectionTimeout)
	defer cancel()
	raw, err := s.generateUtility(dctx, acct, sys.String(), user.String())
	if err != nil {
		if directlyAddressed || !pol.Selective {
			return fallback(true, "decision_error_fallback_handle")
		}
		return fallback(false, "decision_error_fallback_ignore")
	}

	parsed, ok := parseContextSelectionJSON(raw, validIDs, attachmentIDs)
	if !ok {
		low := strings.TrimSpace(strings.ToLower(raw))
		if !directlyAddressed && pol.Selective {
			if low == "ignore" || strings.HasPrefix(low, "react:") {
				return fallback(false, "legacy_ignore")
			}
			return fallback(false, "invalid_json_fallback_ignore")
		}
		return fallback(true, "invalid_json_fallback_handle")
	}

	if directlyAddressed || !pol.Selective {
		parsed.ShouldHandle = true
	}
	if parsed.ShouldHandle && len(parsed.SelectedMessageIDs) == 0 {
		parsed.SelectedMessageIDs = defaultBatchIDs(batch, candidates)
	}
	return &parsed, candidates
}

// formatSelectedContextHint builds a compact tail-context hint for the running
// session with the chosen task summary, relevant context messages, and
// attachment metadata hints (files are downloaded on demand inside the session).
func (s *Service) formatSelectedContextHint(acct *Account, sel *ContextSelectionResult, candidates []memory.Entry) string {
	if sel == nil || sel.Fallback {
		return ""
	}
	var parts []string
	if sel.TaskSummary != "" {
		parts = append(parts, "任務摘要："+sel.TaskSummary)
	}
	if len(sel.SelectedMessageIDs) > 0 {
		byID := map[int]memory.Entry{}
		for _, c := range candidates {
			if c.TGMsgID > 0 {
				byID[c.TGMsgID] = c
			}
		}
		var refs []string
		for _, id := range sel.SelectedMessageIDs {
			if e, ok := byID[id]; ok {
				who := e.Sender
				if e.Role == "assistant" {
					who = "assistant"
				} else {
					who = s.speakerName(acct.ID, e.SenderID, e.Sender)
				}
				refs = append(refs, fmt.Sprintf("msg_id=%d [%s]: %s", id, who, truncateRunes(strings.TrimSpace(e.Content), 180)))
			}
		}
		if len(refs) > 0 {
			parts = append(parts, "已挑選的關鍵上下文訊息：\n- "+strings.Join(refs, "\n- "))
		}
	}
	if len(sel.AttachmentsToInspect) > 0 {
		var ids []string
		for _, id := range sel.AttachmentsToInspect {
			ids = append(ids, fmt.Sprintf("msg_id=%d", id))
		}
		parts = append(parts, "可能需要檢視的附件（尚未下載，需要時再呼叫 tg_download_media 下載讀取）："+strings.Join(ids, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[上下文挑選結果]\n" + strings.Join(parts, "\n")
}
