package telegram

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

func TestChatIDConvention(t *testing.T) {
	cases := []struct {
		chatID int64
		kind   peerKind
		rawID  int64
	}{
		{12345, peerUser, 12345},
		{-678, peerChat, 678},
		{chatIDForChannel(123), peerChannel, 123},
		{-1001234567890, peerChannel, 1234567890},
	}
	for _, c := range cases {
		kind, raw, err := classifyChatID(c.chatID)
		if err != nil || kind != c.kind || raw != c.rawID {
			t.Errorf("classifyChatID(%d) = %v,%d,%v want %v,%d", c.chatID, kind, raw, err, c.kind, c.rawID)
		}
	}
	for _, bad := range []int64{0, -channelIDOffset} {
		if _, _, err := classifyChatID(bad); err == nil {
			t.Errorf("classifyChatID(%d) should fail", bad)
		}
	}
	// Round trip via tg peers.
	if id, ok := chatIDOfPeer(&tg.PeerChannel{ChannelID: 42}); !ok || id != -1000000000042 {
		t.Errorf("channel peer id = %d,%v", id, ok)
	}
	if id, ok := chatIDOfPeer(&tg.PeerChat{ChatID: 42}); !ok || id != -42 {
		t.Errorf("chat peer id = %d,%v", id, ok)
	}
}

func TestPeerCacheAndResolve(t *testing.T) {
	a := &account{peers: newPeerCache()}
	ctx := context.Background()

	// Basic group resolves with no cache (api is nil, so no refresh attempt
	// is needed on this path).
	peer, info, err := a.resolvePeer(ctx, -555)
	if err != nil {
		t.Fatalf("basic group resolve: %v", err)
	}
	if p, ok := peer.(*tg.InputPeerChat); !ok || p.ChatID != 555 || info.chatType != "group" {
		t.Fatalf("basic group peer = %#v info=%+v", peer, info)
	}

	// Unknown user: explicit error mentioning access hash. (Dialogs refresh
	// fails because api is nil, then resolve must still error clearly.)
	if _, _, err := a.resolvePeer(ctx, 999); err == nil {
		t.Fatal("unknown user should not resolve")
	}

	// After learning from entities it resolves with the hash.
	a.peers.learnEntities(tg.Entities{
		Users:    map[int64]*tg.User{999: {ID: 999, AccessHash: 77, FirstName: "Op"}},
		Channels: map[int64]*tg.Channel{42: {ID: 42, AccessHash: 88, Title: "Grp", Megagroup: true}},
	})
	peer, info, err = a.resolvePeer(ctx, 999)
	if err != nil {
		t.Fatalf("known user resolve: %v", err)
	}
	if p, ok := peer.(*tg.InputPeerUser); !ok || p.AccessHash != 77 || info.title != "Op" {
		t.Fatalf("user peer = %#v info=%+v", peer, info)
	}
	ch, info, err := a.resolveChannel(ctx, chatIDForChannel(42))
	if err != nil || ch.AccessHash != 88 || info.chatType != "supergroup" {
		t.Fatalf("channel resolve = %#v %+v %v", ch, info, err)
	}

	// Cache never downgrades a known hash.
	a.peers.put(peerInfo{chatID: 999, kind: peerUser, rawID: 999})
	if info, _ := a.peers.get(999); !info.hasHash || info.accessHash != 77 {
		t.Fatalf("hash downgraded: %+v", info)
	}
}

func TestTokenBucket(t *testing.T) {
	b := newTokenBucket(2, time.Second)
	now := time.Now()
	b.now = func() time.Time { return now }
	b.last = now

	if _, ok := b.reserve(); !ok {
		t.Fatal("first token")
	}
	if _, ok := b.reserve(); !ok {
		t.Fatal("second token")
	}
	wait, ok := b.reserve()
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("third should wait ~1s, got %v ok=%v", wait, ok)
	}
	now = now.Add(500 * time.Millisecond)
	wait, ok = b.reserve()
	if ok || wait > 600*time.Millisecond {
		t.Fatalf("after 0.5s wait should be ~0.5s, got %v ok=%v", wait, ok)
	}
	now = now.Add(600 * time.Millisecond)
	if _, ok := b.reserve(); !ok {
		t.Fatal("token should refill after 1.1s total")
	}
	// Long idle caps at capacity.
	now = now.Add(time.Hour)
	if _, ok := b.reserve(); !ok {
		t.Fatal("cap refill 1")
	}
	if _, ok := b.reserve(); !ok {
		t.Fatal("cap refill 2")
	}
	if _, ok := b.reserve(); ok {
		t.Fatal("bucket must cap at capacity")
	}
}

