package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/jobs"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

func setupDispatchSvc(t *testing.T, fr *steeringFakeRunner) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/dispatch.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_, err = st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,base_url,model,api_key_enc,temperature,max_tokens,created_at)
		VALUES('p1','p1','openai','http://127.0.0.1','fake','',0.2,1024,'2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,created_at,updated_at)
		VALUES('a1','bot','helpful',100,'p1','p1',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,lookback_count,created_at)
		VALUES('a1',100,1,1,0,'',0,'2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{
		Store: st, Memory: memory.New(st), Runner: fr, Jobs: jobs.New(st),
		Pacing:   &PacingConfig{},
		Debounce: &DebounceConfig{Min: 5 * time.Millisecond, Max: 10 * time.Millisecond},
	}
	t.Cleanup(svc.ShutdownSubagents)
	return svc, st
}

func historyText(history []*agent.Message) string {
	var sb strings.Builder
	for _, m := range history {
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}
	return sb.String()
}

// Subagent eats only the context pack: hard rules + selected history are
// in, unrelated old history is out; handoff wakes the parent as a
// non-operator subagent message.
func TestDispatchContextPackIsolationAndHandoff(t *testing.T) {
	var mu sync.Mutex
	var subHistories, parentHistories []string
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		text := historyText(history)
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(text, "任務簡報") {
			subHistories = append(subHistories, text)
			return &agent.Result{Text: "查完了：結論 X"}, nil
		}
		parentHistories = append(parentHistories, text)
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, st := setupDispatchSvc(t, fr)
	// Hard rule + history: one selected message, many unrelated old ones.
	if _, err := svc.Memory.AddApproved("a1", "global", 0, "[hard] 絕對不要洩漏金鑰", "operator:100"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		_ = svc.Memory.Record("a1", 100, "private", int64(1000+i), "Boss", "user",
			"無關舊訊息-"+strings.Repeat("舊", 50), 0)
	}
	_ = svc.Memory.Record("a1", 100, "private", 2000, "Boss", "user", "選中的關鍵訊息內容", 0)
	var selectedID int64
	_ = st.DB().QueryRow(`SELECT id FROM messages WHERE content LIKE '選中的關鍵%'`).Scan(&selectedID)

	tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Initiator: "operator", FullAccess: true}
	out, err := svc.dispatchTaskTool(context.Background(), tc, dispatch.Brief{
		Goal: "研究 X", DoneCriteria: "給結論", OutputFormat: "研究摘要", SelectedMessageIDs: []int64{selectedID},
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.TaskID == "" {
		t.Fatalf("dispatch ack: %q err=%v", out, err)
	}
	svc.WaitSubagents()
	// Handoff delivery wakes parent.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(parentHistories)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(subHistories) != 1 {
		t.Fatalf("subagent runs=%d", len(subHistories))
	}
	sub := subHistories[0]
	for _, must := range []string{"研究 X", "絕對不要洩漏金鑰", "選中的關鍵訊息內容", "回報契約"} {
		if !strings.Contains(sub, must) {
			t.Errorf("context pack missing %q", must)
		}
	}
	if strings.Count(sub, "無關舊訊息") > 10 {
		t.Errorf("context pack leaked full history: %d unrelated messages", strings.Count(sub, "無關舊訊息"))
	}
	if len(parentHistories) == 0 || !strings.Contains(parentHistories[0], "查完了：結論 X") {
		t.Fatalf("parent did not receive handoff: sub=%q parent=%q", subHistories, parentHistories)
	}
	// Task persisted done with checkpointed LLM step, delivered once.
	reg := svc.dispatchRegistry()
	task, err := reg.GetTask(parsed.TaskID)
	if err != nil || task.Status != dispatch.StatusDone {
		t.Fatalf("task state: %+v err=%v", task, err)
	}
	steps, err := reg.ListSteps(parsed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	hasLLM := false
	for _, step := range steps {
		if strings.HasPrefix(step.StepName, "llm:") || step.StepName == "handoff:summary" {
			hasLLM = true
		}
	}
	if !hasLLM {
		t.Fatalf("LLM step checkpoint missing: %+v", steps)
	}
	if task.DeliveredAt == "" {
		t.Fatal("task must be marked delivered")
	}
	// agent_jobs linkage: parent/task columns populated.
	var jobTask string
	_ = st.DB().QueryRow(`SELECT COALESCE(task_id,'') FROM agent_jobs WHERE id=?`, parsed.TaskID).Scan(&jobTask)
	if jobTask != parsed.TaskID {
		t.Fatalf("agent_jobs.task_id=%q want %q", jobTask, parsed.TaskID)
	}
}

// Deterministic pre-route: task status answered without a model call;
// explicit background request runs foreground with restricted tools.
func TestForegroundRoutingAndRestrictedTools(t *testing.T) {
	var mu sync.Mutex
	var runs []string
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		mu.Lock()
		runs = append(runs, historyText(history))
		mu.Unlock()
		return &agent.Result{Text: "好，已派工"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	// Seed a running task directly in the registry.
	reg := svc.dispatchRegistry()
	seeded, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "種子任務",
		Brief: dispatch.Brief{Goal: "g", DoneCriteria: "d"}, MaxAttempts: 3, DeliveryMode: "wake",
	})
	if err != nil {
		t.Fatal(err)
	}
	acct, err := svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []core.IncomingMessage{{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", IsOperator: true, Text: "任務狀態", At: time.Now()}}
	if !svc.handleDispatchPreRoute(context.Background(), acct, msgs, dispatch.PreRoute("任務狀態")) {
		t.Fatal("status pre-route must handle")
	}
	mu.Lock()
	if len(runs) != 0 {
		t.Fatalf("deterministic status must not call the model, runs=%d", len(runs))
	}
	mu.Unlock()
	// The reply was recorded to memory.
	var replies int
	_ = svc.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE role='assistant' AND content LIKE '%` + seeded.ID + `%'`).Scan(&replies)
	if replies == 0 {
		t.Fatal("status reply not recorded")
	}
	// Foreground dispatch run: allowlist excludes bash/browser/wallet.
	// (Verified at the tools layer; here the routing decision itself.)
	if dispatch.PreRoute("背景做一份分析，做完告訴我").Mode != dispatch.RouteDispatch {
		t.Fatal("explicit background request must route to foreground dispatch")
	}
	if dispatch.PreRoute("幫我看一下這段程式").Mode != dispatch.RouteDirect {
		t.Fatal("ordinary request must stay on the direct path")
	}
	for _, banned := range []string{"bash", "browser", "wallet", "cursor_task"} {
		for _, name := range dispatch.ForegroundTools {
			if name == banned {
				t.Fatalf("foreground tools leaked %s", banned)
			}
		}
	}
}

// Depth guard + feature flag: dispatcher off returns spawn to the legacy
// in-memory path and cursor dispatch is refused.
func TestDispatchGuardsAndFeatureFlag(t *testing.T) {
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}
	svc, st := setupDispatchSvc(t, fr)
	tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	if _, err := svc.spawnSubagent(context.Background(), tc, "too deep", "x", true, nil, 2); err == nil {
		t.Fatal("depth 2 parent must not spawn (max depth 2)")
	}
	if _, err := svc.dispatchTaskTool(context.Background(), tc,
		dispatch.Brief{Goal: "g"}, "subagent", 0); err == nil {
		t.Fatal("incomplete brief must be refused by guard")
	}
	// Feature flag off via setting.
	if err := st.SetSetting("dispatcher_enabled", "0"); err != nil {
		t.Fatal(err)
	}
	if svc.dispatcherEnabled() {
		t.Fatal("dispatcher_enabled=0 must disable dispatcher")
	}
	if _, err := svc.dispatchTaskTool(context.Background(), tc,
		dispatch.Brief{Goal: "g", DoneCriteria: "d"}, "subagent", 0); err == nil {
		t.Fatal("dispatch must refuse while flag off")
	}
	out, err := svc.spawnSubagent(context.Background(), tc, "legacy work", "summary", true, nil, 0)
	if err != nil || !strings.Contains(out, "sub_") {
		t.Fatalf("legacy spawn fallback: %q err=%v", out, err)
	}
	svc.WaitSubagents()
}
