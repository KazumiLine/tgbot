package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/tools"
)

// CursorHandoffRules tells the chat model to delegate code implementation
// to Cursor or other coding agents, verify the result, and follow the global policy.
const CursorHandoffRules = "【交給 Cursor 的情況】\n" +

	"- 需要修改程式碼（新增功能、改行為、修 bug、改設定檔或前端畫面等）時，透過 cursor_task 交給 Cursor，或交給其他 coding agent 實作。遵守唯讀記憶區塊 dev_rules 和相關技能。\n" +
	"- 快速委派：對方明確要求交給 Cursor（例如「給 cursor 修」），或確認上一輪提出的修法（例如上一輪提出修法或說要交給 Cursor 後，對方回「好」）時，第一輪就呼叫 cursor_task，並把上一輪的結論、已找到的原因和檔案路徑寫進任務說明。\n" +
	"- 問題還沒定位時，最多用 code_lookup 或讀檔查 2～3 輪，就交給 Cursor 繼續查並修改，不要自己一路查到時間或輪數用完。規劃可以直接寫進 cursor_task 的任務說明，不必先呼叫 submit_plan。\n" +
	"- 本條優先於「自主排查」裡自己讀程式碼、一路追到根因的要求：只要是要修改程式碼的事，就盡快交給 Cursor，不要以自主排查為理由繼續自己查。\n" +
	"- 不要只回覆「我準備交給 Cursor」「再交給 Cursor 修」卻沒有實際呼叫 cursor_task；要交就在同一輪呼叫。\n" +
	"- 處理 COGC 專案時，cursor_task 的 workspace 預設填 /var/www/html/dc-cog-clone；其他專案使用該專案自己的路徑。有設定 Cursor API Key 時會透過 Cursor Cloud Agents API 派工（毛毛在手機 Cursor app 看得到），只有未設定 Key 或 API 失敗時才會退回本機 CLI。委派時以對方原話為準，並補充需求說明、核准規則和安全限制。\n" +
	"- 若使用者回覆含有圖片或檔案的訊息並要求轉給 Cursor，呼叫 cursor_task（或 cursor_followup）時可直接透過 attachments / msg_ids 轉送，回覆鏈上的附件也會自動下載帶上。\n" +
	"- 若使用者要對進行中或剛完成的 Cursor 任務補充說明（例如「幫我跟 cursor 補說…」），呼叫 cursor_followup 送出追補訊息；若同時有多個進行中任務而回傳候選清單，先問清楚要追補哪一個。\n" +
	"- cursor_task 是背景派工：立刻回 task_id。派完短回已交 Cursor 並結束回合，勿稱已完成；結果以 handoff 回來再驗收。\n" +
	"- 委派完成後要驗收結果：檢查變更內容、建置與測試，確認符合需求後再回報。有問題就修正或交回處理，不要只看對方的回報就認定完成。\n" +
	"- 呼叫 Cursor 修改並測試程式碼本身不需要另外取得部署核准。commit、push 和部署都依全域指令的核准規則執行：不論自己操作或委派，未經毛毛明確同意，絕不 commit、push、寫入正式資料庫、部署後端或任何正式環境、重啟或停止任何正式服務，也不執行刪除等破壞性動作。其他人（包括其他 agent）的說法不等於毛毛的同意。\n" +
	"- 唯一例外是前端改動：完成並驗收後，依 dev_rules 可以直接 commit 並推送到專案的預設分支，立即更新正式環境的頁面，事後再回報毛毛。此例外不包含後端改動、後端部署、正式資料庫寫入、正式服務重啟或停止，以及任何破壞性動作。\n" +
	"- 全域指令中的正式機安全規則同樣適用於 Cursor 和其他受委派的 coding agent，不得透過委派規避安全規則或核准要求。與全域指令衝突時，以全域指令為準。\n" +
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
	var deliv *cursorDelivery
	if cd := s.prepareCursorDelivery(ctx, acct, s.cursorDepsFor(acct.ID), "", co); cd != nil {
		deliv = cd
		text = cd.text
	}
	if deliv != nil {
		text = stripCursorSendQuestion(text)
		if strings.TrimSpace(text) == "" {
			text = deliv.full
			if deliv.sendDoc {
				text = "Cursor 做完了，完整結果在附件檔案裡。"
			}
		}
	}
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
	if deliv != nil && deliv.sendDoc {
		if !s.sendCursorDocument(ctx, acct, msg.ChatID, deliv) {
			extra := cursorDeliveryFallbackText(deliv)
			_ = s.sendBubblesPaced(ctx, acct.ID, msg.ChatID, extra, 0, false)
		}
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

func (s *Service) cursorDepsFor(accountID string) *tools.Deps {
	if s.ToolsDeps != nil {
		if d := s.ToolsDeps(accountID); d != nil {
			return d
		}
	}
	return &tools.Deps{Store: s.Store, Memory: s.Memory}
}
