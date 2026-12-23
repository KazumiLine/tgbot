package pipeline

import (
	"context"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/tools"
)

// CursorHandoffRules tells the chat model to hand code changes to Cursor
// directly, with the person's own words, and not to investigate first.
const CursorHandoffRules = "【程式碼變動交給 Cursor】\n" +
	"- 當你判斷對方的要求是要修改程式碼（新增功能、改行為、修 bug、改設定檔或前端畫面等），不要自己先讀程式碼、查 git、摸索結構或整理需求，" +
	"直接呼叫 cursor_task 交給 Cursor。cursor_task 會自動把對方的原話一字不改地交給 Cursor，你不需要改寫或補充需求。\n" +
	"- 呼叫 cursor_task 之前不要先傳「我先查看…」「我現在交給 Cursor」之類的進度訊息。\n" +
	"- Cursor 完成後，系統會直接把 Cursor 的回覆原文轉發給對方，你不需要再整理或改寫；若還需要回覆，只簡短說明即可。\n" +
	"- 本條優先於「自主排查」裡自己讀程式碼的要求：只要是程式碼變動，就直接交給 Cursor。\n" +
	"- 只是詢問現況、查 log、查原因而沒有要改程式碼的問題，照常自己排查，不必交給 Cursor。"

// cursorOutcomeTestHook lets tests record a cursor_task outcome for the
// current run id (tools normally do this).
var cursorOutcomeTestHook func(runID string)

// turnUserText returns the verbatim text of the person's turn. A
// debounced batch is joined in arrival order. Turns without a person
// message (override prompts such as routines) return "".
func turnUserText(msg core.IncomingMessage, opts runOptions) string {
	if opts.overridePrompt != "" || opts.historyOverride != nil {
		return ""
	}
	var parts []string
	for _, m := range opts.batch {
		if t := strings.TrimSpace(m.Text); t != "" {
			parts = append(parts, m.Text)
		}
	}
	if len(parts) == 0 {
		return msg.Text
	}
	return strings.Join(parts, "\n")
}

// cursorOutcomeText renders what the chat should receive for a
// cursor_task outcome: Cursor's reply verbatim, or a short failure note
// that includes whatever Cursor had produced.
func cursorOutcomeText(co tools.CursorOutcome) string {
	reply := strings.TrimSpace(co.Reply)
	if co.Err == "" {
		return reply
	}
	note := "Cursor 執行失敗：" + co.Err
	if reply != "" {
		note += "\n\nCursor 中斷前已產出的內容：\n" + reply
	}
	return note
}

// sendCursorOutcomeAfterFailure reports a cursor_task outcome when the
// agent run itself failed, because run errors are otherwise only logged.
func (s *Service) sendCursorOutcomeAfterFailure(acct *Account, msg core.IncomingMessage, co tools.CursorOutcome) {
	text := cursorOutcomeText(co)
	if text == "" {
		return
	}
	replyTo := 0
	if msg.MsgID > 0 && (msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned) {
		replyTo = msg.MsgID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sentID := s.sendBubblesPaced(ctx, acct.ID, msg.ChatID, text, replyTo, false)
	_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", text, sentID)
	if sentID != 0 {
		s.noteTurnReplied(acct.ID, msg.ChatID)
	}
}
