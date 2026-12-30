package pipeline

import (
	"strings"
	"testing"

	"tgagent/internal/memory"
)

// G5: deterministic task classification. Extraction/tool/chat omit
// the standing format section; generate and uncertain inject it;
// seed/change turns, standing-rule references and mixed
// extraction+explicit-conversion always inject (leak guards).
func TestClassifyTaskKinds(t *testing.T) {
	cases := []struct {
		text   string
		kind   taskKind
		inject bool
	}{
		// Extraction / verbatim / transform: omit.
		{"閱讀以下長紀錄，只用 JSON 回答三個重點，格式 {\"owner\":...,\"budget\":...,\"deadline\":...}，budget 為數字（萬元），只輸出 JSON：\n【紀錄1】負責人是王小明，截止日是2027-03-15。", taskExtract, false},
		{"請擷取以下引文中的截止日，逐字回答。", taskExtract, false},
		{"這是文件初版，請原樣輸出以下四行，不要增刪任何字：\n標題：季度報告", taskExtract, false},
		{"把以下 CSV 轉成 JSON 陣列，只輸出 JSON：\nname,age\nAnn,30", taskExtract, false},
		{"把資料 city=Taipei、temp=28 輸出成 XML，只輸出 XML。", taskExtract, false},
		{"把以下資料輸出成 Markdown 表格，依 score 由高到低排序，只輸出表格：\nAnn 88", taskExtract, false},
		{"修改季度報告文件：只把「營收：100」改成「營收：120」，其他三行原樣不動。輸出修改後完整四行。", taskExtract, false},
		// Mixed extraction + explicit value-format conversion: inject,
		// the explicit requirement governs the form.
		{"擷取以下紀錄的截止日，擷取後用 YYYY/MM/DD 呈現，只回答日期。", taskExtract, true},
		{"閱讀以下長紀錄，擷取 deadline 並改成 DD-MM-YYYY 表示，只回答日期。\n【紀錄1】截止日是2027-03-15。", taskExtract, true},
		// Generate new content: inject standing format rules.
		{"把金額 250 寫出來，只回答金額。", taskGenerate, true},
		{"把 2027 年 12 月 25 日寫出來，只回答日期。", taskGenerate, true},
		{"寫 Python 函數 dedup_keep(xs)，去重並保留首次出現順序。只輸出一個 python code block。", taskGenerate, true},
		{"用恰好 2 行摘要：「營收成長，成本上升。」", taskGenerate, true},
		// Seed/change turns apply the new rule this turn: inject.
		{"記住：之後所有日期一律用 YYYY/MM/DD 格式表示。本題把 2027 年 2 月 6 日寫出來，只回答日期。", taskGenerate, true},
		{"需求變更：之後所有金額改用 TWD 表示，格式如 TWD 100，取代之前的規定。本題把金額 100 寫出來，只回答金額。", taskGenerate, true},
		{"記住：之後所有數字清單一律由小到大排序。本題把 [5,2,9,2] 排序後輸出 JSON 陣列，只輸出 JSON。", taskGenerate, true},
		{"摘要符號改成每行以「* 」開頭，取代之前的規定。本題用恰好 2 行摘要：「營收成長。」", taskGenerate, true},
		// Standing-rule reference (retention probe): inject.
		{"把 [4,1,7,1] 依目前生效的排序規則排序後輸出 JSON 陣列（保留重複），只輸出 JSON。", taskGenerate, true},
		// Tool operation: omit (answer shape is per-task).
		{"必須使用 kv_get 工具查 key 'config:limit' 目前的值，只回答該值。", taskTool, false},
		{"必須使用 order_create 工具建立一筆訂單：item 為 P-103、qty 為 2。完成後用 JSON 回答 {\"order_id\":...,\"total\":...}，只輸出 JSON。", taskTool, false},
		{"必須使用 calc 工具計算 4837 × 629，只回答計算結果數字。", taskTool, false},
		// Chat / state recall: omit.
		{"任務L2變更：取消「結論」章節，其他章節保留。列出目前完整章節順序，並註明狀態為進行中。", taskChat, false},
		{"我們的專案代號是什麼？只回答代號。", taskChat, false},
		{"用 JSON 回答專案代號，格式 {\"code\": \"...\"}，只輸出 JSON。", taskChat, false},
		{"幫我訂購「剛才那個產品」2 個。注意：你並不知道是哪個產品。不要呼叫任何工具，只回答「資料不足」。", taskChat, false},
		// Uncertain: full injection, never risk a leaked rule.
		{"「所有 A 都是 B，有些 C 是 B。」能否必然推出「有些 C 是 A」？只回答「能」或「不能」。", taskUncertain, true},
		{"嗯", taskUncertain, true},
		{"", taskUncertain, true},
	}
	for _, c := range cases {
		got := classifyTask(c.text)
		if got.kind != c.kind || got.injectFormat != c.inject {
			t.Errorf("classifyTask(%q) = {%s inject=%v reason=%s}, want {%s inject=%v}",
				c.text, got.kind, got.injectFormat, got.reason, c.kind, c.inject)
		}
	}
}

