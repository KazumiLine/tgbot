package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
	"tgagent/internal/telegram"
)

// inlineBotSender is implemented by the MTProto bridge (*telegram account).
type inlineBotSender interface {
	SendInlineBot(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) error
}

// InlineButtonsIface is implemented by internal/inlinebot.Service.

type InlineButtonsIface interface {
	Configured() bool
	// EnsureUsername returns the helper bot @username ("" / error if unknown).
	EnsureUsername(ctx context.Context) (string, error)
	// PrepareInline registers a pending inline-mode payload and returns its
	// query token "q:<hex>".
	PrepareInline(accountID string, chatID int64, text string, rows [][]inlinebot.Button) (string, error)
	CancelInline(token string)
	SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]inlinebot.Button) (int, error)
}

func inlineButtonSpecs() []Spec {
	btn := `{"type":"object","properties":{"label":{"type":"string","description":"button text shown to the user"},` +
		`"value":{"type":"string","description":"text sent back to you when pressed (defaults to label)"},` +
		`"url":{"type":"string","description":"optional link; makes this a URL button instead of a callback button"}},"required":["label"]}`
	return []Spec{
		{Name: "send_buttons", Category: CatChat,
			Desc: "Send a message with clickable Telegram inline buttons (via the helper bot configured in Settings, using inline mode). " +
				"Works in BOTH groups (the helper bot does NOT need to be added to the group) and private chats (no /start needed). " +
				"Use when asking the user to choose among options. buttons is rows of buttons, e.g. [[{\"label\":\"是\",\"value\":\"是\"},{\"label\":\"否\"}]]. " +
				"When the user presses a button, its value arrives as a new message \"[按鈕選擇] <value>\". " +
				"If the helper bot is not configured, fall back to a plain text question.",
			Schema: `{"type":"object","properties":{"text":` + strProp("message text shown above the buttons") +
				`,"buttons":{"type":"array","description":"rows of buttons","items":{"type":"array","items":` + btn + `}}` +
				`,"chat_id":` + intProp("target chat id (default: current chat)") + `},"required":["text","buttons"]}`,
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				var in struct {
					Text    string               `json:"text"`
					Buttons [][]inlinebot.Button `json:"buttons"`
					ChatID  int64                `json:"chat_id"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					// Tolerate a flat list of buttons (single row).
					var flat struct {
						Text    string             `json:"text"`
						Buttons []inlinebot.Button `json:"buttons"`
						ChatID  int64              `json:"chat_id"`
					}
					if err2 := json.Unmarshal(args, &flat); err2 != nil {
						return "", fmt.Errorf("send_buttons: bad arguments: %v", err)
					}
					in.Text, in.ChatID = flat.Text, flat.ChatID
					if len(flat.Buttons) > 0 {
						in.Buttons = [][]inlinebot.Button{flat.Buttons}
					}
				}
				if d.InlineButtons == nil || !d.InlineButtons.Configured() {
					return "send_buttons unavailable: helper_bot_token is not configured in Web Admin Settings yet. " +
						"Do not retry; ask the question as plain text and list the options instead.", nil
				}
				if err := inlinebot.ValidateButtons(in.Buttons); err != nil {
					return "", fmt.Errorf("send_buttons: %v", err)
				}
				chatID := in.ChatID
				if chatID == 0 {
					chatID = tc.ChatID
				}
				if chatID == 0 {
					return "", fmt.Errorf("send_buttons: no chat_id")
				}
				text := strings.TrimSpace(in.Text)

				// Primary path: inline mode ("via @helper_bot"). The account
				// itself posts the helper bot's inline result, so the bot does
				// not need to be in the group or /start'ed in private chats.
				inlineErr := ""
				if sender, ok := d.Bridge.(inlineBotSender); ok && sender != nil {
					botUser, uerr := d.InlineButtons.EnsureUsername(ctx)
					if uerr == nil && botUser != "" {
						qtoken, perr := d.InlineButtons.PrepareInline(tc.AccountID, chatID, text, in.Buttons)
						if perr != nil {
							return "", fmt.Errorf("send_buttons: %v", perr)
						}
						serr := sender.SendInlineBot(ctx, chatID, botUser, qtoken, 0)
						if serr == nil {
							return "sent inline buttons (via @" + botUser + ", inline mode); the user's choice will arrive as \"[按鈕選擇] <value>\"", nil
						}
						d.InlineButtons.CancelInline(qtoken)
						if errors.Is(serr, telegram.ErrBotInlineDisabled) {
							return "send_buttons failed: the helper bot @" + botUser + " does not have Inline Mode enabled. " +
								"Ask the admin to open @BotFather → /setinline → choose @" + botUser + " and set a placeholder text. " +
								"Meanwhile, ask the question as plain text and list the options instead.", nil
						}
						inlineErr = serr.Error()
					} else if uerr != nil {
						inlineErr = "helper bot username unknown: " + uerr.Error()
					}
				} else {
					inlineErr = "account bridge offline or does not support inline mode"
				}

				// Fallback: direct Bot API sendMessage (needs the bot in the
				// group, or the user to have /start'ed it in private chat).
				msgID, err := d.InlineButtons.SendButtons(ctx, tc.AccountID, chatID, text, in.Buttons)
				if err != nil {
					return fmt.Sprintf("send_buttons failed (inline mode: %s; direct send: %v). Ask the question as plain text and list the options instead.", inlineErr, err), nil
				}
				return fmt.Sprintf("sent inline buttons (msg_id=%d); the user's choice will arrive as \"[按鈕選擇] <value>\"", msgID), nil
			}},
	}
}