func TestChatLimiterWaitCtx(t *testing.T) {
	l := newChatLimiter(1, time.Hour)
	ctx := context.Background()
	if err := l.wait(ctx, 1); err != nil {
		t.Fatal(err)
	}
	// Different chat has its own bucket.
	if err := l.wait(ctx, 2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.wait(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}

func TestParseFloodWait(t *testing.T) {
	if d, ok := parseFloodWait(errors.New("rpc error code 420: FLOOD_WAIT_17")); !ok || d != 17*time.Second {
		t.Fatalf("plain: %v %v", d, ok)
	}
	if d, ok := parseFloodWait(fmt.Errorf("wrap: %w", errors.New("FLOOD_PREMIUM_WAIT_3"))); !ok || d != 3*time.Second {
		t.Fatalf("premium: %v %v", d, ok)
	}
	if _, ok := parseFloodWait(errors.New("PHONE_CODE_INVALID")); ok {
		t.Fatal("non-flood parsed as flood")
	}
	if _, ok := parseFloodWait(nil); ok {
		t.Fatal("nil parsed as flood")
	}
}

func TestWithFloodRetry(t *testing.T) {
	var slept []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	calls := 0
	v, err := withFloodRetry(context.Background(), sleep, func() (string, error) {
		calls++
		if calls < 3 {
			return "", errors.New("FLOOD_WAIT_2")
		}
		return "ok", nil
	})
	if err != nil || v != "ok" || calls != 3 || len(slept) != 2 {
		t.Fatalf("v=%q err=%v calls=%d slept=%v", v, err, calls, slept)
	}
	if slept[0] != 2*time.Second+250*time.Millisecond {
		t.Fatalf("sleep = %v", slept[0])
	}

	// Non-flood errors pass through immediately.
	calls = 0
	_, err = withFloodRetry(context.Background(), sleep, func() (string, error) {
		calls++
		return "", errors.New("boom")
	})
	if err == nil || calls != 1 {
		t.Fatalf("non-flood: err=%v calls=%d", err, calls)
	}

	// Huge waits surface instead of blocking.
	_, err = withFloodRetry(context.Background(), sleep, func() (string, error) {
		return "", errors.New("FLOOD_WAIT_3600")
	})
	if err == nil {
		t.Fatal("huge flood wait should error")
	}

	// Retries exhausted.
	calls = 0
	_, err = withFloodRetry(context.Background(), sleep, func() (string, error) {
		calls++
		return "", errors.New("FLOOD_WAIT_1")
	})
	if err == nil || calls != maxFloodRetries+1 {
		t.Fatalf("exhausted: err=%v calls=%d", err, calls)
	}
}

func TestMessageConversion(t *testing.T) {
	e := tg.Entities{
		Users: map[int64]*tg.User{
			111: {ID: 111, FirstName: "Op", LastName: "Erator"},
			222: {ID: 222, FirstName: "Mem", Username: "mem"},
		},
		Channels: map[int64]*tg.Channel{
			42: {ID: 42, Title: "Super", Megagroup: true},
			43: {ID: 43, Title: "Chan", Broadcast: true},
		},
		Chats: map[int64]*tg.Chat{7: {ID: 7, Title: "Basic"}},
	}
	reply := &tg.MessageReplyHeader{ReplyToMsgID: 5}

	// Supergroup message from operator.
	msg := &tg.Message{
		ID: 9, PeerID: &tg.PeerChannel{ChannelID: 42},
		FromID: &tg.PeerUser{UserID: 111}, Message: "hi", Date: 1700000000,
		ReplyTo: reply,
	}
	in, ok := messageToIncoming("acc", 111, msg, e)
	if !ok {
		t.Fatal("not converted")
	}
	want := core.IncomingMessage{
		AccountID: "acc", ChatID: chatIDForChannel(42), ChatType: "supergroup",
		ChatTitle: "Super", SenderID: 111, SenderName: "Op Erator",
		Text: "hi", MsgID: 9, ReplyToID: 5, IsOperator: true,
		At: time.Unix(1700000000, 0).UTC(),
	}
	if in != want {
		t.Fatalf("got %+v\nwant %+v", in, want)
	}

	// Private chat without FromID: peer is sender, not operator.
	msg = &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 222}, Message: "yo", Date: 1700000000}
	in, _ = messageToIncoming("acc", 111, msg, e)
	if in.ChatID != 222 || in.ChatType != "private" || in.SenderID != 222 || in.IsOperator {
		t.Fatalf("private: %+v", in)
	}

	// Channel post: sender is the channel.
	msg = &tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: 43}, FromID: &tg.PeerChannel{ChannelID: 43}, Message: "post", Date: 1700000000}
	in, _ = messageToIncoming("acc", 111, msg, e)
	if in.ChatType != "channel" || in.SenderID != chatIDForChannel(43) || in.SenderName != "Chan" {
		t.Fatalf("channel post: %+v", in)
	}

	// Basic group.
	msg = &tg.Message{ID: 3, PeerID: &tg.PeerChat{ChatID: 7}, FromID: &tg.PeerUser{UserID: 222}, Message: "g", Date: 1700000000}
	in, _ = messageToIncoming("acc", 0, msg, e)
	if in.ChatID != -7 || in.ChatType != "group" || in.ChatTitle != "Basic" || in.IsOperator {
		t.Fatalf("basic group: %+v", in)
	}

	// History conversion keeps outgoing flag.
	h := messageToHistory(&tg.Message{ID: 4, PeerID: &tg.PeerUser{UserID: 222}, Message: "out", Date: 1700000000, Out: true}, e)
	if !h.Outgoing || h.MsgID != 4 || h.Text != "out" {
		t.Fatalf("history: %+v", h)
	}
}

