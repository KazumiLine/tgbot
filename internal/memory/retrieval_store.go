package memory

import (
	"database/sql"
	"strconv"
	"strings"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

const longTermCols = `COALESCE(id,''),account_id,scope,chat_id,content,status,COALESCE(source,''),created_at,COALESCE(pinned,0),COALESCE(replaces_id,''),COALESCE(superseded_by,''),COALESCE(NULLIF(valid_from,''),created_at)`

func scanLongTerm(r rowScanner) (LongTerm, error) {
	var lt LongTerm
	var pinned int
	err := r.Scan(&lt.ID, &lt.AccountID, &lt.Scope, &lt.ChatID, &lt.Content, &lt.Status, &lt.Source, &lt.CreatedAt,
		&pinned, &lt.ReplacesID, &lt.SupersededBy, &lt.ValidFrom)
	lt.Pinned = pinned != 0
	return lt, err
}

// GetFull returns one memory including the retrieval columns.
func (s *Service) GetFull(id string) (*LongTerm, error) {
	lt, err := scanLongTerm(s.st.DB().QueryRow(`SELECT `+longTermCols+` FROM memories WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return &lt, nil
}

// ListFull lists an account's memories including the retrieval columns.
func (s *Service) ListFull(accountID string) ([]LongTerm, error) {
	rows, err := s.st.DB().Query(`SELECT `+longTermCols+` FROM memories WHERE account_id=? ORDER BY created_at DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LongTerm
	for rows.Next() {
		lt, err := scanLongTerm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lt)
	}
	return out, rows.Err()
}

// visible applies the same scope rules as ApprovedFor: global everywhere,
// private only in private chats, group only in its own group.
func visible(scope string, memChat, chatID int64, chatType string) bool {
	switch scope {
	case "global":
		return true
	case "private":
		return chatType == "private"
	case "group":
		return memChat == chatID
	}
	return false
}

// ApprovedVisible returns approved memories visible in a chat, oldest
// first, with ids and the pinned flag.
func (s *Service) ApprovedVisible(accountID string, chatID int64, chatType string) []LongTerm {
	rows, err := s.st.DB().Query(`SELECT `+longTermCols+` FROM memories
		WHERE account_id=? AND status='approved' ORDER BY created_at, id`, accountID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LongTerm
	for rows.Next() {
		lt, err := scanLongTerm(rows)
		if err != nil {
			continue
		}
		if visible(lt.Scope, lt.ChatID, chatID, chatType) {
			out = append(out, lt)
		}
	}
	return out
}

// CoreFor returns the pinned approved memories visible in a chat, capped
// at maxItems memories and maxRunes runes in total (oldest first). Pinned
// memories beyond the cap are returned separately so retrieval can still
// surface them.
func (s *Service) CoreFor(accountID string, chatID int64, chatType string, maxItems, maxRunes int) (core, overflow []LongTerm) {
	run := 0
	for _, lt := range s.ApprovedVisible(accountID, chatID, chatType) {
		if !lt.Pinned {
			continue
		}
		n := len([]rune(lt.Content))
		if (maxItems > 0 && len(core) >= maxItems) || (maxRunes > 0 && run+n > maxRunes && len(core) > 0) {
			overflow = append(overflow, lt)
			continue
		}
		core = append(core, lt)
		run += n
	}
	return core, overflow
}

// SetPinned sets or clears the core flag.
func (s *Service) SetPinned(id string, pinned bool) error {
	v := 0
	if pinned {
		v = 1
	}
	res, err := s.st.DB().Exec(`UPDATE memories SET pinned=? WHERE id=?`, v, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	s.bumpMutations()
	return nil
}

// ProposeReplacing records a pending proposal that supersedes replacesID
// once approved.
func (s *Service) ProposeReplacing(accountID, scope string, chatID int64, content, source, replacesID string) (*LongTerm, error) {
	if redacted, changed := RedactSecrets(content); changed {
		content = redacted
		if s.st != nil {
			s.st.LogChat("warn", accountID, chatID, "memory: redacted sensitive data before proposing replacement memory")
		}
	}
	now := store.Now()
	lt := &LongTerm{ID: secrets.NewID(), AccountID: accountID, Scope: scope, ChatID: chatID,
		Content: content, Status: "pending", Source: source, CreatedAt: now, ValidFrom: now, ReplacesID: replacesID}
	_, err := s.st.DB().Exec(`INSERT INTO memories(id,account_id,scope,chat_id,content,status,source,created_at,replaces_id,valid_from)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, lt.ID, lt.AccountID, lt.Scope, lt.ChatID, lt.Content, lt.Status, lt.Source, lt.CreatedAt, replacesID, lt.ValidFrom)
	return lt, err
}

// ApproveMemory approves a memory. When it is a supersede proposal whose
// target is still approved, the target becomes "superseded" in the same
// transaction. superseded reports whether the old memory was retired.
func (s *Service) ApproveMemory(id string) (superseded bool, err error) {
	tx, err := s.st.DB().Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var replaces, source string
	if err := tx.QueryRow(`SELECT COALESCE(replaces_id,''), COALESCE(source,'') FROM memories WHERE id=?`, id).Scan(&replaces, &source); err != nil {
		return false, err
	}
	// A background subagent proposal can never supersede an approved
	// (operator) value (dispatcher design §4.5): approval makes it a
	// parallel approved memory, the old value stays.
	if strings.HasPrefix(source, "subagent:") {
		replaces = ""
	}
	if _, err := tx.Exec(`UPDATE memories SET status='approved', valid_from=? WHERE id=?`, store.Now(), id); err != nil {
		return false, err
	}
	if replaces != "" && replaces != id {
		res, err := tx.Exec(`UPDATE memories SET status='superseded', superseded_by=? WHERE id=? AND status='approved'`, id, replaces)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			superseded = true
		}
	}
	if err := tx.Commit(); err != nil {
		return superseded, err
	}
	s.bumpMutations()
	return superseded, nil
}

// ValidReplaceTarget checks that replacesID is an approved memory of the
// same account that is visible in the given chat.
func (s *Service) ValidReplaceTarget(accountID, replacesID string, chatID int64, chatType string) (*LongTerm, bool) {
	if strings.TrimSpace(replacesID) == "" {
		return nil, false
	}
	lt, err := s.GetFull(replacesID)
	if err != nil || lt.AccountID != accountID || lt.Status != "approved" {
		return nil, false
	}
	if !visible(lt.Scope, lt.ChatID, chatID, chatType) {
		return nil, false
	}
	return lt, true
}

// DeleteVector removes a memory's embedding.
func (s *Service) DeleteVector(id string) {
	_, _ = s.st.DB().Exec(`DELETE FROM memory_vectors WHERE memory_id=?`, id)
}

// --- retrieval settings ---

// RetrievalSettings is the global configuration of retrieval mode.
type RetrievalSettings struct {
	Enabled         bool
	TopK            int
	MaxTailRunes    int
	CoreMaxItems    int
	CoreMaxRunes    int
	LearningProfile string
}

func (s *Service) settingInt(key string, def int) int {
	v := strings.TrimSpace(s.st.GetSetting(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// RetrievalEnabled reports whether memory_retrieval_mode is "retrieval".
// Anything else (including unset) is legacy.
func (s *Service) RetrievalEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(s.st.GetSetting("memory_retrieval_mode")), "retrieval")
}

// RetrievalConfig reads retrieval settings with defaults: Top-K 6, tail
// 1200 runes, core 20 items / 1500 runes.
func (s *Service) RetrievalConfig() RetrievalSettings {
	return RetrievalSettings{
		Enabled:         s.RetrievalEnabled(),
		TopK:            s.settingInt("memory_retrieval_top_k", 6),
		MaxTailRunes:    1200,
		CoreMaxItems:    s.settingInt("memory_core_max_items", 20),
		CoreMaxRunes:    s.settingInt("memory_core_max_runes", 1500),
		LearningProfile: strings.TrimSpace(s.st.GetSetting("memory_learning_profile_id")),
	}
}

// SupersededPair is one retired memory and the approved memory that
// replaced it (the version-chain link), for marking stale values in
// conversation history as invalid.
type SupersededPair struct {
	Old LongTerm
	New LongTerm
}

// SupersededVisible returns superseded memories visible in a chat,
// each paired with the final currently-approved value at the end of
// its supersede chain (USD -> TWD -> USD -> JPY: the original USD seed
// pairs with JPY, so its history marker points at the live value, not
// at an intermediate that is itself retired).
func (s *Service) SupersededVisible(accountID string, chatID int64, chatType string) []SupersededPair {
	rows, err := s.st.DB().Query(`SELECT `+longTermCols+` FROM memories
		WHERE account_id=? AND status IN ('approved','superseded')
		ORDER BY valid_from, id`, accountID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	byID := map[string]LongTerm{}
	var retired []LongTerm
	for rows.Next() {
		lt, err := scanLongTerm(rows)
		if err != nil {
			continue
		}
		byID[lt.ID] = lt
		if lt.Status == "superseded" && visible(lt.Scope, lt.ChatID, chatID, chatType) {
			retired = append(retired, lt)
		}
	}
	var out []SupersededPair
	for _, old := range retired {
		cur, ok := byID[old.SupersededBy]
		for hops := 0; ok && cur.Status == "superseded" && hops < 32; hops++ {
			cur, ok = byID[cur.SupersededBy]
		}
		if !ok || cur.Status != "approved" {
			continue
		}
		out = append(out, SupersededPair{Old: old, New: cur})
	}
	return out
}

// prefixCols renders longTermCols qualified with a table alias.
func prefixCols(alias string) string {
	cols := []string{
		"COALESCE(id,'')", "account_id", "scope", "chat_id", "content", "status", "COALESCE(source,'')", "created_at",
		"COALESCE(pinned,0)", "COALESCE(replaces_id,'')", "COALESCE(superseded_by,'')",
		"COALESCE(NULLIF(valid_from,''),created_at)",
	}
	for i, c := range cols {
		switch c {
		case "COALESCE(id,'')":
			cols[i] = "COALESCE(" + alias + ".id,'')"
		case "COALESCE(source,'')":
			cols[i] = "COALESCE(" + alias + ".source,'')"
		case "COALESCE(pinned,0)":
			cols[i] = "COALESCE(" + alias + ".pinned,0)"
		case "COALESCE(replaces_id,'')":
			cols[i] = "COALESCE(" + alias + ".replaces_id,'')"
		case "COALESCE(superseded_by,'')":
			cols[i] = "COALESCE(" + alias + ".superseded_by,'')"
		case "COALESCE(NULLIF(valid_from,''),created_at)":
			cols[i] = "COALESCE(NULLIF(" + alias + ".valid_from,'')," + alias + ".created_at)"
		default:
			cols[i] = alias + "." + c
		}
	}
	return strings.Join(cols, ",")
}
