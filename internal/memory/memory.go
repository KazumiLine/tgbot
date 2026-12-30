// Package memory: short-term history, summaries, pending-review long-term
// memory, FTS5 search. No RAG/vector store (grill decision).
package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

type Service struct {
	st      *store.Store
	decrypt DecryptFunc
	// mutations counts long-term memory changes (approve / supersede /
	// restore / pin / status). Retrieval caches key on it so a supersede
	// invalidates cached blocks immediately instead of after the TTL.
	mutations atomic.Int64
}

// MutationVersion returns the long-term memory mutation counter.
func (s *Service) MutationVersion() int64 {
	if s == nil {
		return 0
	}
	return s.mutations.Load()
}

func (s *Service) bumpMutations() {
	if s != nil {
		s.mutations.Add(1)
	}
}

func New(st *store.Store) *Service {
	s := &Service{st: st}
	s.migrate()
	s.migratePeople()
	s.migrateRetrieval()
	s.migrateVersions()
	return s
}

// migrate adds the memory provenance column on pre-existing databases
// (owned here because memories.source is a memory-module concern).
// source records who formed the memory: e.g. "operator:12345",
// "member:42:Alice", "learning:operator:12345", "routine:<id>".
func (s *Service) migrate() {
	rows, err := s.st.DB().Query(`PRAGMA table_info(memories)`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err == nil && name == "source" {
			return
		}
	}
	rows.Close()
	_, _ = s.st.DB().Exec(`ALTER TABLE memories ADD COLUMN source TEXT NOT NULL DEFAULT ''`)
}

type Entry struct {
	ID         int64  `json:"id"`
	Role       string `json:"role"`
	Sender     string `json:"sender_name"`
	SenderID   int64  `json:"sender_id"`
	Content    string `json:"content"`
	TGMsgID    int    `json:"tg_msg_id,omitempty"`
	ReplyToID  int    `json:"reply_to_id,omitempty"`
	ReplyQuote string `json:"reply_quote,omitempty"`
	MediaPath  string `json:"media_path,omitempty"`
	MediaMIME  string `json:"media_mime,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func (s *Service) Record(accountID string, chatID int64, chatType string, senderID int64, senderName, role, content string, tgMsgID int) error {
	return s.RecordWithMeta(accountID, chatID, chatType, senderID, senderName, role, content, tgMsgID, 0, "", "", "")
}

func (s *Service) RecordWithMeta(accountID string, chatID int64, chatType string, senderID int64, senderName, role, content string, tgMsgID, replyToID int, replyQuote, mediaPath, mediaMIME string) error {
	state := ""
	if role == "user" && tgMsgID > 0 {
		state = "pending"
	}
	_, err := s.st.DB().Exec(`INSERT INTO messages(account_id,chat_id,chat_type,sender_id,sender_name,role,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at,turn_state)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, accountID, chatID, chatType, senderID, senderName, role, content, tgMsgID, replyToID, replyQuote, mediaPath, mediaMIME, store.Now(), state)
	return err
}

