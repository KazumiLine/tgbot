package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestPlainTextSelfUsernameMention(t *testing.T) {
	e := tg.Entities{Users: map[int64]*tg.User{9: {ID: 9, FirstName: "毛毛"}}, Chats: map[int64]*tg.Chat{100: {ID: 100}}}
	mk := func(text string) *tg.Message {
		return &tg.Message{ID: 1, PeerID: &tg.PeerChat{ChatID: 100}, FromID: &tg.PeerUser{UserID: 9}, Message: text}
	}
	cases := []struct {
		text, self string
		want       bool
	}{
		{"@og_yb 發一個詢問按鈕訊息給我", "og_yb", true},
		{"@OG_YB 發一個詢問按鈕訊息給我", "og_yb", true},
		{"請問 @og_yb", "OG_yb", true},
		{"@og_yb2 你好", "og_yb", false},
		{"@xog_yb 你好", "og_yb", false},
		{"mail a@og_yb", "og_yb", false},
		{"@kazumi_0801 你好", "og_yb", false},
		{"@og_yb 你好", "", false},
	}
	for _, c := range cases {
		in, ok := messageToIncomingWithSelf("a1", 0, 777, c.self, mk(c.text), e)
		if !ok {
			t.Fatalf("%q: not converted", c.text)
		}
		if in.Mentioned != c.want {
			t.Errorf("text=%q self=%q Mentioned=%v want %v", c.text, c.self, in.Mentioned, c.want)
		}
	}
}
