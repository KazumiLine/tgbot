package tools

import (
	"encoding/json"
	"fmt"
	"time"

	"tgagent/internal/core"
)

// Pending browser handoffs: after browser_handoff hands the browser to the
// user, the user's next message in that chat (e.g. 「好了我接手 解決驗證 登入進去了」)
// should continue the original task. The marker is stored in settings so it
// survives a service restart.

// BrowserHandoffPending is the stored marker for a chat waiting on the user.
type BrowserHandoffPending struct {
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
	RunID   string `json:"run_id,omitempty"`
	At      string `json:"at"`
}

func browserHandoffPendingKey(accountID string, chatID int64) string {
	return fmt.Sprintf("browser_handoff_pending:%s:%d", accountID, chatID)
}

func recordBrowserHandoffPending(d *Deps, tc core.ToolContext, reason, message string) {
	if d == nil || d.Store == nil || tc.ChatID == 0 {
		return
	}
	b, _ := json.Marshal(BrowserHandoffPending{Reason: reason, Message: message, RunID: tc.RunID, At: time.Now().UTC().Format(time.RFC3339)})
	_ = d.Store.SetSetting(browserHandoffPendingKey(tc.AccountID, tc.ChatID), string(b))
}

// TakeBrowserHandoffPending returns and clears a pending handoff for the chat
// if one exists and is younger than maxAge.
func TakeBrowserHandoffPending(st interface {
	GetSetting(string) string
	SetSetting(string, string) error
}, accountID string, chatID int64, maxAge time.Duration) (BrowserHandoffPending, bool) {
	if st == nil || chatID == 0 {
		return BrowserHandoffPending{}, false
	}
	key := browserHandoffPendingKey(accountID, chatID)
	raw := st.GetSetting(key)
	if raw == "" {
		return BrowserHandoffPending{}, false
	}
	_ = st.SetSetting(key, "")
	var p BrowserHandoffPending
	if json.Unmarshal([]byte(raw), &p) != nil {
		return BrowserHandoffPending{}, false
	}
	if at, err := time.Parse(time.RFC3339, p.At); err == nil && time.Since(at) > maxAge {
		return BrowserHandoffPending{}, false
	}
	return p, true
}

// HasBrowserHandoffPending reports whether a fresh pending handoff exists
// for the chat, without clearing it.
func HasBrowserHandoffPending(st interface {
	GetSetting(string) string
}, accountID string, chatID int64, maxAge time.Duration) bool {
	if st == nil || chatID == 0 {
		return false
	}
	raw := st.GetSetting(browserHandoffPendingKey(accountID, chatID))
	if raw == "" {
		return false
	}
	var p BrowserHandoffPending
	if json.Unmarshal([]byte(raw), &p) != nil {
		return false
	}
	if at, err := time.Parse(time.RFC3339, p.At); err == nil && time.Since(at) > maxAge {
		return false
	}
	return true
}
