package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

func histContents(env *testEnv, chat int64, chatType string) []string {
	acct, _ := env.svc.LoadAccount("a1")
	msg := core.IncomingMessage{AccountID: "a1", ChatID: chat, ChatType: chatType, SenderID: 7, SenderName: "op", Text: "x"}
	var out []string
	for _, m := range env.svc.buildHistoryBatch(context.Background(), acct, msg, nil) {
		out = append(out, m.Content)
	}
	return out
}

func countContaining(hs []string, sub string) int {
	n := 0
	for _, h := range hs {
		if strings.Contains(h, sub) {
			n++
		}
	}
	return n
}

func TestHistoryCompressionKeepsStablePrefix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chat     int64
		chatType string
	}{{"private", 7, "private"}, {"group", -5147910407, "supergroup"}} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			var sumInputs []string
			var preEvictInputs []string
			env.runner.genFunc = func(system, user string) (string, error) {
				if strings.Contains(system, "Sleep-time") {
					preEvictInputs = append(preEvictInputs, user)
					return `{"block_edits":[],"archival_inserts":[],"person_updates":[]}`, nil
				}
				sumInputs = append(sumInputs, system+"\n"+user)
				return fmt.Sprintf("摘要v%d", len(sumInputs)), nil
			}
			acct, _ := env.svc.LoadAccount("a1")
			add := func(i int) {
				_ = env.svc.Memory.Record("a1", tc.chat, tc.chatType, 7, "op", "user", fmt.Sprintf("msg-%03d", i), i)
			}
			for i := 1; i <= 39; i++ {
				add(i)
			}
			env.svc.maybeCompact(context.Background(), acct, tc.chat)
			if len(sumInputs) != 0 {
				t.Fatalf("compressed before 40: %d", len(sumInputs))
			}
			before := histContents(env, tc.chat, tc.chatType)
			add(40)
			after := histContents(env, tc.chat, tc.chatType)
			if len(after) != len(before)+1 || !strings.HasPrefix(strings.Join(after, "\n"), strings.Join(before[:len(before)-1], "\n")) {
				t.Fatalf("prefix changed: before=%d after=%d", len(before), len(after))
			}
			if countContaining(after, "msg-") != 40 {
				t.Fatalf("expected all 40 messages, got %d", countContaining(after, "msg-"))
			}

			env.svc.maybeCompact(context.Background(), acct, tc.chat)
			if len(preEvictInputs) != 1 || !strings.Contains(preEvictInputs[0], "記憶壓力提醒") {
				t.Fatalf("expected 1 pre-eviction memory-save pass before compression, got %d", len(preEvictInputs))
			}
			if len(sumInputs) != 1 {
				t.Fatalf("expected 1 compression, got %d", len(sumInputs))
			}
			// Q4 B: Letta sliding-window (keepFraction=0.35): 40 msgs -> keep 14, evict msg-001..msg-026.
			if !strings.Contains(sumInputs[0], "msg-026") || strings.Contains(sumInputs[0], "msg-027") {
				t.Fatalf("compression input should cover msg-001..msg-026: %s", sumInputs[0])
			}
			h := histContents(env, tc.chat, tc.chatType)
			if !strings.Contains(h[0], "摘要v1") || countContaining(h, "msg-") != 14 || countContaining(h, "msg-027") != 1 {
				t.Fatalf("unexpected history after compression: %q", h)
			}

			base := histContents(env, tc.chat, tc.chatType)
			for i := 41; i <= 65; i++ {
				add(i)
				env.svc.maybeCompact(context.Background(), acct, tc.chat)
			}
			if len(sumInputs) != 1 {
				t.Fatalf("compressed too early: %d", len(sumInputs))
			}
			cur := histContents(env, tc.chat, tc.chatType)
			if !strings.HasPrefix(strings.Join(cur, "\n"), strings.Join(base[:len(base)-1], "\n")) || countContaining(cur, "msg-") != 39 {
				t.Fatalf("prefix not stable while accumulating: %q", cur)
			}
			add(66)
			env.svc.maybeCompact(context.Background(), acct, tc.chat)
			if len(sumInputs) != 2 {
				t.Fatalf("expected 2nd compression, got %d", len(sumInputs))
			}
			if !strings.Contains(sumInputs[1], "摘要v1") || !strings.Contains(sumInputs[1], "既有摘要") {
				t.Fatalf("previous summary not merged: %s", sumInputs[1])
			}
			if !strings.Contains(sumInputs[1], "以新對話為準") {
				t.Fatalf("summary prompt lacks newer-wins rule: %s", sumInputs[1])
			}
			h = histContents(env, tc.chat, tc.chatType)
			if !strings.Contains(h[0], "摘要v2") || countContaining(h, "msg-") != 14 {
				t.Fatalf("unexpected history after 2nd compression: %q", h)
			}
		})
	}
}

