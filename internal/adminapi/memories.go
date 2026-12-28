package adminapi

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"tgagent/internal/memory"
)

func (s *Server) setMemoryStatus(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if status == "approved" {
			if _, err := s.Memory.ApproveMemory(id); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
					return
				}
				writeErr(w, err)
				return
			}
			s.Memory.EmbedMemoryAsync(id)
			_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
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
		_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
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
	s.Memory.EmbedMemoryAsync(id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteMemory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.Memory.DeleteVector(id)
	_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, "approval_meta:"+id)
	s.deleteRow(w, r, "memories")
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
