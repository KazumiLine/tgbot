// Package store is the SQLite persistence layer (pure-Go modernc driver).
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) DB() *sql.DB  { return s.db }
func (s *Store) Close() error { return s.db.Close() }

func Now() string { return time.Now().UTC().Format(time.RFC3339) }

const schema = `
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS admin(id INTEGER PRIMARY KEY CHECK(id=1), username TEXT NOT NULL, pass_hash TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS accounts(
 id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', phone TEXT NOT NULL DEFAULT '',
 tg_user_id INTEGER NOT NULL DEFAULT 0, api_id INTEGER NOT NULL DEFAULT 0, api_hash_enc TEXT NOT NULL DEFAULT '',
 session_enc TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'stopped',
 persona TEXT NOT NULL DEFAULT '', operator_user_id INTEGER NOT NULL DEFAULT 0,
 model_profile_id TEXT NOT NULL DEFAULT '', utility_profile_id TEXT NOT NULL DEFAULT '',
 enabled INTEGER NOT NULL DEFAULT 1, daily_token_budget INTEGER DEFAULT 0,
 auto_bio INTEGER DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS model_profiles(
 id TEXT PRIMARY KEY, name TEXT NOT NULL, provider TEXT NOT NULL, base_url TEXT NOT NULL DEFAULT '',
 model TEXT NOT NULL, api_key_enc TEXT NOT NULL DEFAULT '', temperature REAL NOT NULL DEFAULT 0.7,
 max_tokens INTEGER NOT NULL DEFAULT 4096, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS skills(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, name TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '',
 content TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS chat_policies(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, chat_id INTEGER NOT NULL, chat_type TEXT NOT NULL DEFAULT '',
 title TEXT NOT NULL DEFAULT '', accepted INTEGER NOT NULL DEFAULT 1, full_access INTEGER NOT NULL DEFAULT 0,
 selective INTEGER NOT NULL DEFAULT 1, rules TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
 UNIQUE(account_id, chat_id));
CREATE TABLE IF NOT EXISTS tool_permissions(
 account_id TEXT NOT NULL, tool_name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
 PRIMARY KEY(account_id, tool_name));
CREATE TABLE IF NOT EXISTS mcp_servers(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, name TEXT NOT NULL, transport TEXT NOT NULL DEFAULT 'stdio',
 command TEXT NOT NULL DEFAULT '', args TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
 enabled INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS messages(
 id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL, chat_id INTEGER NOT NULL,
 chat_type TEXT NOT NULL DEFAULT '', sender_id INTEGER NOT NULL DEFAULT 0, sender_name TEXT NOT NULL DEFAULT '',
 role TEXT NOT NULL DEFAULT 'user', content TEXT NOT NULL, tg_msg_id INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_messages_chat ON messages(account_id, chat_id, id);
CREATE INDEX IF NOT EXISTS idx_messages_tg_msg ON messages(account_id, chat_id, tg_msg_id);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, content='messages', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
 INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content); END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF content ON messages BEGIN
 INSERT INTO messages_fts(messages_fts, rowid, content) VALUES ('delete', old.id, old.content);
 INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content); END;
CREATE TABLE IF NOT EXISTS summaries(
 account_id TEXT NOT NULL, chat_id INTEGER NOT NULL, summary TEXT NOT NULL DEFAULT '',
 up_to_id INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL, PRIMARY KEY(account_id, chat_id));
CREATE TABLE IF NOT EXISTS memories(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, scope TEXT NOT NULL DEFAULT 'global',
 chat_id INTEGER NOT NULL DEFAULT 0, content TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
 created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS memory_vectors(
 memory_id TEXT PRIMARY KEY, model TEXT NOT NULL DEFAULT '', dim INTEGER NOT NULL DEFAULT 0,
 vector BLOB NOT NULL, content_hash TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS routines(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'routine',
 prompt TEXT NOT NULL, chat_id INTEGER NOT NULL DEFAULT 0, interval_minutes INTEGER NOT NULL DEFAULT 60,
 enabled INTEGER NOT NULL DEFAULT 1, next_run_at TEXT NOT NULL DEFAULT '', last_run_at TEXT NOT NULL DEFAULT '',
 last_status TEXT NOT NULL DEFAULT '', fail_count INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS wallets(
 id TEXT PRIMARY KEY, label TEXT NOT NULL, chain TEXT NOT NULL, address TEXT NOT NULL,
 privkey_enc TEXT NOT NULL, limit_single TEXT NOT NULL DEFAULT '', limit_daily TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS address_book(
 id TEXT PRIMARY KEY, label TEXT NOT NULL, chain TEXT NOT NULL, address TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS payment_intents(
 id TEXT PRIMARY KEY, wallet_id TEXT NOT NULL, chain TEXT NOT NULL, asset TEXT NOT NULL,
 to_address TEXT NOT NULL, amount TEXT NOT NULL, fee_estimate TEXT NOT NULL DEFAULT '',
 fee_cap TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'proposed', tx_hash TEXT NOT NULL DEFAULT '',
 error TEXT NOT NULL DEFAULT '', idempotency_key TEXT NOT NULL DEFAULT '', initiator TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL, expires_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS audit_logs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL DEFAULT '', initiator TEXT NOT NULL DEFAULT '',
 tool TEXT NOT NULL, args TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '',
 error TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'done', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS usage_logs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL DEFAULT '', profile_id TEXT NOT NULL DEFAULT '',
 model TEXT NOT NULL DEFAULT '', prompt_tokens INTEGER NOT NULL DEFAULT 0,
 completion_tokens INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS app_logs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, level TEXT NOT NULL, message TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS approvals(
 id TEXT PRIMARY KEY, kind TEXT NOT NULL, ref_id TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending', answer TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL, expires_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS approval_grants(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
 scope TEXT NOT NULL DEFAULT '', chat_id INTEGER NOT NULL DEFAULT 0,
 pattern TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
 expires_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS handoff_grants(
 id TEXT PRIMARY KEY, from_account_id TEXT NOT NULL, to_account_id TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tool_results(
 id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL DEFAULT '',
 run_id TEXT NOT NULL DEFAULT '', tool TEXT NOT NULL DEFAULT '',
 args TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cursor_sessions(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL, workspace TEXT NOT NULL, session_id TEXT NOT NULL,
 updated_at TEXT NOT NULL, UNIQUE(account_id, workspace));
CREATE TABLE IF NOT EXISTS inline_button_callbacks(
 id TEXT PRIMARY KEY, account_id TEXT NOT NULL DEFAULT '', chat_id INTEGER NOT NULL DEFAULT 0,
 label TEXT NOT NULL DEFAULT '', value TEXT NOT NULL DEFAULT '',
 clicked_by INTEGER NOT NULL DEFAULT 0, clicked_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
 message_id INTEGER NOT NULL DEFAULT 0, batch TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS agent_jobs(
 id TEXT PRIMARY KEY,
 account_id TEXT NOT NULL,
 chat_id INTEGER NOT NULL DEFAULT 0,
 chat_title TEXT NOT NULL DEFAULT '',
 trigger_source TEXT NOT NULL DEFAULT '',
 user_prompt TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'running',
 iteration_count INTEGER NOT NULL DEFAULT 0,
 tool_call_count INTEGER NOT NULL DEFAULT 0,
 final_reply TEXT NOT NULL DEFAULT '',
 error_text TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 finished_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS idx_agent_jobs_started ON agent_jobs(started_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_jobs_status ON agent_jobs(status, started_at DESC);
CREATE TABLE IF NOT EXISTS agent_job_steps(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 job_id TEXT NOT NULL,
 seq INTEGER NOT NULL,
 iteration INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL,
 tool_name TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 duration_ms INTEGER NOT NULL DEFAULT 0,
 is_error INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_agent_job_steps_job_seq ON agent_job_steps(job_id, seq);
CREATE TABLE IF NOT EXISTS cursor_agents(
 agent_id TEXT PRIMARY KEY,
 job_id TEXT NOT NULL DEFAULT '',
 account_id TEXT NOT NULL,
 chat_id INTEGER NOT NULL DEFAULT 0,
 run_id TEXT NOT NULL DEFAULT '',
 agent_url TEXT NOT NULL DEFAULT '',
 workspace TEXT NOT NULL DEFAULT '',
 repo_url TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'running',
 trigger_msg_id INTEGER NOT NULL DEFAULT 0,
 progress_msg_id INTEGER NOT NULL DEFAULT 0,
 final_msg_id INTEGER NOT NULL DEFAULT 0,
 prompt_preview TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_cursor_agents_chat ON cursor_agents(account_id, chat_id, updated_at DESC);
`

