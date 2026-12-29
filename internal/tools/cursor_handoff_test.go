package tools

import (
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestCursorPromptForUsesUserWords(t *testing.T) {
	orig := "草稿也算重複申請\n管理員補牌 原本的端口改成 允許送新的申請單或是修改草稿單這樣 不改動"
	for _, initiator := range []string{"operator", "member"} {
		tc := core.ToolContext{Initiator: initiator, UserText: orig}
		if got := cursorPromptFor(tc, "模型改寫過的需求"); !strings.HasPrefix(got, orig+"\n\n") || !strings.HasSuffix(got, cursorConstraints) {
			t.Fatalf("%s: got %q", initiator, got)
		}
	}
	if got := cursorPromptFor(core.ToolContext{Initiator: "routine", UserText: ""}, "排程任務"); got != "排程任務\n\n"+cursorConstraints {
		t.Fatalf("routine: got %q", got)
	}
	if got := cursorPromptFor(core.ToolContext{Initiator: "operator"}, "模型 prompt"); got != "模型 prompt\n\n"+cursorConstraints {
		t.Fatalf("empty user text: got %q", got)
	}
}

func TestCursorOutcomeRoundTrip(t *testing.T) {
	d := &Deps{}
	d.noteCursorOutcome("run1", CursorOutcome{Reply: "done"})
	o, ok := d.TakeCursorOutcome("run1")
	if !ok || o.Reply != "done" {
		t.Fatalf("got %+v %v", o, ok)
	}
	if _, ok := d.TakeCursorOutcome("run1"); ok {
		t.Fatal("outcome should be cleared after take")
	}
	d.noteCursorOutcome("", CursorOutcome{Reply: "x"})
	if _, ok := d.TakeCursorOutcome(""); ok {
		t.Fatal("empty run id must not record")
	}
}
