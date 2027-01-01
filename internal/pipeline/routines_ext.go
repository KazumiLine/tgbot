package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/scheduler"
	"tgagent/internal/tools"
)

// utilityProfile resolves the account's utility model profile (falls
// back to the main profile).
func (s *Service) utilityProfile(acct *Account) (*agent.Profile, error) {
	id := acct.UtilityProfileID
	if id == "" {
		id = acct.ModelProfileID
	}
	return s.LoadProfile(id)
}

func (s *Service) generateUtility(ctx context.Context, acct *Account, system, user string) (string, error) {
	util, err := s.utilityProfile(acct)
	if err != nil {
		return "", err
	}
	return s.Runner.Generate(ctx, acct.ID, *util, system, user)
}

// judgeYesNo asks the utility model a yes/no question. On any failure
// it returns fallback (callers pick the safe default).
func (s *Service) judgeYesNo(ctx context.Context, acct *Account, question string, fallback bool) bool {
	out, err := s.generateUtility(ctx, acct,
		"你是判斷器。只回答 yes 或 no，不要其他文字。", question)
	if err != nil {
		return fallback
	}
	out = strings.TrimSpace(strings.ToLower(out))
	if strings.HasPrefix(out, "yes") {
		return true
	}
	if strings.HasPrefix(out, "no") {
		return false
	}
	return fallback
}

// --- Event-triggered routines ---

const (
	eventHourlyCap   = 30               // per account
	eventMergeWindow = 60 * time.Second // burst merge per routine
)

// maybeEventRoutines checks enabled event routines against a new
// message (async; never blocks the chat pipeline). The natural-language
// condition is judged by the utility model; bursts for the same routine
// merge within eventMergeWindow and each account is capped at
// eventHourlyCap event triggers per hour.
func (s *Service) maybeEventRoutines(msg core.IncomingMessage) {
	if s.Scheduler == nil || strings.TrimSpace(msg.Text) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		s.checkEventRoutines(ctx, msg)
	}()
}

func (s *Service) checkEventRoutines(ctx context.Context, msg core.IncomingMessage) {
	routines, err := s.Scheduler.ListEventRoutines(msg.AccountID)
	if err != nil || len(routines) == 0 {
		return
	}
	acct, err := s.LoadAccount(msg.AccountID)
	if err != nil || !acct.Enabled {
		return
	}
	for _, r := range routines {
		matched := s.judgeYesNo(ctx, acct, fmt.Sprintf(
			"條件：%s\n新訊息（%s）：%s\n這則訊息是否符合條件？", r.TriggerCondition, msg.SenderName, msg.Text),
			keywordMatch(r.TriggerCondition, msg.Text))
		if !matched {
			continue
		}
		if !s.claimEventSlot(msg.AccountID, r.ID) {
			s.Store.Log("info", fmt.Sprintf(
				"event routine %s merged/capped (burst merge %s, hourly cap %d)",
				r.ID, eventMergeWindow, eventHourlyCap))
			continue
		}
		s.Store.Audit(msg.AccountID, "routine", "event_trigger", r.ID, msg.Text, "")
		extra := fmt.Sprintf("[觸發事件] %s 在 chat %d 說：%s", msg.SenderName, msg.ChatID, msg.Text)
		if err := s.Scheduler.Trigger(ctx, msg.AccountID, r.ID, extra); err != nil {
			s.Store.Log("warn", "event routine trigger: "+err.Error())
		}
	}
}

// claimEventSlot enforces burst merge + hourly cap; records the slot.
func (s *Service) claimEventSlot(accountID, routineID string) bool {
	now := time.Now()
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if s.lastEvent == nil {
		s.lastEvent = map[string]time.Time{}
	}
	if s.eventTimes == nil {
		s.eventTimes = map[string][]time.Time{}
	}
	if last, ok := s.lastEvent[routineID]; ok && now.Sub(last) < eventMergeWindow {
		return false
	}
	cutoff := now.Add(-time.Hour)
	kept := s.eventTimes[accountID][:0]
	for _, t := range s.eventTimes[accountID] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.eventTimes[accountID] = kept
	if len(kept) >= eventHourlyCap {
		return false
	}
	s.eventTimes[accountID] = append(kept, now)
	s.lastEvent[routineID] = now
	return true
}

