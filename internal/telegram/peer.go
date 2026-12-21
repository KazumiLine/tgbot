package telegram

import (
	"context"
	"fmt"
	"sync"

	"github.com/gotd/td/tg"
)

// channelIDOffset maps raw channel/supergroup IDs to Bot-API-style chat IDs:
// chatID = -(channelIDOffset + channelID).
const channelIDOffset int64 = 1_000_000_000_000

type peerKind int

const (
	peerUser    peerKind = iota
	peerChat             // basic group
	peerChannel          // supergroup or broadcast channel
)

func chatIDForUser(id int64) int64    { return id }
func chatIDForChat(id int64) int64    { return -id }
func chatIDForChannel(id int64) int64 { return -(channelIDOffset + id) }

// classifyChatID splits a chat ID (see package doc) into kind and raw ID.
func classifyChatID(chatID int64) (peerKind, int64, error) {
	switch {
	case chatID > 0:
		return peerUser, chatID, nil
	case chatID < -channelIDOffset:
		return peerChannel, -chatID - channelIDOffset, nil
	case chatID < 0 && chatID > -channelIDOffset:
		return peerChat, -chatID, nil
	default:
		return 0, 0, fmt.Errorf("telegram: invalid chat ID %d", chatID)
	}
}

// chatIDOfPeer converts a tg peer to the package chat ID convention.
func chatIDOfPeer(p tg.PeerClass) (int64, bool) {
	switch p := p.(type) {
	case *tg.PeerUser:
		return chatIDForUser(p.UserID), true
	case *tg.PeerChat:
		return chatIDForChat(p.ChatID), true
	case *tg.PeerChannel:
		return chatIDForChannel(p.ChannelID), true
	default:
		return 0, false
	}
}

// peerInfo is a cached, addressable peer.
type peerInfo struct {
	chatID     int64
	kind       peerKind
	rawID      int64
	accessHash int64
	hasHash    bool
	title      string
	chatType   string // private | group | supergroup | channel
}

func (p peerInfo) inputPeer() (tg.InputPeerClass, error) {
	switch p.kind {
	case peerUser:
		if !p.hasHash {
			return nil, fmt.Errorf("telegram: access hash unknown for user %d", p.rawID)
		}
		return &tg.InputPeerUser{UserID: p.rawID, AccessHash: p.accessHash}, nil
	case peerChat:
		return &tg.InputPeerChat{ChatID: p.rawID}, nil
	case peerChannel:
		if !p.hasHash {
			return nil, fmt.Errorf("telegram: access hash unknown for channel %d", p.rawID)
		}
		return &tg.InputPeerChannel{ChannelID: p.rawID, AccessHash: p.accessHash}, nil
	default:
		return nil, fmt.Errorf("telegram: unknown peer kind for chat %d", p.chatID)
	}
}

func (p peerInfo) inputChannel() (*tg.InputChannel, error) {
	if p.kind != peerChannel {
		return nil, fmt.Errorf("telegram: chat %d is not a supergroup/channel", p.chatID)
	}
	if !p.hasHash {
		return nil, fmt.Errorf("telegram: access hash unknown for channel %d", p.rawID)
	}
	return &tg.InputChannel{ChannelID: p.rawID, AccessHash: p.accessHash}, nil
}

func (p peerInfo) inputUser() (*tg.InputUser, error) {
	if p.kind != peerUser {
		return nil, fmt.Errorf("telegram: chat %d is not a user", p.chatID)
	}
	if !p.hasHash {
		return nil, fmt.Errorf("telegram: access hash unknown for user %d", p.rawID)
	}
	return &tg.InputUser{UserID: p.rawID, AccessHash: p.accessHash}, nil
}

// peerCache remembers access hashes learned from dialogs, history/search
// results and update entities.
type peerCache struct {
	mu sync.RWMutex
	m  map[int64]peerInfo
}

func newPeerCache() *peerCache { return &peerCache{m: make(map[int64]peerInfo)} }

func (c *peerCache) put(p peerInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.m[p.chatID]; ok {
		// Never downgrade: keep a known hash/title/type.
		if !p.hasHash && old.hasHash {
			p.accessHash, p.hasHash = old.accessHash, true
		}
		if p.title == "" {
			p.title = old.title
		}
		if p.chatType == "" {
			p.chatType = old.chatType
		}
	}
	c.m[p.chatID] = p
}

