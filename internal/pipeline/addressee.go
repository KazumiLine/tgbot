package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// Per-message addressee labels for selective / sampled groups.
const (
	labelToBot        = "to_bot"
	labelOpenQuestion = "open_question"
	labelToPerson     = "to_person"
	labelDiscussion   = "discussion"
)

type addresseeLabel struct {
	ID             int    `json:"id"`
	Label          string `json:"label"`
	InScope        bool   `json:"-"`
	AlreadyHandled bool   `json:"-"`
	Reason         string `json:"reason"`
	raw            map[string]any
}

func (l addresseeLabel) qualifies() bool {
	switch l.Label {
	case labelToBot:
		return true
	case labelOpenQuestion:
		return l.InScope && !l.AlreadyHandled
	}
	return false
}

func lenientBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "yes" || s == "1" || s == "是"
	case float64:
		return x != 0
	}
	return false
}

func lenientID(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(x), "msg ")))
		return n
	}
	return 0
}

func normalizeLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("-", "_", " ", "_").Replace(s)
	switch s {
	case labelToBot, "bot", "to_assistant", "addressed_to_bot":
		return labelToBot
	case labelOpenQuestion, "open", "question", "open_request", "group_question":
		return labelOpenQuestion
	case labelToPerson, "person", "to_human", "specific_person":
		return labelToPerson
	case labelDiscussion, "statement", "info", "chat", "discussion_or_statement":
		return labelDiscussion
	}
	return labelDiscussion
}

// parseAddresseeLabels leniently extracts per-message labels from model
// output: an object with a "messages" array, or a bare array; booleans may
// be strings. Returns ok=false when nothing usable was found.
func parseAddresseeLabels(out string) (map[int]addresseeLabel, bool) {
	t := strings.TrimSpace(out)
	var raw any
	if i, j := strings.Index(t, "{"), strings.LastIndex(t, "}"); i >= 0 && j > i {
		if json.Unmarshal([]byte(t[i:j+1]), &raw) != nil {
			raw = nil
		}
	}
	if raw == nil {
		if i, j := strings.Index(t, "["), strings.LastIndex(t, "]"); i >= 0 && j > i {
			if json.Unmarshal([]byte(t[i:j+1]), &raw) != nil {
				return nil, false
			}
		}
	}
	var list []any
	switch v := raw.(type) {
	case []any:
		list = v
	case map[string]any:
		for _, k := range []string{"messages", "labels", "results", "items"} {
			if arr, ok := v[k].([]any); ok {
				list = arr
				break
			}
		}
	}
	if len(list) == 0 {
		return nil, false
	}
	res := map[int]addresseeLabel{}
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		var l addresseeLabel
		for _, k := range []string{"id", "msg_id", "msg", "message_id"} {
			if v, ok := m[k]; ok {
				l.ID = lenientID(v)
				break
			}
		}
		if l.ID == 0 {
			continue
		}
		for _, k := range []string{"label", "addressee", "type"} {
			if v, ok := m[k].(string); ok {
				l.Label = normalizeLabel(v)
				break
			}
		}
		if l.Label == "" {
			l.Label = labelDiscussion
		}
		l.InScope = lenientBool(m["in_scope"])
		l.AlreadyHandled = lenientBool(m["already_handled"])
		l.Reason, _ = m["reason"].(string)
		res[l.ID] = l
	}
	return res, len(res) > 0
}

var attachMarkerRe = regexp.MustCompile(`[圖片附件:[^]]*]|[附件:[^]]*]`)

func shortMsgText(s string) string {
	s = attachMarkerRe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// addresseeContext renders lookback messages before the batch.
func (s *Service) addresseeContext(acct *Account, pol chatPolicy, msgs []core.IncomingMessage) string {
	if s.Memory == nil || len(msgs) == 0 {
		return ""
	}
	minID := 0
	for _, m := range msgs {
		if m.MsgID > 0 && (minID == 0 || m.MsgID < minID) {
			minID = m.MsgID
		}
	}
	n := pol.LookbackCount
	if n <= 0 {
		n = DefaultLookbackCount
	}
	if n > 40 {
		n = 40
	}
	last := msgs[len(msgs)-1]
	// Messages strictly before the batch, so later messages never leak in.
	rows, err := s.Store.DB().Query("SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id>0 AND tg_msg_id<? ORDER BY tg_msg_id DESC LIMIT ?",
		acct.ID, last.ChatID, minID, n)
	if err != nil {
		return ""
	}
	var recent []memory.Entry
	for rows.Next() {
		var e memory.Entry
		if rows.Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID, &e.Content, &e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath, &e.MediaMIME, &e.CreatedAt) == nil {
			recent = append(recent, e)
		}
	}
	rows.Close()
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	var before []memory.Entry
	for _, e := range recent {
		if e.TGMsgID > 0 && minID > 0 && e.TGMsgID >= minID {
			continue
		}
		before = append(before, e)
	}
	var lines []string
	for _, e := range before {
		lines = append(lines, s.renderContextEntry(acct, e))
	}
	return strings.Join(lines, "\n")
}