func (s *Store) migrate() error {
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Column additions for pre-existing databases: check PRAGMA
	// table_info first, then ALTER TABLE (SQLite has no ADD COLUMN
	// IF NOT EXISTS).
	for _, c := range []struct{ table, column, ddl string }{
		{"audit_logs", "status", `ALTER TABLE audit_logs ADD COLUMN status TEXT NOT NULL DEFAULT 'done'`},
		{"approvals", "answer", `ALTER TABLE approvals ADD COLUMN answer TEXT NOT NULL DEFAULT ''`},
		{"approvals", "chat_id", `ALTER TABLE approvals ADD COLUMN chat_id INTEGER NOT NULL DEFAULT 0`},
		{"approvals", "tg_msg_id", `ALTER TABLE approvals ADD COLUMN tg_msg_id INTEGER NOT NULL DEFAULT 0`},
		{"accounts", "daily_token_budget", `ALTER TABLE accounts ADD COLUMN daily_token_budget INTEGER DEFAULT 0`},
		{"accounts", "auto_bio", `ALTER TABLE accounts ADD COLUMN auto_bio INTEGER DEFAULT 0`},
		{"messages", "reply_to_id", `ALTER TABLE messages ADD COLUMN reply_to_id INTEGER NOT NULL DEFAULT 0`},
		{"messages", "reply_quote", `ALTER TABLE messages ADD COLUMN reply_quote TEXT NOT NULL DEFAULT ''`},
		{"messages", "media_path", `ALTER TABLE messages ADD COLUMN media_path TEXT NOT NULL DEFAULT ''`},
		{"messages", "media_mime", `ALTER TABLE messages ADD COLUMN media_mime TEXT NOT NULL DEFAULT ''`},
		{"app_logs", "account_id", `ALTER TABLE app_logs ADD COLUMN account_id TEXT NOT NULL DEFAULT ''`},
		{"app_logs", "chat_id", `ALTER TABLE app_logs ADD COLUMN chat_id INTEGER NOT NULL DEFAULT 0`},
		{"usage_logs", "cached_tokens", `ALTER TABLE usage_logs ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0`},
		// Message edits: when the stored text was last replaced by a Telegram edit.
		{"messages", "edited_at", `ALTER TABLE messages ADD COLUMN edited_at TEXT NOT NULL DEFAULT ''`},
		// Turn state of an incoming user message: pending (recorded, no
		// outcome yet), replied (the assistant replied to a turn containing
		// it), silent (turn finished without a reply / consumed by a command).
		{"messages", "turn_state", `ALTER TABLE messages ADD COLUMN turn_state TEXT NOT NULL DEFAULT ''`},
		// Natural-language conditions under which a selective group replies
		// to messages that neither @mention the assistant nor reply to it.
		{"chat_policies", "selective_conditions", `ALTER TABLE chat_policies ADD COLUMN selective_conditions TEXT NOT NULL DEFAULT ''`},
		// Tool-selection model profiles (account level): primary and
		// fallback. Empty = not set (tool selection uses the utility model).
		{"accounts", "tool_selector_profile_id", `ALTER TABLE accounts ADD COLUMN tool_selector_profile_id TEXT NOT NULL DEFAULT ''`},
		{"accounts", "tool_selector_fallback_profile_id", `ALTER TABLE accounts ADD COLUMN tool_selector_fallback_profile_id TEXT NOT NULL DEFAULT ''`},
		// Per-model thinking switch. 1 (default) = send no reasoning_effort
		// (model default, same as before this column existed); 0 = send
		// "reasoning_effort":"none".
		{"model_profiles", "thinking", `ALTER TABLE model_profiles ADD COLUMN thinking INTEGER NOT NULL DEFAULT 1`},
		// Per-chat sampling & session policy fields (0 or '' = inherit global default).
		{"chat_policies", "sampling_mode", `ALTER TABLE chat_policies ADD COLUMN sampling_mode TEXT NOT NULL DEFAULT ''`},
		{"chat_policies", "sampling_interval_min", `ALTER TABLE chat_policies ADD COLUMN sampling_interval_min INTEGER NOT NULL DEFAULT 0`},
		{"chat_policies", "debounce_sec", `ALTER TABLE chat_policies ADD COLUMN debounce_sec INTEGER NOT NULL DEFAULT 0`},
		{"chat_policies", "lookback_count", `ALTER TABLE chat_policies ADD COLUMN lookback_count INTEGER NOT NULL DEFAULT 0`},
		{"chat_policies", "max_concurrent_sessions", `ALTER TABLE chat_policies ADD COLUMN max_concurrent_sessions INTEGER NOT NULL DEFAULT 0`},
		{"chat_policies", "last_processed_msg_id", `ALTER TABLE chat_policies ADD COLUMN last_processed_msg_id INTEGER NOT NULL DEFAULT 0`},
		// Letta metrics & inner-thoughts logging (Q7) + archival tags (Q3 B).
		{"agent_jobs", "memory_edits", `ALTER TABLE agent_jobs ADD COLUMN memory_edits INTEGER NOT NULL DEFAULT 0`},
		{"agent_jobs", "context_tokens", `ALTER TABLE agent_jobs ADD COLUMN context_tokens INTEGER NOT NULL DEFAULT 0`},
		{"agent_job_steps", "reasoning", `ALTER TABLE agent_job_steps ADD COLUMN reasoning TEXT NOT NULL DEFAULT ''`},
		{"memories", "tags_json", `ALTER TABLE memories ADD COLUMN tags_json TEXT NOT NULL DEFAULT '[]'`},
		// Cursor Cloud Agents API metadata on agent_jobs.
		{"agent_jobs", "cursor_agent_id", `ALTER TABLE agent_jobs ADD COLUMN cursor_agent_id TEXT NOT NULL DEFAULT ''`},
		{"agent_jobs", "cursor_run_id", `ALTER TABLE agent_jobs ADD COLUMN cursor_run_id TEXT NOT NULL DEFAULT ''`},
		{"agent_jobs", "cursor_agent_url", `ALTER TABLE agent_jobs ADD COLUMN cursor_agent_url TEXT NOT NULL DEFAULT ''`},
		// Dispatcher (Phase 1): link observability jobs to durable tasks
		// and stamp audit rows with the owning task id.
		{"agent_jobs", "parent_job_id", `ALTER TABLE agent_jobs ADD COLUMN parent_job_id TEXT NOT NULL DEFAULT ''`},
		{"agent_jobs", "task_id", `ALTER TABLE agent_jobs ADD COLUMN task_id TEXT NOT NULL DEFAULT ''`},
		{"audit_logs", "task_id", `ALTER TABLE audit_logs ADD COLUMN task_id TEXT NOT NULL DEFAULT ''`},
		// Scoped-grant expiry (audit M18): '' = no expiry (legacy rows
		// and non-taint tiered grants); taint grants get a deadline.
		{"approval_grants", "expires_at", `ALTER TABLE approval_grants ADD COLUMN expires_at TEXT NOT NULL DEFAULT ''`},
	} {
		if err := s.ensureColumn(c.table, c.column, c.ddl); err != nil {
			return fmt.Errorf("migrate %s.%s: %w", c.table, c.column, err)
		}
	}
	// Q3 B one-time idempotent migration: promote pre-existing pending memories to approved.
	if s.GetSetting("letta_migrated_pending_memories") == "" {
		_, _ = s.db.Exec(`UPDATE memories SET status='approved' WHERE status='pending'`)
		_ = s.SetSetting("letta_migrated_pending_memories", "1")
	}
	return nil
}

