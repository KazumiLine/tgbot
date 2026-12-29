package telegram

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestAIBioText(t *testing.T) {
	cases := []struct {
		current string
		want    string
		changed bool
	}{
		{"", "AI 助理", true},
		{"   ", "AI 助理", true},
		{"你好，我是小明", "你好，我是小明 | AI 助理", true},
		{"AI 助理", "AI 助理", false},
		{"我是 AI 助理，有事留言", "我是 AI 助理，有事留言", false},
		{"人工智慧助手", "人工智慧助手", false},
		{"人工智能客服", "人工智能客服", false},
		{"Your assistant bot", "Your assistant bot", false},
		{"AI-powered helper", "AI-powered helper", false},
		{"hello world", "hello world | AI 助理", true},
	}
	for _, c := range cases {
		got, changed := AIBioText(c.current)
		if got != c.want || changed != c.changed {
			t.Errorf("AIBioText(%q) = %q, %v; want %q, %v", c.current, got, changed, c.want, c.changed)
		}
	}
}

func TestAIBioTextTruncatesKeepingMarker(t *testing.T) {
	long := strings.Repeat("這是一段很長的自我介紹。", 20) // 240 runes
	got, changed := AIBioText(long)
	if !changed {
		t.Fatal("long bio without marker should change")
	}
	if n := len([]rune(got)); n > maxBioRunes {
		t.Errorf("bio length %d runes exceeds limit %d: %q", n, maxBioRunes, got)
	}
	if !strings.HasSuffix(got, AIBioMarker) {
		t.Errorf("marker not preserved at end: %q", got)
	}
	if !strings.HasPrefix(got, "這是一段很長的自我介紹。") {
		t.Errorf("original text not preserved at start: %q", got)
	}
}

// fakeBridge records UpdateProfile calls; other methods are unused stubs.
type fakeBridge struct {
	updatedBio string
	calls      int
}

func (f *fakeBridge) AccountID() string { return "acct-1" }
func (f *fakeBridge) Connected() bool   { return true }
func (f *fakeBridge) DownloadMedia(context.Context, int64, int) (*core.DownloadedMedia, error) { return nil, nil }
func (f *fakeBridge) UpdateProfile(_ context.Context, _, _, bio string) error {
	f.calls++
	f.updatedBio = bio
	return nil
}
func (f *fakeBridge) SendText(context.Context, int64, string, int) (int, error) { return 0, nil }
func (f *fakeBridge) EditText(context.Context, int64, int, string) error        { return nil }
func (f *fakeBridge) DeleteMessages(context.Context, int64, []int) error        { return nil }
func (f *fakeBridge) React(context.Context, int64, int, string) error           { return nil }
func (f *fakeBridge) SendTyping(context.Context, int64) error                   { return nil }
func (f *fakeBridge) SendPhoto(context.Context, int64, string, string) error    { return nil }
func (f *fakeBridge) SendDocument(context.Context, int64, string, string) error { return nil }
func (f *fakeBridge) Dialogs(context.Context, int) ([]core.Dialog, error)       { return nil, nil }
func (f *fakeBridge) History(context.Context, int64, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) Search(context.Context, int64, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) GlobalSearch(context.Context, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) JoinChat(context.Context, string) error { return nil }
func (f *fakeBridge) LeaveChat(context.Context, int64) error { return nil }
func (f *fakeBridge) KickUser(context.Context, int64, int64, bool) error {
	return nil
}
func (f *fakeBridge) PinMessage(context.Context, int64, int) error { return nil }
func (f *fakeBridge) SendPoll(context.Context, int64, string, []string) error {
	return nil
}
func (f *fakeBridge) Stop() {}

func TestEnsureAIBio(t *testing.T) {
	ctx := context.Background()

	fb := &fakeBridge{}
	changed, err := EnsureAIBio(ctx, fb, "你好")
	if err != nil || !changed || fb.calls != 1 || fb.updatedBio != "你好 | AI 助理" {
		t.Errorf("unmarked bio: changed=%v err=%v calls=%d bio=%q", changed, err, fb.calls, fb.updatedBio)
	}

	fb = &fakeBridge{}
	changed, err = EnsureAIBio(ctx, fb, "AI 助理，隨時找我")
	if err != nil || changed || fb.calls != 0 {
		t.Errorf("marked bio should not update: changed=%v err=%v calls=%d", changed, err, fb.calls)
	}

	fb = &fakeBridge{}
	changed, err = EnsureAIBio(ctx, fb, "")
	if err != nil || !changed || fb.updatedBio != "AI 助理" {
		t.Errorf("empty bio: changed=%v err=%v bio=%q", changed, err, fb.updatedBio)
	}
}

func TestNotifyConnectedBioCheckAndCallback(t *testing.T) {
	// BioCheck=false must skip the bio path entirely (account has no api
	// client here, so touching it would panic) and still fire OnConnected.
	var gotID string
	var gotBridge core.Bridge
	m := NewManager(nil, nil)
	m.BioCheck = func(accountID string) bool { return false }
	m.OnConnected = func(accountID string, bridge core.Bridge) {
		gotID, gotBridge = accountID, bridge
	}
	a := &account{mgr: m, cfg: Config{AccountID: "acct-9"}}
	m.notifyConnected(context.Background(), a)
	if gotID != "acct-9" || gotBridge != core.Bridge(a) {
		t.Errorf("OnConnected got %q / %v", gotID, gotBridge)
	}
}

func TestStripAIBioMarker(t *testing.T) {
	cases := []struct {
		in, want string
		changed  bool
	}{
		{"AI 助理", "", true},
		{"你好，我是小明 | AI 助理", "你好，我是小明", true},
		{"你好", "你好", false},
		{"我是 AI 助理，有事留言", "我是 AI 助理，有事留言", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, changed := StripAIBioMarker(c.in)
		if got != c.want || changed != c.changed {
			t.Errorf("StripAIBioMarker(%q) = %q, %v; want %q, %v", c.in, got, changed, c.want, c.changed)
		}
	}
}
