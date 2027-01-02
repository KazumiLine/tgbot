// Package adminapi is the settings-only web backend API.
package adminapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/jobs"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
	"tgagent/internal/scheduler"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
	"tgagent/internal/vault"
	"tgagent/internal/wallet"
)

// TGManager is implemented by internal/telegram.Manager.
type TGManager interface {
	Start(ctx context.Context, cfg TGConfig) error
	Stop(accountID string)
	Bridge(accountID string) (core.Bridge, bool)
	LoginQR(ctx context.Context, accountID string, apiID int, apiHash string) error
	LoginPhone(ctx context.Context, accountID string, apiID int, apiHash, phone string) error
	LoginCode(ctx context.Context, accountID, code string) error
	Login2FA(ctx context.Context, accountID, password string) error
	LoginState(accountID string) core.LoginState
}

// TGConfig mirrors telegram.Config to avoid an import cycle in tests;
// main adapts the concrete manager.
type TGConfig struct {
	AccountID      string
	APIID          int
	APIHash        string
	Session        []byte
	OperatorUserID int64
}

type Server struct {
	Store            *store.Store
	Secrets          *secrets.Box
	DataDir          string
	AdminUser        string
	AdminPass        string // env-provided initial password (may be empty)
	TG               TGManager
	Wallet           *wallet.Service
	Scheduler        *scheduler.Service
	Memory           *memory.Service
	Vault            *vault.Service
	Jobs             *jobs.Hub
	LettaBlocks      *letta.BlockStore
	LettaSources     *letta.SourceStore
	LettaToolRules   *letta.ToolRuleStore
	LettaSleepTime   *letta.SleepTimeStore
	TriggerSleepTime func(ctx context.Context, accountID string, chatID int64) error
	Static           http.Handler

	RemoteBrowser RemoteBrowserController
	Now           func() time.Time // optional clock override for tests

	mu             sync.Mutex
	restarted      map[string]int64
	browserTickets map[string]browserTicket

	// OnSettingsChanged is called after helper_bot_token is saved or
	// cleared so the inline button helper bot poller can restart.
	OnSettingsChanged func()
	// HelperBotUsername reports the helper bot @username (optional).
	HelperBotUsername func() string
	// CursorAPIBaseURL overrides https://api.cursor.com for tests (optional).
	CursorAPIBaseURL string
	// OnSecretSubmitted is called after a Mini App secret form saves a credential.
	OnSecretSubmitted func(req *vault.SecretInputRequest, cred *vault.Credential)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.auth(s.logout))
	mux.HandleFunc("GET /api/me", s.auth(s.me))
	mux.HandleFunc("POST /api/change-password", s.auth(s.changePassword))
	mux.HandleFunc("GET /api/dashboard", s.auth(s.dashboard))
	mux.HandleFunc("GET /api/accounts", s.auth(s.listAccounts))
	mux.HandleFunc("POST /api/accounts", s.auth(s.createAccount))
	mux.HandleFunc("PUT /api/accounts/{id}", s.auth(s.updateAccount))
	mux.HandleFunc("DELETE /api/accounts/{id}", s.auth(s.deleteAccount))
	mux.HandleFunc("POST /api/accounts/{id}/start", s.auth(s.startAccount))
	mux.HandleFunc("POST /api/accounts/{id}/stop", s.auth(s.stopAccount))
	mux.HandleFunc("GET /api/accounts/{id}/dialogs", s.auth(s.dialogs))
	mux.HandleFunc("POST /api/accounts/{id}/login/qr", s.auth(s.loginQR))
	mux.HandleFunc("POST /api/accounts/{id}/login/phone", s.auth(s.loginPhone))
	mux.HandleFunc("POST /api/accounts/{id}/login/code", s.auth(s.loginCode))
	mux.HandleFunc("POST /api/accounts/{id}/login/2fa", s.auth(s.login2FA))
	mux.HandleFunc("GET /api/accounts/{id}/login/state", s.auth(s.loginState))
	mux.HandleFunc("GET /api/model-profiles", s.auth(s.listProfiles))
	mux.HandleFunc("POST /api/model-profiles", s.auth(s.createProfile))
	mux.HandleFunc("PUT /api/model-profiles/{id}", s.auth(s.updateProfile))
	mux.HandleFunc("DELETE /api/model-profiles/{id}", s.auth(s.deleteProfile))
	mux.HandleFunc("GET /api/letta/blocks", s.auth(s.listLettaBlocks))
	mux.HandleFunc("GET /api/letta/blocks/deleted", s.auth(s.listDeletedLettaBlocks))
	mux.HandleFunc("POST /api/letta/blocks", s.auth(s.createLettaBlock))
	mux.HandleFunc("PUT /api/letta/blocks/{id}", s.auth(s.updateLettaBlock))
	mux.HandleFunc("DELETE /api/letta/blocks/{id}", s.auth(s.deleteLettaBlock))
	mux.HandleFunc("POST /api/letta/blocks/{id}/restore", s.auth(s.restoreLettaBlock))
	mux.HandleFunc("GET /api/letta/blocks/{id}/versions", s.auth(s.listLettaBlockVersions))
	mux.HandleFunc("POST /api/letta/blocks/{id}/rollback", s.auth(s.rollbackLettaBlock))
	mux.HandleFunc("POST /api/letta/blocks/{id}/links", s.auth(s.linkLettaBlock))
	mux.HandleFunc("DELETE /api/letta/blocks/{id}/links", s.auth(s.unlinkLettaBlock))
	mux.HandleFunc("GET /api/letta/blocks/export-memfs", s.auth(s.exportLettaMemFS))
	mux.HandleFunc("GET /api/letta/edit-log", s.auth(s.listLettaEditLog))
	mux.HandleFunc("GET /api/letta/folders", s.auth(s.listLettaFolders))
	mux.HandleFunc("POST /api/letta/folders", s.auth(s.createLettaFolder))
	mux.HandleFunc("DELETE /api/letta/folders/{id}", s.auth(s.deleteLettaFolder))
	mux.HandleFunc("GET /api/letta/folders/{id}/files", s.auth(s.listLettaFolderFiles))
	mux.HandleFunc("POST /api/letta/folders/{id}/files", s.auth(s.importLettaFolderFile))
	mux.HandleFunc("DELETE /api/letta/folders/{id}/files/{fileId}", s.auth(s.deleteLettaFolderFile))
	mux.HandleFunc("GET /api/letta/context-overview", s.auth(s.getLettaContextOverview))
	mux.HandleFunc("GET /api/letta/agentfile/export", s.auth(s.exportLettaAgentFile))
	mux.HandleFunc("POST /api/letta/agentfile/import", s.auth(s.importLettaAgentFile))
	mux.HandleFunc("GET /api/letta/sleeptime", s.auth(s.getLettaSleepTime))
	mux.HandleFunc("GET /api/letta/sleeptime/states", s.auth(s.listLettaSleepTimeStates))
	mux.HandleFunc("PUT /api/letta/sleeptime", s.auth(s.saveLettaSleepTime))
	mux.HandleFunc("POST /api/letta/sleeptime/run", s.auth(s.runLettaSleepTime))
	mux.HandleFunc("GET /api/letta/tool-rules", s.auth(s.getLettaToolRules))
	mux.HandleFunc("PUT /api/letta/tool-rules", s.auth(s.saveLettaToolRules))
	mux.HandleFunc("GET /api/skills", s.auth(s.listSkills))
	mux.HandleFunc("POST /api/skills", s.auth(s.createSkill))
	mux.HandleFunc("PUT /api/skills/{id}", s.auth(s.updateSkill))
	mux.HandleFunc("DELETE /api/skills/{id}", s.auth(s.deleteSkill))
	mux.HandleFunc("GET /api/chat-policies", s.auth(s.listPolicies))
	mux.HandleFunc("POST /api/chat-policies", s.auth(s.createPolicy))
	mux.HandleFunc("PUT /api/chat-policies/{id}", s.auth(s.updatePolicy))
	mux.HandleFunc("DELETE /api/chat-policies/{id}", s.auth(s.deletePolicy))
	mux.HandleFunc("GET /api/tool-permissions", s.auth(s.getToolPerms))
	mux.HandleFunc("PUT /api/tool-permissions", s.auth(s.putToolPerms))
	mux.HandleFunc("GET /api/mcp-servers", s.auth(s.listMCP))
	mux.HandleFunc("POST /api/mcp-servers", s.auth(s.createMCP))
	mux.HandleFunc("PUT /api/mcp-servers/{id}", s.auth(s.updateMCP))
	mux.HandleFunc("DELETE /api/mcp-servers/{id}", s.auth(s.deleteMCP))
	mux.HandleFunc("GET /api/wallets", s.auth(s.listWallets))
	mux.HandleFunc("POST /api/wallets", s.auth(s.createWallet))
	mux.HandleFunc("DELETE /api/wallets/{id}", s.auth(s.deleteWallet))
	mux.HandleFunc("GET /api/wallets/{id}/balances", s.auth(s.walletBalances))
	mux.HandleFunc("GET /api/address-book", s.auth(s.listAddressBook))
	mux.HandleFunc("POST /api/address-book", s.auth(s.createAddressBook))
	mux.HandleFunc("DELETE /api/address-book/{id}", s.auth(s.deleteAddressBook))
	mux.HandleFunc("GET /api/payment-intents", s.auth(s.listIntents))
	mux.HandleFunc("GET /api/wc-payments", s.auth(s.listWCPayments))
	mux.HandleFunc("POST /api/wc-payments", s.auth(s.createWCPayment))
	mux.HandleFunc("GET /api/wc-payments/{id}", s.auth(s.getWCPayment))
	mux.HandleFunc("POST /api/wc-payments/{id}/cancel", s.auth(s.cancelWCPayment))
	mux.HandleFunc("GET /api/wc-payments/{id}/qr", s.auth(s.wcPaymentQR))
	// Routines are read-only in the admin backend: creating/editing/
	// deleting schedules happens through Telegram tools/commands.
	mux.HandleFunc("GET /api/routines", s.auth(s.listRoutines))
	mux.HandleFunc("POST /api/routines", s.auth(readOnly("routines are managed via Telegram tools/commands; the admin backend is read-only")))
	mux.HandleFunc("PUT /api/routines/{id}", s.auth(readOnly("routines are managed via Telegram tools/commands; the admin backend is read-only")))
	mux.HandleFunc("DELETE /api/routines/{id}", s.auth(readOnly("routines are managed via Telegram tools/commands; the admin backend is read-only")))
	// Approval grants (standing tool approvals) can be inspected and
	// revoked here; granting happens through Telegram approval flow.
	mux.HandleFunc("GET /api/approval-grants", s.auth(s.listApprovalGrants))
	mux.HandleFunc("DELETE /api/approval-grants/{id}", s.auth(s.deleteApprovalGrant))
	// Proactive watchlist (Phase 3): inspect/delete here, manage
	// via the watch_manage Telegram tool.
	mux.HandleFunc("GET /api/dispatch/watchlist", s.auth(s.listWatchlist))
	mux.HandleFunc("DELETE /api/dispatch/watchlist/{id}", s.auth(s.deleteWatchItem))
	// Dispatch overview （調度總覽）: read-only registry view + cancel
	// via RequestCancel. Steer/answer need the pipeline Manager and
	// stay on the Telegram task_* tools.
	// Accept policy switch (operator-only via admin auth): current
	// mode + version history, POST appends a new version + audit.
	mux.HandleFunc("GET /api/dispatch/policy", s.auth(s.dispatchPolicyGet))
	mux.HandleFunc("POST /api/dispatch/policy", s.auth(s.dispatchPolicySet))
	mux.HandleFunc("GET /api/dispatch/overview", s.auth(s.dispatchOverview))
	mux.HandleFunc("GET /api/dispatch/tasks/{id}", s.auth(s.dispatchTaskDetail))
	mux.HandleFunc("POST /api/dispatch/tasks/{id}/cancel", s.auth(s.dispatchTaskCancel))
	mux.HandleFunc("GET /api/audit", s.auth(s.audit))
	mux.HandleFunc("GET /api/usage", s.auth(s.usage))
	mux.HandleFunc("GET /api/logs", s.auth(s.logs))
	mux.HandleFunc("GET /api/jobs", s.auth(s.listJobs))
	mux.HandleFunc("GET /api/jobs/stream", s.auth(s.streamJobs))
	mux.HandleFunc("GET /api/jobs/{id}", s.auth(s.getJob))
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.auth(s.cancelJob))
	// Memories: auto-learning saves them approved; the admin can review,
	// edit, approve/reject or delete them here.
	mux.HandleFunc("GET /api/memories", s.auth(s.listMemories))
	mux.HandleFunc("PUT /api/memories/{id}", s.auth(s.updateMemory))
	mux.HandleFunc("DELETE /api/memories/{id}", s.auth(s.deleteMemory))
	mux.HandleFunc("GET /api/people", s.auth(s.listPeople))
	mux.HandleFunc("POST /api/people", s.auth(s.createPerson))
	mux.HandleFunc("PUT /api/people/{account_id}/{tg_user_id}", s.auth(s.updatePerson))
	mux.HandleFunc("DELETE /api/people/{account_id}/{tg_user_id}", s.auth(s.deletePerson))
	mux.HandleFunc("GET /api/vault", s.auth(s.listVault))
	mux.HandleFunc("POST /api/vault", s.auth(s.createVault))
	mux.HandleFunc("PUT /api/vault/{id}", s.auth(s.updateVault))
	mux.HandleFunc("DELETE /api/vault/{id}", s.auth(s.deleteVault))
	mux.HandleFunc("POST /api/memories/{id}/approve", s.auth(s.setMemoryStatus("approved")))
	mux.HandleFunc("POST /api/memories/{id}/reject", s.auth(s.setMemoryStatus("rejected")))
	mux.HandleFunc("POST /api/memories/{id}/pin", s.auth(s.setMemoryPinned(true)))
	mux.HandleFunc("POST /api/memories/{id}/unpin", s.auth(s.setMemoryPinned(false)))
	mux.HandleFunc("GET /api/memories/versions", s.auth(s.listMemoryVersions))
	mux.HandleFunc("GET /api/memories/{id}/versions", s.auth(s.listMemoryVersions))
	mux.HandleFunc("POST /api/memories/{id}/restore", s.auth(s.restoreMemoryVersion))
	mux.HandleFunc("POST /api/memories/{id}/supersede", s.auth(s.supersedeMemory))
	mux.HandleFunc("GET /api/settings", s.auth(s.getSettings))
	mux.HandleFunc("PUT /api/settings", s.auth(s.putSettings))
	mux.HandleFunc("POST /api/settings/cursor/test", s.auth(s.testCursorSettings))
	// Public Telegram Mini App secret input endpoints (secured by one-time
	// token + Telegram initData HMAC or Web Admin session cookie).
	mux.HandleFunc("GET /tg-miniapp/secret", s.miniappSecretPage)
	mux.HandleFunc("GET /tg-miniapp/api/secret-request", s.miniappGetSecretRequest)
	mux.HandleFunc("POST /tg-miniapp/api/secret-submit", s.miniappSubmitSecret)
	// Operator-only Telegram Mini App remote browser endpoints.
	mux.HandleFunc("GET /miniapp/browser", s.miniappBrowserPage)
	mux.HandleFunc("POST /miniapp/browser/session", s.miniappBrowserSession)
	mux.HandleFunc("GET /miniapp/browser/ws", s.miniappBrowserWS)
	if s.Static != nil {
		mux.Handle("/", s.Static)
	}
	return mux
}

