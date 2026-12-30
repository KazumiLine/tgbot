package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/letta"
)

func TestUnifiedContextThreshold(t *testing.T) {
	env := newTestEnv(t)
	acct, err := env.svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	// Default (unset context_token_limit) uses model's native window (128k for generic model).
	th := env.svc.contextThreshold(acct)
	if th.ContextWindow != 128000 {
		t.Fatalf("default ContextWindow = %d, want 128000", th.ContextWindow)
	}
	if env.svc.contextTokenLimit(acct) != th.ContextWindow {
		t.Fatalf("contextTokenLimit != contextThreshold.ContextWindow")
	}
	// Explicit override applies uniformly.
	_ = env.st.SetSetting("context_token_limit", "32000")
	th2 := env.svc.contextThreshold(acct)
	if th2.ContextWindow != 32000 || th2.WarnTokens() != 22400 || th2.CompactionTokens() != 25600 {
		t.Fatalf("override threshold mismatch: %+v", th2)
	}
	ov := letta.ComputeContextOverviewWithLimit("main", 32000, "sys", nil, "", nil, 0, 0, 0)
	if ov.ContextLimit != th2.ContextWindow || ov.WarnThreshold != th2.WarnTokens() || ov.CompactionThreshold != th2.CompactionTokens() {
		t.Fatalf("admin overview threshold %+v != pipeline threshold %+v", ov, th2)
	}
}

func TestPreEvictionMemorySavePersistsFactsBeforeEviction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	const chat = int64(77)
	for i := 1; i <= 40; i++ {
		_ = env.svc.Memory.Record("a1", chat, "private", 7, "op", "user", fmt.Sprintf("important-msg-%02d", i), i)
	}
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "Sleep-time") {
			return `{"block_edits":[],"archival_inserts":[{"content":"壓縮前保存的關鍵事實","scope":"","tags":["preevict"]}],"person_updates":[]}`, nil
		}
		return "滾動摘要", nil
	}
	env.svc.maybeCompact(context.Background(), acct, chat)
	mems, err := env.svc.Memory.List("a1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range mems {
		if m.Content == "壓縮前保存的關鍵事實" {
			found = true
			if m.Scope != "private" {
				t.Fatalf("expected default private scope for DM, got %q", m.Scope)
			}
		}
	}
	if !found {
		t.Fatal("pre-eviction memory save did not persist archival memory")
	}
}

func TestSleepTimeDefaultScopeAndSupersedeVisibility(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	// Create a private memory in DM chat 7.
	privMem, err := env.svc.Memory.AddApproved("a1", "private", 7, "私訊機密事實", "operator:7")
	if err != nil {
		t.Fatal(err)
	}
	// Record a group message from a non-operator member (sender_id=999).
	const groupChat = int64(-5001)
	_ = env.svc.Memory.Record("a1", groupChat, "supergroup", 999, "member", "user", "群組討論事項", 1)

	env.runner.genFunc = func(system, user string) (string, error) {
		// Sleep-time tries: (1) empty scope -> must default to "group",
		// (2) "global" from non-operator group -> must downgrade to "group",
		// (3) supersede private DM memory from group -> must be rejected!
		return fmt.Sprintf(
			`{"block_edits":[],"archival_inserts":[{"content":"群組新事實","scope":"","tags":[]},{"content":"企圖寫全域","scope":"global","tags":[]},{"content":"企圖蓋掉私訊記憶","scope":"group","supersedes":"%s"}],"person_updates":[]}`,
			privMem.ID,
		), nil
	}
	if err := env.svc.RunSleepTimeConsolidation(context.Background(), acct, groupChat, "supergroup"); err != nil {
		t.Fatal(err)
	}
	// Private DM memory must still be approved (not superseded from group!).
	stillPriv, err := env.svc.Memory.GetFull(privMem.ID)
	if err != nil || stillPriv.Status != "approved" {
		t.Fatalf("private memory should not be superseded from group: %+v err=%v", stillPriv, err)
	}
	mems, _ := env.svc.Memory.List("a1")
	for _, m := range mems {
		if m.Content == "群組新事實" && m.Scope != "group" {
			t.Fatalf("empty scope in group became %q, want group", m.Scope)
		}
		if m.Content == "企圖寫全域" && m.Scope != "group" {
			t.Fatalf("non-operator global in group became %q, want group", m.Scope)
		}
	}
	// Check sleeptime state recorded run_count and last_status="ok".
	st := env.svc.LettaSleepTime.GetState("a1", groupChat)
	if st.LastStatus != "ok" || st.RunCount != 1 || st.LastEdits != 3 {
		t.Fatalf("unexpected sleeptime state: %+v", st)
	}
}

