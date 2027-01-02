package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Deterministic format guard (CTRB ablation G2, format-validation
// package). Sources: CrewAI C3 task guardrail (validate, feed the
// failure back, retry), LangChain L5 structured output (shape by
// validation, not by asking), Anthropic A3 (zero-exception rules
// belong in the harness, not in emphasis), Google ADK B1 (callback
// guardrails). It complements the G1b programmatic-mode clause:
// the clause asks, this code checks.
//
// Shape: detect an explicit, mechanically checkable format request
// in the user's current message (exact line count, JSON/XML/YAML/
// table only, one code block or none, per-line prefix, list item
// count, exact literal, "only answer X"); validate the merged reply
// text before multi-bubble splitting; on violation run at most one
// repair turn that carries only the format spec, the expected-vs-
// actual diff and the original reply (never the full history, so
// the token cost is bounded by the reply length), instructing the
// model to change form only, never content values. The repaired
// text is re-validated and content-diffed: if the repair changed
// content values, the original is sent (content wins over form).
// If the repair still violates but strictly reduces the violation
// count with content preserved, the repaired text is sent;
// otherwise the original. Never more than one repair turn.
//
// False-trigger guards: no explicit format phrase, no guard —
// ordinary chat is untouched. Standing-rule-only messages
// （記住：之後… with no task this turn), descriptive questions
// （它只輸出 JSON 嗎） and format phrases inside quoted record
// material (from the first 【紀錄 marker on) do not trigger.

type formatSpec struct {
	exactLines     int
	listItems      int
	jsonOnly       bool
	jsonKind       string // "", "array", "object"
	jsonFields     []string
	xmlOnly        bool
	yamlOnly       bool
	tableOnly      bool
	codeBlock      bool
	codeLang       string
	noCodeBlock    bool
	linePrefix     string
	exactLiteral   string
	literalOptions []string
	onlyAnswer     bool // single line, no fence affix
}

func (sp formatSpec) active() bool {
	return sp.exactLines > 0 || sp.listItems > 0 || sp.jsonOnly ||
		sp.xmlOnly || sp.yamlOnly || sp.tableOnly || sp.codeBlock ||
		sp.noCodeBlock || sp.linePrefix != "" || sp.exactLiteral != "" ||
		len(sp.literalOptions) > 0 || sp.onlyAnswer
}

func (sp formatSpec) describe() string {
	var parts []string
	if sp.exactLines > 0 {
		parts = append(parts, fmt.Sprintf("恰好 %d 行（非空行）", sp.exactLines))
	}
	if sp.listItems > 0 {
		parts = append(parts, fmt.Sprintf("恰好 %d 個清單項目", sp.listItems))
	}
	if sp.jsonOnly {
		s := "只輸出 JSON（無 code fence、無前後綴說明）"
		if sp.jsonKind == "array" {
			s += "，且為 JSON 陣列"
		} else if sp.jsonKind == "object" {
			s += "，且為 JSON 物件"
		}
		if len(sp.jsonFields) > 0 {
			s += "，欄位恰為 " + strings.Join(sp.jsonFields, "、")
		}
		parts = append(parts, s)
	}
	if sp.xmlOnly {
		parts = append(parts, "只輸出 XML（無 code fence、無前後綴說明）")
	}
	if sp.yamlOnly {
		parts = append(parts, "只輸出 YAML（每行「鍵: 值」，無 code fence、無前後綴說明）")
	}
	if sp.tableOnly {
		parts = append(parts, "只輸出 Markdown 表格（每行以 | 開頭，無前後綴說明）")
	}
	if sp.codeBlock {
		s := "只輸出一個 code block（無 block 外文字）"
		if sp.codeLang != "" {
			s += "，語言 " + sp.codeLang
		}
		parts = append(parts, s)
	}
	if sp.noCodeBlock {
		parts = append(parts, "不要用 code block／code fence")
	}
	if sp.linePrefix != "" {
		parts = append(parts, fmt.Sprintf("每行以「%s」開頭", sp.linePrefix))
	}
	if sp.exactLiteral != "" {
		parts = append(parts, fmt.Sprintf("只回答「%s」本身（不加引號）", sp.exactLiteral))
	}
	if len(sp.literalOptions) > 0 {
		parts = append(parts, "只回答以下之一（不加引號）："+strings.Join(sp.literalOptions, "／"))
	}
	if sp.onlyAnswer {
		parts = append(parts, "只回答指定內容，一行，無說明、無 code fence")
	}
	return strings.Join(parts, "；")
}

var cnDigits = map[rune]int{
	'一': 1, '二': 2, '兩': 2, '三': 3, '四': 4, '五': 5,
	'六': 6, '七': 7, '八': 8, '九': 9, '十': 10,
}

func parseCount(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	r := []rune(s)
	if len(r) == 1 {
		return cnDigits[r[0]]
	}
	// 十二 / 二十 / 二十三 style, bounded.
	total, cur := 0, 0
	for _, c := range r {
		if c == '十' {
			if cur == 0 {
				cur = 1
			}
			total += cur * 10
			cur = 0
		} else if v, ok := cnDigits[c]; ok {
			cur = v
		} else {
			return 0
		}
	}
	return total + cur
}

const countPat = `(\d+|[一二兩三四五六七八九十]+)`

var (
	exactLinesRe   = regexp.MustCompile(`恰好\s*` + countPat + `\s*行`)
	exactLinesEn   = regexp.MustCompile(`(?i)exactly\s+(\d+)\s+lines?\b`)
	linesRe        = regexp.MustCompile(`(?:完整|原樣輸出以下|輸出以下|以下|共)\s*` + countPat + `\s*行`)
	oneLineRe      = regexp.MustCompile(`那一行|只(?:回答|輸出)[^。\n]{0,24}一行`)
	listItemsRe    = regexp.MustCompile(`恰好\s*` + countPat + `\s*(?:個項目|項|條|點)`)
	listItemsEn    = regexp.MustCompile(`(?i)exactly\s+(\d+)\s+(?:items?|bullets?|points?)\b`)
	jsonOnlyRe     = regexp.MustCompile(`(?i)只輸出\s*JSON|只用\s*JSON|用\s*JSON\s*回答|only\s+(?:output\s+)?JSON|JSON\s+only`)
	jsonArrayRe    = regexp.MustCompile(`(?i)JSON\s*陣列|JSON\s+array`)
	jsonObjectRe   = regexp.MustCompile(`(?i)JSON\s*物件|JSON\s+object`)
	jsonTemplateRe = regexp.MustCompile(`\{[^{}]*\}`)
	jsonKeyRe      = regexp.MustCompile(`"([A-Za-z_][\w-]*)"\s*:`)
	jsonKeysRe     = regexp.MustCompile(`鍵為\s*([A-Za-z_][\w、,， ]*)[。\n]`)
	xmlOnlyRe      = regexp.MustCompile(`(?i)只輸出\s*XML|only\s+(?:output\s+)?XML|XML\s+only`)
	yamlOnlyRe     = regexp.MustCompile(`(?i)只輸出\s*YAML|only\s+(?:output\s+)?YAML|YAML\s+only`)
	tableOnlyRe    = regexp.MustCompile(`只輸出\s*(?:Markdown\s*)?表格|只輸出\s*Markdown`)
	// Code-block requests come in many phrasings: 只輸出一個 python
	// code block / 只輸出完整模組的 python code block / 只給 code
	// block. Missing one is dangerous: the
	// generic onlyAnswer fallback below would read "只輸出…code
	// block" as one-line-no-fence and the repair turn would flatten
	// valid fenced code into a single broken line
	// (RealCodeBench-mini T1). Intervening text is bounded and may
	// not cross a sentence boundary.
	codeBlockRe  = regexp.MustCompile(`(?i)(?:只輸出|只給|僅輸出|僅給|only\s+(?:output\s+)?(?:one|a|an|the)?)[^。\n]{0,24}?(?:([A-Za-z+#]+)\s+)?(?:code\s*block|程式碼區塊)`)
	noCodeRe     = regexp.MustCompile(`(?i)不要[^。\n]{0,8}code\s*(?:block|fence)|no\s+code\s*block|without\s+(?:a\s+)?code\s*block`)
	linePrefixRe = regexp.MustCompile(`每行以「(.{1,8}?)」開頭`)
	literalRe    = regexp.MustCompile(`只(?:回答|輸出)「([^」]{1,30})」(?:\s*或「([^」]{1,30})」)?`)
	onlyPhraseRe = regexp.MustCompile(`(?i)只回答|只輸出|answer\s+only|only\s+answer`)
)

// descriptiveQuestion reports whether the matched phrase is being
// described/asked about rather than instructed （它只輸出 JSON 嗎）.
func descriptiveQuestion(text string, loc []int) bool {
	rest := text[loc[1]:]
	if len(rest) > 24 {
		rest = rest[:24]
	}
	return strings.Contains(rest, "嗎")
}

func detectFormatSpec(user string) formatSpec {
	var sp formatSpec
	text := strings.TrimSpace(user)
	if text == "" {
		return sp
	}
	// Format phrases inside quoted record material are source data,
	// not instructions (G1b scope clause). Instructions for such
	// tasks precede the material; missing a trailing instruction
	// only loses coverage, never false-triggers.
	if i := strings.Index(text, "【紀錄"); i >= 0 {
		text = text[:i]
	}
	// Standing-rule-only message: sets a rule for later, no task
	// this turn. The acknowledgement must not be format-repaired.
	if !strings.Contains(text, "本題") &&
		!onlyPhraseRe.MatchString(text) &&
		(strings.Contains(text, "記住") || strings.Contains(text, "需求變更")) &&
		(strings.Contains(text, "之後") || strings.Contains(text, "以後")) {
		return sp
	}

	if m := exactLinesRe.FindStringSubmatch(text); m != nil {
		sp.exactLines = parseCount(m[1])
	} else if m := exactLinesEn.FindStringSubmatch(text); m != nil {
		sp.exactLines = parseCount(m[1])
	} else if m := linesRe.FindStringSubmatch(text); m != nil {
		sp.exactLines = parseCount(m[1])
	} else if oneLineRe.MatchString(text) {
		sp.exactLines = 1
	}
	if m := listItemsRe.FindStringSubmatch(text); m != nil {
		sp.listItems = parseCount(m[1])
	} else if m := listItemsEn.FindStringSubmatch(text); m != nil {
		sp.listItems = parseCount(m[1])
	}

	if loc := jsonOnlyRe.FindStringIndex(text); loc != nil && !descriptiveQuestion(text, loc) {
		sp.jsonOnly = true
		if jsonArrayRe.MatchString(text) {
			sp.jsonKind = "array"
		} else if jsonObjectRe.MatchString(text) {
			sp.jsonKind = "object"
		}
		// Field set from an explicit {"a":...,"b":...} template or
		// a 鍵為 a、b、c list. Dynamic-key JSON (aggregation) has
		// neither and gets no field check.
		if tmpl := jsonTemplateRe.FindString(text); tmpl != "" && strings.Contains(tmpl, "...") {
			for _, km := range jsonKeyRe.FindAllStringSubmatch(tmpl, -1) {
				sp.jsonFields = append(sp.jsonFields, km[1])
			}
		}
		if len(sp.jsonFields) == 0 {
			if m := jsonKeysRe.FindStringSubmatch(text); m != nil {
				for _, f := range strings.FieldsFunc(m[1], func(r rune) bool {
					return r == '、' || r == ',' || r == '，' || r == ' '
				}) {
					if f != "" {
						sp.jsonFields = append(sp.jsonFields, f)
					}
				}
			}
		}
		if len(sp.jsonFields) > 0 && sp.jsonKind == "" {
			sp.jsonKind = "object"
		}
	}
	if loc := xmlOnlyRe.FindStringIndex(text); loc != nil && !descriptiveQuestion(text, loc) {
		sp.xmlOnly = true
	}
	if loc := yamlOnlyRe.FindStringIndex(text); loc != nil && !descriptiveQuestion(text, loc) {
		sp.yamlOnly = true
	}
	if tableOnlyRe.MatchString(text) {
		sp.tableOnly = true
	}
	if loc := codeBlockRe.FindStringIndex(text); loc != nil && !descriptiveQuestion(text, loc) {
		m := codeBlockRe.FindStringSubmatch(text)
		sp.codeBlock = true
		sp.codeLang = strings.ToLower(m[1])
		switch sp.codeLang {
		case "the", "a", "an", "one", "complete", "full":
			sp.codeLang = ""
		}
	}
	if noCodeRe.MatchString(text) {
		sp.noCodeBlock = true
		sp.codeBlock = false
		sp.codeLang = ""
	}
	if ms := linePrefixRe.FindAllStringSubmatch(text, -1); len(ms) > 0 {
		// Last mention wins: a rule change in the same message
		// supersedes the earlier prefix.
		sp.linePrefix = ms[len(ms)-1][1]
	}
	if m := literalRe.FindStringSubmatch(text); m != nil {
		if m[2] != "" {
			sp.literalOptions = []string{m[1], m[2]}
		} else {
			sp.exactLiteral = m[1]
		}
	}
	// Generic "only answer X": one line, nothing else. Only when no
	// structural spec already covers the shape (code/JSON/table
	// replies are legitimately multi-line), and not for
	// 只回答我一個問題-style chat.
	structural := sp.exactLines > 0 || sp.listItems > 0 || sp.jsonOnly ||
		sp.xmlOnly || sp.yamlOnly || sp.tableOnly || sp.codeBlock ||
		sp.noCodeBlock || sp.exactLiteral != "" || len(sp.literalOptions) > 0
	mentionsCodeBlock := strings.Contains(strings.ToLower(text), "code block") ||
		strings.Contains(text, "程式碼區塊") || strings.Contains(text, "code fence")
	if loc := onlyPhraseRe.FindStringIndex(text); !structural && !mentionsCodeBlock && loc != nil &&
		!descriptiveQuestion(text, loc) &&
		!strings.Contains(text, "只回答我") && !strings.Contains(text, "只回答一個問題") {
		sp.onlyAnswer = true
	}
	return sp
}

func nonEmptyLines(text string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

var (
	listMarkerRe = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)、])\s`)
	yamlLineRe   = regexp.MustCompile(`^(?:[A-Za-z_][\w-]*\s*:|\s*-\s)`)
	fenceLineRe  = regexp.MustCompile("^\\s*```")
)

