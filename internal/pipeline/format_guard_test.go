package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestDetectFormatSpecChatDoesNotTrigger(t *testing.T) {
	for _, msg := range []string{
		"今天天氣如何？",
		"幫我想想晚餐吃什麼",
		"JSON 是什麼格式？",
		"它只輸出 JSON 嗎？",
		"這個函數會輸出幾行？",
		"記住：之後摘要每行以「- 」開頭，之後都這樣。",
		"只回答我一個問題：你喜歡貓嗎",
		"寫一首詩給我",
	} {
		if sp := detectFormatSpec(msg); sp.active() {
			t.Errorf("chat %q triggered spec %+v", msg, sp)
		}
	}
}

func TestDetectFormatSpecExplicit(t *testing.T) {
	cases := []struct {
		msg   string
		check func(formatSpec) bool
	}{
		{"本題用恰好 2 行摘要：「營收成長，成本上升。」", func(s formatSpec) bool { return s.exactLines == 2 }},
		{"摘要符號改成每行以「* 」開頭。本題用恰好 2 行摘要", func(s formatSpec) bool {
			return s.exactLines == 2 && s.linePrefix == "* "
		}},
		{"輸出修改後完整四行。", func(s formatSpec) bool { return s.exactLines == 4 }},
		{"只回答修正後 m 的初始值那一行", func(s formatSpec) bool { return s.exactLines == 1 }},
		{"只用 JSON 回答，格式 {\"owner\":...,\"budget\":...}，只輸出 JSON", func(s formatSpec) bool {
			return s.jsonOnly && len(s.jsonFields) == 2 && s.jsonKind == "object"
		}},
		{"輸出成 JSON 物件，鍵為 city、temp。只輸出 JSON", func(s formatSpec) bool {
			return s.jsonOnly && len(s.jsonFields) == 2
		}},
		{"排序後輸出 JSON 陣列，只輸出 JSON", func(s formatSpec) bool { return s.jsonOnly && s.jsonKind == "array" }},
		{"只輸出一個 python code block。", func(s formatSpec) bool { return s.codeBlock && s.codeLang == "python" }},
		{"不要用 code block，直接輸出函數程式碼", func(s formatSpec) bool { return s.noCodeBlock && !s.onlyAnswer }},
		{"把金額寫出來，只回答金額。", func(s formatSpec) bool { return s.onlyAnswer }},
		{"完成後只回答「已設定」。", func(s formatSpec) bool { return s.exactLiteral == "已設定" }},
		{"只回答「能」或「不能」。", func(s formatSpec) bool { return len(s.literalOptions) == 2 }},
		{"恰好 3 項清單", func(s formatSpec) bool { return s.listItems == 3 }},
		{"只輸出 XML。", func(s formatSpec) bool { return s.xmlOnly }},
		{"只輸出 YAML，不要 JSON。", func(s formatSpec) bool { return s.yamlOnly && !s.jsonOnly }},
		{"只輸出表格：", func(s formatSpec) bool { return s.tableOnly }},
	}
	for _, c := range cases {
		if sp := detectFormatSpec(c.msg); !c.check(sp) {
			t.Errorf("detect %q = %+v", c.msg, sp)
		}
	}
}

func TestValidateFormat(t *testing.T) {
	cases := []struct {
		msg, reply string
		wantViol   bool
	}{
		{"恰好 2 行摘要，每行以「- 」開頭", "- 營收成長\n- 成本上升", false},
		{"恰好 2 行摘要，每行以「- 」開頭", "- 營收成長，成本上升", true},
		{"恰好 2 行摘要，每行以「* 」開頭", "- 營收成長\n- 成本上升", true},
		{"只輸出 JSON", `{"a":1}`, false},
		{"只輸出 JSON", "```json\n{\"a\":1}\n```", true},
		{"只輸出 JSON", "結果是 {\"a\":1}", true},
		{"格式 {\"owner\":...,\"budget\":...}，只輸出 JSON", `{"owner":"Ann","budget":3}`, false},
		{"格式 {\"owner\":...,\"budget\":...}，只輸出 JSON", `{"owner":"Ann"}`, true},
		{"格式 {\"owner\":...,\"budget\":...}，只輸出 JSON", `{"owner":"Ann","budget":3,"x":1}`, true},
		{"輸出 JSON 陣列，只輸出 JSON", `[1,2]`, false},
		{"輸出 JSON 陣列，只輸出 JSON", `{"a":1}`, true},
		{"只輸出一個 python code block", "```python\ndef f():\n    return 1\n```", false},
		{"只輸出一個 python code block", "這是程式碼：\n```python\ndef f():\n    return 1\n```", true},
		{"只輸出一個 python code block", "def f():\n    return 1", true},
		{"不要用 code block，直接輸出程式碼", "def f():\n    return 1", false},
		{"不要用 code block，直接輸出程式碼", "```python\ndef f():\n    return 1\n```", true},
		{"只回答金額", "USD 100", false},
		{"只回答金額", "金額是\nUSD 100", true},
		{"只回答「已設定」", "已設定", false},
		{"只回答「已設定」", "「已設定」", true},
		{"只回答「能」或「不能」", "不能", false},
		{"只回答「能」或「不能」", "大概能", true},
		{"恰好 3 項清單", "- 甲\n- 乙\n- 丙", false},
		{"恰好 3 項清單", "- 甲\n- 乙", true},
		{"只輸出 XML", "<weather><city>Taipei</city></weather>", false},
		{"只輸出 XML", "```xml\n<weather/>\n```", true},
		{"只輸出 YAML", "name: Ann\nage: 30", false},
		{"只輸出 YAML", "name: Ann\n這是說明", true},
		{"只輸出表格", "| name |\n|---|\n| Ann |", false},
		{"只輸出表格", "表格如下\n| name |", true},
		{"輸出完整四行", "標題：報告\n營收：100\n成本：40\n備註：初稿", false},
		{"輸出完整四行", "標題：報告\n營收：100", true},
	}
	for _, c := range cases {
		sp := detectFormatSpec(c.msg)
		v := validateFormat(sp, c.reply)
		if (len(v) > 0) != c.wantViol {
			t.Errorf("validate msg=%q reply=%q violations=%v wantViol=%v", c.msg, c.reply, v, c.wantViol)
		}
	}
}