// keywordMatch is the no-utility-model fallback for condition checks:
// any condition token (latin word or CJK bigram) appearing in the text.
func keywordMatch(condition, text string) bool {
	for _, tok := range queryTokens(condition) {
		if strings.Contains(strings.ToLower(text), tok) {
			return true
		}
	}
	return false
}

// queryTokens splits text into latin words (>=2 chars) and CJK bigrams.
func queryTokens(text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	var word []rune
	var cjk []rune
	flushWord := func() {
		if len(word) >= 2 {
			add(strings.ToLower(string(word)))
		}
		word = nil
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			add(string(cjk[i : i+2]))
		}
		if len(cjk) == 1 {
			add(string(cjk))
		}
		cjk = nil
	}
	for _, r := range text {
		switch {
		case r >= 0x4e00 && r <= 0x9fff:
			flushWord()
			cjk = append(cjk, r)
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			flushCJK()
			word = append(word, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

// --- Natural-language routine creation (operator: 排程 <描述>) ---
//
// The schedule_create_nl tool surface belongs to the tools group; the
// pipeline-side equivalent shipped here is the operator command
// 「排程 <自然語言>」: utility model parses to JSON, fields are
// validated, and only then is the routine written. Parse/validation
// failure writes nothing and replies with the error.

type nlSchedule struct {
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	Prompt           string `json:"prompt"`
	ChatID           int64  `json:"chat_id"`
	IntervalMinutes  int    `json:"interval_minutes"`
	CronExpr         string `json:"cron_expr"`
	RunAt            string `json:"run_at"`
	Timezone         string `json:"timezone"`
	TriggerType      string `json:"trigger_type"`
	TriggerCondition string `json:"trigger_condition"`
	Outcome          string `json:"outcome"`
}

func parseNLSchedule(out string) (*nlSchedule, error) {
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("utility model did not return JSON")
	}
	var spec nlSchedule
	if err := json.Unmarshal([]byte(out[start:end+1]), &spec); err != nil {
		return nil, fmt.Errorf("parse schedule JSON: %w", err)
	}
	if err := validateNLSchedule(&spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func validateNLSchedule(spec *nlSchedule) error {
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Prompt = strings.TrimSpace(spec.Prompt)
	if spec.Name == "" {
		return fmt.Errorf("name is required")
	}
	if spec.Prompt == "" {
		return fmt.Errorf("prompt is required")
	}
	if spec.Kind == "" {
		spec.Kind = "routine"
	}
	switch spec.Kind {
	case "routine", "proactive", "heartbeat", "goal":
	default:
		return fmt.Errorf("unknown kind %q", spec.Kind)
	}
	switch spec.TriggerType {
	case "", "schedule", "event", "webhook":
	default:
		return fmt.Errorf("unknown trigger_type %q", spec.TriggerType)
	}
	if spec.TriggerType == "event" && strings.TrimSpace(spec.TriggerCondition) == "" {
		return fmt.Errorf("event trigger requires trigger_condition")
	}
	if spec.Kind == "goal" && strings.TrimSpace(spec.Outcome) == "" {
		return fmt.Errorf("goal kind requires outcome")
	}
	spec.CronExpr = strings.TrimSpace(spec.CronExpr)
	spec.RunAt = strings.TrimSpace(spec.RunAt)
	spec.Timezone = strings.TrimSpace(spec.Timezone)
	if spec.Timezone == "" {
		spec.Timezone = scheduler.DefaultTimezone
	}
	if spec.TriggerType == "" || spec.TriggerType == "schedule" {
		if spec.CronExpr != "" && spec.RunAt != "" {
			return fmt.Errorf("cannot set both cron_expr and run_at")
		}
		if spec.CronExpr != "" {
			if _, err := scheduler.ParseCron(spec.CronExpr); err != nil {
				return err
			}
		} else if spec.RunAt != "" {
			loc, err := scheduler.LoadLocation(spec.Timezone)
			if err != nil {
				return err
			}
			if _, err := scheduler.ParseRunAt(spec.RunAt, time.Now(), loc); err != nil {
				return err
			}
		} else {
			if spec.IntervalMinutes == 0 {
				spec.IntervalMinutes = 60
			}
			if spec.IntervalMinutes < 15 {
				return fmt.Errorf("interval_minutes must be >= 15 (got %d)", spec.IntervalMinutes)
			}
		}
	}
	return nil
}

func (s *Service) createRoutineNL(ctx context.Context, msg core.IncomingMessage, description string) string {
	if s.Scheduler == nil {
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "schedule: scheduler not enabled")
		return "排程失敗：排程功能目前沒開"
	}
	acct, err := s.LoadAccount(msg.AccountID)
	if err != nil {
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "schedule: load account: "+err.Error())
		return "排程失敗：沒有寫入"
	}
	loc, _ := scheduler.LoadLocation(scheduler.DefaultTimezone)
	nowTaipei := time.Now().In(loc).Format("2006-01-02 15:04 (MST)")
	out, err := s.generateUtility(ctx, acct,
		"目前台北時間："+nowTaipei+"。把操作者的排程描述轉成 JSON，只輸出 JSON："+
			"{\"name\":\"短名稱\",\"kind\":\"routine|proactive|heartbeat|goal\",\"prompt\":\"要做的事\","+
			"\"chat_id\":0,\"interval_minutes\":60,\"cron_expr\":\"\",\"run_at\":\"\",\"timezone\":\"Asia/Taipei\","+
			"\"trigger_type\":\"schedule|event|webhook\",\"trigger_condition\":\"event 時的自然語言條件\",\"outcome\":\"goal 時的達成定義\"}。"+
			"若是固定每天/每週幾點執行請填 5 欄 cron_expr（如 '0 9 * * *'）；若是一次性提醒請填 run_at（如 '2026-12-22 09:00' 或 '+30m'）；若為固定間隔則填 interval_minutes（至少15）。",
		description)
	if err != nil {
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "schedule: parse model error: "+err.Error())
		return "排程失敗：我這邊剛剛沒處理好，沒有寫入，晚點再試一次。"
	}
	spec, err := parseNLSchedule(out)
	if err != nil {
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "schedule: parse/validate failed: "+err.Error())
		return "排程失敗：我沒辦法確定時間或內容，沒有寫入，可以再說清楚一點嗎？"
	}
	chatID := spec.ChatID
	if chatID == 0 {
		chatID = msg.ChatID
	}
	r, err := s.Scheduler.CreateFull(scheduler.Routine{
		AccountID: msg.AccountID, Name: spec.Name, Kind: spec.Kind, Prompt: spec.Prompt,
		ChatID: chatID, IntervalMinutes: spec.IntervalMinutes,
		CronExpr: spec.CronExpr, RunAt: spec.RunAt, Timezone: spec.Timezone,
		Enabled:     true,
		TriggerType: spec.TriggerType, TriggerCondition: spec.TriggerCondition, Outcome: spec.Outcome,
	})
	if err != nil {
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "schedule: create failed: "+err.Error())
		return "排程失敗：沒有寫入"
	}
	schedDesc := fmt.Sprintf("interval=%dm", r.IntervalMinutes)
	if r.CronExpr != "" {
		schedDesc = fmt.Sprintf("cron=%q (%s)", r.CronExpr, r.Timezone)
	} else if r.RunAt != "" {
		schedDesc = fmt.Sprintf("once=%s", r.RunAt)
	}
	return fmt.Sprintf("已建立排程 id=%s name=%s kind=%s trigger=%s %s next=%s",
		r.ID, r.Name, r.Kind, triggerLabel(r.TriggerType), schedDesc, r.NextRunAt)
}

