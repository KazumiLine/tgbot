package telegram

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/gotd/td/tgerr"
)

// Per-chat send pacing: a small burst (multi-bubble replies) then ~1 msg/s,
// comfortably inside Telegram's per-chat limits.
const (
	defaultBurst  = 3
	defaultRefill = time.Second // one token per interval
)

// tokenBucket is a simple token bucket with an injectable clock for tests.
type tokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	capacity float64
	refill   time.Duration // per token
	last     time.Time
	now      func() time.Time
}

func newTokenBucket(capacity int, refill time.Duration) *tokenBucket {
	return &tokenBucket{
		tokens:   float64(capacity),
		capacity: float64(capacity),
		refill:   refill,
		last:     time.Now(),
		now:      time.Now,
	}
}

// reserve consumes one token if available; otherwise it returns how long the
// caller should wait before retrying (without consuming).
func (b *tokenBucket) reserve() (wait time.Duration, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens += float64(elapsed) / float64(b.refill)
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	deficit := 1 - b.tokens
	return time.Duration(deficit * float64(b.refill)), false
}

// wait blocks until a token is available or ctx expires.
func (b *tokenBucket) wait(ctx context.Context) error {
	for {
		wait, ok := b.reserve()
		if ok {
			return nil
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// chatLimiter keeps one token bucket per chat.
type chatLimiter struct {
	mu      sync.Mutex
	buckets map[int64]*tokenBucket
	burst   int
	refill  time.Duration
}

func newChatLimiter(burst int, refill time.Duration) *chatLimiter {
	return &chatLimiter{buckets: make(map[int64]*tokenBucket), burst: burst, refill: refill}
}

func (l *chatLimiter) wait(ctx context.Context, chatID int64) error {
	l.mu.Lock()
	b, ok := l.buckets[chatID]
	if !ok {
		b = newTokenBucket(l.burst, l.refill)
		l.buckets[chatID] = b
	}
	l.mu.Unlock()
	return b.wait(ctx)
}

// Flood-wait handling.

var floodWaitRe = regexp.MustCompile(`FLOOD_(?:PREMIUM_)?WAIT_(\d+)`)

// parseFloodWait extracts the mandated wait from a FLOOD_WAIT error. It uses
// tgerr first and falls back to scanning the message, so wrapped/stringified
// errors still parse.
func parseFloodWait(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		return d, true
	}
	if m := floodWaitRe.FindStringSubmatch(err.Error()); m != nil {
		if secs, convErr := strconv.Atoi(m[1]); convErr == nil {
			return time.Duration(secs) * time.Second, true
		}
	}
	return 0, false
}

const (
	maxFloodRetries = 3
	// Waits longer than this are surfaced to the caller instead of blocking
	// a tool call for many minutes.
	maxFloodWait = 2 * time.Minute
)

// sleepFunc is injectable for tests.
type sleepFunc func(ctx context.Context, d time.Duration) error

func realSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// withFloodRetry runs fn, retrying on FLOOD_WAIT after the mandated delay
// (plus a small margin) up to maxFloodRetries times.
func withFloodRetry[T any](ctx context.Context, sleep sleepFunc, fn func() (T, error)) (T, error) {
	var zero T
	for attempt := 0; ; attempt++ {
		v, err := fn()
		if err == nil {
			return v, nil
		}
		wait, isFlood := parseFloodWait(err)
		if !isFlood {
			return zero, err
		}
		if wait > maxFloodWait {
			return zero, fmt.Errorf("telegram: flood wait %s exceeds %s cap: %w", wait, maxFloodWait, err)
		}
		if attempt >= maxFloodRetries {
			return zero, fmt.Errorf("telegram: still flood-waited after %d retries: %w", maxFloodRetries, err)
		}
		if err := sleep(ctx, wait+250*time.Millisecond); err != nil {
			return zero, err
		}
	}
}

// errNotConnected is returned by bridge methods before login/connect.
var errNotConnected = errors.New("telegram: account not connected")
