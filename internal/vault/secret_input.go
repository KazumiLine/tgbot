package vault

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

const secretInputSchema = `
CREATE TABLE IF NOT EXISTS secret_input_requests(
 id TEXT PRIMARY KEY,
 token TEXT NOT NULL UNIQUE,
 account_id TEXT NOT NULL DEFAULT '',
 chat_id INTEGER NOT NULL DEFAULT 0,
 chat_type TEXT NOT NULL DEFAULT 'private',
 operator_user_id INTEGER NOT NULL DEFAULT 0,
 site TEXT NOT NULL DEFAULT '',
 label TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL DEFAULT 'login',
 fields_json TEXT NOT NULL DEFAULT '[]',
 prefill_username TEXT NOT NULL DEFAULT '',
 prompt TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending',
 vault_cred_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 expires_at TEXT NOT NULL,
 completed_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS idx_secret_input_token ON secret_input_requests(token);
`

// ErrSecretInputUnavailable is returned when a secret input token is
// missing, already completed, canceled, or expired.
var ErrSecretInputUnavailable = errors.New("secret input request is invalid, expired, or already used")

// SecretInputField describes one field rendered in the Mini App form.
type SecretInputField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type"` // text | password | textarea
	Required    bool   `json:"required"`
	Placeholder string `json:"placeholder,omitempty"`
	Value       string `json:"value,omitempty"`
}

// SecretInputRequest is the non-secret metadata for a one-time secret
// input session. It never contains submitted secrets.
type SecretInputRequest struct {
	ID              string             `json:"id"`
	Token           string             `json:"token,omitempty"`
	AccountID       string             `json:"account_id"`
	ChatID          int64              `json:"chat_id"`
	ChatType        string             `json:"chat_type"`
	OperatorUserID  int64              `json:"operator_user_id"`
	Site            string             `json:"site"`
	Label           string             `json:"label"`
	Kind            string             `json:"kind"`
	Fields          []SecretInputField `json:"fields"`
	PrefillUsername string             `json:"prefill_username,omitempty"`
	Prompt          string             `json:"prompt"`
	Status          string             `json:"status"`
	VaultCredID     string             `json:"vault_cred_id,omitempty"`
	CreatedAt       string             `json:"created_at"`
	ExpiresAt       string             `json:"expires_at"`
	CompletedAt     string             `json:"completed_at,omitempty"`
}

// CreateSecretInputParams configures a new one-time secret input session.
type CreateSecretInputParams struct {
	AccountID       string
	ChatID          int64
	ChatType        string
	OperatorUserID  int64
	Site            string
	Label           string
	Kind            string // login | api_key | otp | custom
	PrefillUsername string
	Prompt          string
	Fields          []SecretInputField
	TTL             time.Duration
}