func (s *Service) roleOf(acct *Account, senderID int64, role string) string {
	if role == "assistant" {
		return "助理(bot)"
	}
	if acct.OperatorUserID != 0 && senderID == acct.OperatorUserID {
		return "操作者/系統管理員"
	}
	return "成員"
}

func (s *Service) renderContextEntry(acct *Account, e memory.Entry) string {
	who := s.speakerName(acct.ID, e.SenderID, e.Sender)
	line := fmt.Sprintf("[msg %d] %s(%s): %s", e.TGMsgID, who, s.roleOf(acct, e.SenderID, e.Role), shortMsgText(e.Content))
	if e.ReplyToID > 0 {
		line += " " + s.replyDesc(acct, e.TGMsgID, e.ReplyToID, "")
	}
	return line
}

func (s *Service) replyDesc(acct *Account, selfID, replyTo int, quote string) string {
	if replyTo <= 0 {
		return ""
	}
	if s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(acct.ID, 0, replyTo); err == nil && ref != nil {
			_ = selfID
		}
	}
	return fmt.Sprintf("[回覆 msg %d]", replyTo)
}

func (s *Service) renderBatchLine(acct *Account, m core.IncomingMessage) string {
	who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
	role := "成員"
	if m.IsOperator || (acct.OperatorUserID != 0 && m.SenderID == acct.OperatorUserID) {
		role = "操作者/系統管理員"
	}
	text := shortMsgText(m.Text)
	if text == "" && m.MediaPath != "" {
		text = "[圖片/附件，無文字]"
	}
	line := fmt.Sprintf("[msg %d] %s(%s): %s", m.MsgID, who, role, text)
	if m.Mentioned {
		line += " [@了助理]"
	}
	if m.ReplyToID > 0 {
		desc := fmt.Sprintf("[回覆 msg %d", m.ReplyToID)
		if s.Memory != nil {
			if ref, err := s.Memory.FindByTGMsgID(m.AccountID, m.ChatID, m.ReplyToID); err == nil && ref != nil {
				desc += fmt.Sprintf("，%s(%s)：「%s」", s.speakerName(acct.ID, ref.SenderID, ref.Sender), s.roleOf(acct, ref.SenderID, ref.Role), shortMsgText(ref.Content))
			}
		}
		line += " " + desc + "]"
	}
	return line
}

