package telegram

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"strings"

	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

func randomID() int64 {
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return 1
	}
	return int64(binary.LittleEndian.Uint64(b[:]))
}

func (a *account) ready() error {
	if a.api == nil || !a.connected.Load() {
		return errNotConnected
	}
	return nil
}

// SendText sends a message, optionally replying to replyTo (0 = no reply).
// Returns the new message ID (0 if Telegram's response carried none).
func (a *account) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	if err := a.ready(); err != nil {
		return 0, err
	}
	text = core.SanitizeOutgoingText(text)
	if strings.TrimSpace(text) == "" {
		return 0, errors.New("telegram: text is empty")
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return 0, err
	}
	if err := a.limiter.wait(ctx, chatID); err != nil {
		return 0, err
	}
	upd, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		req := &tg.MessagesSendMessageRequest{
			Peer:     peer,
			Message:  text,
			RandomID: randomID(),
		}
		if replyTo > 0 {
			req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyTo})
		}
		return a.api.MessagesSendMessage(ctx, req)
	})
	if err != nil {
		return 0, err
	}
	a.learnFromUpdates(upd)
	return extractSentMsgID(upd), nil
}

// EditText edits one of the account's own messages.
func (a *account) EditText(ctx context.Context, chatID int64, msgID int, text string) error {
	if err := a.ready(); err != nil {
		return err
	}
	text = core.SanitizeOutgoingText(text)
	if strings.TrimSpace(text) == "" {
		return errors.New("telegram: text is empty")
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	if err := a.limiter.wait(ctx, chatID); err != nil {
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		req := &tg.MessagesEditMessageRequest{Peer: peer, ID: msgID}
		req.SetMessage(text)
		return a.api.MessagesEditMessage(ctx, req)
	})
	if err != nil && strings.Contains(err.Error(), "MESSAGE_NOT_MODIFIED") {
		return nil
	}
	return err
}

// DeleteMessages deletes messages for everyone where Telegram allows it.
func (a *account) DeleteMessages(ctx context.Context, chatID int64, msgIDs []int) error {
	if err := a.ready(); err != nil {
		return err
	}
	if len(msgIDs) == 0 {
		return nil
	}
	kind, _, err := classifyChatID(chatID)
	if err != nil {
		return err
	}
	if kind == peerChannel {
		ch, _, err := a.resolveChannel(ctx, chatID)
		if err != nil {
			return err
		}
		_, err = withFloodRetry(ctx, realSleep, func() (*tg.MessagesAffectedMessages, error) {
			return a.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
				Channel: ch, ID: msgIDs,
			})
		})
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (*tg.MessagesAffectedMessages, error) {
		req := &tg.MessagesDeleteMessagesRequest{ID: msgIDs}
		req.SetRevoke(true)
		return a.api.MessagesDeleteMessages(ctx, req)
	})
	return err
}

// React sets an emoji reaction; empty emoji removes the reaction.
func (a *account) React(ctx context.Context, chatID int64, msgID int, emoji string) error {
	if err := a.ready(); err != nil {
		return err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		req := &tg.MessagesSendReactionRequest{Peer: peer, MsgID: msgID}
		if emoji != "" {
			req.SetReaction([]tg.ReactionClass{&tg.ReactionEmoji{Emoticon: emoji}})
		} else {
			req.SetReaction([]tg.ReactionClass{})
		}
		return a.api.MessagesSendReaction(ctx, req)
	})
	return err
}

// SendTyping shows a "typing…" indicator (lasts ~5s on clients).
func (a *account) SendTyping(ctx context.Context, chatID int64) error {
	if err := a.ready(); err != nil {
		return err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (bool, error) {
		return a.api.MessagesSetTyping(ctx, &tg.MessagesSetTypingRequest{
			Peer:   peer,
			Action: &tg.SendMessageTypingAction{},
		})
	})
	return err
}

// MarkRead marks chatID as read up to maxID (maxID <= 0 marks the whole
// history), so the sender sees the ✓✓ read receipt. Channels/supergroups
// use channels.readHistory; users and basic groups use messages.readHistory.
func (a *account) MarkRead(ctx context.Context, chatID int64, maxID int) error {
	if err := a.ready(); err != nil {
		return err
	}
	peer, info, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	if info.kind == peerChannel {
		ch, err := info.inputChannel()
		if err != nil {
			return err
		}
		_, err = withFloodRetry(ctx, realSleep, func() (bool, error) {
			return a.api.ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{Channel: ch, MaxID: maxID})
		})
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (*tg.MessagesAffectedMessages, error) {
		return a.api.MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: peer, MaxID: maxID})
	})
	return err
}

