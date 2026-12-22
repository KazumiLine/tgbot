// Package vault is the encrypted website credential vault: site
// logins (username / password / optional TOTP secret) stored with
// passwords and TOTP secrets encrypted at rest via secrets.Box.
// Plaintext secrets never leave this package except to be typed
// directly into a domain-matching browser page
// (browser_fill_credential).
package vault

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

const schema = `
CREATE TABLE IF NOT EXISTS vault_credentials(
 id TEXT PRIMARY KEY,
 account_id TEXT NOT NULL DEFAULT '',
 label TEXT NOT NULL DEFAULT '',
 domain TEXT NOT NULL,
 login_url TEXT NOT NULL DEFAULT '',
 username TEXT NOT NULL DEFAULT '',
 password_enc TEXT NOT NULL DEFAULT '',
 totp_secret_enc TEXT NOT NULL DEFAULT '',
 notes TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_vault_account ON vault_credentials(account_id, domain);
`

// ErrNotFound is returned when a credential does not exist (or is
// not visible to the requesting account).
var ErrNotFound = errors.New("credential not found")

// Service manages vault_credentials.
type Service struct {
	st  *store.Store
	box *secrets.Box
}

// New creates the service and ensures the table exists.
func New(st *store.Store, box *secrets.Box) *Service {
	s := &Service{st: st, box: box}
	_, _ = st.DB().Exec(schema)
	_, _ = st.DB().Exec(secretInputSchema)
	return s
}

