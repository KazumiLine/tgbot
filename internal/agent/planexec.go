package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

const (
	defaultPlanMaxSteps          = 6
	defaultPlanStepMaxIterations = 8
	defaultPlanMaxReplans        = 3
)

// IsCursorHandoffQuery reports whether the user message is asking for
// a code change, server file edit, database write/SQL execution, deploy,
// or explicit Cursor handoff. Those must bypass planning and go straight
// to ReAct so cursor_task is invoked immediately with the user verbatim
// words (per CursorHandoffRules).
func IsCursorHandoffQuery(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return false
	}
	return cursorHandoffRe.MatchString(q)
}

var (
	cursorHandoffRe = regexp.MustCompile(
		`(呼叫\s*cursor|交給\s*cursor|叫\s*cursor|讓\s*cursor|用\s*cursor|cursor_task|` +
			`改程式|修改程式|改\s*code|修改\s*code|改前端|改後端|改頁面|改畫面|改介面|改\s*ui|` +
			`新增功能|加功能|實作|重構|refactor|修\s*bug|修一下.*bug|幫我修|fix\s+bug|` +
			`改設定檔|改檔案|改檔|修改檔案|編輯檔案|寫入檔案|改\s*config|改\s*\.?env|` +
			`跑\s*sql|執行\s*sql|幫我跑.*sql|改資料庫|寫資料庫|寫入資料庫|更新資料庫|改\s*db|寫\s*db|` +
			`部署|deploy|git\s+push|git\s+commit|開分支|建分支|pull\s+request|` +
			`\b(insert\s+into|update\s+\w+\s+set|delete\s+from|alter\s+table|drop\s+table|truncate\s+table)\b)`)

	multiStepDiagRe = regexp.MustCompile(
		`(排查|根因|原因|為什麼|為何|怎麼壞|怎麼會|出什麼事|哪裡有問題|` +
			`全面檢查|完整檢查|逐一|一一|全部查|對比|比對|交叉比對|分析一下|統計一下|總結一下最近|` +
			`\b(investigate|diagnose|root\s+cause|troubleshoot|compare|audit|analyze)\b)`)

	multiStepConnRe = regexp.MustCompile(
		`(先.*再|然後|接著|順便|同時|以及|還有|最後再|步驟|` +
			`\b(and\s+then|first\b.*\bthen|also\s+check|step\s*by\s*step)\b)`)

	taskVerbRe = regexp.MustCompile(
		`(查|看|比對|比較|確認|檢查|分析|統計|整理|排查|追蹤|測試|驗證|列出|找|` +
			`\b(check|find|list|inspect|verify|query|search|fetch|read|test|trace)\b)`)

	listItemRe = regexp.MustCompile(`(?m)^\s*([0-9]+[.)、]|[-*•])\s+\S`)
)

// ShouldPlan is the zero-LLM-call fast gate deciding whether a turn
// should enter plan-execute-replan or stay on the direct ReAct path.
// Short chat, simple 1-2 step lookups, and Cursor handoff requests
// return false so they incur no extra planning latency or tokens.
func ShouldPlan(query string, tools []Tool) (bool, string) {
	if len(tools) == 0 {
		return false, "no_tools"
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return false, "empty"
	}
	if IsCursorHandoffQuery(q) {
		return false, "cursor_handoff"
	}
	lower := strings.ToLower(q)
	runes := len([]rune(q))

	if multiStepDiagRe.MatchString(lower) {
		return true, "diagnostic_or_analysis"
	}
	if listItemRe.MatchString(q) && taskVerbRe.MatchString(lower) {
		return true, "multi_item_list"
	}
	nonEmptyLines := 0
	for _, line := range strings.Split(q, "\n") {
		if len([]rune(strings.TrimSpace(line))) >= 4 {
			nonEmptyLines++
		}
	}
	if nonEmptyLines >= 2 && taskVerbRe.MatchString(lower) {
		return true, "multi_line_task"
	}
	if multiStepConnRe.MatchString(lower) && taskVerbRe.MatchString(lower) {
		return true, "multi_step_connectors"
	}
	if runes >= 60 && taskVerbRe.MatchString(lower) {
		return true, "long_task"
	}
	if runes <= 16 {
		return false, "short_chat"
	}
	return false, "simple_request"
}

func extractUserQuery(cfg *PlanExecConfig, history []*Message) string {
	if cfg != nil && strings.TrimSpace(cfg.UserQuery) != "" {
		return strings.TrimSpace(cfg.UserQuery)
	}
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m == nil || m.Role != schema.User {
			continue
		}
		t := strings.TrimSpace(m.Content)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "[發話者身分記憶]") || strings.HasPrefix(t, "[先前對話摘要") || strings.HasPrefix(t, "[長期記憶資料") {
			continue
		}
		return t
	}
	return ""
}

