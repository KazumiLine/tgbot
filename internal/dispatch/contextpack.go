package dispatch

import (
	"fmt"
	"sort"
	"strings"
)

// Context-pack assembly (§4.2). The assembler is pure: pipeline gathers
// rules/memories/history (with elision already applied to history text)
// and this package renders the bounded pack. Budgets are enforced per
// section AND in total (audit M3):
//
//	brief ≤800, rules ≤1500, memory ≤600 (≈1200 runes), history ≤2000,
//	state+identity+contract ≤1000, total ≤6000 tokens — a hard ceiling:
//	even never-trim content (hard rules, brief, pinned memory) is
//	truncated with a trace note rather than breaking 6k.
//
// Trim order: history oldest (non-selected first) -> low-score
// non-pinned memories -> guide rules -> explicit rules -> state.
// Pinned memories are never dropped as entries. Dropped history is
// distilled deterministically (message-id references retained, §4.3)
// into the pack; no model call. Every trim leaves a trace line so the
// subagent can use the read-only escape-hatch tools to查回.

// PackBudgetTokens is the context-pack size ceiling (§4.2: ≤6k tokens).
const PackBudgetTokens = 6000

// Per-section budgets in estimated tokens (§4.2).
const (
	PackBriefBudgetTokens    = 800
	PackRulesBudgetTokens    = 1500
	PackMemoryBudgetTokens   = 600 // 1200 runes at runes/2
	PackHistoryBudgetTokens  = 2000
	PackRestBudgetTokens     = 1000 // state + identity + contract
	PackDistillBudgetTokens  = 300
	PackMaxRecentHistory     = 10 // recent window besides selected/reply
	PackMaxRetrievalMemories = 6  // non-pinned top-k
)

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
	// ReplyToID links this message to the one it replies to;
	// ReplyChain marks entries supplied as the reply chain of the
	// originating message (carried like selected, tagged [reply]).
	ReplyToID  int64
	ReplyChain bool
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
	// Falls back to Brief.ParentPlan (registry-derived at create).
	ParentPlan string
	// SelectedMessageIDs is the producer interface for selected
	// history (merged with Brief.SelectedMessageIDs): matching
	// history entries are marked selected; ids absent from History
	// are reported in pack.MissingSelectedIDs so the caller can
	// fetch them by id (not just scan a recent window) and re-pack.
	SelectedMessageIDs []int64
	// ReplyChain is the reply chain of the originating message,
	// oldest first; merged into history when data is available.
	ReplyChain []HistoryInput
	// CheckpointDigest lists already-completed steps on a resumed task
	// so the subagent continues instead of redoing them.
	CheckpointDigest string
	// SteerNotes are steer/answer payloads received while parked/running.
	SteerNotes []string
	// DistillFunc optionally overrides deterministic history
	// distillation (e.g. a utility-model hook supplied by pipeline).
	// It receives the dropped messages and returns summary text;
	// message-id references must be retained by the hook. Nil =
	// deterministic distillation, zero model calls.
	DistillFunc func(dropped []HistoryInput) string
	// BudgetTokens overrides PackBudgetTokens when >0 (tests);
	// values above PackBudgetTokens clamp to the hard ceiling.
	BudgetTokens int
}

// MissingSelectedIDs returns selected ids not present in the supplied
// history — the caller fetches exactly these by id before assembling.
func MissingSelectedIDs(in PackInput) []int64 {
	present := map[int64]bool{}
	for _, h := range in.History {
		present[h.ID] = true
	}
	for _, h := range in.ReplyChain {
		present[h.ID] = true
	}
	var missing []int64
	seen := map[int64]bool{}
	for _, id := range append(append([]int64{}, in.Brief.SelectedMessageIDs...), in.SelectedMessageIDs...) {
		if !present[id] && !seen[id] {
			seen[id] = true
			missing = append(missing, id)
		}
	}
	return missing
}

func linesTokens(lines []string) int {
	return EstimateTokens(strings.Join(lines, "\n"))
}

// fitLines truncates the longest lines (with …) until the joined
// lines fit the token budget. Entry count is preserved.
func fitLines(lines []string, budget int) []string {
	out := append([]string(nil), lines...)
	for linesTokens(out) > budget {
		idx, longest := -1, 0
		for i, l := range out {
			if n := len([]rune(l)); n > longest {
				idx, longest = i, n
			}
		}
		if idx < 0 || longest <= 8 {
			break
		}
		excessRunes := (linesTokens(out) - budget) * 2
		cut := longest - excessRunes
		if cut < longest/2 {
			cut = longest / 2
		}
		if cut < 8 {
			cut = 8
		}
		out[idx] = string([]rune(out[idx])[:cut]) + "…"
	}
	return out
}