const addresseeSystemPrompt = `你是群組聊天的「訊息對象判斷器」。群組裡有一個 AI 助理（bot）、一位操作者（系統管理員，負責維護系統），以及其他成員。
請針對【本批候選訊息】中的每一則，結合前文、回覆關係、@提及、前後對話流向與發言者角色，判斷它是對誰說的，並輸出 JSON。

每則訊息給一個 label：
- to_bot：明確對助理說（@助理、回覆助理的訊息、或從對話流可確定是在跟助理說話）。
- open_question：對整個群組提出的問題、異常回報或需求，沒有指向特定的人。例如成員回報系統問題、詢問功能、提出修改需求，而且沒有指定誰來處理。操作者對群組提出、沒有人回答的系統問題也可以是 open_question。
- to_person：針對特定真人，例如回覆某人的訊息、@某個真人、或從對話流看得出是在回答或詢問特定的人。成員 @操作者（系統管理員）本人是 to_person。
- discussion：人們彼此討論、說明、附和、確認、進度回報、接手聲明（例如「我改了」「好我確認一下」）、純圖片或資訊陳述。

label 只描述這則訊息是對誰說的，要如實判斷，不要因為話題跟系統無關就改判成 to_person 或 discussion。話題是否屬於助理服務範圍，只由 in_scope 決定。

另外每則給兩個布林值：
- in_scope：是否屬於本群設定的助理服務範圍：
%s
  in_scope 只看話題：系統維護、系統異常、功能詢問、功能修改、系統相關的問答才是 true。語音錄音、口音、捲舌這類與系統無關的問題，或日常閒聊式的提問，即使是對群組的 open_question，也要 in_scope=false。例如成員問「請問這個可以嗎？需要捲舌嗎？」是 open_question，但 in_scope=false。
- already_handled：操作者或其他人是否已經在回答、處理或接手這件事（看前文與本批其他訊息，例如操作者已回覆該成員、說「我看一下」「我改了」「好了」，或成員之間已在處理）。

判斷原則：
- 操作者與成員之間的一來一往（操作者回覆成員、成員回覆操作者、操作者向成員確認細節）是 to_person 或 discussion，不是 open_question。
- 操作者自己說明、確認、表示會處理或已處理，是 discussion。
- 只 @某人而沒有內容、催進度、閒聊，不是 open_question。
- 成員提出系統需求或異常回報，沒有 @真人或回覆真人的訊息時，即使前文是和操作者的對話，也算 open_question，除非看得出是在回答某人。
- 成員回報系統異常或提出功能需求，即使沒有 @任何人，只要沒有指向特定人，通常是 open_question。
- 若不確定是不是對特定人說，且內容是系統問題，可以判 open_question；但若看得出是在回應某人，判 to_person。

- 只有附件、沒有文字說明的訊息（例如只上傳一個文件或圖片），是 discussion，不是 open_question。
- 同一則訊息把問題和解答一起列出（例如整理文件後貼出的問答摘要，每個問題後面已附上說明），是說明或討論，屬於 discussion，不是在向群組提問。

只輸出一個 JSON 物件，格式：
{"messages":[{"id":訊息編號,"label":"to_bot|open_question|to_person|discussion","in_scope":true,"already_handled":false,"reason":"簡短理由"}]}
每一則【本批候選訊息】都要有一筆，id 用訊息編號。`

type addresseeResult struct {
	Labels map[int]addresseeLabel
	Target *core.IncomingMessage
	Reply  bool
	Failed bool
	Detail string
}

