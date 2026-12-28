package inlinebot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

func TestHelperBotBrowserCommandAndMenu(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sec, err := secrets.NewBox([]byte(strings.Repeat("c", 32)))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetSetting("public_base_url", "https://agent.kzm.pw")
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,operator_user_id,enabled,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
		"acct-1", "COGC", int64(7818297399), 1, store.Now(), store.Now())
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	calls := map[string][]map[string]any{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		calls[method] = append(calls[method], payload)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer ts.Close()

	svc := New(st, sec, nil)
	svc.BaseURL = ts.URL

	// 1. syncBrowserMenu calls setMyCommands and setChatMenuButton
	svc.syncBrowserMenu(context.Background(), "tok")
	mu.Lock()
	if len(calls["setMyCommands"]) != 1 {
		t.Fatalf("setMyCommands calls = %d, want 1", len(calls["setMyCommands"]))
	}
	if len(calls["setChatMenuButton"]) != 1 {
		t.Fatalf("setChatMenuButton calls = %d, want 1", len(calls["setChatMenuButton"]))
	}
	mu.Unlock()

	// 2. Non-operator /browser gets denied without WebApp button
	svc.handleMessage(context.Background(), "tok", &tgMessage{
		From: tgUser{ID: 123456},
		Chat: tgChat{ID: 123456, Type: "private"},
		Text: "/browser",
	})

	// 3. Operator /browser gets inline keyboard WebApp button
	svc.handleMessage(context.Background(), "tok", &tgMessage{
		From: tgUser{ID: 7818297399},
		Chat: tgChat{ID: 7818297399, Type: "private"},
		Text: "/browser@cogc_choice_helper_bot",
	})

	mu.Lock()
	defer mu.Unlock()
	sent := calls["sendMessage"]
	if len(sent) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2", len(sent))
	}
	if _, hasMarkup := sent[0]["reply_markup"]; hasMarkup {
		t.Fatalf("non-operator should not receive reply_markup: %v", sent[0])
	}
	raw, _ := json.Marshal(sent[1]["reply_markup"])
	if !strings.Contains(string(raw), "https://agent.kzm.pw/miniapp/browser") {
		t.Fatalf("operator reply_markup missing web_app url: %s", string(raw))
	}
}
