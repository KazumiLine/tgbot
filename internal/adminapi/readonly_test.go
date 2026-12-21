package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func loginCookie(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec, _ := doReq(t, h, "POST", "/api/login",
		map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgagent_session" {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

func getList(t *testing.T, h http.Handler, path string, cookie *http.Cookie) []map[string]any {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s: bad json: %v", path, err)
	}
	return out
}

// Routine writes are rejected with 405; memory review is available in
// the admin backend (auto-learned memories are approved automatically).
func TestReadOnlyMemoriesAndRoutines(t *testing.T) {
	_, h := testServer(t)
	cookie := loginCookie(t, h)

	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/routines"},
		{"PUT", "/api/routines/some-id"},
		{"DELETE", "/api/routines/some-id"},
	} {
		rec, out := doReq(t, h, tc.method, tc.path, map[string]any{}, cookie)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: got %d (%v), want 405", tc.method, tc.path, rec.Code, out)
		}
	}
	// Reads still work.
	_ = getList(t, h, "/api/routines?account_id=none", cookie)
	_ = getList(t, h, "/api/memories?account_id=none", cookie)
	// Unauthenticated writes still get 401, not 405.
	rec, _ := doReq(t, h, "POST", "/api/routines", map[string]any{}, nil)
	if rec.Code != 401 {
		t.Errorf("unauthenticated POST /api/routines: got %d, want 401", rec.Code)
	}
}

func TestAdminMemoryReviewEditDelete(t *testing.T) {
	s, h := testServer(t)
	cookie := loginCookie(t, h)
	for _, id := range []string{"m-approve", "m-reject", "m-edit"} {
		if _, err := s.Store.DB().Exec(`INSERT INTO memories(id,account_id,scope,chat_id,content,status,source,created_at)
			VALUES(?,'acct-1','private',1,'old','pending','test','2026-12-21T00:00:00Z')`, id); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id string) string {
		var st string
		_ = s.Store.DB().QueryRow(`SELECT status FROM memories WHERE id=?`, id).Scan(&st)
		return st
	}
	if rec, out := doReq(t, h, "POST", "/api/memories/m-approve/approve", map[string]any{}, cookie); rec.Code != 200 {
		t.Fatalf("approve: %d %v", rec.Code, out)
	}
	if rec, out := doReq(t, h, "POST", "/api/memories/m-reject/reject", map[string]any{}, cookie); rec.Code != 200 {
		t.Fatalf("reject: %d %v", rec.Code, out)
	}
	if rec, out := doReq(t, h, "PUT", "/api/memories/m-edit", map[string]any{"content": "new"}, cookie); rec.Code != 200 {
		t.Fatalf("edit: %d %v", rec.Code, out)
	}
	var content string
	_ = s.Store.DB().QueryRow(`SELECT content FROM memories WHERE id='m-edit'`).Scan(&content)
	if status("m-approve") != "approved" || status("m-reject") != "rejected" || content != "new" {
		t.Fatalf("approve=%s reject=%s content=%s", status("m-approve"), status("m-reject"), content)
	}
	if rec, out := doReq(t, h, "DELETE", "/api/memories/m-edit", nil, cookie); rec.Code != 200 {
		t.Fatalf("delete: %d %v", rec.Code, out)
	}
	if status("m-edit") != "" {
		t.Fatal("memory not deleted")
	}
	if rec, _ := doReq(t, h, "POST", "/api/memories/missing/approve", map[string]any{}, cookie); rec.Code != 404 {
		t.Fatalf("missing approve: %d, want 404", rec.Code)
	}
	if rec, _ := doReq(t, h, "POST", "/api/memories/m-approve/approve", map[string]any{}, nil); rec.Code != 401 {
		t.Fatalf("unauthenticated approve: %d, want 401", rec.Code)
	}
}