// judgeAddressees runs one structured model call for a selective-group
// batch and decides whether any message qualifies for a reply.
func (s *Service) judgeAddressees(ctx context.Context, acct *Account, pol chatPolicy, msgs []core.IncomingMessage) addresseeResult {
	res := addresseeResult{Labels: map[int]addresseeLabel{}}
	if len(msgs) == 0 {
		res.Failed = true
		return res
	}
	last := msgs[len(msgs)-1]
	ids := msgIDsOf(msgs)
	scope := strings.TrimSpace(pol.SelectiveConditions)
	if scope == "" {
		scope = strings.TrimSpace(pol.Rules)
	}
	if scope == "" {
		scope = "系統維護、系統異常、功能更新、詢問是否有某功能或功能需要修改、系統相關問答"
	}
	var b strings.Builder
	if c := s.addresseeContext(acct, pol, msgs); c != "" {
		b.WriteString("【前文（僅供脈絡）】\n" + c + "\n\n")
	}
	b.WriteString("【本批候選訊息】\n")
	for _, m := range msgs {
		b.WriteString(s.renderBatchLine(acct, m) + "\n")
	}
	opName, opUser := s.operatorIdentity(acct)
	fmt.Fprintf(&b, "\n操作者：%s @%s（user id %d）。助理名稱：%s。\n", opName, opUser, acct.OperatorUserID, acct.Name)
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := s.generateUtility(cctx, acct, fmt.Sprintf(addresseeSystemPrompt, scope), b.String())
	if err != nil {
		res.Failed = true
		res.Detail = "addressee judge error: " + err.Error()
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", res.Detail+" (stay silent)")
		return res
	}
	labels, ok := parseAddresseeLabels(out)
	if !ok {
		res.Failed = true
		res.Detail = "addressee judge unparseable: " + truncateLog(out, 200)
		s.logSelective(acct.ID, last.ChatID, ids, "ignore", res.Detail+" (stay silent)")
		return res
	}
	res.Labels = labels
	var parts []string
	for i := range msgs {
		m := msgs[i]
		l, found := labels[m.MsgID]
		if !found {
			parts = append(parts, fmt.Sprintf("%d=missing", m.MsgID))
			continue
		}
		// Hard guardrail: @bot or reply to a bot message is always to_bot.
		if s.addressesBot(m) {
			l.Label = labelToBot
		}
		labels[m.MsgID] = l
		parts = append(parts, fmt.Sprintf("%d=%s,in_scope=%v,handled=%v(%s)", m.MsgID, l.Label, l.InScope, l.AlreadyHandled, truncateLog(l.Reason, 60)))
		if l.Label == labelToBot && !s.addressesBot(m) {
			// The model may only call a message to_bot when it really
			// @s the bot or replies to it; otherwise treat it as an open
			// question and apply the open-question rules.
			l.Label = labelOpenQuestion
			labels[m.MsgID] = l
		}
		if l.Label != labelToBot && !s.addressesBot(m) {
			if why := s.addressedToHuman(acct, m); why != "" {
				l.Label = labelToPerson
				l.Reason = why
				labels[m.MsgID] = l
			}
		}
		if l.Label == labelOpenQuestion && !s.addressesBot(m) && attachmentOnlyMessage(m) {
			l.Label = labelDiscussion
			l.Reason = "只有附件、沒有文字說明"
			labels[m.MsgID] = l
		}
		if l.Label == labelOpenQuestion && !s.addressesBot(m) && s.followsOwnMentionOfHuman(acct, m) {
			l.Label = labelToPerson
			l.Reason = "同一人稍早 @ 了真人，接著用「你」交代事情，屬於對該真人說話"
			labels[m.MsgID] = l
		}
		if l.Label == labelOpenQuestion && s.continuesAddressedTurn(acct, m, msgs, labels) {
			l.Label = labelToPerson
			l.Reason = "延續前面對特定真人的對話"
			labels[m.MsgID] = l
		}
		if l.Label == labelOpenQuestion && !l.AlreadyHandled && s.answeredLaterInBatch(m, msgs) {
			l.AlreadyHandled = true
			l.Reason = strings.TrimSpace(l.Reason + "；同批後續已有人回應")
			labels[m.MsgID] = l
		}
		if l.Label == labelOpenQuestion && !l.AlreadyHandled && s.operatorRespondedAfter(acct, m, msgs, labels) {
			l.AlreadyHandled = true
			l.Reason = strings.TrimSpace(l.Reason + "；操作者之後已回應或接手")
			labels[m.MsgID] = l
		}
		if l.qualifies() {
			res.Reply = true
			mm := m
			res.Target = &mm
		}
	}
	res.Detail = "addressee " + strings.Join(parts, "; ")
	decision := "ignore"
	if res.Reply {
		decision = "reply"
	}
	s.logSelective(acct.ID, last.ChatID, ids, decision, res.Detail)
	return res
}

// operatorRespondedAfter reports whether the operator answered or took
// over m: a later message in the batch, or a later stored message within
// the lookback horizon, sent by the operator without addressing the bot,
// that replies to m or to another message of m's sender, or that follows
// m in the same batch.
func (s *Service) operatorRespondedAfter(acct *Account, m core.IncomingMessage, msgs []core.IncomingMessage, labels map[int]addresseeLabel) bool {
	if acct.OperatorUserID == 0 || m.SenderID == acct.OperatorUserID {
		return false
	}
	isOp := func(sender int64, op bool) bool { return op || sender == acct.OperatorUserID }
	maxBatch := m.MsgID
	for _, b := range msgs {
		if b.MsgID > maxBatch {
			maxBatch = b.MsgID
		}
	}
	for _, o := range msgs {
		if o.MsgID <= m.MsgID || !isOp(o.SenderID, o.IsOperator) || s.addressesBot(o) {
			continue
		}
		if l, ok := labels[o.MsgID]; ok && l.Label == labelOpenQuestion {
			continue
		}
		return true
	}
	return false
}