type planOutput struct {
	Mode  string   `json:"mode"`
	Ack   string   `json:"ack"`
	Steps []string `json:"steps"`
}

type replanOutput struct {
	Action   string   `json:"action"`
	Reason   string   `json:"reason"`
	Steps    []string `json:"steps"`
	Progress string   `json:"progress"`
}

type executedStep struct {
	Index      int
	Step       string
	Result     string
	ToolCalls  int
	StopReason string
	Err        string
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func parsePlanResponse(raw string) (*planOutput, error) {
	var out planOutput
	if err := json.Unmarshal([]byte(extractJSONObject(raw)), &out); err != nil {
		return nil, err
	}
	out.Mode = strings.ToLower(strings.TrimSpace(out.Mode))
	out.Ack = strings.TrimSpace(out.Ack)
	var clean []string
	for _, st := range out.Steps {
		if t := strings.TrimSpace(st); t != "" {
			clean = append(clean, t)
		}
	}
	out.Steps = clean
	return &out, nil
}

func parseReplanResponse(raw string) (*replanOutput, error) {
	var out replanOutput
	if err := json.Unmarshal([]byte(extractJSONObject(raw)), &out); err != nil {
		return nil, err
	}
	out.Action = strings.ToLower(strings.TrimSpace(out.Action))
	out.Reason = strings.TrimSpace(out.Reason)
	out.Progress = strings.TrimSpace(out.Progress)
	var clean []string
	for _, st := range out.Steps {
		if t := strings.TrimSpace(st); t != "" {
			clean = append(clean, t)
		}
	}
	out.Steps = clean
	return &out, nil
}

const plannerSystemPrompt = `你是任務規劃器。根據對話脈絡與使用者的要求，決定是否需要分步驟執行，並只輸出嚴格 JSON（不要有任何多餘說明文字）。

輸出格式：
{"mode":"plan","ack":"一句極短自然的開場進度，例如「我幫你查一下 log 跟服務狀態」","steps":["步驟1","步驟2"]}

規則：
1. 若問題很單純（閒聊、或 1～2 個工具呼叫就能直接回答），輸出 {"mode":"direct","ack":"","steps":[]}。
2. 若對方要求修改程式碼、改伺服器檔案、寫入或修改資料庫（INSERT/UPDATE/DELETE/SQL）、或交給 Cursor，一律輸出 {"mode":"direct","ack":"","steps":[]}，絕對不要先規劃或自己排查。
3. 需要多步驟排查、交叉比對或分階段驗證時，輸出 {"mode":"plan", ...}，列出 2 到 6 個精簡、具體、可執行且不重複的步驟。
4. ack 保持 20 字以內的台灣口語，不列檔名或技術細節。`

const replannerSystemPrompt = `你是執行檢查與重規劃器。每完成一個步驟後，根據目前查到的實際結果，決定接下來怎麼做，並只輸出嚴格 JSON（不要有任何多餘說明文字）。

輸出格式：
{"action":"continue","reason":"簡短原因","steps":[],"progress":""}

action 選項：
- "continue"：目前結果符合預期，照原定剩餘步驟繼續執行。
- "replan"：前一步失敗、卡住（如達到步數上限或重複失敗）、或查出新線索導致原步驟不再適用；在 steps 填入修正後的剩餘步驟（1 到 5 步）。
- "finish"：已經有足夠證據可以直接回答對方，或確定被阻擋無法繼續（不要空轉）。

規則：
- 若已找到明確根因或答案，直接選 "finish"，不必跑完多餘步驟。
- progress 可選，只在有重要轉向或新發現時寫一句 25 字內的簡短口語進度，平常留空字串。`

func toolNamesSummary(ctx context.Context, tools []Tool) string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		if info, err := t.Info(ctx); err == nil && info != nil && info.Name != "" {
			names = append(names, info.Name)
		}
	}
	return strings.Join(names, ", ")
}

func recentHistorySnippet(history []*Message, maxMsgs int) string {
	if len(history) == 0 {
		return ""
	}
	start := len(history) - maxMsgs
	if start < 0 {
		start = 0
	}
	var sb strings.Builder
	for _, m := range history[start:] {
		if m == nil {
			continue
		}
		t := strings.TrimSpace(m.Content)
		if t == "" {
			continue
		}
		if len([]rune(t)) > 400 {
			t = string([]rune(t)[:400]) + "…"
		}
		fmt.Fprintf(&sb, "[%s] %s\n", m.Role, t)
	}
	return sb.String()
}

