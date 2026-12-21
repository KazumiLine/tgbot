package inlinebot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tgagent/internal/core"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

type fakeBotAPI struct {
	mu       sync.Mutex
	calls    map[string][]map[string]any
	updates  []map[string]any // queued updates delivered once
	tokens   map[string]int
	sendFail bool
}

func (f *fakeBotAPI) record(method string, body map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string][]map[string]any{}
	}
	f.calls[method] = append(f.calls[method], body)
}

func (f *fakeBotAPI) callsOf(method string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.calls[method]...)
}

func (f *fakeBotAPI) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[method])
}

func (f *fakeBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "bot") {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(parts[0], "bot")
	method := parts[1]
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.record(method, body)
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "getMe":
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"id": 1, "is_bot": true, "username": "helper_bot"}})
	case "sendMessage":
		f.mu.Lock()
		fail := f.sendFail
		f.mu.Unlock()
		if fail {
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 403, "description": "Forbidden: bot can't initiate conversation with a user"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 4242}})
	case "answerInlineQuery":
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
	case "getUpdates":
		f.mu.Lock()
		ups := f.updates
		f.updates = nil
		f.tokens[token]++
		f.mu.Unlock()
		if len(ups) == 0 {
			// emulate a short long-poll
			time.Sleep(30 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": ups})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
	}
}

