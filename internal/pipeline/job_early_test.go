package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/jobs"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

func jobRows(t *testing.T, st *store.Store) []store.AgentJob {
	t.Helper()
	list, err := st.ListAgentJobs(50, "")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// The job row must exist (status running) while the turn is still waiting
// on the pre-run utility calls: history compaction and tool selection.
func TestJobCreatedBeforeCompactionAndToolSelection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		compaction bool
	}{{"compaction", true}, {"tool_selection", false}} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.svc.Jobs = jobs.New(env.st)
			env.svc.ToolsDeps = func(accountID string) *tools.Deps {
				return &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1}
			}
			if tc.compaction {
				for i := 0; i < 45; i++ {
					_ = env.svc.Memory.Record("a1", 7, "private", 7, "op", "user", "舊訊息", 0)
				}
			}
			entered := make(chan string, 4)
			release := make(chan struct{})
			var once sync.Once
			env.runner.genFunc = func(system, user string) (string, error) {
				kind := "other"
				switch {
				case strings.Contains(system, "工具選擇器"):
					kind = "tool_selection"
				case strings.Contains(system, "摘要") || strings.Contains(system, "Sleep-time"):
					kind = "compaction"
				}
				entered <- kind
				if kind == tc.name {
					<-release
				}
				if kind == "tool_selection" {
					return "[]", nil
				}
				return "摘要內容", nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = env.svc.runAgent(context.Background(), mustAcct(t, env), mustProfile(t, env),
					operatorMsg("幫我看一下"), chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
			}()
			select {
			case k := <-entered:
				if k != tc.name {
					t.Fatalf("first utility call was %q, want %q", k, tc.name)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("utility call never started")
			}
			rows := jobRows(t, env.st)
			if len(rows) != 1 {
				once.Do(func() { close(release) })
				t.Fatalf("while blocked in %s: jobs=%d, want 1 running job", tc.name, len(rows))
			}
			if rows[0].Status != "running" {
				t.Fatalf("while blocked in %s: status=%q", tc.name, rows[0].Status)
			}
			if rows[0].UserPrompt != "幫我看一下" || rows[0].ChatID != 7 || rows[0].TriggerSource != "telegram_dm" || rows[0].ChatTitle != "op" {
				t.Fatalf("job fields: %+v", rows[0])
			}
			once.Do(func() { close(release) })
			<-done
			rows = jobRows(t, env.st)
			if len(rows) != 1 {
				t.Fatalf("after turn: jobs=%d, want exactly 1 (no duplicate)", len(rows))
			}
			if rows[0].Status != "done" || rows[0].FinishedAt == "" {
				t.Fatalf("after turn: %+v", rows[0])
			}
		})
	}
}

func mustAcct(t *testing.T, env *testEnv) *Account {
	t.Helper()
	a, err := env.svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestJobFailedWhenRunFailsBeforeModel(t *testing.T) {
	t.Run("budget", func(t *testing.T) {
		env := newTestEnv(t)
		env.svc.Jobs = jobs.New(env.st)
		_, _ = env.st.DB().Exec("UPDATE accounts SET daily_token_budget=100 WHERE id='a1'")
		env.st.Usage("a1", "p1", "fake", 100, 50)
		_, err := env.svc.runAgent(context.Background(), mustAcct(t, env), mustProfile(t, env),
			operatorMsg("hi"), chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
		if err == nil {
			t.Fatal("expected budget error")
		}
		rows := jobRows(t, env.st)
		if len(rows) != 1 || rows[0].Status != "failed" || rows[0].FinishedAt == "" || !strings.Contains(rows[0].ErrorText, "budget") && !strings.Contains(rows[0].ErrorText, "paused") {
			t.Fatalf("jobs=%+v", rows)
		}
		if env.runner.runCalls != 0 {
			t.Fatal("model must not run")
		}
	})
	t.Run("compaction_thrash", func(t *testing.T) {
		env := newTestEnv(t)
		env.svc.Jobs = jobs.New(env.st)
		_ = env.st.SetSetting("context_token_limit", "1")
		_, err := env.svc.runAgent(context.Background(), mustAcct(t, env), mustProfile(t, env),
			operatorMsg("hi"), chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
		if err == nil || !strings.Contains(err.Error(), "thrash") {
			t.Fatalf("expected thrash error, got %v", err)
		}
		rows := jobRows(t, env.st)
		if len(rows) != 1 || rows[0].Status != "failed" || rows[0].FinishedAt == "" || !strings.Contains(rows[0].ErrorText, "thrash") {
			t.Fatalf("jobs=%+v", rows)
		}
		if env.runner.runCalls != 0 {
			t.Fatal("model must not run")
		}
	})
	t.Run("run_error", func(t *testing.T) {
		env := newTestEnv(t)
		env.svc.Jobs = jobs.New(env.st)
		env.runner.runFunc = func(int, []*agent.Message) (*agent.Result, error) {
			return nil, errors.New("provider down")
		}
		_, err := env.svc.runAgent(context.Background(), mustAcct(t, env), mustProfile(t, env),
			operatorMsg("hi"), chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
		if err == nil {
			t.Fatal("expected run error")
		}
		rows := jobRows(t, env.st)
		if len(rows) != 1 || rows[0].Status != "failed" || rows[0].FinishedAt == "" {
			t.Fatalf("jobs=%+v", rows)
		}
	})
}

// A selective group message that is not answered must not create a job.
func TestSkippedSelectiveTurnCreatesNoJob(t *testing.T) {
	env := newTestEnv(t)
	env.svc.Jobs = jobs.New(env.st)
	msg := core.IncomingMessage{AccountID: "a1", ChatID: -100555, ChatType: "supergroup",
		SenderID: 9, SenderName: "someone", Text: "大家晚安", MsgID: 3, At: time.Now()}
	env.svc.process([]core.IncomingMessage{msg}, chatPolicy{Found: true, Accepted: true, Selective: true})
	if rows := jobRows(t, env.st); len(rows) != 0 {
		t.Fatalf("skipped turn left jobs: %+v", rows)
	}
	if env.runner.runCalls != 0 {
		t.Fatal("skipped turn must not run the agent")
	}
}
