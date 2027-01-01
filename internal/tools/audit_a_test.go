package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

// --- helpers ---

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func specByName(t *testing.T, name string) Spec {
	t.Helper()
	for _, s := range Catalog() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("spec %s not in catalog", name)
	return Spec{}
}

func toolNames(t *testing.T, d *Deps, tc core.ToolContext, query string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, bt := range BuildToolsForQuery(d, tc, query) {
		info, err := bt.Info(context.Background())
		if err != nil {
			t.Fatalf("tool Info: %v", err)
		}
		names[info.Name] = true
	}
	return names
}

type fakeBridge struct{ sentPhoto string }

func (f *fakeBridge) AccountID() string { return "acct1" }
func (f *fakeBridge) Connected() bool   { return true }
func (f *fakeBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	return 1, nil
}
func (f *fakeBridge) EditText(ctx context.Context, chatID int64, msgID int, text string) error {
	return nil
}
func (f *fakeBridge) DeleteMessages(ctx context.Context, chatID int64, msgIDs []int) error {
	return nil
}
func (f *fakeBridge) React(ctx context.Context, chatID int64, msgID int, emoji string) error {
	return nil
}
func (f *fakeBridge) SendTyping(ctx context.Context, chatID int64) error { return nil }
func (f *fakeBridge) SendPhoto(ctx context.Context, chatID int64, path, caption string) error {
	f.sentPhoto = path
	return nil
}
func (f *fakeBridge) SendDocument(ctx context.Context, chatID int64, path, caption string) error {
	return nil
}
func (f *fakeBridge) Dialogs(ctx context.Context, limit int) ([]core.Dialog, error) {
	return nil, nil
}
func (f *fakeBridge) History(ctx context.Context, chatID int64, limit int) ([]core.HistoryMessage, error) {
	return []core.HistoryMessage{{MsgID: 1, Text: "hi"}}, nil
}
func (f *fakeBridge) Search(ctx context.Context, chatID int64, query string, limit int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) GlobalSearch(ctx context.Context, query string, limit int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) JoinChat(ctx context.Context, link string) error   { return nil }
func (f *fakeBridge) LeaveChat(ctx context.Context, chatID int64) error { return nil }
func (f *fakeBridge) KickUser(ctx context.Context, chatID, userID int64, ban bool) error {
	return nil
}
func (f *fakeBridge) PinMessage(ctx context.Context, chatID int64, msgID int) error { return nil }
func (f *fakeBridge) SendPoll(ctx context.Context, chatID int64, question string, options []string) error {
	return nil
}
func (f *fakeBridge) DownloadMedia(ctx context.Context, chatID int64, msgID int) (*core.DownloadedMedia, error) {
	return nil, nil
}
func (f *fakeBridge) UpdateProfile(ctx context.Context, firstName, lastName, bio string) error {
	return nil
}
func (f *fakeBridge) Stop() {}

var operatorTC = core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true, RunID: "run1"}

// --- 1. sensitive paths ---

