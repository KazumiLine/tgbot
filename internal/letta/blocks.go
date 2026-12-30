// Package letta implements Go-native ports of Letta core mechanisms:
// Core Memory Blocks (with char limits, read_only, shared links, version history,
// rollback, edit audit log, XML rendering, Markdown/YAML memfs serialization),
// declarative ToolRuleSolver, sliding-window + self-summarizer compaction,
// sleep-time background memory consolidation, knowledge-base sources/folders,
// context window overview, and .af Agent File export/import.
package letta

import (
	"tgagent/internal/memory"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"tgagent/internal/store"
)

const (
	DefaultBlockCharLimit   = 5000
	PersonaBlockLabel       = "persona"
	PersonaBlockLimit       = 4000
	DefaultPersonaText      = "你透過 Telegram 與人對話，用自然口語的方式聊天，不自稱 AI、機器人或助理。"
	DefaultPersonaDesc      = "你的核心人格、說話風格與行為習慣。可在全域指令允許範圍內透過記憶工具自行調整。"
	LineNumberHeaderWarning = "Line numbers (e.g. '1→ ') are for reference only; do not include them when editing."
	FeatureFlagSettingKey   = "letta_blocks_enabled"
)

var (
	ErrBlockNotFound     = errors.New("memory block not found")
	ErrBlockReadOnly     = errors.New("memory block is read-only")
	ErrBlockLimitExceed  = errors.New("memory block character limit exceeded")
	ErrReplaceNoMatch    = errors.New("old_content not found in memory block")
	ErrReplaceAmbiguous  = errors.New("old_content matches multiple times in memory block; provide more context")
	ErrInvalidInsertLine = errors.New("invalid insert_line")
	ErrVersionNotFound   = errors.New("block version not found")
)

// ScopeRef identifies a link scope for shared memory blocks.
type ScopeRef struct {
	Type string `json:"scope_type"` // global | account | chat | subagent
	ID   string `json:"scope_id"`
}

// Block mirrors Letta's BaseBlock/Block schema (letta/schemas/block.py).
type Block struct {
	ID          string     `json:"id"`
	Label       string     `json:"label"`
	Description string     `json:"description"`
	Value       string     `json:"value"`
	Limit       int        `json:"limit"`
	ReadOnly    bool       `json:"read_only"`
	Hidden      bool       `json:"hidden"`
	Tags        []string   `json:"tags,omitempty"`
	Links       []ScopeRef `json:"links,omitempty"`
	CreatedAt   string     `json:"created_at"`
	UpdatedAt   string     `json:"updated_at"`
	DeletedAt   string     `json:"deleted_at,omitempty"`
}

