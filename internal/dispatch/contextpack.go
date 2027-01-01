package dispatch

import (
	"fmt"
	"sort"
	"strings"
)

// Context-pack assembly (§4.2). The assembler is pure: pipeline gathers
// rules/memories/history (with elision already applied to history text)
// and this package renders the bounded pack with deterministic trimming:
// history window oldest first, then low-score memories, then guide rules.
// Hard rules and the brief are never trimmed. Every trim leaves a trace
// line so the subagent knows what was omitted and can use the read-only
// escape-hatch tools (memory_search / history_search /
// archival_memory_search) instead of guessing.

// PackBudgetTokens is the context-pack size ceiling (§4.2: ≤6k tokens).
const PackBudgetTokens = 6000

// RuleInput is one current-rule slice candidate.
type RuleInput struct {
	ID        string
	Content   string
	Level     string // hard|explicit|guide
	Scope     string
	Format    bool // format-section rule (G5: only for generate tasks)
	Pinned    bool
	ValidFrom string
}

// MemoryInput is one relevant-memory candidate with its selection score.
type MemoryInput struct {
	ID        string
	Content   string
	Score     float64
	Source    string // scope|retrieval|pinned
	ValidFrom string
	Pinned    bool
}

// HistoryInput is one verbatim history message (already elided upstream).
type HistoryInput struct {
	ID       int64
	Sender   string
	Content  string
	Selected bool // explicitly selected id: trimmed last within history
}

// PackInput is everything the assembler needs.
type PackInput struct {
	TaskID        string
	Brief         Brief
	Rules         []RuleInput
	Memories      []MemoryInput
	History       []HistoryInput
	PinnedDigest  []string
	Identity      string // speaker identity card (private notes pre-filtered)
	ToolAllowlist []string
	ReadOnly      bool
	FullAccess    bool
	TokenBudget   int64
	Depth         int
	// InjectFormat mirrors the G5 classification: format-section rules
	// only ride along for generate-class tasks.
	InjectFormat bool
	// ParentPlan is the parent task's plan/todo digest (recitation).
	ParentPlan string
	// CheckpointDigest lists already-completed steps on a resumed task
	// so the subagent continues instead of redoing them.
	CheckpointDigest string
	// SteerNotes are steer/answer payloads received while parked/running.
	SteerNotes []string
	// BudgetTokens overrides PackBudgetTokens when >0 (tests).
	BudgetTokens int
}

type packSection struct {
	title string
	lines []string
	// trimmable lines are dropped from the front (oldest/lowest value)
	// in the order sections are visited by the trimmer.
}

