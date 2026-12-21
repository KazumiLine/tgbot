package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"tgagent/internal/core"
)

// Login wizard state machine (core.LoginState.Stage):
//
//	idle ──LoginQR────▶ waiting_qr ──scan──▶ [waiting_2fa] ──▶ done
//	idle ──LoginPhone─▶ waiting_code ──LoginCode──▶ [waiting_2fa] ──▶ done
//	any failure ──▶ error (Error field set; start over with LoginQR/LoginPhone)
//
// Wrong code/password returns to the same waiting stage with Error set, so
// the admin can retry without restarting. On done, the session has been
// handed to saveSession and the account keeps running as a Bridge (with
// OperatorUserID unset — restart via Start with the saved session to set it).
//
// ctx passed to LoginQR/LoginPhone owns the resulting connection: pass a
// long-lived context, not an HTTP request context.

// loginSession is one wizard run.
type loginSession struct {
	mu      sync.Mutex
	state   core.LoginState
	changed chan struct{} // closed & replaced on every state change
	account *account

	codeCh chan string
	pwCh   chan string
}

func newLoginSession() *loginSession {
	return &loginSession{
		state:   core.LoginState{Stage: "idle"},
		changed: make(chan struct{}),
		codeCh:  make(chan string, 1),
		pwCh:    make(chan string, 1),
	}
}

func (ls *loginSession) setState(mut func(*core.LoginState)) {
	ls.mu.Lock()
	mut(&ls.state)
	close(ls.changed)
	ls.changed = make(chan struct{})
	ls.mu.Unlock()
}

func (ls *loginSession) snapshot() core.LoginState {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.state
}

// waitChange blocks until the state differs from the given stage/error pair
// or ctx expires. Used so LoginCode/Login2FA can report the outcome.
func (ls *loginSession) waitChange(ctx context.Context, stage, errText string) core.LoginState {
	for {
		ls.mu.Lock()
		st := ls.state
		ch := ls.changed
		ls.mu.Unlock()
		if st.Stage != stage || st.Error != errText {
			return st
		}
		select {
		case <-ctx.Done():
			return st
		case <-ch:
		}
	}
}

func (m *Manager) loginFor(accountID string) *loginSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	ls := m.logins[accountID]
	if ls == nil {
		ls = newLoginSession()
		m.logins[accountID] = ls
	}
	return ls
}

// LoginState returns the current wizard state (idle if never started).
func (m *Manager) LoginState(accountID string) core.LoginState {
	m.mu.Lock()
	ls := m.logins[accountID]
	m.mu.Unlock()
	if ls == nil {
		return core.LoginState{Stage: "idle"}
	}
	return ls.snapshot()
}

func validateLoginArgs(accountID string, apiID int, apiHash string) error {
	if accountID == "" {
		return errors.New("telegram: AccountID is required")
	}
	if apiID == 0 || apiHash == "" {
		return errors.New("telegram: APIID and APIHash are required")
	}
	return nil
}

// finishLogin records success: state done with user info, session persisted
// (StoreSession already forwarded it; force one final save to be sure).
func (m *Manager) finishLogin(ls *loginSession, a *account) error {
	self, err := a.client.Self(context.Background())
	if err != nil {
		return fmt.Errorf("get self after login: %w", err)
	}
	a.setSelf(self)
	if blob := a.storage.bytes(); len(blob) > 0 && m.saveSession != nil {
		if err := m.saveSession(a.cfg.AccountID, blob); err != nil {
			return fmt.Errorf("save session: %w", err)
		}
	}
	ls.setState(func(s *core.LoginState) {
		s.Stage = "done"
		s.QRURL = ""
		s.Error = ""
		s.UserID = self.ID
		s.Username = self.Username
		s.FirstName = self.FirstName
	})
	return nil
}

func failLogin(ls *loginSession, err error) error {
	ls.setState(func(s *core.LoginState) {
		s.Stage = "error"
		s.QRURL = ""
		s.Error = err.Error()
	})
	return err
}

// waitPassword blocks for Login2FA input and completes 2FA, retrying on a
// wrong password. Used by both QR and phone flows.
func (m *Manager) waitPassword(ctx context.Context, ls *loginSession, a *account) error {
	ls.setState(func(s *core.LoginState) {
		s.Stage = "waiting_2fa"
		s.QRURL = ""
	})
	for {
		select {
		case <-ctx.Done():
			return failLogin(ls, ctx.Err())
		case pw := <-ls.pwCh:
			if _, err := a.client.Auth().Password(ctx, pw); err != nil {
				if errors.Is(err, auth.ErrPasswordInvalid) {
					ls.setState(func(s *core.LoginState) { s.Error = "invalid 2FA password" })
					continue
				}
				return failLogin(ls, fmt.Errorf("2FA: %w", err))
			}
			return m.finishLogin(ls, a)
		}
	}
}

