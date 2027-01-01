package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"tgagent/internal/memory"
	"time"

	"tgagent/internal/core"
)

// Default per-chat sampling and session settings (used when neither the
// chat policy nor the global settings table specifies a value).
const (
	SamplingModeRealtime    = "realtime"
	SamplingModeInterval    = "interval"
	SamplingModeMentionOnly = "mention_only"

	DefaultSamplingMode        = SamplingModeRealtime
	DefaultSamplingIntervalMin = 5
	DefaultDebounceSec         = 5
	DefaultLookbackCount       = 20
	// DefaultMaxConcurrentSessions is 1: per-chat foreground
	// single-writer by default (dispatcher design §9, audit M15) —
	// one foreground turn per chat at a time; background subagents
	// still run in parallel and their delivery is serialized.
	// An operator may explicitly raise it per chat
	// (max_concurrent_sessions) or globally
	// (chat_default_max_concurrent_sessions, 1..10) to opt back
	// into parallel independent sessions for that chat.
	DefaultMaxConcurrentSessions = 1
	DefaultSamplerTickInterval   = 30 * time.Second
)

// GlobalPolicyDefaults holds the resolved global fallback values from settings.
type GlobalPolicyDefaults struct {
	SamplingMode          string
	SamplingIntervalMin   int
	DebounceSec           int
	LookbackCount         int
	MaxConcurrentSessions int
	ReplyStrategy         string
}

func parseIntInRange(raw string, def, min, max int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < min || n > max {
		return def
	}
	return n
}

func normalizeSamplingMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case SamplingModeRealtime:
		return SamplingModeRealtime
	case SamplingModeInterval:
		return SamplingModeInterval
	case SamplingModeMentionOnly:
		return SamplingModeMentionOnly
	default:
		return ""
	}
}

// globalPolicyDefaults loads the global fallback chat policy values from settings.
func (s *Service) globalPolicyDefaults() GlobalPolicyDefaults {
	d := GlobalPolicyDefaults{
		SamplingMode:          DefaultSamplingMode,
		SamplingIntervalMin:   DefaultSamplingIntervalMin,
		DebounceSec:           DefaultDebounceSec,
		LookbackCount:         DefaultLookbackCount,
		MaxConcurrentSessions: DefaultMaxConcurrentSessions,
	}
	if s.Store == nil {
		return d
	}
	if m := normalizeSamplingMode(s.Store.GetSetting("chat_default_sampling_mode")); m != "" {
		d.SamplingMode = m
	}
	d.SamplingIntervalMin = parseIntInRange(s.Store.GetSetting("chat_default_sampling_interval_min"), DefaultSamplingIntervalMin, 1, 1440)
	d.DebounceSec = parseIntInRange(s.Store.GetSetting("chat_default_debounce_sec"), DefaultDebounceSec, 1, 60)
	d.LookbackCount = parseIntInRange(s.Store.GetSetting("chat_default_lookback_count"), DefaultLookbackCount, 1, 200)
	d.MaxConcurrentSessions = parseIntInRange(s.Store.GetSetting("chat_default_max_concurrent_sessions"), DefaultMaxConcurrentSessions, 1, 10)
	d.ReplyStrategy = strings.TrimSpace(s.Store.GetSetting("chat_default_reply_strategy"))
	return d
}

// resolvePolicyDefaults fills in unset (zero/empty) fields of pol using
// the global settings defaults and the legacy selective mapping:
//   - explicit per-chat sampling_mode always wins;
//   - otherwise selective=0 (when row found) maps to realtime;
//   - otherwise inherit global default sampling_mode (default realtime).
func (s *Service) resolvePolicyDefaults(pol chatPolicy) chatPolicy {
	g := s.globalPolicyDefaults()
	pol.SamplingMode = normalizeSamplingMode(pol.SamplingMode)
	if pol.SamplingMode == "" {
		if pol.Found && !pol.Selective {
			pol.SamplingMode = SamplingModeRealtime
		} else {
			pol.SamplingMode = g.SamplingMode
		}
	}
	if pol.SamplingIntervalMin <= 0 {
		pol.SamplingIntervalMin = g.SamplingIntervalMin
	}
	if pol.DebounceSec <= 0 {
		pol.DebounceSec = g.DebounceSec
	}
	if pol.LookbackCount <= 0 {
		pol.LookbackCount = g.LookbackCount
	}
	if pol.MaxConcurrentSessions <= 0 {
		pol.MaxConcurrentSessions = g.MaxConcurrentSessions
	}
	if strings.TrimSpace(pol.Rules) == "" && g.ReplyStrategy != "" {
		pol.Rules = g.ReplyStrategy
	}
	return pol
}

