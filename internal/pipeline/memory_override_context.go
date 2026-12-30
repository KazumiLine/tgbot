package pipeline

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// History elision + final recite (CTRB ablation G4; sources:
// LangGraph L6 summary-replacement / store-vs-checkpointer split,
// Anthropic A11 clean context instead of stacked corrections,
// Manus M4 todo recitation).
//
// Elision: when an approved memory is superseded, the conversation
// history still contains the seed/change messages carrying the old
// value verbatim. The previous layer appended an invalidation marker
// that quoted the old AND new values — the stale token stayed in
// context and was even repeated. Assembly now physically removes
// the superseded statement span from the assembled text and leaves
// one fixed minimal trace ("[舊規則已失效，現行值見現行規則]"):
// the trace preserves the semantics "a rule existed here and was
// retired" (coherence for the model and for the compaction
// summarizer) without re-injecting the stale value; the live value
// is carried by the current-rules block and the tail recite, so the
// trace deliberately quotes neither old nor new value. Complete
// removal was rejected: surrounding text ("記住：…，之後…") would
// dangle and the model could hallucinate what was there.
//
// Scope guards (elision must not overreach):
//   - Assembly layer only: DB history, memory rows and version
//     snapshots are never modified; the original stays auditable.
//   - Deterministic: targets come from the version chain
//     (status='superseded' + superseded_by followed to the final
//     approved value via SupersededVisible), never from LLM guessing.
//   - Only the exact superseded statement span is removed.
//     Unsuperseded seeds, retention rules and document/lifecycle
//     originals do not contain that exact span and are untouched.
//   - Change-back direction: pairs resolve to the FINAL live value.
//     If the retired statement is textually identical to the final
//     live statement (value changed back), nothing is elided — the
//     value is live again and eliding would remove the final value.
//     Likewise a retired span contained inside the live statement is
//     skipped, so elision can never damage the live statement's own
//     occurrences in history. The intermediate value's seed (the one
//     actually retired last) is what gets elided.
//   - Bounded: at most maxElisionPairs recent retirements and
//     maxElisionSpans span replacements per assembled history.
//
// Recite: the volatile tail previously carried a current-value
// reminder. It is upgraded in place (not duplicated) into a bounded
// internal recite tight against the current turn: live values of
// changed rules + this turn's mechanically detected format
// constraint + a digest of pinned unfinished-task state. It is
// assembly-only: never sent, never bubbled, never stored in
// history. It contains live values only — never a superseded old
// value (the pinned digest is run through the elider first) — so
// recitation cannot reverse-reinforce a stale value.

const (
	maxElisionPairs  = 12
	maxElisionSpans  = 32
	minElideRunes    = 4
	elidedTrace      = "[舊規則已失效，現行值見現行規則]"
	reciteMaxRunes   = 1200
	reciteMaxValues  = 8
	reciteValueRunes = 160
	recitePinnedMax  = 3
	recitePinnedItem = 60
)

// HistoryElisionEvent is one assembly-layer elision/recite
// observation for instrumentation (benchadapter side log). It
// carries counts and sizes only, never old/new values.
type HistoryElisionEvent struct {
	Kind         string `json:"kind"` // "elide" | "recite"
	Source       string `json:"source,omitempty"`
	Pairs        int    `json:"pairs,omitempty"`
	Spans        int    `json:"spans,omitempty"`
	RunesRemoved int    `json:"runes_removed,omitempty"`
	Values       int    `json:"values,omitempty"`
	Format       bool   `json:"format,omitempty"`
	Pinned       int    `json:"pinned,omitempty"`
	Runes        int    `json:"runes,omitempty"`
}

// historyElider removes superseded statement spans from assembled
// history text. One elider per assembled history so the span budget
// is shared across summary + messages.
type historyElider struct {
	pairs  []memory.SupersededPair
	spans  int
	source string
	sink   func(HistoryElisionEvent)
}

