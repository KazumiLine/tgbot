package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"tgagent/internal/core"
	"time"
	"unicode/utf8"

	"tgagent/internal/dispatch"
	"tgagent/internal/store"
)

// Background Cursor full-result delivery (restores b9302de for the
// dispatcher path). A background cursor_task finishes outside the
// foreground turn, so the foreground never sees the CursorOutcome and
// prepareCursorDelivery never ran: the chat only got the foreground
// model's report built from the 2000-rune handoff summary.
//
// Now, whenever a finished cursor task's report is actually delivered
// to its chat (report-now injection, merge-window flush, merged
// digest, deferred flush on interaction/heartbeat, outbox/inbox
// redelivery), the full Cursor output goes to the originating chat:
//   - <= 3500 runes: the full text is sent;
//   - longer: the saved .md document is sent (short summary = the
//     report itself).
// Delivery is claimed durably per task (settings key), so restarts,
// recovery and repeated sweeps never send it twice. A failed send
// releases the claim so a later sweep retries. Reports that are
// merged or deferred do not deliver the result until they flush.

const cursorFullResultKeyPrefix = "cursor_full_result_sent:"

// persistCursorFullResult stores the complete background Cursor output
// in tool_results (keyed by task id) and returns its result ref.
func (s *Service) persistCursorFullResult(task *dispatch.Task, out string) string {
	if s.Store == nil || task == nil || strings.TrimSpace(out) == "" {
		return ""
	}
	var id int64
	err := s.Store.DB().QueryRow(`SELECT id FROM tool_results
		WHERE run_id=? AND tool='cursor_handoff' ORDER BY id DESC LIMIT 1`, task.ID).Scan(&id)
	if err == nil && id > 0 {
		_, _ = s.Store.DB().Exec(`UPDATE tool_results SET result=? WHERE id=?`, out, id)
		_ = s.Store.SetSetting(cursorFullResultReadyPrefix+task.ID, store.Now())
		return fmt.Sprintf("result_id=%d", id)
	}
	res, ierr := s.Store.DB().Exec(`INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at)
		VALUES(?,?,?,?,?,?)`, task.AccountID, task.ID, "cursor_handoff", "", out, store.Now())
	if ierr != nil {
		return ""
	}
	if id, _ = res.LastInsertId(); id > 0 {
		_ = s.Store.SetSetting(cursorFullResultReadyPrefix+task.ID, store.Now())
		return fmt.Sprintf("result_id=%d", id)
	}
	return ""
}

// loadCursorFullResult returns the complete Cursor output of a task.
func (s *Service) loadCursorFullResult(task *dispatch.Task) string {
	if s.Store == nil || task == nil {
		return ""
	}
	var full string
	err := s.Store.DB().QueryRow(`SELECT result FROM tool_results
		WHERE run_id=? AND tool='cursor_handoff' ORDER BY id DESC LIMIT 1`, task.ID).Scan(&full)
	if err != nil && err != sql.ErrNoRows {
		return ""
	}
	if strings.TrimSpace(full) == "" {
		// Not stored separately: the handoff summary is the whole
		// result when it was within the 2000-rune cap.
		if utf8.RuneCountInString(task.ResultSummary) < dispatch.HandoffSummaryMaxRunes {
			full = task.ResultSummary
		}
	}
	full = strings.TrimSpace(full)
	if full == "(empty result)" {
		return ""
	}
	return full
}

const cursorFullResultReadyPrefix = "cursor_full_result_ready:"

func (s *Service) cursorFullResultTracked(taskID string) bool {
	return s.Store != nil && s.Store.GetSetting(cursorFullResultReadyPrefix+taskID) != ""
}

func (s *Service) claimCursorFullResult(taskID string) bool {
	if s.Store == nil {
		return false
	}
	res, err := s.Store.DB().Exec(`INSERT OR IGNORE INTO settings(key,value) VALUES(?,?)`,
		cursorFullResultKeyPrefix+taskID, "sending:"+store.Now())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *Service) cursorFullResultDelivered(taskID string) bool {
	if s.Store == nil {
		return false
	}
	return strings.HasPrefix(s.Store.GetSetting(cursorFullResultKeyPrefix+taskID), "sent:")
}