// LoginQR starts QR login in the background. Poll LoginState: waiting_qr
// carries QRURL (refreshes as tokens rotate), then done / waiting_2fa /
// error. Returns immediately once the background run is launched.
func (m *Manager) LoginQR(ctx context.Context, accountID string, apiID int, apiHash string) error {
	if err := validateLoginArgs(accountID, apiID, apiHash); err != nil {
		return err
	}
	ls := m.loginFor(accountID)
	// Drain stale inputs from a previous run.
	drain(ls.codeCh)
	drain(ls.pwCh)
	ls.setState(func(s *core.LoginState) { *s = core.LoginState{Stage: "waiting_qr"} })

	cfg := Config{AccountID: accountID, APIID: apiID, APIHash: apiHash}
	a, err := m.startAccountAsync(ctx, cfg, func(ctx context.Context, a *account) error {
		loggedIn := qrlogin.OnLoginToken(a.dispatcher)
		_, err := a.client.QR().Auth(ctx, loggedIn, func(ctx context.Context, token qrlogin.Token) error {
			ls.setState(func(s *core.LoginState) {
				s.Stage = "waiting_qr"
				s.QRURL = token.URL()
				s.Error = ""
			})
			return nil
		})
		if err != nil {
			if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
				return m.waitPassword(ctx, ls, a)
			}
			if ctx.Err() != nil {
				return failLogin(ls, ctx.Err())
			}
			return failLogin(ls, fmt.Errorf("QR login: %w", err))
		}
		return m.finishLogin(ls, a)
	})
	if err != nil {
		return failLogin(ls, err)
	}
	m.mu.Lock()
	ls.account = a
	m.mu.Unlock()
	return nil
}

// LoginPhone sends a login code to phone (international format, e.g.
// +8869…) and moves the wizard to waiting_code. It blocks until the code
// request has been accepted or rejected by Telegram.
func (m *Manager) LoginPhone(ctx context.Context, accountID string, apiID int, apiHash string, phone string) error {
	if err := validateLoginArgs(accountID, apiID, apiHash); err != nil {
		return err
	}
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return errors.New("telegram: phone is required")
	}
	ls := m.loginFor(accountID)
	drain(ls.codeCh)
	drain(ls.pwCh)
	ls.setState(func(s *core.LoginState) { *s = core.LoginState{Stage: "waiting_code", Phone: phone} })

	sent := make(chan error, 1)
	cfg := Config{AccountID: accountID, APIID: apiID, APIHash: apiHash}
	a, err := m.startAccountAsync(ctx, cfg, func(ctx context.Context, a *account) error {
		res, err := a.client.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
		if err != nil {
			sent <- err
			return failLogin(ls, fmt.Errorf("send code: %w", err))
		}
		var codeHash string
		switch r := res.(type) {
		case *tg.AuthSentCode:
			codeHash = r.PhoneCodeHash
		case *tg.AuthSentCodeSuccess:
			// Already authorized on this session.
			sent <- nil
			return m.finishLogin(ls, a)
		default:
			err := fmt.Errorf("unexpected send-code result %T", res)
			sent <- err
			return failLogin(ls, err)
		}
		sent <- nil
		for {
			select {
			case <-ctx.Done():
				return failLogin(ls, ctx.Err())
			case code := <-ls.codeCh:
				_, err := a.client.Auth().SignIn(ctx, phone, code, codeHash)
				switch {
				case err == nil:
					return m.finishLogin(ls, a)
				case errors.Is(err, auth.ErrPasswordAuthNeeded):
					return m.waitPassword(ctx, ls, a)
				case tgerr.Is(err, "PHONE_CODE_INVALID"), tgerr.Is(err, "PHONE_CODE_EMPTY"):
					ls.setState(func(s *core.LoginState) { s.Error = "invalid code" })
				case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
					return failLogin(ls, errors.New("telegram: code expired; request a new one with LoginPhone"))
				default:
					return failLogin(ls, fmt.Errorf("sign in: %w", err))
				}
			}
		}
	})
	if err != nil {
		return failLogin(ls, err)
	}
	m.mu.Lock()
	ls.account = a
	m.mu.Unlock()
	select {
	case err := <-sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(60 * time.Second):
		return errors.New("telegram: timed out sending login code")
	}
}

// LoginCode submits the code received by the user. It waits for the outcome:
// nil on done or waiting_2fa, an error if the code was rejected (wizard
// stays in waiting_code for a retry) or login failed.
func (m *Manager) LoginCode(ctx context.Context, accountID string, code string) error {
	ls := m.loginFor(accountID)
	st := ls.snapshot()
	if st.Stage != "waiting_code" {
		return fmt.Errorf("telegram: cannot submit code in stage %q", st.Stage)
	}
	// Clear previous error so waitChange can observe a fresh rejection.
	ls.setState(func(s *core.LoginState) { s.Error = "" })
	select {
	case ls.codeCh <- strings.TrimSpace(code):
	case <-ctx.Done():
		return ctx.Err()
	}
	next := ls.waitChange(ctx, "waiting_code", "")
	switch next.Stage {
	case "done", "waiting_2fa":
		return nil
	case "waiting_code":
		if next.Error != "" {
			return errors.New("telegram: " + next.Error)
		}
		return ctx.Err()
	default:
		if next.Error != "" {
			return errors.New(next.Error)
		}
		return fmt.Errorf("telegram: login ended in stage %q", next.Stage)
	}
}

// Login2FA submits the 2FA password, with the same outcome semantics as
// LoginCode.
func (m *Manager) Login2FA(ctx context.Context, accountID string, password string) error {
	ls := m.loginFor(accountID)
	st := ls.snapshot()
	if st.Stage != "waiting_2fa" {
		return fmt.Errorf("telegram: cannot submit 2FA password in stage %q", st.Stage)
	}
	ls.setState(func(s *core.LoginState) { s.Error = "" })
	select {
	case ls.pwCh <- password:
	case <-ctx.Done():
		return ctx.Err()
	}
	next := ls.waitChange(ctx, "waiting_2fa", "")
	switch next.Stage {
	case "done":
		return nil
	case "waiting_2fa":
		if next.Error != "" {
			return errors.New("telegram: " + next.Error)
		}
		return ctx.Err()
	default:
		if next.Error != "" {
			return errors.New(next.Error)
		}
		return fmt.Errorf("telegram: login ended in stage %q", next.Stage)
	}
}

func drain(ch chan string) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
