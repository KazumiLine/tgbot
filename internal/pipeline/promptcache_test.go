package pipeline

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// serializePrompt renders instruction + history exactly as sent, so two
// turns can be compared byte for byte.
func serializePrompt(instruction string, hist []*agent.Message) string {
	var sb strings.Builder
	sb.WriteString("<system>" + instruction + "\n")
	for _, m := range hist {
		sb.WriteString("<" + string(m.Role) + ">" + m.Content)
		for _, part := range m.UserInputMultiContent {
			sb.WriteString(part.Text)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestGroupPrefixStableAcrossRotatingSpeakers(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	const chat = int64(-300)
	for _, p := range []struct {
		id         int64
		name, role string
	}{{42, "Alice", "主管"}, {43, "Bob", "前端工程師"}, {7, "op", "系統管理員"}} {
		if _, err := mem.UpsertPerson("a1", p.id, memory.PersonPatch{DisplayName: ptr(p.name), Role: ptr(p.role),
			PrivateNotes: ptr("SECRET-" + p.name)}, "operator:7"); err != nil {
			t.Fatal(err)
		}
	}
	now := "2026-12-21T00:00:00Z"
	if _, err := env.st.DB().Exec(`INSERT INTO memories(account_id,scope,chat_id,content,status,created_at) VALUES
		('a1','global',0,'全域記憶','approved',?),('a1','group',?,'群組記憶','approved',?)`, now, chat, now); err != nil {
		t.Fatal(err)
	}
	acct, _ := env.svc.LoadAccount("a1")
	pol := chatPolicy{Found: true, Accepted: true}
	render := func(msg core.IncomingMessage, batch []core.IncomingMessage) string {
		return serializePrompt(env.svc.buildInstruction(acct, msg, pol, true),
			env.svc.buildHistoryBatch(context.Background(), acct, msg, batch))
	}
	g := func(id int64, name, text string, mid int) core.IncomingMessage {
		return core.IncomingMessage{AccountID: "a1", ChatID: chat, ChatType: "supergroup",
			SenderID: id, SenderName: name, Text: text, MsgID: mid}
	}

	_ = mem.RecordWithMeta("a1", chat, "supergroup", 42, "Alice", "user", "大家好", 1, 0, "", "", "")
	_ = mem.Record("a1", chat, "supergroup", 0, "BotOne", "assistant", "嗨", 2)

	// Turn N: Alice speaks and @mentions the bot.
	t1 := g(42, "Alice", "@bot 在嗎", 3)
	t1.Mentioned = true
	_ = mem.RecordWithMeta("a1", chat, "supergroup", 42, "Alice", "user", t1.Text, 3, 0, "", "", "")
	pN := render(t1, []core.IncomingMessage{t1})
	if !strings.Contains(pN, "[發話者身分記憶]") || !strings.Contains(pN, "tg_user_id=42 ") {
		t.Fatalf("turn N missing Alice identity card: %q", pN)
	}
	if !strings.Contains(pN, "[Mentioned you]") {
		t.Fatalf("turn N missing mention marker: %q", pN)
	}
	if strings.Contains(pN, "SECRET-") {
		t.Fatalf("private_notes leaked in group: %q", pN)
	}
	if strings.Index(pN, "[發話者身分記憶]") < strings.Index(pN, "[Alice] @bot 在嗎") {
		t.Fatalf("identity card is before the current turn message: %q", pN)
	}
	if !strings.Contains(pN, "全域記憶") || !strings.Contains(pN, "群組記憶") {
		t.Fatalf("approved memories missing: %q", pN)
	}
	_ = mem.Record("a1", chat, "supergroup", 0, "BotOne", "assistant", "在喔", 4)

	// Turn N+1: Bob speaks.
	t2 := g(43, "Bob", "我也在", 5)
	_ = mem.RecordWithMeta("a1", chat, "supergroup", 43, "Bob", "user", t2.Text, 5, 0, "", "", "")
	pN1 := render(t2, []core.IncomingMessage{t2})
	if !strings.Contains(pN1, "tg_user_id=43 ") || !strings.Contains(pN1, "[發話者身分記憶]") {
		t.Fatalf("turn N+1 missing Bob identity card: %q", pN1)
	}
	if strings.Contains(pN1, "SECRET-") {
		t.Fatalf("private_notes leaked in group: %q", pN1)
	}

	// Stable part of turn N = everything before its volatile tail block.
	tailN := strings.Index(pN, "<user>[Mentioned you]")
	if tailN < 0 {
		t.Fatalf("volatile tail not found in turn N: %q", pN)
	}
	stableN := pN[:tailN]
	if !strings.HasSuffix(stableN, "[Alice] @bot 在嗎\n") {
		t.Fatalf("turn N stable part should end with Alice's message: %q", stableN)
	}
	if !strings.HasPrefix(pN1, stableN) {
		t.Fatalf("prefix [system, memories, history through turn N] not byte-identical:\nturn N : %q\nturn N+1: %q", stableN, pN1)
	}
	// Turn N+1's own tail comes after Bob's message.
	if strings.Index(pN1, "[發話者身分記憶]") < strings.Index(pN1, "[Bob] 我也在") {
		t.Fatalf("turn N+1 identity card before Bob's message: %q", pN1)
	}
	_ = mem.Record("a1", chat, "supergroup", 0, "BotOne", "assistant", "嗯嗯", 6)

	// Turn N+2: the operator speaks in the group: still no private notes,
	// and the prefix through turn N+1 stays identical.
	tailN1 := strings.Index(pN1, "<user>[發話者身分記憶]")
	stableN1 := pN1[:tailN1]
	t3 := g(7, "op", "看看", 7)
	t3.IsOperator = true
	_ = mem.RecordWithMeta("a1", chat, "supergroup", 7, "op", "user", t3.Text, 7, 0, "", "", "")
	p3 := render(t3, []core.IncomingMessage{t3})
	if strings.Contains(p3, "SECRET-") {
		t.Fatalf("private_notes leaked in operator group turn: %q", p3)
	}
	if !strings.Contains(p3, "tg_user_id=7 ") {
		t.Fatalf("operator card missing: %q", p3)
	}
	if !strings.HasPrefix(p3, stableN1) || !strings.HasPrefix(p3, stableN) {
		t.Fatalf("prefix unstable for operator turn:\n%q\n---\n%q", stableN1, p3)
	}

	// Operator private DM still gets private notes (privacy rule kept).
	dm := core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, SenderName: "op", Text: "hi", MsgID: 9, IsOperator: true}
	_ = mem.RecordWithMeta("a1", 7, "private", 7, "op", "user", "hi", 9, 0, "", "", "")
	if pd := render(dm, nil); !strings.Contains(pd, "SECRET-op") {
		t.Fatalf("operator private DM should include private notes: %q", pd)
	}
}
