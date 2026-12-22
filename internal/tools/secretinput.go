package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
	"tgagent/internal/telegram"
	"tgagent/internal/vault"
)

func secretInputSpecs() []Spec {
	return []Spec{
		{
			Name:     "request_secret_input",
			Category: CatChat,
			Desc: "Send a one-time encrypted Telegram Mini App form button so the operator can safely enter a password, API key, OTP, or login credential directly into the vault without ever typing secrets in Telegram chat. " +
				"ALWAYS use this tool whenever you need a password, API key, token, or login credential from the user — NEVER ask them to paste passwords or secrets in chat. " +
				"After the user submits the form, you automatically receive a non-secret notification with the new vault_cred_id so you can continue using vault/browser tools.",
			Schema: objSchema(
				`"site":`+strProp("website domain or service name, e.g. surfercloud.com or cloudflare")+
					`,"label":`+strProp("optional human-friendly label shown on the form and in the vault")+
					`,"kind":`+strProp("type of secret form: login, api_key, otp, or custom (default: login)")+
					`,"prompt":`+strProp("short explanation shown in Telegram and the Mini App")+
					`,"username":`+strProp("optional prefilled username/email, e.g. user@example.com")+
					`,"chat_id":`+intProp("target chat id (default: current chat)"),
				"site",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Vault == nil || d.Store == nil {
					return "", errors.New("request_secret_input: vault or store unavailable")
				}
				var in struct {
					Site     string `json:"site"`
					Label    string `json:"label"`
					Kind     string `json:"kind"`
					Prompt   string `json:"prompt"`
					Username string `json:"username"`
					ChatID   int64  `json:"chat_id"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", fmt.Errorf("request_secret_input: bad arguments: %w", err)
				}
				baseURL := strings.TrimRight(strings.TrimSpace(d.Store.GetSetting("public_base_url")), "/")
				if baseURL == "" {
					return "request_secret_input unavailable: public_base_url is not configured in Web Admin Settings yet. " +
						"Ask the operator to set Public Base URL (e.g. https://agent.pp888.win) in Web Admin Settings, or enter the credential directly in the Web Admin Vault.", nil
				}
				chatID := in.ChatID
				if chatID == 0 {
					chatID = tc.ChatID
				}
				if chatID == 0 {
					return "", errors.New("request_secret_input: no chat_id")
				}

				var operatorID int64
				_ = d.Store.DB().QueryRow(`SELECT operator_user_id FROM accounts WHERE id=?`, tc.AccountID).Scan(&operatorID)

				req, err := d.Vault.CreateSecretInput(vault.CreateSecretInputParams{
					AccountID:       tc.AccountID,
					ChatID:          chatID,
					ChatType:        tc.ChatType,
					OperatorUserID:  operatorID,
					Site:            in.Site,
					Label:           in.Label,
					Kind:            in.Kind,
					PrefillUsername: in.Username,
					Prompt:          in.Prompt,
					TTL:             10 * time.Minute,
				})
				if err != nil {
					return "", fmt.Errorf("request_secret_input: %w", err)
				}

				appShortName := strings.TrimSpace(d.Store.GetSetting("helper_bot_app_short_name"))
				mainAppEnabled := strings.TrimSpace(d.Store.GetSetting("helper_bot_main_app_enabled")) == "1"
				directURL := baseURL + "/tg-miniapp/secret?token=" + req.Token

				botUser := ""
				if d.InlineButtons != nil && d.InlineButtons.Configured() {
					botUser, _ = d.InlineButtons.EnsureUsername(ctx)
				}

				openURL := directURL
				if botUser != "" {
					if appShortName != "" {
						openURL = fmt.Sprintf("https://t.me/%s/%s?startapp=%s", botUser, appShortName, req.Token)
					} else if mainAppEnabled {
						openURL = fmt.Sprintf("https://t.me/%s?startapp=%s", botUser, req.Token)
					}
				}

				msgText := strings.TrimSpace(in.Prompt)
				if msgText == "" {
					msgText = fmt.Sprintf("請點下方按鈕安全輸入 %s 的憑證（10 分鐘內有效，加密直接存入密碼庫，不經過對話紀錄）。", req.Label)
				} else {
					msgText += "\n（點擊下方按鈕安全輸入，10 分鐘內有效，加密存入密碼庫）"
				}

				rows := [][]inlinebot.Button{
					{{Label: "🔐 安全輸入機密資訊", URL: openURL}},
				}

				// 1. Primary path: Inline Mode via @helper_bot (works in DMs and groups).
				if d.InlineButtons != nil && d.InlineButtons.Configured() {
					if sender, ok := d.Bridge.(inlineBotSender); ok && sender != nil && botUser != "" {
						qtoken, perr := d.InlineButtons.PrepareInline(tc.AccountID, chatID, msgText, rows)
						if perr == nil {
							serr := sender.SendInlineBot(ctx, chatID, botUser, qtoken, 0)
							if serr == nil {
								return fmt.Sprintf("已透過 @%s 送出一次性加密輸入按鈕（request_id=%s, site=%s，10 分鐘內有效）。請等待使用者填寫完成；送出後系統會自動回報新建立的憑證 ID（不含明文密碼）。", botUser, req.ID, req.Site), nil
							}
							d.InlineButtons.CancelInline(qtoken)
							if errors.Is(serr, telegram.ErrBotInlineDisabled) {
								// Fall through to direct Bot API or plain text link.
							}
						}
					}
					// 2. Fallback: direct Bot API sendMessage with inline URL button.
					if _, serr := d.InlineButtons.SendButtons(ctx, tc.AccountID, chatID, msgText, rows); serr == nil {
						return fmt.Sprintf("已送出一次性加密輸入按鈕（request_id=%s, site=%s，10 分鐘內有效）。請等待使用者填寫完成。", req.ID, req.Site), nil
					}
				}

				// 3. Final fallback: send plain text message with the one-time HTTPS link.
				if d.Bridge != nil {
					if _, serr := d.Bridge.SendText(ctx, chatID, msgText+"\n"+openURL, 0); serr == nil {
						return fmt.Sprintf("已送出一次性加密輸入連結（request_id=%s, site=%s，10 分鐘內有效）。請等待使用者填寫完成。", req.ID, req.Site), nil
					}
				}
				return "", errors.New("request_secret_input: failed to send button or link to chat")
			},
		},
	}
}