func (s *Store) ensureColumn(table, column, ddl string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	_, err = s.db.Exec(ddl)
	return err
}

func (s *Store) GetSetting(key string) string {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return v
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) Log(level, message string) {
	s.LogChat(level, "", 0, message)
}

// LogChat records an app_logs entry attributed to an account/chat so the
// admin Logs page can show where it happened. chatID 0 = not chat-scoped.
func (s *Store) LogChat(level, accountID string, chatID int64, message string) {
	_, _ = s.db.Exec(`INSERT INTO app_logs(level,message,account_id,chat_id,created_at) VALUES(?,?,?,?,?)`,
		level, message, accountID, chatID, Now())
}

func truncateAudit(s string) string {
	if len(s) > 4000 {
		return s[:4000]
	}
	return s
}

// Audit records a completed tool call in one shot (status='done';
// the error text, if any, is kept in the error column). Prefer
// AuditIntent+AuditFinish (audit-first) for new call sites.
func (s *Store) Audit(accountID, initiator, tool, args, result, errText string) {
	s.AuditTask(accountID, initiator, tool, args, result, errText, "")
}

// AuditTask is Audit stamped with the dispatch task id that owns the
// call (empty for foreground/direct runs), so taint/grant/direct-send
// records join the task tree in audit_logs (design §9).
func (s *Store) AuditTask(accountID, initiator, tool, args, result, errText, taskID string) {
	_, err := s.db.Exec(`INSERT INTO audit_logs(account_id,initiator,tool,args,result,error,status,created_at,task_id)
		VALUES(?,?,?,?,?,?,'done',?,?)`, accountID, initiator, tool, truncateAudit(args),
		truncateAudit(result), errText, Now(), taskID)
	if err != nil {
		// Pre-migration database without task_id: fall back unstamped.
		_, _ = s.db.Exec(`INSERT INTO audit_logs(account_id,initiator,tool,args,result,error,status,created_at)
			VALUES(?,?,?,?,?,?,'done',?)`, accountID, initiator, tool, truncateAudit(args),
			truncateAudit(result), errText, Now())
	}
}

