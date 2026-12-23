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
	if got := cursorPromptFor(tc, base); got != base {
		t.Fatalf("duplicate description should be skipped: %q", got)
	}
	long := strings.Repeat("長", cursorModelDescMaxRunes+50)
	got = cursorPromptFor(tc, long)
	if strings.Contains(got, long) || !strings.HasSuffix(got, "…") {
		t.Fatalf("model description not bounded")
	}
	// Without context the old behaviour stays: verbatim words only.
	plain := core.ToolContext{Initiator: "member", UserText: "幫我改一下"}
	if got := cursorPromptFor(plain, "模型改寫"); got != "幫我改一下" {
		t.Fatalf("plain turn: %q", got)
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