func TestDialogsAndHistoryConversion(t *testing.T) {
	cache := newPeerCache()
	res := &tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 111}, TopMessage: 10, UnreadCount: 3},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 42}, TopMessage: 20, UnreadCount: 0},
		},
		Messages: []tg.MessageClass{
			&tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 111}, Message: "last dm", Date: 100},
			&tg.Message{ID: 20, PeerID: &tg.PeerChannel{ChannelID: 42}, Message: "last grp", Date: 200},
		},
		Users: []tg.UserClass{&tg.User{ID: 111, AccessHash: 5, FirstName: "Op"}},
		Chats: []tg.ChatClass{&tg.Channel{ID: 42, AccessHash: 6, Title: "Super", Megagroup: true}},
	}
	page := dialogsClassToPage(res, cache)
	if len(page.dialogs) != 2 {
		t.Fatalf("dialogs: %+v", page.dialogs)
	}
	d := page.dialogs[0]
	if d.ChatID != 111 || d.ChatType != "private" || d.Title != "Op" || d.Unread != 3 || d.LastText != "last dm" {
		t.Fatalf("dm dialog: %+v", d)
	}
	d = page.dialogs[1]
	if d.ChatID != chatIDForChannel(42) || d.ChatType != "supergroup" || d.LastText != "last grp" {
		t.Fatalf("grp dialog: %+v", d)
	}
	if page.lastPeer == nil || page.lastTopID != 20 || page.lastTopDate != 200 {
		t.Fatalf("pagination offset: %+v", page)
	}
	// Hashes learned.
	if info, ok := cache.get(111); !ok || info.accessHash != 5 {
		t.Fatalf("user hash not learned: %+v", info)
	}

	hist := messagesClassToHistory(&tg.MessagesChannelMessages{
		Messages: []tg.MessageClass{
			&tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: 42}, FromID: &tg.PeerUser{UserID: 111}, Message: "b", Date: 200},
			&tg.MessageService{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 42}, Date: 100},
		},
		Users: []tg.UserClass{&tg.User{ID: 111, AccessHash: 5, FirstName: "Op"}},
	}, cache)
	if len(hist) != 1 || hist[0].Text != "b" || hist[0].SenderName != "Op" {
		t.Fatalf("history: %+v", hist)
	}
}

func TestExtractSentMsgID(t *testing.T) {
	if id := extractSentMsgID(&tg.UpdateShortSentMessage{ID: 33}); id != 33 {
		t.Fatalf("short sent: %d", id)
	}
	upd := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 44}},
	}}
	if id := extractSentMsgID(upd); id != 44 {
		t.Fatalf("updates: %d", id)
	}
	if id := extractSentMsgID(&tg.Updates{}); id != 0 {
		t.Fatalf("empty: %d", id)
	}
}

func TestParseJoinLink(t *testing.T) {
	cases := []struct {
		in, hash, user string
		wantErr        bool
	}{
		{"https://t.me/+AbC123", "AbC123", "", false},
		{"t.me/joinchat/AbC123", "AbC123", "", false},
		{"https://t.me/somegroup", "", "somegroup", false},
		{"@somegroup", "", "somegroup", false},
		{"somegroup", "", "somegroup", false},
		{"https://t.me/somegroup/123", "", "somegroup", false},
		{"https://t.me/c/123456/7", "", "", true},
		{"", "", "", true},
	}
	for _, c := range cases {
		hash, user, err := parseJoinLink(c.in)
		if (err != nil) != c.wantErr || hash != c.hash || user != c.user {
			t.Errorf("parseJoinLink(%q) = %q,%q,%v want %q,%q,err=%v", c.in, hash, user, err, c.hash, c.user, c.wantErr)
		}
	}
}

