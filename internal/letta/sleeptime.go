package letta

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/store"
)

const (
	SettingSleepTimeEnabled     = "letta_sleeptime_enabled"
	SettingSleepTimeFrequency   = "letta_sleeptime_frequency"
	SettingSleepTimeIdleMinutes = "letta_sleeptime_idle_minutes"
	DefaultSleepTimeFrequency   = 5
	DefaultSleepTimeIdleMinutes = 5
)

// SleepTimeConfig holds the configurable parameters for the background
// sleep-time memory consolidation agent (Q5 B).
type SleepTimeConfig struct {
	Enabled     bool `json:"enabled"`
	Frequency   int  `json:"frequency"`    // run every N turns
	IdleMinutes int  `json:"idle_minutes"` // or after M minutes idle
}

// SleepTimeState tracks per-(account, chat) consolidation progress.
type SleepTimeState struct {
	AccountID      string `json:"account_id"`
	ChatID         int64  `json:"chat_id"`
	LastMsgID      int64  `json:"last_msg_id"`
	TurnsSinceRun  int    `json:"turns_since_run"`
	LastActivityAt string `json:"last_activity_at"`
	LastRunAt      string `json:"last_run_at"`
}

const sleeptimeSchema = `
CREATE TABLE IF NOT EXISTS letta_sleeptime_state(
 account_id TEXT NOT NULL,
 chat_id INTEGER NOT NULL,
 last_msg_id INTEGER NOT NULL DEFAULT 0,
 turns_since_run INTEGER NOT NULL DEFAULT 0,
 last_activity_at TEXT NOT NULL DEFAULT '',
 last_run_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(account_id, chat_id)
);
`

// SleepTimeStore persists sleep-time consolidation state.
type SleepTimeStore struct {
	st *store.Store
}

func NewSleepTimeStore(st *store.Store) (*SleepTimeStore, error) {
	if _, err := st.DB().Exec(sleeptimeSchema); err != nil {
		return nil, err
	}
	return &SleepTimeStore{st: st}, nil
}

// Config reads the current SleepTimeConfig from settings (with sensible defaults).
func (ss *SleepTimeStore) Config() SleepTimeConfig {
	cfg := SleepTimeConfig{
		Enabled:     true,
		Frequency:   DefaultSleepTimeFrequency,
		IdleMinutes: DefaultSleepTimeIdleMinutes,
	}
	if ss == nil || ss.st == nil {
		return cfg
	}
	if v := strings.TrimSpace(ss.st.GetSetting(SettingSleepTimeEnabled)); v != "" {
		cfg.Enabled = v != "0" && !strings.EqualFold(v, "false")
	}
	if v, err := strconv.Atoi(strings.TrimSpace(ss.st.GetSetting(SettingSleepTimeFrequency))); err == nil && v > 0 {
		cfg.Frequency = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(ss.st.GetSetting(SettingSleepTimeIdleMinutes))); err == nil && v > 0 {
		cfg.IdleMinutes = v
	}
	return cfg
}

// SaveConfig persists SleepTimeConfig into settings.
func (ss *SleepTimeStore) SaveConfig(cfg SleepTimeConfig) error {
	if cfg.Frequency <= 0 {
		cfg.Frequency = DefaultSleepTimeFrequency
	}
	if cfg.IdleMinutes <= 0 {
		cfg.IdleMinutes = DefaultSleepTimeIdleMinutes
	}
	en := "0"
	if cfg.Enabled {
		en = "1"
	}
	if err := ss.st.SetSetting(SettingSleepTimeEnabled, en); err != nil {
		return err
	}
	if err := ss.st.SetSetting(SettingSleepTimeFrequency, strconv.Itoa(cfg.Frequency)); err != nil {
		return err
	}
	return ss.st.SetSetting(SettingSleepTimeIdleMinutes, strconv.Itoa(cfg.IdleMinutes))
}

// RecordTurn increments turns_since_run for (accountID, chatID) and reports
// whether the configured turn frequency threshold has been reached.
func (ss *SleepTimeStore) RecordTurn(accountID string, chatID int64) (due bool, turns int) {
	if ss == nil || ss.st == nil || accountID == "" || chatID == 0 {
		return false, 0
	}
	cfg := ss.Config()
	if !cfg.Enabled {
		return false, 0
	}
	now := store.Now()
	_, _ = ss.st.DB().Exec(`
		INSERT INTO letta_sleeptime_state(account_id,chat_id,last_msg_id,turns_since_run,last_activity_at,last_run_at)
		VALUES(?,?,0,1,?,'')
		ON CONFLICT(account_id,chat_id) DO UPDATE SET
			turns_since_run = turns_since_run + 1,
			last_activity_at = excluded.last_activity_at`, accountID, chatID, now)
	_ = ss.st.DB().QueryRow(`SELECT turns_since_run FROM letta_sleeptime_state WHERE account_id=? AND chat_id=?`, accountID, chatID).Scan(&turns)
	return turns >= cfg.Frequency, turns
}

