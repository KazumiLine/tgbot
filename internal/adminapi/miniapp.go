package adminapi

import (
	_ "embed"
	"errors"
	"net/http"
	"strings"
	"time"

	"tgagent/internal/vault"
)

//go:embed miniapp_secret.html
var miniappSecretHTML []byte

func (s *Server) hasValidAdminSession(r *http.Request) bool {
	c, err := r.Cookie("tgagent_session")
	return err == nil && s.validSession(c.Value)
}

func (s *Server) miniappSecretPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(miniappSecretHTML)
}

func (s *Server) miniappGetSecretRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.Vault == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "vault unavailable"})
		return
	}
	tok := strings.TrimSpace(r.URL.Query().Get("token"))
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing token"})
		return
	}
	req, err := s.Vault.GetSecretInputByToken(tok)
	if err != nil {
		if errors.Is(err, vault.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "invalid or unknown token"})
			return
		}
		writeErr(w, err)
		return
	}
	if req.Status != "pending" {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this form has already been used or expired", "status": req.Status})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"site":       req.Site,
		"label":      req.Label,
		"kind":       req.Kind,
		"prompt":     req.Prompt,
		"fields":     req.Fields,
		"expires_at": req.ExpiresAt,
		"status":     req.Status,
	})
}

func (s *Server) miniappSubmitSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.Vault == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "vault unavailable"})
		return
	}
	var in struct {
		Token       string `json:"token"`
		InitData    string `json:"init_data"`
		Site        string `json:"site"`
		Label       string `json:"label"`
		Username    string `json:"username"`
		Password    string `json:"password"`
		APIKey      string `json:"api_key"`
		OTPCode     string `json:"otp_code"`
		SecretValue string `json:"secret_value"`
		TOTPSecret  string `json:"totp_secret"`
		Notes       string `json:"notes"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	tok := strings.TrimSpace(in.Token)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing token"})
		return
	}

	req, err := s.Vault.GetSecretInputByToken(tok)
	if err != nil {
		if errors.Is(err, vault.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "invalid or unknown token"})
			return
		}
		writeErr(w, err)
		return
	}
	if req.Status != "pending" {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this form has already been used or expired"})
		return
	}

	// Authenticate caller: require EITHER valid Telegram Mini App initData
	// (matching operator_user_id when set) OR a valid Web Admin session cookie.
	initData := strings.TrimSpace(in.InitData)
	if initData != "" {
		enc := s.Store.GetSetting("helper_bot_token_enc")
		botToken := ""
		if enc != "" && s.Secrets != nil {
			botToken, _ = s.Secrets.DecryptString(enc)
		}
		user, verr := VerifyTelegramInitData(initData, botToken, time.Now(), time.Hour)
		if verr != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Telegram authentication failed: " + verr.Error()})
			return
		}
		if req.OperatorUserID != 0 && user.ID != req.OperatorUserID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "only the authorized operator can submit this secret form"})
			return
		}
	} else if !s.hasValidAdminSession(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "please open this link inside Telegram Mini App or log in to Web Admin first"})
		return
	}

	completedReq, cred, err := s.Vault.CompleteSecretInput(tok, vault.SubmitSecretInputParams{
		Site:        in.Site,
		Label:       in.Label,
		Username:    in.Username,
		Password:    in.Password,
		APIKey:      in.APIKey,
		OTPCode:     in.OTPCode,
		SecretValue: in.SecretValue,
		TOTPSecret:  in.TOTPSecret,
		Notes:       in.Notes,
	})
	if err != nil {
		if errors.Is(err, vault.ErrSecretInputUnavailable) {
			writeJSON(w, http.StatusGone, map[string]any{"error": "this form has already been used or expired"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	if s.OnSecretSubmitted != nil {
		go s.OnSecretSubmitted(completedReq, cred)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"vault_cred_id": cred.ID,
		"site":          cred.Domain,
		"label":         cred.Label,
	})
}
