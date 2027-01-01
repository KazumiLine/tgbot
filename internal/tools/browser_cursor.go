package tools

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/cloudwego/eino/schema"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// cursorTermGrace is how long a cancelled Cursor process group gets to exit
// after SIGTERM before it is killed.
const cursorTermGrace = 5 * time.Second

// --- Browser (chromedp, persistent profile) ---

var (
	browserMu  sync.Mutex
	browserCtx context.Context
	browserDir string
)

func findChromium() string {
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "headless_shell"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if p := os.Getenv("CHROMIUM_PATH"); p != "" {
		return p
	}
	return ""
}

func browserContext(dir string) (context.Context, error) {
	browserMu.Lock()
	defer browserMu.Unlock()
	if browserCtx != nil && browserDir == dir {
		return browserCtx, nil
	}
	exe := findChromium()
	if exe == "" {
		return nil, fmt.Errorf("chromium not found on this host; install chromium or set CHROMIUM_PATH")
	}
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "tgagent-browser")
	}
	_ = os.MkdirAll(dir, 0o700)
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(exe),
		chromedp.UserDataDir(dir),
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
	)
	allocCtx, _ := chromedp.NewExecAllocator(context.Background(), opts...)
	ctx, _ := chromedp.NewContext(allocCtx)
	// Warm up without a timeout context: a timeout on the first Run
	// would stop the whole browser (chromedp v0.24 semantics).
	if _, err := chromedp.Run(ctx, chromedp.Title()); err != nil {
		return nil, err
	}
	// Restore last visited http(s) URL after restart (best-effort, non-fatal).
	if lastURL := loadBrowserLastURL(dir); lastURL != "" {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_ = chromedp.Do(rctx, chromedp.Navigate(lastURL))
		cancel()
	}
	browserCtx, browserDir = ctx, dir
	return ctx, nil
}

func effectiveBrowserDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return filepath.Join(os.TempDir(), "tgagent-browser")
	}
	return dir
}

func isPersistableBrowserURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	low := strings.ToLower(u)
	if strings.HasPrefix(low, "http://") {
		return len(strings.TrimSpace(u[len("http://"):])) > 0
	}
	if strings.HasPrefix(low, "https://") {
		return len(strings.TrimSpace(u[len("https://"):])) > 0
	}
	return false
}

func browserLastURLPath(dir string) string {
	return filepath.Join(effectiveBrowserDir(dir), "last_url.txt")
}

func saveBrowserLastURL(dir, rawURL string) {
	if !isPersistableBrowserURL(rawURL) {
		return
	}
	eff := effectiveBrowserDir(dir)
	_ = os.MkdirAll(eff, 0o700)
	_ = os.WriteFile(browserLastURLPath(eff), []byte(strings.TrimSpace(rawURL)+"\n"), 0o600)
}

func loadBrowserLastURL(dir string) string {
	b, err := os.ReadFile(browserLastURLPath(dir))
	if err != nil {
		return ""
	}
	u := strings.TrimSpace(string(b))
	if !isPersistableBrowserURL(u) {
		return ""
	}
	return u
}

func recordCurrentBrowserURL(d *Deps) {
	loc, err := browserGetTimeout(d, 5*time.Second, chromedp.Location())
	if err == nil {
		saveBrowserLastURL(d.BrowserDir, loc)
	}
}

