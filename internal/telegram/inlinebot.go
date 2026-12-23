package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrBotInlineDisabled is returned by SendInlineBot when the target bot
// does not have inline mode enabled (/setinline in @BotFather).
var ErrBotInlineDisabled = errors.New("telegram: bot inline mode is disabled (BOT_INLINE_DISABLED)")

var botUserCache = struct {
	sync.Mutex
	m map[string]*tg.InputUser
}{m: map[string]*tg.InputUser{}}

func botCacheKey(accountID, username string) string {
	return accountID + "\x00" + strings.ToLower(strings.TrimPrefix(username, "@"))
}

// resolveBotUser resolves @username of a bot to an InputUser, caching it.
func (a *account) resolveBotUser(ctx context.Context, username string) (*tg.InputUser, error) {
	name := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if name == "" {
		return nil, errors.New("telegram: empty bot username")
	}
	key := botCacheKey(a.cfg.AccountID, name)
	botUserCache.Lock()
	cached := botUserCache.m[key]
	botUserCache.Unlock()
	if cached != nil {
		return cached, nil
	}
	res, err := withFloodRetry(ctx, realSleep, func() (*tg.ContactsResolvedPeer, error) {
		return a.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
	})
	if err != nil {
		return nil, fmt.Errorf("telegram: resolve @%s: %w", name, err)
	}
	pu, ok := res.Peer.(*tg.PeerUser)
	if !ok {
		return nil, fmt.Errorf("telegram: @%s is not a bot user", name)
	}
	for _, uc := range res.Users {
		if u, ok := uc.(*tg.User); ok && u.ID == pu.UserID {
			iu := &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash}
			botUserCache.Lock()
			botUserCache.m[key] = iu
			botUserCache.Unlock()
			a.peers.learnUser(u)
			return iu, nil
		}
	}
	return nil, fmt.Errorf("telegram: resolve @%s: user not in response", name)
}

func inlineResultID(r tg.BotInlineResultClass) string {
	switch r := r.(type) {
	case *tg.BotInlineResult:
		return r.ID
	case *tg.BotInlineMediaResult:
		return r.ID
	}
	return ""
}

// SendInlineBot sends the first inline result of botUsername for query into
// chatID, as if the account typed "@bot query" and picked the result. The
// resulting message appears "via @bot" and may carry the bot's inline
// keyboard, without the bot being a member of the chat.
func (a *account) SendInlineBot(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) error {
	return a.sendInlineBot(ctx, chatID, botUsername, query, replyToMsgID, nil)
}

func (a *account) sendInlineBot(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int, sentMsgID *int) error {
	if err := a.ready(); err != nil {
		return err
	}
	bot, err := a.resolveBotUser(ctx, botUsername)
	if err != nil {
		return err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	results, err := withFloodRetry(ctx, realSleep, func() (*tg.MessagesBotResults, error) {
		return a.api.MessagesGetInlineBotResults(ctx, &tg.MessagesGetInlineBotResultsRequest{
			Bot: bot, Peer: peer, Query: query, Offset: "",
		})
	})
	if err != nil {
		if tgerr.Is(err, tg.ErrBotInlineDisabled) {
			return ErrBotInlineDisabled
		}
		return fmt.Errorf("telegram: get inline bot results: %w", err)
	}
	if len(results.Results) == 0 {
		return errors.New("telegram: inline bot returned no results")
	}
	resultID := inlineResultID(results.Results[0])
	if resultID == "" {
		return errors.New("telegram: inline bot result has no id")
	}
	if err := a.limiter.wait(ctx, chatID); err != nil {
		return err
	}
	upd, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		req := &tg.MessagesSendInlineBotResultRequest{
			Peer:     peer,
			RandomID: randomID(),
			QueryID:  results.QueryID,
			ID:       resultID,
		}
		if replyToMsgID > 0 {
			req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyToMsgID})
		}
		return a.api.MessagesSendInlineBotResult(ctx, req)
	})
	if err != nil {
		return fmt.Errorf("telegram: send inline bot result: %w", err)
	}
	if sentMsgID != nil {
		*sentMsgID = extractSentMsgID(upd)
	}
	return nil
}

// SendInlineBotMsg is SendInlineBot and also returns the sent message id
// (0 if the result did not carry one).
func (a *account) SendInlineBotMsg(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) (int, error) {
	var id int
	err := a.sendInlineBot(ctx, chatID, botUsername, query, replyToMsgID, &id)
	return id, err
}