// addressedToHuman applies deterministic addressee facts: an @mention of
// a human participant, or a reply to a human's message, means the message
// is aimed at that person.
func (s *Service) addressedToHuman(acct *Account, m core.IncomingMessage) string {
	if m.ReplyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(m.AccountID, m.ChatID, m.ReplyToID); err == nil && ref != nil && ref.Role != "assistant" {
			return fmt.Sprintf("回覆 %s 的訊息 msg %d，屬於對特定人的對話", s.speakerName(acct.ID, ref.SenderID, ref.Sender), m.ReplyToID)
		}
	}
	if s.Store != nil && strings.Contains(m.Text, "@") {
		rows, err := s.Store.DB().Query("SELECT username FROM people WHERE account_id=? AND username<>''", acct.ID)
		if err == nil {
			defer rows.Close()
			lower := strings.ToLower(m.Text)
			for rows.Next() {
				var u string
				if rows.Scan(&u) == nil {
					u = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u), "@"))
					if u != "" && strings.Contains(lower, "@"+u) {
						return "@" + u + " 是群組裡的真人，屬於對特定人說話"
					}
				}
			}
		}
	}
	return ""
}

// continuesAddressedTurn: an operator message that follows, in the same
// batch, an operator message aimed at a specific human continues that
// conversation with that person.
func (s *Service) continuesAddressedTurn(acct *Account, m core.IncomingMessage, msgs []core.IncomingMessage, labels map[int]addresseeLabel) bool {
	if acct.OperatorUserID == 0 || m.SenderID != acct.OperatorUserID {
		return false
	}
	for _, o := range msgs {
		if o.MsgID >= m.MsgID || o.SenderID != acct.OperatorUserID {
			continue
		}
		if l, ok := labels[o.MsgID]; ok && l.Label == labelToPerson {
			return true
		}
	}
	return false
}

var ackWords = []string{"好", "好的", "好喔", "收到", "我確認", "確認中", "ok", "OK", "了解", "我看一下", "我確認一下"}

// answeredLaterInBatch: a later message in the batch replies to m, or
// another participant acknowledges shortly after m.
func (s *Service) answeredLaterInBatch(m core.IncomingMessage, msgs []core.IncomingMessage) bool {
	for _, o := range msgs {
		if o.MsgID <= m.MsgID || o.SenderID == m.SenderID {
			continue
		}
		if o.ReplyToID == m.MsgID {
			return true
		}
		t := strings.TrimSpace(strings.Trim(strings.TrimSpace(o.Text), "。.!！~"))
		for _, w := range ackWords {
			if t == w {
				return true
			}
		}
	}
	return false
}

var mediaPlaceholderRe = regexp.MustCompile(`\[(圖片|檔案|影片|語音|附件|貼圖)[^\]]*\]`)

// attachmentOnlyMessage: the message carries media but no text of its own.
func attachmentOnlyMessage(m core.IncomingMessage) bool {
	t := mediaPlaceholderRe.ReplaceAllString(m.Text, "")
	t = attachMarkerRe.ReplaceAllString(t, "")
	if strings.TrimSpace(t) != "" {
		return false
	}
	return m.MediaPath != "" || strings.Contains(m.Text, "附件") || strings.TrimSpace(m.Text) != strings.TrimSpace(t)
}

// followsOwnMentionOfHuman: m says 你 and the same sender @mentioned a
// human (not the bot) within the previous 3 messages.
func (s *Service) followsOwnMentionOfHuman(acct *Account, m core.IncomingMessage) bool {
	if s.Store == nil || m.MsgID <= 0 || !strings.Contains(m.Text, "你") || strings.Contains(m.Text, "@") {
		return false
	}
	rows, err := s.Store.DB().Query("SELECT content FROM messages WHERE account_id=? AND chat_id=? AND role='user' AND sender_id=? AND tg_msg_id<? AND tg_msg_id>=? ORDER BY tg_msg_id DESC",
		acct.ID, m.ChatID, m.SenderID, m.MsgID, m.MsgID-3)
	if err != nil {
		return false
	}
	var texts []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			texts = append(texts, strings.ToLower(c))
		}
	}
	rows.Close()
	if len(texts) == 0 {
		return false
	}
	prow, err := s.Store.DB().Query("SELECT username FROM people WHERE account_id=? AND username<>''", acct.ID)
	if err != nil {
		return false
	}
	defer prow.Close()
	for prow.Next() {
		var u string
		if prow.Scan(&u) != nil {
			continue
		}
		u = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u), "@"))
		for _, t := range texts {
			if u != "" && strings.Contains(t, "@"+u) {
				return true
			}
		}
	}
	return false
}
