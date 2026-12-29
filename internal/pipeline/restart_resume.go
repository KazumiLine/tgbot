package pipeline

import (
	"context"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/core"
)

// Jobs interrupted by a service restart.
//
// On 2026-12-29 a deploy restart killed a live job (the user's reply after
// taking over the SurferCloud browser); it was only marked failed and never
// retried. On startup, chat jobs interrupted by the restart that started
// recently are re-queued once, and the chat gets a short human notice.

const (
	restartInterruptReason = "interrupted by service restart"
	restartResumeWindow    = 15 * time.Minute
	restartResumeSuffix    = ":resumed"
	restartResumeNotice    = "剛剛我這邊重開了一下，我接著弄"
)

type interruptedJob struct {
	ID, AccountID, Trigger, Prompt, StartedAt string
	ChatID                                    int64
}

// ResumeInterruptedJobs finds chat jobs interrupted by the previous restart
// that started within restartResumeWindow and re-queues each once.
// Returns the number of jobs re-queued.
func (s *Service) ResumeInterruptedJobs(now time.Time) int {
	if s.Store == nil {
		return 0
	}
	cutoff := now.Add(-restartResumeWindow).UTC().Format(time.RFC3339)
	rows, err := s.Store.DB().Query(`SELECT id,account_id,chat_id,trigger_source,user_prompt,started_at FROM agent_jobs
		WHERE status='failed' AND error_text=? AND started_at>=?
		AND trigger_source IN ('telegram_dm','telegram_group','secret_callback')
		ORDER BY started_at ASC`, restartInterruptReason, cutoff)
	if err != nil {
		s.Store.Log("warn", "resume interrupted jobs: "+err.Error())
		return 0
	}
	var jobs []interruptedJob
	for rows.Next() {
		var j interruptedJob
		if rows.Scan(&j.ID, &j.AccountID, &j.ChatID, &j.Trigger, &j.Prompt, &j.StartedAt) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()

	// Only the latest interrupted job per chat is resumed.
	latest := map[string]interruptedJob{}
	var order []string
	for _, j := range jobs {
		k := chatKey(j.AccountID, j.ChatID)
		if _, ok := latest[k]; !ok {
			order = append(order, k)
		}
		latest[k] = j
	}

	n := 0
	for _, k := range order {
		j := latest[k]
		// Mark every interrupted job of this chat as handled so it is never resumed twice.
		for _, o := range jobs {
			if chatKey(o.AccountID, o.ChatID) == k {
				_, _ = s.Store.DB().Exec(`UPDATE agent_jobs SET error_text=? WHERE id=?`, restartInterruptReason+"; resume checked", o.ID)
			}
		}
		if j.ChatID == 0 {
			continue
		}
		msg, ok := s.interruptedJobMessage(j)
		if !ok {
			s.Store.LogChat("info", j.AccountID, j.ChatID, "interrupted job "+j.ID+" not resumed: original message not found or already answered")
			continue
		}
		acct, err := s.LoadAccount(j.AccountID)
		if err != nil || !acct.Enabled {
			continue
		}
		if msg.MsgID > 0 && s.Store.GetSetting(resumedMsgKey(j.AccountID, j.ChatID, msg.MsgID)) != "" {
			s.Store.LogChat("info", j.AccountID, j.ChatID, "interrupted job "+j.ID+" not resumed: already resumed once")
			continue
		}
		if msg.SenderID != 0 && acct.OperatorUserID != 0 && msg.SenderID == acct.OperatorUserID {
			msg.IsOperator = true
		}
		if s.BridgeFor != nil {
			if b, ok := s.BridgeFor(j.AccountID); ok && b != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if id, err := b.SendText(ctx, j.ChatID, restartResumeNotice, 0); err == nil && s.Memory != nil {
					_ = s.Memory.Record(j.AccountID, j.ChatID, msg.ChatType, 0, acct.Name, "assistant", restartResumeNotice, id)
				}
				cancel()
			}
		}
		_ = s.Store.SetSetting(resumedMsgKey(j.AccountID, j.ChatID, msg.MsgID), j.ID)
		pol := s.policy(j.AccountID, j.ChatID)
		s.Store.LogChat("info", j.AccountID, j.ChatID, "resuming interrupted job "+j.ID+" after service restart")
		s.dispatchTurnBatch([]core.IncomingMessage{msg}, pol)
		n++
	}
	return n
}

