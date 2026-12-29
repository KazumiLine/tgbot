package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tgagent/internal/store"
)

// Per-person identity memory: one row per (account, Telegram user),
// independent of chat scope, so the agent recognizes who someone is
// across private chats and groups. private_notes are operator-only
// internal notes; callers decide whether they may be exposed (see
// Person.Redact and the pipeline person context).

// Person is one identity record.
type Person struct {
	AccountID    string `json:"account_id"`
	TGUserID     int64  `json:"tg_user_id"`
	DisplayName  string `json:"display_name"`
	Username     string `json:"username"`
	Role         string `json:"role"`
	TrustLevel   string `json:"trust_level"`
	PublicNotes  string            `json:"public_notes"`
	PrivateNotes string            `json:"private_notes"`
	Properties   map[string]string `json:"properties,omitempty"`
	Source       string `json:"source"`
	FirstSeenAt  string `json:"first_seen_at"`
	LastSeenAt   string `json:"last_seen_at"`
	UpdatedAt    string `json:"updated_at"`
}

// PersonPatch carries partial updates: nil = leave unchanged.
type PersonPatch struct {
	DisplayName  *string
	Username     *string
	Role         *string
	TrustLevel   *string
	PublicNotes  *string
	PrivateNotes *string
	Properties   map[string]string // non-nil replaces/merges properties
}

// TrustLevels are the allowed trust_level values.
var TrustLevels = []string{"owner", "trusted", "normal", "restricted"}

// ErrPersonNotFound is returned when a person row does not exist.
var ErrPersonNotFound = errors.New("person not found")

const peopleSchema = `
CREATE TABLE IF NOT EXISTS people(
 account_id TEXT NOT NULL,
 tg_user_id INTEGER NOT NULL,
 display_name TEXT NOT NULL DEFAULT '',
 username TEXT NOT NULL DEFAULT '',
 role TEXT NOT NULL DEFAULT '',
 trust_level TEXT NOT NULL DEFAULT 'normal',
 public_notes TEXT NOT NULL DEFAULT '',
 private_notes TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '',
 first_seen_at TEXT NOT NULL DEFAULT '',
 last_seen_at TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (account_id, tg_user_id));
CREATE INDEX IF NOT EXISTS idx_people_username ON people(account_id, username);
`

func (s *Service) migratePeople() {
	_, _ = s.st.DB().Exec(peopleSchema)
	// Add properties JSON KV column idempotently (Q2 A).
	rows, err := s.st.DB().Query(`PRAGMA table_info(people)`)
	if err == nil {
		hasProps := false
		for rows.Next() {
			var cid int
			var name, typ string
			var nn, pk int
			var dflt sql.NullString
			if rows.Scan(&cid, &name, &typ, &nn, &dflt, &pk) == nil && name == "properties" {
				hasProps = true
			}
		}
		rows.Close()
		if !hasProps {
			_, _ = s.st.DB().Exec(`ALTER TABLE people ADD COLUMN properties TEXT NOT NULL DEFAULT '{}'`)
		}
	}
}

