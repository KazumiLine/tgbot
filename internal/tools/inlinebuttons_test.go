package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/telegram"
)

type btnFakeAPI struct {
	mu       sync.Mutex
	sends    []map[string]any
	sendFail bool
}

func (f *btnFakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/getMe") {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"id": 1, "is_bot": true, "username": "helper_bot"}})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/sendMessage") {
		f.mu.Lock()
		f.sends = append(f.sends, body)
		fail := f.sendFail
		f.mu.Unlock()
		if fail {
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 403, "description": "Forbidden: bot can't initiate conversation with a user"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 4242}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
}

func (f *btnFakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

func TestSendButtonsToolTokenSetVsUnset(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	fake := &btnFakeAPI{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	svc := inlinebot.New(st, sec, nil)
	svc.BaseURL = srv.URL
	d := &Deps{Store: st, InlineButtons: svc, ToolThreshold: 1000}
	var spec Spec
	for _, s := range Catalog() {
		if s.Name == "send_buttons" {
			spec = s
		}
	}
	if spec.Name == "" || spec.Category != CatChat || spec.ReadOnly {
		t.Fatalf("send_buttons spec missing or mis-gated: %+v", spec)
	}
	args := json.RawMessage(`{"text":"要哪個？","buttons":[[{"label":"甲","value":"甲"},{"label":"乙"}]]}`)
	tc := core.ToolContext{AccountID: "a1", ChatID: 555, Initiator: "operator", FullAccess: true}

	out, err := Execute(context.Background(), d, tc, spec, args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "helper_bot_token is not configured") {
		t.Fatalf("unset token output: %q", out)
	}
	if fake.count() != 0 {
		t.Fatal("sent without token")
	}

	// Read-only proactive runs cannot use send_buttons.
	ro := tc
	ro.ReadOnly = true
	if _, err := Execute(context.Background(), d, ro, spec, args); err == nil {
		t.Fatal("read-only run was allowed to send buttons")
	}

	enc, _ := sec.EncryptString("111:AAA")
	_ = st.SetSetting(inlinebot.SettingKey, enc)
	out, err = Execute(context.Background(), d, tc, spec, args)
	if err != nil {
		t.Fatal(err)
	}
	if out != "" && !strings.HasPrefix(out, "sent inline buttons (msg_id=4242)") {
		t.Fatalf("set token output: %q", out)
	}
	if fake.count() != 1 {
		t.Fatal("sendMessage not called")
	}
	if fake.sends[0]["chat_id"].(float64) != 555 {
		t.Fatalf("chat_id did not default to current chat: %v", fake.sends[0])
	}

	// Flat list of buttons is tolerated as one row.
	out, err = Execute(context.Background(), d, tc, spec, json.RawMessage(`{"text":"x","buttons":[{"label":"甲"}]}`))
	if err != nil || !strings.HasPrefix(out, "sent inline buttons") {
		t.Fatalf("flat buttons: %q %v", out, err)
	}

	// Bot API failure is reported non-fatally with fallback hint.
	fake.mu.Lock()
	fake.sendFail = true
	fake.mu.Unlock()
	out, err = Execute(context.Background(), d, tc, spec, args)
	if err != nil || !strings.Contains(out, "send_buttons failed") || !strings.Contains(out, "plain text") {
		t.Fatalf("failure output: %q %v", out, err)
	}
	var leftover int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM inline_button_callbacks`).Scan(&leftover)
	if leftover != 3 {
		t.Fatalf("failed send should clean up its callback rows, total=%d (want 3)", leftover)
	}
}

type fakeInlineBridge struct {
	fakeBridge
	mu      sync.Mutex
	queries []string
	chats   []int64
	err     error
}

func (b *fakeInlineBridge) SendInlineBot(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queries = append(b.queries, botUsername+" "+query)
	b.chats = append(b.chats, chatID)
	return b.err
}

func TestSendButtonsToolInlineModePath(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	fake := &btnFakeAPI{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	svc := inlinebot.New(st, sec, nil)
	svc.BaseURL = srv.URL
	enc, _ := sec.EncryptString("111:AAA")
	_ = st.SetSetting(inlinebot.SettingKey, enc)

	var spec Spec
	for _, s := range Catalog() {
		if s.Name == "send_buttons" {
			spec = s
		}
	}
	if !strings.Contains(spec.Desc, "does NOT need to be added to the group") {
		t.Fatalf("description should explain inline mode works without adding bot: %q", spec.Desc)
	}
	args := json.RawMessage(`{"text":"要哪個？","buttons":[[{"label":"甲"},{"label":"乙"}]]}`)
	tc := core.ToolContext{AccountID: "a1", ChatID: -100777, Initiator: "operator", FullAccess: true}

	br := &fakeInlineBridge{}
	d := &Deps{Store: st, InlineButtons: svc, Bridge: br, ToolThreshold: 1000}
	out, err := Execute(context.Background(), d, tc, spec, args)
	if err != nil || !strings.Contains(out, "inline mode") {
		t.Fatalf("inline path: %q %v", out, err)
	}
	if len(br.queries) != 1 || !strings.HasPrefix(br.queries[0], "helper_bot q:") || br.chats[0] != -100777 {
		t.Fatalf("bridge calls %v %v", br.queries, br.chats)
	}
	if fake.count() != 0 {
		t.Fatal("direct sendMessage used on inline success")
	}
	var n int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM inline_button_callbacks WHERE account_id='a1' AND chat_id=-100777`).Scan(&n)
	if n != 2 {
		t.Fatalf("callback rows %d", n)
	}

	// BOT_INLINE_DISABLED -> clear admin instruction, no direct fallback.
	br.err = telegram.ErrBotInlineDisabled
	out, err = Execute(context.Background(), d, tc, spec, args)
	if err != nil || !strings.Contains(out, "/setinline") {
		t.Fatalf("disabled inline: %q %v", out, err)
	}
	if fake.count() != 0 {
		t.Fatal("direct fallback attempted although bot cannot be in chat")
	}
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM inline_button_callbacks WHERE chat_id=-100777`).Scan(&n)
	if n != 2 {
		t.Fatalf("failed inline send should cancel its rows, total=%d", n)
	}

	// Other inline failure -> falls back to direct Bot API send.
	br.err = errors.New("telegram: inline bot returned no results")
	out, err = Execute(context.Background(), d, tc, spec, args)
	if err != nil || !strings.HasPrefix(out, "sent inline buttons (msg_id=4242)") {
		t.Fatalf("fallback: %q %v", out, err)
	}
	if fake.count() != 1 {
		t.Fatal("direct fallback not used")
	}
}
