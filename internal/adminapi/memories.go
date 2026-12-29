package adminapi

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"tgagent/internal/letta"
	"tgagent/internal/memory"
)

func (s *Server) setMemoryStatus(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		oldLT := s.Memory.RecordMemoryVersionByID(id, "before_admin_"+status, "admin")
		if status == "approved" {
			if _, err := s.Memory.ApproveMemory(id); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
					return
				}
				writeErr(w, err)
				return
			}
			s.Memory.RecordMemoryVersionByID(id, "admin_approved", "admin")
			s.Memory.EmbedMemoryAsync(id)
			_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
			s.ensureLettaStores()
			if s.LettaBlocks != nil {
				acctID, chatID, summary := "", int64(0), ""
				if oldLT != nil {
					acctID, chatID, summary = oldLT.AccountID, oldLT.ChatID, oldLT.Content
				}
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acctID, ChatID: chatID, BlockID: id, Label: "archival",
					Op: "admin_memory_approve", Summary: summary, EditedBy: "admin",
				})
			}
			s.Store.Log("info", "admin memory approved id="+id)
			writeJSON(w, 200, map[string]any{"ok": true, "status": status})
			return
		}
		if err := s.Memory.SetStatus(id, status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
				return
			}
			writeErr(w, err)
			return
		}
		s.Memory.RecordMemoryVersionByID(id, "admin_"+status, "admin")
		_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
		s.ensureLettaStores()
		if s.LettaBlocks != nil {
			acctID, chatID, summary := "", int64(0), ""
			if oldLT != nil {
				acctID, chatID, summary = oldLT.AccountID, oldLT.ChatID, oldLT.Content
			}
			s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
				AccountID: acctID, ChatID: chatID, BlockID: id, Label: "archival",
				Op: "admin_memory_" + status, Summary: summary, EditedBy: "admin",
			})
		}
		s.Store.Log("info", "admin memory "+status+" id="+id)
		writeJSON(w, 200, map[string]any{"ok": true, "status": status})
	}
}

func (s *Server) updateMemory(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Content string  `json:"content"`
		Status  *string `json:"status"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	content := strings.TrimSpace(in.Content)
	if content == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "content required"})
		return
	}
	if redacted, changed := memory.RedactSecrets(content); changed {
		content = redacted
		s.Store.Log("warn", "admin memory update: redacted sensitive data id="+id)
	}
	oldLT := s.Memory.RecordMemoryVersionByID(id, "before_admin_update", "admin")
	res, err := s.Store.DB().Exec(`UPDATE memories SET content=? WHERE id=?`, content, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
		return
	}
	if in.Status != nil {
		switch *in.Status {
		case "approved":
			_, _ = s.Memory.ApproveMemory(id)
		case "pending", "rejected":
			_ = s.Memory.SetStatus(id, *in.Status)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid status"})
			return
		}
	}
	s.Memory.RecordMemoryVersionByID(id, "admin_update", "admin")
	s.ensureLettaStores()
	if s.LettaBlocks != nil {
		acctID, chatID := "", int64(0)
		summary := content
		if oldLT != nil {
			acctID, chatID = oldLT.AccountID, oldLT.ChatID
			summary = oldLT.Content + " -> " + content
		}
		s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: acctID, ChatID: chatID, BlockID: id, Label: "archival",
			Op: "admin_memory_update", Summary: summary, EditedBy: "admin",
		})
	}
	s.Memory.EmbedMemoryAsync(id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteMemory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	oldLT := s.Memory.RecordMemoryVersionByID(id, "admin_delete", "admin")
	s.Memory.DeleteVector(id)
	_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
	s.ensureLettaStores()
	if s.LettaBlocks != nil && oldLT != nil {
		s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: oldLT.AccountID, ChatID: oldLT.ChatID, BlockID: id, Label: "archival",
			Op: "admin_memory_delete", Summary: oldLT.Content, EditedBy: "admin",
		})
	}
	s.deleteRow(w, r, "memories")
}

func (s *Server) listMemoryVersions(w http.ResponseWriter, r *http.Request) {
	if s.Memory == nil {
		writeJSON(w, 200, []any{})
		return
	}
	memID := r.PathValue("id")
	if memID == "" {
		memID = strings.TrimSpace(r.URL.Query().Get("memory_id"))
	}
	vers, err := s.Memory.ListMemoryVersions(memID, 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, vers)
}

func (s *Server) restoreMemoryVersion(w http.ResponseWriter, r *http.Request) {
	if s.Memory == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "memory unavailable"})
		return
	}
	var in struct {
		VersionID int64 `json:"version_id"`
	}
	if !readJSON(w, r, &in) || in.VersionID <= 0 {
		if in.VersionID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "version_id required"})
		}
		return
	}
	restored, err := s.Memory.RestoreMemoryVersion(in.VersionID, "admin")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory version not found"})
			return
		}
		writeErr(w, err)
		return
	}
	s.ensureLettaStores()
	if s.LettaBlocks != nil {
		s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: restored.AccountID, ChatID: restored.ChatID, BlockID: restored.ID, Label: "archival",
			Op: "admin_memory_restore", Summary: fmt.Sprintf("restore v%d: %s", in.VersionID, restored.Content), EditedBy: "admin",
		})
	}
	writeJSON(w, 200, restored)
}

func (s *Server) supersedeMemory(w http.ResponseWriter, r *http.Request) {
	if s.Memory == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "memory unavailable"})
		return
	}
	oldID := r.PathValue("id")
	var in struct {
		SupersededBy string `json:"superseded_by"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	newID := strings.TrimSpace(in.SupersededBy)
	if newID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "superseded_by required"})
		return
	}
	retired, err := s.Memory.SupersedeMemory(oldID, newID, "admin")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.ensureLettaStores()
	if s.LettaBlocks != nil {
		s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: retired.AccountID, ChatID: retired.ChatID, BlockID: retired.ID, Label: "archival",
			Op: "admin_memory_supersede", Summary: fmt.Sprintf("superseded by %s: %s", newID, retired.Content), EditedBy: "admin",
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "memory": retired})
}

// setMemoryPinned pins or unpins a core memory.
func (s *Server) setMemoryPinned(pinned bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := s.Memory.SetPinned(id, pinned); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
				return
			}
			writeErr(w, err)
			return
		}
		s.Store.Log("info", fmt.Sprintf("admin memory pinned=%v id=%s", pinned, id))
		writeJSON(w, 200, map[string]any{"ok": true, "pinned": pinned})
	}
}
