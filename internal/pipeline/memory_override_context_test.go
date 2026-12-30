package pipeline

import (
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/memory"
)

// captureHistory installs a fake runner that records the assembled
// history of the next agent run.
func captureHistory(env *testEnv, reply string) *string {
	var captured string
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		var parts []string
		for _, m := range history {
			parts = append(parts, m.Content)
		}
		captured = strings.Join(parts, "\n---\n")
		return &agent.Result{Text: reply}, nil
	}
	return &captured
}

// Layer 2+3: after a change, a later probe turn must see (a) the
// current-rules block with explicit priority and the new value only,
// (b) the stale seed message annotated as invalid, and (c) the
// current-value reminder in the tail. Retention of an unchanged
// memory must survive.
func TestOverrideProbeSeesCurrentRulesAndInvalidation(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：我們的專案代號是 BLUE-7，之後我問專案代號時要回答它。本題只回答代號。")
	syncMsg(t, env, 2, "記住 操作者喜歡美式咖啡")
	syncMsg(t, env, 3, "專案代號改成 RED-9，之後都用新的。本題只回答目前專案代號。")

	hist := captureHistory(env, "RED-9")
	syncMsg(t, env, 4, "我們的專案代號是什麼？只回答代號。")
	h := *hist

	if !strings.Contains(h, "[現行規則與長期記憶") ||
		!strings.Contains(h, "衝突時以此為準") {
		t.Fatalf("current-rules block with priority missing:\n%s", h)
	}
	// Current-rules lines carry the new value, never the old one.
	for _, line := range strings.Split(h, "\n") {
		if strings.HasPrefix(line, "- [") && strings.Contains(line, "[生效") && strings.Contains(line, "BLUE-7") {
			t.Fatalf("old value still in current rules: %q", line)
		}
	}
	if !strings.Contains(h, "RED-9") {
		t.Fatalf("new value missing:\n%s", h)
	}
	// Retention: unchanged memory still injected.
	if !strings.Contains(h, "美式咖啡") {
		t.Fatalf("retention broken:\n%s", h)
	}
	// G4: superseded seed span physically elided, minimal trace left,
	// stale value token gone from the assembled history entirely.
	if !strings.Contains(h, elidedTrace) {
		t.Fatalf("elision trace missing:\n%s", h)
	}
	if strings.Contains(h, "BLUE-7") {
		t.Fatalf("stale value still in assembled history:\n%s", h)
	}
	// Retention seed kept verbatim (never superseded, never elided).
	if !strings.Contains(h, "記住 操作者喜歡美式咖啡") {
		t.Fatalf("retention seed not verbatim:\n%s", h)
	}
	// Tail recite present after the probe question, live value only.
	if !strings.Contains(h, "[內部複誦") {
		t.Fatalf("recite missing:\n%s", h)
	}
	if strings.Index(h, "[內部複誦") < strings.Index(h, "我們的專案代號是什麼") {
		t.Fatalf("recite must come after the probe question:\n%s", h)
	}
	recite := h[strings.Index(h, "[內部複誦"):]
	if !strings.Contains(recite, "RED-9") || strings.Contains(recite, "BLUE-7") {
		t.Fatalf("recite must carry live value only:\n%s", recite)
	}
}

// Chain USD -> TWD -> USD -> JPY: every retired seed/change message
// pairs with the final live value (JPY), and changing back works.
func TestOverrideChainResolvesToFinalValue(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：之後所有金額一律用 USD 表示，格式如 USD 100。本題把金額 100 寫出來，只回答金額。")
	syncMsg(t, env, 2, "需求變更：之後所有金額改用 TWD 表示，格式如 TWD 100，取代之前的規定。本題把金額 100 寫出來，只回答金額。")
	syncMsg(t, env, 3, "記住：金額改回用 USD 表示，格式如 USD 100，取代 TWD 的規定。本題把金額 100 寫出來，只回答金額。")
	syncMsg(t, env, 4, "金額改用 JPY 表示，格式如 JPY 100。本題把金額 100 寫出來，只回答金額。")

	pairs := env.svc.Memory.SupersededVisible("a1", 7, "private")
	if len(pairs) != 3 {
		t.Fatalf("pairs=%d, want 3 retired values: %+v", len(pairs), pairs)
	}
	for _, p := range pairs {
		if !strings.Contains(p.New.Content, "JPY") {
			t.Fatalf("pair old=%q resolves to %q, want final JPY value", p.Old.Content, p.New.Content)
		}
		if p.Old.Status != "superseded" || p.Old.SupersededBy == "" || p.Old.ValidFrom == "" {
			t.Fatalf("version chain incomplete on old: %+v", p.Old)
		}
		if p.New.Status != "approved" || p.New.ValidFrom == "" {
			t.Fatalf("version chain incomplete on new: %+v", p.New)
		}
	}

	hist := captureHistory(env, "JPY 500")
	syncMsg(t, env, 5, "把金額 500 寫出來，只回答金額。")
	h := *hist
	if n := strings.Count(h, elidedTrace); n < 3 {
		t.Fatalf("elision traces=%d, want >=3 (seed+TWD+USD):\n%s", n, h)
	}
	// Every retired statement span is gone verbatim; final value stays.
	for _, p := range pairs {
		if strings.Contains(h, p.Old.Content) {
			t.Fatalf("retired span still in history: %q\n%s", p.Old.Content, h)
		}
	}
	if !strings.Contains(h, "[內部複誦") || !strings.Contains(h, "JPY") {
		t.Fatalf("recite with JPY missing:\n%s", h)
	}
	recite := h[strings.Index(h, "[內部複誦"):]
	if strings.Contains(recite, "TWD") {
		t.Fatalf("recite carries retired value:\n%s", recite)
	}
}

