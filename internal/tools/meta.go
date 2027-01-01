package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// Meta tools: skills, deferred tool discovery/execution,
// ask-the-operator, masked-result readback, bot handoff.

func metaSpecs() []Spec {
	return []Spec{skillReadSpec(), searchToolsSpec(), callToolSpec(),
		askPersonSpec(), toolResultReadSpec(), messageBotSpec()}
}

func skillReadSpec() Spec {
	return Spec{Name: "skill_read", Category: CatChat, ReadOnly: true,
		Desc:   "Read the full text of an enabled skill by name (skill summaries are in the system prompt; read the full text before following a skill)",
		Schema: objSchema(`"name":`+strProp("skill name"), "name"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			if d.Store == nil {
				return "", fmt.Errorf("skills unavailable (no store)")
			}
			name := argStr(args, "name")
			var content string
			err := d.Store.DB().QueryRow(`SELECT content FROM skills
				WHERE account_id=? AND name=? AND enabled=1`, tc.AccountID, name).Scan(&content)
			if err == sql.ErrNoRows {
				var names []string
				rows, qerr := d.Store.DB().Query(`SELECT name FROM skills WHERE account_id=? AND enabled=1 ORDER BY name`, tc.AccountID)
				if qerr == nil {
					defer rows.Close()
					for rows.Next() {
						var n string
						if rows.Scan(&n) == nil {
							names = append(names, n)
						}
					}
				}
				return "", fmt.Errorf("skill %q not found or disabled; enabled skills: %s",
					name, strings.Join(names, ", "))
			}
			if err != nil {
				return "", err
			}
			return content, nil
		}}
}

func searchToolsSpec() Spec {
	return Spec{Name: "search_tools", Category: CatChat, ReadOnly: true,
		Desc:   "Search the catalog of tools that are not loaded in this run by keyword; returns name, description and parameter schema. Call a found tool via call_tool",
		Schema: objSchema(`"query":`+strProp("keywords, e.g. 'wallet balance' or 'browser click'"), "query"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			catalog, loaded := d.catalogFor(tc)
			var unloaded []Spec
			for _, spec := range catalog {
				if !loaded[spec.Name] {
					unloaded = append(unloaded, spec)
				}
			}
			query := argStr(args, "query")
			matches := keywordMatch(query, unloaded)
			if strings.TrimSpace(query) == "" {
				matches = unloaded
			}
			if len(matches) > 20 {
				matches = matches[:20]
			}
			type entry struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters,omitempty"`
			}
			out := make([]entry, 0, len(matches))
			for _, spec := range matches {
				e := entry{Name: spec.Name, Description: spec.Desc}
				if spec.Schema != "" && json.Valid([]byte(spec.Schema)) {
					e.Parameters = json.RawMessage(spec.Schema)
				}
				out = append(out, e)
			}
			if loadedHint := loadedToolHint(query, catalog, loaded); loadedHint != "" && len(out) > 0 {
				body, _ := jsonOut(out)
				return loadedHint + "\nOther unloaded tools matching this query:\n" + body, nil
			}
			if len(out) == 0 {
				// Say explicitly whether the query names a tool that is
				// already loaded, or no such tool is available at all, so the
				// model does not keep searching or invent calls.
				var loadedSpecs []Spec
				for _, spec := range catalog {
					if loaded[spec.Name] {
						loadedSpecs = append(loadedSpecs, spec)
					}
				}
				// Only an explicit tool name counts as "already loaded";
				// loose keyword hits (e.g. "task") would be misleading.
				seen := map[string]bool{}
				var names []string
				for _, tok := range queryTokens(query) {
					for _, spec := range loadedSpecs {
						if tok == strings.ToLower(spec.Name) && !seen[spec.Name] {
							seen[spec.Name] = true
							names = append(names, spec.Name)
						}
					}
				}
				if len(names) == 0 {
					if hint := loadedToolHint(query, catalog, loaded); hint != "" {
						return "no unloaded tools match this query. " + hint, nil
					}
				}
				if len(names) > 0 {
					return "no unloaded tools match this query. Already loaded and directly callable in this run: " +
						strings.Join(names, ", ") + ". Call them directly; do not search again for them.", nil
				}
				return "no matching tool exists among the unloaded tools of this run. A tool that is not in your current tool list and is not found by search_tools is NOT available in this run (restricted by permissions, or it does not exist). Do not keep searching for it, do not look it up with web_search or memory_search, and do not call it via call_tool.", nil
			}
			return jsonOut(out)
		}}
}

