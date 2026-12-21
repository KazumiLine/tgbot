package telegram

// Automatic AI disclosure in the account bio.
//
// These accounts are AI assistants operating a real Telegram account, so
// the bio must say so. When an account connects (login or Start) and the
// account's auto_bio setting is on, the Manager ensures the bio carries
// an "AI 助理" marker, appending it to whatever bio already exists
// instead of overwriting it. The telegram package has no store
// dependency: main injects Manager.BioCheck to read the per-account
// auto_bio flag (nil leaves the bio untouched).

import (
	"context"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

// AIBioMarker is the disclosure appended to the bio.
const AIBioMarker = "AI 助理"

// maxBioRunes is Telegram's bio length limit for non-premium accounts.
const maxBioRunes = 70

var aiWordRe = regexp.MustCompile(`(?i)\bAI\b`)

// bioHasAIMarker reports whether the bio already discloses AI operation.
func bioHasAIMarker(bio string) bool {
	if aiWordRe.MatchString(bio) {
		return true
	}
	lower := strings.ToLower(bio)
	for _, marker := range []string{
		"人工智慧", "人工智能", "ai助理", "ai 助理", "助理 bot", "助理bot",
		"ai assistant", "assistant bot", "機器人助理", "智能助理", "智慧助理",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// AIBioText returns the bio with the AI marker ensured, and whether it
// changed. An existing marker leaves the bio untouched. Otherwise the
// marker is appended after the original text (never replacing it); if
// the result would exceed Telegram's bio limit, the original text is
// truncated so the marker always survives intact.
func AIBioText(current string) (string, bool) {
	current = strings.TrimSpace(current)
	if bioHasAIMarker(current) {
		return current, false
	}
	if current == "" {
		return AIBioMarker, true
	}
	suffix := " | " + AIBioMarker
	runes := []rune(current)
	if max := maxBioRunes - len([]rune(suffix)); len(runes) > max {
		current = strings.TrimRight(string(runes[:max]), " |")
	}
	return current + suffix, true
}

// EnsureAIBio sets the account bio via the bridge if the current bio
// lacks an AI marker. It returns whether the bio was changed.
func EnsureAIBio(ctx context.Context, bridge core.Bridge, currentBio string) (bool, error) {
	next, changed := AIBioText(currentBio)
	if !changed {
		return false, nil
	}
	if err := bridge.UpdateProfile(ctx, "", "", next); err != nil {
		return false, err
	}
	return true, nil
}

// ensureAIBio fetches the current bio (users.getFullUser on self) and
// ensures the marker. If the current bio cannot be fetched, it falls
// back to setting just the marker and logs the failure. Failures are
// logged, never fatal to the connection.
func (a *account) ensureAIBio(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	current := ""
	full, err := a.api.UsersGetFullUser(ctx, &tg.InputUserSelf{})
	if err != nil {
		log.Printf("telegram: account %s: get full user for bio check failed: %v; setting AI marker as bio", a.cfg.AccountID, err)
	} else if full != nil {
		current = full.FullUser.About
	}
	changed, err := EnsureAIBio(ctx, a, current)
	if err != nil {
		log.Printf("telegram: account %s: ensure AI bio failed: %v", a.cfg.AccountID, err)
		return
	}
	if changed {
		log.Printf("telegram: account %s: bio updated with AI marker", a.cfg.AccountID)
	}
}

// StripAIBioMarker removes the auto-added "AI 助理" marker from a bio,
// preserving any user-written text. Only the exact marker (bio is just
// "AI 助理") or the appended " | AI 助理" suffix is removed; other text
// mentioning AI is left untouched. Returns the new bio and whether it
// changed.
func StripAIBioMarker(current string) (string, bool) {
	cur := strings.TrimSpace(current)
	if cur == AIBioMarker {
		return "", true
	}
	suffix := " | " + AIBioMarker
	if strings.HasSuffix(cur, suffix) {
		return strings.TrimSpace(strings.TrimSuffix(cur, suffix)), true
	}
	return cur, false
}

// setBio sets the bio, allowing an empty value (UpdateProfile treats
// empty as "leave unchanged").
func (a *account) setBio(ctx context.Context, bio string) error {
	if err := a.ready(); err != nil {
		return err
	}
	_, err := withFloodRetry(ctx, realSleep, func() (tg.UserClass, error) {
		req := &tg.AccountUpdateProfileRequest{}
		req.SetAbout(bio)
		return a.api.AccountUpdateProfile(ctx, req)
	})
	return err
}

// removeAIBio clears the auto-added AI marker when auto_bio is off.
func (a *account) removeAIBio(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	full, err := a.api.UsersGetFullUser(ctx, &tg.InputUserSelf{})
	if err != nil || full == nil {
		log.Printf("telegram: account %s: get full user for bio cleanup failed: %v", a.cfg.AccountID, err)
		return
	}
	next, changed := StripAIBioMarker(full.FullUser.About)
	if !changed {
		return
	}
	if err := a.setBio(ctx, next); err != nil {
		log.Printf("telegram: account %s: remove AI bio marker failed: %v", a.cfg.AccountID, err)
		return
	}
	log.Printf("telegram: account %s: AI marker removed from bio", a.cfg.AccountID)
}

// notifyConnected runs the post-connect hooks: AI bio when BioCheck
// enables it for this account (otherwise the auto-added AI marker is
// removed), and the optional OnConnected callback.
// Called in its own goroutine after the account is connected; it must
// not block the updates loop.
func (m *Manager) notifyConnected(ctx context.Context, a *account) {
	if m.BioCheck != nil && m.BioCheck(a.cfg.AccountID) {
		a.ensureAIBio(ctx)
	} else if m.BioCheck != nil && a.api != nil {
		a.removeAIBio(ctx)
	}
	if m.OnConnected != nil {
		m.OnConnected(a.cfg.AccountID, a)
	}
}