const personCols = `account_id,tg_user_id,display_name,username,role,trust_level,public_notes,private_notes,properties,source,first_seen_at,last_seen_at,updated_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanPerson(r rowScanner) (*Person, error) {
	var p Person
	var propsJSON string
	err := r.Scan(&p.AccountID, &p.TGUserID, &p.DisplayName, &p.Username, &p.Role, &p.TrustLevel,
		&p.PublicNotes, &p.PrivateNotes, &propsJSON, &p.Source, &p.FirstSeenAt, &p.LastSeenAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(propsJSON) != "" && propsJSON != "{}" {
		var m map[string]string
		if json.Unmarshal([]byte(propsJSON), &m) == nil && len(m) > 0 {
			p.Properties = m
		}
	}
	return &p, nil
}

// NormalizeUsername strips a leading @ and surrounding spaces.
func NormalizeUsername(u string) string {
	return strings.TrimPrefix(strings.TrimSpace(u), "@")
}

// ValidTrustLevel reports whether v is an allowed trust level.
func ValidTrustLevel(v string) bool {
	for _, t := range TrustLevels {
		if t == v {
			return true
		}
	}
	return false
}

// Redact returns a copy without private_notes unless includePrivate.
func (p Person) Redact(includePrivate bool) Person {
	if !includePrivate {
		p.PrivateNotes = ""
	}
	return p
}

// TouchPersonSeen records that a Telegram user was seen: inserts an
// auto_seen row on first sight, otherwise refreshes last_seen_at and
// (when non-empty) display_name/username. Operator-curated role,
// trust_level, public_notes, private_notes and source are never
// overwritten.
func (s *Service) TouchPersonSeen(accountID string, tgUserID int64, displayName, username string) error {
	if tgUserID == 0 || accountID == "" {
		return nil
	}
	now := store.Now()
	_, err := s.st.DB().Exec(`INSERT INTO people(account_id,tg_user_id,display_name,username,trust_level,source,first_seen_at,last_seen_at,updated_at)
		VALUES(?,?,?,?,'normal','auto_seen',?,?,?)
		ON CONFLICT(account_id,tg_user_id) DO UPDATE SET
		  last_seen_at=excluded.last_seen_at,
		  display_name=CASE WHEN excluded.display_name<>'' THEN excluded.display_name ELSE people.display_name END,
		  username=CASE WHEN excluded.username<>'' THEN excluded.username ELSE people.username END`,
		accountID, tgUserID, strings.TrimSpace(displayName), NormalizeUsername(username), now, now, now)
	return err
}

// GetPerson returns one person (including private_notes).
func (s *Service) GetPerson(accountID string, tgUserID int64) (*Person, error) {
	p, err := scanPerson(s.st.DB().QueryRow(`SELECT `+personCols+` FROM people WHERE account_id=? AND tg_user_id=?`,
		accountID, tgUserID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPersonNotFound
	}
	return p, err
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)
	return r.Replace(s)
}

func collectPeople(rows *sql.Rows) ([]Person, error) {
	out := []Person{}
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// FindPeople looks up people by exact username (case-insensitive, @
// optional), exact tg_user_id, or display_name substring.
func (s *Service) FindPeople(accountID, query string) ([]Person, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	u := NormalizeUsername(q)
	rows, err := s.st.DB().Query(`SELECT `+personCols+` FROM people WHERE account_id=? AND ((username<>'' AND lower(username)=lower(?)) OR display_name LIKE ? ESCAPE '\' OR CAST(tg_user_id AS TEXT)=?)
		ORDER BY (lower(username)=lower(?)) DESC, last_seen_at DESC LIMIT 20`,
		accountID, u, "%"+escapeLike(q)+"%", u, u)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectPeople(rows)
}

// ListPeople lists people of an account (empty accountID = all), optionally
// filtered by exact role and/or a query matching name/username/role/id/
// public notes (private notes only when searchPrivate).
func (s *Service) ListPeople(accountID, role, query string, searchPrivate bool) ([]Person, error) {
	q := `SELECT ` + personCols + ` FROM people WHERE 1=1`
	var args []any
	if accountID != "" {
		q += ` AND account_id=?`
		args = append(args, accountID)
	}
	if role = strings.TrimSpace(role); role != "" {
		q += ` AND role=?`
		args = append(args, role)
	}
	if query = strings.TrimSpace(query); query != "" {
		like := "%" + escapeLike(NormalizeUsername(query)) + "%"
		q += ` AND (display_name LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\' OR role LIKE ? ESCAPE '\' OR public_notes LIKE ? ESCAPE '\' OR CAST(tg_user_id AS TEXT)=?`
		args = append(args, like, like, like, like, NormalizeUsername(query))
		if searchPrivate {
			q += ` OR private_notes LIKE ? ESCAPE '\'`
			args = append(args, like)
		}
		q += `)`
	}
	q += ` ORDER BY last_seen_at DESC, tg_user_id LIMIT 500`
	rows, err := s.st.DB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectPeople(rows)
}