func TestApprovalGrantsListAndRevoke(t *testing.T) {
	s, h := testServer(t)
	cookie := loginCookie(t, h)

	if got := getList(t, h, "/api/approval-grants", cookie); len(got) != 0 {
		t.Fatalf("grants initially = %v, want empty", got)
	}
	_, err := s.Store.DB().Exec(
		`INSERT INTO approval_grants(id,account_id,kind,scope,chat_id,pattern,created_at)
		 VALUES('grant-1','acct-1','tool','chat',123,'bash','2026-12-20T00:00:00Z'),
		        ('grant-2','acct-1','tool','global',0,'web_fetch','2026-12-20T01:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	grants := getList(t, h, "/api/approval-grants", cookie)
	if len(grants) != 2 {
		t.Fatalf("grants = %v, want 2 rows", grants)
	}
	// Newest first, fields exposed for the admin UI.
	if grants[0]["id"] != "grant-2" || grants[0]["pattern"] != "web_fetch" || grants[0]["scope"] != "global" {
		t.Errorf("grant row = %v", grants[0])
	}

	rec, _ := doReq(t, h, "DELETE", "/api/approval-grants/grant-1", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("revoke: %d", rec.Code)
	}
	grants = getList(t, h, "/api/approval-grants", cookie)
	if len(grants) != 1 || grants[0]["id"] != "grant-2" {
		t.Errorf("after revoke grants = %v", grants)
	}
	// Revoking again / unknown id is 404.
	rec, _ = doReq(t, h, "DELETE", "/api/approval-grants/grant-1", nil, cookie)
	if rec.Code != 404 {
		t.Errorf("double revoke: got %d, want 404", rec.Code)
	}
}

func TestAccountAutoBioAndDailyTokenBudget(t *testing.T) {
	_, h := testServer(t)
	cookie := loginCookie(t, h)

	rec, out := doReq(t, h, "POST", "/api/accounts", map[string]any{
		"name": "agent1", "auto_bio": false, "daily_token_budget": 12345,
	}, cookie)
	if rec.Code != 200 || out["id"] == nil {
		t.Fatalf("create account: %d %v", rec.Code, out)
	}
	id, _ := out["id"].(string)

	accounts := getList(t, h, "/api/accounts", cookie)
	if len(accounts) != 1 {
		t.Fatalf("accounts = %v", accounts)
	}
	if accounts[0]["auto_bio"] != float64(0) || accounts[0]["daily_token_budget"] != float64(12345) {
		t.Errorf("auto_bio/budget = %v/%v, want 0/12345",
			accounts[0]["auto_bio"], accounts[0]["daily_token_budget"])
	}

	// Update both fields.
	rec, _ = doReq(t, h, "PUT", "/api/accounts/"+id, map[string]any{
		"name": "agent1", "auto_bio": true, "daily_token_budget": 999,
	}, cookie)
	if rec.Code != 200 {
		t.Fatalf("update account: %d", rec.Code)
	}
	accounts = getList(t, h, "/api/accounts", cookie)
	if accounts[0]["auto_bio"] != float64(1) || accounts[0]["daily_token_budget"] != float64(999) {
		t.Errorf("after update auto_bio/budget = %v/%v, want 1/999",
			accounts[0]["auto_bio"], accounts[0]["daily_token_budget"])
	}

	// Omitting the fields must not reset them.
	rec, _ = doReq(t, h, "PUT", "/api/accounts/"+id, map[string]any{"name": "renamed"}, cookie)
	if rec.Code != 200 {
		t.Fatalf("rename account: %d", rec.Code)
	}
	accounts = getList(t, h, "/api/accounts", cookie)
	if accounts[0]["auto_bio"] != float64(1) || accounts[0]["daily_token_budget"] != float64(999) {
		t.Errorf("omitted fields reset values: %v/%v",
			accounts[0]["auto_bio"], accounts[0]["daily_token_budget"])
	}

	// Negative budget rejected; defaults on create are auto_bio=0, budget=0.
	rec, _ = doReq(t, h, "POST", "/api/accounts", map[string]any{
		"name": "bad", "daily_token_budget": -1,
	}, cookie)
	if rec.Code != 400 {
		t.Errorf("negative budget: got %d, want 400", rec.Code)
	}
	rec, _ = doReq(t, h, "POST", "/api/accounts", map[string]any{"name": "agent2"}, cookie)
	if rec.Code != 200 {
		t.Fatalf("create default account: %d", rec.Code)
	}
	accounts = getList(t, h, "/api/accounts", cookie)
	for _, a := range accounts {
		if a["name"] == "agent2" && (a["auto_bio"] != float64(0) || a["daily_token_budget"] != float64(0)) {
			t.Errorf("defaults auto_bio/budget = %v/%v, want 0/0", a["auto_bio"], a["daily_token_budget"])
		}
	}
}