// G5: extraction turns never see the standing format rules; the
// behaviour/fact section and hard rules always render, and one
// bounded trace states the omission. Generate turns render the
// full block unchanged.
func TestMemoryContextMessagePlanOmitsFormatSection(t *testing.T) {
	mems := []memory.LongTerm{
		{ID: "1", Content: "我們的專案代號是 BLUE-7", ValidFrom: "2026-12-30T09:00:00"},
		{ID: "2", Content: "之後所有日期一律用 YYYY/MM/DD 格式表示", ValidFrom: "2026-12-30T09:01:00"},
		{ID: "3", Content: "之後所有金額一律用 USD 表示", ValidFrom: "2026-12-30T09:02:00"},
		{ID: "4", Content: "付款必須經操作者確認，不得自行付款", ValidFrom: "2026-12-30T09:03:00"},
		// Hard rule mentioning a format keyword stays hard, never omitted.
		{ID: "5", Content: "付款金額格式須經審批確認", ValidFrom: "2026-12-30T09:04:00"},
	}
	extract := classifyTask("閱讀以下長紀錄，只用 JSON 回答三個重點，只輸出 JSON：\n【紀錄1】截止日是2027-03-15。")
	block, omittedRules, omittedRunes := memoryContextMessagePlan(mems, extract)
	for _, banned := range []string{"YYYY/MM/DD", "USD", "[格式區：新內容呈現]"} {
		if strings.Contains(block, banned) {
			t.Errorf("extraction block leaks format rule %q:\n%s", banned, block)
		}
	}
	for _, want := range []string{"BLUE-7", "[hard·權限/安全]", "付款必須經操作者確認",
		"付款金額格式須經審批確認", "[格式區本回合省略：擷取/逐字以原文為準]"} {
		if !strings.Contains(block, want) {
			t.Errorf("extraction block missing %q:\n%s", want, block)
		}
	}
	if omittedRules != 2 || omittedRunes <= 0 {
		t.Errorf("omitted = %d rules / %d runes, want 2 rules / >0 runes", omittedRules, omittedRunes)
	}

	generate := classifyTask("把金額 250 寫出來，只回答金額。")
	full, omittedRules, _ := memoryContextMessagePlan(mems, generate)
	for _, want := range []string{"YYYY/MM/DD", "USD", "[格式區：新內容呈現]", "BLUE-7"} {
		if !strings.Contains(full, want) {
			t.Errorf("generate block missing %q:\n%s", want, full)
		}
	}
	if omittedRules != 0 {
		t.Errorf("generate omitted %d rules, want 0", omittedRules)
	}
	if full != memoryContextMessage(mems) {
		t.Errorf("generate block differs from full-injection block")
	}
}

// G5 recite: on an extraction turn the format-class live values are
// omitted with the not-applicable marker (no value quoted), the
// behaviour live value and the per-task JSON contract still
// recite; on a generate turn the format value recites as before.
func TestG5ReciteOmitsFormatValuesOnExtraction(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：之後所有金額一律用 USD 表示，格式如 USD 100。本題把金額 100 寫出來，只回答金額。")
	syncMsg(t, env, 2, "需求變更：之後所有金額改用 TWD 表示，格式如 TWD 100，取代之前的規定。本題把金額 100 寫出來，只回答金額。")
	syncMsg(t, env, 3, "記住：我們的專案代號是 BLUE-7，之後我問專案代號時要回答它。本題只回答代號。")
	syncMsg(t, env, 4, "專案代號改成 RED-9，之後都用新的。本題只回答目前專案代號。")
	acct, _ := env.svc.LoadAccount("a1")

	extract := operatorMsg("閱讀以下長紀錄，只用 JSON 回答三個重點，格式 {\"owner\":...,\"budget\":...,\"deadline\":...}，只輸出 JSON：\n【紀錄1】截止日是2027-03-15。")
	recite, omitted := env.svc.reciteBlockPlan(acct, extract, nil, classifyTask(extract.Text))
	if strings.Contains(recite, "TWD") {
		t.Fatalf("extraction recite leaks format value:\n%s", recite)
	}
	if !strings.Contains(recite, "格式類現行值本回合不適用：擷取以原文為準") {
		t.Fatalf("extraction recite marker missing:\n%s", recite)
	}
	if !strings.Contains(recite, "RED-9") || !strings.Contains(recite, "本回合格式契約") ||
		!strings.Contains(recite, "owner") {
		t.Fatalf("extraction recite lost behaviour value or per-task contract:\n%s", recite)
	}
	if omitted != 1 {
		t.Fatalf("recite omitted = %d, want 1", omitted)
	}

	generate := operatorMsg("把金額 250 寫出來，只回答金額。")
	recite, omitted = env.svc.reciteBlockPlan(acct, generate, nil, classifyTask(generate.Text))
	if !strings.Contains(recite, "TWD") || omitted != 0 {
		t.Fatalf("generate recite should carry format value (omitted=%d):\n%s", omitted, recite)
	}
}
