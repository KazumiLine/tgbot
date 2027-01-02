package pipeline

// Human-like presence and pacing.
//
// Replies should feel like a real person typing on Telegram:
//   - the incoming message is marked read after a short reading pause;
//   - a "typing…" indicator is shown before the first bubble for a
//     duration proportional to the reply length (re-sent every ~4s);
//   - casual multi-paragraph replies (blank-line separated) go out as
//     2-3 sequential bubbles with a short typing pause between them.
//
// All delays are zero while running under "go test" (testing.Testing),
// so unit tests stay fast and deterministic; tests of pacing itself set
// Service.Pacing explicitly with tiny durations.

import (
	"context"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// PacingConfig controls human-like delays. Zero values mean no delay.
type PacingConfig struct {
	ReadMin, ReadMax     time.Duration // pause before marking the message read
	TypeMin, TypeMax     time.Duration // typing indicator before the first bubble
	TypePerRune          time.Duration // added typing time per rune of the reply
	BubbleMin, BubbleMax time.Duration // typing pause between bubbles
}

// DebounceConfig is the quiet window before a chat's pending messages
// are flushed as one batch (private and group chats alike).
type DebounceConfig struct {
	Min, Max time.Duration
	// FastTrack is the short quiet window after a message that directly
	// addresses the bot (0 = default 2s at runtime, 0 under go test).
	FastTrack time.Duration
	// MaxWait caps the wait from the first buffered message (0 = default
	// 30s at runtime, no cap under go test; negative = disabled).
	MaxWait time.Duration
}

// DefaultDebounce is used by the real runtime: random 10-20s.
var DefaultDebounce = DebounceConfig{Min: 10 * time.Second, Max: 20 * time.Second}

// Debounce overrides the batching window (nil = DefaultDebounce at
// runtime, no delay under go test).
func (s *Service) debounce() DebounceConfig {
	if s.Debounce != nil {
		return *s.Debounce
	}
	if testing.Testing() {
		return DebounceConfig{}
	}
	return DefaultDebounce
}

func (s *Service) debounceDelay() time.Duration {
	d := s.debounce()
	return jitter(d.Min, d.Max)
}

// DefaultPacing is used by the real runtime.
var DefaultPacing = PacingConfig{
	ReadMin: 800 * time.Millisecond, ReadMax: 2000 * time.Millisecond,
	TypeMin: 1200 * time.Millisecond, TypeMax: 4500 * time.Millisecond,
	TypePerRune: 45 * time.Millisecond,
	BubbleMin:   700 * time.Millisecond, BubbleMax: 1600 * time.Millisecond,
}

func (s *Service) pacing() PacingConfig {
	if s.Pacing != nil {
		return *s.Pacing
	}
	if testing.Testing() {
		return PacingConfig{}
	}
	return DefaultPacing
}

func jitter(min, max time.Duration) time.Duration {
	if max <= min {
		if min < 0 {
			return 0
		}
		return min
	}
	return min + time.Duration(rand.Int63n(int64(max-min)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// readMarker is implemented by bridges that can send read receipts
// (internal/telegram). Optional: other bridges simply skip it.
type readMarker interface {
	MarkRead(ctx context.Context, chatID int64, maxID int) error
}

// humanPresence runs before an agent reply to an incoming chat message:
// short reading pause, then mark read. Typing happens later in
// sendBubbles, right before the reply is sent.
func (s *Service) humanPresence(ctx context.Context, accountID string, chatID int64, maxMsgID int) {
	p := s.pacing()
	sleepCtx(ctx, jitter(p.ReadMin, p.ReadMax))
	if maxMsgID <= 0 || s.BridgeFor == nil {
		return
	}
	if b, ok := s.BridgeFor(accountID); ok && b != nil {
		if rm, ok := b.(readMarker); ok {
			if err := rm.MarkRead(ctx, chatID, maxMsgID); err != nil {
				s.Store.LogChat("warn", accountID, chatID, "mark read: "+err.Error())
			}
		}
	}
}

// typingFor shows the typing indicator for d, refreshing it every 4s
// (Telegram clients drop it after ~5s).
func typingFor(ctx context.Context, send func(), d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		send()
		left := time.Until(deadline)
		if left <= 0 {
			return ctx.Err() == nil
		}
		step := left
		if step > 4*time.Second {
			step = 4 * time.Second
		}
		if !sleepCtx(ctx, step) {
			return false
		}
		if time.Until(deadline) <= 0 {
			return true
		}
	}
}

// typingDuration returns the typing time for a reply of n runes.
func typingDuration(p PacingConfig, n int) time.Duration {
	if p.TypeMax <= 0 && p.TypeMin <= 0 {
		return 0
	}
	d := p.TypeMin + time.Duration(n)*p.TypePerRune
	if d > p.TypeMax {
		d = p.TypeMax
	}
	// +/-15% jitter, still within [TypeMin, TypeMax].
	j := time.Duration(float64(d) * (0.85 + 0.3*rand.Float64()))
	if j < p.TypeMin {
		j = p.TypeMin
	}
	if j > p.TypeMax {
		j = p.TypeMax
	}
	return j
}

var listLineRe = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)、]|#|>|\||` + "```" + `)`)

// Bare (unfenced) code detection: a short snippet such as a Python
// function has no code fence and may be <= 8 lines, so the list/long
// checks below miss it and per-line trimming would eat its indentation.
// A snippet counts as bare code when it has at least one indented
// line (the thing trimming would destroy) AND at least one strong code
// line (def/func/class/import header, assignment/call, or a line ending
// in ':'/'{'/';' with code symbols), so indented prose stays casual.
// Unindented code (x = 1 / print(x)) has no indentation to protect
// but per-line bubbles still destroy it as a copyable artifact, so
// a majority of strong code lines also counts.
var (
	bareCodeHeaderRe = regexp.MustCompile(`^(def|func|function|class|import|from|package|public|private|protected|static|async|fn|impl|struct|interface|enum)\b`)
	bareCodeAssignRe = regexp.MustCompile(`^[A-Za-z_$][\w$.]*(\(|\s*(:=|\+=|-=|\*=|/=|=))`)
	bareCodeCtrlRe   = regexp.MustCompile(`^(if|elif|else|for|while|try|except|finally|with|switch|case|do)\b.*[:{]\s*$`)
)

func looksLikeBareCode(text string) bool {
	indented, strong, nonEmpty := 0, 0, 0
	for _, l := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		nonEmpty++
		if l[0] == ' ' || l[0] == '\t' {
			indented++
		}
		switch {
		case bareCodeHeaderRe.MatchString(trimmed),
			bareCodeAssignRe.MatchString(trimmed),
			bareCodeCtrlRe.MatchString(trimmed),
			strings.HasSuffix(trimmed, "{") || strings.HasSuffix(trimmed, "}"),
			strings.Contains(trimmed, "=>") || strings.Contains(trimmed, "->"):
			strong++
		}
	}
	return (indented >= 1 && strong >= 1) ||
		(strong >= 2 && strong*2 >= nonEmpty)
}

