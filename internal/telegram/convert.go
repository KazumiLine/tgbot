package telegram

import (
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

func userDisplayName(u *tg.User) string {
	if u == nil {
		return ""
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name != "" {
		return name
	}
	return u.Username
}

// senderUsernameOf returns the sender user's @username (without @), if any.
func senderUsernameOf(msg *tg.Message, e tg.Entities) string {
	if p, ok := msg.FromID.(*tg.PeerUser); ok {
		if u := e.Users[p.UserID]; u != nil {
			return u.Username
		}
	}
	return ""
}

// senderOf extracts the sender chat-ID-convention ID and display name.
// Channel posts report the channel itself as sender.
func senderOf(msg *tg.Message, e tg.Entities) (int64, string) {
	if msg.FromID != nil {
		switch p := msg.FromID.(type) {
		case *tg.PeerUser:
			return p.UserID, userDisplayName(e.Users[p.UserID])
		case *tg.PeerChannel:
			name := ""
			if ch := e.Channels[p.ChannelID]; ch != nil {
				name = ch.Title
			}
			return chatIDForChannel(p.ChannelID), name
		case *tg.PeerChat:
			name := ""
			if ch := e.Chats[p.ChatID]; ch != nil {
				name = ch.Title
			}
			return chatIDForChat(p.ChatID), name
		}
	}
	// Private chats often omit FromID: the peer is the sender (or us, if Out
	// is handled by the caller via IsOperator/self checks).
	if p, ok := msg.PeerID.(*tg.PeerUser); ok && !msg.Out {
		return p.UserID, userDisplayName(e.Users[p.UserID])
	}
	if msg.PostAuthor != "" {
		return 0, msg.PostAuthor
	}
	return 0, ""
}

// chatInfoOf resolves chat ID/type/title for a message peer.
func chatInfoOf(msg *tg.Message, e tg.Entities) (chatID int64, chatType, title string, ok bool) {
	chatID, ok = chatIDOfPeer(msg.PeerID)
	if !ok {
		return 0, "", "", false
	}
	switch p := msg.PeerID.(type) {
	case *tg.PeerUser:
		return chatID, "private", userDisplayName(e.Users[p.UserID]), true
	case *tg.PeerChat:
		if ch := e.Chats[p.ChatID]; ch != nil {
			title = ch.Title
		}
		return chatID, "group", title, true
	case *tg.PeerChannel:
		chatType = "channel"
		if ch := e.Channels[p.ChannelID]; ch != nil {
			title = ch.Title
			if ch.Megagroup || ch.Gigagroup {
				chatType = "supergroup"
			}
		}
		return chatID, chatType, title, true
	}
	return chatID, "", "", true
}

func replyInfo(msg *tg.Message) (int, string) {
	if h, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok {
		return h.ReplyToMsgID, strings.TrimSpace(h.QuoteText)
	}
	return 0, ""
}

// utf16Slice extracts a substring using Telegram's UTF-16 code unit offset and length.
func utf16Slice(s string, offset, length int) string {
	if offset < 0 || length <= 0 {
		return ""
	}
	u := utf16.Encode([]rune(s))
	if offset >= len(u) {
		return ""
	}
	end := offset + length
	if end > len(u) {
		end = len(u)
	}
	return string(utf16.Decode(u[offset:end]))
}

// extractMentions inspects msg.Mentioned and message entities against selfID/selfUsername.
func extractMentions(msg *tg.Message, e tg.Entities, selfID int64, selfUsername string) (bool, []string) {
	mentioned := msg.Mentioned
	selfUser := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(selfUsername), "@"))
	var mentions []string
	seen := map[string]bool{}
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			mentions = append(mentions, m)
		}
	}
	for _, ent := range msg.Entities {
		switch x := ent.(type) {
		case *tg.MessageEntityMention:
			raw := strings.TrimSpace(utf16Slice(msg.Message, x.Offset, x.Length))
			if raw != "" {
				add(raw)
				uname := strings.ToLower(strings.TrimPrefix(raw, "@"))
				if selfUser != "" && uname == selfUser {
					mentioned = true
				}
			}
		case *tg.MessageEntityMentionName:
			if selfID != 0 && x.UserID == selfID {
				mentioned = true
			}
			if u := e.Users[x.UserID]; u != nil {
				if u.Username != "" {
					add("@" + u.Username)
				} else if name := userDisplayName(u); name != "" {
					add(name)
				}
			} else if raw := strings.TrimSpace(utf16Slice(msg.Message, x.Offset, x.Length)); raw != "" {
				add(raw)
			}
		}
	}
	// Fallback: plain-text "@username" match (case-insensitive) in case
	// entities are missing or the username entity was not parsed.
	if !mentioned && selfUser != "" && containsUsernameMention(msg.Message, selfUser) {
		mentioned = true
	}
	return mentioned, mentions
}