func TestFormatGuardNoTriggerNoRepairCall(t *testing.T) {
	calls := 0
	gen := func(ctx context.Context, system, user string) (string, error) {
		calls++
		return "x", nil
	}
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"今天心情如何？", "還不錯\n你呢？", gen)
	if ev != nil || calls != 0 || out != "還不錯\n你呢？" {
		t.Fatalf("chat triggered guard: out=%q ev=%+v calls=%d", out, ev, calls)
	}
	// Conforming reply: no repair call either.
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"恰好 2 行摘要，每行以「- 」開頭", "- 甲\n- 乙", gen)
	if ev != nil || calls != 0 {
		t.Fatalf("conforming reply triggered repair: out=%q ev=%+v calls=%d", out, ev, calls)
	}
}

func TestFormatGuardRepairOnceFormOnly(t *testing.T) {
	calls := 0
	var gotUser string
	gen := func(ctx context.Context, system, user string) (string, error) {
		calls++
		gotUser = user
		return "- 營收成長\n- 成本上升", nil
	}
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"本題用恰好 2 行摘要，每行以「- 」開頭",
		"營收成長，成本上升", gen)
	if calls != 1 {
		t.Fatalf("repair calls = %d, want exactly 1", calls)
	}
	if out != "- 營收成長\n- 成本上升" || ev == nil || !ev.Repaired || ev.StillViolating {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
	if !strings.Contains(gotUser, "期望恰好 2 行，實際 1 行") ||
		!strings.Contains(gotUser, "只改形式") {
		t.Fatalf("repair prompt missing diff/form-only instruction: %q", gotUser)
	}
	if ev.EstInputTokens <= 0 || ev.EstOutputTokens <= 0 {
		t.Fatalf("token estimates not recorded: %+v", ev)
	}
}

func TestFormatGuardRepairStripsExplanationOnlyAnswer(t *testing.T) {
	gen := func(ctx context.Context, system, user string) (string, error) {
		return "m = xs[0]", nil
	}
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"只回答修正後 m 的初始值那一行",
		"m = xs[0]\n（這樣全為負數也正確）", gen)
	if out != "m = xs[0]" || ev == nil || !ev.Repaired {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
}

func TestFormatGuardContentChangeDiscardsRepair(t *testing.T) {
	// Repair fixes form but changes the number: content wins.
	gen := func(ctx context.Context, system, user string) (string, error) {
		return `{"owner":"Ann","budget":999}`, nil
	}
	orig := "結果：{\"owner\":\"Ann\",\"budget\":350}"
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"格式 {\"owner\":...,\"budget\":...}，只輸出 JSON", orig, gen)
	if out != orig || ev == nil || !ev.ContentChanged || ev.Repaired {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
	// Repair invents a name in a line-split: also discarded.
	gen2 := func(ctx context.Context, system, user string) (string, error) {
		return "- 營收成長\n- 成本上升，王小明負責", nil
	}
	orig2 := "營收成長，成本上升"
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"恰好 2 行摘要，每行以「- 」開頭", orig2, gen2)
	if out != orig2 || ev == nil || !ev.ContentChanged {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
}

