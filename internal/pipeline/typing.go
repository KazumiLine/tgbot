package pipeline

import (
	"context"
	"sync"
	"time"

	"tgagent/internal/core"
)

// Typing indicator while a chat turn is being processed.
//
// Telegram clients drop "typing…" about 5s after the last typing action,
// so a background refresher re-sends it every typingRefreshEvery from the
// start of an interactive chat turn until the reply is delivered (or the
// turn ends without one). Sends run in the refresher goroutine only, so a
// slow or failing typing call never delays the turn.

// typingRefreshEvery is the refresh interval (var so tests can shorten it).
var typingRefreshEvery = 4 * time.Second

// typingSendTimeout bounds one typing action.
const typingSendTimeout = 10 * time.Second

type typingRefresher struct {
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu      sync.Mutex
	stopped bool
	sent    int
}

type typingCtxKey struct{}

func withTypingRefresher(ctx context.Context, tr *typingRefresher) context.Context {
	if tr == nil {
		return ctx
	}
	return context.WithValue(ctx, typingCtxKey{}, tr)
}

func typingRefresherFrom(ctx context.Context) *typingRefresher {
	tr, _ := ctx.Value(typingCtxKey{}).(*typingRefresher)
	return tr
}

// startTypingRefresher shows typing now and every typingRefreshEvery until
// stop is called or ctx ends. The goroutine always exits on one of those.
func (s *Service) startTypingRefresher(ctx context.Context, accountID string, chatID int64) *typingRefresher {
	if s.BridgeFor == nil {
		return nil
	}
	b, ok := s.BridgeFor(accountID)
	if !ok || b == nil {
		return nil
	}
	rctx, cancel := context.WithCancel(ctx)
	tr := &typingRefresher{cancel: cancel, done: make(chan struct{})}
	every := typingRefreshEvery
	go func() {
		defer close(tr.done)
		sendTypingSafe(rctx, b, chatID, tr)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
				if rctx.Err() != nil {
					return
				}
				sendTypingSafe(rctx, b, chatID, tr)
			}
		}
	}()
	return tr
}

// sendTypingSafe sends one typing action while holding tr.mu, so stop
// (which takes the same lock to mark the refresher stopped) cannot return
// while a typing action is still in flight.
func sendTypingSafe(ctx context.Context, b core.Bridge, chatID int64, tr *typingRefresher) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.stopped || ctx.Err() != nil {
		return
	}
	defer func() { _ = recover() }()
	sctx, cancel := context.WithTimeout(ctx, typingSendTimeout)
	defer cancel()
	_ = b.SendTyping(sctx, chatID)
	tr.sent++
}

// stop ends the refresher and waits for its goroutine, so no typing action
// is sent after stop returns. Safe to call repeatedly and on nil.
func (tr *typingRefresher) stop() {
	if tr == nil {
		return
	}
	tr.once.Do(func() {
		tr.cancel()
		tr.mu.Lock()
		tr.stopped = true
		tr.mu.Unlock()
		<-tr.done
	})
}

// stopTypingBeforeDelivery stops the turn's refresher (if any) right before
// the final reply is sent or edited. It reports whether a refresher was
// active for this turn, meaning typing was already shown while thinking.
func stopTypingBeforeDelivery(ctx context.Context) bool {
	tr := typingRefresherFrom(ctx)
	if tr == nil {
		return false
	}
	tr.stop()
	return true
}
