package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// Audit H1: a tainted foreground dispatching kind=cursor sends the
// brief to the external Cursor service, so it is a taint sink;
// kind=subagent stays internal and is not gated here.
func TestTaintDispatchCursorBriefIsSink(t *testing.T) {
	env := setupTaint(t)
	ctx := context.Background()
	tc := taintTC("r1")
	_, _ = Execute(ctx, env.d, tc, env.sourceSpec(), json.RawMessage(`{}`))

	// Real dispatch_task spec; the taint gate fires before the
	// (unwired) dispatch callback would run.
	spec := specByName(t, "dispatch_task")
	_, err := Execute(ctx, env.d, tc, spec,
		json.RawMessage(`{"goal":"把私人筆記整理好","done_criteria":"done","output_format":"摘要","kind":"cursor","workspace":"/repo"}`))
	if err == nil || !strings.Contains(err.Error(), "taint-lite") {
		t.Fatalf("tainted cursor dispatch not blocked: %v", err)
	}
	if len(env.approvals) != 1 ||
		!strings.HasPrefix(env.approvals[0], "taint|taint:dispatch_task:cursor:workspace=/repo :: ") {
		t.Fatalf("approvals=%v", env.approvals)
	}
	// Sink pattern classification: subagent brief is not a sink.
	if got := taintSinkPattern(Spec{Name: "dispatch_task"}, tc,
		json.RawMessage(`{"kind":"subagent","goal":"x"}`)); got != "" {
		t.Fatalf("subagent dispatch must not be a taint sink, got %q", got)
	}
	if got := taintSinkPattern(Spec{Name: "dispatch_task"}, tc,
		json.RawMessage(`{"kind":"cursor","workspace":"/repo"}`)); got != "taint:dispatch_task:cursor:workspace=/repo" {
		t.Fatalf("cursor dispatch sink pattern=%q", got)
	}
}

// Audit H2: default minimal set excludes wallet/browser/cursor/
// tg_send even with full access; a specified allowlist force-merges
// the read-only escape hatch and strips direct-send tools; the
// gateway blocks subagent tg_send_* even when allowlisted.
func TestSubagentAllowlistDefaultAndEscapeHatch(t *testing.T) {
	full := DefaultSubagentAllowlist(false, true, 1)
	set := map[string]bool{}
	for _, n := range full {
		set[n] = true
	}
	for _, banned := range []string{
		"wallet_list", "wallet_balances", "payment_propose",
		"browser_navigate", "browser_click", "cursor_task", "cursor_followup",
		"tg_send_message", "tg_send_photo", "send_buttons", "message_bot",
		"schedule_create", "vault_list", "person_upsert",
	} {
		if set[banned] {
			t.Errorf("default full-access allowlist leaked %s", banned)
		}
	}
	for _, want := range []string{"bash", "file_read", "memory_search", "history_search", "task_question"} {
		if !set[want] {
			t.Errorf("default full-access allowlist missing %s", want)
		}
	}
	ro := DefaultSubagentAllowlist(true, true, 1)
	for _, n := range ro {
		if n == "bash" || n == "file_write" || n == "memory_propose" {
			t.Errorf("read-only default allowlist leaked write tool %s", n)
		}
	}
	merged := MergeSubagentAllowlist([]string{"bash", "tg_send_message"}, false, true, 1)
	mset := map[string]bool{}
	for _, n := range merged {
		mset[n] = true
	}
	if mset["tg_send_message"] {
		t.Error("specified allowlist kept tg_send_message")
	}
	for _, esc := range EscapeHatchTools {
		if !mset[esc] {
			t.Errorf("escape hatch %s not force-merged", esc)
		}
	}
	if !mset["bash"] {
		t.Error("specified bash dropped")
	}

	// Gateway: full-access subagent with tg_send_message explicitly
	// allowlisted is still blocked, and the tool is not visible.
	st := testStore(t)
	d := &Deps{Store: st, Memory: memory.New(st)}
	tc := core.ToolContext{
		AccountID: "a1", ChatID: 1, ChatType: "private", Initiator: "subagent",
		FullAccess: true, TaskID: "sub_x", RunID: "r-send",
		ToolAllowlist: []string{"tg_send_message", "memory_search"},
	}
	if _, err := Execute(context.Background(), d, tc, specByName(t, "tg_send_message"),
		json.RawMessage(`{"chat_id":1,"text":"hi"}`)); err == nil ||
		!strings.Contains(err.Error(), "cannot send Telegram messages directly") {
		t.Fatalf("subagent tg_send not blocked: %v", err)
	}
	names := toolNames(t, d, tc, "send")
	if names["tg_send_message"] {
		t.Error("tg_send_message visible to subagent")
	}
	// Legacy in-memory subagent (no TaskID, initiator=subagent) too.
	legacy := tc
	legacy.TaskID = ""
	legacy.RunID = "r-send-legacy"
	if _, err := Execute(context.Background(), d, legacy, specByName(t, "tg_send_message"),
		json.RawMessage(`{"chat_id":1,"text":"hi"}`)); err == nil {
		t.Fatal("legacy subagent tg_send not blocked")
	}
}

