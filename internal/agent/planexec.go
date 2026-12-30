package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

const (
	defaultPlanMaxSteps          = 5
	defaultPlanStepMaxIterations = 6
	defaultPlanMaxReplans        = 2
)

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

const submitPlanToolName = "submit_plan"

// planDecisionGuide is appended to the system instruction of the initial
// ReAct pass only. The model itself decides whether to answer directly or
// to submit a plan; there is no separate planner call and no keyword rule.
const planDecisionGuide = `

<plan-decision>
你可以自己判斷這次要直接回覆，還是先提出計劃：
1. 能直接處理的就直接做完並回覆：閒聊、簡單查詢、一兩次工具呼叫就能回答的問題。
2. 對方要求修改程式碼（新增功能、修 bug、改設定或前端畫面），或明確要交給 Cursor 實作的事，盡快透過 cursor_task 交給 Cursor 實作，不必先呼叫 submit_plan；規劃可以直接寫進 cursor_task 的任務說明。對方明確要求交給 Cursor，或確認上一輪提出的修法時，第一輪就委派並附上先前結論；問題還沒定位時，最多查 2～3 輪就委派。Cursor 完成後驗收變更內容、建置與測試後回報。這條委派規則優先於自主排查的要求。委派同樣遵守全域指令的核准與安全規則，不得用來繞過權限。只詢問現況、查 log 或查原因的問題，自己排查，不必委派。
3. 其他事情，只有當真的需要分好幾個步驟排查、交叉比對或多階段驗證時，才呼叫 submit_plan 提出 2 到 5 個步驟。判斷依據是這件事要不要分好幾步做，不是最後回覆的長短。單純的問題、閒聊、只需要查一兩次的事情，一律直接處理並回覆，不要規劃。
4. 呼叫 submit_plan 時不要輸出計劃內容文字，也不要同時呼叫其他工具。
5. 不需要計劃時，絕對不要呼叫 submit_plan。
</plan-decision>`

const submitPlanToolDesc = `提出一個分步驟執行的計劃。只在這件事需要分好幾個步驟開發、排查、交叉比對或多階段驗證時呼叫；判斷依據是要不要分好幾步做，不是回覆長短。` +
	`閒聊、簡單查詢、一兩次工具呼叫就能回答的問題，直接回答，不要呼叫。` +
	`修改程式碼或要交給 Cursor 實作的事不必先呼叫本工具，應盡快直接呼叫 cursor_task，規劃寫進任務說明即可。` +
	`呼叫後系統會依計劃逐步執行，最後整理成簡短回覆。`

// submitPlanTool lets the initial ReAct pass hand a plan to the
// plan-execute-replan loop. It is configured ReturnDirectly, so the loop
// ends right after it is called without another model call. It is only
// offered on the initial pass, never inside plan steps.
type submitPlanTool struct {
	mu     sync.Mutex
	called bool
	args   string
}

func (t *submitPlanTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: submitPlanToolName,
		Desc: submitPlanToolDesc,
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"steps": {
				Type:     schema.Array,
				ElemInfo: &schema.ParameterInfo{Type: schema.String},
				Desc:     "2 到 6 個精簡、具體、可執行且不重複的步驟",
				Required: true,
			},
			"ack": {
				Type: schema.String,
				Desc: "一句 20 字以內的台灣口語開場進度，例如「我幫你查一下 log 跟服務狀態」，不列檔名或技術細節",
			},
		}),
	}, nil
}

func (t *submitPlanTool) InvokableRun(_ context.Context, args string, _ ...tool.Option) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.called {
		t.called = true
		t.args = args
	}
	return "plan received", nil
}

func (t *submitPlanTool) submitted() (bool, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.called, t.args
}

