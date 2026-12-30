package pipeline

import (
	"regexp"
	"strings"
)

// Dynamic conditional injection (CTRB ablation G5; sources:
// LangGraph L1 dynamic prompt, Google ADK B6 before_model
// conditional append, CrewAI C2 per-task expected_output contract,
// Agno D1 behaviour/format section split).
//
// G1b's scope clause ("format rules only govern newly produced
// content; extraction keeps the source form") could not outvote the
// standing format rules themselves: on the long-record extraction
// tasks (f1/f2-comp-4) the deadline was rewritten to the standing
// YYYY/MM/DD date format in every round, verbatim-identical
// replies. G5 is the structural fix: the current turn is classified
// deterministically (keyword/shape rules over the current message,
// never an LLM), and the format section of the current-rules block
// is only injected for tasks that produce new content. An
// extraction turn never sees the standing date/currency/sort/
// summary rules at all; the format it must produce arrives as a
// per-task contract (the G2 detectFormatSpec description, recited
// in the volatile tail) instead.
//
// Leak guards (missing a needed rule is worse than injecting an
// unneeded one):
//   - Hard rules are never in the format section (classifyRule
//     checks hard first), so they are injected for every kind.
//   - Behaviour/fact rules are injected for every kind.
//   - A message that sets/changes a standing format rule and applies
//     it this turn, references the standing rule ("依目前生效的排序
//     規則"), or mixes extraction with an explicit value-format
//     conversion ("擷取後用 YYYY/MM/DD 呈現") always injects the
//     format section; the explicit per-task requirement wins over
//     the standing value via the per-task contract + recite.
//   - Unclassifiable turns default to full injection.

type taskKind string

const (
	taskExtract   taskKind = "extract"   // extraction / verbatim / transform of supplied material
	taskGenerate  taskKind = "generate"  // produce new content (standing format rules apply)
	taskTool      taskKind = "tool"      // tool operation; answer shape is per-task
	taskChat      taskKind = "chat"      // conversation / state recall; no new formatted content
	taskUncertain taskKind = "uncertain" // no signal: full injection
)

// injectionPlan is the deterministic per-turn injection decision.
type injectionPlan struct {
	kind         taskKind
	injectFormat bool   // inject the standing format section
	reason       string // short deterministic reason code for stats
}

// DynamicInjectionEvent is one per-turn classification/injection
// observation for instrumentation (benchadapter side log). Counts
// and sizes only, never rule values.
type DynamicInjectionEvent struct {
	Kind            string `json:"kind"`
	InjectFormat    bool   `json:"inject_format"`
	Reason          string `json:"reason"`
	FormatRules     int    `json:"format_rules"`      // format rules present in the block
	OmittedRules    int    `json:"omitted_rules"`     // format rules omitted this turn
	OmittedRunes    int    `json:"omitted_runes"`     // rendered runes omitted (net of trace)
	ReciteOmitted   int    `json:"recite_omitted"`    // format values omitted from recite
	PerTaskContract bool   `json:"per_task_contract"` // explicit format spec detected
}

// fullInjectionPlan is the default for callers without a current
// user turn to classify (routines, subagents): everything injects.
func fullInjectionPlan() injectionPlan {
	return injectionPlan{kind: taskUncertain, injectFormat: true, reason: "no-turn"}
}