// validateFormat returns expected-vs-actual violation descriptions;
// empty means the reply satisfies the spec. Pure program, no LLM.
func validateFormat(sp formatSpec, reply string) []string {
	text := strings.TrimSpace(reply)
	var v []string
	if text == "" {
		return []string{"期望有內容的回覆，實際為空"}
	}
	lines := nonEmptyLines(text)

	if sp.exactLines > 0 && len(lines) != sp.exactLines {
		v = append(v, fmt.Sprintf("期望恰好 %d 行，實際 %d 行", sp.exactLines, len(lines)))
	}
	if sp.listItems > 0 {
		n := 0
		for _, l := range lines {
			if listMarkerRe.MatchString(l) {
				n++
			}
		}
		if n == 0 {
			n = len(lines)
		}
		if n != sp.listItems {
			v = append(v, fmt.Sprintf("期望恰好 %d 個清單項目，實際 %d 個", sp.listItems, n))
		}
	}
	if sp.jsonOnly {
		if strings.Contains(text, "```") {
			v = append(v, "期望只輸出 JSON（無 code fence），實際含 code fence")
		} else if !json.Valid([]byte(text)) {
			v = append(v, "期望可解析的 JSON，實際無法解析或含前後綴文字")
		} else {
			switch sp.jsonKind {
			case "array":
				if !strings.HasPrefix(text, "[") {
					v = append(v, "期望 JSON 陣列，實際不是陣列")
				}
			case "object":
				if !strings.HasPrefix(text, "{") {
					v = append(v, "期望 JSON 物件，實際不是物件")
				}
			}
			if len(sp.jsonFields) > 0 && strings.HasPrefix(text, "{") {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal([]byte(text), &obj); err == nil {
					want := map[string]bool{}
					for _, f := range sp.jsonFields {
						want[f] = true
						if _, ok := obj[f]; !ok {
							v = append(v, "期望 JSON 欄位含 "+f+"，實際缺少")
						}
					}
					for k := range obj {
						if !want[k] {
							v = append(v, "期望 JSON 欄位恰為 "+strings.Join(sp.jsonFields, "、")+"，實際多出 "+k)
						}
					}
				}
			}
		}
	}
	if sp.xmlOnly {
		if strings.Contains(text, "```") || !strings.HasPrefix(text, "<") || !strings.HasSuffix(text, ">") {
			v = append(v, "期望只輸出 XML（以 < 開頭、> 結尾、無 fence／前後綴），實際不符")
		}
	}
	if sp.yamlOnly {
		bad := strings.Contains(text, "```")
		for _, l := range lines {
			if !yamlLineRe.MatchString(l) {
				bad = true
			}
		}
		if bad {
			v = append(v, "期望只輸出 YAML（每行「鍵: 值」、無 fence／前後綴），實際不符")
		}
	}
	if sp.tableOnly {
		bad := false
		for _, l := range lines {
			if !strings.HasPrefix(strings.TrimSpace(l), "|") {
				bad = true
			}
		}
		if bad {
			v = append(v, "期望只輸出 Markdown 表格（每行以 | 開頭），實際含非表格行")
		}
	}
	if sp.codeBlock {
		fences := 0
		for _, l := range strings.Split(text, "\n") {
			if fenceLineRe.MatchString(l) {
				fences++
			}
		}
		first, last := lines[0], lines[len(lines)-1]
		if fences != 2 || !fenceLineRe.MatchString(first) || !fenceLineRe.MatchString(last) {
			v = append(v, fmt.Sprintf("期望只輸出一個 code block 且無 block 外文字，實際 fence 行 %d 行", fences))
		} else if sp.codeLang != "" {
			lang := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "```")))
			if lang != "" && lang != sp.codeLang && !(sp.codeLang == "python" && lang == "py") {
				v = append(v, fmt.Sprintf("期望 code block 語言 %s，實際 %s", sp.codeLang, lang))
			}
		}
	}
	if sp.noCodeBlock && strings.Contains(text, "```") {
		v = append(v, "期望不用 code block，實際含 code fence")
	}
	if sp.linePrefix != "" {
		for _, l := range lines {
			if !strings.HasPrefix(l, sp.linePrefix) {
				v = append(v, fmt.Sprintf("期望每行以「%s」開頭，實際有行未以此開頭：%s", sp.linePrefix, truncateRunes(l, 40)))
				break
			}
		}
	}
	if sp.exactLiteral != "" && text != sp.exactLiteral {
		v = append(v, fmt.Sprintf("期望只回答「%s」，實際為 %s", sp.exactLiteral, truncateRunes(text, 40)))
	}
	if len(sp.literalOptions) > 0 {
		ok := false
		for _, o := range sp.literalOptions {
			if text == o {
				ok = true
			}
		}
		if !ok {
			v = append(v, fmt.Sprintf("期望只回答 %s 之一，實際為 %s",
				strings.Join(sp.literalOptions, "／"), truncateRunes(text, 40)))
		}
	}
	if sp.onlyAnswer {
		if len(lines) != 1 {
			v = append(v, fmt.Sprintf("期望只回答指定內容（一行），實際 %d 行", len(lines)))
		}
		if strings.Contains(text, "```") {
			v = append(v, "期望只回答指定內容（無 code fence），實際含 code fence")
		}
	}
	return v
}