// FindUserByTGMsgID looks up a recorded incoming (role=user) Telegram message.
func (s *Service) FindUserByTGMsgID(accountID string, chatID int64, tgMsgID int) (*Entry, error) {
	if tgMsgID <= 0 {
		return nil, sql.ErrNoRows
	}
	var e Entry
	err := s.st.DB().QueryRow(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at
		FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id=? AND role='user' ORDER BY id DESC LIMIT 1`,
		accountID, chatID, tgMsgID).Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content,
		&e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// ApplyEdit replaces the stored text of a recorded incoming message with
// the edited text and stamps edited_at. It returns the previous text and
// the message's turn state (pending | replied | silent | "").
func (s *Service) ApplyEdit(accountID string, chatID int64, tgMsgID int, newText string) (oldText, turnState string, found bool, err error) {
	e, ferr := s.FindUserByTGMsgID(accountID, chatID, tgMsgID)
	if ferr != nil {
		if errors.Is(ferr, sql.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false, ferr
	}
	_ = s.st.DB().QueryRow(`SELECT turn_state FROM messages WHERE id=?`, e.ID).Scan(&turnState)
	if _, err = s.st.DB().Exec(`UPDATE messages SET content=?, edited_at=? WHERE id=?`, newText, store.Now(), e.ID); err != nil {
		return e.Content, turnState, true, err
	}
	return e.Content, turnState, true, nil
}

// SetTurnState records the outcome of the turn that contained the given
// incoming Telegram messages. onlyPending restricts the update to rows
// still marked pending.
func (s *Service) SetTurnState(accountID string, chatID int64, tgMsgIDs []int, state string, onlyPending bool) {
	for _, id := range tgMsgIDs {
		if id <= 0 {
			continue
		}
		q := `UPDATE messages SET turn_state=? WHERE account_id=? AND chat_id=? AND tg_msg_id=? AND role='user'`
		if onlyPending {
			q += ` AND turn_state='pending'`
		}
		_, _ = s.st.DB().Exec(q, state, accountID, chatID, id)
	}
}

// FindByTGMsgID looks up a previously recorded Telegram message in a chat.
func (s *Service) FindByTGMsgID(accountID string, chatID int64, tgMsgID int) (*Entry, error) {
	if tgMsgID <= 0 {
		return nil, sql.ErrNoRows
	}
	var e Entry
	err := s.st.DB().QueryRow(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at
		FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id=? ORDER BY id DESC LIMIT 1`,
		accountID, chatID, tgMsgID).Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content,
		&e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// UserMessagesAfterTGMsgID returns incoming user messages with tg_msg_id > afterTGMsgID, oldest first.
func (s *Service) UserMessagesAfterTGMsgID(accountID string, chatID int64, afterTGMsgID int, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.st.DB().Query(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at FROM messages
		WHERE account_id=? AND chat_id=? AND role='user' AND tg_msg_id>? ORDER BY tg_msg_id ASC, id ASC LIMIT ?`,
		accountID, chatID, afterTGMsgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content,
			&e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// Recent returns the last n messages of a chat, oldest first.
func (s *Service) Recent(accountID string, chatID int64, n int) ([]Entry, error) {
	rows, err := s.st.DB().Query(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at FROM messages
		WHERE account_id=? AND chat_id=? ORDER BY id DESC LIMIT ?`, accountID, chatID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content,
			&e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// After returns every message of a chat whose id is greater than afterID,
// oldest first. Unlike Recent it is not a sliding window, so callers that
// pass the summary point get a stable prefix that only grows by appending.
func (s *Service) After(accountID string, chatID, afterID int64) ([]Entry, error) {
	rows, err := s.st.DB().Query(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at FROM messages
		WHERE account_id=? AND chat_id=? AND id>? ORDER BY id ASC`, accountID, chatID, afterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content,
			&e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Service) Count(accountID string, chatID int64) int {
	var n int
	_ = s.st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id=? AND chat_id=?`, accountID, chatID).Scan(&n)
	return n
}

func (s *Service) GetSummary(accountID string, chatID int64) (string, int64) {
	var sum string
	var upTo int64
	err := s.st.DB().QueryRow(`SELECT summary,up_to_id FROM summaries WHERE account_id=? AND chat_id=?`,
		accountID, chatID).Scan(&sum, &upTo)
	if err != nil {
		return "", 0
	}
	return sum, upTo
}

func (s *Service) SetSummary(accountID string, chatID, upTo int64, summary string) error {
	if redacted, changed := RedactSecrets(summary); changed {
		summary = redacted
		if s.st != nil {
			s.st.LogChat("warn", accountID, chatID, "summary: redacted credentials before saving conversation summary")
		}
	}
	_, err := s.st.DB().Exec(`INSERT INTO summaries(account_id,chat_id,summary,up_to_id,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(account_id,chat_id) DO UPDATE SET summary=excluded.summary,up_to_id=excluded.up_to_id,updated_at=excluded.updated_at`,
		accountID, chatID, summary, upTo, store.Now())
	return err
}

// SearchFTSOptions holds optional filters for recall/conversation search.
type SearchFTSOptions struct {
	Roles     []string // e.g. ["user", "assistant"]
	StartDate string   // RFC3339 or YYYY-MM-DD prefix
	EndDate   string   // RFC3339 or YYYY-MM-DD prefix
	ChatID    int64    // 0 = all chats
	Limit     int
}

// SearchFTSFiltered searches recorded messages (FTS5) with optional role,
// date range, and chat_id filters (Letta conversation_search parity).
func (s *Service) SearchFTSFiltered(accountID, query string, opts SearchFTSOptions) ([]Entry, error) {
	if opts.Limit <= 0 || opts.Limit > 100 {
		opts.Limit = 20
	}
	var conds []string
	var args []any
	from := "messages m"
	q := ftsQuery(query)
	if q != "" {
		from = "messages_fts f JOIN messages m ON m.id=f.rowid"
		conds = append(conds, "f.content MATCH ?")
		args = append(args, q)
	}
	conds = append(conds, "m.account_id=?")
	args = append(args, accountID)
	if opts.ChatID != 0 {
		conds = append(conds, "m.chat_id=?")
		args = append(args, opts.ChatID)
	}
	if len(opts.Roles) > 0 {
		ph := make([]string, 0, len(opts.Roles))
		for _, r := range opts.Roles {
			r = strings.TrimSpace(r)
			if r != "" {
				ph = append(ph, "?")
				args = append(args, r)
			}
		}
		if len(ph) > 0 {
			conds = append(conds, "m.role IN ("+strings.Join(ph, ",")+")")
		}
	}
	if sd := strings.TrimSpace(opts.StartDate); sd != "" {
		conds = append(conds, "m.created_at >= ?")
		args = append(args, sd)
	}
	if ed := strings.TrimSpace(opts.EndDate); ed != "" {
		if len(ed) == 10 {
			ed += "T23:59:59Z"
		}
		conds = append(conds, "m.created_at <= ?")
		args = append(args, ed)
	}
	if q == "" && len(opts.Roles) == 0 && opts.StartDate == "" && opts.EndDate == "" && opts.ChatID == 0 {
		return nil, fmt.Errorf("empty query")
	}
	args = append(args, opts.Limit)
	sqlQ := "SELECT m.id,m.role,m.sender_name,m.sender_id,m.content,m.created_at FROM " + from +
		" WHERE " + strings.Join(conds, " AND ") + " ORDER BY m.id DESC LIMIT ?"
	rows, err := s.st.DB().Query(sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SearchFTS searches recorded messages (FTS5), scoped to one account.
func (s *Service) SearchFTS(accountID, query string, limit int) ([]Entry, error) {
	q := ftsQuery(query)
	if q == "" {
		return nil, fmt.Errorf("empty query")
	}
	rows, err := s.st.DB().Query(`SELECT m.id,m.role,m.sender_name,m.sender_id,m.content,m.created_at
		FROM messages_fts f JOIN messages m ON m.id=f.rowid
		WHERE f.content MATCH ? AND m.account_id=? ORDER BY m.id DESC LIMIT ?`, q, accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func ftsQuery(q string) string {
	fields := strings.Fields(q)
	var parts []string
	for _, f := range fields {
		f = strings.ReplaceAll(f, `"`, "")
		if f != "" {
			parts = append(parts, `"`+f+`"`)
		}
	}
	return strings.Join(parts, " ")
}

// Long-term memory (pending review).
type LongTerm struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	Scope     string `json:"scope"` // global | private | group
	ChatID    int64  `json:"chat_id"`
	Content   string `json:"content"`
	Status    string `json:"status"` // pending | approved | rejected
	// Source is provenance: who formed this memory (initiator/sender),
	// e.g. "operator:12345" or "learning:operator:12345".
	Source    string `json:"source"`
	CreatedAt string `json:"created_at"`
	// Pinned marks a core memory that stays in the stable prompt prefix
	// in retrieval mode.
	Pinned bool `json:"pinned"`
	// ReplacesID is set on a proposal that, once approved, supersedes
	// the approved memory with this id.
	ReplacesID string `json:"replaces_id"`
	// SupersededBy is set on a memory whose status is "superseded".
	SupersededBy string `json:"superseded_by"`
	// ValidFrom is when this memory became effective (approval time).
	// Version chain: status + superseded_by + valid_from identify the
	// currently active value and when it took over from its predecessor.
	ValidFrom string   `json:"valid_from"`
	Tags      []string `json:"tags,omitempty"`
}

// Propose records a pending-review long-term memory. source is the
// provenance (initiator/sender who formed it); variadic so existing
// callers keep compiling, new callers should always pass it.
func (s *Service) Propose(accountID, scope string, chatID int64, content string, source ...string) (*LongTerm, error) {
	src := ""
	if len(source) > 0 {
		src = source[0]
	}
	if redacted, changed := RedactSecrets(content); changed {
		content = redacted
		if s.st != nil {
			s.st.LogChat("warn", accountID, chatID, "memory: redacted sensitive data before proposing memory")
		}
	}
	now := store.Now()
	lt := &LongTerm{ID: secrets.NewID(), AccountID: accountID, Scope: scope, ChatID: chatID,
		Content: content, Status: "pending", Source: src, CreatedAt: now, ValidFrom: now}
	_, err := s.st.DB().Exec(`INSERT INTO memories(id,account_id,scope,chat_id,content,status,source,created_at,valid_from)
		VALUES(?,?,?,?,?,?,?,?,?)`, lt.ID, lt.AccountID, lt.Scope, lt.ChatID, lt.Content, lt.Status, lt.Source, lt.CreatedAt, lt.ValidFrom)
	return lt, err
}

// AddApprovedWithTags writes an immediately active (approved) archival memory
// with optional tags (Q3 B).
func (s *Service) AddApprovedWithTags(accountID, scope string, chatID int64, content, source string, tags []string) (*LongTerm, error) {
	lt, err := s.AddApproved(accountID, scope, chatID, content, source)
	if err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		clean := make([]string, 0, len(tags))
		for _, t := range tags {
			if t = strings.TrimSpace(t); t != "" {
				clean = append(clean, t)
			}
		}
		raw, _ := json.Marshal(clean)
		_, _ = s.st.DB().Exec(`UPDATE memories SET tags_json=? WHERE id=?`, string(raw), lt.ID)
		lt.Tags = clean
	}
	return lt, nil
}

// AddApproved writes an already-approved memory (operator explicitly
// said "記住 X", or an approval grant auto-approved the proposal).
func (s *Service) AddApproved(accountID, scope string, chatID int64, content, source string) (*LongTerm, error) {
	lt, err := s.Propose(accountID, scope, chatID, content, source)
	if err != nil {
		return nil, err
	}
	if err := s.SetStatus(lt.ID, "approved"); err != nil {
		return nil, err
	}
	lt.Status = "approved"
	lt.ValidFrom = store.Now()
	return lt, nil
}

// Get returns one long-term memory by id.
func (s *Service) Get(id string) (*LongTerm, error) {
	lt, err := scanLongTerm(s.st.DB().QueryRow(`SELECT `+longTermCols+` FROM memories WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return &lt, nil
}

func (s *Service) SetStatus(id, status string) error {
	var res sql.Result
	var err error
	if status == "approved" {
		// Effective from approval time (version-chain valid_from).
		res, err = s.st.DB().Exec(`UPDATE memories SET status=?, valid_from=? WHERE id=?`, status, store.Now(), id)
	} else {
		res, err = s.st.DB().Exec(`UPDATE memories SET status=? WHERE id=?`, status, id)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	s.bumpMutations()
	return nil
}

func (s *Service) List(accountID string) ([]LongTerm, error) {
	rows, err := s.st.DB().Query(`SELECT `+longTermCols+`
		FROM memories WHERE account_id=? ORDER BY created_at DESC`, accountID)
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

// ApprovedFor returns approved memories visible in a chat.
// Private-scope memories never enter groups (grill decision).
func (s *Service) ApprovedFor(accountID string, chatID int64, chatType string) []string {
	rows, err := s.st.DB().Query(`SELECT scope,chat_id,content FROM memories
		WHERE account_id=? AND status='approved' ORDER BY created_at, id`, accountID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var scope, content string
		var cid int64
		if err := rows.Scan(&scope, &cid, &content); err != nil {
			continue
		}
		switch scope {
		case "global":
			out = append(out, content)
		case "private":
			if chatType == "private" {
				out = append(out, content)
			}
		case "group":
			if cid == chatID {
				out = append(out, content)
			}
		}
	}
	return out
}