func TestIsSensitivePath(t *testing.T) {
	dataDir := filepath.Join(string(filepath.Separator), "srv", "tgagent", "data")
	cases := []struct {
		path string
		want bool
	}{
		{filepath.Join(dataDir, "master.key"), true},
		{filepath.Join(dataDir, "anything.txt"), true}, // whole data dir
		{dataDir, true},
		{"data/master.key", true}, // fragment rule without DataDir match
		{"/home/u/data/admin-credentials.txt", true},
		{"/home/u/admin-credentials.txt", true},
		{"/home/u/.ssh/id_rsa", true},
		{"/home/u/.ssh/known_hosts", true},
		{"/home/u/cert.pem", true},
		{"/home/u/signing.key", true},
		{"/home/u/project/.env", true},
		{"/home/u/project/.env.local", true},
		{"/home/u/project/prod.env", true},
		{"/home/u/wallet-privkey.txt", true},
		{"/home/u/mnemonic-backup.txt", true},
		{"/home/u/credentials.json", true},
		{"/home/u/tgagent.db", true},
		{"/home/u/tgagent.db-wal", true},
		{"/home/u/tgagent.db-shm", true},
		{"/home/u/x.sqlite", true},
		{"/home/u/x.sqlite3", true},
		{"/home/u/workspace/readme.md", false},
		{"/home/u/workspace/data/report.csv", false},
		{"/home/u/workspace/keyboard.txt", false},
		{"notes.txt", false},
	}
	for _, c := range cases {
		if got := IsSensitivePath(c.path, dataDir); got != c.want {
			t.Errorf("IsSensitivePath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
	// Without DataDir, fragment rules still block the crown jewels.
	if !IsSensitivePath("/x/data/master.key", "") {
		t.Error("data/master.key fragment not blocked without DataDir")
	}
}

func TestFileToolsBlockSensitive(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	workspace := filepath.Join(dataDir, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink inside workspace pointing at the master key, and a
	// symlinked dir into data/.
	if err := os.Symlink(filepath.Join(dataDir, "master.key"), filepath.Join(workspace, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataDir, filepath.Join(workspace, "dlink")); err != nil {
		t.Fatal(err)
	}
	d := &Deps{Workspace: workspace, DataDir: dataDir, Bridge: &fakeBridge{}}
	ctx := context.Background()
	// Operator + FullAccess is still blocked.
	for _, tc := range []struct{ tool, args string }{
		{"file_read", `{"path":"../master.key"}`},
		{"file_read", `{"path":"link.txt"}`},
		{"file_read", fmt.Sprintf(`{"path":%q}`, filepath.Join(dataDir, "master.key"))},
		{"file_list", `{"path":".."}`},
		{"file_list", `{"path":"dlink"}`},
		{"file_write", `{"path":"dlink/new/sub.txt","content":"x"}`},
		{"file_write", `{"path":".env","content":"x"}`},
		{"tg_send_photo", `{"chat_id":1,"path":"../master.key"}`},
		{"tg_send_document", `{"chat_id":1,"path":"../tgagent.db"}`},
		{"browser_navigate", fmt.Sprintf(`{"url":"file://%s"}`, filepath.Join(dataDir, "master.key"))},
		{"cursor_task", fmt.Sprintf(`{"workspace":%q,"prompt":"x"}`, dataDir)},
	} {
		_, err := Execute(ctx, d, operatorTC, specByName(t, tc.tool), json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), "敏感路徑封鎖") {
			t.Errorf("%s %s: err=%v, want sensitive-path block", tc.tool, tc.args, err)
		}
	}
	// Normal workspace file still works (relative to Workspace).
	out, err := Execute(ctx, d, operatorTC, specByName(t, "file_read"), json.RawMessage(`{"path":"ok.txt"}`))
	if err != nil || out != "hello" {
		t.Errorf("file_read ok.txt = %q, %v", out, err)
	}
}

func TestClassifyBashSensitiveWords(t *testing.T) {
	for _, cmd := range []string{
		"cat data/master.key", "cat ../admin-credentials.txt", "cat .env",
		"cat ~/.ssh/config", "openssl x509 -in cert.pem", "cat signing.key",
		"sqlite3 tgagent.db 'select 1'", "cat credentials.json",
		"grep mnemonic notes.txt", "cat wallet-privkey.bak", "ls x.db-wal",
		"cat ../*.key", "cat ../*.db",
	} {
		if risk, _ := ClassifyBash(cmd); risk != RiskBlocked {
			t.Errorf("ClassifyBash(%q) = %v, want blocked", cmd, risk)
		}
	}
	for _, cmd := range []string{"ls -la", "git status", "cat readme.md", "echo keyboard"} {
		if risk, _ := ClassifyBash(cmd); risk != RiskOK {
			t.Errorf("ClassifyBash(%q) = %v, want OK", cmd, risk)
		}
	}
}

// --- 2. audit-first + initiator normalization ---

func TestAuditFirstAndInitiator(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st}
	var statusDuring string
	spec := Spec{Name: "probe", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		_ = st.DB().QueryRow(`SELECT status FROM audit_logs ORDER BY id DESC LIMIT 1`).Scan(&statusDuring)
		return "done-out", nil
	}}
	out, err := Execute(context.Background(), d, operatorTC, spec, json.RawMessage(`{"a":1}`))
	if err != nil || out != "done-out" {
		t.Fatalf("execute: %q %v", out, err)
	}
	if statusDuring != "intent" {
		t.Errorf("audit status during run = %q, want intent (audit-first)", statusDuring)
	}
	var initiator, status, result string
	if err := st.DB().QueryRow(`SELECT initiator,status,result FROM audit_logs ORDER BY id DESC LIMIT 1`).
		Scan(&initiator, &status, &result); err != nil {
		t.Fatal(err)
	}
	if initiator != "person" || status != "done" || result != "done-out" {
		t.Errorf("audit row = %q/%q/%q, want person/done/done-out", initiator, status, result)
	}
	// Rejected path also intent+finish with error status.
	blocked := Spec{Name: "hosty", Category: CatHost, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		t.Error("blocked tool ran")
		return "", nil
	}}
	member := core.ToolContext{AccountID: "acct1", Initiator: "member", RunID: "r2"}
	if _, err := Execute(context.Background(), d, member, blocked, json.RawMessage(`{}`)); err == nil {
		t.Fatal("member host tool should be rejected")
	}
	if err := st.DB().QueryRow(`SELECT initiator,status,error FROM audit_logs ORDER BY id DESC LIMIT 1`).
		Scan(&initiator, &status, &result); err != nil {
		t.Fatal(err)
	}
	if initiator != "person" || status != "error" || !strings.Contains(result, "full-access") {
		t.Errorf("rejected audit = %q/%q/%q", initiator, status, result)
	}
	// Normalization table.
	for in, want := range map[string]string{
		"operator": "person", "member": "person", "routine": "routine",
		"proactive": "proactive", "heartbeat": "heartbeat", "handoff": "handoff",
		"memory": "memory", "deployment": "deployment", "": "unknown", "system": "unknown",
	} {
		if got := normalizeInitiator(in); got != want {
			t.Errorf("normalizeInitiator(%q)=%q want %q", in, got, want)
		}
	}
}

// --- 3. loop detection ---

func TestLoopDetection(t *testing.T) {
	d := &Deps{}
	var calls atomic.Int32
	spec := Spec{Name: "same", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		calls.Add(1)
		return "same-result", nil
	}}
	tc := core.ToolContext{AccountID: "a", Initiator: "member", RunID: "run-A"}
	ctx := context.Background()
	out, err := Execute(ctx, d, tc, spec, json.RawMessage(`{"x":1}`))
	if err != nil || strings.Contains(out, "重複呼叫警告") {
		t.Fatalf("1st: %q %v", out, err)
	}
	out, err = Execute(ctx, d, tc, spec, json.RawMessage(`{"x":1}`))
	if err != nil || !strings.Contains(out, "重複呼叫警告") {
		t.Fatalf("2nd should warn: %q %v", out, err)
	}
	_, err = Execute(ctx, d, tc, spec, json.RawMessage(`{"x":1}`))
	if err == nil || !strings.Contains(err.Error(), "用現有資料作答") {
		t.Fatalf("3rd should be refused: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("tool executed %d times, want 2", calls.Load())
	}
	// Different RunID unaffected; different args unaffected.
	tc2 := tc
	tc2.RunID = "run-B"
	if _, err := Execute(ctx, d, tc2, spec, json.RawMessage(`{"x":1}`)); err != nil {
		t.Fatalf("other run blocked: %v", err)
	}
	if _, err := Execute(ctx, d, tc, spec, json.RawMessage(`{"x":2}`)); err != nil {
		t.Fatalf("other args blocked: %v", err)
	}
	// Changing results never trigger the block.
	var n atomic.Int32
	changing := Spec{Name: "changing", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return fmt.Sprintf("v%d", n.Add(1)), nil
	}}
	for i := 0; i < 4; i++ {
		if _, err := Execute(ctx, d, tc, changing, json.RawMessage(`{}`)); err != nil {
			t.Fatalf("changing result call %d blocked: %v", i, err)
		}
	}
}

