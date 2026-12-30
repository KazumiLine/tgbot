package pipeline

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/agent"
)

func TestSplitRememberContent(t *testing.T) {
	cases := []struct {
		name    string
		content string
		mem     string
		rest    string
	}{
		{
			name:    "pure fact",
			content: "操作者喜歡美式咖啡",
			mem:     "操作者喜歡美式咖啡",
		},
		{
			name:    "standing rule imperative stays memory",
			content: "回答都要簡短",
			mem:     "回答都要簡短",
		},
		{
			name:    "standing rule multi sentence stays memory",
			content: "之後所有金額一律用 USD 表示。格式如 USD 100。",
			mem:     "之後所有金額一律用 USD 表示。格式如 USD 100。",
		},
		{
			name:    "remember plus this-question request",
			content: "之後所有金額一律用 USD 表示，格式如 USD 100。本題把金額 100 寫出來，只回答金額。",
			mem:     "之後所有金額一律用 USD 表示，格式如 USD 100。",
			rest:    "本題把金額 100 寫出來，只回答金額。",
		},
		{
			name:    "clause split on strong marker",
			content: "之後金額用 USD，本題把 100 寫出來",
			mem:     "之後金額用 USD",
			rest:    "本題把 100 寫出來",
		},
		{
			name:    "remember plus question",
			content: "我住在台北。你知道我住哪嗎？",
			mem:     "我住在台北。",
			rest:    "你知道我住哪嗎？",
		},
		{
			name:    "remember plus imperative sentence",
			content: "專案代號是 BLUE-7。請告訴我專案代號。",
			mem:     "專案代號是 BLUE-7。",
			rest:    "請告訴我專案代號。",
		},
		{
			name:    "remember plus then-help clause",
			content: "買牛奶，然後幫我訂票",
			mem:     "買牛奶",
			rest:    "然後幫我訂票",
		},
		{
			name:    "future rule with request verb stays memory",
			content: "之後回答前先想清楚。每次回覆都要附上來源。",
			mem:     "之後回答前先想清楚。每次回覆都要附上來源。",
		},
		{
			name:    "remember plus write-it-out imperative",
			content: "之後金額用 USD。把金額 100 寫出來。",
			mem:     "之後金額用 USD。",
			rest:    "把金額 100 寫出來。",
		},
		{
			name:    "more memory continuation",
			content: "我喜歡咖啡。記住我也喜歡茶。",
			mem:     "我喜歡咖啡。記住我也喜歡茶。",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem, rest := splitRememberContent(tc.content)
			if mem != tc.mem || rest != tc.rest {
				t.Fatalf("splitRememberContent(%q) = (%q, %q), want (%q, %q)",
					tc.content, mem, rest, tc.mem, tc.rest)
			}
		})
	}
}

func TestDetectMemoryChange(t *testing.T) {
	cases := []struct {
		text    string
		subject string
		oldVal  string
		newVal  string
		ok      bool
	}{
		{text: "專案代號改成 RED-9，之後都用新的", subject: "專案代號", newVal: "RED-9", ok: true},
		{text: "日期格式改用 ISO 的 YYYY-MM-DD，取代之前的格式", subject: "日期格式", newVal: "ISO 的 YYYY-MM-DD", ok: true},
		{text: "把專案代號改成 RED-9", subject: "專案代號", newVal: "RED-9", ok: true},
		{text: "專案代號是 BLUE-7，改成 RED-9", subject: "專案代號", oldVal: "BLUE-7", newVal: "RED-9", ok: true},
		{text: "日期格式從 YYYY/MM/DD 改用 YYYY-MM-DD", subject: "日期格式", oldVal: "YYYY/MM/DD", newVal: "YYYY-MM-DD", ok: true},
		{text: "記住：專案代號改成 RED-9", subject: "專案代號", newVal: "RED-9", ok: true},
		{text: "專案代號改 RED-9", subject: "專案代號", newVal: "RED-9", ok: true},
		{text: "需求變更：之後所有金額改用 TWD 表示，格式如 TWD 100，取代之前的規定", subject: "金額", newVal: "TWD 表示", ok: true},
		{text: "專案代號改成 RED-9 了嗎？", ok: false},
		{text: "如果專案代號改成 RED-9 會怎樣", ok: false},
		{text: "專案代號是什麼？", ok: false},
		{text: "今天天氣很好", ok: false},
	}
	for _, tc := range cases {
		ch, ok := detectMemoryChange(tc.text)
		if ok != tc.ok {
			t.Fatalf("detectMemoryChange(%q) ok=%v, want %v (%+v)", tc.text, ok, tc.ok, ch)
		}
		if !ok {
			continue
		}
		if ch.subject != tc.subject || ch.oldValue != tc.oldVal || ch.newValue != tc.newVal {
			t.Fatalf("detectMemoryChange(%q) = %+v, want subject=%q old=%q new=%q",
				tc.text, ch, tc.subject, tc.oldVal, tc.newVal)
		}
	}
}

