// Package telegram implements the MTProto bridge (core.Bridge) on top of
// github.com/gotd/td, plus the admin-driven login wizard (QR / phone code /
// 2FA) as a state machine the backend polls via Manager.LoginState.
//
// Chat ID convention (Bot API style, used everywhere in this package):
//
//	chatID > 0              private chat, chatID is the user ID
//	chatID < -1_000_000_000_000
//	                        supergroup/channel, raw channel ID is
//	                        -chatID - 1_000_000_000_000 (e.g. channel 123
//	                        becomes -1000000000123)
//	-1_000_000_000_000 < chatID < 0
//	                        basic group, raw chat ID is -chatID
//
// User and channel peers need an access hash to address. Hashes are learned
// from dialogs, history/search results and update entities into a per-account
// cache; resolving an unknown user/channel triggers one dialogs refresh and
// then fails with an explicit error if still unknown. Basic groups need no
// hash and always resolve.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

// Config describes one Telegram account to run.
type Config struct {
	AccountID      string
	APIID          int
	APIHash        string
	Session        []byte // gotd session blob previously handed to saveSession
	OperatorUserID int64  // sender ID treated as operator; 0 disables
}

// Handler receives normalized incoming messages. It is called from update
// goroutines and must not block for long; queue internally if needed.
type Handler func(msg core.IncomingMessage)

// SetEditHandler registers the receiver of Telegram message-edit updates
// (UpdateEditMessage / UpdateEditChannelMessage). Set before Start.
func (m *Manager) SetEditHandler(h Handler) { m.onEdit = h }

// Manager owns all running accounts and login wizards.
type Manager struct {
	onMessage   Handler
	onEdit      Handler
	saveSession func(accountID string, session []byte) error

	// BioCheck reports whether the AI bio marker should be ensured for
	// an account (accounts.auto_bio). Injected by main, which owns the
	// store; nil means always ensure (the DB default). Set before Start.
	BioCheck func(accountID string) bool
	// OnConnected, if set, is called in its own goroutine after an
	// account connects (login or Start) and the bio check has run.
	// Set before Start.
	OnConnected func(accountID string, bridge core.Bridge)
	// DataDir is the platform data directory; incoming media is saved
	// under <DataDir>/media/<accountID>/. Set before Start.
	DataDir string

	mu       sync.Mutex
	accounts map[string]*account
	logins   map[string]*loginSession
}

// NewManager creates a Manager. saveSession is called whenever an account's
// MTProto session blob changes (including right after login); it must persist
// the blob so Start can resume the account later. Either callback may be nil.
func NewManager(onMessage Handler, saveSession func(accountID string, session []byte) error) *Manager {
	return &Manager{
		onMessage:   onMessage,
		saveSession: saveSession,
		accounts:    make(map[string]*account),
		logins:      make(map[string]*loginSession),
	}
}

// Start connects an account from a previously saved session and runs it in
// the background, forwarding new messages to the Handler. It blocks until the
// account is connected and authorized (or ctx expires / 90s pass). Starting an
// account that is already running replaces the old connection.
func (m *Manager) Start(ctx context.Context, cfg Config) error {
	if cfg.AccountID == "" {
		return errors.New("telegram: AccountID is required")
	}
	if cfg.APIID == 0 || cfg.APIHash == "" {
		return errors.New("telegram: APIID and APIHash are required")
	}
	if len(cfg.Session) == 0 {
		return errors.New("telegram: no session for account " + cfg.AccountID + "; run the login wizard first")
	}
	_, err := m.startAccount(ctx, cfg, true, func(ctx context.Context, a *account) error {
		st, err := a.client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("check auth status: %w", err)
		}
		if !st.Authorized {
			return errors.New("telegram: saved session is not authorized; run the login wizard again")
		}
		a.setSelf(st.User)
		return nil
	})
	return err
}

// Stop disconnects an account (no-op if not running). Login state is kept.
func (m *Manager) Stop(accountID string) {
	m.mu.Lock()
	a := m.accounts[accountID]
	delete(m.accounts, accountID)
	if ls := m.logins[accountID]; ls != nil && ls.account == a {
		ls.account = nil
	}
	m.mu.Unlock()
	if a != nil {
		a.stop()
	}
}

// Bridge returns the running bridge for an account, if any. The bridge may
// still be connecting; check Connected.
func (m *Manager) Bridge(accountID string) (core.Bridge, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.accounts[accountID]
	if !ok {
		return nil, false
	}
	return a, true
}