func newEnv(t *testing.T) (*Service, *store.Store, *secrets.Box, *fakeBotAPI, *httptest.Server) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	fake := &fakeBotAPI{tokens: map[string]int{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	svc := New(st, sec, nil)
	svc.BaseURL = srv.URL
	svc.PollTimeout = 1
	return svc, st, sec, fake, srv
}

func setToken(t *testing.T, st *store.Store, sec *secrets.Box, tok string) {
	t.Helper()
	if tok == "" {
		_ = st.SetSetting(SettingKey, "")
		return
	}
	enc, err := sec.EncryptString(tok)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetSetting(SettingKey, enc)
}

func TestSendButtonsFormatsKeyboardAndStoresCallbacks(t *testing.T) {
	svc, st, sec, fake, _ := newEnv(t)
	setToken(t, st, sec, "111:AAA")
	rows := [][]Button{
		{{Label: "同意", Value: "同意付款"}, {Label: "拒絕"}},
		{{Label: "說明", URL: "https://example.com/help"}},
	}
	id, err := svc.SendButtons(context.Background(), "a1", -1001234, "要付款嗎？", rows)
	if err != nil {
		t.Fatal(err)
	}
	if id != 4242 {
		t.Fatalf("msg id %d", id)
	}
	sent := fake.callsOf("sendMessage")
	if len(sent) != 1 {
		t.Fatalf("sendMessage calls %d", len(sent))
	}
	if sent[0]["text"] != "要付款嗎？" || sent[0]["chat_id"].(float64) != -1001234 {
		t.Fatalf("payload %v", sent[0])
	}
	kb := sent[0]["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
	if len(kb) != 2 {
		t.Fatalf("rows %d", len(kb))
	}
	b0 := kb[0].([]any)[0].(map[string]any)
	cd, _ := b0["callback_data"].(string)
	if b0["text"] != "同意" || !strings.HasPrefix(cd, "btn:") || len(cd) >= 32 {
		t.Fatalf("button0 %v", b0)
	}
	b2 := kb[1].([]any)[0].(map[string]any)
	if b2["url"] != "https://example.com/help" || b2["callback_data"] != nil {
		t.Fatalf("url button %v", b2)
	}
	var n, withMsg int
	_ = st.DB().QueryRow(`SELECT COUNT(*), SUM(message_id=4242) FROM inline_button_callbacks WHERE account_id='a1' AND chat_id=-1001234`).Scan(&n, &withMsg)
	if n != 2 || withMsg != 2 {
		t.Fatalf("stored callbacks n=%d withMsg=%d", n, withMsg)
	}
	var value string
	_ = st.DB().QueryRow(`SELECT value FROM inline_button_callbacks WHERE id=?`, strings.TrimPrefix(cd, "btn:")).Scan(&value)
	if value != "同意付款" {
		t.Fatalf("value %q", value)
	}
	var label2val string
	_ = st.DB().QueryRow(`SELECT value FROM inline_button_callbacks WHERE label='拒絕'`).Scan(&label2val)
	if label2val != "拒絕" {
		t.Fatalf("default value should be label, got %q", label2val)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func TestCallbackQueryAnswerEditRouteAndDoubleClick(t *testing.T) {
	svc, st, sec, fake, _ := newEnv(t)
	setToken(t, st, sec, "111:AAA")
	var mu sync.Mutex
	var clicks []core.IncomingMessage
	svc.OnClick = func(m core.IncomingMessage) {
		mu.Lock()
		clicks = append(clicks, m)
		mu.Unlock()
	}
	if _, err := svc.SendButtons(context.Background(), "a1", 555, "選一個", [][]Button{{{Label: "A", Value: "選A"}, {Label: "B", Value: "選B"}}}); err != nil {
		t.Fatal(err)
	}
	kb := fake.callsOf("sendMessage")[0]["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
	cdA := kb[0].([]any)[0].(map[string]any)["callback_data"].(string)
	cdB := kb[0].([]any)[1].(map[string]any)["callback_data"].(string)

	cb := func(updateID int, id, data string) map[string]any {
		return map[string]any{"update_id": updateID, "callback_query": map[string]any{
			"id": id, "data": data,
			"from":    map[string]any{"id": 555, "first_name": "毛毛", "username": "mao"},
			"message": map[string]any{"message_id": 4242, "chat": map[string]any{"id": 555, "type": "private"}},
		}}
	}
	fake.mu.Lock()
	fake.updates = []map[string]any{cb(10, "cq1", cdA)}
	fake.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)
	if !svc.Running() {
		t.Fatal("poller not running")
	}
	if !waitFor(t, 3*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(clicks) == 1 }) {
		t.Fatal("click not routed")
	}
	mu.Lock()
	c := clicks[0]
	mu.Unlock()
	if c.AccountID != "a1" || c.ChatID != 555 || c.SenderID != 555 || c.Text != "[按鈕選擇] 選A" || c.ChatType != "private" || c.SenderUsername != "mao" {
		t.Fatalf("routed click %+v", c)
	}
	if !waitFor(t, time.Second, func() bool { return fake.count("editMessageReplyMarkup") == 1 }) {
		t.Fatal("buttons not removed after click")
	}
	if fake.count("answerCallbackQuery") != 1 {
		t.Fatalf("answerCallbackQuery count %d", fake.count("answerCallbackQuery"))
	}
	if fake.callsOf("answerCallbackQuery")[0]["callback_query_id"] != "cq1" {
		t.Fatalf("answered wrong query: %v", fake.callsOf("answerCallbackQuery")[0])
	}
	edit := fake.callsOf("editMessageReplyMarkup")[0]
	if kbEdit := edit["reply_markup"].(map[string]any)["inline_keyboard"].([]any); len(kbEdit) != 0 {
		t.Fatalf("keyboard not cleared: %v", edit)
	}
	var clickedBy int64
	_ = st.DB().QueryRow(`SELECT clicked_by FROM inline_button_callbacks WHERE id=?`, strings.TrimPrefix(cdA, "btn:")).Scan(&clickedBy)
	if clickedBy != 555 {
		t.Fatalf("clicked_by %d", clickedBy)
	}

	// Second press (another button of the same keyboard) must not route again.
	fake.mu.Lock()
	fake.updates = []map[string]any{cb(11, "cq2", cdB)}
	fake.mu.Unlock()
	if !waitFor(t, 3*time.Second, func() bool { return fake.count("answerCallbackQuery") == 2 }) {
		t.Fatal("second click not answered")
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	n := len(clicks)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("double click routed again: %d clicks", n)
	}
	if txt, _ := fake.callsOf("answerCallbackQuery")[1]["text"].(string); txt != "已經選擇過了" {
		t.Fatalf("second answer text %q", txt)
	}

	// Token change restarts the poller; clearing stops it.
	setToken(t, st, sec, "222:BBB")
	svc.Reload()
	if !waitFor(t, 3*time.Second, func() bool { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.tokens["222:BBB"] > 0 }) {
		t.Fatal("poller did not restart with new token")
	}
	if svc.BotUsername() != "helper_bot" {
		t.Fatalf("bot username %q", svc.BotUsername())
	}
	setToken(t, st, sec, "")
	svc.Reload()
	if svc.Running() {
		t.Fatal("poller still running after token cleared")
	}
	cancel()
}

func TestInlineQueryAnswersPreparedPayload(t *testing.T) {
	svc, st, sec, fake, _ := newEnv(t)
	setToken(t, st, sec, "111:AAA")
	_, _ = st.DB().Exec(`INSERT INTO accounts(id,name,tg_user_id,created_at,updated_at) VALUES('a1','bot',4242,?,?)`, store.Now(), store.Now())

	qtoken, err := svc.PrepareInline("a1", -100555, "要哪個？", [][]Button{{{Label: "甲", Value: "選甲"}, {Label: "乙"}}, {{Label: "說明", URL: "https://example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(qtoken, "q:") || len(qtoken) > 64 {
		t.Fatalf("bad query token %q", qtoken)
	}
	var n int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM inline_button_callbacks WHERE account_id='a1' AND chat_id=-100555`).Scan(&n)
	if n != 2 {
		t.Fatalf("callback rows stored with chat_id: %d", n)
	}

	iq := func(id, query string, from int64) *inlineQuery {
		return &inlineQuery{ID: id, Query: query, From: tgUser{ID: from}}
	}
	svc.handleInlineQuery(context.Background(), "111:AAA", iq("iq1", qtoken, 4242))
	ans := fake.callsOf("answerInlineQuery")
	if len(ans) != 1 {
		t.Fatalf("answerInlineQuery calls %d", len(ans))
	}
	a := ans[0]
	if a["inline_query_id"] != "iq1" || a["cache_time"].(float64) != 0 || a["is_personal"] != true {
		t.Fatalf("answer payload %v", a)
	}
	results := a["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results %v", results)
	}
	r := results[0].(map[string]any)
	if r["type"] != "article" || r["input_message_content"].(map[string]any)["message_text"] != "要哪個？" {
		t.Fatalf("result %v", r)
	}
	kb := r["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
	cd := kb[0].([]any)[0].(map[string]any)["callback_data"].(string)
	if !strings.HasPrefix(cd, "btn:") || kb[1].([]any)[0].(map[string]any)["url"] != "https://example.com" {
		t.Fatalf("keyboard %v", kb)
	}

	// Unknown query -> empty results.
	svc.handleInlineQuery(context.Background(), "111:AAA", iq("iq2", "q:deadbeef", 4242))
	svc.handleInlineQuery(context.Background(), "111:AAA", iq("iq3", "hello", 4242))
	// Foreign sender -> empty results.
	svc.handleInlineQuery(context.Background(), "111:AAA", iq("iq4", qtoken, 9999))
	ans = fake.callsOf("answerInlineQuery")
	for _, x := range ans[1:] {
		if rs := x["results"].([]any); len(rs) != 0 {
			t.Fatalf("expected empty results for %v, got %v", x["inline_query_id"], rs)
		}
	}
	if len(ans) != 4 {
		t.Fatalf("answers %d", len(ans))
	}

	// Expired payload -> empty results.
	svc.pendMu.Lock()
	svc.pending[qtoken].Expires = time.Now().Add(-time.Second)
	svc.pendMu.Unlock()
	svc.handleInlineQuery(context.Background(), "111:AAA", iq("iq5", qtoken, 4242))
	if rs := fake.callsOf("answerInlineQuery")[4]["results"].([]any); len(rs) != 0 {
		t.Fatalf("expired payload answered: %v", rs)
	}

	// Cancel removes the callback rows.
	q2, _ := svc.PrepareInline("a1", 777, "x", [][]Button{{{Label: "a"}}})
	svc.CancelInline(q2)
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM inline_button_callbacks WHERE chat_id=777`).Scan(&n)
	if n != 0 {
		t.Fatalf("cancel left %d rows", n)
	}
	if u, err := svc.EnsureUsername(context.Background()); err != nil || u != "helper_bot" {
		t.Fatalf("EnsureUsername %q %v", u, err)
	}
}

func TestInlineMessageCallbackRoutesToStoredChat(t *testing.T) {
	svc, st, sec, fake, _ := newEnv(t)
	setToken(t, st, sec, "111:AAA")
	var mu sync.Mutex
	var clicks []core.IncomingMessage
	svc.OnClick = func(m core.IncomingMessage) {
		mu.Lock()
		clicks = append(clicks, m)
		mu.Unlock()
	}
	if _, err := svc.PrepareInline("a1", -1001234567, "選", [][]Button{{{Label: "A", Value: "選A"}, {Label: "B", Value: "選B"}}}); err != nil {
		t.Fatal(err)
	}
	var idA, idB string
	rows, _ := st.DB().Query(`SELECT id,label FROM inline_button_callbacks WHERE chat_id=-1001234567`)
	for rows.Next() {
		var id, label string
		_ = rows.Scan(&id, &label)
		if label == "A" {
			idA = id
		} else {
			idB = id
		}
	}
	rows.Close()

	cb := func(cqid, id string) update {
		var u update
		raw := fmt.Sprintf(`{"update_id":1,"callback_query":{"id":%q,"data":"btn:%s","inline_message_id":"AgAAInlineXYZ","from":{"id":42,"first_name":"Alice","username":"alice"}}}`, cqid, id)
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	svc.handleCallback(context.Background(), "111:AAA", cb("cq1", idA))
	mu.Lock()
	got := append([]core.IncomingMessage(nil), clicks...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("clicks %d", len(got))
	}
	c := got[0]
	if c.AccountID != "a1" || c.ChatID != -1001234567 || c.SenderID != 42 || c.Text != "[按鈕選擇] 選A" || c.ChatType != "supergroup" && c.ChatType != "group" {
		t.Fatalf("routed %+v", c)
	}
	if fake.count("answerCallbackQuery") != 1 {
		t.Fatal("callback not answered")
	}
	edits := fake.callsOf("editMessageReplyMarkup")
	if len(edits) != 1 || edits[0]["inline_message_id"] != "AgAAInlineXYZ" || edits[0]["chat_id"] != nil {
		t.Fatalf("edit payload %v", edits)
	}
	if kb := edits[0]["reply_markup"].(map[string]any)["inline_keyboard"].([]any); len(kb) != 0 {
		t.Fatalf("keyboard not cleared %v", edits)
	}

	// Double click on the other button of the same keyboard: not routed.
	svc.handleCallback(context.Background(), "111:AAA", cb("cq2", idB))
	mu.Lock()
	n := len(clicks)
	mu.Unlock()
	if n != 1 || fake.count("answerCallbackQuery") != 2 {
		t.Fatalf("double click: clicks=%d answers=%d", n, fake.count("answerCallbackQuery"))
	}
	if txt, _ := fake.callsOf("answerCallbackQuery")[1]["text"].(string); txt != "已經選擇過了" {
		t.Fatalf("second answer %q", txt)
	}
}

func TestPollerRequestsInlineQueryUpdates(t *testing.T) {
	svc, st, sec, fake, _ := newEnv(t)
	setToken(t, st, sec, "111:AAA")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)
	if !waitFor(t, 3*time.Second, func() bool { return fake.count("getUpdates") > 0 }) {
		t.Fatal("no getUpdates")
	}
	allowed := fmt.Sprint(fake.callsOf("getUpdates")[0]["allowed_updates"])
	if !strings.Contains(allowed, "inline_query") || !strings.Contains(allowed, "callback_query") {
		t.Fatalf("allowed_updates %s", allowed)
	}
}