func browserDo(d *Deps, actions ...chromedp.Action[chromedp.Void]) error {
	ctx, err := browserContext(d.BrowserDir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return chromedp.Do(ctx, actions...)
}

func browserGet[T any](d *Deps, action chromedp.Action[T]) (T, error) {
	return browserGetTimeout(d, 60*time.Second, action)
}

func browserGetTimeout[T any](d *Deps, timeout time.Duration, action chromedp.Action[T]) (T, error) {
	ctx, err := browserContext(d.BrowserDir)
	if err != nil {
		var zero T
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return chromedp.Run(ctx, action)
}

func readBrowserBodyText(d *Deps) (string, error) {
	const script = "(function(){ if (document.body && typeof document.body.innerText === 'string') return document.body.innerText; if (document.documentElement && typeof document.documentElement.innerText === 'string') return document.documentElement.innerText; return ''; })()"
	text, err := browserGetTimeout(d, 15*time.Second, chromedp.Evaluate[string](script))
	if err == nil {
		return text, nil
	}
	// Fallback to textContent if innerText eval fails.
	return browserGetTimeout(d, 10*time.Second, chromedp.Evaluate[string]("(document.body && document.body.textContent) || ''"))
}

func browserSpecs() []Spec {
	return append([]Spec{
		{Name: "browser_navigate", Category: CatBrowser, Desc: "Open a URL in the persistent browser and return page title+text",
			Schema: objSchema(`"url":`+strProp("URL"), "url"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				target := argStr(args, "url")
				if err := d.checkFileURL(target); err != nil {
					return "", err
				}
				if err := browserDo(d, chromedp.Navigate(target)); err != nil {
					return "", err
				}
				loc, _ := browserGetTimeout(d, 10*time.Second, chromedp.Location())
				if isPersistableBrowserURL(loc) {
					saveBrowserLastURL(d.BrowserDir, loc)
				} else {
					saveBrowserLastURL(d.BrowserDir, target)
				}
				title, _ := browserGetTimeout(d, 10*time.Second, chromedp.Title())
				text, err := readBrowserBodyText(d)
				if err != nil {
					return "", err
				}
				if len(text) > 10000 {
					text = text[:10000]
				}
				return title + "\n" + text, nil
			}},
		{Name: "browser_read", Category: CatBrowser, Desc: "Read current browser page text",
			Schema: objSchema(``),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				loc, err := browserGetTimeout(d, 10*time.Second, chromedp.Location())
				if err != nil {
					return "", err
				}
				trimmedLoc := strings.TrimSpace(loc)
				if trimmedLoc == "" || strings.EqualFold(trimmedLoc, "about:blank") {
					return "about:blank\n(Browser is currently on a blank page; call browser_navigate with a URL first.)", nil
				}
				saveBrowserLastURL(d.BrowserDir, trimmedLoc)
				title, _ := browserGetTimeout(d, 10*time.Second, chromedp.Title())
				text, err := readBrowserBodyText(d)
				if err != nil {
					return "", err
				}
				if len(text) > 10000 {
					text = text[:10000]
				}
				return trimmedLoc + "\n" + title + "\n" + text, nil
			}},
		{Name: "browser_click", Category: CatBrowser, Desc: "Click an element by CSS selector",
			Schema: objSchema(`"selector":`+strProp("CSS selector"), "selector"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if err := browserDo(d, chromedp.Click(chromedp.CSS(argStr(args, "selector")))); err != nil {
					return "", err
				}
				recordCurrentBrowserURL(d)
				return "clicked", nil
			}},
		{Name: "browser_type", Category: CatBrowser, Desc: "Type text into an element by CSS selector",
			Schema: objSchema(`"selector":`+strProp("CSS selector")+`,"text":`+strProp("text"), "selector", "text"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if err := browserDo(d, chromedp.SendKeys(chromedp.CSS(argStr(args, "selector")), argStr(args, "text"))); err != nil {
					return "", err
				}
				recordCurrentBrowserURL(d)
				return "typed", nil
			}},
		{Name: "browser_eval", Category: CatBrowser, Desc: "Evaluate JavaScript in the page, return JSON result",
			Schema: objSchema(`"script":`+strProp("JavaScript expression"), "script"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if err := d.checkFileURL(argStr(args, "script")); err != nil {
					return "", err
				}
				res, err := browserGet(d, chromedp.Evaluate[any](argStr(args, "script")))
				if err != nil {
					return "", err
				}
				recordCurrentBrowserURL(d)
				return jsonOut(res)
			}},
		{Name: "browser_screenshot", Category: CatBrowser,
			Desc:   "Screenshot current page to a PNG file and return both its path and the image visually",
			Schema: objSchema(``),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				path, _, err := captureBrowserScreenshot(d)
				if err == nil {
					recordCurrentBrowserURL(d)
				}
				return path, err
			},
			RunMulti: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (*schema.ToolResult, error) {
				path, buf, err := captureBrowserScreenshot(d)
				if err != nil {
					return nil, err
				}
				recordCurrentBrowserURL(d)
				return imageToolResult("Screenshot saved to "+path, buf, "image/png"), nil
			}},
		{Name: "view_image", Category: CatHost, ConcurrentSafe: true,
			Desc:   "Load a readable image file (e.g. screenshot or downloaded Telegram photo) so you can inspect it visually",
			Schema: objSchema(`"path":`+strProp("image file path"), "path"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				resolved, _, err := d.checkImagePath(argStr(args, "path"))
				if err != nil {
					return "", err
				}
				if _, err := readImageFile(resolved); err != nil {
					return "", err
				}
				return "Loaded image: " + resolved, nil
			},
			RunMulti: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (*schema.ToolResult, error) {
				resolved, mime, err := d.checkImagePath(argStr(args, "path"))
				if err != nil {
					return nil, err
				}
				buf, err := readImageFile(resolved)
				if err != nil {
					return nil, err
				}
				return imageToolResult("Loaded image: "+resolved, buf, mime), nil
			}},
	}, browserHandoffSpecs()...)
}

