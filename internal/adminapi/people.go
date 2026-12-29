package adminapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"tgagent/internal/memory"
)

// Per-person identity memory (admin sees private_notes).

type personIn struct {
	AccountID    string          `json:"account_id"`
	TGUserID     json.RawMessage `json:"tg_user_id"`
	DisplayName  *string         `json:"display_name"`
	Username     *string         `json:"username"`
	Role         *string         `json:"role"`
	TrustLevel   *string         `json:"trust_level"`
	PublicNotes  *string           `json:"public_notes"`
	PrivateNotes *string           `json:"private_notes"`
	Properties   map[string]string `json:"properties"`
}

func parseID(raw json.RawMessage) int64 {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func (in personIn) patch() memory.PersonPatch {
	return memory.PersonPatch{DisplayName: in.DisplayName, Username: in.Username, Role: in.Role,
		TrustLevel: in.TrustLevel, PublicNotes: in.PublicNotes, PrivateNotes: in.PrivateNotes, Properties: in.Properties}
}

func (s *Server) listPeople(w http.ResponseWriter, r *http.Request) {
	if s.Memory == nil {
		writeJSON(w, 200, []any{})
		return
	}
	q := r.URL.Query()
	ps, err := s.Memory.ListPeople(q.Get("account_id"), q.Get("role"), q.Get("query"), true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, ps)
}

func (s *Server) upsertPerson(accountID string, tgUserID int64, in personIn, w http.ResponseWriter) {
	if s.Memory == nil {
		writeJSON(w, 503, map[string]any{"error": "memory unavailable"})
		return
	}
	if accountID == "" || tgUserID == 0 {
		writeJSON(w, 400, map[string]any{"error": "account_id and tg_user_id are required"})
		return
	}
	p, err := s.Memory.UpsertPerson(accountID, tgUserID, in.patch(), "admin_ui")
	if err != nil {
		if strings.HasPrefix(err.Error(), "invalid trust_level") {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) createPerson(w http.ResponseWriter, r *http.Request) {
	var in personIn
	if !readJSON(w, r, &in) {
		return
	}
	s.upsertPerson(strings.TrimSpace(in.AccountID), parseID(in.TGUserID), in, w)
}

func (s *Server) updatePerson(w http.ResponseWriter, r *http.Request) {
	var in personIn
	if !readJSON(w, r, &in) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("tg_user_id"), 10, 64)
	s.upsertPerson(r.PathValue("account_id"), id, in, w)
}

func (s *Server) deletePerson(w http.ResponseWriter, r *http.Request) {
	if s.Memory == nil {
		writeJSON(w, 503, map[string]any{"error": "memory unavailable"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("tg_user_id"), 10, 64)
	if err := s.Memory.DeletePerson(r.PathValue("account_id"), id); err != nil {
		if errors.Is(err, memory.ErrPersonNotFound) {
			writeJSON(w, 404, map[string]any{"error": "person not found"})
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