// Credential is the safe view of a stored login. It never carries
// the password, the TOTP secret or their encrypted blobs.
type Credential struct {
	ID          string `json:"id"`
	AccountID   string `json:"account_id"`
	Label       string `json:"label"`
	Domain      string `json:"domain"`
	LoginURL    string `json:"login_url"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	HasTOTP     bool   `json:"has_totp"`
	Notes       string `json:"notes"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// Input is a create/update request. On update, nil fields are left
// unchanged; empty Password / TOTPSecret keep the stored value
// (write-only fields). ClearTOTP removes a stored TOTP secret.
type Input struct {
	AccountID  *string `json:"account_id"`
	Label      *string `json:"label"`
	Domain     *string `json:"domain"`
	LoginURL   *string `json:"login_url"`
	Username   *string `json:"username"`
	Password   *string `json:"password"`
	TOTPSecret *string `json:"totp_secret"`
	Notes      *string `json:"notes"`
	ClearTOTP  bool    `json:"clear_totp"`
}

const credCols = `id,account_id,label,domain,login_url,username,password_enc<>'',totp_secret_enc<>'',notes,created_at,updated_at`

type scanner interface{ Scan(dest ...any) error }

func scanCred(r scanner) (*Credential, error) {
	var c Credential
	err := r.Scan(&c.ID, &c.AccountID, &c.Label, &c.Domain, &c.LoginURL, &c.Username,
		&c.HasPassword, &c.HasTOTP, &c.Notes, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s)
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func normalizeTOTP(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	return strings.NewReplacer(" ", "", "-", "").Replace(s)
}

// List returns credentials visible to accountID: shared rows
// (account_id=”) plus rows owned by accountID. When all is true
// (admin view) and accountID is empty, every row is returned.
func (s *Service) List(accountID string, all bool, query, domain string) ([]Credential, error) {
	q := `SELECT ` + credCols + ` FROM vault_credentials WHERE 1=1`
	var args []any
	if !all || accountID != "" {
		q += ` AND (account_id='' OR account_id=?)`
		args = append(args, accountID)
	}
	if query = strings.TrimSpace(query); query != "" {
		like := "%" + escapeLike(query) + "%"
		q += ` AND (label LIKE ? ESCAPE '\' OR domain LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\' OR notes LIKE ? ESCAPE '\' OR login_url LIKE ? ESCAPE '\')`
		args = append(args, like, like, like, like, like)
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		d, err := NormalizeDomain(domain)
		if err != nil {
			d = strings.ToLower(domain)
		}
		// exact, credential domain is a parent of d, or substring
		q += ` AND (domain=? OR ? LIKE '%.'||domain OR domain LIKE ? ESCAPE '\')`
		args = append(args, d, d, "%"+escapeLike(d)+"%")
	}
	q += ` ORDER BY domain, label, created_at`
	rows, err := s.st.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Credential{}
	for rows.Next() {
		c, err := scanCred(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// Get returns one credential's safe view.
func (s *Service) Get(id string) (*Credential, error) {
	c, err := scanCred(s.st.DB().QueryRow(`SELECT `+credCols+` FROM vault_credentials WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// GetForAccount returns a credential only if it is shared or owned
// by accountID (otherwise ErrNotFound).
func (s *Service) GetForAccount(id, accountID string) (*Credential, error) {
	c, err := scanCred(s.st.DB().QueryRow(`SELECT `+credCols+` FROM vault_credentials WHERE id=? AND (account_id='' OR account_id=?)`, id, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (s *Service) encrypt(p *string) (string, error) {
	if p == nil || *p == "" {
		return "", nil
	}
	return s.box.EncryptString(*p)
}

// Create stores a new credential with encrypted password / TOTP secret.
func (s *Service) Create(in Input) (*Credential, error) {
	domain, err := NormalizeDomain(str(in.Domain))
	if err != nil {
		return nil, err
	}
	hasTOTP := in.TOTPSecret != nil && strings.TrimSpace(*in.TOTPSecret) != ""
	if hasTOTP {
		if err := ValidateTOTPSecret(*in.TOTPSecret); err != nil {
			return nil, err
		}
	}
	pw, err := s.encrypt(in.Password)
	if err != nil {
		return nil, err
	}
	totp := ""
	if hasTOTP {
		if totp, err = s.box.EncryptString(normalizeTOTP(*in.TOTPSecret)); err != nil {
			return nil, err
		}
	}
	id := secrets.NewID()
	now := store.Now()
	_, err = s.st.DB().Exec(`INSERT INTO vault_credentials(id,account_id,label,domain,login_url,username,password_enc,totp_secret_enc,notes,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		id, str(in.AccountID), str(in.Label), domain, str(in.LoginURL), str(in.Username), pw, totp, str(in.Notes), now, now)
	if err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Update partially updates a credential. Empty/omitted password or
// totp_secret preserves the stored encrypted value; ClearTOTP
// removes the TOTP secret.
func (s *Service) Update(id string, in Input) (*Credential, error) {
	if _, err := s.Get(id); err != nil {
		return nil, err
	}
	sets := []string{"updated_at=?"}
	args := []any{store.Now()}
	if in.Domain != nil {
		d, err := NormalizeDomain(*in.Domain)
		if err != nil {
			return nil, err
		}
		sets = append(sets, "domain=?")
		args = append(args, d)
	}
	for _, f := range []struct {
		col string
		v   *string
	}{{"account_id", in.AccountID}, {"label", in.Label}, {"login_url", in.LoginURL}, {"username", in.Username}, {"notes", in.Notes}} {
		if f.v != nil {
			sets = append(sets, f.col+"=?")
			args = append(args, strings.TrimSpace(*f.v))
		}
	}
	if in.Password != nil && *in.Password != "" {
		enc, err := s.box.EncryptString(*in.Password)
		if err != nil {
			return nil, err
		}
		sets = append(sets, "password_enc=?")
		args = append(args, enc)
	}
	if in.ClearTOTP {
		sets = append(sets, "totp_secret_enc=''")
	} else if in.TOTPSecret != nil && strings.TrimSpace(*in.TOTPSecret) != "" {
		if err := ValidateTOTPSecret(*in.TOTPSecret); err != nil {
			return nil, err
		}
		enc, err := s.box.EncryptString(normalizeTOTP(*in.TOTPSecret))
		if err != nil {
			return nil, err
		}
		sets = append(sets, "totp_secret_enc=?")
		args = append(args, enc)
	}
	args = append(args, id)
	if _, err := s.st.DB().Exec(`UPDATE vault_credentials SET `+strings.Join(sets, ",")+` WHERE id=?`, args...); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Delete removes a credential.
func (s *Service) Delete(id string) error {
	res, err := s.st.DB().Exec(`DELETE FROM vault_credentials WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SecretFor returns the plaintext value for field ("username",
// "password" or a freshly computed 6-digit "totp") of a credential
// visible to accountID, together with the credential's domain.
// Callers must verify the live page domain BEFORE requesting
// password/totp, and must never log or return the value.
func (s *Service) SecretFor(id, accountID, field string, now time.Time) (value, domain string, err error) {
	var dom, user, pwEnc, totpEnc, owner string
	err = s.st.DB().QueryRow(`SELECT domain,username,password_enc,totp_secret_enc,account_id FROM vault_credentials WHERE id=?`, id).
		Scan(&dom, &user, &pwEnc, &totpEnc, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	if owner != "" && owner != accountID {
		return "", "", ErrNotFound
	}
	switch field {
	case "username":
		if user == "" {
			return "", dom, errors.New("credential has no username")
		}
		return user, dom, nil
	case "password":
		if pwEnc == "" {
			return "", dom, errors.New("credential has no password")
		}
		v, err := s.box.DecryptString(pwEnc)
		if err != nil {
			return "", dom, errors.New("cannot decrypt stored password")
		}
		return v, dom, nil
	case "totp":
		if totpEnc == "" {
			return "", dom, errors.New("credential has no TOTP secret")
		}
		sec, err := s.box.DecryptString(totpEnc)
		if err != nil {
			return "", dom, errors.New("cannot decrypt stored TOTP secret")
		}
		code, err := GenerateTOTP(sec, now)
		return code, dom, err
	}
	return "", dom, fmt.Errorf("invalid field %q (username|password|totp)", field)
}