func (a *account) sendMedia(ctx context.Context, chatID int64, media tg.InputMediaClass, caption string) error {
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	if err := a.limiter.wait(ctx, chatID); err != nil {
		return err
	}
	upd, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		return a.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer:     peer,
			Media:    media,
			Message:  caption,
			RandomID: randomID(),
		})
	})
	if err != nil {
		return err
	}
	a.learnFromUpdates(upd)
	return nil
}

// SendPhoto uploads a local image file and sends it as a photo.
func (a *account) SendPhoto(ctx context.Context, chatID int64, path, caption string) error {
	if err := a.ready(); err != nil {
		return err
	}
	file, err := a.client.Uploader().FromPath(ctx, path)
	if err != nil {
		return fmt.Errorf("telegram: upload photo: %w", err)
	}
	return a.sendMedia(ctx, chatID, &tg.InputMediaUploadedPhoto{File: file}, caption)
}

// SendDocument uploads a local file and sends it as a document.
func (a *account) SendDocument(ctx context.Context, chatID int64, path, caption string) error {
	if err := a.ready(); err != nil {
		return err
	}
	file, err := a.client.Uploader().FromPath(ctx, path)
	if err != nil {
		return fmt.Errorf("telegram: upload document: %w", err)
	}
	mimeType := mime.TypeByExtension(filepath.Ext(path))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return a.sendMedia(ctx, chatID, &tg.InputMediaUploadedDocument{
		File:     file,
		MimeType: mimeType,
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: filepath.Base(path)},
		},
	}, caption)
}

// Dialogs lists recent chats (newest activity first), paginating as needed.
// limit <= 0 means 100. Also refreshes the peer/access-hash cache.
func (a *account) Dialogs(ctx context.Context, limit int) ([]core.Dialog, error) {
	if a.api == nil {
		return nil, errNotConnected
	}
	if limit <= 0 {
		limit = 100
	}
	var (
		out        []core.Dialog
		seen                         = make(map[int64]bool)
		offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
		offsetID   int
		offsetDate int
	)
	for len(out) < limit {
		want := limit - len(out)
		if want > 100 {
			want = 100
		}
		res, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesDialogsClass, error) {
			return a.api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
				OffsetDate: offsetDate,
				OffsetID:   offsetID,
				OffsetPeer: offsetPeer,
				Limit:      want,
			})
		})
		if err != nil {
			return nil, err
		}
		page := dialogsClassToPage(res, a.peers)
		if page.rawCount == 0 {
			break
		}
		added := 0
		for _, d := range page.dialogs {
			if !seen[d.ChatID] {
				seen[d.ChatID] = true
				out = append(out, d)
				added++
			}
		}
		if page.rawCount < want || page.lastPeer == nil || added == 0 {
			break
		}
		offsetPeer, offsetID, offsetDate = page.lastPeer, page.lastTopID, page.lastTopDate
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 100 {
		return 100
	}
	return limit
}

// History returns the most recent messages of a chat, newest first.
// limit is capped at 100 (one Telegram page).
func (a *account) History(ctx context.Context, chatID int64, limit int) ([]core.HistoryMessage, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return nil, err
	}
	res, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesMessagesClass, error) {
		return a.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:  peer,
			Limit: clampLimit(limit),
		})
	})
	if err != nil {
		return nil, err
	}
	return a.enrichHistoryCache(messagesClassToHistory(res, a.peers)), nil
}

// Search searches text messages inside one chat, newest first.
func (a *account) Search(ctx context.Context, chatID int64, query string, limit int) ([]core.HistoryMessage, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return nil, err
	}
	res, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesMessagesClass, error) {
		return a.api.MessagesSearch(ctx, &tg.MessagesSearchRequest{
			Peer:   peer,
			Q:      query,
			Filter: &tg.InputMessagesFilterEmpty{},
			Limit:  clampLimit(limit),
		})
	})
	if err != nil {
		return nil, err
	}
	return a.enrichHistoryCache(messagesClassToHistory(res, a.peers)), nil
}

// GlobalSearch searches text messages across all chats, newest first.
func (a *account) GlobalSearch(ctx context.Context, query string, limit int) ([]core.HistoryMessage, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	res, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesMessagesClass, error) {
		return a.api.MessagesSearchGlobal(ctx, &tg.MessagesSearchGlobalRequest{
			Q:          query,
			Filter:     &tg.InputMessagesFilterEmpty{},
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      clampLimit(limit),
		})
	})
	if err != nil {
		return nil, err
	}
	return a.enrichHistoryCache(messagesClassToHistory(res, a.peers)), nil
}