// AssembleContextPack renders the bounded task context pack.
func AssembleContextPack(in PackInput) *ContextPack {
	budget := in.BudgetTokens
	if budget <= 0 {
		budget = PackBudgetTokens
	}
	briefLines := briefSectionLines(in)
	identityLines := identitySectionLines(in)
	contractLines := contractSectionLines(in)

	// Rules: hard always; format rules only when InjectFormat; guide
	// rules are the last trim tier, explicit rules are kept.
	var hardRules, explicitRules, guideRules []RuleInput
	var ruleIDs []string
	formatOmitted := 0
	for _, r := range in.Rules {
		if r.Format && !in.InjectFormat && r.Level != "hard" {
			formatOmitted++
			continue
		}
		switch r.Level {
		case "hard":
			hardRules = append(hardRules, r)
		case "guide":
			guideRules = append(guideRules, r)
		default:
			explicitRules = append(explicitRules, r)
		}
	}
	ruleLine := func(r RuleInput) string {
		tag := "[" + r.Level
		if r.Scope != "" {
			tag += "·" + r.Scope
		}
		tag += "] "
		if r.ValidFrom != "" {
			vf := r.ValidFrom
			if len(vf) > 16 {
				vf = vf[:16]
			}
			tag += "[生效 " + strings.Replace(vf, "T", " ", 1) + "] "
		}
		return "- " + tag + strings.TrimSpace(r.Content)
	}
	hardLines := mapLines(hardRules, ruleLine)
	explicitLines := mapLines(explicitRules, ruleLine)
	guideLines := mapLines(guideRules, ruleLine)

	// Memories: pinned first, then score descending (trim drops the tail).
	mems := append([]MemoryInput(nil), in.Memories...)
	sort.SliceStable(mems, func(i, j int) bool {
		if mems[i].Pinned != mems[j].Pinned {
			return mems[i].Pinned
		}
		return mems[i].Score > mems[j].Score
	})
	memLine := func(m MemoryInput) string {
		line := "- "
		if m.ValidFrom != "" {
			vf := m.ValidFrom
			if len(vf) > 16 {
				vf = vf[:16]
			}
			line += "[生效 " + strings.Replace(vf, "T", " ", 1) + "] "
		}
		line += strings.TrimSpace(m.Content)
		if m.ID != "" {
			line += " (id=" + m.ID + ")"
		}
		return line
	}
	memLines := mapLines(mems, memLine)

	// History: chronological; non-selected oldest trimmed first, then
	// selected oldest. Keep parallel slices for id accounting.
	hist := append([]HistoryInput(nil), in.History...)
	histLine := func(h HistoryInput) string {
		sender := h.Sender
		if sender == "" {
			sender = "user"
		}
		return fmt.Sprintf("- [%s] %s", sender, strings.TrimSpace(h.Content))
	}
	histLines := mapLines(hist, histLine)

	var stateLines []string
	for _, d := range in.PinnedDigest {
		if strings.TrimSpace(d) != "" {
			stateLines = append(stateLines, "- "+strings.TrimSpace(d))
		}
	}
	if strings.TrimSpace(in.ParentPlan) != "" {
		stateLines = append(stateLines, "parent 計畫："+strings.TrimSpace(in.ParentPlan))
	}
	if strings.TrimSpace(in.CheckpointDigest) != "" {
		stateLines = append(stateLines, "已完成步驟（不要重做，從這裡續作）：\n"+strings.TrimSpace(in.CheckpointDigest))
	}
	for _, n := range in.SteerNotes {
		if strings.TrimSpace(n) != "" {
			stateLines = append(stateLines, "補充/修正（steer）："+strings.TrimSpace(n))
		}
	}

	render := func(trimmed []string) string {
		var sb strings.Builder
		write := func(title string, lines []string) {
			if len(lines) == 0 {
				return
			}
			sb.WriteString(title + "\n")
			sb.WriteString(strings.Join(lines, "\n"))
			sb.WriteString("\n\n")
		}
		write("[任務簡報]", briefLines)
		ruleLines := append(append(append([]string{}, hardLines...), explicitLines...), guideLines...)
		write("[現行規則切片] 衝突時以此為準、舊值失效；格式僅管新內容，擷取/逐字保留原文；不得擴大權限。", ruleLines)
		write("[相關記憶]", memLines)
		write("[近期歷史窗]（原文，失效片段已剔除）", histLines)
		write("[任務狀態]", stateLines)
		write("[身分與權限]", identityLines)
		write("[回報契約]", contractLines)
		if len(trimmed) > 0 || formatOmitted > 0 {
			sb.WriteString("[上下文包裁剪留痕]\n")
			if formatOmitted > 0 {
				sb.WriteString(fmt.Sprintf("- 格式區規則 %d 條本任務省略（非生成類任務，來源值保留原文）\n", formatOmitted))
			}
			for _, t := range trimmed {
				sb.WriteString("- " + t + "\n")
			}
			sb.WriteString("- 需要被省略的內容時，用唯讀工具查回：history_search（對話歷史）、archival_memory_search（長期記憶）、memory_search（歷史全文）。\n")
		}
		return strings.TrimSpace(sb.String())
	}

	var trimmed []string
	trimmedHist, trimmedMem, trimmedGuide := 0, 0, 0
	// Trim tiers: history (non-selected oldest -> selected oldest),
	// low-score memories (tail), guide rules (tail). Hard rules, explicit
	// rules, brief, identity and contract are never trimmed.
	for EstimateTokens(render(trimmed)) > budget {
		if idx := oldestTrimmableHistory(hist); idx >= 0 {
			hist = append(hist[:idx], hist[idx+1:]...)
			histLines = append(histLines[:idx], histLines[idx+1:]...)
			trimmedHist++
			continue
		}
		if len(memLines) > 0 {
			// Drop lowest-score non-pinned first; pinned memories are
			// part of the always-carry set unless nothing else remains.
			idx := len(memLines) - 1
			for idx >= 0 && mems[idx].Pinned {
				idx--
			}
			if idx < 0 {
				idx = len(memLines) - 1
			}
			mems = append(mems[:idx], mems[idx+1:]...)
			memLines = append(memLines[:idx], memLines[idx+1:]...)
			trimmedMem++
			continue
		}
		if len(guideLines) > 0 {
			guideRules = guideRules[:len(guideRules)-1]
			guideLines = guideLines[:len(guideLines)-1]
			trimmedGuide++
			continue
		}
		break // only never-trim content remains; keep it whole
	}
	if trimmedHist > 0 {
		trimmed = append(trimmed, fmt.Sprintf("歷史窗省略 %d 則最舊訊息", trimmedHist))
	}
	if trimmedMem > 0 {
		trimmed = append(trimmed, fmt.Sprintf("相關記憶省略 %d 條低分條目", trimmedMem))
	}
	if trimmedGuide > 0 {
		trimmed = append(trimmed, fmt.Sprintf("guide 規則省略 %d 條", trimmedGuide))
	}
	text := render(trimmed)
	// The trace lines themselves can push a borderline pack over; if so,
	// drop more history (trace stays, it is the audit record).
	for EstimateTokens(text) > budget {
		idx := oldestTrimmableHistory(hist)
		if idx < 0 {
			break
		}
		hist = append(hist[:idx], hist[idx+1:]...)
		histLines = append(histLines[:idx], histLines[idx+1:]...)
		text = render(trimmed)
	}

	pack := &ContextPack{
		Version:     1,
		Text:        text,
		EstTokens:   EstimateTokens(text),
		Trimmed:     trimmed,
		GeneratedAt: Now(),
	}
	for _, r := range append(append(append([]RuleInput{}, hardRules...), explicitRules...), guideRules...) {
		if r.ID != "" {
			ruleIDs = append(ruleIDs, r.ID)
		}
	}
	pack.RuleIDs = ruleIDs
	for _, m := range mems {
		if m.ID != "" {
			pack.MemoryRefs = append(pack.MemoryRefs, MemoryRef{ID: m.ID, Score: m.Score, Source: m.Source})
		}
	}
	for _, h := range hist {
		if h.ID != 0 {
			pack.HistoryIDs = append(pack.HistoryIDs, h.ID)
		}
	}
	return pack
}