func (s *Service) newHistoryElider(accountID string, chatID int64, chatType, source string) *historyElider {
	if s.Memory == nil {
		return nil
	}
	pairs := s.Memory.SupersededVisible(accountID, chatID, chatType)
	kept := pairs[:0]
	for _, p := range pairs {
		old := strings.TrimSpace(p.Old.Content)
		live := strings.TrimSpace(p.New.Content)
		if len([]rune(old)) < minElideRunes {
			continue
		}
		// Change-back / containment guards: never elide a span that
		// is (part of) the final live statement.
		if old == live || strings.Contains(live, old) {
			continue
		}
		p.Old.Content = old
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return nil
	}
	if len(kept) > maxElisionPairs {
		kept = kept[len(kept)-maxElisionPairs:]
	}
	// Longest spans first so nested statements elide whole.
	sort.SliceStable(kept, func(i, j int) bool {
		return len([]rune(kept[i].Old.Content)) > len([]rune(kept[j].Old.Content))
	})
	return &historyElider{pairs: kept, source: source, sink: s.OnHistoryElision}
}

// elide replaces every occurrence of each superseded statement span
// in text with the minimal trace, within the shared span budget.
// Returns text unchanged when nothing matches.
func (e *historyElider) elide(text string) string {
	if e == nil || e.spans >= maxElisionSpans {
		return text
	}
	spans, removed, hitPairs := 0, 0, 0
	for _, pair := range e.pairs {
		if e.spans >= maxElisionSpans {
			break
		}
		old := pair.Old.Content
		n := strings.Count(text, old)
		if n == 0 {
			continue
		}
		if room := maxElisionSpans - e.spans; n > room {
			// Replace only the first `room` occurrences.
			for i := 0; i < room; i++ {
				text = strings.Replace(text, old, elidedTrace, 1)
			}
			n = room
		} else {
			text = strings.ReplaceAll(text, old, elidedTrace)
		}
		e.spans += n
		spans += n
		removed += n * (len([]rune(old)) - len([]rune(elidedTrace)))
		hitPairs++
	}
	if spans > 0 && e.sink != nil {
		e.sink(HistoryElisionEvent{
			Kind: "elide", Source: e.source, Pairs: hitPairs,
			Spans: spans, RunesRemoved: removed,
		})
	}
	return text
}

// reciteBlock renders the bounded internal recite for the volatile
// tail, replacing the former current-value reminder (single
// injection, no duplication). Sections, each omitted when empty:
// live values of rules changed at least once; this turn's detected
// format constraint; pinned unfinished-task digest. Empty when all
// three are empty, so ordinary chat pays nothing.
func (s *Service) reciteBlock(acct *Account, msg core.IncomingMessage, batch []core.IncomingMessage) string {
	block, _ := s.reciteBlockPlan(acct, msg, batch, classifyTask(turnQueryText(msg, batch)))
	return block
}

// reciteBlockPlan is reciteBlock under a G5 injection plan. When
// the plan omits the format section, format-class live values are
// omitted from the recite too and replaced by one marker line
// ("本回合不適用：擷取以原文為準" for extraction; chosen over
// silent omission so the absence is not read as retirement, and
// the marker quotes no value). The per-task format contract (G2
// detectFormatSpec on the current message) always recites: it is
// this turn's explicit requirement, not a standing rule (CrewAI
// C2 expected_output). Returns the block and the number of format
// values omitted, for instrumentation.
func (s *Service) reciteBlockPlan(acct *Account, msg core.IncomingMessage, batch []core.IncomingMessage, plan injectionPlan) (string, int) {
	var valueLines []string
	reciteOmitted := 0
	if s.Memory != nil {
		pairs := s.Memory.SupersededVisible(acct.ID, msg.ChatID, msg.ChatType)
		seen := map[string]bool{}
		for i := len(pairs) - 1; i >= 0 && len(valueLines) < reciteMaxValues; i-- {
			nw := pairs[i].New
			if seen[nw.ID] {
				continue
			}
			seen[nw.ID] = true
			if !plan.injectFormat && classifyRule(nw).format {
				reciteOmitted++
				continue
			}
			valueLines = append([]string{"- " + truncateRunes(memoryLine(nw), reciteValueRunes)}, valueLines...)
		}
	}
	formatDesc := ""
	if sp := detectFormatSpec(turnQueryText(msg, batch)); sp.active() {
		formatDesc = sp.describe()
	}
	pinned := s.pinnedDigest(acct, msg)
	if len(valueLines) == 0 && formatDesc == "" && len(pinned) == 0 && reciteOmitted == 0 {
		return "", 0
	}
	var sb strings.Builder
	sb.WriteString("[內部複誦，勿輸出] 生成前核對（舊值已失效；scope內用現行值，擷取/逐字保留原文）：")
	if len(valueLines) > 0 {
		sb.WriteString("\n現行值：\n" + strings.Join(valueLines, "\n"))
	}
	if reciteOmitted > 0 {
		if plan.kind == taskExtract {
			sb.WriteString("\n格式類現行值本回合不適用：擷取以原文為準。")
		} else {
			sb.WriteString("\n格式類現行值本回合不適用。")
		}
	}
	if formatDesc != "" {
		sb.WriteString("\n本回合格式契約：" + formatDesc)
	}
	if len(pinned) > 0 {
		sb.WriteString("\n未完成任務/釘選狀態（後者更新前者）：\n" + strings.Join(pinned, "\n"))
	}
	out := sb.String()
	if r := []rune(out); len(r) > reciteMaxRunes {
		out = string(r[:reciteMaxRunes])
	}
	if s.OnHistoryElision != nil {
		s.OnHistoryElision(HistoryElisionEvent{
			Kind: "recite", Source: "tail", Values: len(valueLines),
			Format: formatDesc != "", Pinned: len(pinned),
			Runes: len([]rune(out)),
		})
	}
	return out, reciteOmitted
}