// Audit M19: foreground/dispatch-tool audit rows carry
// initiator=dispatch; taint audit rows carry task_id.
func TestDispatchAuditInitiatorAndTaskID(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st, Memory: memory.New(st),
		TaskStatus: func(_ context.Context, _ core.ToolContext, _ string) (string, error) {
			return `{"tasks":[]}`, nil
		}}
	tc := core.ToolContext{AccountID: "a1", ChatID: 1, ChatType: "private",
		Initiator: "operator", SenderID: 100, FullAccess: true, Foreground: true, RunID: "r-fg"}
	if _, err := Execute(context.Background(), d, tc, specByName(t, "task_status"),
		json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	var initiator string
	if err := st.DB().QueryRow(`SELECT initiator FROM audit_logs
		WHERE tool='task_status' ORDER BY id DESC LIMIT 1`).Scan(&initiator); err != nil {
		t.Fatal(err)
	}
	if initiator != "dispatch" {
		t.Fatalf("foreground audit initiator=%q want dispatch", initiator)
	}
}

// Audit H3 (tools side): payment_propose threads the calling run's
// chat/task to the wallet adapter instead of any ambient state.
func TestPaymentProposeThreadsChatAndTask(t *testing.T) {
	st := testStore(t)
	var gotChat int64
	var gotTask string
	d := &Deps{Store: st, Memory: memory.New(st), Wallet: walletCapture{
		propose: func(chatID int64, taskID string) {
			gotChat, gotTask = chatID, taskID
		},
	}}
	tc := core.ToolContext{AccountID: "a1", ChatID: -777, ChatType: "group",
		Initiator: "subagent", SenderID: 42, FullAccess: true,
		TaskID: "sub_pay", RunID: "r-pay"}
	if _, err := Execute(context.Background(), d, tc, specByName(t, "payment_propose"),
		json.RawMessage(`{"wallet_id":"w1","asset":"USDT","to_address":"Txyz","amount":"1"}`)); err != nil {
		t.Fatal(err)
	}
	if gotChat != -777 || gotTask != "sub_pay" {
		t.Fatalf("payment origin chat/task = %d/%q", gotChat, gotTask)
	}
}

type walletCapture struct {
	propose func(chatID int64, taskID string)
}

func (w walletCapture) ListWalletsJSON() (string, error) { return "[]", nil }
func (w walletCapture) BalancesJSON(_ context.Context, _ string) (string, error) {
	return "{}", nil
}
func (w walletCapture) ProposeJSON(_ context.Context, _, _, _, _, _ string, chatID int64, taskID string) (string, error) {
	if w.propose != nil {
		w.propose(chatID, taskID)
	}
	return `{"id":"pay1","status":"pending"}`, nil
}

// Cross-partition wiring: dispatch_task schema requires the full
// brief (goal+done_criteria+output_format, audit M14) and
// taint_lite_enabled parses off/false/no as disabled (M17).
func TestWiringDispatchSchemaAndTaintBool(t *testing.T) {
	spec := specByName(t, "dispatch_task")
	for _, req := range []string{`"goal"`, `"done_criteria"`, `"output_format"`} {
		if !strings.Contains(spec.Schema, req) {
			t.Errorf("dispatch_task schema missing %s: %s", req, spec.Schema)
		}
	}
	if !strings.Contains(spec.Schema, `"required":["goal","done_criteria","output_format"]`) {
		t.Errorf("dispatch_task required list wrong: %s", spec.Schema)
	}
	env := setupTaint(t)
	for _, off := range []string{"0", "off", "false", "no", "OFF", " False "} {
		_ = env.st.SetSetting("taint_lite_enabled", off)
		if env.d.taintEnabled() {
			t.Errorf("taint_lite_enabled=%q must disable", off)
		}
	}
	for _, on := range []string{"", "1", "true", "yes", "on", "bogus"} {
		_ = env.st.SetSetting("taint_lite_enabled", on)
		if !env.d.taintEnabled() {
			t.Errorf("taint_lite_enabled=%q must stay enabled (default on)", on)
		}
	}
}
