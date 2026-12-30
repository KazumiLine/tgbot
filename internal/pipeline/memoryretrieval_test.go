package pipeline

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

func contents(h []*struct{ C string }) {}

func histTexts(env *testEnv, acct *Account, msg core.IncomingMessage) []string {
	var out []string
	for _, m := range env.svc.buildHistoryBatch(context.Background(), acct, msg, nil) {
		out = append(out, m.Content)
	}
	return out
}

func TestLegacyModePromptUnchangedByRetrievalFeature(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_, _ = mem.AddApproved("a1", "global", 0, "全域規則", "operator:7")
	_, _ = mem.AddApproved("a1", "private", 7, "部署前要先備份", "learning:operator:7")
	_ = mem.Record("a1", 7, "private", 7, "op", "user", "部署好了嗎", 1)
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("部署好了嗎")
	got := histTexts(env, acct, msg)
	// Expected legacy layout built from ApprovedVisible directly.
	var want []string
	if mems := mem.ApprovedVisible("a1", 7, "private"); len(mems) > 0 {
		want = append(want, memoryContextMessage(mems))
	}
	want = append(want, "[op] 部署好了嗎")
	if tail := env.svc.turnTailContext(acct, msg, nil); tail != "" {
		want = append(want, tail)
	}
	if strings.Join(got, "\n---\n") != strings.Join(want, "\n---\n") {
		t.Fatalf("legacy prompt changed:\ngot  %q\nwant %q", got, want)
	}
	_ = store.Now
}

func TestRetrievalModePrefixStableAndTailHasHits(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")
	core, _ := mem.AddApproved("a1", "private", 7, "回覆一律繁體中文", "operator:7")
	_ = mem.SetPinned(core.ID, true)
	_, _ = mem.AddApproved("a1", "private", 7, "部署前要先備份", "learning:operator:7")
	_, _ = mem.AddApproved("a1", "private", 7, "限紅已經同步", "learning:operator:7")
	acct, _ := env.svc.LoadAccount("a1")

	_ = mem.Record("a1", 7, "private", 7, "op", "user", "部署好了嗎", 1)
	t1 := histTexts(env, acct, operatorMsg("部署好了嗎"))
	joined1 := strings.Join(t1, "\n")
	if !strings.Contains(t1[0], "回覆一律繁體中文") || strings.Contains(t1[0], "部署前要先備份") {
		t.Fatalf("prefix should contain only core memory: %q", t1[0])
	}
	last := t1[len(t1)-1]
	if !strings.Contains(last, "[現行記憶（檢索）]") || !strings.Contains(last, "部署前要先備份") {
		t.Fatalf("tail missing retrieved memory: %q", last)
	}
	if strings.Contains(joined1, "限紅已經同步") {
		t.Fatalf("irrelevant memory retrieved: %q", joined1)
	}

	_ = mem.Record("a1", 7, "private", 0, "BotOne", "assistant", "部署好了", 2)
	_ = mem.Record("a1", 7, "private", 7, "op", "user", "限紅呢", 3)
	t2 := histTexts(env, acct, operatorMsg("限紅呢"))
	// Prefix through the previous turn must be byte-identical.
	for i := 0; i < len(t1)-1; i++ {
		if t1[i] != t2[i] {
			t.Fatalf("prefix changed at %d:\n%q\n%q", i, t1[i], t2[i])
		}
	}
	if !strings.Contains(t2[len(t2)-1], "限紅已經同步") {
		t.Fatalf("second turn tail: %q", t2[len(t2)-1])
	}
	// Rebuilding within the same turn is identical (per-turn cache).
	t3 := histTexts(env, acct, operatorMsg("限紅呢"))
	if strings.Join(t2, "\n") != strings.Join(t3, "\n") {
		t.Fatal("rebuild differs")
	}
}

func TestRetrievalPrivateNotInGroup(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")
	_, _ = mem.AddApproved("a1", "private", 7, "私訊部署秘密", "learning:operator:7")
	acct, _ := env.svc.LoadAccount("a1")
	_ = mem.Record("a1", -5, "supergroup", 42, "Alice", "user", "部署呢", 1)
	g := core.IncomingMessage{AccountID: "a1", ChatID: -5, ChatType: "supergroup", SenderID: 42, SenderName: "Alice", Text: "部署呢"}
	if j := strings.Join(histTexts(env, acct, g), "\n"); strings.Contains(j, "私訊部署秘密") {
		t.Fatalf("private memory leaked: %s", j)
	}
}

func TestRetrievalLearningSupersedeAlwaysReviewed(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")
	_ = env.st.SetSetting("learning_enabled", "1")
	old, _ := mem.AddApproved("a1", "private", 7, "部署在舊主機", "learning:operator:7")
	// Grant auto-approve for private memories.
	if _, err := env.st.DB().Exec(`INSERT INTO approval_grants(id,account_id,chat_id,kind,pattern,scope,created_at) VALUES('g1','a1',7,'memory',?,'chat',?)`, MemoryPattern("private"), store.Now()); err != nil {
		t.Fatal(err)
	}
	if !env.svc.CheckGrant("a1", 7, "memory", MemoryPattern("private")) {
		t.Fatal("grant not active")
	}
	env.runner.genFunc = func(system, user string) (string, error) {
		if !strings.Contains(user, old.ID) {
			t.Errorf("similar memories not provided: %s", user)
		}
		return `{"memories":[{"action":"supersede","content":"部署在新主機","replaces_id":"` + old.ID + `"},{"action":"noop","content":"忽略"}],"skills":[]}`, nil
	}
	env.svc.learnFromRun(context.Background(), mustAcctMR(t, env), operatorMsg("部署改到新主機了"), "好")
	list, _ := mem.ListFull("a1")
	var found bool
	for _, m := range list {
		if m.Content == "部署在新主機" {
			found = true
			if m.Status != "pending" || m.ReplacesID != old.ID {
				t.Fatalf("supersede proposal should be pending: %+v", m)
			}
		}
		if m.Content == "忽略" {
			t.Fatal("noop stored")
		}
	}
	if !found {
		t.Fatal("proposal not stored")
	}
	if o, _ := mem.GetFull(old.ID); o.Status != "approved" {
		t.Fatal("old changed before approval")
	}
}

func mustAcctMR(t *testing.T, env *testEnv) *Account {
	a, err := env.svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

var _ = memory.DefaultEmbeddingModel
