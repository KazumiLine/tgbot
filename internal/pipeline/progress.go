package pipeline

import (
	"context"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"tgagent/internal/core"
)

// Progress reporting for sessions:
//   - Simple ReAct sessions put a 👀 reaction on the triggering message
//     instead of sending a start message, and send only the final answer.
//   - Plan-Execute / long sessions send one start message, edit that same
//     message in-place as each stage completes (rate-limited to at most
//     one edit per ~2.5s with trailing coalescing), and on completion send
//     the final result as a NEW message so Telegram triggers a notification.
const (
	progressDoneText    = "弄好了，結果在下面"
	progressFailedText  = "這個我卡住了，剛剛沒弄成功"
	progressTimeoutText = "這個我弄太久了，先停下來"

	progressMaxUpdates = 12
	progressMinGap     = 2500 * time.Millisecond
	progressMaxRunes   = 400
)

var progressDropRe = regexp.MustCompile(`(?i)(<\s*/?\s*system-reminder|\[NO_REPLY\]|HEARTBEAT_OK|` +
	`[a-z_]+\s*\(|\{\s*"|學習提案)`)

type progressForwarder struct {
	s           *Service
	acct        *Account
	msg         core.IncomingMessage
	replyTo     int
	sessionMode string // "react" | "plan_execute" | ""

	mu            sync.Mutex
	msgID         int
	lastText      string
	sent          []string
	updates       int
	lastAt        time.Time
	now           func() time.Time
	closed        bool
	pendingText   string
	pendingTimer  *time.Timer
	planSteps     []string
	completedStep int
	reacted       bool
	notDone       bool
}

// markNotDone records that the turn stopped at a limit or left a promised
// Cursor handoff undone, so the progress message is not edited to
// 「弄好了，結果在下面」.
func (p *progressForwarder) currentMsgID() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.msgID
}

func (p *progressForwarder) markNotDone() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.notDone = true
	p.mu.Unlock()
}

func normalizeProgress(t string) string {
	return strings.Join(strings.Fields(t), " ")
}

func (p *progressForwarder) nowFn() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// startReaction puts a 👀 reaction on the triggering message for simple ReAct
// sessions instead of posting a noisy "starting" message.
func (p *progressForwarder) startReaction(ctx context.Context) {
	if p == nil || p.s == nil || p.s.BridgeFor == nil || p.msg.MsgID <= 0 {
		return
	}
	p.mu.Lock()
	if p.reacted || p.closed {
		p.mu.Unlock()
		return
	}
	p.reacted = true
	p.mu.Unlock()
	if b, ok := p.s.BridgeFor(p.acct.ID); ok && b != nil {
		if err := b.React(ctx, p.msg.ChatID, p.msg.MsgID, "👀"); err != nil {
			p.s.Store.LogChat("warn", p.acct.ID, p.msg.ChatID, "react start 👀 failed: "+err.Error())
		}
	}
}

// casualAckFallbacks are short, casual first-person openers used when the
// decision model did not provide a usable ack_text.
var casualAckFallbacks = []string{
	"好，我看一下",
	"等我一下，我來弄",
	"好，我來處理",
	"收到，我先弄一下",
	"OK，我來看看",
}

func fallbackAckText() string {
	return casualAckFallbacks[rand.Intn(len(casualAckFallbacks))]
}

// isDecorativeSymbol reports emoji, pictographs, dingbats and similar
// symbols that a person would not type in a casual chat status line.
func isDecorativeSymbol(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0x2B00 && r <= 0x2BFF:
		return true
	case r >= 0x2300 && r <= 0x23FF:
		return true
	case r == 0xFE0F || r == 0x200D || r == 0x20E3:
		return true
	case r >= 0x2190 && r <= 0x21FF:
		return true
	}
	return false
}

// stripDecorativeSymbols removes emoji / status symbols and markdown
// decoration (leading bullets, bold markers, headings) from a short
// bot-sent status line.
func stripDecorativeSymbols(t string) string {
	var sb strings.Builder
	for _, r := range t {
		if isDecorativeSymbol(r) {
			continue
		}
		sb.WriteRune(r)
	}
	out := sb.String()
	out = strings.ReplaceAll(out, "**", "")
	out = strings.ReplaceAll(out, "__", "")
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		for _, pfx := range []string{"- ", "* ", "• ", "# ", "## ", "### "} {
			if strings.HasPrefix(l, pfx) {
				l = strings.TrimSpace(strings.TrimPrefix(l, pfx))
			}
		}
		lines[i] = l
	}
	var keep []string
	for _, l := range lines {
		if l != "" {
			keep = append(keep, l)
		}
	}
	return strings.TrimSpace(strings.Join(keep, "，"))
}