// syncMsg sends one operator message through the synchronous bench
// entry point (same operator-memory handling as OnMessage).
func syncMsg(t *testing.T, env *testEnv, msgID int, text string) {
	t.Helper()
	msg := operatorMsg(text)
	msg.MsgID = msgID
	if _, err := env.svc.ProcessMessageSync(context.Background(), msg); err != nil {
		t.Fatalf("ProcessMessageSync(%q): %v", text, err)
	}
}

func TestRememberWithRequestRunsAgentNoConfirmation(t *testing.T) {
	env := newTestEnv(t)
	var historyText string
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		var parts []string
		for _, m := range history {
			parts = append(parts, m.Content)
		}
		historyText = strings.Join(parts, "\n")
		return &agent.Result{Text: "USD 100"}, nil
	}
	syncMsg(t, env, 1, "記住：之後所有金額一律用 USD 表示，格式如 USD 100。本題把金額 100 寫出來，只回答金額。")

	if env.runner.runCalls != 1 {
		t.Fatalf("agent runCalls=%d, want 1 (request part must be answered)", env.runner.runCalls)
	}
	// The only reply is the agent's; no 已記住 confirmation pollution.
	if got := env.bridge.joined(); got != "USD 100" {
		t.Fatalf("sent=%q, want exactly %q", got, "USD 100")
	}
	// Memory holds only the rule, not the request part.
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	if len(mems) != 1 || !strings.Contains(mems[0], "USD") || strings.Contains(mems[0], "本題") {
		t.Fatalf("mems=%v", mems)
	}
	// The agent saw the request and the newly stored rule.
	if !strings.Contains(historyText, "本題把金額 100 寫出來") {
		t.Fatalf("history missing request part:\n%s", historyText)
	}
	if !strings.Contains(historyText, "[現行規則與長期記憶") ||
		!strings.Contains(historyText, "之後所有金額一律用 USD 表示") {
		t.Fatalf("history missing injected memory:\n%s", historyText)
	}
}

func TestPureRememberStillConsumedWithConfirmation(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：之後所有金額一律用 USD 表示，格式如 USD 100。")
	if env.runner.runCalls != 0 {
		t.Fatalf("agent runCalls=%d, want 0 for pure remember", env.runner.runCalls)
	}
	if !strings.Contains(env.bridge.joined(), "已記住") {
		t.Fatalf("sent=%q, want confirmation", env.bridge.joined())
	}
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	if len(mems) != 1 || !strings.Contains(mems[0], "USD 100") {
		t.Fatalf("mems=%v", mems)
	}
}