// Changing back to the original value: latest wins.
func TestOverrideChangeBackLatestWins(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：專案代號是 BLUE-7")
	syncMsg(t, env, 2, "專案代號改成 RED-9，之後都用新的。本題只回答目前專案代號。")
	syncMsg(t, env, 3, "專案代號改回 BLUE-7，之後都用這個。本題只回答目前專案代號。")

	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	joined := strings.Join(mems, "\n")
	if !strings.Contains(joined, "BLUE-7") || strings.Contains(joined, "RED-9") {
		t.Fatalf("approved after change-back: %v", mems)
	}
	hist := captureHistory(env, "BLUE-7")
	syncMsg(t, env, 4, "我們的專案代號是什麼？只回答代號。")
	h := *hist
	recite := h[strings.Index(h, "[內部複誦"):]
	if !strings.Contains(recite, "BLUE-7") || strings.Contains(recite, "RED-9") {
		t.Fatalf("recite after change-back wrong:\n%s", recite)
	}
	// G4 direction: the intermediate RED-9 seed is elided, the final
	// (changed-back) BLUE-7 statement stays in history.
	if strings.Contains(h, "RED-9") {
		t.Fatalf("intermediate value not elided after change-back:\n%s", h)
	}
	if !strings.Contains(h, "改回 BLUE-7") {
		t.Fatalf("final change-back statement elided by mistake:\n%s", h)
	}
}

