package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

func needBridge(d *Deps) (core.Bridge, error) {
	if d.Bridge == nil || !d.Bridge.Connected() {
		return nil, fmt.Errorf("telegram account is not connected")
	}
	return d.Bridge, nil
}

func telegramSpecs() []Spec {
	return []Spec{
		{Name: "tg_send_message", Category: CatTelegram, Desc: "Send a Telegram message to a chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"text":`+strProp("message text")+`,"reply_to":`+intProp("reply to msg id, 0=none"), "chat_id", "text"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				clean := core.SanitizeOutgoingText(argStr(args, "text"))
				if clean == "" {
					return "", fmt.Errorf("text is empty after sanitizing")
				}
				id, err := b.SendText(ctx, argInt(args, "chat_id"), clean, int(argInt(args, "reply_to")))
				return fmt.Sprintf("sent msg_id=%d", id), err
			}},
		{Name: "tg_edit_message", Category: CatTelegram, Desc: "Edit a sent Telegram message",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"msg_id":`+intProp("message id")+`,"text":`+strProp("new text"), "chat_id", "msg_id", "text"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				clean := core.SanitizeOutgoingText(argStr(args, "text"))
				if clean == "" {
					return "", fmt.Errorf("text is empty after sanitizing")
				}
				return "edited", b.EditText(ctx, argInt(args, "chat_id"), int(argInt(args, "msg_id")), clean)
			}},
		{Name: "tg_delete_message", Category: CatTelegram, Desc: "Delete Telegram message(s)",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"msg_id":`+intProp("message id"), "chat_id", "msg_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "deleted", b.DeleteMessages(ctx, argInt(args, "chat_id"), []int{int(argInt(args, "msg_id"))})
			}},
		{Name: "tg_react", Category: CatChat, Desc: "React to a Telegram message with an emoji",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"msg_id":`+intProp("message id")+`,"emoji":`+strProp("emoji"), "chat_id", "msg_id", "emoji"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "reacted", b.React(ctx, argInt(args, "chat_id"), int(argInt(args, "msg_id")), argStr(args, "emoji"))
			}},
		{Name: "tg_dialogs", Category: CatTelegram, ReadOnly: true, Desc: "List Telegram dialogs (chats)",
			Schema: objSchema(`"limit":` + intProp("max dialogs")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				limit := int(argInt(args, "limit"))
				if limit <= 0 {
					limit = 50
				}
				ds, err := b.Dialogs(ctx, limit)
				if err != nil {
					return "", err
				}
				return jsonOut(ds)
			}},
		{Name: "tg_history", Category: CatTelegram, ReadOnly: true, Desc: "Read recent history of a Telegram chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"limit":`+intProp("max messages"), "chat_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				limit := int(argInt(args, "limit"))
				if limit <= 0 {
					limit = 50
				}
				hs, err := b.History(ctx, argInt(args, "chat_id"), limit)
				if err != nil {
					return "", err
				}
				return jsonOut(hs)
			}},
		{Name: "tg_search", Category: CatTelegram, ReadOnly: true, Desc: "Search messages in a chat, or globally when chat_id=0",
			Schema: objSchema(`"chat_id":`+intProp("chat id, 0=global")+`,"query":`+strProp("search text")+`,"limit":`+intProp("max"), "query"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				limit := int(argInt(args, "limit"))
				if limit <= 0 {
					limit = 30
				}
				var hs []core.HistoryMessage
				if cid := argInt(args, "chat_id"); cid != 0 {
					hs, err = b.Search(ctx, cid, argStr(args, "query"), limit)
				} else {
					hs, err = b.GlobalSearch(ctx, argStr(args, "query"), limit)
				}
				if err != nil {
					return "", err
				}
				return jsonOut(hs)
			}},
		{Name: "tg_download_media", Category: CatTelegram, ConcurrentSafe: true,
			Desc:   "Download a Telegram file or image attachment on demand by chat_id and msg_id. Returns local path and metadata for file_read or view_image.",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"msg_id":`+intProp("message id")+`,"account_id":`+strProp("optional account id (defaults to current account)"), "chat_id", "msg_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				acctID := strings.TrimSpace(argStr(args, "account_id"))
				var (
					b   core.Bridge
					err error
				)
				if acctID != "" && acctID != tc.AccountID {
					if d.BridgeFor == nil {
						return "", fmt.Errorf("telegram account %q is not available", acctID)
					}
					var ok bool
					b, ok = d.BridgeFor(acctID)
					if !ok || b == nil {
						return "", fmt.Errorf("telegram account %q is not connected", acctID)
					}
				} else {
					b, err = needBridge(d)
					if err != nil {
						return "", err
					}
				}
				chatID := argInt(args, "chat_id")
				msgID := int(argInt(args, "msg_id"))
				if chatID == 0 || msgID <= 0 {
					return "", fmt.Errorf("chat_id and positive msg_id are required")
				}
				dm, err := b.DownloadMedia(ctx, chatID, msgID)
				if err != nil {
					return "", err
				}
				return jsonOut(dm)
			}},
		{Name: "tg_send_photo", Category: CatTelegram, Desc: "Send a photo file to a chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"path":`+strProp("local file path")+`,"caption":`+strProp("caption"), "chat_id", "path"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				path, err := d.checkPath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "sent", b.SendPhoto(ctx, argInt(args, "chat_id"), path, argStr(args, "caption"))
			}},
		{Name: "tg_send_document", Category: CatTelegram, Desc: "Send a document file to a chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"path":`+strProp("local file path")+`,"caption":`+strProp("caption"), "chat_id", "path"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				path, err := d.checkPath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "sent", b.SendDocument(ctx, argInt(args, "chat_id"), path, argStr(args, "caption"))
			}},
		{Name: "tg_join_chat", Category: CatTelegram, Desc: "Join a chat by invite link or username",
			Schema: objSchema(`"link":`+strProp("t.me link or @username"), "link"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "joined", b.JoinChat(ctx, argStr(args, "link"))
			}},
		{Name: "tg_leave_chat", Category: CatTelegram, Desc: "Leave a chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id"), "chat_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "left", b.LeaveChat(ctx, argInt(args, "chat_id"))
			}},
		{Name: "tg_kick_user", Category: CatTelegram, Desc: "Kick (and optionally ban) a user from a group",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"user_id":`+intProp("user id")+`,"ban":`+boolProp("ban permanently"), "chat_id", "user_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "kicked", b.KickUser(ctx, argInt(args, "chat_id"), argInt(args, "user_id"), argBool(args, "ban"))
			}},
		{Name: "tg_pin_message", Category: CatTelegram, Desc: "Pin a message in a chat",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"msg_id":`+intProp("message id"), "chat_id", "msg_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "pinned", b.PinMessage(ctx, argInt(args, "chat_id"), int(argInt(args, "msg_id")))
			}},
		{Name: "tg_send_poll", Category: CatTelegram, Desc: "Send a poll; options separated by |",
			Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"question":`+strProp("question")+`,"options":`+strProp("options separated by |"), "chat_id", "question", "options"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				opts := strings.Split(argStr(args, "options"), "|")
				return "poll sent", b.SendPoll(ctx, argInt(args, "chat_id"), argStr(args, "question"), opts)
			}},
		{Name: "tg_update_profile", Category: CatTelegram, Desc: "Update own profile name/bio",
			Schema: objSchema(`"first_name":` + strProp("first name") + `,"last_name":` + strProp("last name") + `,"bio":` + strProp("bio")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				b, err := needBridge(d)
				if err != nil {
					return "", err
				}
				return "updated", b.UpdateProfile(ctx, argStr(args, "first_name"), argStr(args, "last_name"), argStr(args, "bio"))
			}},
	}
}

func hostSpecs() []Spec {
	return []Spec{
		{Name: "bash", Category: CatHost, Desc: "Run a bash command on the host to inspect or query the system: read the database (SQL SELECT; check the schema first with information_schema.columns before querying a table you have not inspected, and never guess table or column names), logs, services, files and source code; check system capabilities, accounts, roles and permissions, e.g. whether an account/admin can be added (destructive commands are blocked, sudo needs operator confirmation)",
			Schema: objSchema(`"command":`+strProp("bash command")+`,"timeout_seconds":`+intProp("timeout, default 120"), "command"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				cmd := argStr(args, "command")
				if d.DataDir != "" && strings.Contains(cmd, d.DataDir) {
					return "", fmt.Errorf("敏感路徑封鎖（data 目錄，操作者觸發亦封鎖）: %s", d.DataDir)
				}
				risk, reason := ClassifyBash(cmd)
				if risk == RiskBlocked {
					return "", fmt.Errorf("%s", reason)
				}
				if risk == RiskSudo {
					if d.RequestApproval == nil {
						return "", fmt.Errorf("%s (no approval channel)", reason)
					}
					// Payload is the command verbatim: it doubles as
					// the comparable pattern for approval grants.
					id, err := d.RequestApproval(ctx, tc, "sudo", cmd)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("approval requested id=%s; operator must approve in private chat, then re-run", id), nil
				}
				timeout := time.Duration(argInt(args, "timeout_seconds")) * time.Second
				if timeout <= 0 {
					timeout = 120 * time.Second
				}
				if timeout > bashToolExecTimeout {
					timeout = bashToolExecTimeout
				}
				cctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				c := exec.CommandContext(cctx, "bash", "-lc", cmd)
				killProcessGroupOnCancel(c)
				if d.Workspace != "" {
					c.Dir = d.Workspace
				}
				out, err := c.CombinedOutput()
				text := string(out)
				if len(text) > 12000 {
					text = text[:12000] + "\n...[truncated]"
				}
				if hint := schemaHintForSQLError(ctx, cmd, text); hint != "" {
					text += hint
				}
				if err != nil {
					return text, fmt.Errorf("exit: %w", err)
				}
				return text, nil
			}},
		{Name: "file_read", Category: CatHost, ConcurrentSafe: true,
			Desc:   "Read a local file (supports text/code/JSON/CSV/MD/YAML/XML/HTML, Office .docx/.xlsx/.pptx, .pdf, .zip listing, image hints, and binary summaries)",
			Schema: objSchema(`"path":`+strProp("file path"), "path"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				path, err := d.checkReadablePath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				return readFileSmart(ctx, path)
			}},
		{Name: "file_write", Category: CatHost, Desc: "Write a local file (creates parent dirs)",
			Schema: objSchema(`"path":`+strProp("file path")+`,"content":`+strProp("content"), "path", "content"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				p, err := d.checkPath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return "", err
				}
				return "written", os.WriteFile(p, []byte(argStr(args, "content")), 0o644)
			}},
		{Name: "file_list", Category: CatHost, ConcurrentSafe: true, Desc: "List a directory",
			Schema: objSchema(`"path":`+strProp("directory path"), "path"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				path, err := d.checkPath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				entries, err := os.ReadDir(path)
				if err != nil {
					return "", err
				}
				var lines []string
				for _, e := range entries {
					kind := "file"
					if e.IsDir() {
						kind = "dir"
					}
					lines = append(lines, kind+" "+e.Name())
				}
				return strings.Join(lines, "\n"), nil
			}},
	}
}

var tagRe = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)
var wsRe = regexp.MustCompile(`\s+`)

func fetchText(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; tgagent/1.0)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	text := tagRe.ReplaceAllString(string(body), " ")
	text = wsRe.ReplaceAllString(text, " ")
	text = strings.TrimSpace(text)
	if len(text) > 12000 {
		text = text[:12000]
	}
	return fmt.Sprintf("HTTP %d\n%s", resp.StatusCode, text), nil
}

func webSpecs() []Spec {
	return []Spec{
		{Name: "web_fetch", Category: CatChat, ReadOnly: true, Desc: "Fetch a web page and return its text",
			Schema: objSchema(`"url":`+strProp("URL"), "url"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				return fetchText(ctx, argStr(args, "url"))
			}},
		{Name: "web_search", Category: CatChat, ReadOnly: true, Desc: "Search the web",
			Schema: objSchema(`"query":`+strProp("search query"), "query"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				q := url.QueryEscape(argStr(args, "query"))
				u := "https://html.duckduckgo.com/html/?q=" + q
				if d.WebSearchURL != "" {
					u = strings.ReplaceAll(d.WebSearchURL, "{query}", q)
				}
				return fetchText(ctx, u)
			}},
	}
}

func memorySpecs() []Spec {
	return []Spec{
		{Name: "memory_propose", Category: CatChat, Desc: "Save a long-term memory immediately (active right away; operator can review/delete afterward in Admin).",
			Schema: objSchema(`"content":`+strProp("fact to remember")+`,"scope":`+strProp("private|group|global (default: current chat scope; use global only when explicitly requested by operator or clearly global)")+
				`,"replaces_id":`+strProp("optional id of an existing approved memory that this entry supersedes immediately")+`,"tags":{"type":"array","items":{"type":"string"},"description":"optional tags"}`, "content"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				scope := resolveMemoryScope(argStr(args, "scope"), tc)
				if isSubagentRun(tc) {
					// Proposal-only: replaces_id is dropped, never supersedes.
					return proposeMemoryAsSubagent(d, tc, scope, argStr(args, "content"))
				}
				source := fmt.Sprintf("%s:%d:%s", tc.Initiator, tc.SenderID, tc.SenderName)
				replaces := strings.TrimSpace(argStr(args, "replaces_id"))
				if replaces != "" {
					if _, ok := d.Memory.ValidReplaceTarget(tc.AccountID, replaces, tc.ChatID, tc.ChatType); !ok {
						replaces = ""
					}
				}
				var lt *memory.LongTerm
				var err error
				if replaces != "" {
					lt, err = d.Memory.ProposeReplacing(tc.AccountID, scope, tc.ChatID, argStr(args, "content"), source, replaces)
					if err != nil {
						return "", err
					}
					_, _ = d.Memory.ApproveMemory(lt.ID)
				} else {
					lt, err = d.Memory.AddApprovedWithTags(tc.AccountID, scope, tc.ChatID, argStr(args, "content"), source, argStrSlice(args, "tags"))
					if err != nil {
						return "", err
					}
				}
				d.Memory.EmbedMemoryAsync(lt.ID)
				notifyMemoryEdited(d, tc, lt.ID, "archival", "memory_propose", lt.Content)
				return "saved id=" + lt.ID, nil
			}},
		{Name: "memory_search", Category: CatChat, ReadOnly: true, Desc: "Full-text search of past conversation history/transcripts (chat messages) with optional roles, date range, and chat_id filters. Use archival_memory_search to search long-term memories.",
			Schema: objSchema(`"query":` + strProp("keywords") + `,"roles":{"type":"array","items":{"type":"string"},"description":"optional role filter: user, assistant"}` + `,"start_date":` + strProp("optional YYYY-MM-DD or RFC3339 start") + `,"end_date":` + strProp("optional YYYY-MM-DD or RFC3339 end") + `,"chat_id":` + intProp("optional chat_id filter, 0=all chats") + `,"limit":` + intProp("max results, default 30")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				return runHistorySearch(d, tc, args)
			}},
	}
}

func scheduleSpecs() []Spec {
	return []Spec{
		{Name: "schedule_create", Category: CatHost, Desc: "Create a scheduled task/reminder for periodic checks, reminders, or work at a set time. Choose one trigger: recurring interval_minutes (>=15), 5-field cron_expr (default timezone Asia/Taipei, e.g. '0 9 * * *'), one-shot run_at (e.g. '2026-12-22 09:00' or '+30m'), event trigger, or webhook. Delivers results to chat_id (0 = operator private chat). Manage existing schedules with schedule_list, schedule_update, schedule_toggle, schedule_trigger, schedule_delete.",
			Schema: objSchema(
				`"name":`+strProp("short task name")+
					`,"kind":`+strProp("routine|proactive|heartbeat|goal (default routine)")+
					`,"prompt":`+strProp("instruction to execute when triggered")+
					`,"chat_id":`+intProp("target Telegram chat id, 0=operator DM")+
					`,"interval_minutes":`+intProp("recurring interval >=15 (used when cron_expr and run_at are empty)")+
					`,"cron_expr":`+strProp("5-field cron expression e.g. '0 9 * * *' (daily 09:00) or '30 8 * * 1-5'")+
					`,"run_at":`+strProp("one-shot execution time: RFC3339, 'YYYY-MM-DD HH:MM', or relative '+30m'; auto-disables after running once")+
					`,"timezone":`+strProp("IANA timezone (default Asia/Taipei)")+
					`,"trigger_type":`+strProp("schedule|event|webhook (default schedule)")+
					`,"trigger_condition":`+strProp("natural language condition when trigger_type=event")+
					`,"outcome":`+strProp("goal completion criteria when kind=goal"),
				"name", "prompt"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				if ext, ok := d.Schedule.(ScheduleExtIface); ok {
					return ext.CreateRoutineFullJSON(tc.AccountID, string(args))
				}
				kind := argStr(args, "kind")
				if kind == "" {
					kind = "routine"
				}
				return d.Schedule.CreateRoutineJSON(tc.AccountID, argStr(args, "name"), kind,
					argStr(args, "prompt"), argInt(args, "chat_id"), int(argInt(args, "interval_minutes")))
			}},
		{Name: "schedule_list", Category: CatHost, ReadOnly: true, Desc: "List all scheduled routines/reminders for this account (includes id, cron_expr, run_at, timezone, next_run_at, enabled, last_status)",
			Schema: objSchema(``),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				return d.Schedule.ListRoutinesJSON(tc.AccountID)
			}},
		{Name: "schedule_update", Category: CatHost, Desc: "Update an existing routine's name, prompt, chat_id, interval_minutes, cron_expr, run_at, or timezone",
			Schema: objSchema(
				`"id":`+strProp("routine id")+
					`,"name":`+strProp("new name")+
					`,"prompt":`+strProp("new prompt")+
					`,"chat_id":`+intProp("new target chat id")+
					`,"interval_minutes":`+intProp("new interval >=15")+
					`,"cron_expr":`+strProp("new 5-field cron expression")+
					`,"run_at":`+strProp("new one-shot run_at time")+
					`,"timezone":`+strProp("new IANA timezone"),
				"id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				ext, ok := d.Schedule.(ScheduleExtIface)
				if !ok {
					return "", fmt.Errorf("scheduler update unavailable")
				}
				return ext.UpdateRoutineJSON(tc.AccountID, argStr(args, "id"), string(args))
			}},
		{Name: "schedule_toggle", Category: CatHost, Desc: "Pause (enabled=false) or resume (enabled=true) a routine by id",
			Schema: objSchema(`"id":`+strProp("routine id")+`,"enabled":`+boolProp("true to resume, false to pause"), "id", "enabled"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				ext, ok := d.Schedule.(ScheduleExtIface)
				if !ok {
					return "", fmt.Errorf("scheduler toggle unavailable")
				}
				return ext.SetEnabledJSON(tc.AccountID, argStr(args, "id"), argBool(args, "enabled"))
			}},
		{Name: "schedule_trigger", Category: CatHost, Desc: "Trigger an enabled routine immediately by id",
			Schema: objSchema(`"id":`+strProp("routine id"), "id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				ext, ok := d.Schedule.(ScheduleExtIface)
				if !ok {
					return "", fmt.Errorf("scheduler trigger unavailable")
				}
				return ext.TriggerRoutineJSON(ctx, tc.AccountID, argStr(args, "id"))
			}},
		{Name: "schedule_delete", Category: CatHost, Desc: "Delete a routine by id",
			Schema: objSchema(`"id":`+strProp("routine id"), "id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Schedule == nil {
					return "", fmt.Errorf("scheduler unavailable")
				}
				return d.Schedule.DeleteRoutineJSON(tc.AccountID, argStr(args, "id"))
			}},
	}
}

func walletSpecs() []Spec {
	return []Spec{
		{Name: "wallet_list", Category: CatWallet, ReadOnly: true, Desc: "List local wallets (label, chain, address; never private keys)",
			Schema: objSchema(``),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				return d.Wallet.ListWalletsJSON()
			}},
		{Name: "wallet_balances", Category: CatWallet, ReadOnly: true, Desc: "Get local wallet balances",
			Schema: objSchema(`"wallet_id":`+strProp("wallet id"), "wallet_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				return d.Wallet.BalancesJSON(ctx, argStr(args, "wallet_id"))
			}},
		{Name: "payment_propose", Category: CatWallet, Desc: "Propose a payment from a local hot wallet; operator must approve in private chat before anything is sent. Use only when the operator explicitly asks to pay from the local hot wallet; by default payment requests use wallet_connect_request_payment",
			Schema: objSchema(`"wallet_id":`+strProp("wallet id")+`,"asset":`+strProp("TRX|USDT|ETH|USDC")+`,"to_address":`+strProp("recipient")+`,"amount":`+strProp("decimal amount"), "wallet_id", "asset", "to_address", "amount"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				out, err := d.Wallet.ProposeJSON(ctx, argStr(args, "wallet_id"), argStr(args, "asset"),
					argStr(args, "to_address"), argStr(args, "amount"), tc.Initiator, tc.ChatID, tc.TaskID)
				if err != nil {
					return "", err
				}
				// Inside a background dispatch task: park in
				// waiting_approval (awakeable) instead of ending the
				// turn blind. The operator's private-chat approve/deny
				// signals the task with the outcome; payment itself
				// still executes only through the existing gate.
				if tc.TaskID != "" && d.TaskQuestion != nil && d.Store != nil {
					var intent struct {
						ID     string `json:"id"`
						Status string `json:"status"`
					}
					// ProposeJSON appends a human note after the JSON.
					raw := out
					if i := strings.Index(raw, "\n"); i >= 0 {
						raw = raw[:i]
					}
					if json.Unmarshal([]byte(raw), &intent) == nil && intent.ID != "" &&
						(intent.Status == "pending" || intent.Status == "proposed" || intent.Status == "") {
						_ = d.Store.SetSetting("payment_task:"+intent.ID, tc.TaskID)
						parked, perr := d.TaskQuestion(ctx, tc,
							"付款待 operator 私訊核准（intent "+intent.ID+"）："+out, nil, true)
						if perr == nil {
							return parked, nil
						}
					}
				}
				return out, nil
			}},
		{Name: "wallet_connect_request_payment", Category: CatWallet, Desc: "Preferred way to request a crypto payment or transfer: WalletConnect v2 (no server private key needed). Sends a QR code + MetaMask/Trust/OKX/TokenPocket deep links directly to Telegram so the user connects and signs in their own wallet. Track or cancel with wallet_connect_status, wallet_connect_list, wallet_connect_cancel. Never sign or spend from a hot wallet without confirmation.",
			Schema: objSchema(
				`"chain":`+strProp("eth|bsc|polygon|arbitrum|base|optimism|sepolia|tron")+
					`,"token":`+strProp("ETH|USDT|USDC|BNB|POL|TRX (defaults to chain native asset)")+
					`,"to_address":`+strProp("recipient wallet address")+
					`,"amount":`+strProp("decimal amount e.g. '10.5'")+
					`,"memo":`+strProp("optional payment description / note")+
					`,"token_address":`+strProp("optional custom ERC-20/TRC-20 token contract address")+
					`,"token_decimals":`+intProp("optional custom token decimals (default 6)")+
					`,"expiry_minutes":`+intProp("optional request expiry in minutes (default 10, max 30)"),
				"chain", "to_address", "amount"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				wc, ok := d.Wallet.(WalletConnectIface)
				if !ok {
					return "", fmt.Errorf("walletconnect unavailable")
				}
				return wc.WCRequestPaymentJSON(ctx, tc.AccountID, tc.ChatID, string(args))
			}},
		{Name: "wallet_connect_status", Category: CatWallet, ReadOnly: true, Desc: "Check status and tx_hash of a WalletConnect payment request by id",
			Schema: objSchema(`"id":`+strProp("WalletConnect payment request id"), "id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				wc, ok := d.Wallet.(WalletConnectIface)
				if !ok {
					return "", fmt.Errorf("walletconnect unavailable")
				}
				return wc.WCStatusJSON(argStr(args, "id"))
			}},
		{Name: "wallet_connect_list", Category: CatWallet, ReadOnly: true, Desc: "List recent WalletConnect payment requests",
			Schema: objSchema(`"limit":` + intProp("max items (default 20)")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				wc, ok := d.Wallet.(WalletConnectIface)
				if !ok {
					return "", fmt.Errorf("walletconnect unavailable")
				}
				return wc.WCListJSON(int(argInt(args, "limit")))
			}},
		{Name: "wallet_connect_cancel", Category: CatWallet, Desc: "Cancel a pending WalletConnect payment request by id",
			Schema: objSchema(`"id":`+strProp("WalletConnect payment request id"), "id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Wallet == nil {
					return "", fmt.Errorf("wallet unavailable")
				}
				wc, ok := d.Wallet.(WalletConnectIface)
				if !ok {
					return "", fmt.Errorf("walletconnect unavailable")
				}
				return wc.WCCancelJSON(argStr(args, "id"))
			}},
	}
}