func TestLoginStateMachine(t *testing.T) {
	m := NewManager(nil, nil)
	if st := m.LoginState("nope"); st.Stage != "idle" {
		t.Fatalf("unknown account stage: %+v", st)
	}
	// Submitting code/2FA in idle stage is rejected.
	if err := m.LoginCode(context.Background(), "a", "12345"); err == nil {
		t.Fatal("LoginCode in idle should fail")
	}
	if err := m.Login2FA(context.Background(), "a", "pw"); err == nil {
		t.Fatal("Login2FA in idle should fail")
	}
	// Validation errors.
	if err := m.LoginQR(context.Background(), "", 1, "h"); err == nil {
		t.Fatal("LoginQR empty account")
	}
	if err := m.LoginPhone(context.Background(), "a", 1, "h", " "); err == nil {
		t.Fatal("LoginPhone empty phone")
	}
	if err := m.Start(context.Background(), Config{AccountID: "a", APIID: 1, APIHash: "h"}); err == nil {
		t.Fatal("Start without session should fail")
	}

	// Simulate wizard transitions + LoginCode outcome waiting.
	ls := m.loginFor("a")
	ls.setState(func(s *core.LoginState) { *s = core.LoginState{Stage: "waiting_code", Phone: "+886900000000"} })
	go func() {
		code := <-ls.codeCh
		if code != "12345" {
			t.Errorf("code = %q", code)
		}
		ls.setState(func(s *core.LoginState) { s.Stage = "waiting_2fa" })
	}()
	if err := m.LoginCode(context.Background(), "a", "12345"); err != nil {
		t.Fatalf("LoginCode to 2fa: %v", err)
	}
	if st := m.LoginState("a"); st.Stage != "waiting_2fa" {
		t.Fatalf("stage: %+v", st)
	}
	go func() {
		<-ls.pwCh
		ls.setState(func(s *core.LoginState) {
			s.Stage = "done"
			s.UserID = 111
		})
	}()
	if err := m.Login2FA(context.Background(), "a", "secret"); err != nil {
		t.Fatalf("Login2FA: %v", err)
	}
	if st := m.LoginState("a"); st.Stage != "done" || st.UserID != 111 {
		t.Fatalf("done state: %+v", st)
	}

	// Wrong code: stays waiting_code, LoginCode returns the error.
	ls.setState(func(s *core.LoginState) { *s = core.LoginState{Stage: "waiting_code"} })
	go func() {
		<-ls.codeCh
		ls.setState(func(s *core.LoginState) { s.Error = "invalid code" })
	}()
	if err := m.LoginCode(context.Background(), "a", "00000"); err == nil {
		t.Fatal("wrong code should error")
	}
	if st := m.LoginState("a"); st.Stage != "waiting_code" || st.Error != "invalid code" {
		t.Fatalf("after wrong code: %+v", st)
	}
}

func TestSessionStorage(t *testing.T) {
	var saved [][]byte
	fail := false
	s := &sessionStorage{
		accountID: "a",
		save: func(id string, blob []byte) error {
			if fail {
				return errors.New("disk full")
			}
			saved = append(saved, append([]byte(nil), blob...))
			return nil
		},
	}
	if _, err := s.LoadSession(context.Background()); err == nil {
		t.Fatal("empty load should error (ErrNotFound)")
	}
	if err := s.StoreSession(context.Background(), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	// Unchanged blob is not re-saved.
	if err := s.StoreSession(context.Background(), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 {
		t.Fatalf("saved %d times", len(saved))
	}
	// Save failure is swallowed but retried on next store, even unchanged.
	fail = true
	if err := s.StoreSession(context.Background(), []byte("v2")); err != nil {
		t.Fatalf("save failure must not propagate: %v", err)
	}
	fail = false
	if err := s.StoreSession(context.Background(), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || string(saved[1]) != "v2" {
		t.Fatalf("retry save: %q", saved)
	}
	if blob, err := s.LoadSession(context.Background()); err != nil || string(blob) != "v2" {
		t.Fatalf("load: %q %v", blob, err)
	}
}

func TestBridgeNotConnected(t *testing.T) {
	a := &account{cfg: Config{AccountID: "a"}, peers: newPeerCache(), limiter: newChatLimiter(1, time.Second)}
	ctx := context.Background()
	if a.Connected() || a.AccountID() != "a" {
		t.Fatal("identity")
	}
	if _, err := a.SendText(ctx, 1, "hi", 0); !errors.Is(err, errNotConnected) {
		t.Fatalf("SendText: %v", err)
	}
	if _, err := a.Dialogs(ctx, 10); !errors.Is(err, errNotConnected) {
		t.Fatalf("Dialogs: %v", err)
	}
	if err := a.SendPoll(ctx, -1, "q", []string{"only"}); err == nil {
		t.Fatal("poll validation/connectivity")
	}
	// Manager with no accounts.
	m := NewManager(nil, nil)
	if _, ok := m.Bridge("x"); ok {
		t.Fatal("bridge should not exist")
	}
	m.Stop("x") // no-op, must not panic
}