// deliverBackgroundCursorResult sends the full result of one finished
// background cursor task to its originating chat, exactly once.
func (s *Service) deliverBackgroundCursorResult(task *dispatch.Task) {
	if task == nil || task.Kind != dispatch.KindCursor || s.Store == nil {
		return
	}
	if task.Status != dispatch.StatusDone && task.Status != dispatch.StatusFailed {
		return
	}
	if task.DeliveryMode == "silent" {
		return
	}
	// Only results stored by this version are delivered, so tasks
	// that finished before the upgrade are never re-sent.
	if !s.cursorFullResultTracked(task.ID) {
		return
	}
	if s.BridgeFor == nil {
		return
	}
	bridge, ok := s.BridgeFor(task.AccountID)
	if !ok || bridge == nil {
		return // bridge down: a later sweep retries
	}
	full := s.loadCursorFullResult(task)
	if task.Status == dispatch.StatusFailed {
		// Failure reports already carry the error; only deliver a
		// partial output Cursor produced before it stopped.
		var stored string
		_ = s.Store.DB().QueryRow(`SELECT result FROM tool_results
			WHERE run_id=? AND tool='cursor_handoff' ORDER BY id DESC LIMIT 1`, task.ID).Scan(&stored)
		full = strings.TrimSpace(stored)
	}
	if full == "" {
		return
	}
	if !s.claimCursorFullResult(task.ID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sent := false
	if utf8.RuneCountInString(full) <= cursorInlineResultLimit {
		text := full
		if task.Status == dispatch.StatusFailed {
			text = "Cursor 中斷前已產出的內容：\n" + full
		}
		sent = s.sendBubbles(ctx, task.AccountID, task.ChatID, text, task.Brief.OriginMsgID) != 0
	} else {
		path := s.cursorResultDocPath(task.ID)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			err = os.WriteFile(path, []byte(full+"\n"), 0o644)
		}
		if _, err := os.Stat(path); err != nil {
			// Cannot save the document: send the full text instead.
			sent = s.sendBubbles(ctx, task.AccountID, task.ChatID,
				"（附件儲存失敗，完整結果如下）\n\n"+full, task.Brief.OriginMsgID) != 0
		} else if err := bridge.SendDocument(ctx, task.ChatID, path, "Cursor 完整結果"); err == nil {
			sent = true
		} else {
			s.Store.LogChat("error", task.AccountID, task.ChatID, "send cursor result document: "+err.Error())
			sent = s.sendBubbles(ctx, task.AccountID, task.ChatID,
				cursorDeliveryFallbackText(&cursorDelivery{text: "Cursor 完整結果", full: full}),
				task.Brief.OriginMsgID) != 0
		}
	}
	key := cursorFullResultKeyPrefix + task.ID
	if !sent {
		_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=?`, key)
		s.Store.LogChat("warn", task.AccountID, task.ChatID,
			"background cursor full result not sent for task "+task.ID+"; will retry")
		return
	}
	_ = s.Store.SetSetting(key, "sent:"+store.Now())
	s.Store.AuditTask(task.AccountID, "dispatch", "cursor_full_result",
		fmt.Sprintf("task=%s chat=%d runes=%d", task.ID, task.ChatID, utf8.RuneCountInString(full)), "", "", task.ID)
}

func (s *Service) cursorResultDocPath(taskID string) string {
	deps := s.cursorDepsFor("")
	id := taskID
	if len(id) > 24 {
		id = id[:24]
	}
	return filepath.Join(cursorResultsDir(deps), "cursor-result-"+id+".md")
}

// deliverBackgroundCursorResults delivers the full results of every
// cursor task in a report batch that has just been delivered.
func (s *Service) deliverBackgroundCursorResults(tasks []*dispatch.Task) {
	for _, t := range tasks {
		if t == nil || t.Kind != dispatch.KindCursor {
			continue
		}
		cur := t
		if reg := s.dispatchRegistry(); reg != nil {
			if fresh, err := reg.GetTask(t.ID); err == nil {
				cur = fresh
			}
		}
		s.deliverBackgroundCursorResult(cur)
	}
}

// sweepBackgroundCursorResults retries full-result delivery for cursor
// tasks whose report was delivered but whose full result is not yet
// sent (send failure, bridge down, crash between the two).
func (s *Service) sweepBackgroundCursorResults() {
	reg := s.dispatchRegistry()
	if reg == nil || s.Store == nil {
		return
	}
	rows, err := s.Store.DB().Query(`SELECT id FROM agent_tasks
		WHERE kind='cursor' AND delivered_at<>'' AND status IN ('done','failed')
		AND delivered_at>=? ORDER BY delivered_at`,
		time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if v := s.Store.GetSetting(cursorFullResultKeyPrefix + id); v != "" {
			// A "sending" claim older than 5 minutes means the
			// process died mid-send; release it and retry.
			if strings.HasPrefix(v, "sending:") {
				at, perr := time.Parse(time.RFC3339, strings.TrimPrefix(v, "sending:"))
				if perr != nil || time.Since(at) <= 5*time.Minute {
					continue
				}
				_, _ = s.Store.DB().Exec(`DELETE FROM settings WHERE key=? AND value=?`, cursorFullResultKeyPrefix+id, v)
			} else {
				continue
			}
		}
		if t, err := reg.GetTask(id); err == nil {
			s.deliverBackgroundCursorResult(t)
		}
	}
}

// ensureCursorAttachmentForHandoff runs after the foreground replies to
// a background-task handoff notice. When the reply claims the Cursor
// result is attached or listed below, the full result must really have
// reached the chat; deliver it now if it has not (already-delivered
// results are skipped by the durable per-task claim).
func (s *Service) ensureCursorAttachmentForHandoff(msg core.IncomingMessage, reply string) {
	if !cursorClaimsAttachmentRe.MatchString(reply) {
		return
	}
	id := strings.TrimPrefix(msg.SenderName, "subagent:")
	if id == "" || id == msg.SenderName {
		return
	}
	reg := s.dispatchRegistry()
	if reg == nil {
		return
	}
	t, err := reg.GetTask(id)
	if err != nil || t.Kind != dispatch.KindCursor || t.DeliveredAt == "" {
		return
	}
	s.deliverBackgroundCursorResult(t)
}