func oldestTrimmableHistory(hist []HistoryInput) int {
	for i, h := range hist {
		if !h.Selected {
			return i
		}
	}
	if len(hist) > 0 {
		return 0
	}
	return -1
}

func mapLines[T any](items []T, f func(T) string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, f(it))
	}
	return out
}

func briefSectionLines(in PackInput) []string {
	b := in.Brief
	var lines []string
	if in.TaskID != "" {
		lines = append(lines, "task_id: "+in.TaskID)
	}
	if b.Title != "" {
		lines = append(lines, "標題："+b.Title)
	}
	lines = append(lines, "目標："+strings.TrimSpace(b.Goal))
	if b.DoneCriteria != "" {
		lines = append(lines, "完成判準："+b.DoneCriteria)
	}
	if b.OutputFormat != "" {
		lines = append(lines, "產出格式："+b.OutputFormat)
	}
	if b.Forbidden != "" {
		lines = append(lines, "禁止事項："+b.Forbidden)
	}
	if b.Deadline != "" {
		lines = append(lines, "deadline："+b.Deadline)
	}
	if len(b.TopicTags) > 0 {
		lines = append(lines, "主題標籤："+strings.Join(b.TopicTags, ", "))
	}
	lines = append(lines, "你是背景 subagent：只依本上下文包工作，看不到 parent 對話；資訊不足先用唯讀搜尋工具查回，仍不足就用 task_question 提問後結束本回合等待回覆，不要臆測。")
	return lines
}

func identitySectionLines(in PackInput) []string {
	var lines []string
	if strings.TrimSpace(in.Identity) != "" {
		lines = append(lines, strings.TrimSpace(in.Identity))
	}
	access := "一般存取"
	if in.FullAccess {
		access = "full_access"
	}
	if in.ReadOnly {
		access = "read_only（不得修改檔案或外部狀態）"
	}
	lines = append(lines, fmt.Sprintf("權限：%s；巢狀深度：%d（上限 %d）", access, in.Depth, MaxDepth))
	if len(in.ToolAllowlist) > 0 {
		lines = append(lines, "工具 allowlist："+strings.Join(in.ToolAllowlist, ", "))
	}
	if in.TokenBudget > 0 {
		lines = append(lines, fmt.Sprintf("token 預算上限：%d（超限任務會暫停等 operator）", in.TokenBudget))
	}
	lines = append(lines, "身分：initiator=subagent；你的結果只以 handoff 摘要回前台，不直接對使用者發訊息；記憶寫入一律是提案（pending），不能取代 operator 核准值。")
	return lines
}

func contractSectionLines(in PackInput) []string {
	return []string{
		"完成時只回 handoff 摘要（≤2000 字）：做了什麼、結果、產出物引用（檔案路徑/result_id）、未完成或風險。不要貼完整過程或大段工具輸出。",
		"需要 operator 決定/補資訊：呼叫 task_question 後結束本回合（任務會轉 waiting_input，不佔資源）；需要付款/敏感動作核准：呼叫 task_approval_request 後結束本回合，付款永遠走既有審批閘門，你不能自己批准。",
		"收到 steer 補充時，在後續回覆中確認已依新需求調整。",
	}
}
