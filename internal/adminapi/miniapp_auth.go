package adminapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TelegramWebAppUser is the authenticated Telegram user extracted from
// verified Telegram Mini App initData.
type TelegramWebAppUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// VerifyTelegramInitData validates Telegram Mini App initData using
// HMAC-SHA256("WebAppData", botToken) per Telegram's Mini Apps spec,
// checks auth_date freshness, and returns the parsed user.
func VerifyTelegramInitData(initData, botToken string, now time.Time, maxAge time.Duration) (*TelegramWebAppUser, error) {
	initData = strings.TrimSpace(initData)
	botToken = strings.TrimSpace(botToken)
	if initData == "" {
		return nil, errors.New("missing init_data")
	}
	if botToken == "" {
		return nil, errors.New("helper bot token is not configured")
	}
	vals, err := url.ParseQuery(initData)
	if err != nil {
		return nil, fmt.Errorf("invalid init_data: %w", err)
	}
	gotHashHex := vals.Get("hash")
	if gotHashHex == "" {
		return nil, errors.New("init_data missing hash")
	}
	gotHash, err := hex.DecodeString(gotHashHex)
	if err != nil || len(gotHash) != sha256.Size {
		return nil, errors.New("init_data invalid hash format")
	}

	keys := make([]string, 0, len(vals))
	for k := range vals {
		if k == "hash" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+vals.Get(k))
	}
	dataCheckString := strings.Join(lines, "\n")

	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	secretKey := secretMAC.Sum(nil)

	checkMAC := hmac.New(sha256.New, secretKey)
	checkMAC.Write([]byte(dataCheckString))
	wantHash := checkMAC.Sum(nil)

	if !hmac.Equal(gotHash, wantHash) {
		return nil, errors.New("init_data signature verification failed")
	}

	authDateStr := vals.Get("auth_date")
	if authDateStr == "" {
		return nil, errors.New("init_data missing auth_date")
	}
	authUnix, err := strconv.ParseInt(authDateStr, 10, 64)
	if err != nil {
		return nil, errors.New("init_data invalid auth_date")
	}
	authTime := time.Unix(authUnix, 0)
	if now.IsZero() {
		now = time.Now()
	}
	if authTime.After(now.Add(5 * time.Minute)) {
		return nil, errors.New("init_data auth_date is in the future")
	}
	if maxAge <= 0 {
		maxAge = time.Hour
	}
	if now.Sub(authTime) > maxAge {
		return nil, errors.New("init_data expired")
	}

	userRaw := vals.Get("user")
	if userRaw == "" {
		return nil, errors.New("init_data missing user")
	}
	var user TelegramWebAppUser
	if err := json.Unmarshal([]byte(userRaw), &user); err != nil || user.ID == 0 {
		return nil, errors.New("init_data invalid user payload")
	}
	return &user, nil
}