// containsUsernameMention reports whether text contains "@selfUser" as a
// whole username token (Telegram usernames: letters, digits, underscore).
func containsUsernameMention(text, selfUser string) bool {
	lower := strings.ToLower(text)
	needle := "@" + selfUser
	for from := 0; ; {
		i := strings.Index(lower[from:], needle)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(needle)
		before := byte(' ')
		if i > 0 {
			before = lower[i-1]
		}
		isWord := func(c byte) bool {
			return c == '_' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		}
		if !isWord(before) && (end >= len(lower) || !isWord(lower[end])) {
			return true
		}
		from = i + 1
	}
}

// messageToIncoming normalizes a tg.Message. ok=false for peers we cannot
// classify.
func messageToIncoming(accountID string, operatorID int64, msg *tg.Message, e tg.Entities) (core.IncomingMessage, bool) {
	return messageToIncomingWithSelf(accountID, operatorID, 0, "", msg, e)
}

func messageToIncomingWithSelf(accountID string, operatorID, selfID int64, selfUsername string, msg *tg.Message, e tg.Entities) (core.IncomingMessage, bool) {
	chatID, chatType, title, ok := chatInfoOf(msg, e)
	if !ok {
		return core.IncomingMessage{}, false
	}
	senderID, senderName := senderOf(msg, e)
	replyID, replyQuote := replyInfo(msg)
	mentioned, mentions := extractMentions(msg, e, selfID, selfUsername)
	return core.IncomingMessage{
		AccountID:      accountID,
		ChatID:         chatID,
		ChatType:       chatType,
		ChatTitle:      title,
		SenderID:       senderID,
		SenderName:     senderName,
		SenderUsername: senderUsernameOf(msg, e),
		Text:           msg.Message,
		MsgID:          msg.ID,
		ReplyToID:      replyID,
		ReplyQuote:     replyQuote,
		Mentioned:      mentioned,
		Mentions:       strings.Join(mentions, ","),
		IsOperator:     operatorID != 0 && senderID == operatorID,
		At:             time.Unix(int64(msg.Date), 0).UTC(),
	}, true
}

func messageToHistory(msg *tg.Message, e tg.Entities) core.HistoryMessage {
	senderID, senderName := senderOf(msg, e)
	chatID, _ := chatIDOfPeer(msg.PeerID)
	att := extractMediaAttachment(msg)
	text := msg.Message
	if att != nil {
		text = core.AppendAttachmentTag(text, core.FormatAttachmentTag(chatID, msg.ID, att))
	}
	return core.HistoryMessage{
		ChatID:     chatID,
		MsgID:      msg.ID,
		SenderID:   senderID,
		SenderName: senderName,
		Text:       text,
		At:         time.Unix(int64(msg.Date), 0).UTC(),
		Outgoing:   msg.Out,
		Media:      att,
	}
}

// messagesClassToHistory converts a messages.getHistory/search result,
// learning peer hashes into cache. Order is as returned by Telegram
// (newest first). Service messages are skipped.
func messagesClassToHistory(res tg.MessagesMessagesClass, cache *peerCache) []core.HistoryMessage {
	var (
		msgs  []tg.MessageClass
		users []tg.UserClass
		chats []tg.ChatClass
	)
	switch r := res.(type) {
	case *tg.MessagesMessages:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesMessagesSlice:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesChannelMessages:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	default:
		return nil
	}
	e := tg.EntitiesFrom(users, chats)
	if cache != nil {
		cache.learnEntities(e)
	}
	out := make([]core.HistoryMessage, 0, len(msgs))
	for _, mc := range msgs {
		if msg, ok := mc.(*tg.Message); ok {
			out = append(out, messageToHistory(msg, e))
		}
	}
	return out
}

