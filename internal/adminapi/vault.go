package adminapi

import (
	"errors"
	"net/http"
	"strings"

	"tgagent/internal/vault"
)

// Encrypted website credential vault (admin UI). Responses only ever
// contain the safe view (has_password / has_totp); passwords and TOTP
// secrets are write-only.

func (s *Server) vaultReady(w http.ResponseWriter) bool {
	if s.Vault == nil || s.Secrets == nil {
		writeJSON(w, 503, map[string]any{"error": "vault unavailable"})
		return false
	}
	return true
}

func (s *Server) listVault(w http.ResponseWriter, r *http.Request) {
	if !s.vaultReady(w) {
		return
	}
	q := r.URL.Query()
	cs, err := s.Vault.List(strings.TrimSpace(q.Get("account_id")), true, q.Get("query"), q.Get("domain"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, cs)
}

func vaultErr(w http.ResponseWriter, err error) {
	if errors.Is(err, vault.ErrNotFound) {
		writeJSON(w, 404, map[string]any{"error": "credential not found"})
		return
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "domain is required") || strings.HasPrefix(msg, "invalid domain") || strings.HasPrefix(msg, "invalid base32") || strings.HasPrefix(msg, "empty TOTP") {
		writeJSON(w, 400, map[string]any{"error": msg})
		return
	}
	writeErr(w, err)
}

func (s *Server) createVault(w http.ResponseWriter, r *http.Request) {
	if !s.vaultReady(w) {
		return
	}
	var in vault.Input
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.Vault.Create(in)
	if err != nil {
		vaultErr(w, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) updateVault(w http.ResponseWriter, r *http.Request) {
	if !s.vaultReady(w) {
		return
	}
	var in vault.Input
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.Vault.Update(r.PathValue("id"), in)
	if err != nil {
		vaultErr(w, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) deleteVault(w http.ResponseWriter, r *http.Request) {
	if !s.vaultReady(w) {
		return
	}
	if err := s.Vault.Delete(r.PathValue("id")); err != nil {
		vaultErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