// sanitizeAckText validates the decision model's ack_text: strips emoji and
// symbols, keeps it short and single-line. Returns "" when unusable.
func sanitizeAckText(t string) string {
	t = stripDecorativeSymbols(t)
	t = strings.Join(strings.Fields(t), " ")
	t = strings.Trim(t, "\"'「」")
	if t == "" {
		return ""
	}
	n := len([]rune(t))
	if n < 2 || n > 40 {
		return ""
	}
	letters := 0
	for _, r := range t {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	if letters < 2 {
		return ""
	}
	return t
}

// startProgressMessage sends the opening progress message for a Plan-Execute
// or long-running session: one natural colloquial sentence, no symbols.
func (p *progressForwarder) startProgressMessage(ctx context.Context, ackText, taskSummary string) {
	if p == nil {
		return
	}
	text := sanitizeAckText(ackText)
	if text == "" {
		if sum := sanitizeAckText(taskSummary); sum != "" {
			text = "好，我來處理" + sum
			if len([]rune(text)) > 40 {
				text = ""
			}
		}
	}
	if text == "" {
		text = fallbackAckText()
	}
	p.sendOrEdit(ctx, text, true)
}

// accept decides whether text should be forwarded immediately.
func (p *progressForwarder) accept(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len([]rune(t)) > progressMaxRunes || progressDropRe.MatchString(t) {
		return false
	}
	n := normalizeProgress(t)
	for _, s := range p.sent {
		if normalizeProgress(s) == n {
			return false
		}
	}
	now := p.nowFn()
	if len(p.sent) > 0 {
		if p.updates >= progressMaxUpdates || now.Sub(p.lastAt) < progressMinGap {
			return false
		}
		p.updates++
	}
	p.sent = append(p.sent, t)
	p.lastAt = now
	return true
}

// onPlanEvent turns Plan-Execute lifecycle events into edited progress updates
// on the single progress message.
func (p *progressForwarder) onPlanEvent(ctx context.Context, kind, detail string) {
	if p == nil {
		return
	}
	switch kind {
	case "plan_created":
		steps := parsePlanLines(detail)
		p.mu.Lock()
		p.planSteps = steps
		p.completedStep = 0
		p.mu.Unlock()
		if len(steps) > 0 {
			p.sendOrEdit(ctx, p.formatPlanCard("進行中"), false)
		}
	case "plan_step_end":
		p.mu.Lock()
		p.completedStep++
		card := p.formatPlanCardLocked("進行中")
		p.mu.Unlock()
		if card != "" {
			p.sendOrEdit(ctx, card, false)
		}
	case "plan_replan":
		steps := parsePlanLines(detail)
		if len(steps) > 0 {
			p.mu.Lock()
			base := p.completedStep
			if base > len(p.planSteps) {
				base = len(p.planSteps)
			}
			p.planSteps = append(append([]string{}, p.planSteps[:base]...), steps...)
			card := p.formatPlanCardLocked("調整步驟中")
			p.mu.Unlock()
			if card != "" {
				p.sendOrEdit(ctx, card, false)
			}
		}
	}
}

func parsePlanLines(detail string) []string {
	var steps []string
	for _, line := range strings.Split(detail, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		// Match numbered lines like "1. 查 log" or "- 查 log".
		if idx := strings.Index(l, ". "); idx > 0 && idx <= 3 {
			steps = append(steps, strings.TrimSpace(l[idx+2:]))
		} else if strings.HasPrefix(l, "- ") {
			steps = append(steps, strings.TrimSpace(l[2:]))
		}
	}
	return steps
}

func (p *progressForwarder) formatPlanCard(header string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.formatPlanCardLocked(header)
}

// formatPlanCardLocked renders plan progress as one plain sentence a person
// would type, e.g. 「剛弄好查日誌，接著處理查資料庫」. No checklist, symbols or counters.
func (p *progressForwarder) formatPlanCardLocked(header string) string {
	if len(p.planSteps) == 0 {
		return ""
	}
	step := func(i int) string {
		if i < 0 || i >= len(p.planSteps) {
			return ""
		}
		return truncateRunes(stripDecorativeSymbols(p.planSteps[i]), 30)
	}
	done := p.completedStep
	if header == "調整步驟中" {
		next := step(done)
		if next == "" {
			return "我調整一下做法，接著弄"
		}
		return "我調整一下做法，接著處理" + next
	}
	if done <= 0 {
		first := step(0)
		if first == "" {
			return ""
		}
		return "我先從" + first + "開始"
	}
	prev := step(done - 1)
	if done >= len(p.planSteps) {
		if prev == "" {
			return "都弄好了，我整理一下結果"
		}
		return "剛弄好" + prev + "，我整理一下結果"
	}
	next := step(done)
	if prev == "" {
		return "接著處理" + next
	}
	return "剛弄好" + prev + "，接著處理" + next
}

func (p *progressForwarder) onText(ctx context.Context, text string) {
	if p == nil {
		return
	}
	// Simple ReAct sessions use the 👀 reaction and stay quiet until the final reply.
	if p.sessionMode == SessionModeReact && !p.hasMessage() {
		return
	}
	p.sendOrEdit(ctx, humanizeProgressText(text), false)
}

// humanizeProgressText cleans intermediate model narration before it is
// shown as a progress edit: no emoji, status symbols or bullet markers.
func humanizeProgressText(text string) string {
	return stripDecorativeSymbols(text)
}

// sendOrEdit sends the opening progress message or edits it in-place.
// Edits arriving within progressMinGap (~2.5s) are coalesced and flushed
// on a trailing timer so the latest progress is shown without exceeding
// Telegram edit rate limits.
func (p *progressForwarder) sendOrEdit(ctx context.Context, text string, forceImmediate bool) {
	if p == nil || p.s == nil || p.s.BridgeFor == nil {
		return
	}
	t := strings.TrimSpace(text)
	if t == "" || len([]rune(t)) > progressMaxRunes || progressDropRe.MatchString(t) {
		return
	}
	if clean, removed := stripInternalErrors(t); len(removed) > 0 {
		p.s.Store.LogChat("error", p.acct.ID, p.msg.ChatID,
			"suppressed internal error text from progress output: "+strings.Join(removed, " | "))
		t = strings.TrimSpace(clean)
		if t == "" {
			return
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if normalizeProgress(t) == normalizeProgress(p.lastText) && p.msgID > 0 {
		p.mu.Unlock()
		return
	}
	now := p.nowFn()
	existingID := p.msgID
	if !forceImmediate && existingID > 0 {
		if p.updates >= progressMaxUpdates {
			p.mu.Unlock()
			return
		}
		if wait := progressMinGap - now.Sub(p.lastAt); wait > 0 {
			// Coalesce: remember the latest text and schedule one trailing edit.
			p.pendingText = t
			if p.pendingTimer == nil {
				p.pendingTimer = time.AfterFunc(wait, func() {
					p.flushPending()
				})
			}
			p.mu.Unlock()
			return
		}
		p.updates++
	}
	p.pendingText = ""
	if p.pendingTimer != nil {
		p.pendingTimer.Stop()
		p.pendingTimer = nil
	}
	p.sent = append(p.sent, t)
	p.lastAt = now
	p.mu.Unlock()

	p.applySendOrEdit(ctx, existingID, t)
}

func (p *progressForwarder) flushPending() {
	p.mu.Lock()
	if p.closed {
		p.pendingTimer = nil
		p.pendingText = ""
		p.mu.Unlock()
		return
	}
	t := p.pendingText
	p.pendingText = ""
	p.pendingTimer = nil
	existingID := p.msgID
	if t == "" || existingID == 0 || normalizeProgress(t) == normalizeProgress(p.lastText) || p.updates >= progressMaxUpdates {
		p.mu.Unlock()
		return
	}
	p.updates++
	p.sent = append(p.sent, t)
	p.lastAt = p.nowFn()
	p.mu.Unlock()

	fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p.applySendOrEdit(fctx, existingID, t)
}

func (p *progressForwarder) applySendOrEdit(ctx context.Context, existingID int, t string) {
	t = core.SanitizeOutgoingText(t)
	if t == "" {
		return
	}
	if p.s.withholdStaleReply(p.acct.ID, p.msg.ChatID) {
		return
	}
	b, ok := p.s.BridgeFor(p.acct.ID)
	if !ok || b == nil {
		return
	}
	if existingID == 0 {
		sentID, err := b.SendText(ctx, p.msg.ChatID, t, p.replyTo)
		if err != nil {
			p.s.Store.LogChat("error", p.acct.ID, p.msg.ChatID, "send progress: "+err.Error())
			return
		}
		p.mu.Lock()
		p.msgID = sentID
		p.lastText = t
		p.mu.Unlock()
		return
	}
	if err := b.EditText(ctx, p.msg.ChatID, existingID, t); err != nil {
		p.s.Store.LogChat("warn", p.acct.ID, p.msg.ChatID, "edit progress failed: "+err.Error())
		return
	}
	p.mu.Lock()
	p.lastText = t
	p.mu.Unlock()
}

// close stops any pending coalesced edit timer so no stale edit fires after completion.
func (p *progressForwarder) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.pendingText = ""
	if p.pendingTimer != nil {
		p.pendingTimer.Stop()
		p.pendingTimer = nil
	}
	p.mu.Unlock()
}

// hasMessage reports whether a progress message was sent during this run.
func (p *progressForwarder) hasMessage() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.msgID > 0
}

// alreadySent reports whether the final reply is identical to the
// progress message currently displayed, so no extra send is needed.
func (p *progressForwarder) alreadySent(final string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := normalizeProgress(final)
	if p.msgID > 0 {
		return normalizeProgress(p.lastText) == n
	}
	for _, s := range p.sent {
		if normalizeProgress(s) == n {
			return true
		}
	}
	return false
}

// deliverFinal finalizes any progress message and sends the final result as
// a NEW message so Telegram triggers a notification for the user.
func (p *progressForwarder) deliverFinal(ctx context.Context, text string, paced bool) int {
	if p == nil || p.s == nil {
		return 0
	}
	p.close()
	text = core.SanitizeOutgoingText(text)
	if strings.TrimSpace(text) == "" {
		return 0
	}
	if clean, removed := stripInternalErrors(text); len(removed) > 0 {
		p.s.Store.LogChat("error", p.acct.ID, p.msg.ChatID,
			"suppressed internal error text from chat output: "+strings.Join(removed, " | "))
		text = clean
		if strings.TrimSpace(text) == "" {
			return 0
		}
	}
	p.mu.Lock()
	msgID := p.msgID
	steps := append([]string(nil), p.planSteps...)
	p.mu.Unlock()

	if msgID > 0 && p.s.BridgeFor != nil {
		if b, ok := p.s.BridgeFor(p.acct.ID); ok && b != nil {
			// Edit (rather than delete) the progress message into a short
			// human line: deleting can fail in groups where the bot lacks
			// delete rights and would leave the stale progress text behind,
			// while an edit reliably replaces it. The result itself is sent
			// as a NEW message below so Telegram notifies the user.
			_ = steps
			doneText := progressDoneText
			p.mu.Lock()
			if p.notDone {
				doneText = progressTimeoutText
			}
			p.mu.Unlock()
			_ = b.EditText(ctx, p.msg.ChatID, msgID, doneText)
		}
	}
	return p.s.sendBubblesPaced(ctx, p.acct.ID, p.msg.ChatID, text, p.replyTo, paced)
}

// deliverFailure updates the progress message (if any) to reflect timeout or
// failure, then sends a short failure notice as a new message.
func (p *progressForwarder) deliverFailure(ctx context.Context, notice string, isTimeout bool) int {
	if p == nil || p.s == nil {
		return 0
	}
	p.close()
	p.mu.Lock()
	msgID := p.msgID
	p.mu.Unlock()

	if msgID > 0 && p.s.BridgeFor != nil {
		if b, ok := p.s.BridgeFor(p.acct.ID); ok && b != nil {
			status := progressFailedText
			if isTimeout {
				status = progressTimeoutText
			}
			_ = b.EditText(ctx, p.msg.ChatID, msgID, status)
		}
	}
	return p.s.sendBubblesPaced(ctx, p.acct.ID, p.msg.ChatID, notice, p.replyTo, false)
}