// BlockVersion is a point-in-time snapshot of a memory block for rollback.
type BlockVersion struct {
	ID          int64  `json:"id"`
	BlockID     string `json:"block_id"`
	Version     int    `json:"version"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Value       string `json:"value"`
	Limit       int    `json:"limit"`
	ReadOnly    bool   `json:"read_only"`
	EditedBy    string `json:"edited_by"`
	EditReason  string `json:"edit_reason"`
	CreatedAt   string `json:"created_at"`
}

// EditLogEntry records every immediate memory write (core block or archival)
// so the operator can review, edit, or roll back afterward.
type EditLogEntry struct {
	ID        int64  `json:"id"`
	AccountID string `json:"account_id"`
	ChatID    int64  `json:"chat_id"`
	JobID     string `json:"job_id"`
	BlockID   string `json:"block_id"`
	Label     string `json:"label"`
	Op        string `json:"op"`
	Summary   string `json:"summary"`
	EditedBy  string `json:"edited_by"`
	CreatedAt string `json:"created_at"`
}

// BlockStore manages Letta Core Memory Blocks, Shared Block Links,
// version snapshots, and edit logs in SQLite.
type BlockStore struct {
	st *store.Store
}

const blockSchema = `
CREATE TABLE IF NOT EXISTS letta_memory_blocks(
 id TEXT PRIMARY KEY,
 label TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 value TEXT NOT NULL DEFAULT '',
 char_limit INTEGER NOT NULL DEFAULT 5000,
 read_only INTEGER NOT NULL DEFAULT 0,
 hidden INTEGER NOT NULL DEFAULT 0,
 tags_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS letta_block_links(
 block_id TEXT NOT NULL,
 scope_type TEXT NOT NULL,
 scope_id TEXT NOT NULL,
 PRIMARY KEY(block_id, scope_type, scope_id)
);
CREATE INDEX IF NOT EXISTS idx_letta_block_links_scope ON letta_block_links(scope_type, scope_id);
CREATE TABLE IF NOT EXISTS letta_block_versions(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 block_id TEXT NOT NULL,
 version INTEGER NOT NULL,
 label TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 value TEXT NOT NULL DEFAULT '',
 char_limit INTEGER NOT NULL DEFAULT 5000,
 read_only INTEGER NOT NULL DEFAULT 0,
 edited_by TEXT NOT NULL DEFAULT '',
 edit_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_letta_block_versions_block ON letta_block_versions(block_id, version DESC);
CREATE TABLE IF NOT EXISTS letta_memory_edit_log(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account_id TEXT NOT NULL DEFAULT '',
 chat_id INTEGER NOT NULL DEFAULT 0,
 job_id TEXT NOT NULL DEFAULT '',
 block_id TEXT NOT NULL DEFAULT '',
 label TEXT NOT NULL DEFAULT '',
 op TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 edited_by TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_letta_edit_log_acct ON letta_memory_edit_log(account_id, id DESC);
`

// NewBlockStore initializes the Letta block tables and runs idempotent migrations.
func NewBlockStore(st *store.Store) (*BlockStore, error) {
	if _, err := st.DB().Exec(blockSchema); err != nil {
		return nil, err
	}
	bs := &BlockStore{st: st}
	bs.migrate()
	return bs, nil
}

func (bs *BlockStore) migrate() {
	cols := map[string]bool{}
	rows, err := bs.st.DB().Query(`PRAGMA table_info(letta_memory_blocks)`)
	if err != nil {
		return
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk) == nil {
			cols[name] = true
		}
	}
	rows.Close()
	if !cols["deleted_at"] {
		_, _ = bs.st.DB().Exec(`ALTER TABLE letta_memory_blocks ADD COLUMN deleted_at TEXT NOT NULL DEFAULT ''`)
	}
	if !cols["deleted_links_json"] {
		_, _ = bs.st.DB().Exec(`ALTER TABLE letta_memory_blocks ADD COLUMN deleted_links_json TEXT NOT NULL DEFAULT '[]'`)
	}
}

// Enabled reports whether Letta core blocks are enabled. Defaults to true
// unless explicitly turned off ("0" or "false") in settings.
func (bs *BlockStore) Enabled() bool {
	if bs == nil || bs.st == nil {
		return false
	}
	v := strings.TrimSpace(bs.st.GetSetting(FeatureFlagSettingKey))
	if v == "" {
		return true
	}
	return v != "0" && !strings.EqualFold(v, "false")
}

func newBlockID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "block-" + hex.EncodeToString(b[:])
}

func sanitizeValue(v string) string {
	v = strings.ReplaceAll(v, "\x00", "")
	if redacted, changed := memory.RedactSecrets(v); changed {
		v = redacted
	}
	return v
}

func (bs *BlockStore) recordVersion(b *Block, editedBy, reason string) {
	if b == nil {
		return
	}
	var maxVer int
	_ = bs.st.DB().QueryRow(`SELECT COALESCE(MAX(version), 0) FROM letta_block_versions WHERE block_id=?`, b.ID).Scan(&maxVer)
	ro := 0
	if b.ReadOnly {
		ro = 1
	}
	_, _ = bs.st.DB().Exec(
		`INSERT INTO letta_block_versions(block_id,version,label,description,value,char_limit,read_only,edited_by,edit_reason,created_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?)`,
		b.ID, maxVer+1, b.Label, b.Description, b.Value, b.Limit, ro, editedBy, reason, store.Now(),
	)
}

// RecordEditLog writes an entry to letta_memory_edit_log.
func (bs *BlockStore) RecordEditLog(e EditLogEntry) {
	if bs == nil || bs.st == nil {
		return
	}
	if e.CreatedAt == "" {
		e.CreatedAt = store.Now()
	}
	sum := e.Summary
	if r := []rune(sum); len(r) > 500 {
		sum = string(r[:500]) + "..."
	}
	_, _ = bs.st.DB().Exec(
		`INSERT INTO letta_memory_edit_log(account_id,chat_id,job_id,block_id,label,op,summary,edited_by,created_at)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		e.AccountID, e.ChatID, e.JobID, e.BlockID, e.Label, e.Op, sum, e.EditedBy, e.CreatedAt,
	)
}

// ListEditLog returns the most recent memory edit log entries.
func (bs *BlockStore) ListEditLog(accountID string, limit int) ([]EditLogEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if accountID != "" {
		rows, err = bs.st.DB().Query(
			`SELECT id,account_id,chat_id,job_id,block_id,label,op,summary,edited_by,created_at
			 FROM letta_memory_edit_log WHERE account_id=? OR account_id='' ORDER BY id DESC LIMIT ?`,
			accountID, limit,
		)
	} else {
		rows, err = bs.st.DB().Query(
			`SELECT id,account_id,chat_id,job_id,block_id,label,op,summary,edited_by,created_at
			 FROM letta_memory_edit_log ORDER BY id DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EditLogEntry{}
	for rows.Next() {
		var e EditLogEntry
		if err := rows.Scan(&e.ID, &e.AccountID, &e.ChatID, &e.JobID, &e.BlockID, &e.Label, &e.Op, &e.Summary, &e.EditedBy, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Create creates a new memory block and optionally links it to a scope.
func (bs *BlockStore) Create(b Block, scopeType, scopeID string) (*Block, error) {
	return bs.CreateBy(b, scopeType, scopeID, "system")
}

// CreateBy creates a new memory block and records an initial version snapshot.
func (bs *BlockStore) CreateBy(b Block, scopeType, scopeID, editedBy string) (*Block, error) {
	b.Label = strings.TrimSpace(b.Label)
	if b.Label == "" {
		return nil, errors.New("block label is required")
	}
	if b.ID == "" {
		b.ID = newBlockID()
	}
	if b.Limit <= 0 {
		b.Limit = DefaultBlockCharLimit
	}
	b.Value = sanitizeValue(b.Value)
	if utf8.RuneCountInString(b.Value) > b.Limit {
		return nil, fmt.Errorf("%w: %d > %d", ErrBlockLimitExceed, utf8.RuneCountInString(b.Value), b.Limit)
	}
	now := store.Now()
	b.CreatedAt = now
	b.UpdatedAt = now
	tagsJSON, _ := json.Marshal(b.Tags)
	if len(b.Tags) == 0 {
		tagsJSON = []byte("[]")
	}
	ro, hid := 0, 0
	if b.ReadOnly {
		ro = 1
	}
	if b.Hidden {
		hid = 1
	}
	_, err := bs.st.DB().Exec(
		`INSERT INTO letta_memory_blocks(id,label,description,value,char_limit,read_only,hidden,tags_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		b.ID, b.Label, b.Description, b.Value, b.Limit, ro, hid, string(tagsJSON), b.CreatedAt, b.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if scopeType != "" && scopeID != "" {
		if err := bs.Link(b.ID, scopeType, scopeID); err != nil {
			return nil, err
		}
		b.Links = []ScopeRef{{Type: scopeType, ID: scopeID}}
	}
	bs.recordVersion(&b, editedBy, "create")
	return &b, nil
}

// Link attaches an existing block to another scope (Shared Memory Block).
func (bs *BlockStore) Link(blockID, scopeType, scopeID string) error {
	_, err := bs.st.DB().Exec(
		`INSERT OR IGNORE INTO letta_block_links(block_id,scope_type,scope_id) VALUES(?,?,?)`,
		blockID, scopeType, scopeID,
	)
	return err
}

// Unlink detaches a block from a scope.
func (bs *BlockStore) Unlink(blockID, scopeType, scopeID string) error {
	_, err := bs.st.DB().Exec(
		`DELETE FROM letta_block_links WHERE block_id=? AND scope_type=? AND scope_id=?`,
		blockID, scopeType, scopeID,
	)
	return err
}

// ListLinks returns all scopes linked to blockID.
func (bs *BlockStore) ListLinks(blockID string) ([]ScopeRef, error) {
	rows, err := bs.st.DB().Query(`SELECT scope_type, scope_id FROM letta_block_links WHERE block_id=? ORDER BY scope_type, scope_id`, blockID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScopeRef{}
	for rows.Next() {
		var s ScopeRef
		if err := rows.Scan(&s.Type, &s.ID); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetByID fetches a single block by ID including its links.
func (bs *BlockStore) GetByID(id string) (*Block, error) {
	var b Block
	var ro, hid int
	var tagsJSON string
	err := bs.st.DB().QueryRow(`
		SELECT id, label, description, value, char_limit, read_only, hidden, tags_json, created_at, updated_at
		FROM letta_memory_blocks WHERE id=? AND deleted_at=''`, id).Scan(
		&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBlockNotFound
	}
	if err != nil {
		return nil, err
	}
	b.ReadOnly = ro != 0
	b.Hidden = hid != 0
	_ = json.Unmarshal([]byte(tagsJSON), &b.Tags)
	b.Links, _ = bs.ListLinks(b.ID)
	return &b, nil
}

// ListAll returns all memory blocks in the database with their links.
func (bs *BlockStore) ListAll() ([]Block, error) {
	rows, err := bs.st.DB().Query(`
		SELECT id, label, description, value, char_limit, read_only, hidden, tags_json, created_at, updated_at
		FROM letta_memory_blocks WHERE deleted_at='' ORDER BY label ASC, created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Block{}
	for rows.Next() {
		var b Block
		var ro, hid int
		var tagsJSON string
		if err := rows.Scan(&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		b.ReadOnly = ro != 0
		b.Hidden = hid != 0
		_ = json.Unmarshal([]byte(tagsJSON), &b.Tags)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Links, _ = bs.ListLinks(out[i].ID)
	}
	return out, nil
}

// ListForScope returns all blocks attached to the given (scopeType, scopeID).
func (bs *BlockStore) ListForScope(scopeType, scopeID string) ([]Block, error) {
	rows, err := bs.st.DB().Query(`
		SELECT b.id, b.label, b.description, b.value, b.char_limit, b.read_only, b.hidden, b.tags_json, b.created_at, b.updated_at
		FROM letta_memory_blocks b
		JOIN letta_block_links l ON l.block_id = b.id
		WHERE l.scope_type = ? AND l.scope_id = ? AND b.deleted_at = ''
		ORDER BY b.label ASC, b.created_at ASC`, scopeType, scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Block
	for rows.Next() {
		var b Block
		var ro, hid int
		var tagsJSON string
		if err := rows.Scan(&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		b.ReadOnly = ro != 0
		b.Hidden = hid != 0
		_ = json.Unmarshal([]byte(tagsJSON), &b.Tags)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Links, _ = bs.ListLinks(out[i].ID)
	}
	return out, nil
}

// ListForScopes merges blocks across multiple scopes (deduplicated by ID,
// preserving the order of scopes provided).
func (bs *BlockStore) ListForScopes(scopes []ScopeRef) ([]Block, error) {
	seen := map[string]bool{}
	var out []Block
	for _, sc := range scopes {
		if sc.Type == "" || sc.ID == "" {
			continue
		}
		list, err := bs.ListForScope(sc.Type, sc.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range list {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			out = append(out, b)
		}
	}
	return out, nil
}

// GetByLabel finds a block by label within a scope.
func (bs *BlockStore) GetByLabel(scopeType, scopeID, label string) (*Block, error) {
	var b Block
	var ro, hid int
	var tagsJSON string
	err := bs.st.DB().QueryRow(`
		SELECT b.id, b.label, b.description, b.value, b.char_limit, b.read_only, b.hidden, b.tags_json, b.created_at, b.updated_at
		FROM letta_memory_blocks b
		JOIN letta_block_links l ON l.block_id = b.id
		WHERE l.scope_type = ? AND l.scope_id = ? AND b.label = ? AND b.deleted_at = ''
		LIMIT 1`, scopeType, scopeID, label).Scan(
		&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBlockNotFound
	}
	if err != nil {
		return nil, err
	}
	b.ReadOnly = ro != 0
	b.Hidden = hid != 0
	_ = json.Unmarshal([]byte(tagsJSON), &b.Tags)
	return &b, nil
}

// GetByLabelInScopes searches scopes in order and returns the first block matching label.
func (bs *BlockStore) GetByLabelInScopes(scopes []ScopeRef, label string) (*Block, error) {
	for _, sc := range scopes {
		if sc.Type == "" || sc.ID == "" {
			continue
		}
		b, err := bs.GetByLabel(sc.Type, sc.ID, label)
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, ErrBlockNotFound) {
			return nil, err
		}
	}
	return nil, ErrBlockNotFound
}

// UpdateAdmin updates a block's metadata and value (operator/admin override,
// allowed even when read_only=true), records a version snapshot, and syncs
// accounts.persona if this is an account persona block.
func (bs *BlockStore) UpdateAdmin(id string, patch Block, editedBy string) (*Block, error) {
	cur, err := bs.GetByID(id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(patch.Label) != "" {
		cur.Label = strings.TrimSpace(patch.Label)
	}
	cur.Description = patch.Description
	if patch.Limit > 0 {
		cur.Limit = patch.Limit
	}
	cur.ReadOnly = patch.ReadOnly
	cur.Hidden = patch.Hidden
	if patch.Tags != nil {
		cur.Tags = patch.Tags
	}
	cur.Value = sanitizeValue(patch.Value)
	if n := utf8.RuneCountInString(cur.Value); n > cur.Limit {
		return nil, fmt.Errorf("%w: %s (%d > %d)", ErrBlockLimitExceed, cur.Label, n, cur.Limit)
	}
	now := store.Now()
	cur.UpdatedAt = now
	tagsJSON, _ := json.Marshal(cur.Tags)
	if len(cur.Tags) == 0 {
		tagsJSON = []byte("[]")
	}
	ro, hid := 0, 0
	if cur.ReadOnly {
		ro = 1
	}
	if cur.Hidden {
		hid = 1
	}
	_, err = bs.st.DB().Exec(
		`UPDATE letta_memory_blocks SET label=?, description=?, value=?, char_limit=?, read_only=?, hidden=?, tags_json=?, updated_at=? WHERE id=?`,
		cur.Label, cur.Description, cur.Value, cur.Limit, ro, hid, string(tagsJSON), now, cur.ID,
	)
	if err != nil {
		return nil, err
	}
	bs.recordVersion(cur, editedBy, "admin_update")
	bs.syncPersonaToAccounts(cur)
	return cur, nil
}

// Delete soft-deletes a block while preserving its version history and edit log.
func (bs *BlockStore) Delete(id string) error {
	return bs.DeleteBy(id, "admin")
}

// DeleteBy soft-deletes a block, unmounts its links (saving them for restore),
// records a tombstone version snapshot, and appends a letta_memory_edit_log row.
func (bs *BlockStore) DeleteBy(id, editedBy string) error {
	if editedBy == "" {
		editedBy = "admin"
	}
	cur, err := bs.GetByID(id)
	if errors.Is(err, ErrBlockNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	linksJSON, _ := json.Marshal(cur.Links)
	if len(cur.Links) == 0 {
		linksJSON = []byte("[]")
	}
	now := store.Now()
	bs.recordVersion(cur, editedBy, "deleted")
	_, _ = bs.st.DB().Exec(`DELETE FROM letta_block_links WHERE block_id=?`, id)
	_, err = bs.st.DB().Exec(
		`UPDATE letta_memory_blocks SET deleted_at=?, deleted_links_json=?, updated_at=? WHERE id=?`,
		now, string(linksJSON), now, id,
	)
	if err != nil {
		return err
	}
	acctID := ""
	for _, l := range cur.Links {
		if l.Type == "account" && l.ID != "" {
			acctID = l.ID
			break
		}
	}
	bs.RecordEditLog(EditLogEntry{
		AccountID: acctID,
		BlockID:   cur.ID,
		Label:     cur.Label,
		Op:        "block_delete",
		Summary:   cur.Value,
		EditedBy:  editedBy,
	})
	return nil
}

// ListDeleted returns soft-deleted blocks (newest deletion first) so operators can restore them.
func (bs *BlockStore) ListDeleted() ([]Block, error) {
	rows, err := bs.st.DB().Query(`
		SELECT id, label, description, value, char_limit, read_only, hidden, tags_json, deleted_links_json, created_at, updated_at, deleted_at
		FROM letta_memory_blocks WHERE deleted_at != '' ORDER BY deleted_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Block{}
	for rows.Next() {
		var b Block
		var ro, hid int
		var tagsJSON, linksJSON string
		if err := rows.Scan(&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &linksJSON, &b.CreatedAt, &b.UpdatedAt, &b.DeletedAt); err != nil {
			return nil, err
		}
		b.ReadOnly = ro != 0
		b.Hidden = hid != 0
		_ = json.Unmarshal([]byte(tagsJSON), &b.Tags)
		_ = json.Unmarshal([]byte(linksJSON), &b.Links)
		out = append(out, b)
	}
	return out, rows.Err()
}

// Restore un-deletes a soft-deleted block, restores its saved scope links,
// records a version snapshot, and appends an edit log entry.
func (bs *BlockStore) Restore(id, editedBy string) (*Block, error) {
	if editedBy == "" {
		editedBy = "admin"
	}
	var b Block
	var ro, hid int
	var tagsJSON, linksJSON string
	err := bs.st.DB().QueryRow(`
		SELECT id, label, description, value, char_limit, read_only, hidden, tags_json, deleted_links_json, created_at, updated_at, deleted_at
		FROM letta_memory_blocks WHERE id=? AND deleted_at != ''`, id).Scan(
		&b.ID, &b.Label, &b.Description, &b.Value, &b.Limit, &ro, &hid, &tagsJSON, &linksJSON, &b.CreatedAt, &b.UpdatedAt, &b.DeletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBlockNotFound
	}
	if err != nil {
		return nil, err
	}
	now := store.Now()
	_, err = bs.st.DB().Exec(
		`UPDATE letta_memory_blocks SET deleted_at='', deleted_links_json='[]', updated_at=? WHERE id=?`,
		now, id,
	)
	if err != nil {
		return nil, err
	}
	var savedLinks []ScopeRef
	_ = json.Unmarshal([]byte(linksJSON), &savedLinks)
	acctID := ""
	for _, l := range savedLinks {
		if l.Type != "" && l.ID != "" {
			_ = bs.Link(id, l.Type, l.ID)
			if l.Type == "account" && acctID == "" {
				acctID = l.ID
			}
		}
	}
	restored, err := bs.GetByID(id)
	if err != nil {
		return nil, err
	}
	bs.recordVersion(restored, editedBy, "restored")
	bs.syncPersonaToAccounts(restored)
	bs.RecordEditLog(EditLogEntry{
		AccountID: acctID,
		BlockID:   restored.ID,
		Label:     restored.Label,
		Op:        "block_restore",
		Summary:   restored.Value,
		EditedBy:  editedBy,
	})
	return restored, nil
}

// ListVersions returns all saved snapshots for blockID, newest first.
func (bs *BlockStore) ListVersions(blockID string) ([]BlockVersion, error) {
	rows, err := bs.st.DB().Query(`
		SELECT id,block_id,version,label,description,value,char_limit,read_only,edited_by,edit_reason,created_at
		FROM letta_block_versions WHERE block_id=? ORDER BY version DESC LIMIT 100`, blockID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BlockVersion{}
	for rows.Next() {
		var v BlockVersion
		var ro int
		if err := rows.Scan(&v.ID, &v.BlockID, &v.Version, &v.Label, &v.Description, &v.Value, &v.Limit, &ro, &v.EditedBy, &v.EditReason, &v.CreatedAt); err != nil {
			return nil, err
		}
		v.ReadOnly = ro != 0
		out = append(out, v)
	}
	return out, rows.Err()
}

// Rollback restores a block's value/metadata to the given version number and
// saves a new version snapshot recording the rollback.
func (bs *BlockStore) Rollback(blockID string, version int, editedBy string) (*Block, error) {
	var v BlockVersion
	var ro int
	err := bs.st.DB().QueryRow(`
		SELECT id,block_id,version,label,description,value,char_limit,read_only,edited_by,edit_reason,created_at
		FROM letta_block_versions WHERE block_id=? AND version=?`, blockID, version).Scan(
		&v.ID, &v.BlockID, &v.Version, &v.Label, &v.Description, &v.Value, &v.Limit, &ro, &v.EditedBy, &v.EditReason, &v.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrVersionNotFound
	}
	if err != nil {
		return nil, err
	}
	cur, err := bs.GetByID(blockID)
	if err != nil {
		return nil, err
	}
	cur.Label = v.Label
	cur.Description = v.Description
	cur.Value = v.Value
	cur.Limit = v.Limit
	cur.ReadOnly = ro != 0
	cur.UpdatedAt = store.Now()
	_, err = bs.st.DB().Exec(
		`UPDATE letta_memory_blocks SET label=?, description=?, value=?, char_limit=?, read_only=?, updated_at=? WHERE id=?`,
		cur.Label, cur.Description, cur.Value, cur.Limit, ro, cur.UpdatedAt, cur.ID,
	)
	if err != nil {
		return nil, err
	}
	bs.recordVersion(cur, editedBy, fmt.Sprintf("rollback_to_v%d", version))
	bs.syncPersonaToAccounts(cur)
	return cur, nil
}

func (bs *BlockStore) syncPersonaToAccounts(b *Block) {
	if b == nil || b.Label != PersonaBlockLabel {
		return
	}
	links, err := bs.ListLinks(b.ID)
	if err != nil {
		return
	}
	for _, l := range links {
		if l.Type == "account" && l.ID != "" {
			_, _ = bs.st.DB().Exec(`UPDATE accounts SET persona=?, updated_at=? WHERE id=?`, b.Value, store.Now(), l.ID)
		}
	}
}

// EnsurePersonaBlock guarantees an account has a mutable 'persona' core block
// initialized from accounts.persona (idempotent migration for Q1 B).
func (bs *BlockStore) EnsurePersonaBlock(accountID, currentPersona string) (*Block, error) {
	if accountID == "" {
		return nil, errors.New("account_id required")
	}
	if existing, err := bs.GetByLabel("account", accountID, PersonaBlockLabel); err == nil {
		return existing, nil
	}
	val := strings.TrimSpace(currentPersona)
	if val == "" {
		val = DefaultPersonaText
	}
	if r := []rune(val); len(r) > PersonaBlockLimit {
		val = string(r[:PersonaBlockLimit])
	}
	return bs.CreateBy(Block{
		Label:       PersonaBlockLabel,
		Description: DefaultPersonaDesc,
		Value:       val,
		Limit:       PersonaBlockLimit,
		ReadOnly:    false,
	}, "account", accountID, "migration")
}

// SyncPersonaFromAccount updates (or creates) the account's persona block when
// the operator edits accounts.persona in the admin UI.
func (bs *BlockStore) SyncPersonaFromAccount(accountID, persona, editedBy string) error {
	if bs == nil || accountID == "" {
		return nil
	}
	if editedBy == "" {
		editedBy = "admin"
	}
	b, err := bs.GetByLabel("account", accountID, PersonaBlockLabel)
	if errors.Is(err, ErrBlockNotFound) {
		created, cerr := bs.EnsurePersonaBlock(accountID, persona)
		if cerr == nil && created != nil {
			bs.RecordEditLog(EditLogEntry{
				AccountID: accountID,
				BlockID:   created.ID,
				Label:     PersonaBlockLabel,
				Op:        "account_persona_sync",
				Summary:   created.Value,
				EditedBy:  editedBy,
			})
		}
		return cerr
	}
	if err != nil {
		return err
	}
	if b.Value == persona {
		return nil
	}
	b.Value = persona
	updated, err := bs.UpdateAdmin(b.ID, *b, editedBy)
	if err == nil && updated != nil {
		bs.RecordEditLog(EditLogEntry{
			AccountID: accountID,
			BlockID:   updated.ID,
			Label:     PersonaBlockLabel,
			Op:        "account_persona_sync",
			Summary:   updated.Value,
			EditedBy:  editedBy,
		})
	}
	return err
}

// MigrateAllAccounts ensures every existing account has its persona block
// populated from accounts.persona (idempotent).
func (bs *BlockStore) MigrateAllAccounts() error {
	rows, err := bs.st.DB().Query(`SELECT id, persona FROM accounts`)
	if err != nil {
		return err
	}
	type pair struct{ id, persona string }
	var accts []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.persona); err == nil {
			accts = append(accts, p)
		}
	}
	rows.Close()
	for _, a := range accts {
		if _, err := bs.EnsurePersonaBlock(a.id, a.persona); err != nil {
			return err
		}
	}
	return nil
}

func (bs *BlockStore) saveValueBy(b *Block, newVal, editedBy, op string) (*Block, error) {
	if b.ReadOnly {
		return nil, fmt.Errorf("%w: %s", ErrBlockReadOnly, b.Label)
	}
	newVal = sanitizeValue(newVal)
	if n := utf8.RuneCountInString(newVal); n > b.Limit {
		return nil, fmt.Errorf("%w: %s (%d > %d)", ErrBlockLimitExceed, b.Label, n, b.Limit)
	}
	now := store.Now()
	_, err := bs.st.DB().Exec(
		`UPDATE letta_memory_blocks SET value=?, updated_at=? WHERE id=?`,
		newVal, now, b.ID,
	)
	if err != nil {
		return nil, err
	}
	b.Value = newVal
	b.UpdatedAt = now
	bs.recordVersion(b, editedBy, op)
	bs.syncPersonaToAccounts(b)
	return b, nil
}

// Append mirrors Letta's core_memory_append.
func (bs *BlockStore) Append(scopeType, scopeID, label, content string) (*Block, error) {
	return bs.AppendInScopes([]ScopeRef{{Type: scopeType, ID: scopeID}}, label, content, "agent")
}

// AppendInScopes appends content to the first matching block in scopes.
func (bs *BlockStore) AppendInScopes(scopes []ScopeRef, label, content, editedBy string) (*Block, error) {
	b, err := bs.GetByLabelInScopes(scopes, label)
	if err != nil {
		return nil, err
	}
	next := content
	if b.Value != "" {
		next = b.Value + "\n" + content
	}
	return bs.saveValueBy(b, next, editedBy, "core_memory_append")
}

// Replace mirrors Letta's core_memory_replace / memory_replace (exact unique match).
func (bs *BlockStore) Replace(scopeType, scopeID, label, oldStr, newStr string) (*Block, error) {
	return bs.ReplaceInScopes([]ScopeRef{{Type: scopeType, ID: scopeID}}, label, oldStr, newStr, "agent")
}

// ReplaceInScopes performs exact unique replacement on the first matching block in scopes.
func (bs *BlockStore) ReplaceInScopes(scopes []ScopeRef, label, oldStr, newStr, editedBy string) (*Block, error) {
	b, err := bs.GetByLabelInScopes(scopes, label)
	if err != nil {
		return nil, err
	}
	if oldStr == "" {
		return nil, ErrReplaceNoMatch
	}
	cnt := strings.Count(b.Value, oldStr)
	if cnt == 0 {
		return nil, fmt.Errorf("%w: %q", ErrReplaceNoMatch, oldStr)
	}
	if cnt > 1 {
		return nil, fmt.Errorf("%w: %d matches", ErrReplaceAmbiguous, cnt)
	}
	next := strings.Replace(b.Value, oldStr, newStr, 1)
	return bs.saveValueBy(b, next, editedBy, "core_memory_replace")
}

// InsertLine mirrors Letta's memory_insert (1-based line index, -1 appends to end).
func (bs *BlockStore) InsertLine(scopeType, scopeID, label, newStr string, insertLine int) (*Block, error) {
	return bs.InsertLineInScopes([]ScopeRef{{Type: scopeType, ID: scopeID}}, label, newStr, insertLine, "agent")
}

// InsertLineInScopes inserts a line into the first matching block in scopes.
func (bs *BlockStore) InsertLineInScopes(scopes []ScopeRef, label, newStr string, insertLine int, editedBy string) (*Block, error) {
	b, err := bs.GetByLabelInScopes(scopes, label)
	if err != nil {
		return nil, err
	}
	if b.Value == "" {
		if insertLine == -1 || insertLine == 0 || insertLine == 1 {
			return bs.saveValueBy(b, newStr, editedBy, "memory_insert")
		}
		return nil, fmt.Errorf("%w: %d on empty block", ErrInvalidInsertLine, insertLine)
	}
	lines := strings.Split(b.Value, "\n")
	if insertLine == -1 || insertLine > len(lines) {
		lines = append(lines, newStr)
	} else if insertLine >= 1 {
		idx := insertLine - 1
		lines = append(lines[:idx], append([]string{newStr}, lines[idx:]...)...)
	} else {
		return nil, fmt.Errorf("%w: %d", ErrInvalidInsertLine, insertLine)
	}
	return bs.saveValueBy(b, strings.Join(lines, "\n"), editedBy, "memory_insert")
}

// Rethink mirrors Letta's memory_rethink (full block rewrite).
func (bs *BlockStore) Rethink(scopeType, scopeID, label, newMemory string) (*Block, error) {
	return bs.RethinkInScopes([]ScopeRef{{Type: scopeType, ID: scopeID}}, label, newMemory, "agent")
}

// RethinkInScopes rewrites the entire value of the first matching block in scopes.
func (bs *BlockStore) RethinkInScopes(scopes []ScopeRef, label, newMemory, editedBy string) (*Block, error) {
	b, err := bs.GetByLabelInScopes(scopes, label)
	if err != nil {
		return nil, err
	}
	return bs.saveValueBy(b, newMemory, editedBy, "memory_rethink")
}

// SplitBlocksByReadOnly partitions blocks into read-only (safe for stable
// prompt-cache prefix) and mutable (placed in volatile turn tail).
func SplitBlocksByReadOnly(blocks []Block) (readOnly, mutable []Block) {
	for _, b := range blocks {
		if b.Hidden {
			continue
		}
		if b.ReadOnly {
			readOnly = append(readOnly, b)
		} else {
			mutable = append(mutable, b)
		}
	}
	return readOnly, mutable
}

// CompileBlocks renders non-hidden blocks using Letta's XML format
// (letta/schemas/memory.py: _render_memory_blocks_standard / _line_numbered).
func CompileBlocks(blocks []Block, lineNumbered bool) string {
	var renderable []Block
	for _, b := range blocks {
		if !b.Hidden {
			renderable = append(renderable, b)
		}
	}
	if len(renderable) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<memory_blocks>\nThe following memory blocks are currently engaged in your core memory unit:\n\n")
	for idx, b := range renderable {
		label := b.Label
		if label == "" {
			label = "block"
		}
		fmt.Fprintf(&sb, "<%s>\n<description>\n%s\n</description>\n<metadata>", label, b.Description)
		if b.ReadOnly {
			sb.WriteString("\n- read_only=true")
		}
		fmt.Fprintf(&sb, "\n- chars_current=%d\n- chars_limit=%d\n</metadata>\n", utf8.RuneCountInString(b.Value), b.Limit)
		if lineNumbered {
			fmt.Fprintf(&sb, "<warning>\n%s\n</warning>\n", LineNumberHeaderWarning)
		}
		sb.WriteString("<value>\n")
		if b.Value != "" {
			if lineNumbered {
				for i, line := range strings.Split(b.Value, "\n") {
					fmt.Fprintf(&sb, "%d→ %s\n", i+1, line)
				}
			} else {
				sb.WriteString(b.Value + "\n")
			}
		}
		fmt.Fprintf(&sb, "</value>\n</%s>\n", label)
		if idx != len(renderable)-1 {
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n</memory_blocks>")
	return sb.String()
}

// CompileBlocksPlain renders blocks as label+value only (G6
// resident slimming): for runs without memory-edit tools, the
// description (edit routing), metadata (char counts/limit), line
// numbers and the line-number warning are affordances for edits
// the model cannot make, so they are omitted. The values — the
// actual persona/pinned content — render verbatim.
func CompileBlocksPlain(blocks []Block) string {
	var renderable []Block
	for _, b := range blocks {
		if !b.Hidden && strings.TrimSpace(b.Value) != "" {
			renderable = append(renderable, b)
		}
	}
	if len(renderable) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<memory_blocks>\n")
	for _, b := range renderable {
		label := b.Label
		if label == "" {
			label = "block"
		}
		fmt.Fprintf(&sb, "<%s>\n%s\n</%s>\n", label, b.Value, label)
	}
	sb.WriteString("</memory_blocks>")
	return sb.String()
}

// SerializeMarkdown mirrors letta/services/memory_repo/block_markdown.py.
func SerializeMarkdown(b Block) string {
	var fm []string
	if b.Description != "" {
		fm = append(fm, fmt.Sprintf("description: %q", b.Description))
	}
	if b.Limit > 0 && b.Limit != DefaultBlockCharLimit {
		fm = append(fm, fmt.Sprintf("limit: %d", b.Limit))
	}
	if b.ReadOnly {
		fm = append(fm, "read_only: true")
	}
	if len(fm) == 0 {
		return b.Value
	}
	return "---\n" + strings.Join(fm, "\n") + "\n---\n" + b.Value
}

// ExportMemFS converts a list of blocks into a map of filename -> Markdown+YAML content.
func ExportMemFS(blocks []Block) map[string]string {
	out := make(map[string]string, len(blocks))
	for _, b := range blocks {
		name := strings.TrimSpace(b.Label)
		if name == "" {
			name = b.ID
		}
		key := name + ".md"
		if _, exists := out[key]; exists {
			key = name + "-" + b.ID + ".md"
		}
		out[key] = SerializeMarkdown(b)
	}
	return out
}

// ParseMarkdown parses a Markdown block with optional YAML frontmatter.
func ParseMarkdown(label, raw string) Block {
	b := Block{Label: label, Limit: DefaultBlockCharLimit}
	if !strings.HasPrefix(raw, "---\n") {
		b.Value = raw
		return b
	}
	rest := raw[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		b.Value = raw
		return b
	}
	header := rest[:end]
	b.Value = rest[end+5:]
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "description:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "description:"))
			v = strings.Trim(v, "\"'")
			b.Description = v
		} else if strings.HasPrefix(line, "read_only:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "read_only:"))
			b.ReadOnly = strings.EqualFold(v, "true")
		}
	}
	return b
}
