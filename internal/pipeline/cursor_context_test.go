package pipeline

import (
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/core"
)

func groupMsg(id int, text string) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "supergroup",
		SenderID: 7, SenderName: "毛毛", Text: text, IsOperator: true, MsgID: id}
}

func TestCursorUserTextAddsOrganizedChatContext(t *testing.T) {
	env := newTestEnv(t)
	rec := func(sender, role, text string, id int) {
		if err := env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 42, sender, role, text, id, 0, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	rec("皮爾卡松", "user", "NP13 卡住了，一直停在下注中", 218)
	rec("皮爾卡松", "user", "停止本局、停止下局按鈕按了沒反應", 219)
	rec("og_yb", "assistant", "我看一下", 220)
	rec("毛毛", "user", "@og_yb 處理一下", 222)

	msg := groupMsg(222, "@og_yb 處理一下")
	got := env.svc.cursorUserText(msg, runOptions{})
	if !strings.HasPrefix(got, "【對方原話】\n@og_yb 處理一下") {
		t.Fatalf("original words must come first verbatim:\n%s", got)
	}
	for _, want := range []string{"皮爾卡松：NP13 卡住了", "停止本局、停止下局", "og_yb（助理）：我看一下"} {
		if !strings.Contains(got, want) {
			t.Fatalf("context missing %q:\n%s", want, got)
		}
	}
	ctxPart := got[strings.Index(got, "【最近的聊天上下文"):]
	if strings.Contains(ctxPart, "@og_yb 處理一下") {
		t.Fatalf("current turn must not be repeated in context:\n%s", got)
	}
	if strings.Index(got, "NP13 卡住了") > strings.Index(got, "停止本局") {
		t.Fatalf("context must be in time order:\n%s", got)
	}
}

func TestCursorUserTextReplyAndContext(t *testing.T) {
	env := newTestEnv(t)
	_ = env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 42, "皮爾卡松", "user", "前面的討論", 10, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 42, "皮爾卡松", "user", "UPDATE t SET a=1;", 11, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 7, "毛毛", "user", "你幫我跑SQL指令", 12, 11, "", "", "")
	msg := groupMsg(12, "你幫我跑SQL指令")
	msg.ReplyToID = 11
	got := env.svc.cursorUserText(msg, runOptions{})
	if !strings.Contains(got, "【對方回覆的是以下這則訊息】\nUPDATE t SET a=1;") || !strings.Contains(got, "前面的討論") {
		t.Fatalf("reply and context expected:\n%s", got)
	}
	ctxPart := got[strings.Index(got, "【最近的聊天上下文"):]
	if strings.Contains(ctxPart, "UPDATE t SET a=1;") {
		t.Fatalf("replied message should not be repeated in context:\n%s", got)
	}
}

func TestCursorUserTextContextBounded(t *testing.T) {
	env := newTestEnv(t)
	for i := 1; i <= 60; i++ {
		_ = env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 42, "某人", "user",
			strings.Repeat("很長的訊息", 300)+string(rune('a'+i%26)), i, 0, "", "", "")
	}
	_ = env.svc.Memory.RecordWithMeta("a1", -100, "supergroup", 7, "毛毛", "user", "處理一下", 100, 0, "", "", "")
	got := env.svc.cursorUserText(groupMsg(100, "處理一下"), runOptions{})
	if n := utf8.RuneCountInString(got); n > cursorContextMaxRunes+1000 {
		t.Fatalf("context not bounded: %d runes", n)
	}
	if !strings.Contains(got, "更早的訊息已省略") {
		t.Fatalf("expected omission marker:\n%s", clipRunes(got, 300))
	}
}