// interruptedJobMessage reconstructs the incoming message that started the
// interrupted job from stored chat history. ok=false when it cannot be found
// or the chat already got an assistant reply after it.
func (s *Service) interruptedJobMessage(j interruptedJob) (core.IncomingMessage, bool) {
	started, err := time.Parse(time.RFC3339, j.StartedAt)
	if err != nil {
		return core.IncomingMessage{}, false
	}
	lo := started.Add(-30 * time.Minute).UTC().Format(time.RFC3339)
	hi := started.Add(2 * time.Minute).UTC().Format(time.RFC3339)
	rows, err := s.Store.DB().Query(`SELECT id,chat_type,sender_id,sender_name,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at
		FROM messages WHERE account_id=? AND chat_id=? AND role='user' AND created_at>=? AND created_at<=?
		ORDER BY id DESC LIMIT 20`, j.AccountID, j.ChatID, lo, hi)
	if err != nil {
		return core.IncomingMessage{}, false
	}
	defer rows.Close()
	prompt := strings.TrimSpace(j.Prompt)
	var found core.IncomingMessage
	var foundID int64
	for rows.Next() {
		var id int64
		var m core.IncomingMessage
		var created string
		if rows.Scan(&id, &m.ChatType, &m.SenderID, &m.SenderName, &m.Text, &m.MsgID, &m.ReplyToID, &m.ReplyQuote, &m.MediaPath, &m.MediaMIME, &created) != nil {
			continue
		}
		text := strings.TrimSpace(m.Text)
		if prompt != "" && text != prompt && !strings.HasPrefix(prompt, text) && !strings.Contains(prompt, text) {
			continue
		}
		if text == "" && m.MediaPath == "" {
			continue
		}
		foundID = id
		found = m
		break
	}
	rows.Close()
	if foundID == 0 {
		return core.IncomingMessage{}, false
	}
	var answered int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id=? AND chat_id=? AND role='assistant' AND id>?`,
		j.AccountID, j.ChatID, foundID).Scan(&answered)
	if answered > 0 {
		return core.IncomingMessage{}, false
	}
	found.AccountID = j.AccountID
	found.ChatID = j.ChatID
	return found, true
}

// StartInterruptedJobResume waits until the account's Telegram bridge is
// connected (up to ~2 minutes), then resumes recently interrupted chat jobs.
func (s *Service) StartInterruptedJobResume() {
	go func() {
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if s.BridgeFor != nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		// Give accounts a moment to connect.
		time.Sleep(8 * time.Second)
		if n := s.ResumeInterruptedJobs(time.Now()); n > 0 && s.Store != nil {
			s.Store.Log("info", "resumed interrupted chat jobs after restart")
		}
	}()
}

func resumedMsgKey(accountID string, chatID int64, msgID int) string {
	return "restart_resumed_msg:" + chatKey(accountID, chatID) + ":" + strconv.Itoa(msgID)
}

// resumedTriggerSource returns trigger+":resumed" when this turn re-runs a
// message that was already resumed once after a restart, so a second
// interruption is never resumed again.
func (s *Service) resumedTriggerSource(accountID string, chatID int64, msgID int, trigger string) string {
	if s.Store == nil || msgID <= 0 || strings.HasSuffix(trigger, restartResumeSuffix) {
		return trigger
	}
	if s.Store.GetSetting(resumedMsgKey(accountID, chatID, msgID)) != "" {
		return trigger + restartResumeSuffix
	}
	return trigger
}
