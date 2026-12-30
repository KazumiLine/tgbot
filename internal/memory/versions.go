package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tgagent/internal/store"
)

// MemoryVersion is a restorable point-in-time snapshot of a long-term memory row.
type MemoryVersion struct {
	ID           int64    `json:"id"`
	MemoryID     string   `json:"memory_id"`
	AccountID    string   `json:"account_id"`
	Scope        string   `json:"scope"`
	ChatID       int64    `json:"chat_id"`
	Content      string   `json:"content"`
	Status       string   `json:"status"`
	Source       string   `json:"source"`
	Pinned       bool     `json:"pinned"`
	Tags         []string `json:"tags,omitempty"`
	ReplacesID   string   `json:"replaces_id,omitempty"`
	SupersededBy string   `json:"superseded_by,omitempty"`
	ValidFrom    string   `json:"valid_from,omitempty"`
	Op           string   `json:"op"`
	EditedBy     string   `json:"edited_by"`
	CreatedAt    string   `json:"created_at"`
}

const memoryVersionsSchema = `
CREATE TABLE IF NOT EXISTS memory_versions(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 memory_id TEXT NOT NULL,
 account_id TEXT NOT NULL,
 scope TEXT NOT NULL,
 chat_id INTEGER NOT NULL DEFAULT 0,
 content TEXT NOT NULL,
 status TEXT NOT NULL,
 source TEXT NOT NULL DEFAULT '',
 pinned INTEGER NOT NULL DEFAULT 0,
 tags_json TEXT NOT NULL DEFAULT '[]',
 replaces_id TEXT NOT NULL DEFAULT '',
 superseded_by TEXT NOT NULL DEFAULT '',
 valid_from TEXT NOT NULL DEFAULT '',
 op TEXT NOT NULL DEFAULT '',
 edited_by TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memory_versions_mem ON memory_versions(memory_id, id DESC);
`

func (s *Service) migrateVersions() {
	if s == nil || s.st == nil {
		return
	}
	_, _ = s.st.DB().Exec(memoryVersionsSchema)
	if !s.hasColumn("memory_versions", "valid_from") {
		_, _ = s.st.DB().Exec(`ALTER TABLE memory_versions ADD COLUMN valid_from TEXT NOT NULL DEFAULT ''`)
	}
}

