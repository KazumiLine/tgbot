package store

import (
	"path/filepath"
	"testing"
)

// Old databases without the new columns gain them with defaults, and
// existing rows are preserved.
func TestSelectorColumnsMigrationAdditive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,model,created_at) VALUES('p1','m','openai','x','t');
		INSERT INTO accounts(id,name,created_at,updated_at) VALUES('a1','acc','t','t');`)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE accounts DROP COLUMN tool_selector_profile_id`,
		`ALTER TABLE accounts DROP COLUMN tool_selector_fallback_profile_id`,
		`ALTER TABLE model_profiles DROP COLUMN thinking`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var p, f string
	if err := st.DB().QueryRow(`SELECT tool_selector_profile_id, tool_selector_fallback_profile_id FROM accounts WHERE id='a1'`).Scan(&p, &f); err != nil {
		t.Fatal(err)
	}
	var th int
	if err := st.DB().QueryRow(`SELECT thinking FROM model_profiles WHERE id='p1'`).Scan(&th); err != nil {
		t.Fatal(err)
	}
	if p != "" || f != "" || th != 1 {
		t.Fatalf("defaults p=%q f=%q thinking=%d", p, f, th)
	}
	// Re-running migration is a no-op.
	if err := st.migrate(); err != nil {
		t.Fatal(err)
	}
}
