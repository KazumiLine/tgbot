package pipeline

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
)

// Progress updates for long tasks: when the model writes a short
// natural line alongside its first tool calls ("我幫你看一下 log"),
// it is forwarded to the chat right away so the person knows work is
// under way. Throttled: the opening ack plus at most
// progressMaxUpdates later updates, each spaced by progressMinGap.
const (
	progressMaxUpdates = 2
	progressMinGap     = 45 * time.Second
	progressMaxRunes   = 200
)

var progressDropRe = regexp.MustCompile(`(?i)(<\s*/?\s*system-reminder|\[NO_REPLY\]|HEARTBEAT_OK|` +
	`[a-z_]+\s*\(|\{\s*` + `"|學習提案)`)

type progressForwarder struct {
	s       *Service
	acct    *Account
	msg     core.IncomingMessage
	replyTo int

	mu      sync.Mutex
	sent    []string
	updates int
	lastAt  time.Time
	now     func() time.Time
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
	now := p.now()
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
	p.mu.Lock()
	ok := p.accept(text)
	p.mu.Unlock()
	if !ok {
		return
	}
	t := strings.TrimSpace(text)
	if p.s.withholdStaleReply(p.acct.ID, p.msg.ChatID) {
		return
	}
	sentID := p.s.sendBubblesPaced(ctx, p.acct.ID, p.msg.ChatID, t, p.replyTo, false)
	if sentID != 0 {
		p.s.noteTurnReplied(p.acct.ID, p.msg.ChatID)
	}
	_ = p.s.Memory.Record(p.acct.ID, p.msg.ChatID, p.msg.ChatType, 0, p.acct.Name, "assistant", t, sentID)
}

// alreadySent reports whether the final reply is identical to a
// progress line already delivered, so it is not sent twice.
func (p *progressForwarder) alreadySent(final string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := normalizeProgress(final)
	for _, s := range p.sent {
		if normalizeProgress(s) == n {
			return true
		}
	}
	return false
}