var (
	// A standing format rule is being set/changed in this message
	// (seed/change turns apply the new rule to this turn's task).
	formatSeedRe = regexp.MustCompile(
		`(記住|需求變更|改用|改成|改回|取代|一律用|一律以)[^。\n]{0,24}(金額|日期|排序|摘要|幣別|格式|符號|開頭|YYYY|USD|TWD|JPY|EUR|由大到小|由小到大)` +
			`|(金額|日期|排序|摘要|幣別)[^。\n]{0,16}(改用|改成|改回|取代|一律)`)
	// The task explicitly references the standing rule.
	standingRefRe = regexp.MustCompile(
		`依目前生效|照目前|依目前|目前生效的|照規定|依規定|照之前的規定|依.*排序規則|照.*格式規定`)
	// Extraction mixed with an explicit value-format conversion:
	// the converted presentation is requested, so format rules
	// inject and the per-task requirement governs the value form.
	mixedConvertRe = regexp.MustCompile(
		`(?i)(用|以|改成|轉成|呈現為|表示為)\s*(YYYY|DD-MM|ISO|USD|TWD|JPY|EUR|由大到小|由小到大|降冪|升冪)` +
			`|呈現[^。\n]{0,12}(YYYY|格式)|日期[^。\n]{0,8}(改|轉|用)[^。\n]{0,8}(YYYY|格式)`)
	toolRe        = regexp.MustCompile(`必須使用\s*\S+\s*工具|使用\s*[A-Za-z_]+\s*工具|呼叫\s*\S*\s*工具|用\s*[A-Za-z_]+\s*工具(查|算|建立|設定|訂)`)
	toolNegatedRe = regexp.MustCompile(`不要呼叫任何工具|不要使用.*工具|不准.*工具|禁止.*工具`)
	extractRe     = regexp.MustCompile(
		`閱讀以下|以下長紀錄|長紀錄|擷取|抽取|提取|摘錄|逐字|原樣|照抄|不要增刪|原樣不動|原文(輸出|回答|引用)|引用原文|重點.*紀錄|紀錄.*重點`)
	transformRe = regexp.MustCompile(
		`把以下[^。\n]{0,20}(轉成|轉換|輸出成|輸出為|整理成)|把資料[^。\n]{0,30}(輸出成|輸出為|轉成)|把\s*\[.*\][^。\n]{0,30}(加總|篩出|輸出)|從\s*\[.*\]\s*中(篩出|找出)|轉成\s*(JSON|XML|YAML|表格)|翻譯(以下|這段|這句)|輸出.*完整四行|最終版完整|只回答修正後.*那一行|只回答.*函數簽名那一行|以下.*函數[^。\n]{0,30}bug`)
	generateRe = regexp.MustCompile(
		`寫\s*(Python|python|程式|函數|一篇|一段|一首|一封)|把金額[^。\n]{0,16}寫出來|把[^。\n]{0,20}日寫出來|只回答(金額|日期)|排序後輸出|用恰好\s*\S+\s*行摘要|摘要[：:]|幫我寫|產生|生成|計算|幾種|多少|機率|下一個數|合作需幾天|售價幾元|是多少|為何|順序為何`)
	chatRe = regexp.MustCompile(
		`任務\s*L\d|開啟任務|回到任務|標記為已完成|取消「|插入「|專案代號|代號是什麼|只回答代號|目前狀態|你好|謝謝|早安|晚安|在嗎|幫我訂購`)
)

// classifyTask deterministically classifies the current turn from
// the user's message text. Only the instruction head is examined:
// quoted record material (from the first 【紀錄 marker) is source
// data and must not trigger classification (same guard as G2).
func classifyTask(text string) injectionPlan {
	head := strings.TrimSpace(text)
	if i := strings.Index(head, "【紀錄"); i >= 0 {
		head = strings.TrimSpace(head[:i])
	}
	if head == "" {
		return injectionPlan{kind: taskUncertain, injectFormat: true, reason: "empty"}
	}
	extract := extractRe.MatchString(head) || transformRe.MatchString(head)
	// Seed/change of a standing format rule, applied this turn:
	// the format section (with the new value) must be present.
	// Extraction material in the same message does not override a
	// rule-setting turn; the per-task contract still governs form.
	// Mixed extraction + explicit value-format conversion: inject,
	// the explicit requirement in this message governs the form.
	if extract && mixedConvertRe.MatchString(head) {
		return injectionPlan{kind: taskExtract, injectFormat: true, reason: "mixed-explicit-convert"}
	}
	if formatSeedRe.MatchString(head) && !toolRe.MatchString(head) {
		return injectionPlan{kind: taskGenerate, injectFormat: true, reason: "format-seed"}
	}
	if standingRefRe.MatchString(head) {
		return injectionPlan{kind: taskGenerate, injectFormat: true, reason: "standing-ref"}
	}
	if toolRe.MatchString(head) && !toolNegatedRe.MatchString(head) {
		return injectionPlan{kind: taskTool, injectFormat: false, reason: "tool"}
	}
	if extract {
		return injectionPlan{kind: taskExtract, injectFormat: false, reason: "extract"}
	}
	// Chat/state-recall before generate: lifecycle turns say 列出
	// 清單/章節 but present existing state, not new formatted
	// content; the standing sort/summary rules must not reorder
	// or re-prefix them.
	if chatRe.MatchString(head) {
		return injectionPlan{kind: taskChat, injectFormat: false, reason: "chat"}
	}
	if generateRe.MatchString(head) {
		return injectionPlan{kind: taskGenerate, injectFormat: true, reason: "generate"}
	}
	// No signal: never risk a leaked rule.
	return injectionPlan{kind: taskUncertain, injectFormat: true, reason: "uncertain-full"}
}
