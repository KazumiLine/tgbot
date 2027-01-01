package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/memory"
)

// Foreground restricted toolset: allowlist hides and rejects
// bash/browser/wallet, including through call_tool.
func TestAllowlistHidesAndRejects(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st, Memory: memory.New(st)}
	tc := core.ToolContext{
		AccountID: "a1", ChatID: 1, ChatType: "private", Initiator: "foreground",
		FullAccess: true, Foreground: true, ToolAllowlist: dispatch.ForegroundTools,
	}
	names := toolNames(t, d, tc, "派工查東西")
	for _, banned := range []string{"bash", "browser", "wallet", "cursor_task", "call_tool"} {
		if names[banned] {
			t.Errorf("foreground toolset must not expose %s", banned)
		}
	}
	for _, want := range []string{"dispatch_task", "task_status", "task_cancel", "task_steer", "memory_search", "history_search"} {
		if !names[want] {
			t.Errorf("foreground toolset missing %s", want)
		}
	}
	// Direct Execute of a non-allowlisted tool is rejected even though
	// the caller holds the spec.
	if _, err := Execute(context.Background(), d, tc, specByName(t, "bash"),
		json.RawMessage(`{"command":"echo hi"}`)); err == nil {
		t.Fatal("allowlist must reject bash execution")
	}
	// call_tool cannot bypass the allowlist.
	callTC := tc
	callTC.ToolAllowlist = append(append([]string{}, dispatch.ForegroundTools...), "call_tool")
	out, err := Execute(context.Background(), d, callTC, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"bash","arguments":{"command":"echo hi"}}`))
	if err == nil && !strings.Contains(out, "allowlist") && !strings.Contains(out, "not allowed") && !strings.Contains(out, "error") {
		t.Fatalf("call_tool bypassed allowlist: out=%q err=%v", out, err)
	}
}

// Audit rows carry initiator=subagent and task_id; memory write-back from
// a subagent is a pending proposal that cannot supersede approved values.
func TestSubagentAuditAndMemoryProposal(t *testing.T) {
	st := testStore(t)
	mem := memory.New(st)
	d := &Deps{Store: st, Memory: mem}
	approved, err := mem.AddApproved("a1", "group", 1, "operator 核准的事實", "operator:7")
	if err != nil {
		t.Fatal(err)
	}
	tc := core.ToolContext{
		AccountID: "a1", ChatID: 1, ChatType: "group", Initiator: "subagent",
		SenderID: 7, TaskID: "sub_test123", ToolAllowlist: []string{"memory_propose", "archival_memory_insert"},
	}
	out, err := Execute(context.Background(), d, tc, specByName(t, "memory_propose"),
		json.RawMessage(`{"content":"subagent 想改的事實","replaces_id":"`+approved.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "pending") {
		t.Fatalf("subagent memory write must be pending proposal: %q", out)
	}
	// Approved value untouched, not superseded.
	var status string
	var supersededBy string
	if err := st.DB().QueryRow(`SELECT status, COALESCE(superseded_by,'') FROM memories WHERE id=?`,
		approved.ID).Scan(&status, &supersededBy); err != nil {
		t.Fatal(err)
	}
	if status != "approved" || supersededBy != "" {
		t.Fatalf("subagent superseded operator-approved memory: status=%s superseded_by=%s", status, supersededBy)
	}
	var pending int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM memories WHERE status='pending' AND source LIKE 'subagent:sub_test123:%'`).Scan(&pending)
	if pending != 1 {
		t.Fatalf("expected 1 pending subagent proposal, got %d", pending)
	}
	// Audit: initiator preserved as subagent, task_id recorded.
	var initiator, taskID string
	if err := st.DB().QueryRow(`SELECT initiator, COALESCE(task_id,'') FROM audit_logs
		WHERE tool='memory_propose' ORDER BY id DESC LIMIT 1`).Scan(&initiator, &taskID); err != nil {
		t.Fatal(err)
	}
	if initiator != "subagent" || taskID != "sub_test123" {
		t.Fatalf("audit initiator/task_id = %q/%q", initiator, taskID)
	}
}

// A resumed task serves a completed write-tool step from its checkpoint
// instead of re-executing the side effect.
func TestToolCheckpointServedOnResume(t *testing.T) {
	st := testStore(t)
	mem := memory.New(st)
	recorded := map[string]string{}
	d := &Deps{Store: st, Memory: mem,
		TaskCheckpointLookup: func(taskID, stepName string) (string, bool) {
			out, ok := recorded[taskID+"|"+stepName]
			return out, ok
		},
		TaskCheckpointRecord: func(taskID, stepName, output string) {
			recorded[taskID+"|"+stepName] = output
		},
	}
	tc := core.ToolContext{
		AccountID: "a1", ChatID: 1, ChatType: "private", Initiator: "subagent",
		TaskID: "sub_ckpt", ToolAllowlist: []string{"memory_propose"},
	}
	args := json.RawMessage(`{"content":"checkpoint 測試事實"}`)
	if _, err := Execute(context.Background(), d, tc, specByName(t, "memory_propose"), args); err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 {
		t.Fatalf("write step must be checkpointed, recorded=%v", recorded)
	}
	// Resumed attempt, same call: served from checkpoint, no second write.
	resumed := tc
	resumed.TaskResumed = true
	d2 := &Deps{Store: st, Memory: mem,
		TaskCheckpointLookup: d.TaskCheckpointLookup,
		TaskCheckpointRecord: d.TaskCheckpointRecord,
	}
	out, err := Execute(context.Background(), d2, resumed, specByName(t, "memory_propose"), args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "checkpoint") {
		t.Fatalf("resumed call must be served from checkpoint: %q", out)
	}
	var n int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM memories WHERE content='checkpoint 測試事實'`).Scan(&n)
	if n != 1 {
		t.Fatalf("checkpointed step re-executed: %d rows", n)
	}
}