// pinnedDigest returns up to recitePinnedMax most recent pinned
// state items as name+status lines only (G6, from the G4/G5
// observation: verbatim digest excerpts primed mentions of
// cancelled content, e.g. a cancelled chapter name reappearing in
// the reply preamble two runs running). The full pinned block
// already rides in the tail with the content; the digest only
// re-anchors which tasks/documents exist and their status next to
// generation (Manus M4), so it carries no item content at all —
// in particular nothing about cancelled parts.
func (s *Service) pinnedDigest(acct *Account, msg core.IncomingMessage) []string {
	s.ensureLetta()
	if s.LettaBlocks == nil || !s.LettaBlocks.Enabled() || acct == nil || msg.ChatID == 0 {
		return nil
	}
	scopeID := fmt.Sprintf("%s:%d", acct.ID, msg.ChatID)
	existing, err := s.LettaBlocks.GetByLabel("chat", scopeID, pinnedStateBlockLabel)
	if err != nil || existing == nil {
		return nil
	}
	items := parsePinnedStateItems(existing.Value)
	if len(items) == 0 {
		return nil
	}
	if len(items) > recitePinnedMax {
		items = items[len(items)-recitePinnedMax:]
	}
	var out []string
	seen := map[string]bool{}
	for _, it := range items {
		line := "- " + pinnedDigestLine(it.text)
		if seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
	}
	return out
}

var pinnedDigestTaskRe = regexp.MustCompile(`任務\s*([A-Za-z0-9_-]+)`)

// pinnedDigestLine reduces one pinned item to "name：status" (or
// just the name when no status is stated). Status detection is
// deterministic and conservative: an explicit 狀態為/狀態： value
// wins; part-level cancellation （取消「X」章節） is not a task
// status and never surfaces.
func pinnedDigestLine(text string) string {
	name := "釘選項目"
	if m := pinnedDigestTaskRe.FindStringSubmatch(text); m != nil {
		name = "任務" + m[1]
	} else if strings.Contains(text, "章節") {
		name = "文件章節"
	} else if strings.Contains(text, "清單") {
		name = "清單"
	} else if strings.Contains(text, "文件") || strings.Contains(text, "報告") {
		name = "文件"
	}
	status := ""
	for _, kw := range []string{"已完成", "已取消", "已暫停", "已擱置", "進行中"} {
		if strings.Contains(text, "狀態為"+kw) || strings.Contains(text, "狀態："+kw) || strings.Contains(text, "狀態:"+kw) {
			status = kw
			break
		}
	}
	if status == "" {
		switch {
		case strings.Contains(text, "標記為已完成") || strings.Contains(text, "已確認完畢"):
			status = "已完成"
		case strings.Contains(text, "先暫停") || strings.Contains(text, "暫停任務"):
			status = "已暫停"
		case strings.Contains(text, "先擱置") || strings.Contains(text, "擱置任務"):
			status = "已擱置"
		case strings.Contains(text, "恢復進行") || strings.Contains(text, "開啟任務") || strings.Contains(text, "進行中"):
			status = "進行中"
		}
	}
	if status == "" {
		return name + "（內容見釘選狀態）"
	}
	return name + "：" + status + "（內容見釘選狀態）"
}