// loadedToolHint returns a hint when the query names (exactly, or via a
// common alias such as "read" for file_read) a tool that is already loaded,
// telling the model to call it directly instead of searching again.
func loadedToolHint(query string, catalog []Spec, loaded map[string]bool) string {
	aliases := map[string]string{
		"read": "file_read", "cat": "file_read", "open": "file_read", "read_file": "file_read",
		"ls": "file_list", "list_dir": "file_list", "write": "file_write", "write_file": "file_write",
		"view": "view_image", "image_view": "view_image",
	}
	seen := map[string]bool{}
	var names []string
	check := func(tok string) {
		for _, spec := range catalog {
			if !loaded[spec.Name] {
				continue
			}
			if tok == strings.ToLower(spec.Name) && !seen[spec.Name] {
				seen[spec.Name] = true
				names = append(names, spec.Name)
			}
		}
		if target, ok := aliases[tok]; ok && loaded[target] && !seen[target] {
			seen[target] = true
			names = append(names, target)
		}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q != "" {
		check(q)
	}
	for _, tok := range queryTokens(query) {
		check(tok)
	}
	if len(names) == 0 {
		return ""
	}
	return "Already loaded and directly callable in this run: " + strings.Join(names, ", ") +
		". Call " + strings.Join(names, " / ") + " directly now; do not search again for it."
}

func callToolSpec() Spec {
	return Spec{Name: "call_tool", Category: CatChat,
		Desc: "Call a tool that is not loaded in this run by name (discover it first with search_tools). Runs through the full gateway: permissions and audit apply as if called directly",
		Schema: objSchema(`"name":`+strProp("tool name")+`,"arguments":{"type":"object","description":"arguments object for the tool, per its schema from search_tools"}`,
			"name"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			name := argStr(args, "name")
			if name == "" {
				return "", fmt.Errorf("call_tool: name is required")
			}
			if name == "call_tool" {
				return "", fmt.Errorf("call_tool cannot call itself")
			}
			var raw struct {
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(args, &raw)
			inner := raw.Arguments
			// Accept arguments as a JSON string too.
			var asString string
			if json.Unmarshal(inner, &asString) == nil && asString != "" {
				inner = json.RawMessage(asString)
			}
			if len(inner) == 0 || string(inner) == "null" {
				inner = json.RawMessage(`{}`)
			}
			if !json.Valid(inner) {
				return "", fmt.Errorf("call_tool: arguments must be a JSON object")
			}
			catalog, _ := d.catalogFor(tc)
			for _, spec := range catalog {
				if spec.Name == name {
					return Execute(ctx, d, tc, spec, inner)
				}
			}
			return "", fmt.Errorf("call_tool: tool %q not found in this run's catalog (search with search_tools; it may need a full-access chat)", name)
		}}
}

func askPersonSpec() Spec {
	return Spec{Name: "ask_person", Category: CatChat,
		Desc: "Pause an UNATTENDED background run (routine, scheduled task, heartbeat or background subagent) and wait for the operator to answer a question in their private chat. " +
			"ONLY for unattended background/routine/subagent runs that must pause mid-execution to wait for the operator's input. " +
			"During a normal interactive private or group conversation with the user, do NOT call ask_person: simply ask the question naturally in your normal reply " +
			"(or call send_buttons if there are discrete choices) and end your turn so the user can reply naturally. " +
			"The operator sees only the question text (plus optional choice buttons) and answers by replying naturally or pressing a button.",
		Schema: objSchema(`"question":`+strProp("question for the operator, written naturally")+
			`,"options":{"type":"array","items":{"type":"string"},"description":"optional discrete choices shown as inline buttons in the operator DM"}`+
			`,"timeout_seconds":`+intProp("wait timeout, default 300, max 1800"), "question"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			// Background dispatch task: park in waiting_input instead of
			// blocking a goroutine polling for the answer (§5.4).
			// Known difference (audit M8, recorded for the design
			// doc): a routine/scheduled run has no dispatch-task
			// identity or resume entry point, so its ask_person
			// still blocks polling below (max 1800s). Parking it
			// properly means migrating routine execution itself
			// onto dispatch tasks (checkpoint carry-over, goal
			// judging, scheduler completion semantics) — a larger
			// change than this audit fix; dispatch-task runs
			// already park.
			if tc.TaskID != "" && d.TaskQuestion != nil {
				var in struct {
					Options []string `json:"options"`
				}
				_ = json.Unmarshal(args, &in)
				return d.TaskQuestion(ctx, tc, strings.TrimSpace(argStr(args, "question")), in.Options, false)
			}
			if d.Store == nil {
				return "", fmt.Errorf("ask_person unavailable (no store)")
			}
			if d.NotifyOperator == nil && d.NotifyOperatorMessage == nil && d.SendOperatorQuestion == nil {
				return "", fmt.Errorf("ask_person unavailable (no operator channel)")
			}
			question := strings.TrimSpace(argStr(args, "question"))
			if question == "" {
				return "", fmt.Errorf("ask_person: question is required")
			}
			var in struct {
				Options []string `json:"options"`
			}
			_ = json.Unmarshal(args, &in)
			var options []string
			for _, o := range in.Options {
				if o = strings.TrimSpace(o); o != "" {
					options = append(options, o)
				}
			}
			timeout := argInt(args, "timeout_seconds")
			if timeout <= 0 {
				timeout = 300
			}
			if timeout > 1800 {
				timeout = 1800
			}
			id := secrets.NewID()
			expires := time.Now().UTC().Add(time.Duration(timeout) * time.Second).Format(time.RFC3339)
			// Row first, so an instant answer cannot race ahead of it.
			if _, err := d.Store.DB().Exec(`INSERT INTO approvals(id,kind,ref_id,payload,status,created_at,expires_at)
				VALUES(?,'ask_person',?,?,'pending',?,?)`,
				id, tc.AccountID, question, store.Now(), expires); err != nil {
				return "", err
			}
			var chatID int64
			var msgID int
			var err error
			switch {
			case d.SendOperatorQuestion != nil:
				chatID, msgID, err = d.SendOperatorQuestion(ctx, tc.AccountID, id, question, options)
			case d.NotifyOperatorMessage != nil:
				text := question
				if len(options) > 0 {
					text += "\n• " + strings.Join(options, "\n• ")
				}
				chatID, msgID, err = d.NotifyOperatorMessage(ctx, tc.AccountID, text)
			default:
				text := question
				if len(options) > 0 {
					text += "\n• " + strings.Join(options, "\n• ")
				}
				err = d.NotifyOperator(ctx, tc.AccountID, text)
			}
			if err != nil {
				_, _ = d.Store.DB().Exec(`UPDATE approvals SET status='expired' WHERE id=? AND status='pending'`, id)
				return "", fmt.Errorf("ask_person: notify operator failed: %w", err)
			}
			if chatID != 0 || msgID != 0 {
				_, _ = d.Store.DB().Exec(`UPDATE approvals SET chat_id=?, tg_msg_id=? WHERE id=?`, chatID, msgID, id)
			}
			poll := d.askPoll
			if poll <= 0 {
				poll = 2 * time.Second
			}
			deadline := time.Now().Add(time.Duration(timeout) * time.Second)
			for {
				var status, answer string
				err := d.Store.DB().QueryRow(`SELECT status,answer FROM approvals WHERE id=?`, id).
					Scan(&status, &answer)
				if err == nil {
					if strings.TrimSpace(answer) != "" {
						return answer, nil
					}
					switch status {
					case "rejected", "denied", "cancelled":
						return "", fmt.Errorf("ask_person: operator declined to answer (id=%s)", id)
					case "expired":
						return "", fmt.Errorf("ask_person: question expired (id=%s)", id)
					}
				}
				if time.Now().After(deadline) {
					_, _ = d.Store.DB().Exec(`UPDATE approvals SET status='expired' WHERE id=? AND status='pending'`, id)
					return "", fmt.Errorf("ask_person: timed out after %ds waiting for operator answer (id=%s)", timeout, id)
				}
				select {
				case <-ctx.Done():
					_, _ = d.Store.DB().Exec(`UPDATE approvals SET status='expired' WHERE id=? AND status='pending'`, id)
					return "", ctx.Err()
				case <-time.After(poll):
				}
			}
		}}
}

const (
	toolResultDefaultLimit   = 4000
	toolResultMaxLimit       = 16000
	toolResultGrepMaxMatches = 100
)

// sliceRunes slices s by [offset, offset+limit) in UTF-8 runes and returns
// the slice, end rune offset, and total rune count.
func sliceRunes(s string, offset, limit int) (string, int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}
	startByte := -1
	endByte := len(s)
	idx := 0
	for i := range s {
		if idx == offset {
			startByte = i
		}
		if idx == offset+limit {
			endByte = i
		}
		idx++
	}
	total := idx
	if offset >= total {
		return "", total, total
	}
	if startByte < 0 {
		startByte = 0
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return s[startByte:endByte], end, total
}

func grepToolResult(result, pattern string, limit int) string {
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		re = regexp.MustCompile("(?i)" + regexp.QuoteMeta(pattern))
	}
	lines := strings.Split(result, "\n")
	var matchIdx []int
	totalMatches := 0
	for i, line := range lines {
		if re.MatchString(line) {
			totalMatches++
			if len(matchIdx) < toolResultGrepMaxMatches {
				matchIdx = append(matchIdx, i)
			}
		}
	}
	if totalMatches == 0 {
		return fmt.Sprintf("pattern %q matched 0 lines (total %d lines / %d runes)",
			pattern, len(lines), utf8.RuneCountInString(result))
	}
	matchSet := make(map[int]bool, len(matchIdx))
	for _, m := range matchIdx {
		matchSet[m] = true
	}
	type hunk struct{ start, end int }
	var hunks []hunk
	for _, m := range matchIdx {
		s := m - 1
		if s < 0 {
			s = 0
		}
		e := m + 1
		if e >= len(lines) {
			e = len(lines) - 1
		}
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end+1 {
			if e > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = e
			}
		} else {
			hunks = append(hunks, hunk{s, e})
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[grep pattern=%q: %d matches in %d lines", pattern, totalMatches, len(lines))
	if totalMatches > len(matchIdx) {
		fmt.Fprintf(&sb, ", showing first %d", len(matchIdx))
	}
	sb.WriteString("]\n")
	for hi, h := range hunks {
		if hi > 0 {
			sb.WriteString("--\n")
		}
		for i := h.start; i <= h.end; i++ {
			sep := "-"
			if matchSet[i] {
				sep = ":"
			}
			fmt.Fprintf(&sb, "%d%s %s\n", i+1, sep, lines[i])
		}
	}
	out := strings.TrimSuffix(sb.String(), "\n")
	if utf8.RuneCountInString(out) > limit {
		out = truncateRunes(out, limit) + fmt.Sprintf("\n...[grep 結果超過 %d 字元已截斷，請縮小 pattern 或調整 limit]", limit)
	}
	return out
}

func toolResultReadSpec() Spec {
	return Spec{Name: "tool_result_read", Category: CatChat, ReadOnly: true,
		Desc: "Search (grep) or slice a truncated tool result by result_id. Prefer passing pattern or offset/limit instead of dumping the whole output.",
		Schema: objSchema(
			`"result_id":`+intProp("result_id from the truncation note")+
				`,"pattern":`+strProp("optional case-insensitive regex or substring to grep matching lines with 1-based line numbers and context")+
				`,"offset":`+intProp("optional 0-based rune offset for slicing (default 0)")+
				`,"limit":`+intProp("optional max runes to return (default 4000, max 16000)"),
			"result_id"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			if d.Store == nil {
				return "", fmt.Errorf("tool_result_read unavailable (no store)")
			}
			id := argInt(args, "result_id")
			var result string
			err := d.Store.DB().QueryRow(`SELECT result FROM tool_results WHERE id=? AND account_id=?`,
				id, tc.AccountID).Scan(&result)
			if err == sql.ErrNoRows {
				return "", fmt.Errorf("tool_result_read: result_id=%d not found for this account", id)
			}
			if err != nil {
				return "", err
			}
			limit := int(argInt(args, "limit"))
			if limit <= 0 {
				limit = toolResultDefaultLimit
			}
			if limit > toolResultMaxLimit {
				limit = toolResultMaxLimit
			}
			pattern := strings.TrimSpace(argStr(args, "pattern"))
			if pattern != "" {
				return grepToolResult(result, pattern, limit), nil
			}
			offset := int(argInt(args, "offset"))
			if offset < 0 {
				offset = 0
			}
			chunk, end, total := sliceRunes(result, offset, limit)
			if offset == 0 && total <= limit {
				return result, nil
			}
			if offset >= total {
				return fmt.Sprintf("[offset=%d 超出結果長度（共 %d 字元）]", offset, total), nil
			}
			if end < total {
				return fmt.Sprintf("%s\n...[顯示第 %d-%d 字元（共 %d 字元）；如需續讀請傳 offset=%d, limit=%d，或改用 pattern 搜尋]",
					chunk, offset, end, total, end, limit), nil
			}
			return fmt.Sprintf("%s\n...[已達結尾：第 %d-%d 字元（共 %d 字元）]", chunk, offset, end, total), nil
		}}
}

// Handoff limits: at most 5 delegations per run, depth at most 3.
const (
	maxHandoffsPerRun = 5
	maxHandoffDepth   = 3
)

func messageBotSpec() Spec {
	return Spec{Name: "message_bot", Category: CatTelegram,
		Desc: "Delegate a task to another bot account (requires a handoff grant) and wait for its answer. State the task, its bounds, and the expected answer shape",
		Schema: objSchema(`"to_account_id":`+strProp("target account id")+
			`,"task":`+strProp("what the other bot should do")+
			`,"bounds":`+strProp("limits: what it must not do / scope")+
			`,"expected_answer":`+strProp("expected answer format"),
			"to_account_id", "task"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			to := strings.TrimSpace(argStr(args, "to_account_id"))
			task := strings.TrimSpace(argStr(args, "task"))
			bounds := argStr(args, "bounds")
			expected := argStr(args, "expected_answer")
			if to == "" || task == "" {
				return "", fmt.Errorf("message_bot: to_account_id and task are required")
			}
			if d.Handoff == nil {
				return "", fmt.Errorf("message_bot: handoff executor not wired (Deps.Handoff is nil)")
			}
			if d.Store == nil {
				return "", fmt.Errorf("message_bot unavailable (no store to verify grant)")
			}
			if d.HandoffDepth >= maxHandoffDepth {
				return "", fmt.Errorf("message_bot: handoff depth limit reached (%d)", maxHandoffDepth)
			}
			// Target must exist and be enabled.
			var targetEnabled int
			err := d.Store.DB().QueryRow(`SELECT enabled FROM accounts WHERE id=?`, to).Scan(&targetEnabled)
			if err == sql.ErrNoRows {
				return "", fmt.Errorf("message_bot: target account %q not found", to)
			}
			if err != nil {
				return "", err
			}
			if targetEnabled == 0 {
				return "", fmt.Errorf("message_bot: target account %q is disabled", to)
			}
			// Grant: from this account to the target.
			var grantEnabled int
			err = d.Store.DB().QueryRow(`SELECT enabled FROM handoff_grants
				WHERE from_account_id=? AND to_account_id=?`, tc.AccountID, to).Scan(&grantEnabled)
			if err == sql.ErrNoRows || (err == nil && grantEnabled == 0) {
				return "", fmt.Errorf("message_bot: no handoff grant from %s to %s", tc.AccountID, to)
			}
			if err != nil {
				return "", err
			}
			// Per-run quota (count attempts, not just successes).
			rs := d.runStateFor(tc.RunID)
			d.mu.Lock()
			if rs.handoffCount >= maxHandoffsPerRun {
				d.mu.Unlock()
				return "", fmt.Errorf("message_bot: per-run handoff limit reached (%d)", maxHandoffsPerRun)
			}
			rs.handoffCount++
			d.mu.Unlock()
			return d.Handoff(ctx, tc, to, task, bounds, expected)
		}}
}
