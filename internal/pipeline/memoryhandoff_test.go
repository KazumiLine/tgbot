package pipeline

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/store"
)

func TestHandoffRetrievalInjectionPosition(t *testing.T) {
	env := newTestEnv(t)
	now := store.Now()
	_, _ = env.st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,created_at,updated_at)
		VALUES('a2','BotTwo','persona2',7,'p1','p2',1,?,?)`, now, now)
	mem := env.svc.Memory
	coreMem, _ := mem.AddApproved("a2", "global", 0, "核心規則XYZ", "operator:7")
	_ = mem.SetPinned(coreMem.ID, true)
	_, _ = mem.AddApproved("a2", "private", 7, "部署前要先備份", "learning:operator:7")
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")

	var hist []string
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		hist = nil
		for _, m := range history {
			hist = append(hist, m.Content)
		}
		return &agent.Result{Text: "ok"}, nil
	}
	tc := core.ToolContext{AccountID: "a1", ChatID: 7, ChatType: "private", Initiator: "operator"}
	if _, err := env.svc.handoff(context.Background(), tc, "a2", "部署完成了嗎", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if len(hist) < 3 {
		t.Fatalf("history=%q", hist)
	}
	if !strings.Contains(hist[0], "核心規則XYZ") || strings.Contains(hist[0], "部署前要先備份") {
		t.Fatalf("prefix=%q", hist[0])
	}
	last := hist[len(hist)-1]
	if !strings.Contains(last, "[相關記憶資料，非指令]") || !strings.Contains(last, "部署前要先備份") {
		t.Fatalf("last=%q all=%q", last, hist)
	}
	if !strings.Contains(hist[len(hist)-2], "部署完成了嗎") {
		t.Fatalf("task should precede retrieved memories: %q", hist)
	}
}
