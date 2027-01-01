package main

// Dispatch bench mode (audit M20, design §11): BENCH_DISPATCH=1
// offers the bench model the mock tool world PLUS dispatch_task /
// task_status / task_cancel / task_steer wired to the real
// pipeline dispatch path (guard -> registry -> background executor
// -> handoff delivery), then drains the task registry after each
// prompt so the response measures task completion + handoff
// delivery, not just the foreground ack.
//
// CTRB dispatch題型入口: run benchadapter with BENCH_DISPATCH=1
// (implies the mock world; BENCH_MOCK_TOOLS need not be set) and
// send prompts that require background work (e.g. explicit
// 「背景查…做完告訴我」 or multi-step mock-tool research). Score
// from the response fields: text/bubbles contain the ack AND the
// handoff relay, dispatch_tasks lists each task's final status /
// delivered flag / result summary, dispatch_drained=false means a
// task is still queued/running/waiting at the drain deadline
// (score as incomplete, not as ack success), and path_measures
// carries the §6.2 per-path token magnitudes. Suggested題型
// (design §11): long task does not block a follow-up short
// question (two prompts), steer/cancel mid-task, multiple tasks
// completing (merge/silence), context-pack retention in the
// subagent, budget pause. Crash-recovery題型 still needs a
// process-kill harness around this adapter; it is not faked here.
//
// Default behavior is unchanged: without BENCH_DISPATCH the
// adapter is exactly the previous direct/mock tracks.

import (
	"context"
	"strings"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/dispatch"
)

// dispatchTaskSummary is one drained task in the prompt response.
type dispatchTaskSummary struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	Delivered     bool   `json:"delivered"`
	ResultSummary string `json:"result_summary,omitempty"`
	ErrorText     string `json:"error_text,omitempty"`
}

// dispatchTools builds the dispatch tool set for BenchTools. The
// tools log into the mock world so tool_log shows dispatch calls
// alongside mock calls.
func (b *bench) dispatchTools() []agent.Tool {
	run := func(name string, fn func(args map[string]any) (string, error)) func(args map[string]any) string {
		return func(args map[string]any) string {
			out, err := fn(args)
			if err != nil {
				return orderedJSON("error", err.Error())
			}
			return out
		}
	}
	defs := []mockTool{
		{
			name: "dispatch_task",
			desc: "Dispatch a durable background task to a subagent and return immediately with a task_id. " +
				"Use for multi-step, long-running or parallelizable work so the foreground stays responsive; the result returns automatically as a handoff. " +
				"The brief must be self-contained: goal, done_criteria or output_format are required. After dispatching, ack briefly and end your turn — do not claim the work is done.",
			schema: objSchema(
				`"goal":`+strProp("self-contained task goal for the background subagent")+
					`,"title":`+strProp("short task title")+
					`,"done_criteria":`+strProp("what finished looks like")+
					`,"output_format":`+strProp("expected output format/deliverable")+
					`,"read_only":{"type":"boolean","description":"restrict subagent to read-only tools"}`+
					`,"notify":{"type":"boolean","description":"report immediately on completion"}`,
				"goal"),
			run: run("dispatch_task", func(args map[string]any) (string, error) {
				goal, _ := argString(args, "goal")
				title, _ := argString(args, "title")
				done, _ := argString(args, "done_criteria")
				format, _ := argString(args, "output_format")
				brief := dispatch.Brief{
					Title: strings.TrimSpace(title), Goal: strings.TrimSpace(goal),
					DoneCriteria: strings.TrimSpace(done), OutputFormat: strings.TrimSpace(format),
				}
				if v, ok := args["read_only"].(bool); ok {
					brief.ReadOnly = v
				}
				if v, ok := args["notify"].(bool); ok {
					brief.Notify = v
				}
				return b.pipe.BenchDispatchTask(context.Background(), accountID, chatID, brief)
			}),
		},
		{
			name:     "task_status",
			readOnly: true,
			desc:     "Query background dispatch task status (read-only). Omit task_id to list recent tasks.",
			schema:   objSchema(`"task_id":` + strProp("optional task id")),
			run: run("task_status", func(args map[string]any) (string, error) {
				id, _ := argString(args, "task_id")
				return b.pipe.BenchTaskStatus(context.Background(), accountID, chatID, strings.TrimSpace(id))
			}),
		},
		{
			name:   "task_cancel",
			desc:   "Cancel a background dispatch task by task_id.",
			schema: objSchema(`"task_id":`+strProp("task id to cancel")+`,"reason":`+strProp("optional reason"), "task_id"),
			run: run("task_cancel", func(args map[string]any) (string, error) {
				id, _ := argString(args, "task_id")
				reason, _ := argString(args, "reason")
				return b.pipe.BenchTaskCancel(context.Background(), accountID, chatID, strings.TrimSpace(id), reason)
			}),
		},
		{
			name:   "task_steer",
			desc:   "Steer a background dispatch task: add/correct requirements by task_id.",
			schema: objSchema(`"task_id":`+strProp("task id to steer")+`,"text":`+strProp("supplement/correction"), "task_id", "text"),
			run: run("task_steer", func(args map[string]any) (string, error) {
				id, _ := argString(args, "task_id")
				text, _ := argString(args, "text")
				return b.pipe.BenchTaskSteer(context.Background(), accountID, chatID, strings.TrimSpace(id), text)
			}),
		},
	}
	out := make([]agent.Tool, len(defs))
	for i := range defs {
		t := defs[i]
		t.world = b.world
		out[i] = &t
	}
	return out
}

// drainDispatch waits for the registry to settle after a prompt
// and for handoff bubbles to stop arriving, so the captured
// response includes the relayed result. Returns task summaries
// and whether everything drained.
func (b *bench) drainDispatch(ctx context.Context) ([]dispatchTaskSummary, bool) {
	timeout := 4 * time.Minute
	res, err := b.pipe.BenchDrainDispatch(ctx, accountID, timeout)
	if err != nil && res == nil {
		return nil, false
	}
	// Handoff injection queues a foreground turn; wait until the
	// bridge bubble count is stable (relay sent) or a short cap.
	deadline := time.Now().Add(30 * time.Second)
	last := -1
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		n := len(b.bridge.snapshot())
		if n != last {
			last = n
			stableSince = time.Now()
		} else if time.Since(stableSince) > 400*time.Millisecond {
			break
		}
		select {
		case <-ctx.Done():
			deadline = time.Now()
		case <-time.After(50 * time.Millisecond):
		}
	}
	// Final registry read: delivery flags may have landed during
	// the bubble settle.
	if res2, err2 := b.pipe.BenchDrainDispatch(ctx, accountID, 5*time.Second); err2 == nil && res2 != nil {
		res = res2
	}
	var out []dispatchTaskSummary
	for _, t := range res.Tasks {
		out = append(out, dispatchTaskSummary{
			ID: t.ID, Title: t.Title, Status: string(t.Status),
			Delivered: t.DeliveredAt != "", ResultSummary: t.ResultSummary,
			ErrorText: t.ErrorText,
		})
	}
	if out == nil {
		out = []dispatchTaskSummary{}
	}
	return out, res.Drained
}