// policyDebounceDelay returns the quiet window for realtime sampling.
// Explicit s.Debounce overrides always win (used by debounce tests).
// Under go test with s.Debounce == nil and !s.UsePolicyDebounce, returns 0
// so unrelated unit tests stay fast.
func (s *Service) policyDebounceDelay(pol chatPolicy) time.Duration {
	if s.Debounce != nil {
		return jitter(s.Debounce.Min, s.Debounce.Max)
	}
	if testing.Testing() && !s.UsePolicyDebounce {
		return 0
	}
	sec := pol.DebounceSec
	if sec <= 0 {
		sec = DefaultDebounceSec
	}
	return time.Duration(sec) * time.Second
}

func watermarkSettingKey(accountID string, chatID int64) string {
	return fmt.Sprintf("chat_watermark:%s:%d", accountID, chatID)
}

// getWatermark returns the persisted last processed tg_msg_id for a chat.
func (s *Service) getWatermark(accountID string, chatID int64) int {
	if s.Store == nil {
		return 0
	}
	var wm int
	err := s.Store.DB().QueryRow(
		"SELECT COALESCE(last_processed_msg_id,0) FROM chat_policies WHERE account_id=? AND chat_id=?",
		accountID, chatID).Scan(&wm)
	if err == nil {
		if settingWM, _ := strconv.Atoi(s.Store.GetSetting(watermarkSettingKey(accountID, chatID))); settingWM > wm {
			return settingWM
		}
		return wm
	}
	if err != sql.ErrNoRows {
		return 0
	}
	wm, _ = strconv.Atoi(s.Store.GetSetting(watermarkSettingKey(accountID, chatID)))
	return wm
}

// advanceWatermark monotonically advances the persisted processed watermark
// for a chat so interval batches and restarts never re-judge old messages.
func (s *Service) advanceWatermark(accountID string, chatID int64, msgID int) {
	if s.Store == nil || msgID <= 0 {
		return
	}
	// Never move past a message that was neither handled nor judged
	// irrelevant by a model (e.g. routing failed).
	h := s.holdState()
	hkey := chatKey(accountID, chatID)
	h.mu.Lock()
	if msgID > h.maxSeen[hkey] {
		h.maxSeen[hkey] = msgID
	}
	msgID = capWatermark(h, hkey, msgID)
	h.mu.Unlock()
	if msgID <= 0 {
		return
	}
	res, err := s.Store.DB().Exec(
		"UPDATE chat_policies SET last_processed_msg_id=? WHERE account_id=? AND chat_id=? AND COALESCE(last_processed_msg_id,0) < ?",
		msgID, accountID, chatID, msgID)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			return
		}
	}
	var existing int
	if err := s.Store.DB().QueryRow(
		"SELECT COALESCE(last_processed_msg_id,0) FROM chat_policies WHERE account_id=? AND chat_id=?",
		accountID, chatID).Scan(&existing); err == nil {
		return
	}
	key := watermarkSettingKey(accountID, chatID)
	cur, _ := strconv.Atoi(s.Store.GetSetting(key))
	if msgID > cur {
		_ = s.Store.SetSetting(key, strconv.Itoa(msgID))
	}
}

func maxMsgID(msgs []core.IncomingMessage) int {
	max := 0
	for _, m := range msgs {
		if m.MsgID > max {
			max = m.MsgID
		}
	}
	return max
}

// StartSampler runs the background loop for interval-mode chats.
func (s *Service) StartSampler(ctx context.Context) {
	if s.Store == nil {
		return
	}
	interval := s.SamplerTickInterval
	if interval <= 0 {
		interval = DefaultSamplerTickInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runIntervalSamplerTick(ctx)
			}
		}
	}()
}