// UpsertPerson creates or partially updates a curated person record.
// Only non-nil patch fields change; source is recorded when non-empty.
func (s *Service) UpsertPerson(accountID string, tgUserID int64, patch PersonPatch, source string) (*Person, error) {
	if accountID == "" || tgUserID == 0 {
		return nil, fmt.Errorf("account_id and tg_user_id are required")
	}
	if patch.TrustLevel != nil {
		tl := strings.ToLower(strings.TrimSpace(*patch.TrustLevel))
		if tl == "" {
			tl = "normal"
		}
		if !ValidTrustLevel(tl) {
			return nil, fmt.Errorf("invalid trust_level %q (owner|trusted|normal|restricted)", *patch.TrustLevel)
		}
		patch.TrustLevel = &tl
	}
	now := store.Now()
	tx, err := s.st.DB().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO people(account_id,tg_user_id,trust_level,source,first_seen_at,updated_at)
		VALUES(?,?,'normal',?,?,?) ON CONFLICT(account_id,tg_user_id) DO NOTHING`,
		accountID, tgUserID, source, now, now); err != nil {
		return nil, err
	}
	sets := []string{"updated_at=?"}
	args := []any{now}
	if source != "" {
		sets = append(sets, "source=?")
		args = append(args, source)
	}
	for _, f := range []struct {
		col string
		v   *string
	}{
		{"display_name", patch.DisplayName}, {"username", patch.Username}, {"role", patch.Role},
		{"trust_level", patch.TrustLevel}, {"public_notes", patch.PublicNotes}, {"private_notes", patch.PrivateNotes},
	} {
		if f.v == nil {
			continue
		}
		val := strings.TrimSpace(*f.v)
		if f.col == "username" {
			val = NormalizeUsername(val)
		}
		sets = append(sets, f.col+"=?")
		args = append(args, val)
	}
	if patch.Properties != nil {
		clean := make(map[string]string, len(patch.Properties))
		for k, v := range patch.Properties {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k != "" && v != "" {
				clean[k] = v
			}
		}
		raw, _ := json.Marshal(clean)
		sets = append(sets, "properties=?")
		args = append(args, string(raw))
	}
	args = append(args, accountID, tgUserID)
	if _, err := tx.Exec(`UPDATE people SET `+strings.Join(sets, ",")+` WHERE account_id=? AND tg_user_id=?`, args...); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetPerson(accountID, tgUserID)
}

// UpdatePersonPublic lets the agent update ONLY public_notes and custom
// properties on a person (Q2 A). role, trust_level, and private_notes are
// strictly operator-only and are never modified here.
func (s *Service) UpdatePersonPublic(accountID string, tgUserID int64, publicNotes *string, mergeProps map[string]string, source string) (*Person, error) {
	if accountID == "" || tgUserID == 0 {
		return nil, fmt.Errorf("account_id and tg_user_id are required")
	}
	cur, err := s.GetPerson(accountID, tgUserID)
	var merged map[string]string
	if len(mergeProps) > 0 {
		merged = make(map[string]string)
		if err == nil && cur != nil {
			for k, v := range cur.Properties {
				merged[k] = v
			}
		}
		for k, v := range mergeProps {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "" {
				continue
			}
			if v == "" {
				delete(merged, k)
			} else {
				merged[k] = v
			}
		}
	}
	patch := PersonPatch{PublicNotes: publicNotes, Properties: merged}
	return s.UpsertPerson(accountID, tgUserID, patch, source)
}

// DeletePerson removes a person record.
func (s *Service) DeletePerson(accountID string, tgUserID int64) error {
	res, err := s.st.DB().Exec(`DELETE FROM people WHERE account_id=? AND tg_user_id=?`, accountID, tgUserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrPersonNotFound
	}
	return nil
}