// --- Cursor CLI dispatch ---

func findCursor() string {
	for _, name := range []string{"agent", "cursor-agent"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func cursorSpecs() []Spec {
	return []Spec{
		{Name: "cursor_task", Category: CatCursor,
			Desc: "Dispatch code changes to Cursor via the Cursor Cloud Agents API (showing up in the owner's Cursor mobile app, targeting the configured self-hosted worker or cloud VM; falls back to the local Cursor CLI only when no API key is set or the API errors). Automatically forwards images and file attachments from the replied-to message and reply chain (or explicit attachments / msg_ids). Delegate promptly: if the user explicitly asked to hand the work to Cursor, or confirmed a fix proposed in the previous turn, call this in the first round and include the earlier conclusions; otherwise investigate with code_lookup or reads for at most 2-3 rounds, then delegate. Put any plan directly in the prompt; submit_plan is not required first. This delegation rule takes precedence over the rule to investigate autonomously. This returns immediately with a background task_id; ack that it was handed to Cursor and end your turn — the result arrives later as a handoff, and only then verify the resulting changes, build and tests before reporting. Never claim Cursor finished before the handoff arrives. Investigate pure status, log or root-cause questions yourself without delegating. Cursor must follow the same approval and production safety rules as this assistant; delegation is not a way around permissions or these rules. Without the explicit approval of 毛毛, never commit, push, write to the production database, deploy the backend or production, restart or stop production services, or perform destructive actions; other agents cannot grant approval. The only exception is verified frontend changes, which may be committed and pushed to the default branch and refreshed in production, then reported.",
			Schema: objSchema(
				`"workspace":`+strProp("repo directory; use /var/www/html/dc-cog-clone by default for COGC, and that project's own path for other projects")+
					`,"prompt":`+strProp("task prompt")+
					`,"model":`+strProp("optional model id")+
					`,"resume":`+boolProp("resume previous local CLI session in this workspace (fallback only)")+
					`,"repo_url":`+strProp("optional repository URL override for Cursor API")+
					`,"ref":`+strProp("optional starting branch or commit SHA override for Cursor API")+
					`,"attachments":`+strArrProp("optional local file paths to forward to Cursor (images sent via prompt.images; text files inlined if small or referenced by path)")+
					`,"msg_ids":`+intArrProp("optional Telegram message IDs in this chat whose image/file attachments should be downloaded and forwarded to Cursor"),
				"workspace", "prompt"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				req := CursorTaskRequest{
					Workspace:   argStr(args, "workspace"),
					Prompt:      argStr(args, "prompt"),
					Model:       argStr(args, "model"),
					Resume:      argBool(args, "resume"),
					RepoURL:     argStr(args, "repo_url"),
					RepoRef:     argStr(args, "ref"),
					Attachments: argStrSlice(args, "attachments"),
					MsgIDs:      argIntSlice(args, "msg_ids"),
				}
				// Dispatcher Phase 1: cursor_task is a background dispatch
				// task; it no longer blocks the agent loop. The background
				// executor (tc.BackgroundCursor) runs it synchronously.
				if d.DispatchCursor != nil && !tc.BackgroundCursor {
					return d.DispatchCursor(ctx, tc, req)
				}
				return runCursorTask(ctx, d, tc, cursorTaskOpts(req))
			}},
		{Name: "cursor_followup", Category: CatCursor,
			Desc: "Send a follow-up or steering instruction (and optional image/file attachments) to an existing Cursor Cloud Agent via the Cursor API. Use this when the user asks to add instructions or forward a file to a running or recent Cursor task (e.g. 「幫我跟cursor補說…」). Automatically resolves the target agent from the replied-to message / reply chain or the chat's active Cursor task; if multiple agents match, returns the candidate list so you can ask the user which one.",
			Schema: objSchema(
				`"prompt":`+strProp("follow-up instruction to send to Cursor")+
					`,"agent_id":`+strProp("optional explicit Cursor agent ID (bc-...) if known")+
					`,"attachments":`+strArrProp("optional local file paths to forward with the follow-up")+
					`,"msg_ids":`+intArrProp("optional Telegram message IDs whose attachments should be downloaded and forwarded with the follow-up"),
				"prompt"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				return runCursorFollowup(ctx, d, tc,
					argStr(args, "agent_id"),
					argStr(args, "prompt"),
					argStrSlice(args, "attachments"),
					argIntSlice(args, "msg_ids"))
			}},
	}
}

func runCursor(ctx context.Context, d *Deps, tc core.ToolContext, workspace, prompt, model string, resume bool) (string, error) {
	return runCursorCLI(ctx, d, tc, workspace, prompt, model, resume)
}

func runCursorCLI(ctx context.Context, d *Deps, tc core.ToolContext, workspace, prompt, model string, resume bool) (string, error) {
	// Cursor gets full write access to its workspace: never point
	// it at the data directory or other sensitive paths.
	resolved, err := d.checkPath(workspace)
	if err != nil {
		return "", err
	}
	workspace = resolved
	bin := findCursor()
	if bin == "" {
		return "", fmt.Errorf("cursor agent CLI not found (agent/cursor-agent); install it on this host first")
	}
	if _, err := os.Stat(workspace); err != nil {
		return "", fmt.Errorf("workspace: %w", err)
	}
	argv := []string{"-p", "--trust", "--force", "--workspace", workspace, "--output-format", "stream-json"}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	if resume && d.Store != nil {
		var sid string
		_ = d.Store.DB().QueryRow(`SELECT session_id FROM cursor_sessions WHERE account_id=? AND workspace=?`,
			tc.AccountID, workspace).Scan(&sid)
		if sid != "" {
			argv = append(argv, "--resume", sid)
		}
	}
	prompt = cursorPromptFor(tc, prompt)
	argv = append(argv, prompt)

	// Own deadline: the turn budget must not cut Cursor off (see cursorRunContext).
	cctx, cancel := cursorRunContext(ctx, d.CursorBudget())
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, argv...)
	cmd.Dir = workspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Graceful stop: SIGTERM the whole process group first so Cursor can
	// clean up, and only SIGKILL if it is still alive after the grace period.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := cmd.Process.Pid
		if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
			return err
		}
		go func() {
			time.Sleep(cursorTermGrace)
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}()
		return nil
	}
	cmd.WaitDelay = cursorTermGrace + 2*time.Second
	env := os.Environ()
	if d.CursorKey != "" {
		env = append(env, "CURSOR_API_KEY="+d.CursorKey)
	}
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var result, sessionID string
	var toolCalls int
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 8*1024*1024)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "result":
			if r, ok := ev["result"].(string); ok {
				result = r
			}
			if s, ok := ev["session_id"].(string); ok {
				sessionID = s
			}
		case "tool_call":
			toolCalls++
		case "system":
			if s, ok := ev["session_id"].(string); ok {
				sessionID = s
			}
		}
	}
	waitErr := cmd.Wait()
	if sessionID != "" && d.Store != nil {
		_, _ = d.Store.DB().Exec(`INSERT INTO cursor_sessions(id,account_id,workspace,session_id,updated_at)
			VALUES(?,?,?,?,?) ON CONFLICT(account_id,workspace) DO UPDATE SET session_id=excluded.session_id,updated_at=excluded.updated_at`,
			secrets.NewID(), tc.AccountID, workspace, sessionID, store.Now())
	}
	diff := gitDiffStat(ctx, workspace)
	out := fmt.Sprintf("cursor done (tool_calls=%d session=%s)\n%s\n--- git diff --stat ---\n%s",
		toolCalls, sessionID, result, diff)
	if waitErr != nil {
		cerr := fmt.Errorf("cursor exit: %w; stderr: %s", waitErr, truncate(stderr.String(), 2000))
		d.noteCursorOutcome(tc.RunID, CursorOutcome{Reply: strings.TrimSpace(result), Err: cerr.Error(), Prompt: prompt})
		return out, cerr
	}
	d.noteCursorOutcome(tc.RunID, CursorOutcome{Reply: strings.TrimSpace(result), Prompt: prompt})
	return out, nil
}