// startAccount builds the client, registers the account and runs it in the
// background. setup runs inside client.Run after connecting (auth check or
// login flow); once it succeeds the updates manager takes over until ctx is
// cancelled. startAccount blocks until setup succeeded or the run failed.
func (m *Manager) startAccount(ctx context.Context, cfg Config, waitReady bool, setup func(ctx context.Context, a *account) error) (*account, error) {
	m.Stop(cfg.AccountID)

	storage := &sessionStorage{
		accountID: cfg.AccountID,
		data:      append([]byte(nil), cfg.Session...),
		persisted: len(cfg.Session) > 0,
		save:      m.saveSession,
	}
	a := &account{
		mgr:     m,
		cfg:     cfg,
		storage: storage,
		peers:   newPeerCache(),
		limiter: newChatLimiter(defaultBurst, defaultRefill),
		done:    make(chan struct{}),
	}
	dispatcher := tg.NewUpdateDispatcher()
	a.dispatcher = dispatcher
	a.updMgr = updates.New(updates.Config{Handler: dispatcher})
	a.client = telegram.NewClient(cfg.APIID, cfg.APIHash, telegram.Options{
		SessionStorage: storage,
		UpdateHandler:  a.updMgr,
	})
	a.api = a.client.API()
	dispatcher.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		a.handleMessage(e, u.Message)
		return nil
	})
	dispatcher.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		a.handleMessage(e, u.Message)
		return nil
	})
	dispatcher.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		a.handleEdit(e, u.Message)
		return nil
	})
	dispatcher.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		a.handleEdit(e, u.Message)
		return nil
	})

	runCtx, cancel := context.WithCancel(ctx)
	a.cancel = cancel

	m.mu.Lock()
	m.accounts[cfg.AccountID] = a
	m.mu.Unlock()

	ready := make(chan error, 1)
	go func() {
		defer close(a.done)
		err := a.client.Run(runCtx, func(ctx context.Context) error {
			if err := setup(ctx, a); err != nil {
				ready <- err
				return err
			}
			if a.selfID.Load() == 0 {
				self, err := a.client.Self(ctx)
				if err != nil {
					ready <- err
					return fmt.Errorf("get self: %w", err)
				}
				a.setSelf(self)
			}
			a.connected.Store(true)
			ready <- nil
			// Post-connect hooks (AI bio marker, OnConnected) run off
			// the updates path; failures there never tear down the
			// connection.
			go m.notifyConnected(ctx, a)
			// Warm the peer/access-hash cache; failures are non-fatal,
			// resolvePeer retries a refresh on demand.
			go func() { _, _ = a.Dialogs(ctx, 200) }()
			return a.updMgr.Run(ctx, a.api, a.selfID.Load(), updates.AuthOptions{Forget: true})
		})
		a.connected.Store(false)
		if err != nil && runCtx.Err() == nil {
			a.runErr.Store(err)
		}
		m.mu.Lock()
		if m.accounts[cfg.AccountID] == a {
			delete(m.accounts, cfg.AccountID)
		}
		m.mu.Unlock()
	}()

	if !waitReady {
		// Login flows may block in setup for minutes waiting on the user;
		// progress is reported through the login state machine instead.
		return a, nil
	}
	select {
	case err := <-ready:
		if err != nil {
			cancel()
			return nil, err
		}
		return a, nil
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	case <-time.After(90 * time.Second):
		cancel()
		return nil, errors.New("telegram: timed out connecting account " + cfg.AccountID)
	}
}

// startAccountAsync is startAccount for login wizards whose setup blocks on
// user input: it returns as soon as the background run is launched.
func (m *Manager) startAccountAsync(ctx context.Context, cfg Config, setup func(ctx context.Context, a *account) error) (*account, error) {
	return m.startAccount(ctx, cfg, false, setup)
}

// account is one running Telegram client; it implements core.Bridge.
type account struct {
	mgr        *Manager
	cfg        Config
	client     *telegram.Client
	api        *tg.Client
	updMgr     *updates.Manager
	dispatcher tg.UpdateDispatcher
	storage    *sessionStorage
	peers      *peerCache
	limiter    *chatLimiter

	cancel       context.CancelFunc
	done         chan struct{}
	connected    atomic.Bool
	selfID       atomic.Int64
	selfUsername atomic.Value // string
	runErr       atomic.Value // error
}

var _ core.Bridge = (*account)(nil)

func (a *account) AccountID() string { return a.cfg.AccountID }
func (a *account) Connected() bool   { return a.connected.Load() }

// Stop disconnects this account.
func (a *account) Stop() { a.mgr.Stop(a.cfg.AccountID) }

