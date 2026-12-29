package letta

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tgagent/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestBlockStoreLifecycleVersionsRollbackAndPersonaSync(t *testing.T) {
	st := newTestStore(t)
	bs, err := NewBlockStore(st)
	if err != nil {
		t.Fatal(err)
	}
	if !bs.Enabled() {
		t.Fatalf("letta blocks should default to enabled")
	}
	_ = st.SetSetting(FeatureFlagSettingKey, "0")
	if bs.Enabled() {
		t.Fatalf("feature flag 0 should disable blocks")
	}
	_ = st.SetSetting(FeatureFlagSettingKey, "1")

	// Seed account and migrate persona -> persona block
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,persona,created_at,updated_at) VALUES('acct-1','Bot','我是初始人格',?,?)`, store.Now(), store.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.MigrateAllAccounts(); err != nil {
		t.Fatal(err)
	}
	pb, err := bs.GetByLabel("account", "acct-1", PersonaBlockLabel)
	if err != nil || pb.Value != "我是初始人格" || pb.ReadOnly {
		t.Fatalf("persona migration mismatch: %+v err=%v", pb, err)
	}

	// Agent edits persona block -> accounts.persona stays synced + version recorded
	_, err = bs.Append("account", "acct-1", PersonaBlockLabel, "語氣更輕鬆")
	if err != nil {
		t.Fatal(err)
	}
	var dbPersona string
	_ = st.DB().QueryRow(`SELECT persona FROM accounts WHERE id='acct-1'`).Scan(&dbPersona)
	if !strings.Contains(dbPersona, "語氣更輕鬆") {
		t.Fatalf("accounts.persona not synced: %q", dbPersona)
	}
	vers, err := bs.ListVersions(pb.ID)
	if err != nil || len(vers) != 2 {
		t.Fatalf("expected 2 versions, got %d err=%v", len(vers), err)
	}
	// Rollback to v1
	rolled, err := bs.Rollback(pb.ID, 1, "admin")
	if err != nil || rolled.Value != "我是初始人格" {
		t.Fatalf("rollback failed: %+v err=%v", rolled, err)
	}
	_ = st.DB().QueryRow(`SELECT persona FROM accounts WHERE id='acct-1'`).Scan(&dbPersona)
	if dbPersona != "我是初始人格" {
		t.Fatalf("accounts.persona not rolled back: %q", dbPersona)
	}

	// Shared block links + edit primitives
	b, err := bs.Create(Block{
		Label:       "working_notes",
		Description: "目前待辦與脈絡",
		Value:       "line one",
		Limit:       80,
	}, "account", "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.Link(b.ID, "chat", "acct-1:100"); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Replace("chat", "acct-1:100", "working_notes", "line one", "line 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.InsertLine("account", "acct-1", "working_notes", "line 2", 2); err != nil {
		t.Fatal(err)
	}
	got, _ := bs.GetByLabel("account", "acct-1", "working_notes")
	if got.Value != "line 1\nline 2" {
		t.Fatalf("unexpected shared value: %q", got.Value)
	}
	if _, err := bs.Rethink("account", "acct-1", "working_notes", strings.Repeat("x", 100)); !errors.Is(err, ErrBlockLimitExceed) {
		t.Fatalf("expected ErrBlockLimitExceed, got %v", err)
	}

	// Read-only block protection + SplitBlocksByReadOnly
	_, err = bs.Create(Block{Label: "rules", Value: "static", ReadOnly: true}, "account", "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Append("account", "acct-1", "rules", "hack"); !errors.Is(err, ErrBlockReadOnly) {
		t.Fatalf("expected ErrBlockReadOnly, got %v", err)
	}
	all, _ := bs.ListForScope("account", "acct-1")
	ro, mut := SplitBlocksByReadOnly(all)
	if len(ro) != 1 || len(mut) != 2 {
		t.Fatalf("split mismatch: ro=%d mut=%d", len(ro), len(mut))
	}
	memfs := ExportMemFS(all)
	if len(memfs) != 3 || !strings.Contains(memfs["rules.md"], "read_only: true") {
		t.Fatalf("memfs export mismatch: %+v", memfs)
	}
}

func TestCompileBlocksAndMarkdownRoundTrip(t *testing.T) {
	blocks := []Block{
		{Label: "working_notes", Description: "待辦", Value: "a\nb", Limit: 500},
		{Label: "hidden_blk", Value: "secret", Hidden: true, Limit: 500},
	}
	xml := CompileBlocks(blocks, true)
	if !strings.Contains(xml, "1→ a") || !strings.Contains(xml, "2→ b") || strings.Contains(xml, "hidden_blk") {
		t.Fatalf("unexpected xml: %s", xml)
	}
	md := SerializeMarkdown(Block{Label: "persona", Description: "自我風格", Value: "自然口語", ReadOnly: true})
	parsed := ParseMarkdown("persona", md)
	if parsed.Description != "自我風格" || !parsed.ReadOnly || parsed.Value != "自然口語" {
		t.Fatalf("markdown round-trip mismatch: %+v", parsed)
	}
}

func TestToolRuleSolverAndPersistence(t *testing.T) {
	st := newTestStore(t)
	trs, err := NewToolRuleStore(st)
	if err != nil {
		t.Fatal(err)
	}
	// Default rules include browser_handoff terminal
	defs, err := trs.Get("acct-1")
	if err != nil || len(defs) == 0 || defs[0].ToolName != "browser_handoff" {
		t.Fatalf("unexpected default rules: %+v err=%v", defs, err)
	}
	rules := []ToolRule{
		{Type: RuleInit, ToolName: "search_tools"},
		{Type: RuleChild, ToolName: "search_tools", Children: []string{"file_read", "browser_handoff"}},
		{Type: RuleMaxCountPerStep, ToolName: "file_read", MaxCountLimit: 2},
		{Type: RuleTerminal, ToolName: "browser_handoff"},
		{Type: RuleRequiredBeforeExit, ToolName: "file_read"},
	}
	if err := trs.Save("acct-1", rules); err != nil {
		t.Fatal(err)
	}
	loaded, err := trs.Get("acct-1")
	if err != nil || len(loaded) != len(rules) {
		t.Fatalf("loaded rules mismatch: %+v", loaded)
	}
	solver := NewToolRuleSolver(loaded)
	if err := solver.ValidateCall("file_read"); err == nil {
		t.Fatalf("expected InitToolRule violation")
	}
	if err := solver.ValidateCall("search_tools"); err != nil {
		t.Fatal(err)
	}
	solver.RecordCall("search_tools")
	if err := solver.ValidateCall("bash"); err == nil {
		t.Fatalf("expected ChildToolRule violation")
	}
	solver.RecordCall("file_read")
	solver.RecordCall("file_read")
	if err := solver.ValidateCall("file_read"); err == nil {
		t.Fatalf("expected MaxCountPerStep violation")
	}
	if len(solver.MissingBeforeExit()) != 0 {
		t.Fatalf("expected no missing required tools")
	}
	solver.RecordCall("browser_handoff")
	if solver.TerminalTriggered() != "browser_handoff" {
		t.Fatalf("expected terminal triggered")
	}
	if err := solver.ValidateCall("search_tools"); err == nil {
		t.Fatalf("expected call after terminal tool to be refused")
	}
}

func TestSlidingWindowSummarizerPreservesToolPairs(t *testing.T) {
	// Model thresholds
	d := ModelThresholdFor("deepseek-chat", 100000)
	if d.CompactionTokens() != 92000 {
		t.Fatalf("deepseek compaction=%d want 92000", d.CompactionTokens())
	}
	c := ModelThresholdFor("claude-sonnet-4", 0)
	if c.ContextWindow != 200000 {
		t.Fatalf("claude window=%d want 200000", c.ContextWindow)
	}

	// Sliding window must never split assistant(tool_call) from tool result
	msgs := []SlidingMsg{
		{Role: "system"},
		{Role: "user"}, {Role: "assistant"},
		{Role: "user"}, {Role: "assistant"},
		{Role: "user"}, {Role: "assistant", HasToolCalls: true}, {Role: "tool"}, {Role: "tool"},
		{Role: "assistant"}, {Role: "user"}, {Role: "assistant"},
	}
	start, end := SelectEvictionCutoff(msgs, 0.35, 4)
	if start != 1 || end <= start {
		t.Fatalf("invalid cutoff: start=%d end=%d", start, end)
	}
	if msgs[end].Role == "tool" || (msgs[end-1].Role == "assistant" && msgs[end-1].HasToolCalls) {
		t.Fatalf("cutoff split tool call/result pair at end=%d", end)
	}
	warn := MemoryPressureWarning(75000, 100000)
	if !strings.Contains(warn, "75%") || !strings.Contains(warn, "core_memory_append") {
		t.Fatalf("unexpected memory pressure warning: %s", warn)
	}
}

func TestSleepTimeStoreAndPlanParsing(t *testing.T) {
	st := newTestStore(t)
	ss, err := NewSleepTimeStore(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := ss.SaveConfig(SleepTimeConfig{Enabled: true, Frequency: 3, IdleMinutes: 5}); err != nil {
		t.Fatal(err)
	}
	due1, n1 := ss.RecordTurn("acct-1", 42)
	due2, n2 := ss.RecordTurn("acct-1", 42)
	due3, n3 := ss.RecordTurn("acct-1", 42)
	if due1 || due2 || !due3 || n1 != 1 || n2 != 2 || n3 != 3 {
		t.Fatalf("unexpected turn frequency behavior: %v/%d %v/%d %v/%d", due1, n1, due2, n2, due3, n3)
	}
	// Idle check: fast-forward 10 minutes
	dueIdle, err := ss.DueIdleChats(time.Now().Add(10 * time.Minute))
	if err != nil || len(dueIdle) != 1 || dueIdle[0].ChatID != 42 {
		t.Fatalf("expected chat 42 idle, got %+v err=%v", dueIdle, err)
	}
	if err := ss.MarkConsolidated("acct-1", 42, 99); err != nil {
		t.Fatal(err)
	}
	state := ss.GetState("acct-1", 42)
	if state.LastMsgID != 99 || state.TurnsSinceRun != 0 {
		t.Fatalf("unexpected state after MarkConsolidated: %+v", state)
	}

	plan, err := ParseConsolidationPlan("```json\n" + `
{"block_edits":[{"label":"working_notes","op":"append","content":"done"}],"archival_inserts":[{"content":"prefers coffee","scope":"global","tags":["pref"]}],"person_updates":[{"tg_user_id":7,"public_notes":"likes Go","properties":{"tz":"Asia/Taipei"}}]}` + "\n```")
	if err != nil || len(plan.BlockEdits) != 1 || len(plan.ArchivalInserts) != 1 || len(plan.PersonUpdates) != 1 {
		t.Fatalf("plan parse mismatch: %+v err=%v", plan, err)
	}
}

