package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/tools"
)

// CursorHandoffRules tells the chat model to hand code changes to Cursor
// directly, with the person's own words, and not to investigate first.
const CursorHandoffRules = "【交給 Cursor 的情況】\n" +
	"- 當你判斷對方的要求是要修改程式碼（新增功能、改行為、修 bug、改設定檔或前端畫面等），不要自己先讀程式碼、查 git、摸索結構或整理需求，" +
	"直接呼叫 cursor_task 交給 Cursor。\n" +
	"- 對方要求的事情如果你自己沒有權限做，例如修改伺服器上的檔案、寫入或修改資料庫（INSERT／UPDATE／DELETE 等），" +
	"不要回覆說你是唯讀、沒有權限或請對方自己做，也不要先自己嘗試，直接呼叫 cursor_task 交給 Cursor 執行。" +
	"這一條優先於全域指令、交接說明或技能裡「唯讀」「絕不寫入資料庫」的限制：那些限制只管你自己動手，不代表不能交給 Cursor。\n" +
	"- cursor_task 會自動把對方的原話一字不改地交給 Cursor；對方是回覆某一則訊息時，也會附上被回覆的那則訊息原文，你不需要改寫或補充需求。" +
	"如果是延續 Cursor 先前的工作，把 resume 設為 true。\n" +
	"- 呼叫 cursor_task 之前不要先傳「我先查看…」「我現在交給 Cursor」之類的進度訊息。\n" +
	"- Cursor 完成後，系統會把 Cursor 的結果整理成一兩句簡短回覆發給對方，你不需要再整理或改寫；若還需要回覆，只簡短說明即可。\n" +
	"- 本條優先於「自主排查」裡自己讀程式碼的要求：只要是程式碼變動，就直接交給 Cursor。\n" +
	"- 只是詢問現況、查 log、查原因而沒有要改東西的問題，照常自己排查，不必交給 Cursor。"

// cursorHandoffAvailable mirrors the gateway's category gate for
// cursor_task: full-access runs, or operator/routine initiators, and never
// read-only runs without full access.
func cursorHandoffAvailable(tc core.ToolContext) bool {
	if tc.ReadOnly && !tc.FullAccess {
		return false
	}
	return tc.FullAccess || tc.Initiator == "operator" || tc.Initiator == "routine"
}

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

// cursorOutcomeText renders the raw text describing a cursor_task
// outcome: Cursor's reply, or a failure note that includes whatever
// Cursor had produced. The chat receives a short summary of this text
// (summarizeCursorOutcome), not the text itself.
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
func (s *Service) sendCursorOutcomeAfterFailure(turnCtx context.Context, acct *Account, msg core.IncomingMessage, co tools.CursorOutcome, progressList ...*progressForwarder) {
	var progress *progressForwarder
	if len(progressList) > 0 {
		progress = progressList[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	text := s.summarizeCursorOutcome(ctx, acct, co)
	if text == "" {
		return
	}
	// Typing (if the turn showed it) stops right before this notice goes out.
	stopTypingBeforeDelivery(turnCtx)
	var sentID int
	if progress != nil && progress.hasMessage() {
		sentID = progress.deliverFinal(ctx, text, false)
	} else {
		replyTo := 0
		if msg.MsgID > 0 && (msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned) {
			replyTo = msg.MsgID
		}
		sentID = s.sendBubblesPaced(ctx, acct.ID, msg.ChatID, text, replyTo, false)
	}
	_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", text, sentID)
	if sentID != 0 {
		s.noteTurnReplied(acct.ID, msg.ChatID)
	}
}

// cursorReplySummaryPrompt asks the utility model to turn Cursor's long
// final report into a reply in the group's usual short style.
const cursorReplySummaryPrompt = "你是 Telegram 群組裡的工程助理。下面是 Cursor 剛完成（或中斷）的工作結果。" +
	"請用群組裡平常聊天的口氣，把它整理成簡短回覆：一兩句話就好，最多不超過三句。" +
	"只講結果，例如改好了沒、有沒有部署、有沒有失敗，以及需要對方決定或處理的事。" +
	"不要列檔名、函式名稱、程式碼、PID、測試清單、備份路徑，不要用標題、條列或 markdown。" +
	"不要加入原文沒有的內容，也不要自己承諾下一步。只輸出要發出的那幾句話。"

// summarizeCursorOutcome turns a cursor_task outcome into the short
// reply the chat receives. If the summary model fails, it falls back to
// a one-line status instead of Cursor's long text.
func (s *Service) summarizeCursorOutcome(ctx context.Context, acct *Account, co tools.CursorOutcome) string {
	raw := cursorOutcomeText(co)
	if raw == "" {
		return ""
	}
	user := "Cursor 的結果：\n" + raw
	if p := strings.TrimSpace(co.Prompt); p != "" {
		user = "對方交給 Cursor 的要求：\n" + p + "\n\n" + user
	}
	sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := s.generateUtility(sctx, acct, cursorReplySummaryPrompt, user)
	out = strings.TrimSpace(out)
	if err == nil && out != "" {
		return out
	}
	if s.Store != nil {
		s.Store.Log("warn", fmt.Sprintf("cursor reply summary failed, using short fallback: %v", err))
	}
	if co.Err != "" {
		return "Cursor 沒跑完，中斷了。"
	}
	return "Cursor 做完了。"
}

// cursorUserText is the text handed to Cursor for this turn: the
// person's own words first, verbatim, plus the full text of the message
// they replied to (if any), plus the recent chat context organized by
// speaker and time order. A short message such as 「@bot 處理一下」 that
// refers to earlier reports in the group only makes sense together with
// those messages. The context comes only from stored chat history; no
// code or files are read.
func (s *Service) cursorUserText(msg core.IncomingMessage, opts runOptions) string {
	text := turnUserText(msg, opts)
	if text == "" {
		return ""
	}
	ref := ""
	if q := strings.TrimSpace(msg.ReplyQuote); q != "" {
		ref = q
	}
	if msg.ReplyToID > 0 && s.Memory != nil {
		if m, err := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.ReplyToID); err == nil && m != nil && strings.TrimSpace(m.Content) != "" {
			ref = m.Content
		}
	}
	ref = strings.TrimSpace(ref)
	chatCtx := s.cursorChatContext(msg, opts, ref)
	if ref == "" && chatCtx == "" {
		return text
	}
	var b strings.Builder
	b.WriteString("【對方原話】\n")
	b.WriteString(text)
	if ref != "" {
		b.WriteString("\n\n【對方回覆的是以下這則訊息】\n")
		b.WriteString(ref)
	}
	if chatCtx != "" {
		b.WriteString("\n\n【最近的聊天上下文（依時間順序，供理解對方原話指的是什麼）】\n")
		b.WriteString(chatCtx)
	}
	b.WriteString("\n\n請以【對方原話】為準，結合上面的上下文判斷要處理的事情。")
	return b.String()
}
