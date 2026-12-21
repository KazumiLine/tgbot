package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestMentionAndReplyQuoteParsing(t *testing.T) {
	// Include a 4-byte UTF-8 / 2-code-unit UTF-16 emoji before @MyBot to test UTF-16 slicing.
	text := "👋 hi @MyBot check this"
	// "👋" = 2 UTF-16 units, " hi " = 4 UTF-16 units => offset 6, length 6 ("@MyBot")
	msg := &tg.Message{
		ID:      42,
		Date:    1700000000,
		PeerID:  &tg.PeerChat{ChatID: 100},
		FromID:  &tg.PeerUser{UserID: 9},
		Message: text,
		ReplyTo: &tg.MessageReplyHeader{
			ReplyToMsgID: 10,
			Quote:        true,
			QuoteText:    "quoted line",
		},
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityMention{Offset: 6, Length: 6},
		},
	}
	e := tg.Entities{
		Users: map[int64]*tg.User{9: {ID: 9, FirstName: "Alice"}},
		Chats: map[int64]*tg.Chat{100: {ID: 100, Title: "Dev"}},
	}

	in, ok := messageToIncomingWithSelf("a1", 0, 777, "mybot", msg, e)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !in.Mentioned {
		t.Fatal("expected Mentioned=true via case-insensitive @mention")
	}
	if in.Mentions != "@MyBot" {
		t.Fatalf("Mentions = %q, want @MyBot", in.Mentions)
	}
	if in.ReplyToID != 10 || in.ReplyQuote != "quoted line" {
		t.Fatalf("reply = (%d, %q), want (10, %q)", in.ReplyToID, in.ReplyQuote, "quoted line")
	}

	// Mention by user ID (MessageEntityMentionName)
	msg2 := &tg.Message{
		ID:      43,
		Date:    1700000001,
		PeerID:  &tg.PeerChat{ChatID: 100},
		FromID:  &tg.PeerUser{UserID: 9},
		Message: "hey Bot",
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityMentionName{Offset: 4, Length: 3, UserID: 777},
		},
	}
	in2, _ := messageToIncomingWithSelf("a1", 0, 777, "other", msg2, e)
	if !in2.Mentioned {
		t.Fatal("expected Mentioned=true via MessageEntityMentionName matching selfID")
	}

	// Non-matching mention
	in3, _ := messageToIncomingWithSelf("a1", 0, 888, "other", msg, e)
	if in3.Mentioned {
		t.Fatal("expected Mentioned=false for different selfID/username")
	}
}

func TestExtractImageMedia(t *testing.T) {
	photoMsg := &tg.Message{
		Media: &tg.MessageMediaPhoto{
			Photo: &tg.Photo{
				ID: 1, AccessHash: 2,
				Sizes: []tg.PhotoSizeClass{
					&tg.PhotoSize{Type: "m", Size: 1024},
					&tg.PhotoSizeProgressive{Type: "x", Sizes: []int{500, 4096}},
				},
			},
		},
	}
	info, ok := extractImageMedia(photoMsg)
	if !ok || info.mime != "image/jpeg" || info.ext != ".jpg" {
		t.Fatalf("photo extract = (%+v, %v), want jpeg", info, ok)
	}

	docPNG := &tg.Message{
		Media: &tg.MessageMediaDocument{
			Document: &tg.Document{ID: 3, AccessHash: 4, MimeType: "image/png", Size: 2048},
		},
	}
	info2, ok := extractImageMedia(docPNG)
	if !ok || info2.mime != "image/png" || info2.ext != ".png" {
		t.Fatalf("doc png extract = (%+v, %v), want png", info2, ok)
	}

	tooBig := &tg.Message{
		Media: &tg.MessageMediaDocument{
			Document: &tg.Document{ID: 5, AccessHash: 6, MimeType: "image/png", Size: maxIncomingImageBytes + 1},
		},
	}
	if _, ok := extractImageMedia(tooBig); ok {
		t.Fatal("expected oversized image to be rejected")
	}

	nonImg := &tg.Message{
		Media: &tg.MessageMediaDocument{
			Document: &tg.Document{ID: 7, AccessHash: 8, MimeType: "application/pdf", Size: 1024},
		},
	}
	if _, ok := extractImageMedia(nonImg); ok {
		t.Fatal("expected pdf document to be rejected")
	}
}