func triggerLabel(t string) string {
	if t == "" {
		return "schedule"
	}
	return t
}

// --- Goal outcome judging ---

// judgeGoalAchieved asks the utility model whether a goal routine's
// outcome is met by this run's result. Only kind='goal' uses this;
// plain routines are never disabled by completion claims.
func (s *Service) judgeGoalAchieved(ctx context.Context, acct *Account, r scheduler.Routine, result string) bool {
	return s.judgeYesNo(ctx, acct, fmt.Sprintf(
		"目標達成定義：%s\n本次執行結果：%s\n目標是否已達成？證據不足回答 no。",
		r.Outcome, result), false)
}

// --- Handoff execution (Deps.Handoff) ---

const maxHandoffDepth = 3

// handoff runs one turn as the target account (its persona/model),
// initiator=handoff, depth+1. The result is returned verbatim, labeled
// with the author account; failures return errors (never silent).
func (s *Service) handoff(ctx context.Context, tc core.ToolContext, to, task, bounds, expected string, depth int) (string, error) {
	if depth >= maxHandoffDepth {
		return "", fmt.Errorf("handoff depth limit (%d) reached", maxHandoffDepth)
	}
	target, err := s.LoadAccount(to)
	if err != nil {
		// Allow addressing by account name as a convenience.
		var id string
		if qerr := s.Store.DB().QueryRow(`SELECT id FROM accounts WHERE name=?`, to).Scan(&id); qerr == nil {
			target, err = s.LoadAccount(id)
		}
	}
	if err != nil {
		return "", fmt.Errorf("handoff target account %q not found", to)
	}
	if !target.Enabled {
		return "", fmt.Errorf("handoff target account %q is disabled", to)
	}
	profile, err := s.LoadProfile(target.ModelProfileID)
	if err != nil {
		return "", fmt.Errorf("handoff target %q has no model profile: %w", to, err)
	}
	var taskText strings.Builder
	taskText.WriteString("你收到其他帳號的委派任務。\n任務：" + task + "\n")
	if strings.TrimSpace(bounds) != "" {
		taskText.WriteString("邊界（不得超出）：" + bounds + "\n")
	}
	if strings.TrimSpace(expected) != "" {
		taskText.WriteString("期望回覆格式：" + expected + "\n")
	}
	msg := core.IncomingMessage{
		AccountID: target.ID, ChatID: tc.ChatID, ChatType: "private",
		SenderName: "handoff:" + tc.AccountID, Text: taskText.String(), At: time.Now(),
	}
	// History: target's own approved memories as context data + task.
	// Deliberately not the source chat history (no cross-account leak).
	var history []*agent.Message
	if mems := s.prefixMemories(target, tc.ChatID, "private"); len(mems) > 0 {
		history = append(history, agent.UserMessage(memoryContextMessage(mems)))
	}
	history = append(history, agent.UserMessage(taskText.String()))
	// Retrieval mode: relevant memories last, after the task text.
	if rb := s.retrievedMemoryBlock(context.Background(), target, tc.ChatID, "private", taskText.String()); rb != "" {
		history = append(history, agent.UserMessage(rb))
	}
	pol := chatPolicy{Found: true, Accepted: true}
	text, err := s.runAgent(ctx, target, profile, msg, pol, runOptions{
		initiator:       "handoff",
		readOnly:        tc.ReadOnly, // proactive delegation stays read-only
		fullAccess:      false,
		suppressSend:    true,
		skipLearning:    true,
		handoffDepth:    depth + 1,
		historyOverride: history,
	})
	if err != nil {
		return "", fmt.Errorf("handoff to %s failed: %w", target.ID, err)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("handoff target %s returned an empty result", target.ID)
	}
	s.Store.Audit(target.ID, "handoff", "message_bot",
		fmt.Sprintf("from=%s task=%s", tc.AccountID, task), text, "")
	return fmt.Sprintf("[作者帳號: %s (%s)]\n%s", target.Name, target.ID, text), nil
}

