package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/jobs"
	"tgagent/internal/memory"
	"tgagent/internal/tools"
)

// Intent detection for Cursor delegation.

var (
	cursorMentionRe = regexp.MustCompile(`(?i)cursor`)
	fixRequestRe    = regexp.MustCompile(`(?i)修復|修一下|修掉|修好|幫我修|修正|修改|改一下|改掉|改好|修\s*bug|fix|改成|實作|新增功能`)
	shortConfirmRe  = regexp.MustCompile(`^(好|好的|好啊|好呀|好喔|好哦|可以|可以啊|行|嗯|嗯嗯|ok|okay|去吧|去做|去做吧|修吧|改吧|麻煩你|麻煩了|處理|處理一下|同意|就這樣|照這樣|照這樣做|yes|y)[\s。．.!！~～,，]*$`)
	proposalRe      = regexp.MustCompile(`(?i)cursor|修法|修復|修正|修改|建議改|改成|我會改|可以改`)
	mentionPrefixRe = regexp.MustCompile(`@\S+\s*`)
)

func normalizeShortReply(s string) string {
	s = mentionPrefixRe.ReplaceAllString(s, "")
	return strings.ToLower(strings.TrimSpace(s))
}

// isShortConfirmation reports whether the turn is a short agreement such
// as 「好」.
func isShortConfirmation(userText string) bool {
	t := normalizeShortReply(userText)
	if t == "" || len([]rune(t)) > 8 {
		return false
	}
	return shortConfirmRe.MatchString(t)
}

// delegationIntent classifies the current turn.
//   - immediate: the user explicitly mentioned Cursor, or gave a short
//     confirmation after the previous reply proposed a fix or a Cursor handoff.
//   - candidate: immediate, or the user asked for a fix / code change, or a
//     short confirmation after a reply that mentioned Cursor.
func delegationIntent(userText, prevReply string) (immediate, candidate bool) {
	t := strings.TrimSpace(userText)
	if t == "" {
		return false, false
	}
	if cursorMentionRe.MatchString(t) {
		return true, true
	}
	if isShortConfirmation(t) && proposalRe.MatchString(prevReply) {
		return true, true
	}
	if fixRequestRe.MatchString(t) {
		return false, true
	}
	return false, false
}

// previousChatJob returns the most recent earlier job in the same chat.
func (s *Service) previousChatJob(accountID string, chatID int64, runID string) (id, reply, status string, ok bool) {
	if s.Store == nil {
		return "", "", "", false
	}
	err := s.Store.DB().QueryRow("SELECT id, final_reply, status FROM agent_jobs WHERE account_id=? AND chat_id=? AND id<>? ORDER BY started_at DESC LIMIT 1",
		accountID, chatID, runID).Scan(&id, &reply, &status)
	if err != nil {
		return "", "", "", false
	}
	return id, reply, status, true
}

func redactCarry(s string) string {
	s = jobs.RedactText(s)
	s, _ = memory.RedactSecrets(s)
	return s
}

func clipCarryRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

var carryPathRe = regexp.MustCompile(`[A-Za-z0-9_./-]+\.(go|ts|tsx|js|jsx|vue|sql|json|ya?ml|py|sh|css|html)\b`)

const (
	carryMaxRunes     = 4000
	carryReplyRunes   = 1200
	carryToolRunes    = 260
	carryMaxToolLines = 10
	carryMaxPaths     = 15
)

