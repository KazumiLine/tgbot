package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

// Phase 3 taint-lite: private read -> external send needs approval;
// scoped grant / one-time token pass; same-chat and untainted pass;
// taint persists per chat across runs; revoke re-blocks.

type taintEnv struct {
	d         *Deps
	st        *store.Store
	approvals []string // payloads requested
	parked    []string // approval ids parked
	sent      []string // sink executions
	grants    map[string]bool
	once      map[string]bool
}

func setupTaint(t *testing.T) *taintEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "taint.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	env := &taintEnv{st: st, grants: map[string]bool{}, once: map[string]bool{}}
	env.d = &Deps{
		Store: st,
		RequestApproval: func(_ context.Context, tc core.ToolContext, kind, payload string) (string, error) {
			env.approvals = append(env.approvals, kind+"|"+payload)
			id := "appr" + string(rune('0'+len(env.approvals)))
			_, err := st.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
				VALUES(?,?,?,'pending','2027-01-01T00:00:00Z')`, id, kind, payload)
			return id, err
		},
		TaintGrant: func(_ string, _ int64, pattern string) bool {
			return env.grants[pattern]
		},
		TaintOnceConsume: func(_ string, _ int64, _ string, pattern string) bool {
			if env.once[pattern] {
				delete(env.once, pattern)
				return true
			}
			return false
		},
		ParkTaskForApproval: func(_ core.ToolContext, approvalID, _ string) error {
			env.parked = append(env.parked, approvalID)
			return nil
		},
	}
	return env
}

func (e *taintEnv) sourceSpec() Spec {
	return Spec{Name: "wallet_balances", Category: CatWallet, ReadOnly: true,
		Run: func(_ context.Context, _ *Deps, _ core.ToolContext, _ json.RawMessage) (string, error) {
			return "balance 123", nil
		}}
}

func (e *taintEnv) sinkSpec() Spec {
	return Spec{Name: "tg_send_message", Category: CatTelegram,
		Schema: objSchema(`"chat_id":`+intProp("chat")+`,"text":`+strProp("text"), "chat_id", "text"),
		Run: func(_ context.Context, _ *Deps, _ core.ToolContext, args json.RawMessage) (string, error) {
			e.sent = append(e.sent, string(args))
			return "sent", nil
		}}
}

func taintTC(runID string) core.ToolContext {
	return core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		Initiator: "operator", SenderID: 100, FullAccess: true, RunID: runID}
}

func TestTaintBlocksExternalSendAfterPrivateRead(t *testing.T) {
	env := setupTaint(t)
	ctx := context.Background()
	tc := taintTC("r1")

	// Untainted external send passes.
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"hi"}`)); err != nil {
		t.Fatalf("untainted send blocked: %v", err)
	}
	// Private read taints the chat.
	if _, err := Execute(ctx, env.d, tc, env.sourceSpec(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	// Same-chat send still passes.
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":100,"text":"hi"}`)); err != nil {
		t.Fatalf("same-chat send blocked: %v", err)
	}
	// Other-chat send blocked + approval requested with pattern.
	_, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"secret"}`))
	if err == nil || !strings.Contains(err.Error(), "taint-lite") {
		t.Fatalf("external send not blocked: %v", err)
	}
	if len(env.approvals) != 1 ||
		!strings.HasPrefix(env.approvals[0], "taint|taint:tg_send_message:chat=200 :: ") {
		t.Fatalf("approvals=%v", env.approvals)
	}
	if len(env.sent) != 2 {
		t.Fatalf("blocked send executed: %v", env.sent)
	}
	// Taint persists into a later run of the same chat.
	tc2 := taintTC("r2")
	if _, err := Execute(ctx, env.d, tc2, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"again"}`)); err == nil {
		t.Fatal("persisted taint did not block later run")
	}
	// A different chat is not tainted.
	tc3 := taintTC("r3")
	tc3.ChatID = 300
	if _, err := Execute(ctx, env.d, tc3, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"from elsewhere"}`)); err != nil {
		t.Fatalf("untainted chat blocked: %v", err)
	}
}

func TestTaintGrantAndOnceAndRevoke(t *testing.T) {
	env := setupTaint(t)
	ctx := context.Background()
	tc := taintTC("r1")
	_, _ = Execute(ctx, env.d, tc, env.sourceSpec(), json.RawMessage(`{}`))
	pattern := "taint:tg_send_message:chat=200"

	// Scoped grant for exactly this recipient passes; another
	// recipient stays blocked.
	env.grants[pattern] = true
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"ok"}`)); err != nil {
		t.Fatalf("grant-covered send blocked: %v", err)
	}
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":201,"text":"no"}`)); err == nil {
		t.Fatal("grant leaked to another recipient")
	}
	// Revoke: blocked again.
	delete(env.grants, pattern)
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"no"}`)); err == nil {
		t.Fatal("revoked grant still passes")
	}
	// One-time token passes exactly once.
	env.once[pattern] = true
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"once"}`)); err != nil {
		t.Fatalf("once-token send blocked: %v", err)
	}
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"twice"}`)); err == nil {
		t.Fatal("once token reused")
	}
}

func TestTaintParksBackgroundTask(t *testing.T) {
	env := setupTaint(t)
	ctx := context.Background()
	tc := taintTC("r1")
	tc.TaskID = "sub_1"
	tc.Initiator = "subagent"
	_, _ = Execute(ctx, env.d, tc, env.sourceSpec(), json.RawMessage(`{}`))
	// Audit H2: a subagent's direct Telegram send is blocked
	// outright, before the taint gate — no park, no approval.
	_, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"x"}`))
	if err == nil || !strings.Contains(err.Error(), "cannot send Telegram messages directly") {
		t.Fatalf("expected direct-send block, got %v", err)
	}
	if len(env.parked) != 0 {
		t.Fatalf("direct-send block parked: %v", env.parked)
	}
	// A sink a subagent can still reach (cursor brief leaves the
	// machine, audit H1) parks the task for approval instead.
	cursorSpec := Spec{Name: "dispatch_task", Category: CatChat,
		Run: func(_ context.Context, _ *Deps, _ core.ToolContext, args json.RawMessage) (string, error) {
			env.sent = append(env.sent, string(args))
			return "dispatched", nil
		}}
	_, err = Execute(ctx, env.d, tc, cursorSpec,
		json.RawMessage(`{"kind":"cursor","goal":"改程式","workspace":"/tmp/ws"}`))
	if err == nil || !strings.Contains(err.Error(), "停等核准") {
		t.Fatalf("expected park message, got %v", err)
	}
	if len(env.parked) != 1 {
		t.Fatalf("parked=%v", env.parked)
	}
}

