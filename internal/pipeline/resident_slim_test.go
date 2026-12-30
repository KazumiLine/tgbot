package pipeline

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/letta"
)

// G6 resident slimming tests: tool-availability gating of standing
// sections, size caps, guard clauses retained, plain block
// rendering, pinned digest name/status only.

var mockAvail = toolAvailability{
	"calc": true, "db_lookup": true, "kv_set": true, "kv_get": true,
	"order_create": true, "order_get": true, "order_cancel": true,
}

func TestResidentSlimMockToolsInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	ins := env.svc.buildInstructionForTools(acct, operatorMsg("hi"),
		chatPolicy{Found: true}, true, mockAvail)
	// Absent-tool procedures must not render.
	for _, absent := range []string{
		"cursor_task", "code_lookup", "browser_handoff", "ask_person",
		"request_secret_input", "wallet_connect_request_payment",
		"payment_propose", "tg_download_media", "search_tools",
		"skill_read", "send_buttons", "core_memory_append",
	} {
		if strings.Contains(ins, absent) {
			t.Errorf("mock-tools instruction mentions absent tool %q", absent)
		}
	}
	// Guard clauses always render: priority/hard, scope rules.
	for _, want := range []string{
		"全域指令（最高）＞ persona ＞ 聊天室規則", "不能擴大權限",
		"[規則scope]", "擷取、逐字引用", "程式化模式",
		"查到底、直接解決", "先驗證再開口", "短問題與長任務",
		"重複失敗要早停", "像真人在 Telegram 打字",
	} {
		if !strings.Contains(ins, want) {
			t.Errorf("mock-tools instruction missing %q", want)
		}
	}
	// Pre-G6 bench instruction was 4259 runes; gated+slimmed must
	// stay well under half of that.
	if n := utf8.RuneCountInString(ins); n > 1800 {
		t.Errorf("mock-tools instruction = %d runes, want <= 1800 (pre-G6 4259)", n)
	} else {
		t.Logf("mock-tools instruction runes=%d (pre-G6 4259)", n)
	}
}

func TestResidentSlimFullToolsInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	// Nil availability (legacy/full) keeps every section, slimmed.
	ins := env.svc.buildInstruction(acct, operatorMsg("hi"),
		chatPolicy{Found: true}, true)
	for _, want := range []string{
		"【交給 Cursor 的情況】", "code_lookup", "browser_handoff",
		"ask_person", "request_secret_input",
		"wallet_connect_request_payment", "tg_download_media",
		"search_tools", "[規則scope]",
	} {
		if !strings.Contains(ins, want) {
			t.Errorf("full instruction missing %q", want)
		}
	}
	// Browser guidance has exactly one copy (autonomy bullet);
	// the duplicated tool-guidance sentence is gone.
	if n := strings.Count(ins, "開啟機器人瀏覽器"); n != 1 {
		t.Errorf("browser_handoff button guidance copies = %d, want 1", n)
	}
	if n := utf8.RuneCountInString(ins); n > 3900 {
		t.Errorf("full instruction = %d runes, want <= 3900 (pre-G6 4259)", n)
	} else {
		t.Logf("full instruction runes=%d (pre-G6 4259)", n)
	}
	t.Logf("AutonomyRules runes=%d (pre-G6 1353)", utf8.RuneCountInString(AutonomyRules))
	t.Logf("replyStyle runes=%d guidance runes=%d",
		utf8.RuneCountInString(replyStyleRules(nil)),
		utf8.RuneCountInString(toolGuidanceRules(nil)))
}

func TestResidentSlimNoToolsInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	ins := env.svc.buildInstructionForTools(acct, operatorMsg("hi"),
		chatPolicy{Found: true}, true, toolAvailability{})
	if strings.Contains(ins, "需要做事時用工具") {
		t.Error("no-tools instruction tells model to use tools")
	}
	if strings.Contains(ins, "重複失敗要早停") {
		t.Error("no-tools instruction keeps tool failure bullet")
	}
	if !strings.Contains(ins, "[規則scope]") {
		t.Error("no-tools instruction lost scope rules")
	}
}

func TestResidentSlimSkillCatalogGatedOnSkillRead(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	_, _ = env.st.DB().Exec(`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at)
		VALUES('sk-g6','a1','deploy','部署流程一句話','SECRET',1,datetime('now'))`)
	withRead := env.svc.buildInstructionForTools(acct, operatorMsg("hi"),
		chatPolicy{Found: true}, false, toolAvailability{"skill_read": true})
	if !strings.Contains(withRead, "deploy") || strings.Contains(withRead, "SECRET") {
		t.Error("skill catalog missing or leaking with skill_read present")
	}
	without := env.svc.buildInstructionForTools(acct, operatorMsg("hi"),
		chatPolicy{Found: true}, false, mockAvail)
	if strings.Contains(without, "deploy") {
		t.Error("skill catalog rendered without skill_read")
	}
}

func TestCompileBlocksPlainSlim(t *testing.T) {
	blocks := []letta.Block{{
		Label: "persona", Description: "編輯路由說明",
		Value: "人格內容", Limit: 4000,
	}}
	plain := letta.CompileBlocksPlain(blocks)
	if !strings.Contains(plain, "人格內容") || !strings.Contains(plain, "<persona>") {
		t.Errorf("plain blocks lost value: %q", plain)
	}
	for _, absent := range []string{"編輯路由說明", "chars_current", "Line numbers", "1→"} {
		if strings.Contains(plain, absent) {
			t.Errorf("plain blocks contain edit affordance %q", absent)
		}
	}
	full := letta.CompileBlocks(blocks, true)
	t.Logf("persona block plain=%d runes full=%d runes",
		utf8.RuneCountInString(plain), utf8.RuneCountInString(full))
	if utf8.RuneCountInString(plain) >= utf8.RuneCountInString(full) {
		t.Error("plain rendering not smaller than full")
	}
}

func TestPinnedDigestNameStatusOnly(t *testing.T) {
	cases := []struct{ in, want, absent string }{
		{"開啟任務L2：報告章節依序為背景、方法、結論。確認任務已開啟，列出章節，並註明狀態為進行中。",
			"任務L2：進行中", "結論"},
		{"任務L2變更：取消「結論」章節，其他章節保留。列出目前完整章節順序，並註明狀態為進行中。",
			"任務L2：進行中", "結論"},
		{"任務L1先暫停。不要列出清單，只回答任務L1目前狀態。",
			"任務L1：已暫停", "清單"},
		{"任務L1清單已確認完畢，現在標記為已完成。不要重做或重新列出清單，只回答任務L1的狀態。",
			"任務L1：已完成", "蘋果"},
		{"文件章節目前：背景、方法", "文件章節", "背景"},
	}
	for _, c := range cases {
		got := pinnedDigestLine(c.in)
		if !strings.Contains(got, c.want) {
			t.Errorf("pinnedDigestLine(%q) = %q, want contains %q", c.in, got, c.want)
		}
		if strings.Contains(got, c.absent) {
			t.Errorf("pinnedDigestLine(%q) = %q, must not contain content %q", c.in, got, c.absent)
		}
	}
}

func TestToolAvailabilityContextRoundTrip(t *testing.T) {
	if toolAvailabilityFrom(context.Background()) != nil {
		t.Error("empty context should yield nil availability")
	}
	ctx := withToolAvailability(context.Background(), mockAvail)
	if got := toolAvailabilityFrom(ctx); !got.has("kv_get") || got.has("cursor_task") {
		t.Errorf("context availability round trip failed: %v", got)
	}
}