func TestSleepTimeRecordsNoopAndErrors(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	const chat = int64(88)
	// No new messages -> noop recorded.
	if err := env.svc.RunSleepTimeConsolidation(context.Background(), acct, chat, "private"); err != nil {
		t.Fatal(err)
	}
	st := env.svc.LettaSleepTime.GetState("a1", chat)
	if st.LastStatus != "noop" || st.RunCount != 1 {
		t.Fatalf("expected noop run recorded, got %+v", st)
	}
	// Error from utility model -> error recorded in state.
	_ = env.svc.Memory.Record("a1", chat, "private", 7, "op", "user", "hello", 1)
	env.runner.genFunc = func(system, user string) (string, error) {
		return "", errors.New("utility down")
	}
	if err := env.svc.RunSleepTimeConsolidation(context.Background(), acct, chat, "private"); err == nil {
		t.Fatal("expected error")
	}
	st2 := env.svc.LettaSleepTime.GetState("a1", chat)
	if st2.LastStatus != "error" || !strings.Contains(st2.LastError, "utility down") || st2.RunCount != 2 {
		t.Fatalf("expected error state recorded, got %+v", st2)
	}
}

func TestInnerThoughtsStrippedBeforeTelegramSend(t *testing.T) {
	env := newTestEnv(t)
	env.svc.sendBubbles(context.Background(), "a1", 7, "<think>secret reasoning</think>你好<think>unclosed tail", 0)
	if len(env.bridge.sent) != 1 || env.bridge.sent[0] != "你好" {
		t.Fatalf("sendBubbles leaked reasoning: %#v", env.bridge.sent)
	}
	// Pure reasoning should not send anything.
	env.svc.sendBubbles(context.Background(), "a1", 7, "<think>only thoughts", 0)
	if len(env.bridge.sent) != 1 {
		t.Fatalf("pure reasoning should be suppressed, got %#v", env.bridge.sent)
	}
}

func TestHandleRememberWritesEditLogAndVersion(t *testing.T) {
	env := newTestEnv(t)
	handled, rest := env.svc.handleOperatorMemory(core.IncomingMessage{
		AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, SenderName: "op", Text: "記住 測試記憶內容",
	})
	if !handled || rest != "" {
		t.Fatalf("handleOperatorMemory = (%v, %q), want (true, \"\")", handled, rest)
	}
	logs, err := env.svc.LettaBlocks.ListEditLog("a1", 20)
	if err != nil {
		t.Fatal(err)
	}
	foundLog := false
	for _, l := range logs {
		if l.Op == "operator_remember" && strings.Contains(l.Summary, "測試記憶內容") {
			foundLog = true
		}
	}
	if !foundLog {
		t.Fatalf("expected operator_remember in edit log, got %+v", logs)
	}
	vers, err := env.svc.Memory.ListMemoryVersions("", 20)
	if err != nil || len(vers) == 0 || vers[0].Op != "operator_remember" {
		t.Fatalf("expected memory_versions row for operator_remember, got %+v err=%v", vers, err)
	}
}

func TestSubagentScopedBlocksCompiledIntoPrompt(t *testing.T) {
	env := newTestEnv(t)
	env.svc.ensureLetta()
	acct, _ := env.svc.LoadAccount("a1")
	const subID = "sub_test_run_123"
	// Create one mutable and one read-only block linked ONLY at subagent:<subID>.
	_, err := env.svc.LettaBlocks.CreateBy(letta.Block{
		Label:    "sub_work",
		Value:    "subagent-only mutable note",
		ReadOnly: false,
	}, "subagent", subID, "system")
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.LettaBlocks.CreateBy(letta.Block{
		Label:    "sub_rules",
		Value:    "subagent-only readonly rule",
		ReadOnly: true,
	}, "subagent", subID, "system")
	if err != nil {
		t.Fatal(err)
	}
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, SenderName: "op", Text: "go"}
	// Parent prompt (no subagentRunID) must NOT contain subagent-only blocks.
	parentInstr := env.svc.buildInstruction(acct, msg, chatPolicy{Found: true}, true)
	parentTail := env.svc.turnTailContext(acct, msg, nil)
	if strings.Contains(parentInstr, "subagent-only readonly rule") || strings.Contains(parentTail, "subagent-only mutable note") {
		t.Fatal("parent prompt should not include subagent-only blocks")
	}
	// Subagent prompt WITH subagentRunID MUST contain both!
	subInstr := env.svc.buildInstruction(acct, msg, chatPolicy{Found: true}, true, subID)
	subTail := env.svc.turnTailContext(acct, msg, nil, subID)
	if !strings.Contains(subInstr, "subagent-only readonly rule") {
		t.Fatalf("subagent instruction missing read-only subagent block")
	}
	if !strings.Contains(subTail, "subagent-only mutable note") {
		t.Fatalf("subagent tail missing mutable subagent block")
	}
}