// AuditIntent writes the audit row BEFORE a tool runs
// (status='intent') and returns its id, so a crash mid-execution
// still leaves a trace. Returns 0 on failure.
func (s *Store) AuditIntent(accountID, initiator, tool, args string) int64 {
	return s.AuditIntentTask(accountID, initiator, tool, args, "")
}

// AuditIntentTask is AuditIntent stamped with the dispatch task id that
// owns the call (empty for foreground/direct runs), so the whole task
// tree is traceable in audit_logs.
func (s *Store) AuditIntentTask(accountID, initiator, tool, args, taskID string) int64 {
	res, err := s.db.Exec(`INSERT INTO audit_logs(account_id,initiator,tool,args,status,created_at,task_id)
		VALUES(?,?,?,?,'intent',?,?)`, accountID, initiator, tool, truncateAudit(args), Now(), taskID)
	if err != nil {
		// Pre-migration database without task_id: fall back unstamped.
		res, err = s.db.Exec(`INSERT INTO audit_logs(account_id,initiator,tool,args,status,created_at)
			VALUES(?,?,?,?,'intent',?)`, accountID, initiator, tool, truncateAudit(args), Now())
		if err != nil {
			return 0
		}
	}
	id, _ := res.LastInsertId()
	return id
}

// AuditFinish completes an AuditIntent row: status='done', or
// 'error' when errText is non-empty.
func (s *Store) AuditFinish(id int64, result, errText string) {
	if id == 0 {
		return
	}
	status := "done"
	if errText != "" {
		status = "error"
	}
	_, _ = s.db.Exec(`UPDATE audit_logs SET result=?,error=?,status=? WHERE id=?`,
		truncateAudit(result), errText, status, id)
}

func (s *Store) Usage(accountID, profileID, model string, prompt, completion int) {
	s.UsageCached(accountID, profileID, model, prompt, completion, 0)
}

// UsageCached records a model call including prompt-cache hit tokens.
func (s *Store) UsageCached(accountID, profileID, model string, prompt, completion, cached int) {
	_, _ = s.db.Exec(`INSERT INTO usage_logs(account_id,profile_id,model,prompt_tokens,completion_tokens,cached_tokens,created_at)
		VALUES(?,?,?,?,?,?,?)`, accountID, profileID, model, prompt, completion, cached, Now())
}