// parseSubmittedPlan parses submit_plan arguments. Steps may arrive as a
// JSON array or, loosely, as one newline-separated string.
func parseSubmittedPlan(raw string) (*planOutput, error) {
	var in struct {
		Ack   string          `json:"ack"`
		Steps json.RawMessage `json:"steps"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(raw)), &in); err != nil {
		return nil, err
	}
	out := &planOutput{Mode: "plan", Ack: strings.TrimSpace(in.Ack)}
	var steps []string
	if len(in.Steps) > 0 {
		if err := json.Unmarshal(in.Steps, &steps); err != nil {
			var one string
			if err2 := json.Unmarshal(in.Steps, &one); err2 != nil {
				return nil, err
			}
			steps = strings.Split(one, "\n")
		}
	}
	for _, st := range steps {
		st = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(st), "-*0123456789.、) "))
		if st != "" {
			out.Steps = append(out.Steps, st)
		}
	}
	return out, nil
}

// textualPlanSignal detects a plan the model wrote as its reply text
// instead of calling submit_plan, so plan JSON is never shown to the user.
// It only fires when the whole reply is a JSON object carrying a "steps"
// key (optionally fenced).
func textualPlanSignal(text string) (*planOutput, bool) {
	s := strings.TrimSpace(text)
	fence := "```"
	if !(strings.HasPrefix(s, "{") || strings.HasPrefix(s, fence)) {
		return nil, false
	}
	if !(strings.HasSuffix(s, "}") || strings.HasSuffix(s, fence)) {
		return nil, false
	}
	obj := extractJSONObject(s)
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(obj), &probe); err != nil {
		return nil, false
	}
	if _, ok := probe["steps"]; !ok {
		return nil, false
	}
	plan, err := parsePlanResponse(s)
	if err != nil {
		return nil, true
	}
	if plan.Mode == "direct" {
		return nil, true
	}
	return plan, true
}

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

// callPlanModel makes one plain model call. Besides the text it returns
// the raw reply, so callers can see tool calls the model made instead of
// answering with text (those tool calls are never executed).
func (r *Runner) callPlanModel(ctx context.Context, accountID string, p Profile, m model.ToolCallingChatModel, msgs []*Message, opts ...model.Option) (string, *Message, Usage, error) {
	out, err := m.Generate(ctx, msgs, opts...)
	if err != nil {
		return "", nil, Usage{}, err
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
		return "", nil, u, nil
	}
	return out.Content, out, u, nil
}

// planToolInfos collects the tool definitions of the plan-step tools (the
// same set the step ReAct loops bind), skipping nil tools and submit_plan.
func planToolInfos(ctx context.Context, tools []Tool) []*schema.ToolInfo {
	var infos []*schema.ToolInfo
	for _, t := range tools {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil || info.Name == submitPlanToolName {
			continue
		}
		infos = append(infos, info)
	}
	return infos
}

// planToolOption passes the plan-step tool definitions the same way the
// ReAct agent does (the per-request model.WithTools option), so the
// request body matches the plan steps exactly, including the default
// (absent) tool_choice. Binding via ToolCallingChatModel.WithTools would
// instead send tool_choice "auto". tool_choice "none" is never used: the
// paid provider dropped the tool definitions from the prompt for it.
func planToolOption(infos []*schema.ToolInfo) []model.Option {
	if len(infos) == 0 {
		return nil
	}
	return []model.Option{model.WithTools(infos)}
}

func replyToolCalls(m *Message) int {
	if m == nil {
		return 0
	}
	return len(m.ToolCalls)
}