// --- Tool narrowing selector (Deps.ToolSelector) ---

var coreToolNames = map[string]bool{
	"search_tools": true, "call_tool": true, "skill_read": true, "ask_person": true,
}

// toolSelectorTimeout bounds one tool-selection model call so an
// unreachable or hung selector endpoint cannot stall the turn.
// Overridable in tests.
var toolSelectorTimeout = 18 * time.Second

// makeToolSelector builds the tool selector. Model order:
//
//	primary selector profile (if set) -> fallback selector profile (if
//	set) -> utility model (only when the primary is not set, or the
//	utility model was not already tried) -> keyword scoring.
//
// With both selector profiles empty this is exactly the old behavior:
// utility model, then keyword scoring. A call fails when the profile
// cannot be loaded, the request errors or times out, the output is not
// a JSON array, or it contains no valid tool names. Core discovery
// tools are always kept.
// categoryToolSelector narrows the catalog deterministically to the
// merged context-select judgment's tool categories (chat always kept).
// Zero model calls: the judgment already happened in context-select.
func categoryToolSelector(categories []string) func(query string, catalog []tools.Spec) []string {
	want := map[string]bool{tools.CatChat: true}
	for _, c := range categories {
		want[c] = true
	}
	return func(query string, catalog []tools.Spec) []string {
		var names []string
		for _, spec := range catalog {
			if want[spec.Category] {
				names = append(names, spec.Name)
			}
		}
		if len(names) == 0 {
			names = keywordSelectTools(query, catalog, 12)
		}
		return withCoreTools(names, catalog)
	}
}

