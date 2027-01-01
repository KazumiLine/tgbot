package pipeline

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
)

// Operator commands (private chat):
//   approve <id> [once|chat|always]   tiered approval (default once)
//   deny <id> / reject <id>
//   answer <id> <text>                answer an ask_person question
//   排程 <自然語言>                    natural-language routine creation
//   記住 <內容>                        handled in handleOperatorMemory (any chat)
//
// Every execution is audit-first: AuditIntent before, AuditFinish after
// (sudo/payment included).

var (
	approveRe  = regexp.MustCompile(`(?i)^(approve|deny|reject)\s+([a-z0-9_]+)(?:\s+(once|chat|always))?\s*$`)
	answerRe   = regexp.MustCompile(`(?is)^answer\s+([a-z0-9_]+)\s+(.+)$`)
	scheduleRe = regexp.MustCompile(`(?s)^排程[\s:：]+(.+)$`)
	rememberRe = regexp.MustCompile(`(?s)^記住[\s:：]*(.+)$`)
)

// handleOperatorMemory handles operator memory directives before the
// agent turn. It returns consumed=true when the message is fully
// handled here (pure 「記住 X」: approved memory written + confirmation
// bubble, agent must not run). When the message also carries an
// immediate request besides the memory directive, the memory is still
// saved but consumed=false and rest holds the request part: the caller
// replaces msg.Text with rest and lets the agent answer it. No
// confirmation bubble is sent in that case, so the agent reply (which
// may have a strict format) is not polluted. The original message is
// already recorded in history by the caller, so the agent still sees
// the full text plus the newly injected memory.
//
// Non-「記住」 operator messages are checked for an explicit change of
// an already-approved memory (「專案代號改成 RED-9」): a matching old
// memory is superseded by a new approved one so the new value wins in
// later turns, and the message itself still flows to the agent
// (consumed=false, rest="") so any request in it is answered.
func (s *Service) handleOperatorMemory(msg core.IncomingMessage) (consumed bool, rest string) {
	text := strings.TrimSpace(msg.Text)
	ctx := context.Background()
	if !strings.HasPrefix(text, "記住") {
		// Operator commands have their own handlers; never reinterpret
		// them as memory changes.
		if approveRe.MatchString(text) || answerRe.MatchString(text) || scheduleRe.MatchString(text) {
			return false, ""
		}
		s.applyMemoryOverride(msg, text, nil, "")
		return false, ""
	}
	m := rememberRe.FindStringSubmatch(text)
	if m == nil || strings.TrimSpace(m[1]) == "" {
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "用法：記住 <要記住的內容>", 0)
		return true, ""
	}
	content, rest := splitRememberContent(strings.TrimSpace(m[1]))
	if content == "" {
		// Nothing to remember before the request part (e.g.
		// 「記住：本題…」): let the agent handle the whole message.
		return false, ""
	}
	auditID := s.Store.AuditIntent(msg.AccountID, "operator", "memory_remember", content)
	lt, err := s.storeOperatorMemory(msg, content, "operator_remember")
	if err != nil {
		s.Store.AuditFinish(auditID, "", err.Error())
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "記住 failed: "+err.Error())
		if rest != "" {
			// Still answer the request part; a failure bubble would
			// pollute a possibly strict-format reply. The failure is
			// in the audit log / chat log.
			return false, rest
		}
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "剛剛沒記成功，晚點再試一次。", 0)
		return true, ""
	}
	s.Store.AuditFinish(auditID, "approved memory "+lt.ID, "")
	// 「記住：專案代號改成 RED-9」 also retires the old value.
	s.applyMemoryOverride(msg, text, lt, content)
	if rest != "" {
		return false, rest
	}
	s.sendBubbles(ctx, msg.AccountID, msg.ChatID,
		fmt.Sprintf("已記住（id=%s scope=%s）：%s", lt.ID, lt.Scope, content), 0)
	return true, ""
}