// dispatch_task validation + cursor_task background dispatch returns
// immediately when the callback is wired, and falls back to the
// synchronous path when it is not (feature flag off).
func TestDispatchAndCursorBackgroundTools(t *testing.T) {
	st := testStore(t)
	var gotBrief dispatch.Brief
	var gotCursor CursorTaskRequest
	d := &Deps{Store: st, Memory: memory.New(st),
		DispatchTask: func(ctx context.Context, tc core.ToolContext, brief dispatch.Brief, kind string) (string, error) {
			gotBrief = brief
			return `{"task_id":"sub_abc","status":"running"}`, nil
		},
		DispatchCursor: func(ctx context.Context, tc core.ToolContext, req CursorTaskRequest) (string, error) {
			gotCursor = req
			return `{"task_id":"cur_abc","status":"running"}`, nil
		},
	}
	tc := core.ToolContext{AccountID: "a1", ChatID: 1, ChatType: "private",
		Initiator: "operator", FullAccess: true}
	out, err := Execute(context.Background(), d, tc, specByName(t, "dispatch_task"),
		json.RawMessage(`{"goal":"查競品","done_criteria":"三家比較表","output_format":"比較表"}`))
	if err != nil || !strings.Contains(out, "sub_abc") || gotBrief.Goal != "查競品" {
		t.Fatalf("dispatch_task: out=%q err=%v brief=%+v", out, err, gotBrief)
	}
	if _, err := Execute(context.Background(), d, tc, specByName(t, "dispatch_task"),
		json.RawMessage(`{"done_criteria":"x"}`)); err == nil {
		t.Fatal("dispatch_task without goal must be refused")
	}
	out, err = Execute(context.Background(), d, tc, specByName(t, "cursor_task"),
		json.RawMessage(`{"workspace":"/tmp/proj","prompt":"修 bug"}`))
	if err != nil || !strings.Contains(out, "cur_abc") || gotCursor.Workspace != "/tmp/proj" {
		t.Fatalf("cursor_task background: out=%q err=%v req=%+v", out, err, gotCursor)
	}
	// Background executor context runs synchronously (no re-dispatch).
	bgTC := tc
	bgTC.BackgroundCursor = true
	bgTC.Initiator = "subagent"
	called := false
	d.DispatchCursor = func(ctx context.Context, tc core.ToolContext, req CursorTaskRequest) (string, error) {
		called = true
		return "", nil
	}
	// No cursor key/workspace: sync path errors, but must not dispatch.
	_, _ = Execute(context.Background(), d, bgTC, specByName(t, "cursor_task"),
		json.RawMessage(`{"workspace":"/nonexistent-xyz","prompt":"修 bug"}`))
	if called {
		t.Fatal("background cursor executor must not re-dispatch")
	}
}