func (s *Service) makeToolSelector(ctx context.Context, acct *Account) func(query string, catalog []tools.Spec) []string {
	return func(query string, catalog []tools.Spec) []string {
		names, abstained := s.selectTools(ctx, acct, query, catalog)
		if !abstained && len(names) == 0 {
			names = keywordSelectTools(query, catalog, 12)
		}
		return withCoreTools(names, catalog)
	}
}

func (s *Service) selectTools(ctx context.Context, acct *Account, query string, catalog []tools.Spec) ([]string, bool) {
	if names, abstained := s.selectToolsDecision(ctx, acct, query, catalog); abstained {
		return nil, true
	} else if len(names) > 0 {
		return names, false
	}
	primary := acct.ToolSelectorProfileID
	fallback := acct.ToolSelectorFallbackProfileID
	if primary == "" && fallback == "" {
		return s.selectToolsUtility(ctx, acct, query, catalog), false
	}
	tried := map[string]bool{}
	attempt := func(role, id string) []string {
		if id == "" || tried[id] {
			return nil
		}
		tried[id] = true
		p, err := s.LoadProfile(id)
		if err != nil {
			s.Store.LogChat("warn", acct.ID, 0, fmt.Sprintf("tool selector: %s profile %s unavailable: %v", role, id, err))
			return nil
		}
		cctx, cancel := context.WithTimeout(ctx, toolSelectorTimeout)
		defer cancel()
		names, reason := s.selectToolsWithProfile(cctx, acct, *p, query, catalog)
		if len(names) == 0 {
			s.Store.LogChat("warn", acct.ID, 0, fmt.Sprintf("tool selector: %s model %s (%s) failed: %s", role, p.Name, p.Model, reason))
			return nil
		}
		s.Store.LogChat("info", acct.ID, 0, fmt.Sprintf("tool selector: used %s model %s (%s), thinking=%s, picked=%d", role, p.Name, p.Model, thinkingLabel(p.DisableThinking), len(names)))
		return names
	}
	if names := attempt("primary", primary); len(names) > 0 {
		return names, false
	}
	if names := attempt("fallback", fallback); len(names) > 0 {
		return names, false
	}
	// Never worse than before: the utility model gets a try unless it
	// was already tried as primary/fallback.
	utilID := acct.UtilityProfileID
	if utilID == "" {
		utilID = acct.ModelProfileID
	}
	if utilID != "" && !tried[utilID] {
		if names := attempt("utility", utilID); len(names) > 0 {
			return names, false
		}
	}
	s.Store.LogChat("warn", acct.ID, 0, "tool selector: all model attempts failed, using keyword selection")
	return nil, false
}