// EnsureAdmin creates the fixed admin account on first boot.
// Password: env TGAGENT_ADMIN_PASSWORD, else generated and written to
// data/admin-credentials.txt (0600). Returns generated password if any.
func (s *Server) EnsureAdmin() (string, error) {
	var n int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM admin`).Scan(&n)
	if n > 0 {
		return "", nil
	}
	pw := s.AdminPass
	generated := ""
	if pw == "" {
		pw = secrets.RandomToken(12)
		generated = pw
	}
	hash, err := secrets.HashPassword(pw)
	if err != nil {
		return "", err
	}
	user := s.AdminUser
	if user == "" {
		user = "admin"
	}
	if _, err := s.Store.DB().Exec(`INSERT INTO admin(id,username,pass_hash) VALUES(1,?,?)`, user, hash); err != nil {
		return "", err
	}
	if generated != "" {
		path := filepath.Join(s.DataDir, "admin-credentials.txt")
		_ = os.WriteFile(path, []byte("username: "+user+"\npassword: "+generated+"\n"), 0o600)
	}
	return generated, nil
}

// --- auth ---

func (s *Server) sessionToken() string {
	exp := time.Now().Add(7 * 24 * time.Hour).Unix()
	payload := fmt.Sprintf("admin.%d", exp)
	mac := hmac.New(sha256.New, s.Secrets.Key())
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) validSession(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	mac := hmac.New(sha256.New, s.Secrets.Key())
	mac.Write([]byte(parts[0] + "." + parts[1]))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(parts[2]))
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("tgagent_session")
		if err != nil || !s.validSession(c.Value) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

// readOnly rejects write attempts on settings-only surfaces with 405.
func readOnly(msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": msg})
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if !readJSON(w, r, &in) {
		return
	}
	var user, hash string
	err := s.Store.DB().QueryRow(`SELECT username,pass_hash FROM admin WHERE id=1`).Scan(&user, &hash)
	if err != nil || in.Username != user || !secrets.VerifyPassword(in.Password, hash) {
		writeJSON(w, 401, map[string]any{"error": "invalid credentials"})
		return
	}
	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{Name: "tgagent_session", Value: s.sessionToken(),
		Path: "/", HttpOnly: true, Secure: isHTTPS, SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600})
	writeJSON(w, 200, map[string]any{"ok": true, "username": user})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "tgagent_session", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	var user string
	_ = s.Store.DB().QueryRow(`SELECT username FROM admin WHERE id=1`).Scan(&user)
	writeJSON(w, 200, map[string]any{"username": user})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	var hash string
	_ = s.Store.DB().QueryRow(`SELECT pass_hash FROM admin WHERE id=1`).Scan(&hash)
	if !secrets.VerifyPassword(in.OldPassword, hash) {
		writeJSON(w, 400, map[string]any{"error": "old password incorrect"})
		return
	}
	if len(in.NewPassword) < 8 {
		writeJSON(w, 400, map[string]any{"error": "password too short"})
		return
	}
	nh, err := secrets.HashPassword(in.NewPassword)
	if err != nil {
		writeErr(w, err)
		return
	}
	_, err = s.Store.DB().Exec(`UPDATE admin SET pass_hash=? WHERE id=1`, nh)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, 500, map[string]any{"error": err.Error()})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, 400, map[string]any{"error": "bad json: " + err.Error()})
		return false
	}
	return true
}

func queryMaps(db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, c := range cols {
			switch v := vals[i].(type) {
			case []byte:
				m[c] = string(v)
			default:
				m[c] = v
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func limitParam(r *http.Request, def int) int {
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			return n
		}
	}
	return def
}

var _ = tools.Catalog
var _ = core.LoginState{}