// parseJoinLink classifies a join target: invite hash, public username, or
// an explicit unsupported form.
func parseJoinLink(link string) (inviteHash, username string, err error) {
	s := strings.TrimSpace(link)
	if s == "" {
		return "", "", errors.New("telegram: empty join link")
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "t.me/")
	s = strings.TrimPrefix(s, "telegram.me/")
	s = strings.TrimSuffix(s, "/")
	switch {
	case strings.HasPrefix(s, "+"):
		return strings.TrimPrefix(s, "+"), "", nil
	case strings.HasPrefix(s, "joinchat/"):
		return strings.TrimPrefix(s, "joinchat/"), "", nil
	case strings.HasPrefix(s, "c/"):
		return "", "", errors.New("telegram: t.me/c/ links carry no access hash and cannot be joined directly; use an invite link or @username")
	case strings.HasPrefix(s, "@"):
		return "", strings.TrimPrefix(s, "@"), nil
	case strings.Contains(s, "/"):
		// e.g. t.me/username/123 (message link): join the username part.
		return "", strings.SplitN(s, "/", 2)[0], nil
	default:
		return "", s, nil
	}
}

// JoinChat joins via invite link (t.me/+hash, t.me/joinchat/hash) or public
// username (@name, t.me/name).
func (a *account) JoinChat(ctx context.Context, link string) error {
	if err := a.ready(); err != nil {
		return err
	}
	hash, username, err := parseJoinLink(link)
	if err != nil {
		return err
	}
	if hash != "" {
		_, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesChatInviteJoinResultClass, error) {
			return a.api.MessagesImportChatInvite(ctx, hash)
		})
		return err
	}
	resolved, err := withFloodRetry(ctx, realSleep, func() (*tg.ContactsResolvedPeer, error) {
		return a.api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
	})
	if err != nil {
		return err
	}
	a.peers.learnUsersChats(resolved.Users, resolved.Chats)
	chatID, ok := chatIDOfPeer(resolved.Peer)
	if !ok {
		return fmt.Errorf("telegram: @%s resolved to an unsupported peer", username)
	}
	kind, _, _ := classifyChatID(chatID)
	if kind == peerUser {
		return fmt.Errorf("telegram: @%s is a user, not a group/channel", username)
	}
	if kind == peerChat {
		return fmt.Errorf("telegram: @%s is a basic group; basic groups are joined via invite link only", username)
	}
	ch, _, err := a.resolveChannel(ctx, chatID)
	if err != nil {
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (tg.MessagesChatInviteJoinResultClass, error) {
		return a.api.ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{Channel: ch})
	})
	return err
}

// LeaveChat leaves a supergroup/channel or basic group. Private chats cannot
// be "left" (that would be deleting history, intentionally unsupported).
func (a *account) LeaveChat(ctx context.Context, chatID int64) error {
	if err := a.ready(); err != nil {
		return err
	}
	kind, rawID, err := classifyChatID(chatID)
	if err != nil {
		return err
	}
	switch kind {
	case peerChannel:
		ch, _, err := a.resolveChannel(ctx, chatID)
		if err != nil {
			return err
		}
		_, err = withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
			return a.api.ChannelsLeaveChannel(ctx, ch)
		})
		return err
	case peerChat:
		_, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
			return a.api.MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{
				ChatID: rawID,
				UserID: &tg.InputUserSelf{},
			})
		})
		return err
	default:
		return errors.New("telegram: cannot leave a private chat")
	}
}

// KickUser removes a user from a supergroup/channel or basic group.
// ban=true additionally bans them from rejoining (supergroup/channel only;
// basic groups have no ban concept and return an error). ban=false kicks and
// immediately unbans so the user may rejoin.
func (a *account) KickUser(ctx context.Context, chatID, userID int64, ban bool) error {
	if err := a.ready(); err != nil {
		return err
	}
	kind, rawID, err := classifyChatID(chatID)
	if err != nil {
		return err
	}
	user, _, err := a.resolveUser(ctx, userID)
	if err != nil {
		return err
	}
	switch kind {
	case peerChannel:
		ch, _, err := a.resolveChannel(ctx, chatID)
		if err != nil {
			return err
		}
		participant := &tg.InputPeerUser{UserID: user.UserID, AccessHash: user.AccessHash}
		banRights := tg.ChatBannedRights{ViewMessages: true} // UntilDate 0 = forever
		if _, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
			return a.api.ChannelsEditBanned(ctx, &tg.ChannelsEditBannedRequest{
				Channel: ch, Participant: participant, BannedRights: banRights,
			})
		}); err != nil {
			return err
		}
		if !ban {
			// Kick-only: lift the ban again so they can rejoin.
			_, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
				return a.api.ChannelsEditBanned(ctx, &tg.ChannelsEditBannedRequest{
					Channel: ch, Participant: participant, BannedRights: tg.ChatBannedRights{},
				})
			})
			return err
		}
		return nil
	case peerChat:
		if ban {
			return errors.New("telegram: basic groups do not support banning; kick only, or migrate to supergroup")
		}
		_, err := withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
			return a.api.MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{
				ChatID: rawID,
				UserID: user,
			})
		})
		return err
	default:
		return errors.New("telegram: cannot kick from a private chat")
	}
}

