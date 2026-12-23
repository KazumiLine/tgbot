package pipeline

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
)

// Progress updates for long tasks: send one progress message at the start,
// update that same message in-place via EditText for later progress, and
// finally edit that same message into the final result so the chat stays
// clean. Intermediate progress edits are NOT recorded as separate assistant
// messages in history; only the final result is stored.
const (
	progressMaxUpdates = 6
	progressMinGap     = 4 * time.Second
	progressMaxRunes   = 200
)

var progressDropRe = regexp.MustCompile(`(?i)(<\s*/?\s*system-reminder|\[NO_REPLY\]|HEARTBEAT_OK|` +
	`[a-z_]+\s*\(|\{\s*` + `"|學習提案)`)

type progressForwarder struct {
	s       *Service
	acct    *Account
	msg     core.IncomingMessage
	replyTo int

	mu       sync.Mutex
	msgID    int
	lastText string
	sent     []string
	updates  int
	lastAt   time.Time
	now      func() time.Time
}

func normalizeProgress(t string) string {
	return strings.Join(strings.Fields(t), " ")
}

// accept decides whether text should be forwarded now.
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
	nowFn := p.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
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

func (p *progressForwarder) onText(ctx context.Context, text string) {
	if p == nil || p.s == nil || p.s.BridgeFor == nil {
		return
	}
	p.mu.Lock()
	ok := p.accept(text)
	existingID := p.msgID
	p.mu.Unlock()
	if !ok {
		return
	}
	t := strings.TrimSpace(text)
	if clean, removed := stripInternalErrors(t); len(removed) > 0 {
		p.s.Store.LogChat("error", p.acct.ID, p.msg.ChatID,
			"suppressed internal error text from progress output: "+strings.Join(removed, " | "))
		t = strings.TrimSpace(clean)
		if t == "" {
			return
		}
	}
	if p.s.withholdStaleReply(p.acct.ID, p.msg.ChatID) {
		return
	}
	b, ok := p.s.BridgeFor(p.acct.ID)
	if !ok {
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
// progress message currently displayed, so no extra send/edit is needed.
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

// deliverFinal replaces the in-progress message with the final reply via
// EditText. If no progress message was sent, or if EditText fails, it
// falls back to sending the final reply normally. Returns the Telegram
// message ID of the delivered reply (0 if nothing was sent).
func (p *progressForwarder) deliverFinal(ctx context.Context, text string, paced bool) int {
	if p == nil || p.s == nil {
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
	lastText := p.lastText
	p.mu.Unlock()

	if msgID > 0 && p.s.BridgeFor != nil {
		if normalizeProgress(text) == normalizeProgress(lastText) {
			return msgID
		}
		if b, ok := p.s.BridgeFor(p.acct.ID); ok {
			bubbles := SplitBubbles(text)
			if len(bubbles) > 0 {
				// Keep typing until the progress message becomes the final reply.
				stopTypingBeforeDelivery(ctx)
				if err := b.EditText(ctx, p.msg.ChatID, msgID, bubbles[0]); err == nil {
					p.mu.Lock()
					p.lastText = bubbles[0]
					p.mu.Unlock()
					if len(bubbles) > 1 {
						pac := p.s.pacing()
						for _, extra := range bubbles[1:] {
							if paced {
								sendTyping := func() { _ = b.SendTyping(ctx, p.msg.ChatID) }
								if !typingFor(ctx, sendTyping, jitter(pac.BubbleMin, pac.BubbleMax)) {
									break
								}
							}
							if _, serr := b.SendText(ctx, p.msg.ChatID, extra, 0); serr != nil {
								p.s.Store.LogChat("error", p.acct.ID, p.msg.ChatID, "send bubble: "+serr.Error())
								break
							}
						}
					}
					return msgID
				} else {
					p.s.Store.LogChat("warn", p.acct.ID, p.msg.ChatID,
						"edit final reply failed, falling back to send: "+err.Error())
				}
			}
		}
	}
	return p.s.sendBubblesPaced(ctx, p.acct.ID, p.msg.ChatID, text, p.replyTo, paced)
}