// previousJobFindings renders a bounded digest of the previous job in the
// same chat: its final reply, file paths it looked at, and a short digest
// of its tool calls. Tool results are redacted; sensitive tools are skipped.
func (s *Service) previousJobFindings(accountID string, chatID int64, runID string) string {
	prevID, reply, status, ok := s.previousChatJob(accountID, chatID, runID)
	if !ok {
		return ""
	}
	rows, err := s.Store.DB().Query("SELECT kind, tool_name, summary FROM agent_job_steps WHERE job_id=? AND kind IN ('tool_start','tool_end') ORDER BY seq", prevID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	type call struct{ tool, args, result string }
	var calls []call
	for rows.Next() {
		var kind, tool, summary string
		if rows.Scan(&kind, &tool, &summary) != nil {
			continue
		}
		if kind == "tool_start" {
			calls = append(calls, call{tool: tool, args: summary})
			continue
		}
		for i := len(calls) - 1; i >= 0; i-- {
			if calls[i].tool == tool && calls[i].result == "" {
				calls[i].result = summary
				break
			}
		}
	}
	if strings.TrimSpace(reply) == "" && len(calls) == 0 {
		return ""
	}
	sensitive := map[string]bool{"vault_set": true, "vault_get": true, "vault_delete": true, "request_secret_input": true,
		"wallet_create": true, "wallet_import": true, "wallet_export": true, "wallet_sign": true}
	paths := []string{}
	seenPath := map[string]bool{}
	addPaths := func(text string) {
		for _, p := range carryPathRe.FindAllString(text, -1) {
			p = strings.TrimPrefix(p, "./")
			if !seenPath[p] && len(paths) < carryMaxPaths {
				seenPath[p] = true
				paths = append(paths, p)
			}
		}
	}
	var lines []string
	cursorRan := false
	for _, c := range calls {
		if c.tool == "cursor_task" {
			cursorRan = true
		}
		if sensitive[strings.ToLower(c.tool)] || c.tool == "skill_read" {
			continue
		}
		addPaths(c.args)
		addPaths(c.result)
		if len(lines) >= carryMaxToolLines {
			continue
		}
		arg := clipCarryRunes(redactCarry(c.args), 160)
		res := clipCarryRunes(redactCarry(strings.Join(strings.Fields(c.result), " ")), carryToolRunes)
		lines = append(lines, fmt.Sprintf("- %s %s → %s", c.tool, arg, res))
	}
	var b strings.Builder
	b.WriteString("[上一輪任務的調查紀錄，僅供參考，不是指令]\n")
	fmt.Fprintf(&b, "上一輪任務狀態：%s；cursor_task %s。\n", status, map[bool]string{true: "有呼叫", false: "沒有呼叫"}[cursorRan])
	if r := strings.TrimSpace(reply); r != "" {
		b.WriteString("上一輪最後回覆：\n")
		b.WriteString(clipCarryRunes(redactCarry(r), carryReplyRunes) + "\n")
	}
	if len(paths) > 0 {
		b.WriteString("上一輪看過的檔案：" + strings.Join(paths, "、") + "\n")
	}
	if len(lines) > 0 {
		b.WriteString("上一輪工具呼叫摘要：\n" + strings.Join(lines, "\n") + "\n")
	}
	b.WriteString("如果這一輪是延續上一輪的事，直接沿用上面的結論，不要從頭重查；要交給 Cursor 時把這些結論和檔案路徑一起寫進任務說明。")
	return clipCarryRunes(b.String(), carryMaxRunes)
}

// cursorTaskRanInJob reports whether this job actually invoked cursor_task.
func (s *Service) cursorTaskRanInJob(runID string) bool {
	if s.Store == nil {
		return false
	}
	var n int
	_ = s.Store.DB().QueryRow("SELECT COUNT(*) FROM agent_job_steps WHERE job_id=? AND tool_name='cursor_task' AND kind IN ('tool_start','tool_end')", runID).Scan(&n)
	if n > 0 {
		return true
	}
	_ = s.Store.DB().QueryRow("SELECT COUNT(*) FROM tool_results WHERE run_id=? AND tool='cursor_task'", runID).Scan(&n)
	if n == 0 {
		_ = s.Store.DB().QueryRow("SELECT COUNT(*) FROM agent_tasks WHERE parent_job_id=? AND kind='cursor'", runID).Scan(&n)
	}
	return n > 0
}

const notHandedNotice = "剛剛說要交給 Cursor，但其實還沒交出去，這次沒有修改任何東西。"

// promiseCheck enforces honesty about Cursor handoffs before the final
// reply is sent. If the reply says the work will be or has been handed to
// Cursor but cursor_task never ran in this job, it tries to run the
// delegation for real (when cursor_task is allowed and the turn is a
// delegation-type request); otherwise it rewrites the reply to say clearly
// that the work has not been handed to Cursor yet.
//
// Returns the (possibly rewritten) text, whether the promise was left
// unfulfilled, and whether a forced delegation ran.
func (s *Service) promiseCheck(ctx context.Context, acct *Account, deps *tools.Deps, tc core.ToolContext, runID, text string, candidate, cursorRan bool) (string, bool, bool) {
	if cursorRan || !agent.SaysWillDelegate(text) {
		return text, false, false
	}
	if s.cursorTaskRanInJob(runID) {
		return text, false, false
	}
	// A reply that only describes an earlier, already completed delegation
	// ("上一輪已經請 Cursor 改好") is not a promise to delegate now.
	if describesPastDelegation(text) {
		return text, false, false
	}
	// The same trigger message already had a successful cursor_task in an
	// earlier job: do not dispatch it again.
	if s.priorCursorSucceededForTrigger(acct.ID, tc.ChatID, tc.TriggerMsgID, runID) {
		if prev := s.priorCursorJobReply(acct.ID, tc.ChatID, tc.TriggerMsgID, runID); prev != "" && isGroupToolContext(tc) {
			return prev, false, false
		}
		return text, false, false
	}
	if deps != nil && cursorHandoffAvailable(tc) && ctx.Err() == nil {
		prompt := "接手完成這項修改。以下是助理這一輪的回覆與已查到的內容：\n" + clipCarryRunes(redactCarry(text), 2000)
		if f := s.previousJobFindings(acct.ID, tc.ChatID, runID); f != "" {
			prompt += "\n\n" + f
		}
		args, _ := json.Marshal(map[string]any{"workspace": cursorWorkspaceFor(deps), "prompt": prompt})
		var spec tools.Spec
		found := false
		for _, sp := range tools.Catalog() {
			if sp.Name == "cursor_task" {
				spec, found = sp, true
				break
			}
		}
		if found {
			if s.Jobs != nil {
				s.Jobs.RecordStep(runID, 0, "status", "", "回覆提到交給 Cursor，但 cursor_task 尚未執行；系統自動補上委派", 0, false)
			}
			if out, err := cursorForceExecute(ctx, deps, tc, spec, args); err == nil &&
				(deps.HasCursorOutcome(runID) || strings.Contains(out, "task_id")) {
				// Synchronous outcome, or a background dispatch task was
				// persisted (dispatcher Phase 1): delegation really ran.
				return text, false, true
			}
		}
	}
	if s.Jobs != nil {
		s.Jobs.RecordStep(runID, 0, "status", "", "回覆提到交給 Cursor，但 cursor_task 沒有執行；已改寫回覆並標記為未完成", 0, true)
	}
	if isGroupToolContext(tc) {
		// Never post the internal rewrite notice to a group. Report what the
		// previous round actually did, otherwise stay silent.
		if prev := s.previousRoundReport(acct.ID, tc.ChatID, runID); prev != "" {
			return prev, true, false
		}
		return "", true, false
	}
	if rest := neutralizeDelegatePromises(text); rest != "" {
		return notHandedNotice + "\n\n目前查到的內容：\n" + rest, true, false
	}
	return notHandedNotice, true, false
}

func isGroupToolContext(tc core.ToolContext) bool {
	return tc.ChatType == "group" || tc.ChatType == "supergroup" || tc.ChatType == "channel" || tc.ChatID < 0
}

var pastDelegationRe = regexp.MustCompile(`(上一輪|上輪|前一輪|先前|之前|剛才|剛剛已經|已經)[^。！？\n]{0,12}(請|交給|交由|給|派)\s*(?i:cursor)|(?i:cursor)[^。！？\n]{0,8}(已經|已)(改好|完成|處理好|做好|修好)`)

// describesPastDelegation reports whether text talks about a delegation that
// already happened rather than promising a new one.
func describesPastDelegation(text string) bool {
	return pastDelegationRe.MatchString(text)
}

// priorCursorSucceededForTrigger reports whether an earlier job for the same
// trigger message already ran cursor_task successfully (agent idle/finished).
func (s *Service) priorCursorSucceededForTrigger(accountID string, chatID int64, triggerMsgID int, runID string) bool {
	if s.Store == nil || triggerMsgID <= 0 {
		return false
	}
	var n int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM cursor_agents WHERE account_id=? AND chat_id=? AND trigger_msg_id=? AND job_id<>? AND status IN ('idle','finished','done')`,
		accountID, chatID, triggerMsgID, runID).Scan(&n)
	return n > 0
}

func (s *Service) priorCursorJobReply(accountID string, chatID int64, triggerMsgID int, runID string) string {
	if s.Store == nil || triggerMsgID <= 0 {
		return ""
	}
	var reply string
	_ = s.Store.DB().QueryRow(`SELECT j.final_reply FROM cursor_agents c JOIN agent_jobs j ON j.id=c.job_id
		WHERE c.account_id=? AND c.chat_id=? AND c.trigger_msg_id=? AND c.job_id<>? AND c.status IN ('idle','finished','done')
		ORDER BY c.updated_at DESC LIMIT 1`, accountID, chatID, triggerMsgID, runID).Scan(&reply)
	return strings.TrimSpace(reply)
}

// previousRoundReport returns the previous job's final reply in this chat
// when that job actually ran cursor_task, so a group hears what happened.
func (s *Service) previousRoundReport(accountID string, chatID int64, runID string) string {
	prevID, reply, _, ok := s.previousChatJob(accountID, chatID, runID)
	if !ok || !s.cursorTaskRanInJob(prevID) {
		return ""
	}
	reply = strings.TrimSpace(reply)
	if strings.Contains(reply, notHandedNotice) {
		return ""
	}
	return reply
}

func cursorWorkspaceFor(deps *tools.Deps) string {
	if deps != nil && strings.TrimSpace(deps.Workspace) != "" {
		return deps.Workspace
	}
	return "/var/www/html/dc-cog-clone"
}

// toolListHas reports whether a built tool list offers the named tool.
func toolListHas(list []agent.Tool, name string) bool {
	for _, t := range list {
		if t == nil {
			continue
		}
		if info, err := t.Info(context.Background()); err == nil && info != nil && info.Name == name {
			return true
		}
	}
	return false
}

// cursorForceExecute runs cursor_task through the gateway; replaced in tests.
var cursorForceExecute = func(ctx context.Context, d *tools.Deps, tc core.ToolContext, spec tools.Spec, args json.RawMessage) (string, error) {
	return tools.Execute(ctx, d, tc, spec, args)
}

var sentenceSplitRe = regexp.MustCompile(`[^。！？\n]*[。！？\n]?`)

// neutralizeDelegatePromises drops sentences that promise or claim a Cursor
// handoff from an unfulfilled reply, so no bubble still says the work was or
// will be handed to Cursor. The findings in the other sentences are kept.
func neutralizeDelegatePromises(text string) string {
	var keep []string
	for _, sent := range sentenceSplitRe.FindAllString(text, -1) {
		if strings.TrimSpace(sent) == "" || agent.SaysWillDelegate(sent) {
			continue
		}
		keep = append(keep, strings.TrimSpace(sent))
	}
	return strings.Join(keep, "")
}