// SubmitSecretInputParams holds the values submitted by the Mini App.
// None of these fields are ever logged or written to chat history.
type SubmitSecretInputParams struct {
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

func defaultFieldsForKind(kind, prefillUser string) []SecretInputField {
	switch kind {
	case "api_key":
		return []SecretInputField{
			{Key: "api_key", Label: "API Key / Token", Type: "password", Required: true, Placeholder: "貼上 API Key 或存取權杖"},
			{Key: "username", Label: "帳號 / 識別名稱（選填）", Type: "text", Required: false, Placeholder: "選填，例如 Account ID 或 Email", Value: prefillUser},
			{Key: "notes", Label: "備註（選填）", Type: "textarea", Required: false, Placeholder: "選填備註"},
		}
	case "otp":
		return []SecretInputField{
			{Key: "otp_code", Label: "驗證碼 / OTP", Type: "text", Required: true, Placeholder: "輸入一次性驗證碼"},
			{Key: "notes", Label: "備註（選填）", Type: "textarea", Required: false, Placeholder: "選填備註"},
		}
	case "custom", "secret":
		return []SecretInputField{
			{Key: "secret_value", Label: "機密內容", Type: "password", Required: true, Placeholder: "輸入機密值 / 密碼 / 金鑰"},
			{Key: "username", Label: "帳號 / 識別名稱（選填）", Type: "text", Required: false, Placeholder: "選填", Value: prefillUser},
			{Key: "notes", Label: "備註（選填）", Type: "textarea", Required: false, Placeholder: "選填備註"},
		}
	default: // login
		return []SecretInputField{
			{Key: "username", Label: "帳號 / Email", Type: "text", Required: true, Placeholder: "例如 user@example.com", Value: prefillUser},
			{Key: "password", Label: "密碼", Type: "password", Required: true, Placeholder: "輸入登入密碼"},
			{Key: "totp_secret", Label: "2FA / TOTP 密鑰（選填）", Type: "password", Required: false, Placeholder: "Base32 密鑰，無則留空"},
			{Key: "notes", Label: "備註（選填）", Type: "textarea", Required: false, Placeholder: "選填備註"},
		}
	}
}

func randomHexToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CreateSecretInput creates a one-time secret input request in SQLite.
func (s *Service) CreateSecretInput(in CreateSecretInputParams) (*SecretInputRequest, error) {
	site := strings.TrimSpace(in.Site)
	if site == "" {
		return nil, errors.New("site is required")
	}
	normSite, err := NormalizeDomain(site)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	switch kind {
	case "", "login":
		kind = "login"
	case "api_key", "otp", "custom":
	case "secret":
		kind = "custom"
	default:
		return nil, fmt.Errorf("invalid kind %q (must be login, api_key, otp, or custom)", in.Kind)
	}
	chatType := strings.TrimSpace(in.ChatType)
	if chatType == "" {
		chatType = "private"
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = normSite
	}
	fields := in.Fields
	if len(fields) == 0 {
		fields = defaultFieldsForKind(kind, strings.TrimSpace(in.PrefillUsername))
	}
	fieldsJSON, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	// 16 bytes = 32 hex chars (128-bit): unguessable and well within every
	// Telegram client's startapp parameter limits.
	tok, err := randomHexToken(16)
	if err != nil {
		return nil, err
	}
	id := secrets.NewID()
	now := time.Now().UTC()
	createdAt := now.Format(time.RFC3339)
	expiresAt := now.Add(ttl).Format(time.RFC3339)

	_, err = s.st.DB().Exec(`INSERT INTO secret_input_requests(
		id, token, account_id, chat_id, chat_type, operator_user_id,
		site, label, kind, fields_json, prefill_username, prompt,
		status, vault_cred_id, created_at, expires_at, completed_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'pending','',?,?, '')`,
		id, tok, strings.TrimSpace(in.AccountID), in.ChatID, chatType, in.OperatorUserID,
		normSite, label, kind, string(fieldsJSON), strings.TrimSpace(in.PrefillUsername), strings.TrimSpace(in.Prompt),
		createdAt, expiresAt)
	if err != nil {
		return nil, err
	}
	return &SecretInputRequest{
		ID: id, Token: tok, AccountID: strings.TrimSpace(in.AccountID),
		ChatID: in.ChatID, ChatType: chatType, OperatorUserID: in.OperatorUserID,
		Site: normSite, Label: label, Kind: kind, Fields: fields,
		PrefillUsername: strings.TrimSpace(in.PrefillUsername),
		Prompt:          strings.TrimSpace(in.Prompt), Status: "pending",
		CreatedAt: createdAt, ExpiresAt: expiresAt,
	}, nil
}

// GetSecretInputByToken loads a secret input request by its one-time token.
// If pending and past expires_at, it transitions status to "expired".
func (s *Service) GetSecretInputByToken(token string) (*SecretInputRequest, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrNotFound
	}
	var req SecretInputRequest
	var fieldsJSON string
	err := s.st.DB().QueryRow(`SELECT id, token, account_id, chat_id, chat_type, operator_user_id,
		site, label, kind, fields_json, prefill_username, prompt,
		status, vault_cred_id, created_at, expires_at, completed_at
		FROM secret_input_requests WHERE token=?`, token).Scan(
		&req.ID, &req.Token, &req.AccountID, &req.ChatID, &req.ChatType, &req.OperatorUserID,
		&req.Site, &req.Label, &req.Kind, &fieldsJSON, &req.PrefillUsername, &req.Prompt,
		&req.Status, &req.VaultCredID, &req.CreatedAt, &req.ExpiresAt, &req.CompletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(fieldsJSON), &req.Fields)
	if req.Status == "pending" {
		if exp, perr := time.Parse(time.RFC3339, req.ExpiresAt); perr == nil && time.Now().UTC().After(exp) {
			req.Status = "expired"
			_, _ = s.st.DB().Exec(`UPDATE secret_input_requests SET status='expired' WHERE token=? AND status='pending'`, token)
		}
	}
	return &req, nil
}

