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
				// Backup: a plain clickable link in the same chat, so the form is still
				// reachable even if a client does not render the inline keyboard.
				linkText := msgText + "\n若看不到按鈕，可直接點此開啟：" + openURL

				rows := [][]inlinebot.Button{
					{{Label: "🔐 安全輸入機密資訊", URL: openURL}},
				}

				logf := func(level, format string, a ...any) {
					if d.Store != nil {
						d.Store.LogChat(level, tc.AccountID, chatID, "request_secret_input: "+fmt.Sprintf(format, a...))
					}
				}

				// 1. Primary path: Inline Mode via @helper_bot. The account itself posts
				// the helper bot's inline result, so the button lands in THIS chat.
				inlineErr := ""
				if d.InlineButtons != nil && d.InlineButtons.Configured() {
					sender, ok := d.Bridge.(inlineBotSender)
					switch {
					case !ok || sender == nil:
						inlineErr = "account bridge offline or does not support inline mode"
					case botUser == "":
						inlineErr = "helper bot username unknown"
					default:
						qtoken, perr := d.InlineButtons.PrepareInline(tc.AccountID, chatID, linkText, rows)
						if perr != nil {
							inlineErr = "prepare inline: " + perr.Error()
						} else if serr := sender.SendInlineBot(ctx, chatID, botUser, qtoken, 0); serr != nil {
							d.InlineButtons.CancelInline(qtoken)
							inlineErr = serr.Error()
						} else {
							logf("info", "sent inline button via @%s into chat %d (request_id=%s)", botUser, chatID, req.ID)
							return fmt.Sprintf("已在這個聊天室透過 @%s 送出一次性加密輸入按鈕（request_id=%s, site=%s，10 分鐘內有效），訊息內也附有可直接點擊的連結。請等待使用者填寫完成；送出後系統會自動回報新建立的憑證 ID（不含明文密碼）。", botUser, req.ID, req.Site), nil
						}
					}
				} else {
					inlineErr = "helper bot not configured"
				}
				logf("warn", "inline-mode button failed (%s); falling back to a link in the same chat", inlineErr)

				// 2. Fallback: the account itself posts the one-time link into the SAME
				// chat. Never use the helper bot's direct sendMessage here: in a private
				// chat that would deliver to the user's separate DM with the helper bot.
				if d.Bridge != nil {
					if _, serr := d.Bridge.SendText(ctx, chatID, linkText, 0); serr == nil {
						logf("info", "sent fallback link into chat %d (request_id=%s)", chatID, req.ID)
						return fmt.Sprintf("已在這個聊天室送出一次性加密輸入連結（request_id=%s, site=%s，10 分鐘內有效）。請等待使用者填寫完成。", req.ID, req.Site), nil
					} else {
						logf("error", "fallback link send failed: %v", serr)
					}
				}

				// 3. Last resort, groups only: helper bot direct sendMessage (a group
				// chat id is the same chat for the bot; a private chat id is not).
				if chatID < 0 && d.InlineButtons != nil && d.InlineButtons.Configured() {
					if _, serr := d.InlineButtons.SendButtons(ctx, tc.AccountID, chatID, linkText, rows); serr == nil {
						return fmt.Sprintf("已送出一次性加密輸入按鈕（request_id=%s, site=%s，10 分鐘內有效）。請等待使用者填寫完成。", req.ID, req.Site), nil
					} else {
						logf("error", "helper bot group send failed: %v", serr)
					}
				}
				return "", errors.New("request_secret_input: failed to send button or link to chat")
			},
		},
	}
}
