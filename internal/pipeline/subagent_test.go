package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

func TestBackgroundSubagentConcurrencyCapAndDelivery(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/sub.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mem := memory.New(st)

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
	_, err = st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,created_at)
		VALUES('a1',100,1,1,0,'','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	var curSub, maxSub atomic.Int32
	var mu sync.Mutex
	var parentReceived []string
	allDelivered := make(chan struct{})
	var deliveredCount int
	// Subagent runs hold their slot until all 4 spawns returned, so
	// running/queued statuses are deterministic regardless of
	// per-spawn persistence cost (task+mandate+subscription).
	release := make(chan struct{})

	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		var sb strings.Builder
		for _, m := range history {
			sb.WriteString(m.Content)
			sb.WriteString("\n")
		}
		lastText := sb.String()
		// Legacy in-memory subagents get "Background subagent task";
		// dispatcher tasks get the context pack ("[任務簡報]").
		// Without the pack marker the fake returns instantly and the
		// queued/running status assertion races task completion.
		if strings.Contains(lastText, "Background subagent task") ||
			strings.Contains(lastText, "[任務簡報]") {
			c := curSub.Add(1)
			for {
				prev := maxSub.Load()
				if c <= prev || maxSub.CompareAndSwap(prev, c) {
					break
				}
			}
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			curSub.Add(-1)
			return &agent.Result{Text: "sub-result-ok"}, nil
		}
		// Parent chat woke up with delivered background results.
		mu.Lock()
		parentReceived = append(parentReceived, lastText)
		if strings.Contains(lastText, "Background subagent") {
			deliveredCount++
			if deliveredCount >= 1 {
				select {
				case <-allDelivered:
				default:
					close(allDelivered)
				}
			}
		}
		mu.Unlock()
		return &agent.Result{Text: "relayed"}, nil
	}

	svc := &Service{
		Store:                  st,
		Memory:                 mem,
		Runner:                 fr,
		Pacing:                 &PacingConfig{},
		Debounce:               &DebounceConfig{Min: 5 * time.Millisecond, Max: 10 * time.Millisecond},
		MaxSubagentsPerAccount: 2,
	}
	defer svc.ShutdownSubagents()
	// No merge window: each completion delivers as a lone handoff
	// waking the parent. (Batched completions become a digest
	// bubble via the bridge, which this test does not wire, so
	// delivered_at would never mark — batching is covered by the
	// report tests, not here.)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "0")

	tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100, SenderName: "Boss", FullAccess: true}
	var statuses []string
	for i := 0; i < 4; i++ {
		out, err := svc.spawnSubagent(context.Background(), tc, "do background work", "summary", true, nil, 0)
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
		var parsed struct {
			JobID  string `json:"job_id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !strings.HasPrefix(parsed.JobID, "sub_") {
			t.Fatalf("unexpected job_id=%q", parsed.JobID)
		}
		statuses = append(statuses, parsed.Status)
	}
	// First 2 running, next 2 queued.
	if statuses[0] != "running" || statuses[1] != "running" || statuses[2] != "queued" || statuses[3] != "queued" {
		close(release)
		t.Fatalf("unexpected statuses=%v", statuses)
	}
	close(release)

	svc.WaitSubagents()
	if maxSub.Load() > 2 {
		t.Fatalf("concurrency cap 2 exceeded: max concurrent=%d", maxSub.Load())
	}

	// Delivery shape depends on completion batching: a lone
	// completion wakes the parent model; several in one merge
	// window become a deterministic digest bubble (zero model
	// calls). Either counts as delivered — assert delivered_at
	// on every task instead of one specific shape.
	deadline := time.Now().Add(3 * time.Second)
	for {
		select {
		case <-allDelivered:
			return
		default:
		}
		if reg := svc.dispatchRegistry(); reg != nil {
			tasks, _ := reg.ListTasks("a1", 100, 10)
			delivered := len(tasks) == 4
			for _, task := range tasks {
				if task.DeliveredAt == "" {
					delivered = false
				}
			}
			if delivered {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for parent chat to receive subagent completion")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