// RecordMemoryVersion saves a point-in-time snapshot of lt into memory_versions.
func (s *Service) RecordMemoryVersion(lt *LongTerm, op, editedBy string) {
	if s == nil || s.st == nil || lt == nil || lt.ID == "" {
		return
	}
	pinned := 0
	if lt.Pinned {
		pinned = 1
	}
	tagsJSON := "[]"
	if len(lt.Tags) > 0 {
		if b, err := json.Marshal(lt.Tags); err == nil {
			tagsJSON = string(b)
		}
	}
	_, _ = s.st.DB().Exec(`
		INSERT INTO memory_versions(memory_id,account_id,scope,chat_id,content,status,source,pinned,tags_json,replaces_id,superseded_by,valid_from,op,edited_by,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		lt.ID, lt.AccountID, lt.Scope, lt.ChatID, lt.Content, lt.Status, lt.Source, pinned, tagsJSON, lt.ReplacesID, lt.SupersededBy, lt.ValidFrom, op, editedBy, store.Now(),
	)
}

// RecordMemoryVersionByID snapshots the current DB row for memoryID (if found).
func (s *Service) RecordMemoryVersionByID(memoryID, op, editedBy string) *LongTerm {
	if s == nil || s.st == nil || memoryID == "" {
		return nil
	}
	lt, err := s.GetFull(memoryID)
	if err != nil || lt == nil {
		return nil
	}
	// Also fetch tags_json if present.
	var tagsJSON string
	if err := s.st.DB().QueryRow(`SELECT COALESCE(tags_json,'[]') FROM memories WHERE id=?`, memoryID).Scan(&tagsJSON); err == nil {
		_ = json.Unmarshal([]byte(tagsJSON), &lt.Tags)
	}
	s.RecordMemoryVersion(lt, op, editedBy)
	return lt
}

// ListMemoryVersions returns saved snapshots for memoryID (or all recent snapshots when memoryID == "").
func (s *Service) ListMemoryVersions(memoryID string, limit int) ([]MemoryVersion, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(memoryID) != "" {
		rows, err = s.st.DB().Query(`
			SELECT id,memory_id,account_id,scope,chat_id,content,status,source,pinned,tags_json,replaces_id,superseded_by,COALESCE(NULLIF(valid_from,''),created_at),op,edited_by,created_at
			FROM memory_versions WHERE memory_id=? ORDER BY id DESC LIMIT ?`, memoryID, limit)
	} else {
		rows, err = s.st.DB().Query(`
			SELECT id,memory_id,account_id,scope,chat_id,content,status,source,pinned,tags_json,replaces_id,superseded_by,COALESCE(NULLIF(valid_from,''),created_at),op,edited_by,created_at
			FROM memory_versions ORDER BY id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MemoryVersion{}
	for rows.Next() {
		var v MemoryVersion
		var pinned int
		var tagsJSON string
		if err := rows.Scan(&v.ID, &v.MemoryID, &v.AccountID, &v.Scope, &v.ChatID, &v.Content, &v.Status, &v.Source, &pinned, &tagsJSON, &v.ReplacesID, &v.SupersededBy, &v.ValidFrom, &v.Op, &v.EditedBy, &v.CreatedAt); err != nil {
			return nil, err
		}
		v.Pinned = pinned != 0
		_ = json.Unmarshal([]byte(tagsJSON), &v.Tags)
		out = append(out, v)
	}
	return out, rows.Err()
}

// RestoreMemoryVersion restores a long-term memory row from a saved version snapshot.
// If the memory was deleted, it is re-inserted with its original ID.
func (s *Service) RestoreMemoryVersion(versionID int64, editedBy string) (*LongTerm, error) {
	if editedBy == "" {
		editedBy = "admin"
	}
	var v MemoryVersion
	var pinned int
	var tagsJSON string
	err := s.st.DB().QueryRow(`
		SELECT id,memory_id,account_id,scope,chat_id,content,status,source,pinned,tags_json,replaces_id,superseded_by,COALESCE(NULLIF(valid_from,''),created_at),op,edited_by,created_at
		FROM memory_versions WHERE id=?`, versionID).Scan(
		&v.ID, &v.MemoryID, &v.AccountID, &v.Scope, &v.ChatID, &v.Content, &v.Status, &v.Source, &pinned, &tagsJSON, &v.ReplacesID, &v.SupersededBy, &v.ValidFrom, &v.Op, &v.EditedBy, &v.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	v.Pinned = pinned != 0
	_ = json.Unmarshal([]byte(tagsJSON), &v.Tags)

	restoreStatus := v.Status
	if restoreStatus == "" || restoreStatus == "superseded" {
		restoreStatus = "approved"
	}

	if existing, gerr := s.GetFull(v.MemoryID); gerr == nil && existing != nil {
		s.RecordMemoryVersion(existing, "before_restore", editedBy)
		_, err = s.st.DB().Exec(
			`UPDATE memories SET scope=?, content=?, status=?, pinned=?, tags_json=?, superseded_by='', valid_from=? WHERE id=?`,
			v.Scope, v.Content, restoreStatus, pinned, tagsJSON, store.Now(), v.MemoryID,
		)
	} else {
		_, err = s.st.DB().Exec(
			`INSERT INTO memories(id,account_id,scope,chat_id,content,status,source,pinned,tags_json,replaces_id,superseded_by,created_at,valid_from) VALUES(?,?,?,?,?,?,?,?,?,?,'',?,?)`,
			v.MemoryID, v.AccountID, v.Scope, v.ChatID, v.Content, restoreStatus, v.Source, pinned, tagsJSON, v.ReplacesID, v.CreatedAt, store.Now(),
		)
	}
	if err != nil {
		return nil, err
	}
	restored, err := s.GetFull(v.MemoryID)
	if err != nil {
		return nil, err
	}
	restored.Tags = v.Tags
	s.bumpMutations()
	s.RecordMemoryVersion(restored, fmt.Sprintf("restore_v%d", versionID), editedBy)
	if restored.Status == "approved" {
		s.EmbedMemoryAsync(restored.ID)
	} else {
		s.DeleteVector(restored.ID)
	}
	return restored, nil
}

// SupersedeMemory retires oldID as superseded by newID using the standard
// supersede path (recording a version snapshot and removing oldID's vector).
func (s *Service) SupersedeMemory(oldID, newID, editedBy string) (*LongTerm, error) {
	if oldID == "" || newID == "" || oldID == newID {
		return nil, fmt.Errorf("invalid supersede ids")
	}
	if editedBy == "" {
		editedBy = "admin"
	}
	oldLT, err := s.GetFull(oldID)
	if err != nil {
		return nil, err
	}
	if oldLT.Status != "approved" {
		return nil, fmt.Errorf("memory %s is not approved (status=%s)", oldID, oldLT.Status)
	}
	newLT, err := s.GetFull(newID)
	if err != nil {
		return nil, err
	}
	if newLT.Status != "approved" {
		return nil, fmt.Errorf("replacement memory %s is not approved (status=%s)", newID, newLT.Status)
	}
	s.RecordMemoryVersion(oldLT, "before_supersede", editedBy)
	res, err := s.st.DB().Exec(
		`UPDATE memories SET status='superseded', superseded_by=? WHERE id=? AND status='approved'`,
		newID, oldID,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, sql.ErrNoRows
	}
	s.DeleteVector(oldID)
	oldLT.Status = "superseded"
	oldLT.SupersededBy = newID
	s.bumpMutations()
	s.RecordMemoryVersion(oldLT, "superseded", editedBy)
	return oldLT, nil
}