func formatExecutedSteps(done []executedStep) string {
	var sb strings.Builder
	for _, d := range done {
		status := "完成"
		if d.Err != "" {
			status = "錯誤: " + d.Err
		} else if d.StopReason != "" {
			status = "提前結束(" + d.StopReason + ")"
		}
		res := strings.TrimSpace(d.Result)
		if len([]rune(res)) > 1200 {
			res = string([]rune(res)[:1200]) + "…"
		}
		if res == "" {
			res = "（無文字輸出）"
		}
		fmt.Fprintf(&sb, "- 第 %d 步「%s」[%s, tool_calls=%d]：\n  %s\n",
			d.Index, d.Step, status, d.ToolCalls, strings.ReplaceAll(res, "\n", "\n  "))
	}
	return sb.String()
}

func formatStepProgress(stepIdx, totalPlanned int, step string) string {
	s := strings.TrimSpace(step)
	r := []rune(s)
	if len(r) > 36 {
		s = string(r[:36]) + "…"
	}
	if totalPlanned > 0 && stepIdx <= totalPlanned {
		return fmt.Sprintf("進度 %d/%d：%s", stepIdx, totalPlanned, s)
	}
	return fmt.Sprintf("進行中：%s", s)
}

func (r *Runner) callPlanModel(ctx context.Context, accountID string, p Profile, m model.ToolCallingChatModel, msgs []*Message) (string, Usage, error) {
	out, err := m.Generate(ctx, msgs)
	if err != nil {
		return "", Usage{}, err
	}
	var u Usage
	if out != nil && out.ResponseMeta != nil && out.ResponseMeta.Usage != nil {
		ru := out.ResponseMeta.Usage
		u = Usage{
			Prompt:     ru.PromptTokens,
			Completion: ru.CompletionTokens,
			Cached:     ru.PromptTokenDetails.CachedTokens,
		}
	}
	if r.OnUsage != nil && (u.Prompt > 0 || u.Completion > 0) {
		r.OnUsage(accountID, p, u)
	}
	if out == nil {
		return "", u, nil
	}
	return out.Content, u, nil
}

func (r *Runner) runSingleReAct(ctx context.Context, accountID string, p Profile, instruction string,
	history []*Message, tools []Tool, maxIterations int) (*Result, error) {
	ag, err := r.NewAgent(ctx, p, instruction, tools, maxIterations)
	if err != nil {
		r.emit(accountID, "run_error", err.Error())
		return nil, err
	}
	return ag.Run(ctx, accountID, history)
}