// --- 4. skills / search_tools / narrowing / call_tool ---

func TestSkillReadAndSearchAndNarrowing(t *testing.T) {
	st := testStore(t)
	_, err := st.DB().Exec(`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at)
		VALUES('s1','acct1','deploy','d','FULL SKILL TEXT',1,?),('s2','acct1','off','d','hidden',0,?)`,
		store.Now(), store.Now())
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Store: st, ToolThreshold: 12}
	ctx := context.Background()
	out, err := Execute(ctx, d, operatorTC, specByName(t, "skill_read"), json.RawMessage(`{"name":"deploy"}`))
	if err != nil || out != "FULL SKILL TEXT" {
		t.Fatalf("skill_read = %q %v", out, err)
	}
	if _, err := Execute(ctx, d, operatorTC, specByName(t, "skill_read"), json.RawMessage(`{"name":"off"}`)); err == nil {
		t.Fatal("disabled skill should error")
	}
	// Narrowing: threshold 11 (core tools incl. send_buttons + call_tool + room for one pick), query picks bash via keywords.
	names := toolNames(t, d, operatorTC, "run a bash command on the host")
	for _, want := range []string{"search_tools", "skill_read", "request_secret_input", "memory_search",
		"web_search", "web_fetch", "tg_history", "tg_search", "call_tool", "bash"} {
		if !names[want] {
			t.Errorf("narrowed set missing %s (have %v)", want, names)
		}
	}
	if names["wallet_list"] {
		t.Errorf("narrowed set should not load everything: %v", names)
	}
	// Full-access runs always load bash, cursor_task and core browser tools.
	for _, want := range fullAccessCoreToolNames {
		if !names[want] {
			t.Errorf("full-access narrowed set missing %s (have %v)", want, names)
		}
	}
	// search_tools finds an unloaded tool with its schema.
	out, err = Execute(ctx, d, operatorTC, specByName(t, "search_tools"), json.RawMessage(`{"query":"wallet balances"}`))
	if err != nil || !strings.Contains(out, "wallet_balances") || !strings.Contains(out, "wallet_id") {
		t.Fatalf("search_tools = %q %v", out, err)
	}
	// Selector injection overrides keyword matching.
	d2 := &Deps{Store: st, ToolThreshold: 12,
		ToolSelector: func(query string, catalog []Spec) []string { return []string{"cursor_task"} }}
	names = toolNames(t, d2, operatorTC, "anything")
	if !names["cursor_task"] || !names["bash"] {
		t.Errorf("selector narrowing wrong: %v", names)
	}
	if names["wallet_list"] {
		t.Errorf("selector narrowing loaded unselected wallet_list: %v", names)
	}
	// Above threshold with no query: core+call_tool only.
	d3 := &Deps{Store: st} // default threshold 40; catalog is 42 builtins
	names = toolNames(t, d3, operatorTC, "")
	if !names["call_tool"] || !names["bash"] || !names["cursor_task"] {
		t.Errorf("default-threshold narrowing wrong: %v", names)
	}
	// Without full access the extra core tools are not force-loaded.
	member := core.ToolContext{AccountID: "acct1", Initiator: "member"}
	names = toolNames(t, d3, member, "")
	if names["bash"] || names["cursor_task"] || names["browser_navigate"] {
		t.Errorf("non-full-access run must not get full-access core tools: %v", names)
	}
	// Below threshold: everything visible loads.
	d4 := &Deps{Store: st, ToolThreshold: 1000}
	names = toolNames(t, d4, operatorTC, "")
	if !names["bash"] || !names["wallet_list"] || !names["message_bot"] {
		t.Errorf("under-threshold should load all: %v", names)
	}
}

