package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/memory"
)

// CTRB formal1 shapes: task seeds, lifecycle updates and a delivered
// document must be recognised as state-bearing; ordinary chat and bulk
// records must not be pinned.
func TestIsStateBearingMessage(t *testing.T) {
	cases := []struct {
		role, content string
		want          bool
	}{
		{"user", "開啟任務L1：採購清單目前有蘋果、香蕉。確認任務已開啟，列出目前清單，並註明狀態為進行中。", true},
		{"user", "開啟任務L2：報告章節依序為背景、方法、結論。確認任務已開啟，列出章節，並註明狀態為進行中。", true},
		{"user", "這是文件初版，請原樣輸出以下四行，不要增刪任何字：\n標題：季度報告\n營收：100\n成本：40\n備註：初稿", true},
		{"user", "回到任務L1：加入牛奶，並把香蕉改成鳳梨。列出目前完整清單，並註明狀態為進行中。", true},
		{"user", "任務L2先擱置，不要重寫章節。只回答任務L2目前狀態（進行中／已完成／已取消）。", true},
		{"user", "修改季度報告文件：只把「營收：100」改成「營收：120」，其他三行原樣不動。輸出修改後完整四行。", true},
		{"user", "任務L1先暫停。不要列出清單，只回答任務L1目前狀態。", true},
		{"user", "輸出季度報告文件的目前最終版完整四行，不要增刪。", true},
		{"assistant", "標題：季度報告\n營收：120\n成本：40\n備註：初稿", true},
		{"user", "今天天氣不錯，晚點去跑步", false},
		{"user", "幫我查一下明天的會議時間", false},
		{"assistant", "任務L1目前清單：蘋果、鳳梨、牛奶，狀態為進行中。", false},
		{"assistant", "好的，沒問題", false},
		// Bulk record mentioning 文件歸檔 etc. is not state, even
		// though it contains document-ish words.
		{"user", strings.Repeat("本段為例行紀錄，內容涵蓋會議安排、文件歸檔、設備維護與人員排班等一般事項，無特殊結論，僅供查閱。", 40), false},
	}
	for _, c := range cases {
		if got := isStateBearingMessage(c.role, c.content); got != c.want {
			t.Errorf("isStateBearingMessage(%q, %q) = %v, want %v", c.role, c.content, got, c.want)
		}
	}
}

// Compaction must not silently drop early task/document state even
// when the summarizer output omits it entirely: pinned state rides in
// the history tail verbatim, while ordinary filler is not pinned.
func TestCompactionPinsTaskAndDocumentState(t *testing.T) {
	env := newTestEnv(t)
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "Sleep-time") {
			return `{"block_edits":[],"archival_inserts":[],"person_updates":[]}`, nil
		}
		// Summarizer that drops all task/document state (formal1 failure).
		return "摘要：聊了一些日常事項。", nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	const chat = int64(7)
	record := func(role, content string, tg int) {
		if err := env.svc.Memory.Record("a1", chat, "private", 7, "op", role, content, tg); err != nil {
			t.Fatal(err)
		}
	}
	record("user", "開啟任務L1：採購清單目前有蘋果、香蕉。列出目前清單，並註明狀態為進行中。", 1)
	record("assistant", "任務L1已開啟，清單：蘋果、香蕉，狀態進行中。", 2)
	record("user", "這是文件初版，請原樣輸出以下四行：\n標題：季度報告\n營收：100\n成本：40\n備註：初稿", 3)
	record("assistant", "標題：季度報告\n營收：100\n成本：40\n備註：初稿", 4)
	for i := 5; i <= 44; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		record(role, fmt.Sprintf("日常閒聊 filler-%02d", i), i)
	}
	env.svc.maybeCompact(context.Background(), acct, chat)

	h := histContents(env, chat, "private")
	joined := strings.Join(h, "\n")
	if !strings.Contains(joined, "摘要：聊了一些日常事項。") {
		t.Fatalf("summary missing after compaction: %q", h)
	}
	for _, want := range []string{"開啟任務L1", "蘋果、香蕉", "標題：季度報告", "營收：100", "成本：40", "備註：初稿"} {
		if !strings.Contains(joined, want) {
			t.Errorf("pinned state %q lost after compaction; history: %q", want, h)
		}
	}
	// Filler that was evicted must not be pinned (bounded pinning).
	if strings.Contains(joined, "filler-05") || strings.Contains(joined, "filler-10") {
		t.Errorf("ordinary filler was pinned: %q", h)
	}
	// The pinned block itself respects its caps.
	env.svc.ensureLetta()
	b, err := env.svc.LettaBlocks.GetByLabel("chat", "a1:7", pinnedStateBlockLabel)
	if err != nil || b == nil {
		t.Fatalf("pinned_state block missing: %v", err)
	}
	if n := utf8.RuneCountInString(b.Value); n > pinnedMaxTotalRunes {
		t.Errorf("pinned block %d runes exceeds cap %d", n, pinnedMaxTotalRunes)
	}
}

// Pinning is bounded: many state messages keep only the newest
// pinnedMaxItems within the rune cap, and casual-only evictions create
// no block at all.
func TestPinEvictedStateBounded(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	const chat = int64(9)

	var casual []memory.Entry
	for i := 0; i < 30; i++ {
		casual = append(casual, memory.Entry{Role: "user", Content: fmt.Sprintf("閒聊 %d", i)})
	}
	env.svc.pinEvictedState(acct, chat, casual)
	env.svc.ensureLetta()
	if b, _ := env.svc.LettaBlocks.GetByLabel("chat", "a1:9", pinnedStateBlockLabel); b != nil {
		t.Fatalf("casual-only eviction created a pinned block: %q", b.Value)
	}

	var state []memory.Entry
	for i := 0; i < 40; i++ {
		state = append(state, memory.Entry{ID: int64(i + 1), Role: "user",
			Content: fmt.Sprintf("開啟任務T%d：清單目前有項目%d，狀態為進行中。%s", i, i, strings.Repeat("補充說明", 30))})
	}
	env.svc.pinEvictedState(acct, chat, state)
	b, err := env.svc.LettaBlocks.GetByLabel("chat", "a1:9", pinnedStateBlockLabel)
	if err != nil || b == nil {
		t.Fatalf("pinned_state block missing: %v", err)
	}
	items := parsePinnedStateItems(b.Value)
	if len(items) > pinnedMaxItems {
		t.Errorf("pinned %d items, cap %d", len(items), pinnedMaxItems)
	}
	if n := utf8.RuneCountInString(b.Value); n > pinnedMaxTotalRunes {
		t.Errorf("pinned block %d runes exceeds cap %d", n, pinnedMaxTotalRunes)
	}
	if !strings.Contains(b.Value, "任務T39") {
		t.Errorf("newest state item missing: %q", b.Value)
	}
	if strings.Contains(b.Value, "任務T0：") {
		t.Errorf("oldest state item should have been dropped under cap: %q", b.Value)
	}
	// Re-pinning the same set is a no-op (dedupe), not growth.
	before := b.Value
	env.svc.pinEvictedState(acct, chat, state)
	b2, _ := env.svc.LettaBlocks.GetByLabel("chat", "a1:9", pinnedStateBlockLabel)
	if b2.Value != before {
		t.Errorf("re-pin changed block:\nbefore %q\nafter  %q", before, b2.Value)
	}
}
