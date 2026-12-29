package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestCursorPromptForAppendsModelDescriptionAfterContext(t *testing.T) {
	base := "【對方原話】\n@og_yb 處理一下\n\n【最近的聊天上下文（依時間順序，供理解對方原話指的是什麼）】\n- 皮爾卡松：NP13 卡住了"
	tc := core.ToolContext{Initiator: "operator", UserText: base}
	got := cursorPromptFor(tc, "排查 NP13 卡住與停止本局按鈕無效的問題")
	if !strings.HasPrefix(got, base) {
		t.Fatalf("verbatim words and context must stay first: %q", got)
	}
	if !strings.Contains(got, "【助理整理的任務說明（僅供參考，以對方原話為準）】\n排查 NP13 卡住") {
		t.Fatalf("model description not appended: %q", got)
	}
	if got := cursorPromptFor(tc, base); got != base+"\n\n"+cursorConstraints {
		t.Fatalf("duplicate description should be skipped: %q", got)
	}
	long := strings.Repeat("長", cursorModelDescMaxRunes+50)
	got = cursorPromptFor(tc, long)
	if strings.Contains(got, long) || !strings.Contains(got, strings.Repeat("長", cursorModelDescMaxRunes)+"…\n\n"+cursorConstraints) {
		t.Fatalf("model description not bounded")
	}
	// Without context, keep the verbatim words first and append notes and constraints.
	plain := core.ToolContext{Initiator: "member", UserText: "幫我改一下"}
	want := "幫我改一下\n\n【助理整理的任務說明（僅供參考，以對方原話為準）】\n模型改寫\n\n" + cursorConstraints
	if got := cursorPromptFor(plain, "模型改寫"); got != want {
		t.Fatalf("plain turn: %q", got)
	}
}

func TestCursorPromptForAlwaysAddsConstraintsOnce(t *testing.T) {
	cases := []struct {
		name, initiator, user, model, prefix string
		notes                                bool
	}{
		{"plain with notes", "operator", "改首頁", "調整首頁按鈕顏色", "改首頁", true},
		{"plain without notes", "member", "改首頁", "  ", "改首頁", false},
		{"plain duplicate notes", "operator", "改首頁", "改首頁", "改首頁", false},
		{"context", "operator", "【對方原話】\n改首頁\n\n【最近的聊天上下文】\n按鈕太暗", "調整首頁按鈕顏色", "【對方原話】\n改首頁", true},
		{"model repeats constraints", "operator", "改首頁", "調整首頁按鈕顏色\n\n" + cursorConstraints, "改首頁", true},
		{"base has constraints", "operator", "【對方原話】\n改首頁\n\n" + cursorConstraints, "調整首頁按鈕顏色", "【對方原話】\n改首頁", true},
		{"routine", "routine", "", "排程任務", "排程任務", false},
		{"subagent", "subagent", "", "子任務", "子任務", false},
		{"no user text", "operator", "", "模型需求", "模型需求", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := core.ToolContext{Initiator: c.initiator, UserText: c.user}
			got := cursorPromptFor(tc, c.model)
			if !strings.HasPrefix(got, c.prefix) {
				t.Fatalf("base must stay first: %q", got)
			}
			if n := strings.Count(got, cursorConstraints); n != 1 {
				t.Fatalf("constraints count = %d: %q", n, got)
			}
			for _, want := range []string{"未經毛毛明確同意", "commit、push", "寫入正式資料庫", "唯一例外是前端改動", "不得建立或執行測試局", "/etc/cogc", "mac-mini", "stop-alpha-local.sh"} {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q: %q", want, got)
				}
			}
			hasNotes := strings.Contains(got, "【助理整理的任務說明（僅供參考，以對方原話為準）】")
			if hasNotes != c.notes {
				t.Fatalf("notes = %v, want %v: %q", hasNotes, c.notes, got)
			}
			if c.notes && strings.Count(got, "調整首頁按鈕顏色") != 1 {
				t.Fatalf("notes missing or duplicated: %q", got)
			}
		})
	}
}

func TestCursorTaskDescriptionFollowsApprovalPolicy(t *testing.T) {
	desc := cursorSpecs()[0].Desc
	for _, want := range []string{"First clarify the requirements", "verify", "same approval", "not a way around permissions", "frontend", "yourself without delegating"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description missing %q: %s", want, desc)
		}
	}
	for _, old := range []string{"lacks permission", "writing to the database", "granting permissions"} {
		if strings.Contains(desc, old) {
			t.Fatalf("outdated description %q: %s", old, desc)
		}
	}
}

// TestRunCursorPassesCombinedPrompt checks the prompt actually given to
// the cursor CLI is the combined text (verbatim words + context + model
// description).
func TestRunCursorPassesCombinedPrompt(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	ws := filepath.Join(dir, "ws")
	for _, d := range []string{bin, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, "args.txt")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done > \"" + out + "\"\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "cursor-agent"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	d := &Deps{Workspace: ws}
	base := "【對方原話】\n@og_yb 處理一下\n\n【最近的聊天上下文（依時間順序，供理解對方原話指的是什麼）】\n- 皮爾卡松：NP13 卡住了"
	tc := core.ToolContext{Initiator: "operator", UserText: base, RunID: "r1"}
	if _, err := runCursor(context.Background(), d, tc, ws, "模型寫的任務說明", "", false); err != nil {
		t.Fatalf("runCursor: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	last := args[len(args)-1]
	if last != cursorPromptFor(tc, "模型寫的任務說明") || !strings.Contains(last, "NP13 卡住了") ||
		!strings.Contains(last, "@og_yb 處理一下") || !strings.Contains(last, "模型寫的任務說明") {
		t.Fatalf("CLI prompt = %q", last)
	}
}
