package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
)

// browser_handoff: hand the persistent browser to the operator through the
// Telegram Mini App remote browser (served at /miniapp/browser, opened from
// the helper bot) when automation hits a step only a human can do.

const browserHandoffButtonLabel = "🌐 開啟機器人瀏覽器"

// browserHandoffSpecs returns the browser_handoff tool. It is appended to
// browserSpecs so it shares the browser category gating.
func browserHandoffSpecs() []Spec {
	return []Spec{
		{
			Name:     "browser_handoff",
			Category: CatBrowser,
			Desc: "Hand the persistent browser over to the human operator (管理員接手瀏覽器 / 交給人操作 / 開瀏覽器給我 / 遠端瀏覽器): " +
				"sends a clickable Telegram Mini App button 「" + browserHandoffButtonLabel + "」 into THIS chat via the helper bot's Inline Mode (when the browser Mini App short name is configured; otherwise pushes it to the operator's DM with the helper bot), " +
				"so they can see and operate the SAME persistent browser (same login state and cookies) from their phone. " +
				"Use when browser automation reaches a login page, password entry, 2FA/OTP code, CAPTCHA / Cloudflare / Turnstile human verification, " +
				"or any step only a person can complete, and whenever the operator asks to take over, open, or look at the browser. " +
				"reason (required): login, password, 2fa, captcha, verification, user_requested, or a short description. " +
				"message (optional): short instruction for the operator. " +
				"After it succeeds, tell the operator what is blocked and wait for them to reply that they finished before continuing browser automation.",
			Schema: objSchema(
				`"reason":`+strProp("why human takeover is needed: login, password, 2fa, captcha, verification, user_requested, or a brief description")+
					`,"message":`+strProp("optional short instruction shown to the operator, e.g. 請完成 Cloudflare 真人驗證並登入後台，完成後回覆我即可繼續"),
				"reason",
			),
			Run: runBrowserHandoff,
		},
	}
}

