package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/decision"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
	"tgagent/internal/wallet"
)

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	accounts, _ := queryMaps(s.Store.DB(),
		`SELECT id,name,status,enabled,tg_user_id FROM accounts ORDER BY created_at`)
	for _, a := range accounts {
		if s.TG != nil {
			if b, ok := s.TG.Bridge(fmt.Sprint(a["id"])); ok && b.Connected() {
				a["status"] = "connected"
			}
		}
	}
	count := func(q string) int64 {
		var n int64
		_ = s.Store.DB().QueryRow(q).Scan(&n)
		return n
	}
	var calls, pt, ct, cached int64
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*),COALESCE(SUM(prompt_tokens),0),COALESCE(SUM(completion_tokens),0),COALESCE(SUM(cached_tokens),0)
		FROM usage_logs WHERE date(created_at)=date('now')`).Scan(&calls, &pt, &ct, &cached)
	audit, _ := queryMaps(s.Store.DB(),
		`SELECT id,account_id,initiator,tool,error,created_at FROM audit_logs ORDER BY id DESC LIMIT 20`)
	writeJSON(w, 200, map[string]any{
		"accounts": accounts,
		"counts": map[string]any{
			"accounts":         count(`SELECT COUNT(*) FROM accounts`),
			"routines":         count(`SELECT COUNT(*) FROM routines WHERE enabled=1`),
			"wallets":          count(`SELECT COUNT(*) FROM wallets`),
			"pending_payments": count(`SELECT COUNT(*) FROM payment_intents WHERE status='proposed'`),
			"pending_memories": count(`SELECT COUNT(*) FROM memories WHERE status='pending'`),
		},
		"usage_today": map[string]any{"calls": calls, "prompt_tokens": pt, "completion_tokens": ct,
			"cached_tokens": cached, "cache_hit_rate": cacheHitRate(cached, pt)},
		"recent_audit": audit,
	})
}

// --- accounts ---

type accountIn struct {
	Name             string     `json:"name"`
	Phone            string     `json:"phone"`
	Persona          string     `json:"persona"`
	OperatorUserID   int64      `json:"operator_user_id"`
	ModelProfileID   flexString `json:"model_profile_id"`
	UtilityProfileID flexString `json:"utility_profile_id"`
	// Tool selector profiles (nil = field omitted: keep stored value).
	ToolSelectorProfileID         *flexString `json:"tool_selector_profile_id"`
	ToolSelectorFallbackProfileID *flexString `json:"tool_selector_fallback_profile_id"`
	Enabled                       *bool       `json:"enabled"`
	// AutoBio: ensure the "AI 助理" bio marker on connect (default off;
	// when off, a previously added marker is removed on connect).
	AutoBio *bool `json:"auto_bio"`
	// DailyTokenBudget: per-account daily token cap, 0 = unset/unlimited.
	DailyTokenBudget *int64 `json:"daily_token_budget"`
}

func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(), `SELECT id,name,phone,tg_user_id,api_id,status,persona,
		operator_user_id,model_profile_id,utility_profile_id,enabled,
		COALESCE(tool_selector_profile_id,'') AS tool_selector_profile_id,
		COALESCE(tool_selector_fallback_profile_id,'') AS tool_selector_fallback_profile_id,
		COALESCE(auto_bio,0) AS auto_bio,COALESCE(daily_token_budget,0) AS daily_token_budget,
		(session_enc!='') AS has_session,created_at FROM accounts ORDER BY created_at`)
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, a := range rows {
		if s.TG != nil {
			if b, ok := s.TG.Bridge(fmt.Sprint(a["id"])); ok && b.Connected() {
				a["status"] = "connected"
			}
		}
	}
	writeJSON(w, 200, rows)
}

func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	var in accountIn
	if !readJSON(w, r, &in) {
		return
	}
	if in.DailyTokenBudget != nil && *in.DailyTokenBudget < 0 {
		writeJSON(w, 400, map[string]any{"error": "daily_token_budget must be >= 0"})
		return
	}
	id := secrets.NewID()
	now := store.Now()
	_, err := s.Store.DB().Exec(`INSERT INTO accounts(id,name,phone,persona,operator_user_id,
		model_profile_id,utility_profile_id,enabled,auto_bio,daily_token_budget,
		tool_selector_profile_id,tool_selector_fallback_profile_id,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, in.Name, in.Phone, in.Persona, in.OperatorUserID, string(in.ModelProfileID), string(in.UtilityProfileID),
		boolInt(in.Enabled, 1), boolInt(in.AutoBio, 0), int64Or(in.DailyTokenBudget, 0),
		flexStr(in.ToolSelectorProfileID), flexStr(in.ToolSelectorFallbackProfileID), now, now)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.ensureLettaStores()
	if s.LettaBlocks != nil {
		_, _ = s.LettaBlocks.EnsurePersonaBlock(id, in.Persona)
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

func (s *Server) updateAccount(w http.ResponseWriter, r *http.Request) {
	var in accountIn
	if !readJSON(w, r, &in) {
		return
	}
	if in.DailyTokenBudget != nil && *in.DailyTokenBudget < 0 {
		writeJSON(w, 400, map[string]any{"error": "daily_token_budget must be >= 0"})
		return
	}
	// auto_bio / daily_token_budget only change when the field is sent,
	// so older clients cannot silently reset them.
	_, err := s.Store.DB().Exec(`UPDATE accounts SET name=?,phone=?,persona=?,operator_user_id=?,
		model_profile_id=?,utility_profile_id=?,enabled=?,
		auto_bio=CASE WHEN ? IS NULL THEN auto_bio ELSE ? END,
		daily_token_budget=CASE WHEN ? IS NULL THEN daily_token_budget ELSE ? END,
		tool_selector_profile_id=CASE WHEN ? IS NULL THEN tool_selector_profile_id ELSE ? END,
		tool_selector_fallback_profile_id=CASE WHEN ? IS NULL THEN tool_selector_fallback_profile_id ELSE ? END,
		updated_at=? WHERE id=?`,
		in.Name, in.Phone, in.Persona, in.OperatorUserID, string(in.ModelProfileID), string(in.UtilityProfileID),
		boolInt(in.Enabled, 1),
		boolPtrInt(in.AutoBio), boolPtrInt(in.AutoBio),
		in.DailyTokenBudget, in.DailyTokenBudget,
		flexPtrStr(in.ToolSelectorProfileID), flexPtrStr(in.ToolSelectorProfileID),
		flexPtrStr(in.ToolSelectorFallbackProfileID), flexPtrStr(in.ToolSelectorFallbackProfileID),
		store.Now(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	s.ensureLettaStores()
	if s.LettaBlocks != nil {
		_ = s.LettaBlocks.SyncPersonaFromAccount(r.PathValue("id"), in.Persona, "admin")
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.TG != nil {
		s.TG.Stop(id)
	}
	_, err := s.Store.DB().Exec(`DELETE FROM accounts WHERE id=?`, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// StartAccount connects an account from stored session (also used at boot).
func (s *Server) StartAccount(ctx context.Context, id string) error {
	if s.TG == nil {
		return fmt.Errorf("telegram manager unavailable")
	}
	var apiID int
	var apiHashEnc, sessionEnc string
	var operatorID int64
	err := s.Store.DB().QueryRow(`SELECT api_id,api_hash_enc,session_enc,operator_user_id FROM accounts WHERE id=?`, id).
		Scan(&apiID, &apiHashEnc, &sessionEnc, &operatorID)
	if err != nil {
		return err
	}
	if sessionEnc == "" {
		return fmt.Errorf("account has no telegram session; login first")
	}
	apiHash, _ := s.Secrets.DecryptString(apiHashEnc)
	session, err := s.Secrets.DecryptBytes(sessionEnc)
	if err != nil {
		return err
	}
	if err := s.TG.Start(ctx, TGConfig{AccountID: id, APIID: apiID, APIHash: apiHash,
		Session: session, OperatorUserID: operatorID}); err != nil {
		return err
	}
	_, _ = s.Store.DB().Exec(`UPDATE accounts SET status='connected',updated_at=? WHERE id=?`, store.Now(), id)
	return nil
}

func (s *Server) startAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.StartAccount(context.Background(), r.PathValue("id")); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) stopAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.TG != nil {
		s.TG.Stop(id)
	}
	_, _ = s.Store.DB().Exec(`UPDATE accounts SET status='stopped',updated_at=? WHERE id=?`, store.Now(), id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) dialogs(w http.ResponseWriter, r *http.Request) {
	if s.TG == nil {
		writeJSON(w, 400, map[string]any{"error": "telegram unavailable"})
		return
	}
	b, ok := s.TG.Bridge(r.PathValue("id"))
	if !ok || !b.Connected() {
		writeJSON(w, 400, map[string]any{"error": "account not connected"})
		return
	}
	ds, err := b.Dialogs(r.Context(), 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, ds)
}

// --- telegram login wizard ---

type loginIn struct {
	APIID    int    `json:"api_id"`
	APIHash  string `json:"api_hash"`
	Phone    string `json:"phone"`
	Code     string `json:"code"`
	Password string `json:"password"`
}

func (s *Server) saveAPICreds(id string, in loginIn) (int, string, error) {
	var apiID int
	var hashEnc string
	_ = s.Store.DB().QueryRow(`SELECT api_id,api_hash_enc FROM accounts WHERE id=?`, id).Scan(&apiID, &hashEnc)
	if in.APIID != 0 {
		apiID = in.APIID
	}
	apiHash := in.APIHash
	if apiHash == "" && hashEnc != "" {
		apiHash, _ = s.Secrets.DecryptString(hashEnc)
	}
	if apiID == 0 || apiHash == "" {
		return 0, "", fmt.Errorf("api_id/api_hash required (from my.telegram.org)")
	}
	enc, err := s.Secrets.EncryptString(apiHash)
	if err != nil {
		return 0, "", err
	}
	_, err = s.Store.DB().Exec(`UPDATE accounts SET api_id=?,api_hash_enc=?,phone=CASE WHEN ?!='' THEN ? ELSE phone END,updated_at=? WHERE id=?`,
		apiID, enc, in.Phone, in.Phone, store.Now(), id)
	return apiID, apiHash, err
}

func (s *Server) loginQR(w http.ResponseWriter, r *http.Request) {
	var in loginIn
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	apiID, apiHash, err := s.saveAPICreds(id, in)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	if err := s.TG.LoginQR(context.Background(), id, apiID, apiHash); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, s.TG.LoginState(id))
}

func (s *Server) loginPhone(w http.ResponseWriter, r *http.Request) {
	var in loginIn
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	apiID, apiHash, err := s.saveAPICreds(id, in)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	if err := s.TG.LoginPhone(context.Background(), id, apiID, apiHash, in.Phone); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, s.TG.LoginState(id))
}

func (s *Server) loginCode(w http.ResponseWriter, r *http.Request) {
	var in loginIn
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if err := s.TG.LoginCode(context.Background(), id, in.Code); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	s.afterLogin(id)
	writeJSON(w, 200, s.TG.LoginState(id))
}

func (s *Server) login2FA(w http.ResponseWriter, r *http.Request) {
	var in loginIn
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if err := s.TG.Login2FA(context.Background(), id, in.Password); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	s.afterLogin(id)
	writeJSON(w, 200, s.TG.LoginState(id))
}

func (s *Server) loginState(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st := s.TG.LoginState(id)
	if st.Stage == "done" {
		s.afterLogin(id)
	}
	writeJSON(w, 200, st)
}

func (s *Server) afterLogin(id string) {
	st := s.TG.LoginState(id)
	if st.UserID != 0 {
		_, _ = s.Store.DB().Exec(`UPDATE accounts SET tg_user_id=?,status='connected',updated_at=? WHERE id=?`,
			st.UserID, store.Now(), id)
	}
	// The wizard bridge has OperatorUserID=0; restart once from the saved
	// session so operator detection works. Guard against loginState polling.
	s.mu.Lock()
	if s.restarted == nil {
		s.restarted = map[string]int64{}
	}
	already := s.restarted[id] == st.UserID && st.UserID != 0
	if st.UserID != 0 {
		s.restarted[id] = st.UserID
	}
	s.mu.Unlock()
	if st.Stage == "done" && !already {
		go func() {
			// Session is saved via saveSession callback during login;
			// give it a moment, then restart with operator id.
			time.Sleep(500 * time.Millisecond)
			if err := s.StartAccount(context.Background(), id); err != nil {
				s.Store.Log("warn", "restart after login: "+err.Error())
			}
		}()
	}
}

// --- model profiles ---

type profileIn struct {
	Name        string  `json:"name"`
	Provider    string  `json:"provider"`
	BaseURL     string  `json:"base_url"`
	Model       string  `json:"model"`
	APIKey      string  `json:"api_key"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
	// Thinking: nil = omitted (create: default on; update: unchanged).
	Thinking *bool `json:"thinking"`
}

func (s *Server) listProfiles(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(), `SELECT id,name,provider,base_url,model,
		(api_key_enc!='') AS has_key,temperature,max_tokens,COALESCE(thinking,1) AS thinking,created_at FROM model_profiles ORDER BY created_at`)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) createProfile(w http.ResponseWriter, r *http.Request) {
	var in profileIn
	if !readJSON(w, r, &in) {
		return
	}
	enc, _ := s.Secrets.EncryptString(in.APIKey)
	id := secrets.NewID()
	_, err := s.Store.DB().Exec(`INSERT INTO model_profiles(id,name,provider,base_url,model,api_key_enc,temperature,max_tokens,thinking,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, id, in.Name, in.Provider, in.BaseURL, in.Model, enc, in.Temperature, in.MaxTokens, boolInt(in.Thinking, 1), store.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

func (s *Server) updateProfile(w http.ResponseWriter, r *http.Request) {
	var in profileIn
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if in.APIKey != "" {
		enc, _ := s.Secrets.EncryptString(in.APIKey)
		_, err := s.Store.DB().Exec(`UPDATE model_profiles SET name=?,provider=?,base_url=?,model=?,api_key_enc=?,temperature=?,max_tokens=?,
				thinking=CASE WHEN ? IS NULL THEN thinking ELSE ? END WHERE id=?`,
			in.Name, in.Provider, in.BaseURL, in.Model, enc, in.Temperature, in.MaxTokens,
			boolPtrInt(in.Thinking), boolPtrInt(in.Thinking), id)
		if err != nil {
			writeErr(w, err)
			return
		}
	} else {
		_, err := s.Store.DB().Exec(`UPDATE model_profiles SET name=?,provider=?,base_url=?,model=?,temperature=?,max_tokens=?,
				thinking=CASE WHEN ? IS NULL THEN thinking ELSE ? END WHERE id=?`,
			in.Name, in.Provider, in.BaseURL, in.Model, in.Temperature, in.MaxTokens,
			boolPtrInt(in.Thinking), boolPtrInt(in.Thinking), id)
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteProfile(w http.ResponseWriter, r *http.Request) {
	_, err := s.Store.DB().Exec(`DELETE FROM model_profiles WHERE id=?`, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- generic CRUD helpers for simple tables ---

func (s *Server) listByAccount(w http.ResponseWriter, r *http.Request, table, cols string) {
	rows, err := queryMaps(s.Store.DB(),
		fmt.Sprintf(`SELECT %s FROM %s WHERE account_id=? ORDER BY created_at`, cols, table),
		r.URL.Query().Get("account_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) deleteRow(w http.ResponseWriter, r *http.Request, table string) {
	_, err := s.Store.DB().Exec(fmt.Sprintf(`DELETE FROM %s WHERE id=?`, table), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// skills
type skillIn struct {
	AccountID string `json:"account_id"`
	Name      string `json:"name"`
	Summary   string `json:"summary"`
	Content   string `json:"content"`
	Enabled   *bool  `json:"enabled"`
}

// flexString accepts JSON string or number.
// flexStr returns the string value of an optional flexString ("" if nil).
func flexStr(f *flexString) string {
	if f == nil {
		return ""
	}
	return string(*f)
}

// flexPtrStr returns nil when the field was omitted, else its string value,
// so omitted fields keep their stored value on update.
func flexPtrStr(f *flexString) any {
	if f == nil {
		return nil
	}
	return string(*f)
}

type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	if n.String() == "0" {
		*f = ""
		return nil
	}
	*f = flexString(n.String())
	return nil
}

// flexArgs accepts string or string array (joined by space).
type flexArgs string

func (f *flexArgs) UnmarshalJSON(b []byte) error {
	var arr []string
	if json.Unmarshal(b, &arr) == nil {
		*f = flexArgs(strings.Join(arr, " "))
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	*f = flexArgs(s)
	return nil
}

func boolInt(b *bool, def int) int {
	if b == nil {
		return def
	}
	if *b {
		return 1
	}
	return 0
}

// boolPtrInt returns nil for nil (SQL NULL) so CASE WHEN ? IS NULL works.
func boolPtrInt(b *bool) any {
	if b == nil {
		return nil
	}
	if *b {
		return 1
	}
	return 0
}

func int64Or(v *int64, def int64) int64 {
	if v == nil {
		return def
	}
	return *v
}

func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	s.listByAccount(w, r, "skills", "id,account_id,name,summary,content,enabled,created_at")
}
func (s *Server) createSkill(w http.ResponseWriter, r *http.Request) {
	var in skillIn
	if !readJSON(w, r, &in) {
		return
	}
	id := secrets.NewID()
	_, err := s.Store.DB().Exec(`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, in.AccountID, in.Name, in.Summary, in.Content, boolInt(in.Enabled, 1), store.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}
func (s *Server) updateSkill(w http.ResponseWriter, r *http.Request) {
	var in skillIn
	if !readJSON(w, r, &in) {
		return
	}
	_, err := s.Store.DB().Exec(`UPDATE skills SET name=?,summary=?,content=?,enabled=? WHERE id=?`,
		in.Name, in.Summary, in.Content, boolInt(in.Enabled, 1), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) deleteSkill(w http.ResponseWriter, r *http.Request) { s.deleteRow(w, r, "skills") }

// chat policies
type policyIn struct {
	AccountID  string `json:"account_id"`
	ChatID     int64  `json:"chat_id"`
	ChatType   string `json:"chat_type"`
	Title      string `json:"title"`
	Accepted   *bool  `json:"accepted"`
	FullAccess *bool  `json:"full_access"`
	Selective  *bool  `json:"selective"`
	Rules      string `json:"rules"`
	// SelectiveConditions: natural-language conditions for replying in a
	// selective group to messages that neither @mention nor reply to the
	// assistant. Pointer so older clients that omit it keep the stored value.
	SelectiveConditions   *string `json:"selective_conditions"`
	SamplingMode          *string `json:"sampling_mode"`
	SamplingIntervalMin   *int    `json:"sampling_interval_min"`
	DebounceSec           *int    `json:"debounce_sec"`
	LookbackCount         *int    `json:"lookback_count"`
	MaxConcurrentSessions *int    `json:"max_concurrent_sessions"`
}

func validatePolicySampling(in *policyIn) string {
	if in.SamplingMode != nil {
		m := strings.ToLower(strings.TrimSpace(*in.SamplingMode))
		switch m {
		case "", "realtime", "interval", "mention_only":
			*in.SamplingMode = m
		default:
			return "sampling_mode must be '', realtime, interval, or mention_only"
		}
	}
	if in.SamplingIntervalMin != nil && (*in.SamplingIntervalMin < 0 || *in.SamplingIntervalMin > 1440) {
		return "sampling_interval_min must be between 0 and 1440"
	}
	if in.DebounceSec != nil && (*in.DebounceSec < 0 || *in.DebounceSec > 60) {
		return "debounce_sec must be between 0 and 60"
	}
	if in.LookbackCount != nil && (*in.LookbackCount < 0 || *in.LookbackCount > 200) {
		return "lookback_count must be between 0 and 200"
	}
	if in.MaxConcurrentSessions != nil && (*in.MaxConcurrentSessions < 0 || *in.MaxConcurrentSessions > 10) {
		return "max_concurrent_sessions must be between 0 and 10"
	}
	return ""
}

func (s *Server) listPolicies(w http.ResponseWriter, r *http.Request) {
	s.listByAccount(w, r, "chat_policies",
		"id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,selective_conditions,"+
			"sampling_mode,sampling_interval_min,debounce_sec,lookback_count,max_concurrent_sessions,last_processed_msg_id,created_at")
}
func (s *Server) createPolicy(w http.ResponseWriter, r *http.Request) {
	var in policyIn
	if !readJSON(w, r, &in) {
		return
	}
	if msg := validatePolicySampling(&in); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
		return
	}
	id := secrets.NewID()
	conds := ""
	if in.SelectiveConditions != nil {
		conds = *in.SelectiveConditions
	}
	sm := ""
	if in.SamplingMode != nil {
		sm = *in.SamplingMode
	}
	intMin, debSec, lbCnt, maxSess := 0, 0, 0, 0
	if in.SamplingIntervalMin != nil {
		intMin = *in.SamplingIntervalMin
	}
	if in.DebounceSec != nil {
		debSec = *in.DebounceSec
	}
	if in.LookbackCount != nil {
		lbCnt = *in.LookbackCount
	}
	if in.MaxConcurrentSessions != nil {
		maxSess = *in.MaxConcurrentSessions
	}
	q := `INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,selective_conditions,
		sampling_mode,sampling_interval_min,debounce_sec,lookback_count,max_concurrent_sessions,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(account_id,chat_id) DO UPDATE SET
		chat_type=excluded.chat_type,title=excluded.title,accepted=excluded.accepted,
		full_access=excluded.full_access,selective=excluded.selective,rules=excluded.rules`
	if in.SelectiveConditions != nil {
		q += `,selective_conditions=excluded.selective_conditions`
	}
	if in.SamplingMode != nil {
		q += `,sampling_mode=excluded.sampling_mode`
	}
	if in.SamplingIntervalMin != nil {
		q += `,sampling_interval_min=excluded.sampling_interval_min`
	}
	if in.DebounceSec != nil {
		q += `,debounce_sec=excluded.debounce_sec`
	}
	if in.LookbackCount != nil {
		q += `,lookback_count=excluded.lookback_count`
	}
	if in.MaxConcurrentSessions != nil {
		q += `,max_concurrent_sessions=excluded.max_concurrent_sessions`
	}
	_, err := s.Store.DB().Exec(q,
		id, in.AccountID, in.ChatID, in.ChatType, in.Title, boolInt(in.Accepted, 1),
		boolInt(in.FullAccess, 0), boolInt(in.Selective, 1), in.Rules, conds,
		sm, intMin, debSec, lbCnt, maxSess, store.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}
func (s *Server) updatePolicy(w http.ResponseWriter, r *http.Request) {
	var in policyIn
	if !readJSON(w, r, &in) {
		return
	}
	if msg := validatePolicySampling(&in); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
		return
	}
	sets := []string{"chat_type=?", "title=?", "accepted=?", "full_access=?", "selective=?", "rules=?"}
	args := []any{in.ChatType, in.Title, boolInt(in.Accepted, 1), boolInt(in.FullAccess, 0), boolInt(in.Selective, 1), in.Rules}
	if in.SelectiveConditions != nil {
		sets = append(sets, "selective_conditions=?")
		args = append(args, *in.SelectiveConditions)
	}
	if in.SamplingMode != nil {
		sets = append(sets, "sampling_mode=?")
		args = append(args, *in.SamplingMode)
	}
	if in.SamplingIntervalMin != nil {
		sets = append(sets, "sampling_interval_min=?")
		args = append(args, *in.SamplingIntervalMin)
	}
	if in.DebounceSec != nil {
		sets = append(sets, "debounce_sec=?")
		args = append(args, *in.DebounceSec)
	}
	if in.LookbackCount != nil {
		sets = append(sets, "lookback_count=?")
		args = append(args, *in.LookbackCount)
	}
	if in.MaxConcurrentSessions != nil {
		sets = append(sets, "max_concurrent_sessions=?")
		args = append(args, *in.MaxConcurrentSessions)
	}
	args = append(args, r.PathValue("id"))
	_, err := s.Store.DB().Exec("UPDATE chat_policies SET "+strings.Join(sets, ",")+" WHERE id=?", args...)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) deletePolicy(w http.ResponseWriter, r *http.Request) {
	s.deleteRow(w, r, "chat_policies")
}

// tool permissions
func (s *Server) getToolPerms(w http.ResponseWriter, r *http.Request) {
	accountID := r.URL.Query().Get("account_id")
	disabled := map[string]bool{}
	rows, _ := s.Store.DB().Query(`SELECT tool_name,enabled FROM tool_permissions WHERE account_id=?`, accountID)
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var name string
			var en int
			if rows.Scan(&name, &en) == nil && en == 0 {
				disabled[name] = true
			}
		}
	}
	type perm struct {
		ToolName    string `json:"tool_name"`
		Description string `json:"description"`
		Category    string `json:"category"`
		Enabled     bool   `json:"enabled"`
	}
	out := []perm{}
	for _, spec := range tools.Catalog() {
		out = append(out, perm{spec.Name, spec.Desc, spec.Category, !disabled[spec.Name]})
	}
	writeJSON(w, 200, out)
}

func (s *Server) putToolPerms(w http.ResponseWriter, r *http.Request) {
	accountID := r.URL.Query().Get("account_id")
	var in []struct {
		ToolName string `json:"tool_name"`
		Enabled  bool   `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	for _, p := range in {
		en := 0
		if p.Enabled {
			en = 1
		}
		_, err := s.Store.DB().Exec(`INSERT INTO tool_permissions(account_id,tool_name,enabled) VALUES(?,?,?)
			ON CONFLICT(account_id,tool_name) DO UPDATE SET enabled=excluded.enabled`, accountID, p.ToolName, en)
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// MCP servers
type mcpIn struct {
	AccountID string   `json:"account_id"`
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	Command   string   `json:"command"`
	Args      flexArgs `json:"args"`
	URL       string   `json:"url"`
	Enabled   *bool    `json:"enabled"`
}

func (s *Server) listMCP(w http.ResponseWriter, r *http.Request) {
	s.listByAccount(w, r, "mcp_servers", "id,account_id,name,transport,command,args,url,enabled,created_at")
}
func (s *Server) createMCP(w http.ResponseWriter, r *http.Request) {
	var in mcpIn
	if !readJSON(w, r, &in) {
		return
	}
	id := secrets.NewID()
	_, err := s.Store.DB().Exec(`INSERT INTO mcp_servers(id,account_id,name,transport,command,args,url,enabled,created_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, id, in.AccountID, in.Name, in.Transport, in.Command, string(in.Args), in.URL,
		boolInt(in.Enabled, 1), store.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}
func (s *Server) updateMCP(w http.ResponseWriter, r *http.Request) {
	var in mcpIn
	if !readJSON(w, r, &in) {
		return
	}
	_, err := s.Store.DB().Exec(`UPDATE mcp_servers SET name=?,transport=?,command=?,args=?,url=?,enabled=? WHERE id=?`,
		in.Name, in.Transport, in.Command, string(in.Args), in.URL, boolInt(in.Enabled, 1), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) deleteMCP(w http.ResponseWriter, r *http.Request) { s.deleteRow(w, r, "mcp_servers") }

// wallets
func (s *Server) listWallets(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 200, []any{})
		return
	}
	ws, err := s.Wallet.ListWallets()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, ws)
}

func (s *Server) createWallet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Label       string     `json:"label"`
		Chain       string     `json:"chain"`
		PrivateKey  string     `json:"private_key"`
		LimitSingle flexString `json:"limit_single"`
		LimitDaily  flexString `json:"limit_daily"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	wal, err := s.Wallet.CreateWallet(in.Label, in.Chain, in.PrivateKey, string(in.LimitSingle), string(in.LimitDaily))
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, wal)
}

func (s *Server) deleteWallet(w http.ResponseWriter, r *http.Request) {
	if err := s.Wallet.DeleteWallet(r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) walletBalances(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	bs, err := s.Wallet.Balances(ctx, r.PathValue("id"))
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, bs)
}

func (s *Server) listAddressBook(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(), `SELECT id,label,chain,address,created_at FROM address_book ORDER BY created_at`)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) createAddressBook(w http.ResponseWriter, r *http.Request) {
	var in struct{ Label, Chain, Address string }
	if !readJSON(w, r, &in) {
		return
	}
	id := secrets.NewID()
	_, err := s.Store.DB().Exec(`INSERT INTO address_book(id,label,chain,address,created_at) VALUES(?,?,?,?,?)`,
		id, in.Label, in.Chain, in.Address, store.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}
func (s *Server) deleteAddressBook(w http.ResponseWriter, r *http.Request) {
	s.deleteRow(w, r, "address_book")
}

func (s *Server) listIntents(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 200, []any{})
		return
	}
	intents, err := s.Wallet.ListIntents(limitParam(r, 100))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, intents)
}

// routines are read-only in the admin backend (see api.go): schedules
// are created/edited/deleted through Telegram tools/commands.
func (s *Server) listRoutines(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Scheduler.List(r.URL.Query().Get("account_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if rs == nil {
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, rs)
}

// proactive watchlist: operator-maintained via the watch_manage
// Telegram tool; the backend can inspect and delete items.
func (s *Server) listWatchlist(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(),
		`SELECT id,account_id,chat_id,title,prompt,interval_hours,enabled,
		        last_run_at,last_task_id,created_at
		 FROM dispatch_watchlist ORDER BY created_at ASC LIMIT ?`,
		limitParam(r, 200))
	if err != nil {
		// Table is created lazily by the dispatch registry; an
		// untouched install simply has no watchlist yet.
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) deleteWatchItem(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.DB().Exec(`DELETE FROM dispatch_watchlist WHERE id=?`, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, 404, map[string]any{"error": "watch item not found"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// approval grants: standing approvals created through the Telegram
// approval flow (including kind='taint' scoped grants). The backend
// can inspect and revoke them; it cannot create them.
func (s *Server) listApprovalGrants(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(),
		`SELECT id,account_id,kind,scope,chat_id,pattern,created_at,COALESCE(expires_at,'') AS expires_at
		 FROM approval_grants ORDER BY created_at DESC, id DESC LIMIT ?`,
		limitParam(r, 200))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) deleteApprovalGrant(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.DB().Exec(`DELETE FROM approval_grants WHERE id=?`, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, 404, map[string]any{"error": "approval grant not found"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// observability
func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(), `SELECT id,account_id,initiator,tool,args,result,error,status,COALESCE(task_id,'') AS task_id,created_at
		FROM audit_logs ORDER BY id DESC LIMIT ?`, limitParam(r, 100))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	rows, err := queryMaps(s.Store.DB(), `SELECT model,COUNT(*) AS calls,
		SUM(prompt_tokens) AS prompt_tokens,SUM(completion_tokens) AS completion_tokens,
		COALESCE(SUM(cached_tokens),0) AS cached_tokens
		FROM usage_logs GROUP BY model ORDER BY calls DESC`)
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, row := range rows {
		row["cache_hit_rate"] = cacheHitRate(toInt64(row["cached_tokens"]), toInt64(row["prompt_tokens"]))
	}
	writeJSON(w, 200, rows)
}

// logs lists app_logs entries (newest first). Optional ?level=error|warn|info
// filters by level; account_id/chat_id attribute chat-scoped errors.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q := `SELECT id,level,message,COALESCE(account_id,'') AS account_id,COALESCE(chat_id,0) AS chat_id,created_at FROM app_logs`
	args := []any{}
	if lvl := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level"))); lvl != "" {
		q += ` WHERE level=?`
		args = append(args, lvl)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limitParam(r, 100))
	rows, err := queryMaps(s.Store.DB(), q, args...)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) listMemories(w http.ResponseWriter, r *http.Request) {
	ms, err := s.Memory.ListFull(r.URL.Query().Get("account_id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if ms == nil {
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, ms)
}

// WalletConnect payment requests
func (s *Server) listWCPayments(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 200, []any{})
		return
	}
	list, err := s.Wallet.ListWCPayments(limitParam(r, 50))
	if err != nil {
		writeErr(w, err)
		return
	}
	if list == nil {
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, list)
}

func (s *Server) createWCPayment(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 503, map[string]any{"error": "wallet service unavailable"})
		return
	}
	var in wallet.WCRequestInput
	if !readJSON(w, r, &in) {
		return
	}
	req, err := s.Wallet.RequestWCPayment(r.Context(), in)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 201, req)
}

func (s *Server) getWCPayment(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 503, map[string]any{"error": "wallet service unavailable"})
		return
	}
	req, err := s.Wallet.GetWCPayment(r.PathValue("id"))
	if err != nil {
		writeJSON(w, 404, map[string]any{"error": "payment request not found"})
		return
	}
	writeJSON(w, 200, req)
}

func (s *Server) cancelWCPayment(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		writeJSON(w, 503, map[string]any{"error": "wallet service unavailable"})
		return
	}
	req, err := s.Wallet.CancelWCPayment(r.PathValue("id"))
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, req)
}

func (s *Server) wcPaymentQR(w http.ResponseWriter, r *http.Request) {
	if s.Wallet == nil {
		http.NotFound(w, r)
		return
	}
	req, err := s.Wallet.GetWCPayment(r.PathValue("id"))
	if err != nil || req.QRPath == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	http.ServeFile(w, r, req.QRPath)
}

// settings
func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	wcPID := s.Store.GetSetting("walletconnect_project_id")
	if wcPID == "" && s.Wallet != nil {
		wcPID = s.Wallet.WCProjectID()
	}
	writeJSON(w, 200, map[string]any{
		"global_instructions":               s.Store.GetSetting("global_instructions"),
		"web_search_url":                    s.Store.GetSetting("web_search_url"),
		"energy_provider":                   s.Store.GetSetting("energy_provider"),
		"eth_rpc_url":                       s.Store.GetSetting("eth_rpc_url"),
		"walletconnect_project_id":          wcPID,
		"tron_grid_api_key_set":             s.Store.GetSetting("tron_grid_api_key_enc") != "",
		"cursor_api_key_set":                s.Store.GetSetting("cursor_api_key_enc") != "",
		"cursor_repo_url":                   settingOrDefault(s.Store.GetSetting(tools.CursorRepoURLSettingKey), tools.DefaultCursorRepoURL),
		"cursor_repo_ref":                   settingOrDefault(s.Store.GetSetting(tools.CursorRepoRefSettingKey), tools.DefaultCursorRepoRef),
		"cursor_env_type":                   settingOrDefault(s.Store.GetSetting(tools.CursorEnvTypeSettingKey), tools.DefaultCursorEnvType),
		"cursor_env_name":                   settingOrDefault(s.Store.GetSetting(tools.CursorEnvNameSettingKey), tools.DefaultCursorEnvName),
		"cursor_model":                      s.Store.GetSetting(tools.CursorModelSettingKey),
		"cursor_project_repos":              s.Store.GetSetting(tools.CursorProjectReposSettingKey),
		"tronsave_api_key_set":              s.Store.GetSetting("tronsave_api_key_enc") != "",
		"catfee_api_key_set":                s.Store.GetSetting("catfee_api_key_enc") != "",
		"helper_bot_token_set":              s.Store.GetSetting("helper_bot_token_enc") != "",
		"helper_bot_username":               s.helperBotUsername(),
		"public_base_url":                   s.Store.GetSetting("public_base_url"),
		"helper_bot_app_short_name":         s.Store.GetSetting("helper_bot_app_short_name"),
		"helper_bot_browser_app_short_name": s.Store.GetSetting("helper_bot_browser_app_short_name"),
		"helper_bot_main_app_enabled":       s.Store.GetSetting("helper_bot_main_app_enabled"),

		"memory_retrieval_mode":        memoryModeOrLegacy(s.Store.GetSetting("memory_retrieval_mode")),
		"memory_embedding_provider":    s.Store.GetSetting("memory_embedding_provider"),
		"memory_embedding_profile_id":  s.Store.GetSetting("memory_embedding_profile_id"),
		"memory_embedding_base_url":    s.Store.GetSetting("memory_embedding_base_url"),
		"memory_embedding_model":       s.Store.GetSetting("memory_embedding_model"),
		"memory_embedding_api_key_set": s.Store.GetSetting("memory_embedding_api_key_enc") != "",
		"memory_retrieval_top_k":       s.Store.GetSetting("memory_retrieval_top_k"),
		"memory_core_max_items":        s.Store.GetSetting("memory_core_max_items"),
		"memory_core_max_runes":        s.Store.GetSetting("memory_core_max_runes"),
		"memory_learning_profile_id":   s.Store.GetSetting("memory_learning_profile_id"),
		"memory_embedding_resolved":    s.Memory.EmbeddingStatus(),

		"decision_provider":          decision.NormalizeProvider(s.Store.GetSetting("decision_provider")),
		"gemini_api_key_set":         s.Store.GetSetting("gemini_api_key_enc") != "",
		"gemini_decision_model":      s.Store.GetSetting("gemini_decision_model"),
		"cloudflare_account_id":      s.Store.GetSetting("cloudflare_account_id"),
		"cloudflare_api_token_set":   s.Store.GetSetting("cloudflare_api_token_enc") != "",
		"clef_model":                 s.Store.GetSetting("clef_model"),
		"decision_tool_selection":    boolSettingStr(s.Store.GetSetting("decision_tool_selection")),
		"decision_selective_reply":   boolSettingStr(s.Store.GetSetting("decision_selective_reply")),
		"decision_memory_rerank":     boolSettingStr(s.Store.GetSetting("decision_memory_rerank")),
		"decision_tool_threshold":    s.Store.GetSetting("decision_tool_threshold"),
		"decision_reply_threshold":   s.Store.GetSetting("decision_reply_threshold"),
		"decision_memory_threshold":  s.Store.GetSetting("decision_memory_threshold"),
		"decision_memory_candidates": s.Store.GetSetting("decision_memory_candidates"),

		"chat_default_sampling_mode":           s.Store.GetSetting("chat_default_sampling_mode"),
		"chat_default_sampling_interval_min":   s.Store.GetSetting("chat_default_sampling_interval_min"),
		"chat_default_debounce_sec":            s.Store.GetSetting("chat_default_debounce_sec"),
		"chat_default_lookback_count":          s.Store.GetSetting("chat_default_lookback_count"),
		"chat_default_max_concurrent_sessions": s.Store.GetSetting("chat_default_max_concurrent_sessions"),
		"chat_default_reply_strategy":          s.Store.GetSetting("chat_default_reply_strategy"),

		// Dispatcher switches, read-only (audit M17): current raw
		// value, effective value after defaults, and the default.
		// Changing them is still a settings-table edit; the
		// dispatcher_enabled flag itself takes effect without a
		// restart (heartbeat tick degrades to delivery-only
		//收尾 when off), while dispatch_heartbeat_seconds
		// interval changes need a restart.
		"dispatch_settings": s.dispatchSettingsView(),
	})
}

// dispatchSettingsView renders every dispatcher setting with its
// raw stored value ("" = unset), the effective value the pipeline
// will use, and the built-in default. Boolean parsing matches
// pipeline.dispatchSettingBool: 1/true/yes/on, 0/false/no/off,
// anything else falls back to the default.
func (s *Server) dispatchSettingsView() map[string]any {
	boolView := func(key string, def bool) map[string]any {
		raw := s.Store.GetSetting(key)
		eff := def
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "yes", "on":
			eff = true
		case "0", "false", "no", "off":
			eff = false
		}
		return map[string]any{"value": raw, "effective": eff, "default": def}
	}
	intView := func(key string, def int) map[string]any {
		raw := s.Store.GetSetting(key)
		eff := def
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			eff = n
		}
		return map[string]any{"value": raw, "effective": eff, "default": def}
	}
	tz := s.Store.GetSetting("dispatch_report_timezone")
	tzEff := tz
	if strings.TrimSpace(tzEff) == "" {
		tzEff = "Asia/Taipei"
	}
	return map[string]any{
		"dispatcher_enabled":            boolView("dispatcher_enabled", true),
		"dispatch_report_judge":         boolView("dispatch_report_judge", false),
		"dispatch_proposal_autoapprove": boolView("dispatch_proposal_autoapprove", false),
		"dispatch_proactive_enabled":    boolView("dispatch_proactive_enabled", false),
		"dispatch_stale_steer_first":    boolView("dispatch_stale_steer_first", true),
		"taint_lite_enabled":            boolView("taint_lite_enabled", true),
		"dispatch_merge_window_seconds": intView("dispatch_merge_window_seconds", 60),
		"dispatch_heartbeat_seconds":    intView("dispatch_heartbeat_seconds", 30),
		"dispatch_quiet_start":          intView("dispatch_quiet_start", 0),
		"dispatch_quiet_end":            intView("dispatch_quiet_end", 7),
		"dispatch_digest_hour":          intView("dispatch_digest_hour", 8),
		"dispatch_proactive_daily_cap":  intView("dispatch_proactive_daily_cap", 3),
		"dispatch_patrol_token_budget":  intView("dispatch_patrol_token_budget", 20000),
		"dispatch_report_timezone":      map[string]any{"value": tz, "effective": tzEff, "default": "Asia/Taipei"},
		"restart_required_for":          "dispatch_heartbeat_seconds interval change only; dispatcher_enabled flips live (off = delivery-only收尾 for existing tasks)",
		"daily_budget_note":             "per-account daily_token_budget=0 means unlimited: the 20% foreground reserve only applies once a daily budget is configured on the account",
	}
}

func boolSettingStr(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return "true"
	default:
		return "false"
	}
}

func memoryModeOrLegacy(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), "retrieval") {
		return "retrieval"
	}
	return "legacy"
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	var in map[string]string
	if !readJSON(w, r, &in) {
		return
	}
	for _, k := range []string{"global_instructions", "web_search_url", "energy_provider", "eth_rpc_url", "walletconnect_project_id", "public_base_url", "helper_bot_app_short_name", "helper_bot_browser_app_short_name", "helper_bot_main_app_enabled", tools.CursorRepoURLSettingKey, tools.CursorRepoRefSettingKey, tools.CursorEnvTypeSettingKey, tools.CursorEnvNameSettingKey, tools.CursorModelSettingKey, tools.CursorProjectReposSettingKey} {
		if v, ok := in[k]; ok {
			_ = s.Store.SetSetting(k, strings.TrimSpace(v))
		}
	}
	if v, ok := in["memory_retrieval_mode"]; ok {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "legacy" && v != "retrieval" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "memory_retrieval_mode must be legacy or retrieval"})
			return
		}
		_ = s.Store.SetSetting("memory_retrieval_mode", v)
	}
	if v, ok := in["memory_embedding_provider"]; ok {
		v = strings.ToLower(strings.TrimSpace(v))
		switch v {
		case "", "auto", "openai", "ollama", "off":
			if v == "auto" {
				v = ""
			}
			_ = s.Store.SetSetting("memory_embedding_provider", v)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "memory_embedding_provider must be auto, openai, ollama or off"})
			return
		}
	}
	for _, k := range []string{"memory_embedding_profile_id", "memory_embedding_base_url", "memory_embedding_model", "memory_learning_profile_id"} {
		if v, ok := in[k]; ok {
			_ = s.Store.SetSetting(k, strings.TrimSpace(v))
		}
	}
	for _, k := range []string{"memory_retrieval_top_k", "memory_core_max_items", "memory_core_max_runes"} {
		if v, ok := in[k]; ok {
			v = strings.TrimSpace(v)
			if v != "" {
				if n, err := strconv.Atoi(v); err != nil || n <= 0 || n > 100000 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": k + " must be a positive integer"})
					return
				}
			}
			_ = s.Store.SetSetting(k, v)
		}
	}
	if v, ok := in["decision_provider"]; ok {
		v = strings.ToLower(strings.TrimSpace(v))
		switch v {
		case "", "off", "gemini", "cloudflare":
			if v == "" {
				v = "off"
			}
			_ = s.Store.SetSetting("decision_provider", v)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "decision_provider must be off, gemini or cloudflare"})
			return
		}
	}
	for _, k := range []string{"gemini_decision_model", "cloudflare_account_id", "clef_model"} {
		if v, ok := in[k]; ok {
			_ = s.Store.SetSetting(k, strings.TrimSpace(v))
		}
	}
	for _, k := range []string{"decision_tool_selection", "decision_selective_reply", "decision_memory_rerank"} {
		if v, ok := in[k]; ok {
			v = strings.ToLower(strings.TrimSpace(v))
			switch v {
			case "", "0", "false", "no", "off":
				_ = s.Store.SetSetting(k, "false")
			case "1", "true", "yes", "on":
				_ = s.Store.SetSetting(k, "true")
			default:
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": k + " must be true or false"})
				return
			}
		}
	}
	for _, k := range []string{"decision_tool_threshold", "decision_reply_threshold", "decision_memory_threshold"} {
		if v, ok := in[k]; ok {
			v = strings.TrimSpace(v)
			if v != "" {
				f, err := strconv.ParseFloat(v, 64)
				if err != nil || f <= 0 || f > 1 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": k + " must be a number in (0, 1]"})
					return
				}
			}
			_ = s.Store.SetSetting(k, v)
		}
	}
	if v, ok := in["decision_memory_candidates"]; ok {
		v = strings.TrimSpace(v)
		if v != "" {
			if n, err := strconv.Atoi(v); err != nil || n <= 0 || n > 500 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "decision_memory_candidates must be between 1 and 500"})
				return
			}
		}
		_ = s.Store.SetSetting("decision_memory_candidates", v)
	}
	if v, ok := in["chat_default_sampling_mode"]; ok {
		v = strings.ToLower(strings.TrimSpace(v))
		switch v {
		case "", "realtime", "interval", "mention_only":
			_ = s.Store.SetSetting("chat_default_sampling_mode", v)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "chat_default_sampling_mode must be '', realtime, interval, or mention_only"})
			return
		}
	}
	for _, spec := range []struct {
		key      string
		min, max int
	}{
		{"chat_default_sampling_interval_min", 1, 1440},
		{"chat_default_debounce_sec", 1, 60},
		{"chat_default_lookback_count", 1, 200},
		{"chat_default_max_concurrent_sessions", 1, 10},
	} {
		if v, ok := in[spec.key]; ok {
			v = strings.TrimSpace(v)
			if v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n < spec.min || n > spec.max {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("%s must be between %d and %d", spec.key, spec.min, spec.max)})
					return
				}
			}
			_ = s.Store.SetSetting(spec.key, v)
		}
	}
	if v, ok := in["chat_default_reply_strategy"]; ok {
		_ = s.Store.SetSetting("chat_default_reply_strategy", strings.TrimSpace(v))
	}
	for _, pair := range [][2]string{
		{"gemini_api_key", "gemini_api_key_enc"},
		{"cloudflare_api_token", "cloudflare_api_token_enc"},
	} {
		if v, ok := in[pair[0]]; ok {
			switch v = strings.TrimSpace(v); v {
			case "":
			case "-", "clear":
				_ = s.Store.SetSetting(pair[1], "")
			default:
				enc, err := s.Secrets.EncryptString(v)
				if err != nil {
					writeErr(w, err)
					return
				}
				_ = s.Store.SetSetting(pair[1], enc)
			}
		}
	}
	if v, ok := in["memory_embedding_api_key"]; ok {
		switch v = strings.TrimSpace(v); v {
		case "":
		case "-", "clear":
			_ = s.Store.SetSetting("memory_embedding_api_key_enc", "")
		default:
			enc, err := s.Secrets.EncryptString(v)
			if err != nil {
				writeErr(w, err)
				return
			}
			_ = s.Store.SetSetting("memory_embedding_api_key_enc", enc)
		}
	}
	if v, ok := in["cursor_api_key"]; ok {
		v = strings.TrimSpace(v)
		switch v {
		case "":
			// blank = unchanged
		case "-", "clear":
			_ = s.Store.SetSetting("cursor_api_key_enc", "")
		default:
			enc, err := s.Secrets.EncryptString(v)
			if err != nil {
				writeErr(w, err)
				return
			}
			_ = s.Store.SetSetting("cursor_api_key_enc", enc)
		}
	}
	for _, k := range []string{"tron_grid_api_key", "tronsave_api_key", "catfee_api_key", "catfee_secret"} {
		if v := strings.TrimSpace(in[k]); v != "" {
			enc, err := s.Secrets.EncryptString(v)
			if err != nil {
				writeErr(w, err)
				return
			}
			_ = s.Store.SetSetting(k+"_enc", enc)
		}
	}
	if v, ok := in["helper_bot_token"]; ok {
		v = strings.TrimSpace(v)
		switch v {
		case "":
			// blank = unchanged
		case "-", "clear":
			_ = s.Store.SetSetting("helper_bot_token_enc", "")
		default:
			enc, err := s.Secrets.EncryptString(v)
			if err != nil {
				writeErr(w, err)
				return
			}
			_ = s.Store.SetSetting("helper_bot_token_enc", enc)
		}
		if s.OnSettingsChanged != nil {
			s.OnSettingsChanged()
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func settingOrDefault(v, dflt string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return dflt
}

func (s *Server) testCursorSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		APIKey string `json:"api_key"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	key := strings.TrimSpace(in.APIKey)
	if key == "" {
		if enc := s.Store.GetSetting("cursor_api_key_enc"); enc != "" {
			v, err := s.Secrets.DecryptString(enc)
			if err != nil {
				writeJSON(w, 500, map[string]any{"ok": false, "error": "無法解密已儲存的 Cursor API Key"})
				return
			}
			key = strings.TrimSpace(v)
		}
	}
	if key == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "尚未設定 Cursor API Key"})
		return
	}
	me, err := tools.TestCursorAPIKey(r.Context(), s.CursorAPIBaseURL, key)
	if err != nil {
		writeJSON(w, 502, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":           true,
		"api_key_name": me.APIKeyName,
		"user_email":   me.UserEmail,
		"created_at":   me.CreatedAt,
	})
}

func (s *Server) helperBotUsername() string {
	if s.HelperBotUsername == nil {
		return ""
	}
	return s.HelperBotUsername()
}

// cacheHitRate is cached prompt tokens / prompt tokens (0..1); 0 when
// there are no prompt tokens.
func cacheHitRate(cached, prompt int64) float64 {
	if prompt <= 0 {
		return 0
	}
	r := float64(cached) / float64(prompt)
	if r > 1 {
		r = 1
	}
	return r
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}
