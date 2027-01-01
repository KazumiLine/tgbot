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

	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		var sb strings.Builder
		for _, m := range history {
			sb.WriteString(m.Content)
			sb.WriteString("\n")
		}
		lastText := sb.String()
		if strings.Contains(lastText, "Background subagent task") {
			c := curSub.Add(1)
			for {
				prev := maxSub.Load()
				if c <= prev || maxSub.CompareAndSwap(prev, c) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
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
		t.Fatalf("unexpected statuses=%v", statuses)
	}

	svc.WaitSubagents()
	if maxSub.Load() > 2 {
		t.Fatalf("concurrency cap 2 exceeded: max concurrent=%d", maxSub.Load())
	}

	select {
	case <-allDelivered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent chat to receive subagent completion")
	}
}