func (a *account) stop() {
	a.connected.Store(false)
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *account) setSelf(u *tg.User) {
	if u != nil && u.ID != 0 {
		a.selfID.Store(u.ID)
		if u.Username != "" {
			a.selfUsername.Store(u.Username)
		}
		a.peers.learnUser(u)
	}
}

func (a *account) handleMessage(e tg.Entities, msgClass tg.MessageClass) {
	a.peers.learnEntities(e)
	msg, ok := msgClass.(*tg.Message)
	if !ok {
		return // service messages etc. are not forwarded
	}
	selfUsername, _ := a.selfUsername.Load().(string)
	in, ok := messageToIncomingWithSelf(a.cfg.AccountID, a.cfg.OperatorUserID, a.selfID.Load(), selfUsername, msg, e)
	if !ok {
		return
	}
	// Skip echoes of our own sends (would loop the agent), unless the
	// operator is this very account (self-chat commands).
	if msg.Out && !in.IsOperator {
		return
	}
	if a.mgr.onMessage == nil {
		return
	}
	if img, hasImg := extractImageMedia(msg); hasImg && a.mgr.DataDir != "" && a.api != nil {
		go func() {
			dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if path, err := a.downloadIncomingImage(dctx, in.ChatID, in.MsgID, img); err == nil {
				in.MediaPath = path
				in.MediaMIME = img.mime
				if strings.TrimSpace(in.Text) == "" {
					in.Text = "[圖片]"
				}
				if att := extractMediaAttachment(msg); att != nil {
					att.LocalPath = path
					in.Text = core.AppendAttachmentTag(in.Text, core.FormatAttachmentTag(in.ChatID, in.MsgID, att))
				}
			} else if att := extractMediaAttachment(msg); att != nil {
				in.Text = core.AppendAttachmentTag(in.Text, core.FormatAttachmentTag(in.ChatID, in.MsgID, att))
			}
			a.mgr.onMessage(in)
		}()
		return
	}
	if att := extractMediaAttachment(msg); att != nil {
		in.Text = core.AppendAttachmentTag(in.Text, core.FormatAttachmentTag(in.ChatID, in.MsgID, att))
	}
	a.mgr.onMessage(in)
}

// handleEdit forwards an edited message (with its new text) to the edit
// handler. Own edits are dropped unless the operator is this account.
func (a *account) handleEdit(e tg.Entities, msgClass tg.MessageClass) {
	if a.mgr.onEdit == nil {
		return
	}
	a.peers.learnEntities(e)
	msg, ok := msgClass.(*tg.Message)
	if !ok {
		return
	}
	selfUsername, _ := a.selfUsername.Load().(string)
	in, ok := messageToIncomingWithSelf(a.cfg.AccountID, a.cfg.OperatorUserID, a.selfID.Load(), selfUsername, msg, e)
	if !ok {
		return
	}
	if msg.Out && !in.IsOperator {
		return
	}
	in.Edited = true
	in.EditHide = msg.EditHide
	// Keep the same attachment marker that new messages carry, so an edit
	// update that did not change the caption is not mistaken for a text change.
	if att := extractMediaAttachment(msg); att != nil {
		in.Text = core.AppendAttachmentTag(in.Text, core.FormatAttachmentTag(in.ChatID, in.MsgID, att))
	}
	a.mgr.onEdit(in)
}

// sessionStorage is an in-memory gotd session.Storage that forwards every
// change to the Manager's saveSession callback.
type sessionStorage struct {
	mu        sync.Mutex
	accountID string
	data      []byte
	persisted bool
	save      func(accountID string, session []byte) error
}

func (s *sessionStorage) LoadSession(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return nil, session.ErrNotFound
	}
	return append([]byte(nil), s.data...), nil
}

func (s *sessionStorage) StoreSession(_ context.Context, data []byte) error {
	s.mu.Lock()
	changed := string(data) != string(s.data)
	s.data = append([]byte(nil), data...)
	needSave := s.save != nil && (changed || !s.persisted)
	s.mu.Unlock()
	if !needSave {
		return nil
	}
	// A persistence failure must not tear down the MTProto connection; the
	// blob stays in memory and the next StoreSession retries the save.
	if err := s.save(s.accountID, append([]byte(nil), data...)); err != nil {
		s.mu.Lock()
		s.persisted = false
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	s.persisted = true
	s.mu.Unlock()
	return nil
}

// bytes returns the current session blob (may be empty before login).
func (s *sessionStorage) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data...)
}
