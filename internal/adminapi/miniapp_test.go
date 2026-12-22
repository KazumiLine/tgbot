package adminapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/vault"
)

func buildSignedInitData(botToken string, userID int64, authDate time.Time) string {
	userJSON := fmt.Sprintf(`{"id":%d,"first_name":"Mao","username":"maomao"}`, userID)
	vals := url.Values{}
	vals.Set("auth_date", strconv.FormatInt(authDate.Unix(), 10))
	vals.Set("query_id", "AAHdF6IQAAAAAN0XohDhrOrc")
	vals.Set("user", userJSON)

	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+vals.Get(k))
	}
	dcs := strings.Join(lines, "\n")

	smac := hmac.New(sha256.New, []byte("WebAppData"))
	smac.Write([]byte(botToken))
	secretKey := smac.Sum(nil)

	cmac := hmac.New(sha256.New, secretKey)
	cmac.Write([]byte(dcs))
	vals.Set("hash", hex.EncodeToString(cmac.Sum(nil)))
	return vals.Encode()
}

func TestVerifyTelegramInitData(t *testing.T) {
	now := time.Unix(1766367600, 0)
	botToken := "123456789:TEST_BOT_TOKEN_SECRET"

	// Valid initData
	good := buildSignedInitData(botToken, 556677, now.Add(-2*time.Minute))
	u, err := VerifyTelegramInitData(good, botToken, now, time.Hour)
	if err != nil {
		t.Fatalf("expected valid initData, got err: %v", err)
	}
	if u.ID != 556677 || u.Username != "maomao" {
		t.Fatalf("unexpected user: %+v", u)
	}

	// Tampered hash
	tampered := strings.Replace(good, "maomao", "evil", 1)
	if _, err := VerifyTelegramInitData(tampered, botToken, now, time.Hour); err == nil {
		t.Fatal("expected tampered initData to fail")
	}

	// Wrong bot token
	if _, err := VerifyTelegramInitData(good, "999999:OTHER_TOKEN", now, time.Hour); err == nil {
		t.Fatal("expected wrong bot token to fail")
	}

	// Expired auth_date
	old := buildSignedInitData(botToken, 556677, now.Add(-2*time.Hour))
	if _, err := VerifyTelegramInitData(old, botToken, now, time.Hour); err == nil {
		t.Fatal("expected expired initData to fail")
	}
}

func TestMiniAppSecretFlow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	box, err := secrets.NewBox([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	vsvc := vault.New(st, box)

	botToken := "123456:MINIAPP_TEST_TOKEN"
	encBot, _ := box.EncryptString(botToken)
	_ = st.SetSetting("helper_bot_token_enc", encBot)

	notified := make(chan string, 1)
	srv := &Server{
		Store:   st,
		Secrets: box,
		DataDir: dir,
		Vault:   vsvc,
		OnSecretSubmitted: func(req *vault.SecretInputRequest, cred *vault.Credential) {
			notified <- cred.ID
		},
	}
	h := srv.Handler()

	// 1. GET /tg-miniapp/secret serves HTML without admin cookie
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/tg-miniapp/secret", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "telegram-web-app.js") {
		t.Fatalf("GET /tg-miniapp/secret = %d", rec.Code)
	}

	// 2. Invalid token returns 404 JSON
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/tg-miniapp/api/secret-request?token=nonexistent", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invalid token = %d, want 404", rec.Code)
	}

	// 3. Create valid request
	reqMeta, err := vsvc.CreateSecretInput(vault.CreateSecretInputParams{
		AccountID:       "acct1",
		ChatID:          1001,
		ChatType:        "private",
		OperatorUserID:  777888,
		Site:            "surfercloud.com",
		Label:           "SurferCloud",
		Kind:            "login",
		PrefillUsername: "ogyb@tutamail.com",
		Prompt:          "請輸入 SurferCloud 登入密碼",
		TTL:             10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	// GET metadata works
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/tg-miniapp/api/secret-request?token="+reqMeta.Token, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET secret-request = %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Reject unauthenticated submit (no init_data and no admin cookie)
	postJSON := func(body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/tg-miniapp/api/secret-submit", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	rec = postJSON(map[string]any{
		"token":    reqMeta.Token,
		"username": "ogyb@tutamail.com",
		"password": "SuperSecretPassword123!",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth submit = %d, want 401", rec.Code)
	}

	// 5. Reject wrong Telegram user ID
	wrongInit := buildSignedInitData(botToken, 999999, time.Now())
	rec = postJSON(map[string]any{
		"token":     reqMeta.Token,
		"init_data": wrongInit,
		"username":  "ogyb@tutamail.com",
		"password":  "SuperSecretPassword123!",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong user submit = %d, want 403", rec.Code)
	}

	// 6. Valid operator initData succeeds, encrypts into vault, notifies callback
	goodInit := buildSignedInitData(botToken, 777888, time.Now())
	rec = postJSON(map[string]any{
		"token":     reqMeta.Token,
		"init_data": goodInit,
		"username":  "ogyb@tutamail.com",
		"password":  "SuperSecretPassword123!",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid submit = %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	credID, _ := out["vault_cred_id"].(string)
	if credID == "" {
		t.Fatalf("missing vault_cred_id in response: %v", out)
	}

	select {
	case gotID := <-notified:
		if gotID != credID {
			t.Fatalf("notified credID = %q, want %q", gotID, credID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnSecretSubmitted was not called")
	}

	// Verify credential is in vault with password encrypted
	cred, err := vsvc.Get(credID)
	if err != nil || !cred.HasPassword || cred.Domain != "surfercloud.com" || cred.Username != "ogyb@tutamail.com" {
		t.Fatalf("stored cred unexpected: %+v, err=%v", cred, err)
	}

	// 7. Replay rejection: second submit with same token returns 410 Gone
	rec = postJSON(map[string]any{
		"token":     reqMeta.Token,
		"init_data": goodInit,
		"username":  "ogyb@tutamail.com",
		"password":  "AnotherPass",
	})
	if rec.Code != http.StatusGone {
		t.Fatalf("replay submit = %d, want 410", rec.Code)
	}

	// 8. Expired token returns 410 Gone
	expReq, err := vsvc.CreateSecretInput(vault.CreateSecretInputParams{
		AccountID:      "acct1",
		ChatID:         1001,
		OperatorUserID: 777888,
		Site:           "example.com",
		Kind:           "api_key",
		TTL:            1 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/tg-miniapp/api/secret-request?token="+expReq.Token, nil))
	if rec.Code != http.StatusGone {
		t.Fatalf("expired token GET = %d, want 410", rec.Code)
	}
}