func (c *peerCache) get(chatID int64) (peerInfo, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.m[chatID]
	return p, ok
}

func (c *peerCache) learnUser(u *tg.User) {
	if u == nil || u.ID == 0 {
		return
	}
	c.put(peerInfo{
		chatID: chatIDForUser(u.ID), kind: peerUser, rawID: u.ID,
		accessHash: u.AccessHash, hasHash: true,
		title: userDisplayName(u), chatType: "private",
	})
}

func (c *peerCache) learnChat(ch *tg.Chat) {
	if ch == nil || ch.ID == 0 {
		return
	}
	c.put(peerInfo{
		chatID: chatIDForChat(ch.ID), kind: peerChat, rawID: ch.ID,
		title: ch.Title, chatType: "group",
	})
}

func (c *peerCache) learnChannel(ch *tg.Channel) {
	if ch == nil || ch.ID == 0 {
		return
	}
	chatType := "channel"
	if ch.Megagroup || ch.Gigagroup {
		chatType = "supergroup"
	}
	c.put(peerInfo{
		chatID: chatIDForChannel(ch.ID), kind: peerChannel, rawID: ch.ID,
		accessHash: ch.AccessHash, hasHash: true,
		title: ch.Title, chatType: chatType,
	})
}

func (c *peerCache) learnEntities(e tg.Entities) {
	for _, u := range e.Users {
		c.learnUser(u)
	}
	for _, ch := range e.Chats {
		c.learnChat(ch)
	}
	for _, ch := range e.Channels {
		c.learnChannel(ch)
	}
}

func (c *peerCache) learnUsersChats(users []tg.UserClass, chats []tg.ChatClass) {
	c.learnEntities(tg.EntitiesFrom(users, chats))
}

// resolvePeer turns a chat ID into an addressable InputPeer. Basic groups
// resolve without cache; users/channels need a cached access hash, with one
// dialogs refresh attempted before giving up with an explicit error.
func (a *account) resolvePeer(ctx context.Context, chatID int64) (tg.InputPeerClass, peerInfo, error) {
	kind, rawID, err := classifyChatID(chatID)
	if err != nil {
		return nil, peerInfo{}, err
	}
	if kind == peerChat {
		info := peerInfo{chatID: chatID, kind: kind, rawID: rawID, chatType: "group"}
		if cached, ok := a.peers.get(chatID); ok {
			info = cached
		}
		return &tg.InputPeerChat{ChatID: rawID}, info, nil
	}
	if info, ok := a.peers.get(chatID); ok && info.hasHash {
		peer, err := info.inputPeer()
		return peer, info, err
	}
	// One refresh attempt: the peer is probably in the dialog list.
	if _, err := a.Dialogs(ctx, 200); err == nil {
		if info, ok := a.peers.get(chatID); ok && info.hasHash {
			peer, err := info.inputPeer()
			return peer, info, err
		}
	}
	what := "user"
	if kind == peerChannel {
		what = "supergroup/channel"
	}
	return nil, peerInfo{}, fmt.Errorf(
		"telegram: cannot resolve %s chat %d: access hash not in cache and not found in dialogs; "+
			"the account must have seen this peer (dialog, history or an incoming update) first",
		what, chatID)
}

// resolveChannel is resolvePeer for channel-only operations.
func (a *account) resolveChannel(ctx context.Context, chatID int64) (*tg.InputChannel, peerInfo, error) {
	_, info, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return nil, peerInfo{}, err
	}
	ch, err := info.inputChannel()
	return ch, info, err
}

// resolveUser is resolvePeer for a user ID (positive chat ID convention).
func (a *account) resolveUser(ctx context.Context, userID int64) (*tg.InputUser, peerInfo, error) {
	if userID <= 0 {
		return nil, peerInfo{}, fmt.Errorf("telegram: invalid user ID %d", userID)
	}
	_, info, err := a.resolvePeer(ctx, userID)
	if err != nil {
		return nil, peerInfo{}, err
	}
	u, err := info.inputUser()
	return u, info, err
}