func TestHistoryCompressionBatchJumpAndExistingSummary(t *testing.T) {
	env := newTestEnv(t)
	var inputs []string
	var preEvict []string
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "Sleep-time") {
			preEvict = append(preEvict, user)
			return `{"block_edits":[],"archival_inserts":[],"person_updates":[]}`, nil
		}
		inputs = append(inputs, user)
		return "新摘要", nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	const chat = int64(-99)
	for i := 1; i <= 5; i++ {
		_ = env.svc.Memory.Record("a1", chat, "supergroup", 7, "op", "user", fmt.Sprintf("old-%02d", i), i)
	}
	rows, _ := env.svc.Memory.After("a1", chat, 0)
	_ = env.svc.Memory.SetSummary("a1", chat, rows[4].ID, "舊摘要")
	for i := 1; i <= 47; i++ {
		_ = env.svc.Memory.Record("a1", chat, "supergroup", 7, "op", "user", fmt.Sprintf("new-%02d", i), 100+i)
	}
	h := histContents(env, chat, "supergroup")
	if countContaining(h, "new-") != 47 || countContaining(h, "old-") != 0 {
		t.Fatalf("history should be summary + all 47 messages after it: %q", h)
	}
	env.svc.maybeCompact(context.Background(), acct, chat)
	if len(preEvict) != 1 {
		t.Fatalf("expected 1 pre-eviction pass on batch jump, got %d", len(preEvict))
	}
	// 47 msgs with keepFraction=0.35 -> keep 16, evict new-01..new-31.
	if len(inputs) != 1 || !strings.Contains(inputs[0], "舊摘要") || !strings.Contains(inputs[0], "new-31") || strings.Contains(inputs[0], "new-32") {
		t.Fatalf("jump compression wrong: %q", inputs)
	}
	h = histContents(env, chat, "supergroup")
	if !strings.Contains(h[0], "新摘要") || countContaining(h, "new-") != 16 || countContaining(h, "new-32") != 1 {
		t.Fatalf("after jump compression: %q", h)
	}
}

func TestRunAgentCompressesBeforeBuildingHistory(t *testing.T) {
	env := newTestEnv(t)
	env.runner.genFunc = func(system, user string) (string, error) { return "摘要", nil }
	for i := 1; i <= 42; i++ {
		_ = env.svc.Memory.Record("a1", 7, "private", 7, "op", "user", fmt.Sprintf("m-%02d", i), i)
	}
	seen := 0
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		for _, m := range history {
			if strings.Contains(m.Content, "m-") {
				seen++
			}
		}
		return &agent.Result{Text: "done", ToolCalls: 1}, nil
	}
	r, _ := env.sched.Create("a1", "job", "routine", "do", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatal(err)
	}
	if seen != 14 {
		t.Fatalf("run should see the 14 sliding-window kept messages, saw %d", seen)
	}
	sum, _ := env.svc.Memory.GetSummary("a1", 7)
	if sum != "摘要" {
		t.Fatalf("expected compression before run, summary=%q", sum)
	}
}
