package memory

import "database/sql"

// migrateRetrieval adds the columns used by retrieval mode and the
// supersede flow. Runs on every start; each step is a no-op once applied.
//
//	pinned        1 = core memory, kept in the stable prompt prefix.
//	replaces_id   on a proposal: the approved memory it would supersede.
//	superseded_by on an old memory: the memory that replaced it
//	              (its status becomes "superseded").
//
// When pinned is added for the first time, memories the operator saved
// explicitly with 「記住 X」 (source "operator:<id>") become core memories;
// every other existing memory stays unpinned.
func (s *Service) migrateRetrieval() {
	if !s.hasColumn("memories", "pinned") {
		if _, err := s.st.DB().Exec(`ALTER TABLE memories ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`); err == nil {
			_, _ = s.st.DB().Exec(`UPDATE memories SET pinned=1 WHERE source LIKE 'operator:%'`)
		}
	}
	if !s.hasColumn("memories", "replaces_id") {
		_, _ = s.st.DB().Exec(`ALTER TABLE memories ADD COLUMN replaces_id TEXT NOT NULL DEFAULT ''`)
	}
	if !s.hasColumn("memories", "superseded_by") {
		_, _ = s.st.DB().Exec(`ALTER TABLE memories ADD COLUMN superseded_by TEXT NOT NULL DEFAULT ''`)
	}
	_, _ = s.st.DB().Exec(`CREATE TABLE IF NOT EXISTS memory_vectors(
 memory_id TEXT PRIMARY KEY, model TEXT NOT NULL DEFAULT '', dim INTEGER NOT NULL DEFAULT 0,
 vector BLOB NOT NULL, content_hash TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')`)
}

func (s *Service) hasColumn(table, column string) bool {
	rows, err := s.st.DB().Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return true // don't attempt ALTER when the schema can't be read
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err == nil && name == column {
			return true
		}
	}
	return false
}