// CompleteSecretInput atomically consumes a pending, unexpired token,
// encrypts and saves the submitted secret into vault_credentials, and
// marks the request completed.
func (s *Service) CompleteSecretInput(token string, in SubmitSecretInputParams) (*SecretInputRequest, *Credential, error) {
	req, err := s.GetSecretInputByToken(token)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil, ErrSecretInputUnavailable
		}
		return nil, nil, err
	}
	if req.Status != "pending" {
		return nil, nil, ErrSecretInputUnavailable
	}

	// Pick the primary secret value based on kind.
	secretVal := ""
	switch req.Kind {
	case "api_key":
		secretVal = strings.TrimSpace(in.APIKey)
		if secretVal == "" {
			secretVal = strings.TrimSpace(in.Password)
		}
		if secretVal == "" {
			return nil, nil, errors.New("api_key is required")
		}
	case "otp":
		secretVal = strings.TrimSpace(in.OTPCode)
		if secretVal == "" {
			secretVal = strings.TrimSpace(in.Password)
		}
		if secretVal == "" {
			return nil, nil, errors.New("otp_code is required")
		}
	case "custom":
		secretVal = strings.TrimSpace(in.SecretValue)
		if secretVal == "" {
			secretVal = strings.TrimSpace(in.Password)
		}
		if secretVal == "" {
			return nil, nil, errors.New("secret_value is required")
		}
	default: // login
		secretVal = in.Password
		if strings.TrimSpace(secretVal) == "" {
			return nil, nil, errors.New("password is required")
		}
	}

	// Atomically claim the token so concurrent submissions cannot replay it.
	nowStr := store.Now()
	res, err := s.st.DB().Exec(
		`UPDATE secret_input_requests SET status='completing' WHERE token=? AND status='pending' AND expires_at > ?`,
		req.Token, nowStr,
	)
	if err != nil {
		return nil, nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, nil, ErrSecretInputUnavailable
	}

	site := strings.TrimSpace(in.Site)
	if site == "" {
		site = req.Site
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = req.Label
	}
	username := strings.TrimSpace(in.Username)
	if username == "" {
		username = req.PrefillUsername
	}
	totp := strings.TrimSpace(in.TOTPSecret)
	notes := strings.TrimSpace(in.Notes)
	if notes == "" && req.Kind != "login" {
		notes = "kind=" + req.Kind + " (via Telegram Mini App)"
	}

	acctID := req.AccountID
	credIn := Input{
		AccountID: &acctID,
		Label:     &label,
		Domain:    &site,
		Username:  &username,
		Password:  &secretVal,
		Notes:     &notes,
	}
	if totp != "" {
		credIn.TOTPSecret = &totp
	}

	cred, err := s.Create(credIn)
	if err != nil {
		// Revert status so the user can fix validation errors (e.g. bad TOTP base32).
		_, _ = s.st.DB().Exec(`UPDATE secret_input_requests SET status='pending' WHERE token=? AND status='completing'`, req.Token)
		return nil, nil, err
	}

	completedAt := store.Now()
	if _, err := s.st.DB().Exec(
		`UPDATE secret_input_requests SET status='completed', vault_cred_id=?, completed_at=? WHERE token=?`,
		cred.ID, completedAt, req.Token,
	); err != nil {
		return nil, nil, err
	}
	req.Status = "completed"
	req.VaultCredID = cred.ID
	req.CompletedAt = completedAt
	req.Site = cred.Domain
	req.Label = cred.Label
	return req, cred, nil
}
