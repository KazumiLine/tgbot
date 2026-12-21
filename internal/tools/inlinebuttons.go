package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
)

// InlineButtonsIface is implemented by internal/inlinebot.Service.
type InlineButtonsIface interface {
	Configured() bool
	SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]inlinebot.Button) (int, error)
}

func inlineButtonSpecs() []Spec {
	btn := `{"type":"object","properties":{"label":{"type":"string","description":"button text shown to the user"},` +
		`"value":{"type":"string","description":"text sent back to you when pressed (defaults to label)"},` +
		`"url":{"type":"string","description":"optional link; makes this a URL button instead of a callback button"}},"required":["label"]}`
	return []Spec{
		{Name: "send_buttons", Category: CatChat,
			Desc: "Send a message with clickable Telegram inline buttons (via the helper bot configured in Settings). " +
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
				msgID, err := d.InlineButtons.SendButtons(ctx, tc.AccountID, chatID, strings.TrimSpace(in.Text), in.Buttons)
				if err != nil {
					return fmt.Sprintf("send_buttons failed: %v. If the helper bot cannot reach this chat (user never /start'ed it, or bot not in the group), ask as plain text instead.", err), nil
				}
				return fmt.Sprintf("sent inline buttons (msg_id=%d); the user's choice will arrive as \"[按鈕選擇] <value>\"", msgID), nil
			}},
	}
}