func runBrowserHandoff(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
	if d == nil || d.Store == nil {
		return "", fmt.Errorf("browser_handoff: store unavailable")
	}
	var in struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if len(strings.TrimSpace(string(args))) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("browser_handoff: bad arguments: %w", err)
		}
	}
	in.Reason = strings.TrimSpace(in.Reason)
	in.Message = strings.TrimSpace(in.Message)
	if in.Reason == "" {
		return "", fmt.Errorf("browser_handoff: reason is required (e.g. login, captcha, 2fa, user_requested)")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(d.Store.GetSetting("public_base_url")), "/")
	if baseURL == "" {
		return "browser_handoff unavailable: public_base_url is not configured in Web Admin Settings yet. " +
			"Ask the operator to set Public Base URL (HTTPS, e.g. https://agent.kzm.pw) in Web Admin Settings.", nil
	}
	if !strings.HasPrefix(strings.ToLower(baseURL), "https://") {
		return "browser_handoff unavailable: public_base_url must be an HTTPS URL for the Telegram Mini App (currently " + baseURL + "). " +
			"Ask the operator to set an HTTPS Public Base URL in Web Admin Settings.", nil
	}

	var operatorID int64
	_ = d.Store.DB().QueryRow(`SELECT COALESCE(operator_user_id, 0) FROM accounts WHERE id=?`, tc.AccountID).Scan(&operatorID)
	if operatorID <= 0 {
		return "", fmt.Errorf("browser_handoff: operator_user_id is not configured for this account; " +
			"請先在 Web Admin 帳號設定填入管理員的 Telegram user id（operator_user_id），才能把遠端瀏覽器交給管理員")
	}

	miniAppURL := baseURL + "/miniapp/browser"
	pageURL, pageTitle := currentBrowserPageIfOpen()
	pageInfo := browserHandoffPageInfo(pageURL, pageTitle)

	botUser := ""
	configured := d.InlineButtons != nil && d.InlineButtons.Configured()
	if configured {
		botUser, _ = d.InlineButtons.EnsureUsername(ctx)
	}
	botLabel := "helper bot"
	if botUser != "" {
		botLabel = "@" + botUser
	}

	logf := func(level, format string, a ...any) {
		d.Store.LogChat(level, tc.AccountID, tc.ChatID, "browser_handoff: "+fmt.Sprintf(format, a...))
	}

	prompt := browserHandoffPrompt(in.Reason, in.Message, pageURL, pageTitle)
	directLink := browserHandoffDirectLink(d, botUser)

	// 1. Preferred path: same-chat Inline Mode via the helper bot. The account
	// itself posts the helper bot's inline result into THIS chat (private or
	// group), so the operator taps the button right where they are talking to
	// the assistant and never needs to /start the helper bot. Inline keyboards
	// cannot carry web_app buttons outside the bot's own private chat, so the
	// button is a t.me Mini App direct link.
	inlineErr := ""
	if directLink == "" {
		inlineErr = "helper_bot_browser_app_short_name is not configured"
	} else if !configured {
		inlineErr = "helper_bot_token is not configured"
	} else if tc.ChatID == 0 {
		inlineErr = "no current chat"
	} else {
		sender, ok := d.Bridge.(inlineBotSender)
		switch {
		case !ok || sender == nil:
			inlineErr = "account bridge offline or does not support inline mode"
		case botUser == "":
			inlineErr = "helper bot username unknown"
		default:
			linkText := prompt + "\n若看不到按鈕，可直接點此開啟：" + directLink
			rows := [][]inlinebot.Button{{{Label: browserHandoffButtonLabel, URL: directLink}}}
			qtoken, perr := d.InlineButtons.PrepareInline(tc.AccountID, tc.ChatID, linkText, rows)
			if perr != nil {
				inlineErr = "prepare inline: " + perr.Error()
			} else if serr := sender.SendInlineBot(ctx, tc.ChatID, botUser, qtoken, 0); serr != nil {
				d.InlineButtons.CancelInline(qtoken)
				inlineErr = serr.Error()
			} else {
				logf("info", "sent same-chat inline Mini App button via %s into chat %d (reason=%s)", botLabel, tc.ChatID, in.Reason)
				recordBrowserHandoffPending(d, tc, in.Reason, in.Message)
				var sb strings.Builder
				fmt.Fprintf(&sb, "browser_handoff：已在這個聊天室透過 %s（Inline Mode）送出「%s」按鈕，點了會直接開啟遠端瀏覽器 Mini App（%s），不需要先私聊 %s 或輸入 /start。", botLabel, browserHandoffButtonLabel, directLink, botLabel)
				sb.WriteString(pageInfo)
				sb.WriteString("\n原因：" + in.Reason)
				if in.Message != "" {
					sb.WriteString("\n給管理員的說明：" + in.Message)
				}
				sb.WriteString("\n請現在回覆管理員：說明目前卡在哪一步、需要他在遠端瀏覽器完成什麼，並請他直接點這個聊天室裡的「" + browserHandoffButtonLabel +
					"」按鈕接手操作；然後暫停瀏覽器自動化，等管理員回覆完成後，再接著用同一個持久化瀏覽器（共用登入狀態與 Cookie）繼續。")
				return sb.String(), nil
			}
		}
	}
	if directLink != "" {
		logf("warn", "same-chat inline button unavailable (%s); falling back to helper bot DM", inlineErr)
	}

	fallback := func(why string) (string, error) {
		logf("warn", "could not push Mini App button to operator %d (%s)", operatorID, why)
		var sb strings.Builder
		fmt.Fprintf(&sb, "browser_handoff：尚未能直接推播到 %s（%s；管理員可能還沒跟 helper bot 開過私聊，或 helper bot 尚未設定）。", botLabel, why)
		sb.WriteString(pageInfo)
		fmt.Fprintf(&sb, "\n請在回覆中請管理員先私聊 %s 並輸入 /browser 開啟遠端瀏覽器完成操作", botLabel)
		if in.Message != "" {
			sb.WriteString("（需要做的事：" + in.Message + "）")
		}
		sb.WriteString("，完成後再回覆繼續。")
		if directLink != "" {
			sb.WriteString("\n若管理員已設定 Mini App 直連，也可附上這個連結讓管理員在同一個聊天室直接開啟：" + directLink)
		}
		sb.WriteString("\n（原因：" + in.Reason + "）")
		return sb.String(), nil
	}

	// 2. Fallback: helper bot direct sendMessage with a web_app button into the
	// operator's private chat with the helper bot (requires the operator to
	// have started the helper bot).
	if !configured {
		return fallback("helper_bot_token is not configured")
	}

	rows := [][]inlinebot.Button{{{Label: browserHandoffButtonLabel, WebAppURL: miniAppURL}}}
	if _, err := d.InlineButtons.SendButtons(ctx, tc.AccountID, operatorID, prompt, rows); err != nil {
		return fallback(err.Error())
	}
	logf("info", "pushed Mini App button to operator %d via %s (reason=%s)", operatorID, botLabel, in.Reason)
	recordBrowserHandoffPending(d, tc, in.Reason, in.Message)

	var sb strings.Builder
	fmt.Fprintf(&sb, "browser_handoff：已透過 %s 把「%s」Mini App 按鈕推播到管理員與 %s 的私聊。", botLabel, browserHandoffButtonLabel, botLabel)
	sb.WriteString(pageInfo)
	sb.WriteString("\n原因：" + in.Reason)
	if in.Message != "" {
		sb.WriteString("\n給管理員的說明：" + in.Message)
	}
	sb.WriteString("\n請現在回覆管理員：說明目前卡在哪一步、需要他在遠端瀏覽器完成什麼，並請他點 " + botLabel +
		" 私聊裡的「" + browserHandoffButtonLabel + "」按鈕接手操作；然後暫停瀏覽器自動化，等管理員回覆完成後，再接著用同一個持久化瀏覽器（共用登入狀態與 Cookie）繼續。")
	return sb.String(), nil
}