// storeOperatorMemory writes an immediately-approved, pinned memory
// for an explicit operator directive, with version snapshot, embedding
// and Letta edit log. op distinguishes remember vs override in traces.
func (s *Service) storeOperatorMemory(msg core.IncomingMessage, content, op string) (*memory.LongTerm, error) {
	scope := "private"
	if msg.ChatType != "private" {
		scope = "group"
	}
	source := fmt.Sprintf("operator:%d", msg.SenderID)
	lt, err := s.Memory.AddApproved(msg.AccountID, scope, msg.ChatID, content, source)
	if err != nil {
		return nil, err
	}
	_ = s.Memory.SetPinned(lt.ID, true)
	lt.Pinned = true
	s.Memory.RecordMemoryVersion(lt, op, "operator")
	s.Memory.EmbedMemoryAsync(lt.ID)
	s.ensureLetta()
	if s.LettaBlocks != nil {
		s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: msg.AccountID,
			ChatID:    msg.ChatID,
			BlockID:   lt.ID,
			Label:     "archival",
			Op:        op,
			Summary:   content,
			EditedBy:  "operator",
		})
	}
	return lt, nil
}

func containsAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// splitSentences splits on sentence terminators (。！？!?；; newline,
// and a sentence-final '.' that is not a decimal point). Terminators
// stay attached to their sentence; surrounding space is trimmed.
func splitSentences(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	runes := []rune(s)
	for i, r := range runes {
		cur.WriteRune(r)
		switch r {
		case '。', '！', '？', '!', '?', '；', ';', '\n':
			flush()
		case '.':
			prevDigit := i > 0 && unicode.IsDigit(runes[i-1])
			nextDigit := i+1 < len(runes) && unicode.IsDigit(runes[i+1])
			if !(prevDigit && nextDigit) && (i+1 >= len(runes) || unicode.IsSpace(runes[i+1])) {
				flush()
			}
		}
	}
	flush()
	return out
}

func joinSentences(parts []string) string {
	var sb strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		if sb.Len() > 0 {
			prev := sb.String()
			if !strings.ContainsRune("。！？；、，", []rune(prev)[len([]rune(prev))-1]) {
				sb.WriteString(" ")
			}
		}
		sb.WriteString(p)
	}
	return strings.TrimSpace(sb.String())
}

var (
	// Markers that a sentence/clause must be acted on in this turn.
	strongImmediateMarkers = []string{"本題", "這題", "此題", "立刻", "馬上", "現在請", "請現在", "這次請", "本次請"}
	// Phrasing of a standing rule for future turns; stays memory
	// content even when it uses request verbs (「之後回答都要簡短」).
	standingRuleMarkers = []string{"之後", "以後", "往後", "今後", "日後", "每次", "一律", "永遠", "總是", "回答時", "回覆時"}
	requestVerbPrefixes = []string{
		"請", "幫我", "麻煩", "回答", "回覆", "告訴我", "給我", "輸出", "寫出",
		"列出", "算出", "計算", "翻譯", "查一下", "查詢", "總結", "整理",
		"解釋", "說明", "產生", "生成", "建立", "執行", "傳送", "發送",
		"直接回答", "直接回覆", "現在幫", "現在把", "現在回答", "現在給",
		"現在寫", "現在查", "順便", "另外請", "另外幫",
	}
)

// isImmediateRequestSentence reports whether a sentence after the
// first memory sentence is a request to act in this turn rather than
// more memory content.
func isImmediateRequestSentence(sent string) bool {
	t := strings.TrimSpace(sent)
	if strings.HasPrefix(t, "記住") || strings.HasPrefix(t, "請記住") {
		return false // more memory content, not a request
	}
	if containsAny(t, strongImmediateMarkers) {
		return true
	}
	if strings.HasSuffix(t, "？") || strings.HasSuffix(t, "?") {
		return true
	}
	if containsAny(t, standingRuleMarkers) {
		return false
	}
	if containsAny(t, []string{"只回答", "只回覆", "只輸出"}) {
		return true
	}
	// 「把金額 100 寫出來」: imperative 出來 phrasing, but not a
	// narrative mention (「他把答案寫出來了」).
	if containsAny(t, []string{"寫出來", "列出來", "算出來", "說出來", "唸出來", "讀出來"}) &&
		(hasAnyPrefix(t, []string{"把", "將", "請", "直接", "現在"}) || strings.Contains(t, "只")) {
		return true
	}
	if hasAnyPrefix(t, requestVerbPrefixes) {
		return true
	}
	return containsAny(t, []string{"幫我", "請你", "麻煩你", "告訴我"})
}

