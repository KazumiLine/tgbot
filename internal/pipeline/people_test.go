package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

func ptr(s string) *string { return &s }

func TestPersonContextPrivateNotesIsolation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mem := memory.New(st)
	svc := &Service{Store: st, Memory: mem}
	acct := &Account{ID: "a1", Name: "Bot", OperatorUserID: 999}

	const secret = "PRIVATE-NOTE-DO-NOT-LEAK"
	const replySecret = "REPLY-PRIVATE-SECRET"
	for _, p := range []struct {
		id   int64
		name string
		priv string
	}{{42, "Alice", secret}, {43, "Bob", replySecret}, {999, "Owner", "OWNER-PRIVATE"}} {
		if _, err := mem.UpsertPerson("a1", p.id, memory.PersonPatch{DisplayName: ptr(p.name), Role: ptr("代理"),
			TrustLevel: ptr("trusted"), PublicNotes: ptr("public-" + p.name), PrivateNotes: ptr(p.priv)}, "operator:999"); err != nil {
			t.Fatal(err)
		}
	}
	// Bob's message #50 in the group, Alice replies to it.
	_ = mem.RecordWithMeta("a1", -100, "supergroup", 43, "Bob", "user", "hi", 50, 0, "", "", "")

	render := func(msg core.IncomingMessage) string {
		var sb strings.Builder
		for _, m := range svc.buildHistoryCtx(context.Background(), acct, msg) {
			sb.WriteString(m.Content)
			for _, part := range m.UserInputMultiContent {
				sb.WriteString(part.Text)
			}
			sb.WriteString("\n")
		}
		return sb.String()
	}

	cases := []struct {
		name        string
		msg         core.IncomingMessage
		wantPrivate bool
	}{
		{"operator private", core.IncomingMessage{AccountID: "a1", ChatID: 999, ChatType: "private", SenderID: 999, SenderName: "Owner", IsOperator: true}, true},
		{"operator group", core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup", SenderID: 999, SenderName: "Owner", IsOperator: true}, false},
		{"operator plain group", core.IncomingMessage{AccountID: "a1", ChatID: -101, ChatType: "group", SenderID: 999, SenderName: "Owner", IsOperator: true}, false},
		{"operator channel", core.IncomingMessage{AccountID: "a1", ChatID: -102, ChatType: "channel", SenderID: 999, SenderName: "Owner", IsOperator: true}, false},
		{"member private", core.IncomingMessage{AccountID: "a1", ChatID: 42, ChatType: "private", SenderID: 42, SenderName: "Alice"}, false},
		{"member group reply", core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup", SenderID: 42, SenderName: "Alice", MsgID: 51, ReplyToID: 50}, false},
		{"operator group reply", core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup", SenderID: 999, SenderName: "Owner", MsgID: 52, ReplyToID: 50}, false},
		// routine runs are modelled as private + full access but are not the operator
		{"routine", core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "private", SenderName: "scheduler"}, false},
	}
	for _, c := range cases {
		out := render(c.msg)
		if c.msg.SenderID > 0 && !strings.Contains(out, "[發話者身分記憶]") {
			t.Errorf("%s: missing person block in %q", c.name, out)
		}
		leaked := strings.Contains(out, secret) || strings.Contains(out, replySecret) || strings.Contains(out, "OWNER-PRIVATE")
		if c.wantPrivate && !strings.Contains(out, "OWNER-PRIVATE") {
			t.Errorf("%s: operator private chat should include private notes: %q", c.name, out)
		}
		if !c.wantPrivate && leaked {
			t.Errorf("%s: private_notes leaked: %q", c.name, out)
		}
		if c.msg.SenderID > 0 && !strings.Contains(out, "身分=代理") {
			t.Errorf("%s: role missing: %q", c.name, out)
		}
	}

	// replied-to person is included
	out := render(core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup", SenderID: 42, SenderName: "Alice", MsgID: 51, ReplyToID: 50})
	if !strings.Contains(out, "被回覆的訊息發話者: tg_user_id=43") || !strings.Contains(out, "public-Bob") {
		t.Fatalf("replied-to person missing: %q", out)
	}
	// operator private reply to Bob includes Bob's private notes
	_ = mem.RecordWithMeta("a1", 999, "private", 43, "Bob", "user", "hello", 60, 0, "", "", "")
	out = render(core.IncomingMessage{AccountID: "a1", ChatID: 999, ChatType: "private", SenderID: 999, SenderName: "Owner", IsOperator: true, MsgID: 61, ReplyToID: 60})
	if !strings.Contains(out, replySecret) {
		t.Fatalf("operator private reply should show replied person private notes: %q", out)
	}
}

func TestOnMessageTouchesPersonSeen(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := store.Now()
	_, _ = st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,enabled,created_at,updated_at)
		VALUES('a1','Bot','p',999,'p1',1,?,?)`, now, now)
	_, _ = st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,created_at) VALUES('c1','a1',-100,'supergroup',1,?)`, now)
	mem := memory.New(st)
	svc := &Service{Store: st, Memory: mem}
	_, _ = mem.UpsertPerson("a1", 42, memory.PersonPatch{Role: ptr("工程師")}, "operator:999")
	svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup", SenderID: 42, SenderName: "Alice", SenderUsername: "alice", Text: "x", MsgID: 1})
	p, err := mem.GetPerson("a1", 42)
	if err != nil || p.Role != "工程師" || p.DisplayName != "Alice" || p.Username != "alice" || p.LastSeenAt == "" {
		t.Fatalf("touch=%+v err=%v", p, err)
	}
	// unaccepted chat is ignored entirely
	svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -555, ChatType: "supergroup", SenderID: 77, SenderName: "Eve", Text: "x", MsgID: 2})
	if _, err := mem.GetPerson("a1", 77); err == nil {
		t.Fatal("sender from unaccepted chat was recorded")
	}
}