func TestTaintDisabledSetting(t *testing.T) {
	env := setupTaint(t)
	_ = env.st.SetSetting("taint_lite_enabled", "0")
	ctx := context.Background()
	tc := taintTC("r1")
	_, _ = Execute(ctx, env.d, tc, env.sourceSpec(), json.RawMessage(`{}`))
	if _, err := Execute(ctx, env.d, tc, env.sinkSpec(),
		json.RawMessage(`{"chat_id":200,"text":"x"}`)); err != nil {
		t.Fatalf("disabled taint still blocks: %v", err)
	}
}

func TestTaintSinkPatterns(t *testing.T) {
	tc := taintTC("r1")
	cases := []struct {
		name string
		args string
		want string
	}{
		{"tg_send_photo", `{"chat_id":200}`, "taint:tg_send_photo:chat=200"},
		{"tg_send_photo", `{"chat_id":100}`, ""},
		{"message_bot", `{"to_account_id":"b2"}`, "taint:message_bot:account=b2"},
		{"message_bot", `{"to_account_id":"a1"}`, ""},
		{"cursor_task", `{"workspace":"/repo"}`, "taint:cursor_task:workspace=/repo"},
		{"bash", `{"command":"curl x"}`, ""},
		{"web_fetch", `{"url":"https://x"}`, ""},
	}
	for _, c := range cases {
		got := taintSinkPattern(Spec{Name: c.name}, tc, json.RawMessage(c.args))
		if got != c.want {
			t.Errorf("%s %s: got %q want %q", c.name, c.args, got, c.want)
		}
	}
	// people private only taints in operator private chat.
	priv := taintTC("r1")
	if got := taintSourceLabel(Spec{Name: "person_get"}, priv); got != "people_private" {
		t.Errorf("person_get private: %q", got)
	}
	group := priv
	group.ChatType = "group"
	if got := taintSourceLabel(Spec{Name: "person_get"}, group); got != "" {
		t.Errorf("person_get group must not taint (redacted): %q", got)
	}
}