// splitClauseRequest splits one sentence at a clause boundary (，、)
// when a later clause is unambiguously an immediate request. Only
// strong signals split a clause; ordinary elaboration stays memory.
func splitClauseRequest(sent string) (head, tail string, ok bool) {
	clauses := splitClauses(sent)
	for i := 1; i < len(clauses); i++ {
		if !isStrongRequestClause(clauses[i]) {
			continue
		}
		head = strings.TrimRight(strings.Join(clauses[:i], ""), "，、；; ")
		tail = strings.TrimSpace(strings.Join(clauses[i:], ""))
		if head != "" && tail != "" {
			return head, tail, true
		}
	}
	return "", "", false
}

// splitClauses splits on ，、 keeping the delimiter on its clause.
func splitClauses(s string) []string {
	var out []string
	var cur strings.Builder
	for _, r := range s {
		cur.WriteRune(r)
		if r == '，' || r == '、' {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if t := cur.String(); t != "" {
		out = append(out, t)
	}
	return out
}

func isStrongRequestClause(clause string) bool {
	t := strings.TrimSpace(clause)
	if containsAny(t, []string{"本題", "這題", "此題"}) {
		return true
	}
	if containsAny(t, standingRuleMarkers) {
		return false
	}
	if containsAny(t, []string{"立刻", "馬上", "幫我", "請你", "麻煩你", "只回答", "只回覆", "只輸出"}) {
		return true
	}
	trimmed := strings.TrimRight(t, "。！？!? ")
	if strings.HasSuffix(trimmed, "嗎") || strings.HasSuffix(trimmed, "呢") {
		return true // question clause
	}
	for _, p := range []string{"然後", "接著", "另外", "同時", "順便"} {
		if strings.HasPrefix(t, p) {
			rest := strings.TrimSpace(strings.TrimPrefix(t, p))
			return hasAnyPrefix(rest, []string{
				"請", "幫", "回答", "回覆", "告訴", "給", "寫", "輸出",
				"查", "算", "翻譯", "整理", "總結", "列",
			})
		}
	}
	return false
}

// splitRememberContent splits the part after 「記住」 into the memory
// content and an optional immediate request that must still be
// answered by the agent in this turn. The first sentence is always
// memory content (a standing rule is often phrased as an imperative:
// 「記住：回答都要簡短」), except a strong immediate-request clause
// after a clause boundary inside it (「記住之後用 USD，本題把 100
// 寫出來」). Later sentences/clauses split per
// isImmediateRequestSentence / splitClauseRequest.
func splitRememberContent(content string) (mem, rest string) {
	sentences := splitSentences(content)
	for i, sent := range sentences {
		if i > 0 && isImmediateRequestSentence(sent) {
			return joinSentences(sentences[:i]), joinSentences(sentences[i:])
		}
		if head, tail, ok := splitClauseRequest(sent); ok {
			memParts := append(append([]string{}, sentences[:i]...), head)
			restParts := append([]string{tail}, sentences[i+1:]...)
			return joinSentences(memParts), joinSentences(restParts)
		}
	}
	return content, ""
}

// memoryChange is an explicit operator directive changing a stored
// fact: 「專案代號改成 RED-9」, 「日期格式改用 ISO 的 YYYY-MM-DD」.
type memoryChange struct {
	subject   string
	oldValue  string // stated old value, when present
	newValue  string
	statement string // the change sentence, stored as the new memory
}

var (
	memoryChangeRe   = regexp.MustCompile(`^(.+?)(改成|改為|換成|變更為|更新為|改用|換用|改回|換回|改[\s:：])(.+)$`)
	memoryChangeEnRe = regexp.MustCompile(`(?i)^(?:please\s+)?(?:change|switch|update)\s+(.+?)\s+to\s+(.+)$`)
)

// detectMemoryChange finds an explicit change directive in text.
// Conservative: questions and hypotheticals do not count, and the
// caller only acts when an approved memory actually matches the
// subject, so ordinary task phrasing (「把標題改成新標題」) is a no-op
// unless a stored memory is about that subject.
func detectMemoryChange(text string) (memoryChange, bool) {
	for _, sent := range splitSentences(text) {
		t := strings.TrimSpace(sent)
		t = strings.TrimPrefix(t, "記住")
		t = strings.TrimLeft(t, " ：:，,")
		if t == "" || strings.HasSuffix(t, "？") || strings.HasSuffix(t, "?") ||
			strings.HasSuffix(strings.TrimRight(t, "。"), "嗎") {
			continue
		}
		if containsAny(t, []string{"如果", "假如", "要是", "假設"}) {
			continue
		}
		var rawSubject, rawValue string
		if m := memoryChangeRe.FindStringSubmatch(t); m != nil {
			rawSubject, rawValue = m[1], m[3]
		} else if m := memoryChangeEnRe.FindStringSubmatch(t); m != nil {
			rawSubject, rawValue = m[1], m[2]
		} else {
			continue
		}
		subject, oldValue := cleanChangeSubject(rawSubject)
		newValue := cleanChangeValue(rawValue)
		if subject == "" || newValue == "" {
			continue
		}
		if n := len([]rune(subject)); n < 2 || n > 24 {
			continue
		}
		statement := cutAtMarkers(strings.TrimRight(t, "。"),
			[]string{"，本題", "，這題", "，此題", ",本題"})
		return memoryChange{
			subject: subject, oldValue: oldValue,
			newValue: newValue, statement: strings.TrimSpace(statement),
		}, true
	}
	return memoryChange{}, false
}

// cleanChangeSubject extracts the topic (and stated old value) from
// the part before the change verb: 「專案代號」, 「把專案代號」,
// 「專案代號是 BLUE-7，」+改成, 「日期格式從 YYYY/MM/DD」+改用.
func cleanChangeSubject(raw string) (subject, oldValue string) {
	s := strings.TrimSpace(raw)
	// Leading label clauses: 「需求變更：之後所有金額」改用… — the topic
	// is after the label colon.
	if i := strings.LastIndex(s, "："); i >= 0 {
		s = strings.TrimSpace(s[i+len("："):])
	} else if i := strings.LastIndex(s, ":"); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	if strings.ContainsAny(s, "，、") {
		clauses := strings.FieldsFunc(s, func(r rune) bool { return r == '，' || r == '、' })
		picked := ""
		for _, c := range clauses {
			if strings.Contains(c, "是") {
				picked = c
				break
			}
		}
		if picked == "" && len(clauses) > 0 {
			picked = clauses[len(clauses)-1]
		}
		s = strings.TrimSpace(picked)
	}
	// 「X從/由<舊值>」改成…
	for _, sep := range []string{"從", "由"} {
		if i := strings.Index(s, sep); i > 0 {
			oldValue = strings.TrimSpace(s[i+len(sep):])
			s = strings.TrimSpace(s[:i])
			break
		}
	}
	// 「X是/為<舊值>」改成… (為 only when it cannot be part of the
	// subject noun itself, e.g. 行為模式).
	if i := strings.Index(s, "是"); i > 0 {
		if oldValue == "" {
			oldValue = strings.TrimSpace(s[i+len("是"):])
		}
		s = strings.TrimSpace(s[:i])
	} else if i := strings.Index(s, "為"); i > 0 && len([]rune(s[:i])) >= 2 {
		if oldValue == "" {
			oldValue = strings.TrimSpace(s[i+len("為"):])
		}
		s = strings.TrimSpace(s[:i])
	}
	for {
		trimmed := s
		for _, p := range []string{"請幫我把", "幫我把", "請把", "把", "將", "請", "幫我", "記住", "需求變更", "之後所有", "之後", "以後所有", "以後", "所有", "現在", "這次", "麻煩"} {
			trimmed = strings.TrimPrefix(trimmed, p)
		}
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == s {
			break
		}
		s = trimmed
	}
	s = strings.TrimRight(s, " ：:，,、")
	oldValue = strings.Trim(oldValue, " ：:，,、。")
	return s, oldValue
}

// cleanChangeValue extracts the new value from the part after the
// change verb, dropping trailing clauses (「RED-9，之後都用新的」,
// 「ISO 的 YYYY-MM-DD，取代之前的格式」).
func cleanChangeValue(raw string) string {
	v := cutAtMarkers(strings.TrimSpace(raw), []string{
		"，取代", "，之後", "，以後", "，往後", "，只回答", "，只回覆",
		"，本題", "，這題", "，此題", "；", ";", "，", "、",
	})
	return strings.Trim(v, " 。！？!?「」『』\"'“”‘’")
}

func cutAtMarkers(s string, markers []string) string {
	cut := len(s)
	for _, m := range markers {
		if i := strings.Index(s, m); i >= 0 && i < cut {
			cut = i
		}
	}
	return s[:cut]
}

// memoryChangeScore rates how well an approved memory matches the
// changed subject: exact subject substring (plus stated old value)
// wins; a bigram-containment fallback covers rephrased subjects
// (「日期的格式」 vs 「日期格式」).
func memoryChangeScore(ch memoryChange, content string) float64 {
	if ch.subject != "" && strings.Contains(content, ch.subject) {
		score := 1.0
		if ch.oldValue != "" && strings.Contains(content, ch.oldValue) {
			score += 0.5
		}
		return score
	}
	grams := runeBigrams(ch.subject)
	if len(grams) == 0 {
		return 0
	}
	hit := 0
	for _, g := range grams {
		if strings.Contains(content, g) {
			hit++
		}
	}
	score := float64(hit) / float64(len(grams))
	if ch.oldValue != "" && strings.Contains(content, ch.oldValue) && score >= 0.4 {
		score = 0.9
	}
	return score
}

func runeBigrams(s string) []string {
	runes := []rune(s)
	if len(runes) < 2 {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	out := make([]string, 0, len(runes)-1)
	for i := 0; i+1 < len(runes); i++ {
		out = append(out, string(runes[i:i+2]))
	}
	return out
}

// applyMemoryOverride retires approved memories that an explicit
// operator change directive supersedes, so the new value is what gets
// injected in later turns. replacement is an already-stored memory
// carrying the new value (the 「記住」 flow) when the change statement
// is part of its content; otherwise a new approved memory is stored
// from the change statement itself. No matching old memory is a no-op
// (the message is just a normal request; auto-learning may still
// propose a memory). Only the best-matching topic is retired (all
// equally-best duplicates of it), never loosely related memories, so
// retention of unchanged memories is unaffected. Retirement uses
// SupersedeMemory: status=superseded, superseded_by=new id, version
// snapshots before/after, vector removed — auditable and restorable,
// and superseded memories stop being injected (ApprovedFor /
// ApprovedVisible / CoreFor all filter status='approved').
func (s *Service) applyMemoryOverride(msg core.IncomingMessage, text string, replacement *memory.LongTerm, replacementContent string) bool {
	if s.Memory == nil {
		return false
	}
	ch, ok := detectMemoryChange(text)
	if !ok {
		return false
	}
	type candidate struct {
		lt    memory.LongTerm
		score float64
	}
	var cands []candidate
	top := 0.0
	for _, lt := range s.Memory.ApprovedVisible(msg.AccountID, msg.ChatID, msg.ChatType) {
		if replacement != nil && lt.ID == replacement.ID {
			continue
		}
		if strings.Contains(lt.Content, ch.subject) && strings.Contains(lt.Content, ch.newValue) {
			continue // already carries the new value
		}
		score := memoryChangeScore(ch, lt.Content)
		if score < 0.6 {
			continue
		}
		cands = append(cands, candidate{lt, score})
		if score > top {
			top = score
		}
	}
	var targets []memory.LongTerm
	for _, c := range cands {
		if c.score >= top-0.01 {
			targets = append(targets, c.lt)
		}
	}
	if len(targets) == 0 {
		return false
	}
	auditID := s.Store.AuditIntent(msg.AccountID, "operator", "memory_override",
		fmt.Sprintf("%s -> %s", ch.subject, ch.newValue))
	if replacement == nil || !strings.Contains(replacementContent, ch.statement) {
		lt, err := s.storeOperatorMemory(msg, ch.statement, "operator_override")
		if err != nil {
			s.Store.AuditFinish(auditID, "", err.Error())
			s.Store.LogChat("error", msg.AccountID, msg.ChatID, "memory override store failed: "+err.Error())
			return false
		}
		replacement = lt
	}
	var retired []string
	var firstErr error
	for _, old := range targets {
		if _, err := s.Memory.SupersedeMemory(old.ID, replacement.ID, "operator"); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			s.Store.LogChat("error", msg.AccountID, msg.ChatID,
				"memory override supersede "+old.ID+" failed: "+err.Error())
			continue
		}
		retired = append(retired, old.ID)
	}
	if len(retired) == 0 {
		s.Store.AuditFinish(auditID, "", firstErr.Error())
		return false
	}
	s.Store.AuditFinish(auditID,
		fmt.Sprintf("superseded %s by %s", strings.Join(retired, ","), replacement.ID), "")
	return true
}

func (s *Service) handleOperatorCommand(msg core.IncomingMessage) bool {
	text := strings.TrimSpace(msg.Text)
	ctx := context.Background()

	if m := answerRe.FindStringSubmatch(text); m != nil {
		id, answer := m[1], strings.TrimSpace(m[2])
		auditID := s.Store.AuditIntent(msg.AccountID, "operator", "ask_person_answer", id)
		res, err := s.Store.DB().Exec(
			`UPDATE approvals SET answer=?, status='answered' WHERE id=? AND status='pending'`,
			answer, id)
		reply := "已回答 " + id
		errText := ""
		if err != nil {
			reply, errText = "剛剛沒送出成功，晚點再試一次。", err.Error()
			s.Store.LogChat("error", msg.AccountID, msg.ChatID, "answer "+id+" failed: "+err.Error())
		} else if n, _ := res.RowsAffected(); n == 0 {
			reply = "找不到待回答的問題 " + id + "（可能已逾時或已回答）"
			errText = "no pending approval"
		}
		s.Store.AuditFinish(auditID, reply, errText)
		if errText == "" {
			s.signalTaskAnswer(id, answer, false)
		}
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	if m := scheduleRe.FindStringSubmatch(text); m != nil {
		auditID := s.Store.AuditIntent(msg.AccountID, "operator", "schedule_create_nl", m[1])
		reply := s.createRoutineNL(ctx, msg, strings.TrimSpace(m[1]))
		errText := ""
		if strings.HasPrefix(reply, "排程失敗") {
			errText = reply
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	m := approveRe.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	verb, id := strings.ToLower(m[1]), m[2]
	scope := strings.ToLower(m[3])
	if scope == "" {
		scope = "once"
	}
	approve := verb == "approve"
	meta := s.getApprovalMeta(id)
	originChat := meta.ChatID
	if originChat == 0 {
		originChat = msg.ChatID
	}
	accountID := msg.AccountID
	if meta.AccountID != "" {
		accountID = meta.AccountID
	}
	// maybeGrant records a chat/always grant after a successful approve.
	maybeGrant := func(kind, pattern string) string {
		if !approve || scope == "once" {
			return ""
		}
		grantScope, chatID := "account", int64(0)
		if scope == "chat" {
			grantScope, chatID = "chat", originChat
		}
		if err := s.CreateGrant(accountID, grantScope, chatID, kind, pattern); err != nil {
			s.Store.LogChat("error", accountID, originChat, "grant create failed: "+err.Error())
			return "（這次授權沒存成功）"
		}
		if scope == "chat" {
			return fmt.Sprintf("（已授權本對話同類自動核准 pattern=%s）", pattern)
		}
		return fmt.Sprintf("（已授權此帳號永遠自動核准 pattern=%s；付款仍受錢包限額）", pattern)
	}

	// Waiting dispatch task (approval awakeable): approve/deny <task_id>
	// signals the parked task; it resumes from checkpoint.
	if s.dispatcherEnabled() {
		if reg := s.dispatchRegistry(); reg != nil {
			if task, terr := reg.GetTask(id); terr == nil && task.AccountID == accountID &&
				task.Status.Waiting() {
				auditID := s.Store.AuditIntent(accountID, "operator", "task_"+verb, id)
				answer := "核准"
				if !approve {
					answer = "拒絕"
				}
				mgr := s.dispatchManager()
				reply := "已" + answer + "任務 " + id + "，它會接著跑。"
				errText := ""
				if mgr == nil {
					reply, errText = "調度器未啟用", "no dispatch manager"
				} else if _, serr := mgr.SignalTask(id, dispatch.EventSteer,
					"", map[string]any{"text": "operator 審批結果：" + answer}); serr != nil {
					reply, errText = "任務喚醒失敗，詳細原因記在後台日誌。", serr.Error()
				}
				s.Store.AuditFinish(auditID, reply, errText)
				s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
				return true
			}
		}
	}

	// Payment intent?
	var payStatus, asset, toAddr string
	if err := s.Store.DB().QueryRow(
		`SELECT status,asset,to_address FROM payment_intents WHERE id=?`, id).
		Scan(&payStatus, &asset, &toAddr); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", "payment_"+verb, id)
		reply, errText := "", ""
		if approve && s.ApprovePayment != nil {
			var err error
			reply, err = s.ApprovePayment(ctx, accountID, id)
			if err != nil {
				reply, errText = "付款沒有處理成功，詳細原因記在後台日誌。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "payment "+verb+" "+id+" failed: "+err.Error())
			} else {
				reply += maybeGrant("payment", PaymentPattern(asset, toAddr))
			}
		} else if s.RejectPayment != nil {
			var err error
			reply, err = s.RejectPayment(ctx, accountID, id)
			if err != nil {
				reply, errText = "付款沒有處理成功，詳細原因記在後台日誌。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "payment "+verb+" "+id+" failed: "+err.Error())
			}
		} else {
			reply, errText = "付款通道未設定", "no payment handler"
		}
		s.Store.AuditFinish(auditID, reply, errText)
		if errText == "" {
			outcome := "已核准並執行"
			if !approve {
				outcome = "已被 operator 拒絕，不要再嘗試這筆付款"
			}
			s.signalPaymentTask(id, outcome)
		}
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Long-term memory?
	if lt, err := s.Memory.GetFull(id); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", "memory_"+verb, id)
		st := "approved"
		if !approve {
			st = "rejected"
		}
		errText := ""
		superseded := false
		if approve {
			superseded, err = s.Memory.ApproveMemory(id)
			if err != nil {
				errText = err.Error()
			}
		} else if err := s.Memory.SetStatus(id, st); err != nil {
			errText = err.Error()
		}
		if approve && errText == "" {
			s.Memory.EmbedMemoryAsync(id)
			if superseded {
				if full, ferr := s.Memory.GetFull(id); ferr == nil && full.ReplacesID != "" {
					s.Memory.DeleteVector(full.ReplacesID)
				}
			}
		}
		reply := "記憶已" + st
		if superseded {
			reply = "記憶已核准，舊記憶已標記為被取代"
		}
		// Supersede approvals do not create auto-approve grants.
		if errText == "" && lt.ReplacesID == "" {
			reply += maybeGrant("memory", MemoryPattern(lt.Scope))
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Pending skill proposal (enabled=0)?
	var skillName string
	var skillEnabled int
	if err := s.Store.DB().QueryRow(`SELECT name,enabled FROM skills WHERE id=?`, id).
		Scan(&skillName, &skillEnabled); err == nil && skillEnabled == 0 {
		auditID := s.Store.AuditIntent(accountID, "operator", "skill_"+verb, id)
		reply := "Skill " + skillName + " 維持停用"
		errText := ""
		if approve {
			if _, err := s.Store.DB().Exec(`UPDATE skills SET enabled=1 WHERE id=?`, id); err != nil {
				reply, errText = "Skill 這次沒啟用成功。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "skill approve "+id+" failed: "+err.Error())
			} else {
				reply = "Skill " + skillName + " 已啟用"
			}
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Generic approval (sudo / budget / ask_person / ...).
	var kind, payload string
	if err := s.Store.DB().QueryRow(
		`SELECT kind,payload FROM approvals WHERE id=? AND status='pending'`, id).
		Scan(&kind, &payload); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", kind+"_"+verb, payload)
		st := "approved"
		if !approve {
			st = "rejected"
		}
		_, _ = s.Store.DB().Exec(`UPDATE approvals SET status=? WHERE id=?`, st, id)
		reply, errText := "已"+st, ""
		switch {
		case approve && kind == "sudo":
			out, runErr := runApprovedSudo(ctx, payload)
			if runErr != nil {
				out += "\nerror: " + runErr.Error()
				errText = runErr.Error()
			}
			reply = out + maybeGrant("sudo", SudoPattern(payload))
		case approve && kind == "budget":
			// Budget approval releases the account for today only;
			// chat/always do not create a standing grant.
			if err := s.Store.SetSetting("budget_override:"+accountID, todayUTC()); err != nil {
				errText = err.Error()
			}
			reply = "已放行今日預算（明日重新計算）"
		case approve:
			reply += maybeGrant(kind, PatternFor(kind, payload))
		}
		if kind == "taint" {
			// One-time token for the immediate retry (any scope),
			// and wake a task parked on this approval.
			if approve {
				s.MintTaintOnce(accountID, originChat, meta.TaskID, PatternFor(kind, payload))
			}
			s.signalTaskAnswer(id, reply, !approve)
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "找不到待審項目 "+id, 0)
	return true
}