const (
	replanTextOnlyRetry = "你剛剛呼叫了工具，或沒有輸出可用的 JSON。這裡不要呼叫任何工具，" +
		`請只輸出一段嚴格 JSON，例如 {"action":"continue","reason":"簡短原因","steps":[],"progress":""}。`
	synthTextOnlyRetry = "你剛剛呼叫了工具，或沒有輸出回覆文字。這裡不要呼叫任何工具，" +
		"請直接用一兩句文字回覆對方。"
)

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
	// The request enters the normal ReAct loop directly. That first pass
	// is offered submit_plan; whether to answer directly or to plan is the
	// model's own decision (no separate planner call, no keyword rules).
	// Turns with no tools or no user text run plain ReAct.
	if len(tools) == 0 || strings.TrimSpace(userQuery) == "" {
		emitPlan("plan_skip", "reason=no_tools_or_empty")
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

	// 1. Initial ReAct pass with submit_plan available.
	sp := &submitPlanTool{}
	firstTools := make([]Tool, 0, len(tools)+1)
	for _, t := range tools {
		if t == nil {
			continue
		}
		if info, ierr := t.Info(ctx); ierr == nil && info != nil && info.Name == submitPlanToolName {
			continue
		}
		firstTools = append(firstTools, t)
	}
	firstTools = append(firstTools, sp)
	// The plan-decision guide is appended as the last user message rather
	// than to the system instruction, so the first pass keeps the same
	// [system, history] prefix as the plan steps, replans and synthesis
	// that follow and providers' prefix caches can reuse it.
	firstHistory := make([]*Message, 0, len(history)+1)
	firstHistory = append(firstHistory, history...)
	firstHistory = append(firstHistory, UserMessage(strings.TrimSpace(planDecisionGuide)))

	firstAg, aerr := r.newAgent(ctx, p, instruction, firstTools, maxIterations,
		map[string]bool{submitPlanToolName: true})
	var first *Result
	if aerr == nil {
		first, aerr = firstAg.Run(ctx, accountID, firstHistory)
	}
	if aerr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.emit(accountID, "run_error", aerr.Error())
		return nil, aerr
	}
	if first == nil {
		first = &Result{}
	}

	var totalUsage Usage
	totalToolCalls := 0
	addUsage := func(u Usage) {
		totalUsage.Prompt += u.Prompt
		totalUsage.Completion += u.Completion
		totalUsage.Cached += u.Cached
	}
	addUsage(first.Usage)
	totalToolCalls += first.ToolCalls
	if called, _ := sp.submitted(); called && totalToolCalls > 0 {
		// submit_plan is orchestration, not a real tool use.
		totalToolCalls--
	}

	// fallbackDirect answers without planning. If the first pass already
	// produced a usable reply that is not plan JSON, reuse it (no extra
	// model call); otherwise run one plain ReAct pass without submit_plan.
	fallbackDirect := func(reason string, planSignaled bool) (*Result, error) {
		emitPlan("plan_fallback", "reason="+reason)
		txt := strings.TrimSpace(first.Text)
		// After a plan signal, any first-pass text is at most an ack or
		// plan JSON, never a real answer, so always rerun plain ReAct.
		if txt != "" && !planSignaled {
			if _, isPlan := textualPlanSignal(txt); !isPlan {
				first.Text = txt
				first.Usage = totalUsage
				first.ToolCalls = totalToolCalls
				return first, nil
			}
		}
		res, rerr := r.runSingleReAct(ctx, accountID, p, instruction, history, tools, maxIterations)
		if res != nil {
			addUsage(res.Usage)
			res.Usage = totalUsage
			res.ToolCalls += totalToolCalls
		}
		return res, rerr
	}

	var plan *planOutput
	if called, args := sp.submitted(); called {
		parsed, perr := parseSubmittedPlan(args)
		if perr != nil {
			return fallbackDirect("malformed_submit_plan", true)
		}
		plan = parsed
	} else if tp, isPlan := textualPlanSignal(first.Text); isPlan {
		if tp == nil {
			return fallbackDirect("malformed_plan_text", true)
		}
		plan = tp
		emitPlan("plan_signal_text", "model wrote plan JSON as reply")
	} else {
		emitPlan("plan_skip", "reason=direct_reply")
		first.Usage = totalUsage
		return first, nil
	}
	if len(plan.Steps) <= 1 {
		return fallbackDirect("single_step_plan", true)
	}
	if cfg.HasCursorOutcome != nil && cfg.HasCursorOutcome() {
		// The first pass already handed work to Cursor; keep its reply.
		emitPlan("plan_cursor_handoff", "step=initial")
		first.Usage = totalUsage
		return first, nil
	}

	// Findings from the first pass (tool calls made before submit_plan,
	// or before a plan written as reply text) are carried into every
	// plan step, replan and the final synthesis.
	var carried []*Message
	if ca, ok := firstAg.(*chatAgent); ok && ca.mw != nil {
		trace, _ := ca.mw.snapshot()
		carried = carryFirstPassMessages(trace, firstHistory)
	}
	if len(carried) > 0 {
		emitPlan("plan_carry_first_pass", fmt.Sprintf("messages=%d", len(carried)))
	}

	planProfile := p
	if cfg.PlannerProfile != nil {
		planProfile = *cfg.PlannerProfile
	}
	planModel, err := r.buildModel(ctx, accountID, planProfile)
	if err != nil {
		return fallbackDirect("build_model_err="+err.Error(), true)
	}

	remaining := plan.Steps
	if len(remaining) > maxSteps {
		remaining = remaining[:maxSteps]
	}
	emitPlan("plan_created", formatPlanCreated(remaining))

	hooks := runHooksFromContext(ctx)
	emitProgress := func(text string) {
		if hooks != nil && hooks.OnProgressText != nil && !hooks.Background && strings.TrimSpace(text) != "" {
			hooks.OnProgressText(ctx, strings.TrimSpace(text))
		}
	}
	if plan.Ack != "" {
		emitProgress(plan.Ack)
	}

	// Replanner and synthesis send the same tool definitions as the
	// plan steps so their prompt prefix matches and the cache is reused.
	stepToolInfos := planToolInfos(ctx, tools)
	replanOpts := planToolOption(stepToolInfos)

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
	planStarted := time.Now()

	for len(remaining) > 0 && len(executed) < maxTotalSteps {
		if ctx.Err() != nil {
			return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
		}
		if len(executed) > 0 && hasUsefulStepOutput(executed) && budgetBelowSynthesisReserve(ctx, planStarted) {
			emitPlan("plan_budget_reserve", "skip remaining steps; synthesize from completed steps")
			break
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
			"- 若發現這其實是需要修改程式碼的任務，盡快透過 cursor_task 或其他 coding agent 實作，規劃寫進任務說明即可；定位前最多查 2～3 輪。委派同樣遵守全域指令的核准與安全規則，不得用來繞過權限。\n" +
			"- 這一步若呼叫了 cursor_task，Cursor 完成後、結束這一步之前，要在同一步內驗收：檢查變更內容、建置與測試是否符合需求，有問題就修正或交回處理。只是查現況、log 或原因時，自己排查。\n" +
			"- 完成後簡潔列出這一步查到的具體事實、關鍵數值／錯誤訊息，或說明卡在哪裡。\n" +
			"</plan-step>")

		stepHistory := planPrefix("", history, carried)
		stepHistory = append(stepHistory, UserMessage(sb.String()))

		stepRes, serr := r.runSingleReAct(stepCtx, accountID, p, instruction, stepHistory, tools, stepMaxIter)

		es := executedStep{Index: stepIdx, Step: curStep}
		if serr != nil {
			es.Err = serr.Error()
		}
		if stepRes != nil {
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
		if ctx.Err() != nil {
			// The deadline hit while this step ran. Keep whatever the step
			// produced, plus all earlier completed steps, instead of
			// discarding them.
			if strings.TrimSpace(es.Result) != "" {
				executed = append(executed, es)
				emitPlan("plan_step_end", formatPlanStepEnd(es))
			}
			return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
		}
		executed = append(executed, es)
		emitPlan("plan_step_end", formatPlanStepEnd(es))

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
		if hasUsefulStepOutput(executed) && budgetBelowSynthesisReserve(ctx, planStarted) {
			// Not enough budget left for a replan plus the final answer:
			// reserve the remaining time for final synthesis.
			emitPlan("plan_budget_reserve", "skip replan; synthesize from completed steps")
			break
		}
		replanUser := fmt.Sprintf("使用者原始要求：\n%s\n\n已完成步驟與結果：\n%s\n原定剩餘步驟：\n%s\n\n剩餘可重規劃次數：%d",
			userQuery, formatExecutedSteps(executed), strings.Join(remaining, "\n- "), maxReplans-replanCount)
		// Same [system, history, carried] prefix as the steps; the
		// replanner instructions move to the tail message.
		rpMsgs := planPrefix(instruction, history, carried)
		rpMsgs = append(rpMsgs, UserMessage(replannerSystemPrompt+"\n\n"+replanUser))
		rpRaw, rpOut, rpu, rperr := r.callPlanModel(ctx, accountID, planProfile, planModel, rpMsgs, replanOpts...)
		addUsage(rpu)
		if rperr != nil {
			if ctx.Err() != nil {
				return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
			}
			emitPlan("plan_replan_err", rperr.Error())
			if stepProblem && len(remaining) == 0 {
				break
			}
			continue
		}
		rp, rjerr := parseReplanResponse(rpRaw)
		if rjerr != nil && (replyToolCalls(rpOut) > 0 || strings.TrimSpace(rpRaw) == "") && ctx.Err() == nil {
			// The replanner answered with tool calls (or nothing) instead
			// of JSON. Retry once asking for JSON text only; the tool
			// calls are not executed. If the retry is still unusable,
			// the parse error below falls back to continuing the plan.
			emitPlan("plan_replan_retry", fmt.Sprintf("tool_calls=%d empty=%t", replyToolCalls(rpOut), strings.TrimSpace(rpRaw) == ""))
			retryMsgs := append(append([]*Message{}, rpMsgs...), UserMessage(replanTextOnlyRetry))
			raw2, _, u2, err2 := r.callPlanModel(ctx, accountID, planProfile, planModel, retryMsgs, replanOpts...)
			addUsage(u2)
			if err2 != nil && ctx.Err() != nil {
				return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
			}
			if err2 == nil {
				rpRaw = raw2
				rp, rjerr = parseReplanResponse(rpRaw)
			}
		}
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
				emitPlan("plan_replan", formatPlanReplan(replanCount, rp.Reason, remaining))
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
	synthMsgs := planPrefix(instruction, history, carried)
	synthMsgs = append(synthMsgs, UserMessage(
		"<plan-results>\n以下為多步驟排查與執行的實際結果：\n"+
			formatExecutedSteps(executed)+
			"\n請根據以上實際結果直接回覆對方，嚴格遵守系統指令的回覆風格（像群組真人聊天，一兩句講完結論，不列檔名、函式、PID、測試結果或長篇報告；若有步驟失敗或被阻擋，簡短說明卡在哪裡）。不要呼叫工具。\n</plan-results>"))

	synthOpts := planToolOption(stepToolInfos)
	var finalText string
	var synthOut *Message
	var su Usage
	var serr error
	if ctx.Err() != nil && hasUsefulStepOutput(executed) {
		// Deadline already expired: no model call can succeed, return the
		// completed step outputs directly.
		return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
	}
	finalText, synthOut, su, serr = r.callPlanModel(ctx, accountID, synthProfile, synthModel, synthMsgs, synthOpts...)
	addUsage(su)
	if serr == nil && (strings.TrimSpace(finalText) == "" || isProviderToolErrorText(finalText)) && ctx.Err() == nil {
		// Tool calls instead of text (an empty reply, or a provider
		// tool rejection returned as message content): retry once
		// asking for text only. Tool calls are not executed. If still
		// empty, fall back to the last step result below.
		emitPlan("plan_synth_retry", fmt.Sprintf("tool_calls=%d", replyToolCalls(synthOut)))
		retryMsgs := append(append([]*Message{}, synthMsgs...), UserMessage(synthTextOnlyRetry))
		text2, _, u2, err2 := r.callPlanModel(ctx, accountID, synthProfile, synthModel, retryMsgs, synthOpts...)
		addUsage(u2)
		if err2 == nil && !isProviderToolErrorText(text2) {
			finalText = text2
		} else if isProviderToolErrorText(finalText) {
			finalText = ""
		}
	}
	if serr != nil || strings.TrimSpace(finalText) == "" {
		if ctx.Err() != nil {
			return partialOrErr(ctx, executed, totalToolCalls, totalUsage, lastStopReason, emitPlan)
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

// planPrefix builds the shared prefix [system instruction?, history,
// carried first-pass messages]. Pass instruction "" when the caller is a
// ReAct run that prepends the system instruction itself.
func planPrefix(instruction string, history, carried []*Message) []*Message {
	out := make([]*Message, 0, len(history)+len(carried)+2)
	if strings.TrimSpace(instruction) != "" {
		out = append(out, SystemMessage(instruction))
	}
	out = append(out, history...)
	out = append(out, carried...)
	return out
}

// carryFirstPassMessages extracts the messages the initial ReAct pass
// generated after its input (the conversation history plus the trailing
// plan-decision guide), and removes the plan signal itself: the
// submit_plan call with its "plan received" result, and a plan written as
// reply text. Tool-call groups are kept only when every kept call has its
// result, and submit_plan calls are dropped from parallel groups, so the
// carried sequence stays valid for chat APIs.
func carryFirstPassMessages(trace, input []*Message) []*Message {
	start := 0
	for start < len(trace) && trace[start] != nil && trace[start].Role == schema.System {
		start++
	}
	start += len(input)
	if start >= len(trace) {
		return nil
	}
	gen := trace[start:]
	var out []*Message
	for i := 0; i < len(gen); {
		m := gen[i]
		if m == nil {
			i++
			continue
		}
		if m.Role == schema.Assistant && len(m.ToolCalls) > 0 {
			j := i + 1
			results := map[string]*Message{}
			var order []*Message
			for j < len(gen) && gen[j] != nil && gen[j].Role == schema.Tool {
				results[gen[j].ToolCallID] = gen[j]
				order = append(order, gen[j])
				j++
			}
			var keepCalls []schema.ToolCall
			var keepResults []*Message
			complete := true
			for k, tc := range m.ToolCalls {
				if tc.Function.Name == submitPlanToolName {
					continue
				}
				res, ok := results[tc.ID]
				if !ok && tc.ID == "" && k < len(order) {
					res, ok = order[k], true
				}
				if !ok {
					complete = false
					break
				}
				keepCalls = append(keepCalls, tc)
				keepResults = append(keepResults, res)
			}
			if complete && len(keepCalls) > 0 {
				cp := *m
				cp.ToolCalls = keepCalls
				out = append(out, &cp)
				out = append(out, keepResults...)
			}
			i = j
			continue
		}
		i++
		if m.Role == schema.Tool || m.Role == schema.System {
			continue // orphan tool result or stray system message
		}
		if strings.HasPrefix(strings.TrimSpace(m.Content), "<system-reminder>") {
			continue // loop-control reminders are not findings
		}
		if m.Role == schema.User && strings.Contains(m.Content, "<plan-decision>") {
			continue
		}
		if m.Role == schema.Assistant {
			if _, isPlan := textualPlanSignal(m.Content); isPlan {
				continue
			}
		}
		cp := *m
		out = append(out, &cp)
	}
	return out
}

// planStepResultMaxRunes bounds the step result stored in plan_step_end.
const planStepResultMaxRunes = 2000

// formatPlanStepEnd renders a finished plan step for the job monitor,
// including a bounded copy of the step's own result so the admin can
// show what each step found.
func formatPlanStepEnd(es executedStep) string {
	out := fmt.Sprintf("step=%d tool_calls=%d stop=%s err=%s", es.Index, es.ToolCalls, es.StopReason, es.Err)
	res := strings.TrimSpace(es.Result)
	if res == "" {
		return out
	}
	if r := []rune(res); len(r) > planStepResultMaxRunes {
		res = string(r[:planStepResultMaxRunes]) + "…（結果過長已截斷）"
	}
	return out + "\nresult:\n" + res
}

// formatPlanCreated lists the plan one step per numbered line so the
// admin job page can show the whole plan.
func formatPlanCreated(steps []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "steps=%d", len(steps))
	for i, st := range steps {
		fmt.Fprintf(&b, "\n%d. %s", i+1, strings.TrimSpace(st))
	}
	return b.String()
}

// formatPlanReplan lists the revised remaining steps one per numbered line.
func formatPlanReplan(count int, reason string, steps []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "count=%d reason=%s", count, strings.ReplaceAll(strings.TrimSpace(reason), "\n", " "))
	for i, st := range steps {
		fmt.Fprintf(&b, "\n%d. %s", i+1, strings.TrimSpace(st))
	}
	return b.String()
}

// planSynthesisReserve is the time kept before the job deadline for the
// final synthesis, so completed step results are turned into an answer
// instead of being lost when the hard limit hits during replanning.
const planSynthesisReserve = 60 * time.Second

// budgetBelowSynthesisReserve reports whether the job deadline is within
// the synthesis reserve. Jobs whose whole budget is not comfortably larger
// than the reserve (short test deadlines) are not affected.
func budgetBelowSynthesisReserve(ctx context.Context, started time.Time) bool {
	dl, ok := ctx.Deadline()
	if !ok {
		return false
	}
	if dl.Sub(started) <= planSynthesisReserve+30*time.Second {
		return false
	}
	return time.Until(dl) <= planSynthesisReserve
}

func hasUsefulStepOutput(executed []executedStep) bool {
	for _, es := range executed {
		if strings.TrimSpace(es.Result) != "" {
			return true
		}
	}
	return false
}

// formatPartialPlanResults builds a user-facing reply from the completed
// plan steps when the run ran out of time before final synthesis.
func formatPartialPlanResults(executed []executedStep) string {
	var useful []executedStep
	for _, es := range executed {
		if strings.TrimSpace(es.Result) != "" {
			useful = append(useful, es)
		}
	}
	if len(useful) == 0 {
		return ""
	}
	if len(useful) == 1 {
		return "時間到了，先把目前查到的結果給你：\n" + strings.TrimSpace(useful[0].Result)
	}
	var sb strings.Builder
	sb.WriteString("時間到了，先把目前已完成步驟查到的結果整理給你：")
	for _, es := range useful {
		fmt.Fprintf(&sb, "\n\n%d. %s\n%s", es.Index, strings.TrimSpace(es.Step), strings.TrimSpace(es.Result))
	}
	return sb.String()
}

// partialOrErr returns the completed step outputs as a partial result when
// the context ended and at least one step produced output; otherwise it
// returns the context error.
func partialOrErr(ctx context.Context, executed []executedStep, toolCalls int, usage Usage, stopReason string, emitPlan func(string, string)) (*Result, error) {
	// Only a deadline preserves partial output; a user/admin cancel must
	// stay canceled (and silent).
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if text := formatPartialPlanResults(executed); text != "" {
			if emitPlan != nil {
				emitPlan("plan_partial_result", fmt.Sprintf("steps_executed=%d err=%v", len(executed), ctx.Err()))
			}
			if stopReason == "" {
				stopReason = "time_budget"
			}
			return &Result{Text: text, ToolCalls: toolCalls, Usage: usage, StopReason: stopReason}, nil
		}
	}
	return nil, ctx.Err()
}
