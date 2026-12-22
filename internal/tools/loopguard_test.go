package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestLoopGuardCanonicalArgsAndRepeating(t *testing.T) {
	d := &Deps{}
	tc := core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true, RunID: "run-canon"}
	spec := Spec{
		Name: "lookup", Category: CatChat, ReadOnly: true,
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			return "same", nil
		},
	}
	if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"a":1,"b":2}`)); err != nil {
		t.Fatal(err)
	}
	out2, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{ "b" : 2 , "a" : 1 }`))
	if err != nil || !strings.Contains(out2, "重複呼叫警告") {
		t.Fatalf("2nd call with reordered keys should warn: out=%q err=%v", out2, err)
	}
	if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"b":2,"a":1}`)); err == nil {
		t.Fatal("3rd call should be blocked")
	}
	if got := d.LoopStopReason(tc.RunID); got != "repeating" {
		t.Fatalf("LoopStopReason=%q want repeating", got)
	}
}

func TestLoopGuardNoProgress(t *testing.T) {
	d := &Deps{}
	tc := core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true, RunID: "run-np"}
	spec := Spec{
		Name: "flaky", Category: CatChat, ReadOnly: true,
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			return "", errors.New("still broken")
		},
	}
	warned := false
	for i := 0; i < 7; i++ {
		out, _ := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"try":`+string(rune('0'+i))+`}`))
		if strings.Contains(out, "no_progress") {
			warned = true
		}
	}
	if !warned {
		t.Fatal("expected no_progress warning at 5 consecutive failing steps")
	}
	if got := d.LoopStopReason(tc.RunID); got != "no_progress" {
		t.Fatalf("LoopStopReason=%q want no_progress", got)
	}
}

func TestLoopGuardCycleDetection(t *testing.T) {
	d := &Deps{}
	tc := core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true, RunID: "run-cycle"}
	n := 0
	specA := Spec{
		Name: "tool_a", Category: CatChat, ReadOnly: true,
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			n++
			return "a-" + string(rune('0'+n)), nil
		},
	}
	specB := Spec{
		Name: "tool_b", Category: CatChat, ReadOnly: true,
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			n++
			return "b-" + string(rune('0'+n)), nil
		},
	}
	cycleWarned := false
	for i := 0; i < 3; i++ {
		outA, err := Execute(context.Background(), d, tc, specA, json.RawMessage(`{"k":1}`))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(outA, "cycle") {
			cycleWarned = true
		}
		outB, err := Execute(context.Background(), d, tc, specB, json.RawMessage(`{"k":2}`))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(outB, "cycle") {
			cycleWarned = true
		}
	}
	if !cycleWarned {
		t.Fatal("expected cycle warning on A->B->A->B")
	}
	if got := d.LoopStopReason(tc.RunID); got != "cycle" {
		t.Fatalf("LoopStopReason=%q want cycle", got)
	}
}