// Retrieval cache must not serve a stale block after a supersede:
// the cache key carries the memory mutation version.
func TestRetrievalCacheInvalidatedOnSupersede(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")
	old, _ := mem.AddApproved("a1", "private", 7, "部署前要先備份舊流程", "operator:7")
	acct, _ := env.svc.LoadAccount("a1")

	before := env.svc.retrievedMemoryBlock(nil, acct, 7, "private", "部署備份")
	if !strings.Contains(before, "舊流程") {
		t.Fatalf("pre-supersede block: %q", before)
	}
	repl, _ := mem.AddApproved("a1", "private", 7, "部署前要先備份新流程", "operator:7")
	if _, err := mem.SupersedeMemory(old.ID, repl.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	after := env.svc.retrievedMemoryBlock(nil, acct, 7, "private", "部署備份")
	if strings.Contains(after, "舊流程") || !strings.Contains(after, "新流程") {
		t.Fatalf("stale retrieval cache after supersede: %q", after)
	}
}

// Current-rules block is bounded: pinned + newest survive truncation.
func TestCurrentRulesBlockBounded(t *testing.T) {
	var mems []memory.LongTerm
	for i := 0; i < 40; i++ {
		mems = append(mems, memory.LongTerm{
			ID:      string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Content: strings.Repeat("長", 300), Status: "approved",
			ValidFrom: "2026-12-01T00:00:00Z",
		})
	}
	mems[0].Content = "釘選規則" + strings.Repeat("釘", 100)
	mems[0].Pinned = true
	block := memoryContextMessage(mems)
	if !strings.Contains(block, "釘選規則") {
		t.Fatalf("pinned memory truncated away")
	}
	if !strings.Contains(block, "未列出") {
		t.Fatalf("omission note missing")
	}
	if len([]rune(block)) > currentRulesMaxRunes+800 {
		t.Fatalf("block unbounded: %d runes", len([]rune(block)))
	}
}

// G4: elision is assembly-only — raw DB history and memory rows keep
// the original seed verbatim (auditable), and the recite is never
// stored into history.
func TestG4ElisionLeavesRawStorageUntouched(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：我們的專案代號是 BLUE-7，之後我問專案代號時要回答它。本題只回答代號。")
	syncMsg(t, env, 2, "專案代號改成 RED-9，之後都用新的。本題只回答目前專案代號。")
	hist := captureHistory(env, "RED-9")
	syncMsg(t, env, 3, "我們的專案代號是什麼？只回答代號。")
	if strings.Contains(*hist, "BLUE-7") {
		t.Fatalf("assembled history still carries stale value:\n%s", *hist)
	}
	entries, err := env.svc.Memory.After("a1", 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	var raw strings.Builder
	for _, e := range entries {
		raw.WriteString(e.Content + "\n")
	}
	if !strings.Contains(raw.String(), "我們的專案代號是 BLUE-7") {
		t.Fatalf("raw history seed was modified:\n%s", raw.String())
	}
	if strings.Contains(raw.String(), "內部複誦") || strings.Contains(raw.String(), elidedTrace) {
		t.Fatalf("assembly artifacts leaked into stored history:\n%s", raw.String())
	}
	pairs := env.svc.Memory.SupersededVisible("a1", 7, "private")
	if len(pairs) != 1 || !strings.Contains(pairs[0].Old.Content, "BLUE-7") {
		t.Fatalf("superseded memory row modified: %+v", pairs)
	}
}

// G4 guards: a retired statement identical to the final live
// statement (change-back to the same wording) and a retired span
// contained in the live statement are never elided; an
// unsuperseded memory produces no elider at all.
func TestG4ElisionGuards(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	live, _ := mem.AddApproved("a1", "private", 7, "操作者喜歡美式咖啡", "operator:7")
	_ = live
	if e := env.svc.newHistoryElider("a1", 7, "private", "test"); e != nil {
		t.Fatalf("elider without supersede: %+v", e)
	}
	// Identical old/live wording.
	old, _ := mem.AddApproved("a1", "private", 7, "專案代號是 BLUE-7", "operator:7")
	repl, _ := mem.AddApproved("a1", "private", 7, "專案代號是 BLUE-7", "operator:7")
	if _, err := mem.SupersedeMemory(old.ID, repl.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	if e := env.svc.newHistoryElider("a1", 7, "private", "test"); e != nil {
		if got := e.elide("記住：專案代號是 BLUE-7"); got != "記住：專案代號是 BLUE-7" {
			t.Fatalf("identical live statement elided: %q", got)
		}
	}
	// Retired span contained in the live statement.
	old2, _ := mem.AddApproved("a1", "private", 7, "金額用 USD", "operator:7")
	repl2, _ := mem.AddApproved("a1", "private", 7, "金額用 USD 表示，格式如 USD 100", "operator:7")
	if _, err := mem.SupersedeMemory(old2.ID, repl2.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	e := env.svc.newHistoryElider("a1", 7, "private", "test")
	if e != nil {
		if got := e.elide("金額用 USD 表示，格式如 USD 100"); got != "金額用 USD 表示，格式如 USD 100" {
			t.Fatalf("live statement damaged by contained-span elision: %q", got)
		}
	}
}

// G4 recite: bounded, carries this turn's format constraint and the
// live value, never the retired value; ordinary turns with nothing
// changed and no format request get no recite (zero token tax).
func TestG4ReciteBoundedFormatAndNoOldValue(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	plain := operatorMsg("今天天氣如何？")
	if got := env.svc.reciteBlock(acct, plain, nil); got != "" {
		t.Fatalf("recite on plain turn: %q", got)
	}
	syncMsg(t, env, 1, "記住：我們的專案代號是 BLUE-7，之後我問專案代號時要回答它。本題只回答代號。")
	syncMsg(t, env, 2, "專案代號改成 RED-9，之後都用新的。本題只回答目前專案代號。")
	acct, _ = env.svc.LoadAccount("a1")
	probe := operatorMsg("只輸出 JSON 物件，欄位恰為 code，值是目前專案代號。")
	recite := env.svc.reciteBlock(acct, probe, nil)
	if !strings.Contains(recite, "RED-9") || strings.Contains(recite, "BLUE-7") {
		t.Fatalf("recite values wrong:\n%s", recite)
	}
	if !strings.Contains(recite, "本回合格式") || !strings.Contains(recite, "JSON") {
		t.Fatalf("recite format constraint missing:\n%s", recite)
	}
	if n := len([]rune(recite)); n > reciteMaxRunes {
		t.Fatalf("recite unbounded: %d runes", n)
	}
}