// looksStructured reports whether text is a report/list/code rather
// than casual chat; structured text is sent as one message.
func looksStructured(text string) bool {
	if strings.Contains(text, ""+"```") || strings.Contains(text, "**") {
		return true
	}
	if looksLikeBareCode(text) {
		return true
	}
	n := 0
	lines := strings.Split(text, "\n")
	for _, l := range lines {
		if listLineRe.MatchString(l) {
			n++
		}
	}
	if n >= 2 {
		return true
	}
	nonEmpty := 0
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			nonEmpty++
		}
	}
	return nonEmpty > 8
}

const (
	maxBubbles      = 3
	maxBubbleRunes  = 200
	telegramMaxRune = 4000
)

// SplitBubbles splits reply text into chat bubbles.
//
//   - Casual chat with short paragraphs separated by blank lines is sent
//     as up to 3 sequential bubbles (extra paragraphs merge into the last).
//   - Single-newline separated casual lines become separate bubbles too
//     (at most 3).
//   - Code blocks, lists, headings and long structured reports are sent
//     as a single message (split only if over Telegram's length limit).
func SplitBubbles(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if looksStructured(text) {
		return splitByLimit(text, telegramMaxRune)
	}
	var paras []string
	for _, p := range regexp.MustCompile(`\n\s*\n`).Split(text, -1) {
		if p = strings.TrimSpace(p); p != "" {
			paras = append(paras, p)
		}
	}
	var parts []string
	if len(paras) > 1 {
		parts = paras
	} else {
		for _, l := range strings.Split(text, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				parts = append(parts, l)
			}
		}
	}
	// Long paragraphs are not casual short bubbles: keep together.
	for _, p := range parts {
		if utf8.RuneCountInString(p) > maxBubbleRunes {
			return splitByLimit(text, telegramMaxRune)
		}
	}
	if len(parts) > maxBubbles {
		parts = append(parts[:maxBubbles-1], strings.Join(parts[maxBubbles-1:], "\n"))
	}
	if len(parts) == 0 {
		parts = []string{text}
	}
	return parts
}

func splitByLimit(text string, limit int) []string {
	r := []rune(text)
	var out []string
	for len(r) > limit {
		cut := limit
		for i := limit; i > limit/2; i-- {
			if r[i] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimSpace(string(r[:cut])))
		r = []rune(strings.TrimSpace(string(r[cut:])))
	}
	if len(r) > 0 {
		out = append(out, string(r))
	}
	return out
}

// internalErrorLineRe matches lines that are raw technical/runtime errors
// the model may echo (provider HTTP errors, stack traces, budget, ...).
var internalErrorLineRe = regexp.MustCompile(`(?i)(` +
	`\[noderunerror\]|\[graphrunerror\]|node path: \[|` +
	`status code: \d{3}|\b\d{3} (payment required|too many requests|bad gateway|internal server error|unauthorized|service unavailable)|` +
	"daily token budget exceeded|context compaction thrash|" +
	`goroutine \d+ \[running\]|panic: |` +
	`\b(econnrefused|etimedout|context deadline exceeded)\b|` +
	"(openai|anthropic|openrouter|provider|api) error:|" +
	`insufficient[_ ](quota|balance|credits)|exceeds balance` +
	")")

// stripInternalErrors removes raw technical error lines from outgoing
// chat text. It returns the cleaned text and the removed lines.
func stripInternalErrors(text string) (string, []string) {
	if !internalErrorLineRe.MatchString(text) {
		return text, nil
	}
	var keep, removed []string
	for _, l := range strings.Split(text, "\n") {
		if internalErrorLineRe.MatchString(l) {
			removed = append(removed, l)
			continue
		}
		keep = append(keep, l)
	}
	return strings.TrimSpace(strings.Join(keep, "\n")), removed
}