// browserHandoffPrompt is the text shown above the handoff button: one or two
// casual sentences, like a person asking for help, without status symbols.
func browserHandoffPrompt(reason, message, pageURL, pageTitle string) string {
	var sb strings.Builder
	if message != "" {
		sb.WriteString(message)
	} else {
		sb.WriteString(browserHandoffCasualAsk(reason))
	}
	sb.WriteString("\n點下面的按鈕就能直接接手我這邊的瀏覽器，弄好回來跟我說一聲，我再接著處理。")
	return sb.String()
}

func browserHandoffCasualAsk(reason string) string {
	r := strings.ToLower(strings.TrimSpace(reason))
	switch {
	case strings.Contains(r, "captcha") || strings.Contains(r, "驗證碼") || strings.Contains(r, "verification") || strings.Contains(r, "verify"):
		return "這邊卡在驗證，我自己過不了，可以麻煩你幫我處理一下嗎？"
	case strings.Contains(r, "2fa") || strings.Contains(r, "otp") || strings.Contains(r, "sms"):
		return "這邊要輸入驗證碼，可以麻煩你幫我填一下嗎？"
	case strings.Contains(r, "login") || strings.Contains(r, "password") || strings.Contains(r, "登入"):
		return "這邊卡在登入，可以麻煩你幫我登入一下嗎？"
	case strings.Contains(r, "user_requested"):
		return "瀏覽器交給你操作。"
	}
	return "這邊有一步我自己弄不了，可以麻煩你接手一下嗎？"
}

func browserHandoffPageInfo(pageURL, pageTitle string) string {
	if pageURL == "" && pageTitle == "" {
		return "\n目前瀏覽器：尚未開啟任何頁面（管理員開啟後可自行輸入網址）。"
	}
	return "\n目前瀏覽器頁面：" + strings.TrimSpace(pageTitle+" "+pageURL)
}

// SendBrowserHandoff lets the pipeline send the handoff button itself when a
// run stopped on a human-only browser step without calling browser_handoff.
func SendBrowserHandoff(ctx context.Context, d *Deps, tc core.ToolContext, reason, message string) (string, error) {
	b, _ := json.Marshal(map[string]string{"reason": reason, "message": message})
	return runBrowserHandoff(ctx, d, tc, b)
}

// browserHandoffDirectLink returns a t.me Mini App direct link only when the
// operator explicitly configured a browser Mini App short name
// (helper_bot_browser_app_short_name). helper_bot_app_short_name belongs to the
// secret-input form, so it is deliberately not reused here.
func browserHandoffDirectLink(d *Deps, botUser string) string {
	short := strings.TrimSpace(d.Store.GetSetting("helper_bot_browser_app_short_name"))
	if short == "" || botUser == "" {
		return ""
	}
	return fmt.Sprintf("https://t.me/%s/%s", botUser, short)
}

// currentBrowserPageIfOpen returns the URL and title of the persistent browser
// only if it is already running. It never launches the browser and never fails
// the caller: errors just yield empty strings.
func currentBrowserPageIfOpen() (pageURL, title string) {
	browserMu.Lock()
	bctx := browserCtx
	browserMu.Unlock()
	if bctx == nil || bctx.Err() != nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	loc, err := chromedp.Run(ctx, chromedp.Location())
	if err != nil {
		return "", ""
	}
	t, _ := chromedp.Run(ctx, chromedp.Title())
	loc = strings.TrimSpace(loc)
	if loc == "" || strings.EqualFold(loc, "about:blank") {
		return "", ""
	}
	return loc, strings.TrimSpace(t)
}