// dialogsPage is one messages.getDialogs page, converted.
type dialogsPage struct {
	dialogs     []core.Dialog
	lastPeer    tg.InputPeerClass // for pagination offset, nil if empty
	lastTopID   int
	lastTopDate int
	rawCount    int
}

func dialogsClassToPage(res tg.MessagesDialogsClass, cache *peerCache) dialogsPage {
	var (
		dlgs  []tg.DialogClass
		msgs  []tg.MessageClass
		users []tg.UserClass
		chats []tg.ChatClass
	)
	switch r := res.(type) {
	case *tg.MessagesDialogs:
		dlgs, msgs, users, chats = r.Dialogs, r.Messages, r.Users, r.Chats
	case *tg.MessagesDialogsSlice:
		dlgs, msgs, users, chats = r.Dialogs, r.Messages, r.Users, r.Chats
	default: // MessagesDialogsNotModified
		return dialogsPage{}
	}
	e := tg.EntitiesFrom(users, chats)
	if cache != nil {
		cache.learnEntities(e)
	}
	topText := make(map[int64]string) // chatID -> last message text
	topDate := make(map[int64]int)
	for _, mc := range msgs {
		msg, ok := mc.(*tg.Message)
		if !ok {
			continue
		}
		if chatID, ok := chatIDOfPeer(msg.PeerID); ok {
			if _, seen := topText[chatID]; !seen {
				topText[chatID] = msg.Message
				topDate[chatID] = msg.Date
			}
		}
	}
	page := dialogsPage{rawCount: len(dlgs)}
	for _, dc := range dlgs {
		d, ok := dc.(*tg.Dialog)
		if !ok {
			continue
		}
		chatID, ok := chatIDOfPeer(d.Peer)
		if !ok {
			continue
		}
		// Reuse chatInfoOf via a synthetic message for type/title.
		_, chatType, title, _ := chatInfoOf(&tg.Message{PeerID: d.Peer}, e)
		if title == "" && cache != nil {
			if info, ok := cache.get(chatID); ok {
				title, chatType = info.title, info.chatType
			}
		}
		page.dialogs = append(page.dialogs, core.Dialog{
			ChatID:   chatID,
			ChatType: chatType,
			Title:    title,
			Unread:   d.UnreadCount,
			LastText: topText[chatID],
		})
		page.lastTopID = d.TopMessage
		page.lastTopDate = topDate[chatID]
		if cache != nil {
			if info, ok := cache.get(chatID); ok {
				if peer, err := info.inputPeer(); err == nil {
					page.lastPeer = peer
				}
			}
		}
	}
	return page
}

// extractSentMsgID pulls the new message ID out of a send result, 0 if the
// result carries none we recognize.
func extractSentMsgID(u tg.UpdatesClass) int {
	switch u := u.(type) {
	case *tg.UpdateShortSentMessage:
		return u.ID
	case *tg.Updates:
		return extractFromUpdates(u.Updates)
	case *tg.UpdatesCombined:
		return extractFromUpdates(u.Updates)
	case *tg.UpdateShort:
		return extractFromUpdates([]tg.UpdateClass{u.Update})
	default:
		return 0
	}
}

func extractFromUpdates(upds []tg.UpdateClass) int {
	for _, upd := range upds {
		switch upd := upd.(type) {
		case *tg.UpdateNewMessage:
			if msg, ok := upd.Message.(*tg.Message); ok {
				return msg.ID
			}
		case *tg.UpdateNewChannelMessage:
			if msg, ok := upd.Message.(*tg.Message); ok {
				return msg.ID
			}
		case *tg.UpdateMessageID:
			return upd.ID
		}
	}
	return 0
}