// GetState returns the current SleepTimeState for (accountID, chatID).
func (ss *SleepTimeStore) GetState(accountID string, chatID int64) SleepTimeState {
	var st SleepTimeState
	st.AccountID = accountID
	st.ChatID = chatID
	if ss == nil || ss.st == nil {
		return st
	}
	_ = ss.st.DB().QueryRow(
		`SELECT last_msg_id,turns_since_run,last_activity_at,last_run_at FROM letta_sleeptime_state WHERE account_id=? AND chat_id=?`,
		accountID, chatID,
	).Scan(&st.LastMsgID, &st.TurnsSinceRun, &st.LastActivityAt, &st.LastRunAt)
	return st
}

// MarkConsolidated resets turns_since_run and advances last_msg_id.
func (ss *SleepTimeStore) MarkConsolidated(accountID string, chatID, lastMsgID int64) error {
	now := store.Now()
	_, err := ss.st.DB().Exec(`
		INSERT INTO letta_sleeptime_state(account_id,chat_id,last_msg_id,turns_since_run,last_activity_at,last_run_at)
		VALUES(?,?,?,0,?,?)
		ON CONFLICT(account_id,chat_id) DO UPDATE SET
			last_msg_id = CASE WHEN excluded.last_msg_id > last_msg_id THEN excluded.last_msg_id ELSE last_msg_id END,
			turns_since_run = 0,
			last_run_at = excluded.last_run_at`, accountID, chatID, lastMsgID, now, now)
	return err
}

// DueIdleChats returns chats with unconsolidated turns that have been idle
// for at least idleMinutes.
func (ss *SleepTimeStore) DueIdleChats(now time.Time) ([]SleepTimeState, error) {
	if ss == nil || ss.st == nil {
		return nil, nil
	}
	cfg := ss.Config()
	if !cfg.Enabled {
		return nil, nil
	}
	cutoff := now.UTC().Add(-time.Duration(cfg.IdleMinutes) * time.Minute).Format(time.RFC3339)
	rows, err := ss.st.DB().Query(`
		SELECT account_id,chat_id,last_msg_id,turns_since_run,last_activity_at,last_run_at
		FROM letta_sleeptime_state
		WHERE turns_since_run > 0 AND last_activity_at != '' AND last_activity_at <= ?
		ORDER BY last_activity_at ASC LIMIT 20`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SleepTimeState
	for rows.Next() {
		var st SleepTimeState
		if err := rows.Scan(&st.AccountID, &st.ChatID, &st.LastMsgID, &st.TurnsSinceRun, &st.LastActivityAt, &st.LastRunAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ConsolidationPlan is the structured JSON output from the sleep-time agent.
type ConsolidationPlan struct {
	BlockEdits []struct {
		Label      string `json:"label"`
		Op         string `json:"op"`          // append | replace | rethink
		Content    string `json:"content"`     // for append / rethink
		OldContent string `json:"old_content"` // for replace
		NewContent string `json:"new_content"` // for replace
	} `json:"block_edits"`
	ArchivalInserts []struct {
		Content    string   `json:"content"`
		Scope      string   `json:"scope"`        // global | chat
		Tags       []string `json:"tags"`
		Supersedes string   `json:"supersedes"`   // optional old memory ID
	} `json:"archival_inserts"`
	PersonUpdates []struct {
		TGUserID    int64             `json:"tg_user_id"`
		PublicNotes string            `json:"public_notes"`
		Properties  map[string]string `json:"properties"`
	} `json:"person_updates"`
}

// ParseConsolidationPlan extracts and parses JSON from the sleep-time model response.
func ParseConsolidationPlan(raw string) (*ConsolidationPlan, error) {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "{"); idx >= 0 {
		s = s[idx:]
	}
	if idx := strings.LastIndex(s, "}"); idx >= 0 {
		s = s[:idx+1]
	}
	var plan ConsolidationPlan
	if err := json.Unmarshal([]byte(s), &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

// SleepTimeSystemPrompt guides the background consolidation model.
const SleepTimeSystemPrompt = `你是背景記憶整理代理（Sleep-time Agent）。你負責閱讀近期對話、現有 Core Memory Blocks 與既有歸檔記憶，進行去重、合併矛盾事實並保存真正有長期價值的資訊。
規則：
1. 只保留跨輪有用的穩定事實、偏好、專案狀態、規則、決定與人物公開特徵；一次性閒聊或暫時除錯輸出直接忽略。
2. Core Memory Blocks 保持精簡（不要超過字數上限），可透過 append/replace/rethink 更新；不要修改標記 read_only 的區塊。
3. 嚴禁儲存密碼、token、私鑰、一次性驗證碼。
4. 人物更新只能寫公開筆記（public_notes）與公開屬性（properties），不可修改身分角色或信任等級。
5. 只輸出合法 JSON，格式：
{"block_edits":[{"label":"working_notes","op":"append|replace|rethink","content":"...","old_content":"...","new_content":"..."}],"archival_inserts":[{"content":"...","scope":"global|chat","tags":["tag1"],"supersedes":""}],"person_updates":[{"tg_user_id":123,"public_notes":"...","properties":{"key":"val"}}]}
若沒有任何需要整理的新記憶，輸出 {"block_edits":[],"archival_inserts":[],"person_updates":[]}。`