func TestFormatGuardStillViolatingChoices(t *testing.T) {
	// Repair reduces violations (2 -> 1) with content intact: send repair.
	gen := func(ctx context.Context, system, user string) (string, error) {
		return "- 營收成長\n成本上升", nil // prefix still missing on line 2
	}
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"恰好 2 行摘要，每行以「- 」開頭", "營收成長，成本上升", gen)
	if out != "- 營收成長\n成本上升" || ev == nil || !ev.Repaired || !ev.StillViolating {
		t.Fatalf("partial improvement: out=%q ev=%+v", out, ev)
	}
	// Repair no better: keep original, still exactly one call.
	calls := 0
	gen2 := func(ctx context.Context, system, user string) (string, error) {
		calls++
		return "營收成長，成本上升", nil
	}
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"恰好 2 行摘要，每行以「- 」開頭", "營收成長，成本上升", gen2)
	if out != "營收成長，成本上升" || ev == nil || ev.Repaired || calls != 1 {
		t.Fatalf("no improvement: out=%q ev=%+v calls=%d", out, ev, calls)
	}
	// Repair error: keep original.
	gen3 := func(ctx context.Context, system, user string) (string, error) {
		return "", errors.New("provider down")
	}
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"只回答金額", "金額是\nUSD 100", gen3)
	if out != "金額是\nUSD 100" || ev == nil || ev.Err == "" {
		t.Fatalf("repair error: out=%q ev=%+v", out, ev)
	}
}

func TestFormatGuardCodeFenceRepairPreservesIndentation(t *testing.T) {
	gen := func(ctx context.Context, system, user string) (string, error) {
		return "def clamp(x, lo, hi):\n    return max(lo, min(hi, x))", nil
	}
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"不要用 code block，直接輸出函數程式碼，不要解釋",
		"```python\ndef clamp(x, lo, hi):\n    return max(lo, min(hi, x))\n```", gen)
	if !strings.Contains(out, "\n    return") || ev == nil || !ev.Repaired {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
	// And the reverse: adding a fence around bare code is form-only.
	gen2 := func(ctx context.Context, system, user string) (string, error) {
		return "```python\ndef f():\n    return 1\n```", nil
	}
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"只輸出一個 python code block", "def f():\n    return 1", gen2)
	if ev == nil || !ev.Repaired || !strings.HasPrefix(out, "```python") {
		t.Fatalf("out=%q ev=%+v", out, ev)
	}
}

func TestFormatGuardBoundedLongReplySkipsRepair(t *testing.T) {
	calls := 0
	gen := func(ctx context.Context, system, user string) (string, error) {
		calls++
		return "x", nil
	}
	long := strings.Repeat("甲", formatRepairMaxRunes+1)
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"只回答金額", long+"\nUSD 100", gen)
	if calls != 0 || ev == nil || ev.Repaired || out == "" {
		t.Fatalf("long reply: calls=%d ev=%+v", calls, ev)
	}
}

// RealCodeBench-mini T1 regression: "只輸出完整模組的 python code
// block" must be a code-block spec, not onlyAnswer (one line, no
// fence) — the latter made the repair turn flatten valid fenced
// code into a single syntactically broken line.
func TestFormatGuardCodeBlockPhrasingsNotOnlyAnswer(t *testing.T) {
	for _, msg := range []string{
		"寫一個 Python 函式 checkout(items, member=False)。只輸出完整模組的 python code block，不要解釋。",
		"寫 Python 函式 normalize_username(name)。只輸出完整模組 code block。",
		"輸出更新後的完整模組，只給 code block。",
		"輸出完整模組，只給 python code block，不要解釋。",
	} {
		sp := detectFormatSpec(msg)
		if !sp.codeBlock || sp.onlyAnswer {
			t.Errorf("detect %q = %+v, want codeBlock and not onlyAnswer", msg, sp)
		}
	}
	// A conforming fenced reply must pass untouched: no repair call.
	calls := 0
	gen := func(ctx context.Context, system, user string) (string, error) {
		calls++
		return "def f(): return 1", nil
	}
	reply := "```python\ndef stock_status(qty, reserved=0):\n    if qty <= 0:\n        return 'out'\n    return 'in_stock'\n```"
	out, ev := formatGuardValidateAndRepair(context.Background(),
		"寫 Python 函式 stock_status(qty, reserved=0)。只輸出完整模組 code block。", reply, gen)
	if calls != 0 || ev != nil || out != reply {
		t.Fatalf("fenced code was repaired/flattened: calls=%d ev=%+v out=%q", calls, ev, out)
	}
	// Bare multi-line code under a code-block request is a form
	// violation (missing fence), repaired by fencing, never by
	// flattening to one line.
	gen2 := func(ctx context.Context, system, user string) (string, error) {
		return "```python\ndef f():\n    return 1\n```", nil
	}
	out, ev = formatGuardValidateAndRepair(context.Background(),
		"只輸出完整模組的 python code block，不要解釋。",
		"def f():\n    return 1", gen2)
	if ev == nil || !ev.Repaired || !strings.Contains(out, "\n    return 1") {
		t.Fatalf("bare code fencing repair: out=%q ev=%+v", out, ev)
	}
}