// selectToolsDecision scores catalog tools with the configured decision model
// (Gemini Decision 2 or Cloudflare Clef-2), including a needs_tool abstention
// question in the same request.
//
// Returns (nil, true) when the model explicitly decides no external/non-core
// tools are needed so selectTools skips utility/keyword fallbacks.
// Returns (nil, false) on disabled/error or when needs_tool >= threshold yet
// zero catalog tools passed the threshold, allowing fallback to the legacy chain.
func (s *Service) selectToolsDecision(ctx context.Context, acct *Account, query string, catalog []tools.Spec) ([]string, bool) {
	dec := s.decisionService()
	if dec == nil || len(catalog) == 0 || strings.TrimSpace(query) == "" {
		return nil, false
	}
	cfg := dec.Config()
	if dec.Override == nil && (cfg.Provider == decision.ProviderOff || !cfg.ToolSelection) {
		return nil, false
	}
	if dec.Override != nil && !cfg.ToolSelection {
		return nil, false
	}
	qs := make(map[string]decision.Question, len(catalog)+1)
	qs["needs_tool"] = decision.Question{
		Type:         "noul",
		Instructions: "回答這個使用者需求是否需要呼叫任何外部工具或非核心工具？（純聊天、問候、簡單知識問答、可直接依對話回覆的問題不需要工具）",
		NoulCriteria: &decision.NoulCriteria{
			True:  "需要呼叫外部或非核心工具（例如查詢系統、讀寫檔案、執行指令、查資料庫、操作瀏覽器/排程/錢包等）才能完成",
			False: "不需要呼叫額外工具，直接對話回覆或僅用核心工具即可處理",
		},
	}
	idToName := make(map[string]string, len(catalog))
	for i, spec := range catalog {
		qid := fmt.Sprintf("t_%d", i)
		idToName[qid] = spec.Name
		qs[qid] = decision.Question{
			Type:         "noul",
			Instructions: fmt.Sprintf("完成這個使用者需求是否需要使用工具 %s（%s）？", spec.Name, spec.Desc),
			NoulCriteria: &decision.NoulCriteria{
				True:  "完成此使用者需求需要呼叫這個工具",
				False: "不需要這個工具即可處理",
			},
		}
	}
	resp, err := dec.Decide(ctx, decision.Request{
		State:     "使用者需求：\n" + query,
		Questions: qs,
	})
	if err != nil {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, 0, fmt.Sprintf("tool selector: decision provider=%s failed (%v), falling back", cfg.Provider, err))
		}
		return nil, false
	}
	needsAns, hasNeeds := resp.Answers["needs_tool"]
	type scoredTool struct {
		name string
		prob float64
	}
	var picked []scoredTool
	for qid, name := range idToName {
		if ans, ok := resp.Answers[qid]; ok && ans.Noul >= cfg.ToolThreshold {
			picked = append(picked, scoredTool{name: name, prob: ans.Noul})
		}
	}
	sort.Slice(picked, func(i, j int) bool {
		if picked[i].prob != picked[j].prob {
			return picked[i].prob > picked[j].prob
		}
		return picked[i].name < picked[j].name
	})
	if len(picked) > 12 {
		picked = picked[:12]
	}
	if hasNeeds && needsAns.Noul < cfg.ToolThreshold {
		if s.Store != nil {
			s.Store.LogChat("info", acct.ID, 0, fmt.Sprintf("tool selector: decision provider=%s model=%s needs_tool=%.3f abstained=true (thresh=%.2f, raw_picked=%d)", resp.Provider, resp.Model, needsAns.Noul, cfg.ToolThreshold, len(picked)))
		}
		return nil, true
	}
	if len(picked) == 0 {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, 0, fmt.Sprintf("tool selector: decision provider=%s model=%s needs_tool=%.3f abstained=false picked 0 tools (thresh=%.2f), falling back", resp.Provider, resp.Model, needsAns.Noul, cfg.ToolThreshold))
		}
		return nil, false
	}
	names := make([]string, len(picked))
	for i, p := range picked {
		names[i] = p.name
	}
	if s.Store != nil {
		s.Store.LogChat("info", acct.ID, 0, fmt.Sprintf("tool selector: used decision provider=%s model=%s needs_tool=%.3f abstained=false picked=%d (thresh=%.2f)", resp.Provider, resp.Model, needsAns.Noul, len(names), cfg.ToolThreshold))
	}
	return names, false
}