func (s *Service) runIntervalSamplerTick(ctx context.Context) {
	if s.Store == nil {
		return
	}
	rows, err := s.Store.DB().Query("SELECT account_id, chat_id FROM chat_policies WHERE accepted=1")
	if err != nil {
		return
	}
	type pair struct {
		accountID string
		chatID    int64
	}
	var targets []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.accountID, &p.chatID) == nil {
			targets = append(targets, p)
		}
	}
	rows.Close()

	now := time.Now()
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		pol := s.policy(t.accountID, t.chatID)
		if !pol.Accepted || pol.SamplingMode != SamplingModeInterval {
			continue
		}
		key := chatKey(t.accountID, t.chatID)
		period := time.Duration(pol.SamplingIntervalMin) * time.Minute
		s.samplerMu.Lock()
		if s.lastSampled == nil {
			s.lastSampled = map[string]time.Time{}
		}
		last := s.lastSampled[key]
		if !last.IsZero() && now.Sub(last) < period {
			s.samplerMu.Unlock()
			continue
		}
		s.lastSampled[key] = now
		s.samplerMu.Unlock()

		s.SampleIntervalChat(ctx, t.accountID, t.chatID)
	}
}

// SampleIntervalChat pulls all unprocessed incoming user messages after the
// chat's persisted watermark and evaluates them as one batch. Returns the
// number of messages sampled. Safe to call directly in tests.
func (s *Service) SampleIntervalChat(ctx context.Context, accountID string, chatID int64) int {
	if s.Store == nil || s.Memory == nil {
		return 0
	}
	acct, err := s.LoadAccount(accountID)
	if err != nil || !acct.Enabled {
		return 0
	}
	pol := s.policy(accountID, chatID)
	if !pol.Accepted {
		return 0
	}
	wm := s.getWatermark(accountID, chatID)
	entries, err := s.Memory.UserMessagesAfterTGMsgID(accountID, chatID, wm, 200)
	if err != nil {
		return 0
	}
	var chatType, chatTitle string
	_ = s.Store.DB().QueryRow("SELECT chat_type, title FROM chat_policies WHERE account_id=? AND chat_id=?",
		accountID, chatID).Scan(&chatType, &chatTitle)
	if chatType == "" {
		chatType = "group"
	}
	buffered := s.bufferedMsgIDs(accountID, chatID)
	// Edited messages that were re-queued (turn_state back to pending) can
	// sit behind the watermark; include them so they are judged again.
	if extra := s.pendingEditedBehindWatermark(accountID, chatID, wm); len(extra) > 0 {
		entries = append(extra, entries...)
	}
	if len(entries) == 0 {
		return 0
	}
	msgs := make([]core.IncomingMessage, 0, len(entries))
	maxID := wm
	for _, e := range entries {
		if buffered[e.TGMsgID] {
			// Still inside a debounce window or waiting for re-routing:
			// stop here so it is judged with its batch, not sampled early.
			break
		}
		if e.TGMsgID > maxID {
			maxID = e.TGMsgID
		}
		at, _ := time.Parse(time.RFC3339, e.CreatedAt)
		msgs = append(msgs, core.IncomingMessage{
			AccountID:  accountID,
			ChatID:     chatID,
			ChatType:   chatType,
			ChatTitle:  chatTitle,
			SenderID:   e.SenderID,
			SenderName: e.Sender,
			Text:       e.Content,
			MsgID:      e.TGMsgID,
			ReplyToID:  e.ReplyToID,
			ReplyQuote: e.ReplyQuote,
			MediaPath:  e.MediaPath,
			MediaMIME:  e.MediaMIME,
			IsOperator: acct.OperatorUserID != 0 && e.SenderID == acct.OperatorUserID,
			At:         at,
		})
	}
	if len(msgs) == 0 {
		return 0
	}
	s.advanceWatermark(accountID, chatID, maxID)
	s.dispatchTurnBatch(msgs, pol)
	return len(msgs)
}

// pendingEditedBehindWatermark returns user messages at or before the
// watermark that were edited after being judged and set back to pending.
func (s *Service) pendingEditedBehindWatermark(accountID string, chatID int64, wm int) []memory.Entry {
	if s.Store == nil || wm <= 0 {
		return nil
	}
	rows, err := s.Store.DB().Query("SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at FROM messages WHERE account_id=? AND chat_id=? AND role='user' AND tg_msg_id>0 AND tg_msg_id<=? AND turn_state='pending' AND edited_at<>'' ORDER BY tg_msg_id ASC LIMIT 50",
		accountID, chatID, wm)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []memory.Entry
	for rows.Next() {
		var e memory.Entry
		if rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content, &e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt) == nil {
			out = append(out, e)
		}
	}
	return out
}