type fakeWallet struct{}

func (fakeWallet) ListWalletsJSON() (string, error) { return `[{"id":"w1"}]`, nil }
func (fakeWallet) BalancesJSON(ctx context.Context, walletID string) (string, error) {
	return `{"balance":"1"}`, nil
}
func (fakeWallet) ProposeJSON(ctx context.Context, walletID, asset, to, amount, initiator string, chatID int64, taskID string) (string, error) {
	return `{}`, nil
}

func TestCallToolDeferred(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st, Wallet: fakeWallet{}, ToolThreshold: 10}
	toolNames(t, d, operatorTC, "hello") // narrow: wallet_list not loaded
	ctx := context.Background()
	out, err := Execute(ctx, d, operatorTC, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"wallet_list","arguments":{}}`))
	if err != nil || !strings.Contains(out, "w1") {
		t.Fatalf("call_tool wallet_list = %q %v", out, err)
	}
	// Both layers audited.
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool IN ('call_tool','wallet_list') AND status='done'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("audit rows for call_tool+inner = %d, want 2", n)
	}
	if _, err := Execute(ctx, d, operatorTC, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"nope","arguments":{}}`)); err == nil {
		t.Fatal("call_tool unknown tool should error")
	}
	if _, err := Execute(ctx, d, operatorTC, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"call_tool","arguments":{}}`)); err == nil {
		t.Fatal("call_tool self-call should error")
	}
	// Deferred write tool still gated for a member without full access.
	member := core.ToolContext{AccountID: "acct1", Initiator: "member", RunID: "m1"}
	dm := &Deps{Store: st, Wallet: fakeWallet{}}
	toolNames(t, dm, member, "")
	if _, err := Execute(ctx, dm, member, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"wallet_list","arguments":{}}`)); err == nil {
		t.Fatal("member call_tool to wallet_list should be gated")
	}
}