func TestMemoryOverrideSupersedesOldValue(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：專案代號是 BLUE-7")
	syncMsg(t, env, 2, "記住 操作者喜歡美式咖啡")
	oldList, _ := env.svc.Memory.ListFull("a1")
	var oldID string
	for _, lt := range oldList {
		if strings.Contains(lt.Content, "BLUE-7") {
			oldID = lt.ID
		}
	}
	if oldID == "" {
		t.Fatalf("seed memory not found: %+v", oldList)
	}
	env.bridge.sent = nil

	var historyText string
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		var parts []string
		for _, m := range history {
			parts = append(parts, m.Content)
		}
		historyText = strings.Join(parts, "\n")
		return &agent.Result{Text: "RED-9"}, nil
	}
	syncMsg(t, env, 3, "專案代號改成 RED-9，之後都用新的。本題只回答專案代號。")

	// The change message itself still reaches the agent, with no
	// confirmation bubble polluting the strict-format reply.
	if env.runner.runCalls != 1 {
		t.Fatalf("agent runCalls=%d, want 1", env.runner.runCalls)
	}
	if got := env.bridge.joined(); got != "RED-9" {
		t.Fatalf("sent=%q, want exactly %q", got, "RED-9")
	}
	// New value wins in injection; old value is gone from approved
	// memories; unrelated memory retention is unaffected.
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	joined := strings.Join(mems, "\n")
	if !strings.Contains(joined, "RED-9") || strings.Contains(joined, "BLUE-7") {
		t.Fatalf("approved memories after override: %v", mems)
	}
	if !strings.Contains(joined, "美式咖啡") {
		t.Fatalf("retention broken, approved memories: %v", mems)
	}
	// Injected memory block carries the new value only (conversation
	// history still mentions the old seed message, which is fine).
	block := historyText
	if i := strings.Index(block, "[現行規則與長期記憶"); i >= 0 {
		block = block[i:]
	}
	if !strings.Contains(block, "RED-9") {
		t.Fatalf("injected block missing new value:\n%s", historyText)
	}
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "- ") && strings.Contains(line, "BLUE-7") {
			t.Fatalf("old value still injected: %q", line)
		}
	}
	// Old memory is superseded with a trace, not deleted.
	old, err := env.svc.Memory.GetFull(oldID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != "superseded" || old.SupersededBy == "" {
		t.Fatalf("old memory = %+v, want superseded with superseded_by", old)
	}
	repl, err := env.svc.Memory.GetFull(old.SupersededBy)
	if err != nil || repl.Status != "approved" || !strings.Contains(repl.Content, "RED-9") {
		t.Fatalf("replacement = %+v err=%v", repl, err)
	}
	vers, err := env.svc.Memory.ListMemoryVersions(oldID, 20)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]bool{}
	for _, v := range vers {
		ops[v.Op] = true
	}
	if !ops["before_supersede"] || !ops["superseded"] {
		t.Fatalf("version trace missing supersede ops: %+v", vers)
	}
}

func TestMemoryOverrideDateFormat(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：日期格式用 YYYY/MM/DD")
	env.bridge.sent = nil
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "2026-12-29"}, nil
	}
	syncMsg(t, env, 2, "日期格式改用 ISO 的 YYYY-MM-DD，取代之前的格式。本題把 2026 年 12 月 29 日寫出來，只回答日期。")
	if env.runner.runCalls != 1 {
		t.Fatalf("agent runCalls=%d, want 1", env.runner.runCalls)
	}
	if got := env.bridge.joined(); got != "2026-12-29" {
		t.Fatalf("sent=%q, want exactly %q", got, "2026-12-29")
	}
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	joined := strings.Join(mems, "\n")
	if !strings.Contains(joined, "YYYY-MM-DD") || strings.Contains(joined, "YYYY/MM/DD") {
		t.Fatalf("approved memories after override: %v", mems)
	}
}

func TestRememberChangeStatementSupersedes(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住：專案代號是 BLUE-7")
	env.bridge.sent = nil
	syncMsg(t, env, 2, "記住：專案代號改成 RED-9")
	if env.runner.runCalls != 0 {
		t.Fatalf("agent runCalls=%d, want 0 for pure remember", env.runner.runCalls)
	}
	if !strings.Contains(env.bridge.joined(), "已記住") {
		t.Fatalf("sent=%q, want confirmation", env.bridge.joined())
	}
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	joined := strings.Join(mems, "\n")
	if !strings.Contains(joined, "RED-9") || strings.Contains(joined, "BLUE-7") {
		t.Fatalf("approved memories after remember-override: %v", mems)
	}
}

func TestMemoryChangeWithoutMatchingMemoryIsNoop(t *testing.T) {
	env := newTestEnv(t)
	syncMsg(t, env, 1, "記住 操作者喜歡美式咖啡")
	env.bridge.sent = nil
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "好的"}, nil
	}
	// Ordinary task phrasing: no approved memory is about 標題, so no
	// memory is stored or retired; the agent just handles it.
	syncMsg(t, env, 2, "把標題改成新標題")
	if env.runner.runCalls != 1 {
		t.Fatalf("agent runCalls=%d, want 1", env.runner.runCalls)
	}
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	if len(mems) != 1 || !strings.Contains(mems[0], "美式咖啡") {
		t.Fatalf("mems=%v, want only the coffee memory", mems)
	}
	list, _ := env.svc.Memory.ListFull("a1")
	for _, lt := range list {
		if lt.Status == "superseded" {
			t.Fatalf("unexpected superseded memory: %+v", lt)
		}
	}
}