func (r *Runner) runPlanExecute(ctx context.Context, accountID string, p Profile, instruction string,
	history []*Message, tools []Tool, maxIterations int, cfg *PlanExecConfig) (*Result, error) {
	emitPlan := func(kind, detail string) {
		r.emit(accountID, kind, detail)
		if cfg.OnPlanEvent != nil {
			cfg.OnPlanEvent(ctx, kind, detail)
		}
	}

	userQuery := extractUserQuery(cfg, history)
	if ok, reason := ShouldPlan(userQuery, tools); !ok {
		emitPlan("plan_skip", "reason="+reason)
		return r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
	}

	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultPlanMaxSteps
	}
	stepMaxIter := cfg.StepMaxIterations
	if stepMaxIter <= 0 {
		stepMaxIter = defaultPlanStepMaxIterations
	}
	if maxIterations > 0 && stepMaxIter > maxIterations {
		stepMaxIter = maxIterations
	}
	maxReplans := cfg.MaxReplans
	if maxReplans <= 0 {
		maxReplans = defaultPlanMaxReplans
	}

	planProfile := p
	if cfg.PlannerProfile != nil {
		planProfile = *cfg.PlannerProfile
	}
	planModel, err := r.buildModel(ctx, accountID, planProfile)
	if err != nil {
		emitPlan("plan_fallback", "build_model_err="+err.Error())
		return r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
	}

	var totalUsage Usage
	totalToolCalls := 0

	// 1. Plan
	plannerUser := fmt.Sprintf("可用工具：%s\n\n近期對話：\n%s\n目前要求：\n%s",
		toolNamesSummary(ctx, tools), recentHistorySnippet(history, 6), userQuery)
	planRaw, pu, perr := r.callPlanModel(ctx, accountID, planProfile, planModel, []*Message{
		SystemMessage(plannerSystemPrompt),
		UserMessage(plannerUser),
	})
	totalUsage.Prompt += pu.Prompt
	totalUsage.Completion += pu.Completion
	totalUsage.Cached += pu.Cached
	if perr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		emitPlan("plan_fallback", "planner_err="+perr.Error())
		return r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
	}
	plan, jerr := parsePlanResponse(planRaw)
	if jerr != nil || plan.Mode == "direct" || len(plan.Steps) <= 1 {
		reason := "direct"
		if jerr != nil {
			reason = "parse_err"
		} else if plan.Mode != "direct" && len(plan.Steps) <= 1 {
			reason = "single_step"
		}
		emitPlan("plan_skip", "reason=planner_"+reason)
		res, rerr := r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
		if res != nil {
			res.Usage.Prompt += totalUsage.Prompt
			res.Usage.Completion += totalUsage.Completion
			res.Usage.Cached += totalUsage.Cached
		}
		return res, rerr
	}

	remaining := plan.Steps
	if len(remaining) > maxSteps {
		remaining = remaining[:maxSteps]
	}
	emitPlan("plan_created", fmt.Sprintf("steps=%d list=%s", len(remaining), strings.Join(remaining, " -> ")))

	hooks := runHooksFromContext(ctx)
	emitProgress := func(text string) {
		if hooks != nil && hooks.OnProgressText != nil && !hooks.Background && strings.TrimSpace(text) != "" {
			hooks.OnProgressText(ctx, strings.TrimSpace(text))
		}
	}
	if plan.Ack != "" {
		emitProgress(plan.Ack)
	}

	// Mute sub-step OnProgressText so intermediate ReAct narration does not
	// collide with plan-level progress edits.
	stepCtx := ctx
	if hooks != nil {
		stepHooks := *hooks
		stepHooks.OnProgressText = nil
		stepHooks.PlanExec = nil
		stepCtx = WithRunHooks(ctx, &stepHooks)
	}

	// 2. Execute each step with a bounded ReAct loop, then check / replan.
	var executed []executedStep
	replanCount := 0
	maxTotalSteps := maxSteps + maxReplans
	var lastStopReason string

	for len(remaining) > 0 && len(executed) < maxTotalSteps {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		curStep := remaining[0]
		remaining = remaining[1:]
		stepIdx := len(executed) + 1
		totalPlanned := len(executed) + 1 + len(remaining)

		emitPlan("plan_step_start", fmt.Sprintf("step=%d/%d %s", stepIdx, totalPlanned, curStep))
		if stepIdx > 1 || plan.Ack == "" {
			emitProgress(formatStepProgress(stepIdx, totalPlanned, curStep))
		}

		var sb strings.Builder
		sb.WriteString("<plan-step>\n")
		fmt.Fprintf(&sb, "目前正在執行第 %d 步（剩餘 %d 步）：%s\n", stepIdx, len(remaining), curStep)
		if len(executed) > 0 {
			sb.WriteString("\n已完成步驟與實際發現：\n")
			sb.WriteString(formatExecutedSteps(executed))
		}
		sb.WriteString("\n規則：\n" +
			"- 只專注完成這一步，必要時使用工具查證並依實際結果彈性調整。\n" +
			"- 若發現這其實是需要交給 cursor_task 的程式修改／改檔／寫資料庫任務，請直接呼叫 cursor_task。\n" +
			"- 完成後簡潔列出這一步查到的具體事實、關鍵數值／錯誤訊息，或說明卡在哪裡。\n" +
			"</plan-step>")

		stepHistory := make([]*Message, 0, len(history)+1)
		stepHistory = append(stepHistory, history...)
		stepHistory = append(stepHistory, UserMessage(sb.String()))

		stepRes, serr := r.runSingleReAct(stepCtx, accountID, p, instruction, stepHistory, tools, stepMaxIter)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		es := executedStep{Index: stepIdx, Step: curStep}
		if serr != nil {
			es.Err = serr.Error()
		} else if stepRes != nil {
			es.Result = strings.TrimSpace(stepRes.Text)
			es.ToolCalls = stepRes.ToolCalls
			es.StopReason = stepRes.StopReason
			totalToolCalls += stepRes.ToolCalls
			totalUsage.Prompt += stepRes.Usage.Prompt
			totalUsage.Completion += stepRes.Usage.Completion
			totalUsage.Cached += stepRes.Usage.Cached
			if stepRes.StopReason != "" {
				lastStopReason = stepRes.StopReason
			}
		}
		executed = append(executed, es)
		emitPlan("plan_step_end", fmt.Sprintf("step=%d tool_calls=%d stop=%s err=%s",
			stepIdx, es.ToolCalls, es.StopReason, es.Err))

		if cfg.HasCursorOutcome != nil && cfg.HasCursorOutcome() {
			emitPlan("plan_cursor_handoff", fmt.Sprintf("step=%d", stepIdx))
			return &Result{
				Text:       es.Result,
				ToolCalls:  totalToolCalls,
				Usage:      totalUsage,
				StopReason: lastStopReason,
			}, nil
		}

		stepProblem := es.Err != "" || es.StopReason != "" || es.Result == ""
		if len(remaining) == 0 && !stepProblem {
			break
		}
		if len(executed) >= maxTotalSteps {
			break
		}

		// 3. Evaluate / Replan after step.
		replanUser := fmt.Sprintf("使用者原始要求：\n%s\n\n已完成步驟與結果：\n%s\n原定剩餘步驟：\n%s\n\n剩餘可重規劃次數：%d",
			userQuery, formatExecutedSteps(executed), strings.Join(remaining, "\n- "), maxReplans-replanCount)
		rpRaw, rpu, rperr := r.callPlanModel(ctx, accountID, planProfile, planModel, []*Message{
			SystemMessage(replannerSystemPrompt),
			UserMessage(replanUser),
		})
		totalUsage.Prompt += rpu.Prompt
		totalUsage.Completion += rpu.Completion
		totalUsage.Cached += rpu.Cached
		if rperr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			emitPlan("plan_replan_err", rperr.Error())
			if stepProblem && len(remaining) == 0 {
				break
			}
			continue
		}
		rp, rjerr := parseReplanResponse(rpRaw)
		if rjerr != nil {
			emitPlan("plan_replan_err", "parse_err")
			if stepProblem && len(remaining) == 0 {
				break
			}
			continue
		}
		switch rp.Action {
		case "finish":
			emitPlan("plan_early_finish", rp.Reason)
			remaining = nil
		case "replan":
			if replanCount < maxReplans && len(rp.Steps) > 0 {
				replanCount++
				next := rp.Steps
				if len(next) > maxSteps {
					next = next[:maxSteps]
				}
				remaining = next
				emitPlan("plan_replan", fmt.Sprintf("count=%d reason=%s steps=%s",
					replanCount, rp.Reason, strings.Join(remaining, " -> ")))
				if rp.Progress != "" {
					emitProgress(rp.Progress)
				}
			} else {
				emitPlan("plan_replan_capped", rp.Reason)
				if len(remaining) == 0 {
					remaining = nil
				}
			}
		default:
			emitPlan("plan_continue", rp.Reason)
			if rp.Progress != "" {
				emitProgress(rp.Progress)
			}
		}
	}

	// 4. Final synthesis: brief group-chat style reply grounded in actual findings.
	synthModel := planModel
	synthProfile := planProfile
	if cfg.PlannerProfile != nil {
		if sm, smerr := r.buildModel(ctx, accountID, p); smerr == nil {
			synthModel = sm
			synthProfile = p
		}
	}
	synthMsgs := make([]*Message, 0, len(history)+2)
	if strings.TrimSpace(instruction) != "" {
		synthMsgs = append(synthMsgs, SystemMessage(instruction))
	}
	synthMsgs = append(synthMsgs, history...)
	synthMsgs = append(synthMsgs, UserMessage(
		"<plan-results>\n以下為多步驟排查與執行的實際結果：\n"+
			formatExecutedSteps(executed)+
			"\n請根據以上實際結果直接回覆對方，嚴格遵守系統指令的回覆風格（像群組真人聊天，一兩句講完結論，不列檔名、函式、PID、測試結果或長篇報告；若有步驟失敗或被阻擋，簡短說明卡在哪裡）。不要呼叫工具。\n</plan-results>"))

	finalText, su, serr := r.callPlanModel(ctx, accountID, synthProfile, synthModel, synthMsgs)
	totalUsage.Prompt += su.Prompt
	totalUsage.Completion += su.Completion
	totalUsage.Cached += su.Cached
	if serr != nil || strings.TrimSpace(finalText) == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for i := len(executed) - 1; i >= 0; i-- {
			if strings.TrimSpace(executed[i].Result) != "" {
				finalText = executed[i].Result
				break
			}
		}
		if strings.TrimSpace(finalText) == "" && serr != nil {
			return nil, serr
		}
	}

	emitPlan("plan_finish", fmt.Sprintf("steps_executed=%d replans=%d tool_calls=%d",
		len(executed), replanCount, totalToolCalls))
	return &Result{
		Text:       strings.TrimSpace(finalText),
		ToolCalls:  totalToolCalls,
		Usage:      totalUsage,
		StopReason: lastStopReason,
	}, nil
}