func TestMCPNarrowingAndCallTool(t *testing.T) {
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("python3 not available for fake MCP server")
	}
	st := testStore(t)
	script := filepath.Join(t.TempDir(), "mcp.py")
	code := `
import sys, json
for line in sys.stdin:
    req = json.loads(line)
    method = req.get("method")
    if "id" not in req:
        continue
    if method == "initialize":
        result = {"protocolVersion": "2025-03-26", "capabilities": {}, "serverInfo": {"name": "fake", "version": "1"}}
    elif method == "tools/list":
        result = {"tools": [{"name": "echo_thing", "description": "Echo a thing back",
                             "inputSchema": {"type": "object", "properties": {"text": {"type": "string"}}}}]}
    elif method == "tools/call":
        result = {"content": [{"type": "text", "text": "echo:" + req["params"]["arguments"].get("text", "")}]}
    else:
        result = {}
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(script, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := st.DB().Exec(`INSERT INTO mcp_servers(id,account_id,name,transport,command,args,url,enabled,created_at)
		VALUES('mcp1','acct1','fake','stdio','python3',?,'',1,?)`, script, store.Now())
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Store: st, ToolThreshold: 11}
	names := toolNames(t, d, operatorTC, "hello")
	if names["mcp_fake_echo_thing"] {
		t.Fatal("MCP tool should be narrowed out, not loaded")
	}
	ctx := context.Background()
	out, err := Execute(ctx, d, operatorTC, specByName(t, "search_tools"), json.RawMessage(`{"query":"echo thing"}`))
	if err != nil || !strings.Contains(out, "mcp_fake_echo_thing") {
		t.Fatalf("search_tools MCP = %q %v", out, err)
	}
	out, err = Execute(ctx, d, operatorTC, specByName(t, "call_tool"),
		json.RawMessage(`{"name":"mcp_fake_echo_thing","arguments":{"text":"hi"}}`))
	if err != nil || out != "echo:hi" {
		t.Fatalf("call_tool MCP = %q %v", out, err)
	}
}

// --- 5. ask_person ---

func TestAskPerson(t *testing.T) {
	st := testStore(t)
	var notified string
	d := &Deps{Store: st, askPoll: 10 * time.Millisecond,
		NotifyOperator: func(ctx context.Context, accountID, text string) error {
			notified = text
			id := latestAskID(st)
			go func() {
				time.Sleep(50 * time.Millisecond)
				_, _ = st.DB().Exec(`UPDATE approvals SET answer=?,status='answered' WHERE id=?`, "用方案 B", id)
			}()
			return nil
		}}
	out, err := Execute(context.Background(), d, operatorTC, specByName(t, "ask_person"),
		json.RawMessage(`{"question":"用哪個方案?","timeout_seconds":5}`))
	if err != nil || out != "用方案 B" {
		t.Fatalf("ask_person = %q %v", out, err)
	}
	if notified != "用哪個方案?" {
		t.Errorf("operator message should be the plain question, got %q", notified)
	}
	var kind string
	if err := st.DB().QueryRow(`SELECT kind FROM approvals ORDER BY created_at DESC LIMIT 1`).Scan(&kind); err != nil || kind != "ask_person" {
		t.Errorf("approval kind = %q %v", kind, err)
	}
	// Deny path.
	d.NotifyOperator = func(ctx context.Context, accountID, text string) error {
		id := latestAskID(st)
		_, _ = st.DB().Exec(`UPDATE approvals SET status='rejected' WHERE id=?`, id)
		return nil
	}
	tc := operatorTC
	tc.RunID = "ask2"
	if _, err := Execute(context.Background(), d, tc, specByName(t, "ask_person"),
		json.RawMessage(`{"question":"可以嗎?"}`)); err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("ask_person deny err = %v", err)
	}
	// Timeout path + status becomes expired.
	d.NotifyOperator = func(ctx context.Context, accountID, text string) error { return nil }
	tc.RunID = "ask3"
	if _, err := Execute(context.Background(), d, tc, specByName(t, "ask_person"),
		json.RawMessage(`{"question":"在嗎?","timeout_seconds":1}`)); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("ask_person timeout err = %v", err)
	}
	var status string
	if err := st.DB().QueryRow(`SELECT status FROM approvals WHERE payload='在嗎?'`).Scan(&status); err != nil || status != "expired" {
		t.Errorf("timeout approval status = %q %v", status, err)
	}
	// Timeout cap 1800 reflected in expires_at.
	d.NotifyOperator = func(ctx context.Context, accountID, text string) error {
		id := latestAskID(st)
		_, _ = st.DB().Exec(`UPDATE approvals SET answer='ok' WHERE id=?`, id)
		return nil
	}
	tc.RunID = "ask4"
	if _, err := Execute(context.Background(), d, tc, specByName(t, "ask_person"),
		json.RawMessage(`{"question":"cap?","timeout_seconds":99999}`)); err != nil {
		t.Fatal(err)
	}
	var expires string
	if err := st.DB().QueryRow(`SELECT expires_at FROM approvals WHERE payload='cap?'`).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	exp, _ := time.Parse(time.RFC3339, expires)
	if until := time.Until(exp); until > 1800*time.Second || until < 1700*time.Second {
		t.Errorf("expires_at in %v, want ~1800s cap", until)
	}
}

// --- 6. proactive read-only + heartbeat privilege removal ---

func latestAskID(st *store.Store) string {
	var id string
	_ = st.DB().QueryRow(`SELECT id FROM approvals WHERE kind='ask_person' ORDER BY rowid DESC LIMIT 1`).Scan(&id)
	return id
}

func TestReadOnlyMarkingAndGate(t *testing.T) {
	wantRO := map[string]bool{
		"web_fetch": true, "web_search": true, "tg_dialogs": true, "tg_history": true,
		"tg_search": true, "memory_search": true, "skill_read": true, "search_tools": true,
		"wallet_list": true, "wallet_balances": true, "schedule_list": true,
		"wallet_connect_status": true, "wallet_connect_list": true,
		"tool_result_read": true, "code_lookup": true,
		"person_get": true, "person_list": true, "vault_list": true,
		"archival_memory_search": true, "task_status": true, "history_search": true, "open_files": true, "grep_files": true, "semantic_search_files": true,
	}
	for _, s := range Catalog() {
		if s.ReadOnly != wantRO[s.Name] {
			t.Errorf("spec %s ReadOnly=%v want %v", s.Name, s.ReadOnly, wantRO[s.Name])
		}
	}
	st := testStore(t)
	d := &Deps{Store: st, Bridge: &fakeBridge{}, Wallet: fakeWallet{}}
	proactive := core.ToolContext{AccountID: "acct1", Initiator: "proactive", ReadOnly: true, RunID: "p1"}
	names := toolNames(t, d, proactive, "")
	for _, want := range []string{"tg_history", "wallet_list", "web_fetch", "search_tools", "skill_read"} {
		if !names[want] {
			t.Errorf("proactive tools missing %s", want)
		}
	}
	for _, banned := range []string{"bash", "tg_send_message", "ask_person", "call_tool", "message_bot", "file_read"} {
		if names[banned] {
			t.Errorf("proactive tools must not include %s", banned)
		}
	}
	ctx := context.Background()
	// Execute blocks writes even with FullAccess.
	proFull := proactive
	proFull.FullAccess = true
	if _, err := Execute(ctx, d, proFull, specByName(t, "bash"),
		json.RawMessage(`{"command":"ls"}`)); err == nil || !strings.Contains(err.Error(), "not read-only") {
		t.Fatalf("proactive bash err = %v", err)
	}
	// Read-only telegram tool works without full access.
	out, err := Execute(ctx, d, proactive, specByName(t, "tg_history"), json.RawMessage(`{"chat_id":1}`))
	if err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("proactive tg_history = %q %v", out, err)
	}
	// Heartbeat has no gateway privilege anymore.
	heartbeat := core.ToolContext{AccountID: "acct1", Initiator: "heartbeat", RunID: "h1"}
	if _, err := Execute(ctx, d, heartbeat, specByName(t, "bash"),
		json.RawMessage(`{"command":"ls"}`)); err == nil || !strings.Contains(err.Error(), "full-access") {
		t.Fatalf("heartbeat bash without FullAccess err = %v", err)
	}
	heartbeat.FullAccess = true
	heartbeat.RunID = "h2"
	if _, err := Execute(ctx, d, heartbeat, specByName(t, "bash"),
		json.RawMessage(`{"command":"echo ok"}`)); err != nil {
		t.Fatalf("heartbeat bash with FullAccess: %v", err)
	}
	names = toolNames(t, d, core.ToolContext{AccountID: "acct1", Initiator: "heartbeat"}, "")
	if names["bash"] {
		t.Error("heartbeat BuildTools must not include host tools without FullAccess")
	}
}

// --- 7. observation masking ---

func TestObservationMasking(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st}
	long := strings.Repeat("x", 9000)
	spec := Spec{Name: "longy", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return long, nil
	}}
	out, err := Execute(context.Background(), d, operatorTC, spec, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`result_id=(\d+)`).FindStringSubmatch(out)
	if m == nil || len(out) > 4500 || !strings.Contains(out, "tool_result_read") {
		t.Fatalf("masked output wrong: len=%d tail=%q", len(out), out[len(out)-120:])
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	back, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf(`{"result_id":%d}`, id)))
	if err != nil || !strings.HasPrefix(back, long[:4000]) || !strings.Contains(back, "offset=4000") {
		t.Fatalf("tool_result_read default page wrong: len=%d err=%v", len(back), err)
	}
	backFull, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf(`{"result_id":%d,"limit":9000}`, id)))
	if err != nil || backFull != long {
		t.Fatalf("tool_result_read full limit len=%d err=%v, want %d", len(backFull), err, len(long))
	}
	// Cross-account read blocked.
	other := operatorTC
	other.AccountID = "acct2"
	other.RunID = "other"
	if _, err := Execute(context.Background(), d, other, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf(`{"result_id":%d}`, id))); err == nil {
		t.Fatal("cross-account tool_result_read should fail")
	}
	// Short results are not masked / not stored.
	short := Spec{Name: "shorty", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return "tiny", nil
	}}
	out, err = Execute(context.Background(), d, operatorTC, short, json.RawMessage(`{}`))
	if err != nil || out != "tiny" {
		t.Fatalf("short result = %q %v", out, err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM tool_results`).Scan(&n); err != nil || n != 1 {
		t.Errorf("tool_results rows = %d %v, want 1", n, err)
	}
}