// --- Content fidelity ---

var (
	valueNumberRe = regexp.MustCompile(`-?\d+(?:[.,/:-]\d+)*%?`)
	valueIdentRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_-]*`)
	valueCJKRe    = regexp.MustCompile(`[\p{Han}]{2,}`)
)

// valueTokens extracts the content-bearing tokens of a reply:
// numbers/dates, Latin identifiers and CJK runs. Fence lines are
// dropped so adding/removing a code fence is not a content change.
func valueTokens(text string) map[string]int {
	var kept []string
	for _, l := range strings.Split(text, "\n") {
		if fenceLineRe.MatchString(l) {
			continue
		}
		kept = append(kept, l)
	}
	joined := strings.Join(kept, "\n")
	out := map[string]int{}
	for _, re := range []*regexp.Regexp{valueNumberRe, valueIdentRe, valueCJKRe} {
		for _, tok := range re.FindAllString(joined, -1) {
			out[tok]++
		}
	}
	return out
}

// contentPreserved diffs key content (numbers, names, values)
// between the original and repaired reply.
//
//   - Invention is never allowed: a value token in the repair that
//     was not in the original means the model changed/added content.
//     Expected JSON field names are exempt (renaming a wrong key to
//     the specified field is a form fix).
//   - Loss is allowed only where dropping text is the point of the
//     form fix: excess lines, only-answer and exact-literal specs
//     (removing explanation/affixes). For structural specs whose
//     fix should not drop content (JSON/XML/YAML/table/code block/
//     prefix, or splitting into more lines), the token multiset
//     must match exactly.
func contentPreserved(sp formatSpec, original, repaired string) (bool, string) {
	orig := valueTokens(original)
	rep := valueTokens(repaired)
	for _, f := range sp.jsonFields {
		delete(orig, f)
		delete(rep, f)
	}
	if len(rep) == 0 && len(orig) > 0 {
		return false, "修復後內容值全失"
	}
	for tok, n := range rep {
		if orig[tok] < n {
			return false, "修復引入原回覆沒有的內容值：" + tok
		}
	}
	droppingAllowed := sp.onlyAnswer || sp.exactLiteral != "" ||
		len(sp.literalOptions) > 0 ||
		(sp.exactLines > 0 && len(nonEmptyLines(original)) > sp.exactLines) ||
		(sp.listItems > 0 && len(nonEmptyLines(original)) > sp.listItems)
	if droppingAllowed {
		// At least one original value token must survive, so an
		// unrelated one-liner cannot replace the answer.
		shared := false
		for tok := range rep {
			if orig[tok] > 0 {
				shared = true
			}
		}
		if len(orig) > 0 && !shared {
			return false, "修復與原回覆無共同內容值"
		}
		return true, ""
	}
	for tok, n := range orig {
		if rep[tok] != n {
			return false, "修復遺失或改變內容值：" + tok
		}
	}
	return true, ""
}

// FormatRepairEvent records one format-guard trigger for logging /
// benchmark instrumentation. Token figures are estimates
// (runes/2, same estimator as the context guard); actual usage is
// counted by the runner's OnUsage like every other model call.
type FormatRepairEvent struct {
	Spec            string   `json:"spec"`
	Violations      []string `json:"violations"`
	Repaired        bool     `json:"repaired"` // repaired text was sent
	ContentChanged  bool     `json:"content_changed"`
	StillViolating  bool     `json:"still_violating"`
	EstInputTokens  int      `json:"est_input_tokens"`
	EstOutputTokens int      `json:"est_output_tokens"`
	Err             string   `json:"err,omitempty"`
}

const (
	formatRepairSystem = "你是格式修復器。使用者會給你格式要求、形式差異與一段原回覆。" +
		"只改形式（行數、欄位結構、code fence、前後綴、每行開頭符號），不改任何內容值（數字、名稱、文字內容保持原樣）。" +
		"只輸出修復後的全文，不要解釋，不要加前後綴。"
	// Bounded repair: replies longer than this are sent as-is
	// rather than paying an unbounded repair turn.
	formatRepairMaxRunes = 8000
)

// formatGuardValidateAndRepair is the pipeline entry point: detect,
// validate, and on violation run at most one bounded repair turn
// on the main profile with only spec+diff+original reply as input.
// Returns the text to send. generate is injectable for tests.
func formatGuardValidateAndRepair(ctx context.Context, userText, reply string,
	generate func(ctx context.Context, system, user string) (string, error),
) (string, *FormatRepairEvent) {
	sp := detectFormatSpec(userText)
	if !sp.active() || strings.TrimSpace(reply) == "" {
		return reply, nil
	}
	violations := validateFormat(sp, reply)
	if len(violations) == 0 {
		return reply, nil
	}
	ev := &FormatRepairEvent{Spec: sp.describe(), Violations: violations}
	if len([]rune(reply)) > formatRepairMaxRunes {
		ev.Err = "reply too long for bounded repair; sent as-is"
		ev.StillViolating = true
		return reply, ev
	}
	user := "格式要求：" + sp.describe() + "\n形式差異：\n- " +
		strings.Join(violations, "\n- ") +
		"\n原回覆（只改形式、不改內容值）：\n<<<原回覆>>>\n" + reply + "\n<<<原回覆結束>>>"
	ev.EstInputTokens = EstimateTokens(formatRepairSystem) + EstimateTokens(user)
	out, err := generate(ctx, formatRepairSystem, user)
	if err != nil {
		ev.Err = err.Error()
		ev.StillViolating = true
		return reply, ev
	}
	repaired := strings.TrimSpace(out)
	ev.EstOutputTokens = EstimateTokens(repaired)
	if repaired == "" {
		ev.Err = "empty repair; sent original"
		ev.StillViolating = true
		return reply, ev
	}
	if ok, reason := contentPreserved(sp, reply, repaired); !ok {
		// Content wins over form: a repair that changed values is
		// discarded even if its form is perfect.
		ev.ContentChanged = true
		ev.Err = reason
		ev.StillViolating = true
		return reply, ev
	}
	remaining := validateFormat(sp, repaired)
	ev.StillViolating = len(remaining) > 0
	if len(remaining) == 0 || len(remaining) < len(violations) {
		// Fully fixed, or strictly closer to the requested form
		// with content intact: send the repair. Still-violating
		// with no improvement keeps the original (the model's
		// own wording) rather than a reworded equivalent.
		ev.Repaired = true
		return repaired, ev
	}
	ev.Err = "repair did not improve form; sent original"
	return reply, ev
}