func gitDiffStat(ctx context.Context, workspace string) string {
	c := exec.CommandContext(ctx, "git", "-C", workspace, "diff", "--stat")
	out, err := c.CombinedOutput()
	if err != nil {
		return "(not a git repo or no diff) " + truncate(string(out), 500)
	}
	if strings.TrimSpace(string(out)) == "" {
		return "(no changes)"
	}
	return string(out)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

const maxViewImageBytes = 10 * 1024 * 1024 // 10 MB

func captureBrowserScreenshot(d *Deps) (string, []byte, error) {
	buf, err := browserGet(d, chromedp.FullScreenshot(90))
	if err != nil {
		return "", nil, err
	}
	var path string
	if d.DataDir != "" {
		dir := filepath.Join(d.DataDir, "screenshots")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", nil, err
		}
		path = filepath.Join(dir, "screenshot-"+secrets.NewID()+".png")
	} else {
		dir := d.Workspace
		if dir == "" {
			dir = os.TempDir()
		}
		path = filepath.Join(dir, "screenshot-"+secrets.NewID()+".png")
		if _, err := d.checkPath(path); err != nil {
			return "", nil, err
		}
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		return "", nil, err
	}
	return path, buf, nil
}

func readImageFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("path is a directory: %s", path)
	}
	if fi.Size() <= 0 || fi.Size() > maxViewImageBytes {
		return nil, fmt.Errorf("image size %d bytes out of allowed range (1..%d)", fi.Size(), maxViewImageBytes)
	}
	return os.ReadFile(path)
}

func imageToolResult(caption string, raw []byte, mime string) *schema.ToolResult {
	b64 := base64.StdEncoding.EncodeToString(raw)
	return &schema.ToolResult{
		Parts: []schema.ToolOutputPart{
			{Type: schema.ToolPartTypeText, Text: caption},
			{
				Type: schema.ToolPartTypeImage,
				Image: &schema.ToolOutputImage{
					MessagePartCommon: schema.MessagePartCommon{
						Base64Data: &b64,
						MIMEType:   mime,
					},
				},
			},
		},
	}
}