// --- 8. handoff ---

func TestMessageBotHandoff(t *testing.T) {
	st := testStore(t)
	now := store.Now()
	for _, id := range []string{"acct1", "acct2"} {
		if _, err := st.DB().Exec(`INSERT INTO accounts(id,created_at,updated_at) VALUES(?,?,?)`, id, now, now); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	spec := specByName(t, "message_bot")
	args := func(task string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(
			`{"to_account_id":"acct2","task":%q,"bounds":"read only","expected_answer":"short"}`, task))
	}
	// No executor wired.
	d := &Deps{Store: st}
	if _, err := Execute(ctx, d, operatorTC, spec, args("t0")); err == nil ||
		!strings.Contains(err.Error(), "not wired") {
		t.Fatalf("no-executor err = %v", err)
	}
	var gotBounds, gotExpected string
	d.Handoff = func(ctx context.Context, tc core.ToolContext, to, task, bounds, expected string) (string, error) {
		gotBounds, gotExpected = bounds, expected
		return "answer:" + task, nil
	}
	// No grant yet.
	if _, err := Execute(ctx, d, operatorTC, spec, args("t1")); err == nil ||
		!strings.Contains(err.Error(), "no handoff grant") {
		t.Fatalf("no-grant err = %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO handoff_grants(id,from_account_id,to_account_id,enabled,created_at)
		VALUES('g1','acct1','acct2',1,?)`, now); err != nil {
		t.Fatal(err)
	}
	// Unknown target.
	if _, err := Execute(ctx, d, operatorTC, spec,
		json.RawMessage(`{"to_account_id":"ghost","task":"x"}`)); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("ghost target err = %v", err)
	}
	// Happy path (vary task to avoid loop detection).
	for i := 0; i < 5; i++ {
		out, err := Execute(ctx, d, operatorTC, spec, args(fmt.Sprintf("task-%d", i)))
		if err != nil || out != fmt.Sprintf("answer:task-%d", i) {
			t.Fatalf("handoff %d = %q %v", i, out, err)
		}
	}
	if gotBounds != "read only" || gotExpected != "short" {
		t.Errorf("bounds/expected not passed: %q %q", gotBounds, gotExpected)
	}
	// 6th in same run exceeds quota.
	if _, err := Execute(ctx, d, operatorTC, spec, args("task-6")); err == nil ||
		!strings.Contains(err.Error(), "per-run handoff limit") {
		t.Fatalf("quota err = %v", err)
	}
	// Depth limit.
	d2 := &Deps{Store: st, Handoff: d.Handoff, HandoffDepth: 3}
	tc := operatorTC
	tc.RunID = "deep"
	if _, err := Execute(ctx, d2, tc, spec, args("deep")); err == nil ||
		!strings.Contains(err.Error(), "depth limit") {
		t.Fatalf("depth err = %v", err)
	}
	// Audited through gateway.
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='message_bot' AND status='done'`).Scan(&n); err != nil || n != 5 {
		t.Errorf("message_bot audit done rows = %d %v, want 5", n, err)
	}
}

// --- store contract: migration + audit intent/finish + new tables ---

func TestStoreMigrationAndAuditContract(t *testing.T) {
	// Pre-existing DB with the OLD schema (no status/answer/budget).
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE accounts(id TEXT PRIMARY KEY, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE audit_logs(id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL DEFAULT '',
 initiator TEXT NOT NULL DEFAULT '', tool TEXT NOT NULL, args TEXT NOT NULL DEFAULT '',
 result TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE approvals(id TEXT PRIMARY KEY, kind TEXT NOT NULL, ref_id TEXT NOT NULL DEFAULT '',
 payload TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending',
 created_at TEXT NOT NULL, expires_at TEXT NOT NULL DEFAULT '');
INSERT INTO accounts(id,created_at,updated_at) VALUES('a1','t','t');
INSERT INTO audit_logs(tool,created_at) VALUES('old-tool','t');`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Migrated columns + defaults.
	var budget, autoBio int
	if err := st.DB().QueryRow(`SELECT daily_token_budget,auto_bio FROM accounts WHERE id='a1'`).
		Scan(&budget, &autoBio); err != nil || budget != 0 || autoBio != 0 {
		t.Errorf("accounts defaults = %d/%d %v", budget, autoBio, err)
	}
	var status string
	if err := st.DB().QueryRow(`SELECT status FROM audit_logs WHERE tool='old-tool'`).Scan(&status); err != nil || status != "done" {
		t.Errorf("old audit status = %q %v", status, err)
	}
	// New tables exist with contract columns.
	for _, table := range []string{"approval_grants", "handoff_grants", "tool_results"} {
		var name string
		if err := st.DB().QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).
			Scan(&name); err != nil {
			t.Errorf("table %s missing: %v", table, err)
		}
	}
	if _, err := st.DB().Exec(`INSERT INTO approval_grants(id,account_id,kind,scope,chat_id,pattern,created_at)
		VALUES('g','a1','sudo','chat',42,'sudo systemctl *',?)`, store.Now()); err != nil {
		t.Errorf("approval_grants insert: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE approvals SET answer='x' WHERE 0`); err != nil {
		t.Errorf("approvals.answer missing: %v", err)
	}
	// AuditIntent -> intent; AuditFinish -> done / error; Audit -> done.
	id := st.AuditIntent("a1", "person", "bash", `{"command":"ls"}`)
	if id == 0 {
		t.Fatal("AuditIntent returned 0")
	}
	if err := st.DB().QueryRow(`SELECT status FROM audit_logs WHERE id=?`, id).Scan(&status); err != nil || status != "intent" {
		t.Errorf("intent status = %q %v", status, err)
	}
	st.AuditFinish(id, "out", "")
	if err := st.DB().QueryRow(`SELECT status FROM audit_logs WHERE id=?`, id).Scan(&status); err != nil || status != "done" {
		t.Errorf("finish status = %q %v", status, err)
	}
	id2 := st.AuditIntent("a1", "routine", "bash", `{}`)
	st.AuditFinish(id2, "", "boom")
	var errText string
	if err := st.DB().QueryRow(`SELECT status,error FROM audit_logs WHERE id=?`, id2).Scan(&status, &errText); err != nil || status != "error" || errText != "boom" {
		t.Errorf("finish-error = %q/%q %v", status, errText, err)
	}
	st.Audit("a1", "person", "bash", `{}`, "out", "")
	if err := st.DB().QueryRow(`SELECT status FROM audit_logs ORDER BY id DESC LIMIT 1`).Scan(&status); err != nil || status != "done" {
		t.Errorf("Audit() status = %q %v, want done", status, err)
	}
	// Reopen: migration idempotent.
	st.Close()
	st2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen after migration: %v", err)
	}
	st2.Close()
}
