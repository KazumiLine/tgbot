package pipeline

import (
	"context"
	"sync"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

// spyBridge records sends. Sends can come from background queue goroutines
// (debounce timers), so recorded fields are guarded by mu; tests read them
// through replyTos().
type spyBridge struct {
	mu          sync.Mutex
	sentReplyTo []int
	history     []core.HistoryMessage
	nextID      int
}

func (b *spyBridge) replyTos() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.sentReplyTo...)
}

func (b *spyBridge) AccountID() string { return "a1" }
func (b *spyBridge) Connected() bool   { return true }
func (b *spyBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sentReplyTo = append(b.sentReplyTo, replyTo)
	b.nextID++
	return 500 + b.nextID, nil
}
func (b *spyBridge) EditText(context.Context, int64, int, string) error              { return nil }
func (b *spyBridge) DeleteMessages(context.Context, int64, []int) error              { return nil }
func (b *spyBridge) React(context.Context, int64, int, string) error                 { return nil }
func (b *spyBridge) SendTyping(context.Context, int64) error                         { return nil }
func (b *spyBridge) SendPhoto(context.Context, int64, string, string) error          { return nil }
func (b *spyBridge) SendDocument(context.Context, int64, string, string) error       { return nil }
func (b *spyBridge) Dialogs(context.Context, int) ([]core.Dialog, error)             { return nil, nil }
func (b *spyBridge) History(context.Context, int64, int) ([]core.HistoryMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.history, nil
}
func (b *spyBridge) Search(context.Context, int64, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (b *spyBridge) GlobalSearch(context.Context, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (b *spyBridge) JoinChat(context.Context, string) error                 { return nil }
func (b *spyBridge) LeaveChat(context.Context, int64) error                 { return nil }
func (b *spyBridge) KickUser(context.Context, int64, int64, bool) error     { return nil }
func (b *spyBridge) PinMessage(context.Context, int64, int) error           { return nil }
func (b *spyBridge) SendPoll(context.Context, int64, string, []string) error { return nil }
func (b *spyBridge) DownloadMedia(context.Context, int64, int) (*core.DownloadedMedia, error) { return nil, nil }
func (b *spyBridge) UpdateProfile(context.Context, string, string, string) error { return nil }
func (b *spyBridge) Stop() {}

type spyRunner struct {
	runCalls      int
	generateCalls int
	lastHistory   []*agent.Message
}

func (r *spyRunner) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error) {
	r.runCalls++
	r.lastHistory = history
	return &agent.Result{Text: "ok"}, nil
}

func (r *spyRunner) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	r.generateCalls++
	return "ignore", nil
}

func TestDirectMentionAndReplyToBotBypassesJudgeAndSetsReplyTo(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := store.Now()
	_, _ = st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,model,created_at) VALUES('p1','m','openai','gpt-4o',?)`, now)
	_, _ = st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,enabled,created_at,updated_at)
		VALUES('a1','Bot','p',999,'p1',1,?,?)`, now, now)

	mem := memory.New(st)
	br := &spyBridge{}
	rn := &spyRunner{}
	svc := &Service{
		Store:     st,
		Memory:    mem,
		Runner:    rn,
		BridgeFor: func(string) (core.Bridge, bool) { return br, true },
	}
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}

	// 1. Mentioned in group -> bypasses Generate("ignore"), runs agent, sends with replyTo=101
	m1 := core.IncomingMessage{
		AccountID: "a1", ChatID: -1001, ChatType: "supergroup",
		SenderID: 42, SenderName: "Alice", Text: "@Bot status?",
		MsgID: 101, Mentioned: true, At: time.Now(),
	}
	_ = mem.RecordWithMeta(m1.AccountID, m1.ChatID, m1.ChatType, m1.SenderID, m1.SenderName, "user", m1.Text, m1.MsgID, 0, "", "", "")
	svc.process([]core.IncomingMessage{m1}, pol)
	if rn.generateCalls != 0 {
		t.Fatalf("expected utility judge to be bypassed on @mention, got %d calls", rn.generateCalls)
	}
	if rn.runCalls != 1 {
		t.Fatalf("expected 1 agent run, got %d", rn.runCalls)
	}
	if rt := br.replyTos(); len(rt) != 1 || rt[0] != 101 {
		t.Fatalf("sentReplyTo = %v, want [101]", rt)
	}

	// 2. Reply to bot's own sent message (501) -> also bypasses judge
	m2 := core.IncomingMessage{
		AccountID: "a1", ChatID: -1001, ChatType: "supergroup",
		SenderID: 42, SenderName: "Alice", Text: "follow up",
		MsgID: 102, ReplyToID: 501, At: time.Now(),
	}
	_ = mem.RecordWithMeta(m2.AccountID, m2.ChatID, m2.ChatType, m2.SenderID, m2.SenderName, "user", m2.Text, m2.MsgID, m2.ReplyToID, "", "", "")
	svc.process([]core.IncomingMessage{m2}, pol)
	if rn.generateCalls != 0 || rn.runCalls != 2 {
		t.Fatalf("expected reply-to-bot to bypass judge: generate=%d run=%d", rn.generateCalls, rn.runCalls)
	}
}

func TestReplyContextAndMultimodalHistory(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mem := memory.New(st)
	imgPath := filepath.Join(t.TempDir(), "pic.png")
	// Minimal PNG header bytes
	if err := os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 0o600); err != nil {
		t.Fatal(err)
	}

	br := &spyBridge{
		history: []core.HistoryMessage{
			{MsgID: 77, SenderName: "Bob", Text: "live telegram message"},
		},
	}
	svc := &Service{
		Store:     st,
		Memory:    mem,
		BridgeFor: func(string) (core.Bridge, bool) { return br, true },
	}
	acct := &Account{ID: "a1", Name: "Bot"}

	// Record a message replying to uncached msg 77, with an image attachment.
	_ = mem.RecordWithMeta("a1", -200, "group", 10, "Alice", "user", "look at this", 80, 77, "", imgPath, "image/png")

	hist := svc.buildHistoryCtx(context.Background(), acct, core.IncomingMessage{
		AccountID: "a1", ChatID: -200, ChatType: "group", MsgID: 80, Mentioned: true,
	})
	// The image message plus the volatile tail block (mention marker).
	if len(hist) != 2 {
		t.Fatalf("len(hist) = %d, want 2", len(hist))
	}
	if !strings.Contains(hist[1].Content, "[Mentioned you]") {
		t.Fatalf("mention marker missing from tail block: %q", hist[1].Content)
	}
	m := hist[0]
	if len(m.UserInputMultiContent) != 2 {
		t.Fatalf("expected 2 multimodal parts, got %d", len(m.UserInputMultiContent))
	}
	txt := m.UserInputMultiContent[0].Text
	if !strings.Contains(txt, `[Replying to Bob: "live telegram message"]`) {
		t.Fatalf("missing live reply context in %q", txt)
	}
	imgPart := m.UserInputMultiContent[1].Image
	if imgPart == nil || imgPart.Base64Data == nil || *imgPart.Base64Data == "" || imgPart.MIMEType != "image/png" {
		t.Fatalf("unexpected image part: %+v", imgPart)
	}
	if est := estimateContext("sys", hist); est < 1000 || est > 2000 {
		t.Fatalf("unexpected token estimate for image msg: %d", est)
	}
}
