package tools

import (
	"context"
	"encoding/json"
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