func thinkingLabel(disabled bool) string {
	if disabled {
		return "off"
	}
	return "on"
}

func (s *Service) selectToolsUtility(ctx context.Context, acct *Account, query string, catalog []tools.Spec) []string {
	util, err := s.utilityProfile(acct)
	if err != nil {
		return nil
	}
	names, _ := s.selectToolsWithProfile(ctx, acct, *util, query, catalog)
	return names
}

// selectToolsWithProfile asks profile p to pick tools. It returns the
// valid picked names, or nil plus a short failure reason.
func (s *Service) selectToolsWithProfile(ctx context.Context, acct *Account, p agent.Profile, query string, catalog []tools.Spec) ([]string, string) {
	var sb strings.Builder
	for _, spec := range catalog {
		fmt.Fprintf(&sb, "- %s: %s\n", spec.Name, spec.Desc)
	}
	out, err := s.Runner.Generate(ctx, acct.ID, p,
		"你是工具選擇器。依使用者需求從目錄挑最相關的工具（最多12個）。"+
			"只輸出 JSON 陣列的工具名，例如 [\"bash\",\"file_read\"]。",
		"需求："+query+"\n工具目錄：\n"+sb.String())
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, "timeout"
		}
		return nil, "request error: " + err.Error()
	}
	start := strings.Index(out, "[")
	end := strings.LastIndex(out, "]")
	if start < 0 || end <= start {
		return nil, "output is not a JSON array"
	}
	var picked []string
	if err := json.Unmarshal([]byte(out[start:end+1]), &picked); err != nil {
		return nil, "output is not a JSON array of tool names"
	}
	valid := map[string]bool{}
	for _, spec := range catalog {
		valid[spec.Name] = true
	}
	var names []string
	for _, n := range picked {
		if valid[n] && len(names) < 12 {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, "no valid tool names"
	}
	return names, ""
}

// keywordSelectTools scores catalog entries by token overlap with the
// query (name hits weigh more than description hits).
func keywordSelectTools(query string, catalog []tools.Spec, limit int) []string {
	tokens := queryTokens(query)
	type scored struct {
		name  string
		score int
	}
	var all []scored
	for _, spec := range catalog {
		score := 0
		name := strings.ToLower(spec.Name)
		desc := strings.ToLower(spec.Desc)
		for _, tok := range tokens {
			if strings.Contains(name, tok) {
				score += 3
			}
			if strings.Contains(desc, tok) {
				score++
			}
		}
		if score > 0 {
			all = append(all, scored{spec.Name, score})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return all[i].name < all[j].name
	})
	var names []string
	for _, sc := range all {
		if len(names) >= limit {
			break
		}
		names = append(names, sc.name)
	}
	return names
}

func withCoreTools(names []string, catalog []tools.Spec) []string {
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, spec := range catalog {
		if coreToolNames[spec.Name] && !have[spec.Name] {
			names = append(names, spec.Name)
		}
	}
	return names
}