// AssembleContextPack renders the bounded task context pack.
func AssembleContextPack(in PackInput) *ContextPack {
	budget := in.BudgetTokens
	if budget <= 0 || budget > PackBudgetTokens {
		budget = PackBudgetTokens
	}
	var trimmed []string
	briefLines := fitLines(briefSectionLines(in), PackBriefBudgetTokens)
	identityLines := identitySectionLines(in)
	contractLines := contractSectionLines(in)

	// Rules: hard always; format rules only when InjectFormat.
	var hardRules, explicitRules, guideRules []RuleInput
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
	// Section budget: guide first, then explicit; hard rules stay
	// even if they alone exceed the section budget (the total hard
	// ceiling below still applies via truncation).
	trimmedGuide, trimmedExplicit := 0, 0
	rulesTokens := func() int {
		return linesTokens(hardLines) + linesTokens(explicitLines) + linesTokens(guideLines)
	}
	for rulesTokens() > PackRulesBudgetTokens && len(guideLines) > 0 {
		guideRules, guideLines = guideRules[:len(guideRules)-1], guideLines[:len(guideLines)-1]
		trimmedGuide++
	}
	for rulesTokens() > PackRulesBudgetTokens && len(explicitLines) > 0 {
		explicitRules, explicitLines = explicitRules[:len(explicitRules)-1], explicitLines[:len(explicitLines)-1]
		trimmedExplicit++
	}

	// Memories: pinned first, then score descending. Non-pinned are
	// capped at top-k and dropped (never pinned) to fit the section.
	mems := append([]MemoryInput(nil), in.Memories...)
	sort.SliceStable(mems, func(i, j int) bool {
		if mems[i].Pinned != mems[j].Pinned {
			return mems[i].Pinned
		}
		return mems[i].Score > mems[j].Score
	})
	memLine := func(m MemoryInput) string {
		line := "- "
		if m.Pinned {
			line += "[pinned] "
		}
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
	trimmedMem := 0
	{
		nonPinned := 0
		kept := mems[:0]
		for _, m := range mems {
			if !m.Pinned {
				nonPinned++
				if nonPinned > PackMaxRetrievalMemories {
					trimmedMem++
					continue
				}
			}
			kept = append(kept, m)
		}
		mems = kept
	}
	memLines := mapLines(mems, memLine)
	dropLowestNonPinnedMem := func() bool {
		for i := len(mems) - 1; i >= 0; i-- {
			if !mems[i].Pinned {
				mems = append(mems[:i], mems[i+1:]...)
				memLines = append(memLines[:i], memLines[i+1:]...)
				trimmedMem++
				return true
			}
		}
		return false
	}
	for linesTokens(memLines) > PackMemoryBudgetTokens && dropLowestNonPinnedMem() {
	}

	// History: merge reply chain, mark selected by id, cap the
	// non-selected recent window, enforce the section budget.
	selected := map[int64]bool{}
	for _, id := range in.Brief.SelectedMessageIDs {
		selected[id] = true
	}
	for _, id := range in.SelectedMessageIDs {
		selected[id] = true
	}
	hist := append([]HistoryInput(nil), in.History...)
	present := map[int64]bool{}
	for i := range hist {
		present[hist[i].ID] = true
		if selected[hist[i].ID] {
			hist[i].Selected = true
		}
	}
	for _, h := range in.ReplyChain {
		if present[h.ID] {
			continue
		}
		h.ReplyChain = true
		h.Selected = true
		hist = append(hist, h)
		present[h.ID] = true
	}
	sort.SliceStable(hist, func(i, j int) bool { return hist[i].ID < hist[j].ID })
	histLine := func(h HistoryInput) string {
		sender := h.Sender
		if sender == "" {
			sender = "user"
		}
		tag := ""
		if h.ReplyChain {
			tag = " [reply]"
		} else if h.Selected {
			tag = " [selected]"
		}
		return fmt.Sprintf("- [id=%d %s]%s %s", h.ID, sender, tag, strings.TrimSpace(h.Content))
	}
	var droppedHist []HistoryInput
	trimmedHist := 0
	{
		// Recent-window cap: keep newest PackMaxRecentHistory
		// non-selected/non-reply entries.
		plain := 0
		for _, h := range hist {
			if !h.Selected && !h.ReplyChain {
				plain++
			}
		}
		if plain > PackMaxRecentHistory {
			excess := plain - PackMaxRecentHistory
			kept := hist[:0]
			for _, h := range hist {
				if excess > 0 && !h.Selected && !h.ReplyChain {
					droppedHist = append(droppedHist, h)
					trimmedHist++
					excess--
					continue
				}
				kept = append(kept, h)
			}
			hist = kept
		}
	}
	histLines := mapLines(hist, histLine)
	dropOldestHistory := func() bool {
		idx := oldestTrimmableHistory(hist)
		if idx < 0 {
			return false
		}
		droppedHist = append(droppedHist, hist[idx])
		hist = append(hist[:idx], hist[idx+1:]...)
		histLines = append(histLines[:idx], histLines[idx+1:]...)
		trimmedHist++
		return true
	}
	for linesTokens(histLines) > PackHistoryBudgetTokens {
		// Drop oldest plain first; selected/reply entries are
		// truncated in place rather than dropped when only they remain.
		idx := -1
		for i, h := range hist {
			if !h.Selected && !h.ReplyChain {
				idx = i
				break
			}
		}
		if idx < 0 {
			histLines = fitLines(histLines, PackHistoryBudgetTokens)
			break
		}
		droppedHist = append(droppedHist, hist[idx])
		hist = append(hist[:idx], hist[idx+1:]...)
		histLines = append(histLines[:idx], histLines[idx+1:]...)
		trimmedHist++
	}

	var stateLines []string
	for _, d := range in.PinnedDigest {
		if strings.TrimSpace(d) != "" {
			stateLines = append(stateLines, "- "+strings.TrimSpace(d))
		}
	}
	parentPlan := strings.TrimSpace(in.ParentPlan)
	if parentPlan == "" {
		parentPlan = strings.TrimSpace(in.Brief.ParentPlan)
	}
	if parentPlan != "" {
		stateLines = append(stateLines, "parent 計畫："+parentPlan)
	}
	if strings.TrimSpace(in.CheckpointDigest) != "" {
		stateLines = append(stateLines, "已完成步驟（不要重做，從這裡續作）：\n"+strings.TrimSpace(in.CheckpointDigest))
	}
	for _, n := range in.SteerNotes {
		if strings.TrimSpace(n) != "" {
			stateLines = append(stateLines, "補充/修正（steer）："+strings.TrimSpace(n))
		}
	}
	restBudget := PackRestBudgetTokens - linesTokens(identityLines) - linesTokens(contractLines)
	if restBudget < 100 {
		restBudget = 100
	}
	stateLines = fitLines(stateLines, restBudget)

	distill := func() []string {
		if len(droppedHist) == 0 {
			return nil
		}
		if in.DistillFunc != nil {
			if s := strings.TrimSpace(in.DistillFunc(append([]HistoryInput(nil), droppedHist...))); s != "" {
				return fitLines([]string{s}, PackDistillBudgetTokens)
			}
		}
		return fitLines([]string{DistillHistory(droppedHist)}, PackDistillBudgetTokens)
	}
	distilledLines := distill()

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
		write("[歷史蒸餾]（超預算省略的原文摘要，保留 message id 可用 history_search 查回）", distilledLines)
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

	// Total-budget trim tiers (section budgets usually make this a
	// no-op; it binds when never-trim sections are individually fat).
	for EstimateTokens(render(trimmed)) > budget {
		switch {
		case len(hist) > 0 && oldestPlainHistory(hist) >= 0:
			dropOldestHistory()
		case dropLowestNonPinnedMem():
		case len(guideLines) > 0:
			guideRules, guideLines = guideRules[:len(guideRules)-1], guideLines[:len(guideLines)-1]
			trimmedGuide++
		case len(explicitLines) > 0:
			explicitRules, explicitLines = explicitRules[:len(explicitRules)-1], explicitLines[:len(explicitLines)-1]
			trimmedExplicit++
		default:
			// Selected/reply history and task state are never
			// dropped as entries; remaining overflow is
			// never-trim content, handled by truncation below.
			goto tiersDone
		}
		distilledLines = distill()
	}
tiersDone:
	if trimmedHist > 0 {
		trimmed = append(trimmed, fmt.Sprintf("歷史窗省略 %d 則訊息（蒸餾摘要保留 id）", trimmedHist))
	}
	if trimmedMem > 0 {
		trimmed = append(trimmed, fmt.Sprintf("相關記憶省略 %d 條低分條目（pinned 不裁）", trimmedMem))
	}
	if trimmedGuide > 0 {
		trimmed = append(trimmed, fmt.Sprintf("guide 規則省略 %d 條", trimmedGuide))
	}
	if trimmedExplicit > 0 {
		trimmed = append(trimmed, fmt.Sprintf("explicit 規則省略 %d 條（段預算）", trimmedExplicit))
	}
	missing := MissingSelectedIDs(in)
	if len(missing) > 0 {
		trimmed = append(trimmed, fmt.Sprintf("selected_message_ids %d 則不在歷史窗（需依 id 查回）：%v", len(missing), missing))
	}
	text := render(trimmed)
	// Hard ceiling: never-trim overflow is truncated (longest lines
	// first, pinned memory lines last) with a trace note; the pack
	// must never exceed the budget.
	if EstimateTokens(text) > budget {
		trimmed = append(trimmed, "never-trim 內容超量：已截斷最長行以守總量上限（hard 規則/簡報/pinned 條目保留、僅截字）")
		sections := []struct {
			lines  *[]string
			pinned []bool // parallel pinned flags (memory only)
		}{
			{&briefLines, nil}, {&hardLines, nil}, {&explicitLines, nil},
			{&guideLines, nil}, {&histLines, nil}, {&distilledLines, nil},
			{&stateLines, nil}, {&identityLines, nil}, {&contractLines, nil},
		}
		memPinned := make([]bool, len(mems))
		for i, m := range mems {
			memPinned[i] = m.Pinned
		}
		sections = append(sections, struct {
			lines  *[]string
			pinned []bool
		}{&memLines, memPinned})
		for EstimateTokens(render(trimmed)) > budget {
			// Prefer non-pinned lines; pinned memory is truncated
			// only when nothing else can shrink.
			bestSec, bestIdx, bestLen := -1, -1, 0
			for pass := 0; pass < 2 && bestSec < 0; pass++ {
				for si, sec := range sections {
					for i, l := range *sec.lines {
						if pass == 0 && sec.pinned != nil && i < len(sec.pinned) && sec.pinned[i] {
							continue
						}
						if n := len([]rune(l)); n > bestLen {
							bestSec, bestIdx, bestLen = si, i, n
						}
					}
				}
			}
			if bestSec < 0 || bestLen <= 8 {
				break
			}
			excessRunes := (EstimateTokens(render(trimmed)) - budget) * 2
			cut := bestLen - excessRunes
			if cut < bestLen/2 {
				cut = bestLen / 2
			}
			if cut < 8 {
				cut = 8
			}
			lines := *sections[bestSec].lines
			lines[bestIdx] = string([]rune(lines[bestIdx])[:cut]) + "…"
			*sections[bestSec].lines = lines
		}
		text = render(trimmed)
	}

	pack := &ContextPack{
		Version:            2,
		Text:               text,
		EstTokens:          EstimateTokens(text),
		Trimmed:            trimmed,
		MissingSelectedIDs: missing,
		GeneratedAt:        Now(),
		SectionTokens: map[string]int{
			"brief":    linesTokens(briefLines),
			"rules":    rulesTokens(),
			"memory":   linesTokens(memLines),
			"history":  linesTokens(histLines),
			"distill":  linesTokens(distilledLines),
			"state":    linesTokens(stateLines),
			"identity": linesTokens(identityLines),
			"contract": linesTokens(contractLines),
		},
	}
	if len(distilledLines) > 0 {
		pack.DistilledHistory = strings.Join(distilledLines, "\n")
	}
	for _, r := range append(append(append([]RuleInput{}, hardRules...), explicitRules...), guideRules...) {
		if r.ID != "" {
			pack.RuleIDs = append(pack.RuleIDs, r.ID)
		}
	}
	for _, m := range mems {
		if m.ID != "" {
			pack.MemoryRefs = append(pack.MemoryRefs, MemoryRef{ID: m.ID, Score: m.Score, Source: m.Source})
		}
	}
	for _, h := range hist {
		if h.ID != 0 {
			pack.HistoryIDs = append(pack.HistoryIDs, h.ID)
			if h.Selected && selected[h.ID] {
				pack.SelectedIDs = append(pack.SelectedIDs, h.ID)
			}
			if h.ReplyChain {
				pack.ReplyChainIDs = append(pack.ReplyChainIDs, h.ID)
			}
		}
	}
	return pack
}

// DistillHistory deterministically distills dropped history: one
// compact line per message with its id reference retained so the
// original can be查回 via history_search (§4.3 壓縮可還原）. No model.
func DistillHistory(dropped []HistoryInput) string {
	sorted := append([]HistoryInput(nil), dropped...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	var lines []string
	for _, h := range sorted {
		sender := h.Sender
		if sender == "" {
			sender = "user"
		}
		lines = append(lines, fmt.Sprintf("- [蒸餾 id=%d %s] %s",
			h.ID, sender, TruncateRunes(strings.TrimSpace(h.Content), 60)))
	}
	return strings.Join(lines, "\n")
}

func oldestPlainHistory(hist []HistoryInput) int {
	for i, h := range hist {
		if !h.Selected && !h.ReplyChain {
			return i
		}
	}
	return -1
}

func oldestTrimmableHistory(hist []HistoryInput) int {
	if idx := oldestPlainHistory(hist); idx >= 0 {
		return idx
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