// PinMessage pins a message (notifying members, Telegram default).
func (a *account) PinMessage(ctx context.Context, chatID int64, msgID int) error {
	if err := a.ready(); err != nil {
		return err
	}
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return err
	}
	_, err = withFloodRetry(ctx, realSleep, func() (tg.UpdatesClass, error) {
		return a.api.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
			Peer: peer, ID: msgID,
		})
	})
	return err
}

// SendPoll sends a single-choice, non-anonymous-off (Telegram default)
// poll with the given options (at least two).
func (a *account) SendPoll(ctx context.Context, chatID int64, question string, options []string) error {
	if err := a.ready(); err != nil {
		return err
	}
	if strings.TrimSpace(question) == "" {
		return errors.New("telegram: poll question is empty")
	}
	if len(options) < 2 {
		return errors.New("telegram: poll needs at least two options")
	}
	answers := make([]tg.PollAnswerClass, len(options))
	for i, opt := range options {
		answers[i] = &tg.PollAnswer{
			Text:   tg.TextWithEntities{Text: opt},
			Option: []byte{byte(i)},
		}
	}
	media := &tg.InputMediaPoll{Poll: tg.Poll{
		Question: tg.TextWithEntities{Text: question},
		Answers:  answers,
	}}
	return a.sendMedia(ctx, chatID, media, "")
}

// UpdateProfile updates profile fields; empty strings leave the field
// unchanged (clearing a field is not supported through this API).
func (a *account) UpdateProfile(ctx context.Context, firstName, lastName, bio string) error {
	if err := a.ready(); err != nil {
		return err
	}
	if firstName == "" && lastName == "" && bio == "" {
		return errors.New("telegram: nothing to update")
	}
	_, err := withFloodRetry(ctx, realSleep, func() (tg.UserClass, error) {
		req := &tg.AccountUpdateProfileRequest{}
		if firstName != "" {
			req.SetFirstName(firstName)
		}
		if lastName != "" {
			req.SetLastName(lastName)
		}
		if bio != "" {
			req.SetAbout(bio)
		}
		return a.api.AccountUpdateProfile(ctx, req)
	})
	return err
}

func (a *account) learnFromUpdates(u tg.UpdatesClass) {
	switch u := u.(type) {
	case *tg.Updates:
		a.peers.learnUsersChats(u.Users, u.Chats)
	case *tg.UpdatesCombined:
		a.peers.learnUsersChats(u.Users, u.Chats)
	}
}

func (a *account) enrichHistoryCache(hs []core.HistoryMessage) []core.HistoryMessage {
	if len(hs) == 0 || a.mgr == nil || strings.TrimSpace(a.mgr.DataDir) == "" {
		return hs
	}
	hasMedia := false
	for _, h := range hs {
		if h.Media != nil {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		return hs
	}
	cached := findCachedMediaMap(filepath.Join(a.mgr.DataDir, "media", a.cfg.AccountID))
	if len(cached) == 0 {
		return hs
	}
	for i := range hs {
		if hs[i].Media == nil || hs[i].ChatID == 0 || hs[i].MsgID == 0 {
			continue
		}
		key := fmt.Sprintf("%d_%d", hs[i].ChatID, hs[i].MsgID)
		if p, ok := cached[key]; ok {
			oldTag := core.FormatAttachmentTag(hs[i].ChatID, hs[i].MsgID, hs[i].Media)
			hs[i].Media.LocalPath = p
			newTag := core.FormatAttachmentTag(hs[i].ChatID, hs[i].MsgID, hs[i].Media)
			if oldTag != "" && strings.Contains(hs[i].Text, oldTag) {
				hs[i].Text = strings.Replace(hs[i].Text, oldTag, newTag, 1)
			} else {
				hs[i].Text = core.AppendAttachmentTag(hs[i].Text, newTag)
			}
		}
	}
	return hs
}