func TestSourceStoreFoldersOpenGrepAndSemantic(t *testing.T) {
	st := newTestStore(t)
	ss, err := NewSourceStore(st)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ss.CreateFolder("acct-1", "runbooks", "維運手冊")
	if err != nil {
		t.Fatal(err)
	}
	mockEmbed := func(_ context.Context, texts []string) ([][]float32, string, error) {
		out := make([][]float32, len(texts))
		for i, tx := range texts {
			if strings.Contains(strings.ToLower(tx), "deploy") {
				out[i] = []float32{1, 0}
			} else {
				out[i] = []float32{0, 1}
			}
		}
		return out, "mock-bge", nil
	}
	_, err = ss.ImportFile(context.Background(), f.ID, "deploy.md", "Step 1: backup db\nStep 2: deploy binary\nStep 3: check health", "text/markdown", mockEmbed)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := ss.OpenFiles("acct-1", []string{"deploy.md"}, 1, 10)
	if err != nil || !strings.Contains(opened, "2→ Step 2: deploy binary") {
		t.Fatalf("open_files mismatch: %s err=%v", opened, err)
	}
	grepHits, err := ss.GrepFiles("acct-1", "backup", "runbooks", 10)
	if err != nil || len(grepHits) != 1 || grepHits[0].Line != 1 {
		t.Fatalf("grep_files mismatch: %+v err=%v", grepHits, err)
	}
	semHits, err := ss.SemanticSearchFiles(context.Background(), "acct-1", "how to deploy", "", 5, mockEmbed)
	if err != nil || len(semHits) != 1 {
		t.Fatalf("semantic_search_files mismatch: %+v err=%v", semHits, err)
	}
}

func TestContextOverviewAndAgentFileRoundTrip(t *testing.T) {
	ov := ComputeContextOverview("gpt-4o", "global rules", []Block{{ID: "b1", Label: "persona", Value: "hello", Limit: 4000}}, "sum", []string{"msg1", "msg2"}, 500, 12, 3)
	if ov.ContextLimit != 128000 || ov.ArchivalCount != 12 || ov.FolderFilesCount != 3 || ov.TotalEstimatedTokens <= 500 {
		t.Fatalf("unexpected overview: %+v", ov)
	}
	raw, err := MarshalAgentFile(AgentFile{
		Name:      "test-agent",
		Persona:   "自然口語",
		Blocks:    []Block{{Label: "working_notes", Value: "abc", Limit: 500}},
		ToolRules: []ToolRule{{Type: RuleTerminal, ToolName: "browser_handoff"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	af, err := UnmarshalAgentFile(raw)
	if err != nil || af.Name != "test-agent" || len(af.Blocks) != 1 || len(af.ToolRules) != 1 {
		t.Fatalf("round-trip mismatch: %+v err=%v", af, err)
	}
}
