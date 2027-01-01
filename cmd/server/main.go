// Command server is the single-binary Telegram Agent platform.
package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/adminapi"
	"tgagent/internal/agent"
	"tgagent/internal/config"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/inlinebot"
	"tgagent/internal/jobs"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
	"tgagent/internal/pipeline"
	"tgagent/internal/scheduler"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/telegram"
	"tgagent/internal/tools"
	"tgagent/internal/vault"
	"tgagent/internal/wallet"
)

//go:embed all:webdist
var webFS embed.FS

// tgAdapter adapts telegram.Manager to adminapi.TGManager.
type tgAdapter struct{ m *telegram.Manager }

func (a tgAdapter) Start(ctx context.Context, cfg adminapi.TGConfig) error {
	return a.m.Start(ctx, telegram.Config{
		AccountID: cfg.AccountID, APIID: cfg.APIID, APIHash: cfg.APIHash,
		Session: cfg.Session, OperatorUserID: cfg.OperatorUserID,
	})
}
func (a tgAdapter) Stop(id string) { a.m.Stop(id) }
func (a tgAdapter) Bridge(id string) (core.Bridge, bool) {
	return a.m.Bridge(id)
}
func (a tgAdapter) LoginQR(ctx context.Context, id string, apiID int, apiHash string) error {
	return a.m.LoginQR(ctx, id, apiID, apiHash)
}
func (a tgAdapter) LoginPhone(ctx context.Context, id string, apiID int, apiHash, phone string) error {
	return a.m.LoginPhone(ctx, id, apiID, apiHash, phone)
}
func (a tgAdapter) LoginCode(ctx context.Context, id, code string) error {
	return a.m.LoginCode(ctx, id, code)
}
func (a tgAdapter) Login2FA(ctx context.Context, id, password string) error {
	return a.m.Login2FA(ctx, id, password)
}
func (a tgAdapter) LoginState(id string) core.LoginState { return a.m.LoginState(id) }

// walletAdapter implements tools.WalletIface.
type walletAdapter struct {
	svc    *wallet.Service
	notify func(ctx context.Context, accountID, text string) error
	// accountForIntent resolves which account to notify; set per propose call via context value fallback.
	accountID string
	pipe      *pipeline.Service
	st        *store.Store
}

func (w *walletAdapter) ListWalletsJSON() (string, error) {
	ws, err := w.svc.ListWallets()
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(ws)
	return string(b), nil
}

func (w *walletAdapter) BalancesJSON(ctx context.Context, walletID string) (string, error) {
	bs, err := w.svc.Balances(ctx, walletID)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(bs)
	return string(b), nil
}

func (w *walletAdapter) ProposeJSON(ctx context.Context, walletID, asset, to, amount, initiator string, chatID int64, taskID string) (string, error) {
	intent, err := w.svc.ProposePayment(ctx, wallet.ProposeInput{
		WalletID: walletID, Asset: asset, ToAddress: to, Amount: amount,
		Initiator: initiator, IdempotencyKey: secrets.NewID(),
	})
	if err != nil {
		return "", err
	}
	if w.pipe != nil && w.accountID != "" {
		// Remember the origin chat/task from the calling run so
		// approve <id> chat grants bind to it — never inferred
		// from whichever run is active now (audit H3).
		w.pipe.SetApprovalMetaFull(intent.ID, pipeline.ApprovalMeta{
			AccountID: w.accountID, ChatID: chatID, Initiator: initiator, TaskID: taskID,
		})
		// Tiered-approval grant hit: auto-approve. Wallet limits are
		// re-checked inside ApprovePayment, so an "always" grant can
		// never exceed single/daily caps.
		pattern := pipeline.PaymentPattern(intent.Asset, intent.ToAddress)
		if w.pipe.CheckGrant(w.accountID, chatID, "payment", pattern) {
			w.pipe.GrantHitAudit(w.accountID, initiator, "payment", pattern,
				"auto-approve intent "+intent.ID, taskID)
			auditID := w.st.AuditIntent(w.accountID, "operator", "payment_grant_approve", intent.ID)
			approved, err := w.svc.ApprovePayment(ctx, intent.ID)
			if err != nil {
				w.st.AuditFinish(auditID, "", err.Error())
				return "", fmt.Errorf("grant auto-approve failed (limits still apply): %w", err)
			}
			w.st.AuditFinish(auditID, "status="+approved.Status+" tx="+approved.TxHash, "")
			if w.notify != nil {
				_ = w.notify(ctx, w.accountID, fmt.Sprintf(
					"grant 命中自動核准付款 pattern=%s\n%s", pattern, w.svc.ConfirmationText(approved)))
			}
			b, _ := json.Marshal(approved)
			return string(b) + "\nAuto-approved via approval grant (wallet limits still enforced).", nil
		}
	}
	if w.notify != nil && w.accountID != "" {
		_ = w.notify(ctx, w.accountID, w.svc.ConfirmationText(intent)+
			"\n核准一次：approve "+intent.ID+
			"\n本對話同收款自動核准：approve "+intent.ID+" chat"+
			"\n此帳號永遠自動核准（仍受錢包限額）：approve "+intent.ID+" always")
	}
	b, _ := json.Marshal(intent)
	return string(b) + "\nConfirmation sent to operator; payment executes only after operator approves.", nil
}

func (w *walletAdapter) WCRequestPaymentJSON(ctx context.Context, accountID string, chatID int64, inputJSON string) (string, error) {
	var in wallet.WCRequestInput
	if err := json.Unmarshal([]byte(inputJSON), &in); err != nil {
		return "", fmt.Errorf("invalid WalletConnect payment input: %w", err)
	}
	in.AccountID = accountID
	in.ChatID = chatID
	req, err := w.svc.RequestWCPayment(ctx, in)
	if err != nil {
		return "", err
	}
	targetChat := chatID
	if targetChat == 0 && w.pipe != nil {
		if acct, aerr := w.pipe.LoadAccount(accountID); aerr == nil && acct.OperatorUserID != 0 {
			targetChat = acct.OperatorUserID
		}
	}
	deliveredTG := false
	if targetChat != 0 && w.pipe != nil && w.pipe.BridgeFor != nil {
		if br, ok := w.pipe.BridgeFor(accountID); ok && br != nil {
			caption := fmt.Sprintf("💳 WalletConnect 付款請求（ID: %s）\n鏈：%s (%s)\n金額：%s %s\n收款地址：%s",
				req.ID, strings.ToUpper(req.Chain), req.ChainID, req.Amount, req.Token, req.ToAddress)
			if req.Memo != "" {
				caption += "\n備註：" + req.Memo
			}
			if req.QRPath != "" {
				if err := br.SendPhoto(ctx, targetChat, req.QRPath, caption); err == nil {
					deliveredTG = true
				}
			}
			linksMsg := fmt.Sprintf(
				"請用手機錢包掃描上方 QR Code，或直接點擊以下連結授權付款（10 分鐘內有效）：\n\n"+
					"• MetaMask: %s\n"+
					"• Trust Wallet: %s\n"+
					"• OKX Wallet: %s\n"+
					"• TokenPocket: %s\n\n"+
					"WalletConnect URI:\n%s",
				req.DeepLinks["metamask"], req.DeepLinks["trust"], req.DeepLinks["okx"], req.DeepLinks["tokenpocket"], req.WCURI,
			)
			if _, err := br.SendText(ctx, targetChat, linksMsg, 0); err == nil {
				deliveredTG = true
			}
		}
	}
	b, _ := json.Marshal(req)
	if deliveredTG {
		return string(b) + "\nWalletConnect QR code and deep links sent to Telegram chat. Waiting for user wallet approval.", nil
	}
	return string(b) + "\nWalletConnect payment request created. Share the QR code or deep links with the user.", nil
}

func (w *walletAdapter) WCStatusJSON(id string) (string, error) {
	req, err := w.svc.GetWCPayment(id)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(req)
	return string(b), nil
}

func (w *walletAdapter) WCListJSON(limit int) (string, error) {
	if limit <= 0 {
		limit = 20
	}
	list, err := w.svc.ListWCPayments(limit)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(list)
	return string(b), nil
}

func (w *walletAdapter) WCCancelJSON(id string) (string, error) {
	req, err := w.svc.CancelWCPayment(id)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(req)
	return string(b), nil
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("tgagent: %v", err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	sec, err := secrets.NewBox(cfg.MasterKey)
	if err != nil {
		return err
	}
	mem := memory.New(st)
	mem.SetDecrypt(sec.DecryptString)
	mem.StartBackfill(context.Background())
	vaultSvc := vault.New(st, sec)
	walletSvc := wallet.New(st, sec)
	walletSvc.DataDir = cfg.DataDir
	walletSvc.SignerMasterKeyPath = filepath.Join(cfg.DataDir, "master.key")
	sched := scheduler.New(st)

	runner := &agent.Runner{}
	// Usage rows carry the owning account (daily budget accounting).
	runner.OnUsage = func(accountID string, p agent.Profile, u agent.Usage) {
		st.UsageCached(accountID, p.ID, p.Model, u.Prompt, u.Completion, u.Cached)
	}
	// EventSink: run lifecycle events land in app_logs.
	runner.Sink = eventSink{st: st}

	jobHub := jobs.New(st)
	if n, err := jobHub.RecoverStale(); err == nil && n > 0 {
		log.Printf("recovered %d stale running jobs from previous process", n)
	}
	lettaBlocks, err := letta.NewBlockStore(st)
	if err != nil {
		return err
	}
	_ = lettaBlocks.MigrateAllAccounts()
	lettaSources, err := letta.NewSourceStore(st)
	if err != nil {
		return err
	}
	lettaToolRules, err := letta.NewToolRuleStore(st)
	if err != nil {
		return err
	}
	lettaSleepTime, err := letta.NewSleepTimeStore(st)
	if err != nil {
		return err
	}
	decSvc := &decision.Service{Store: st, Secrets: sec}
	pipe := &pipeline.Service{
		Store: st, Secrets: sec, Memory: mem, Runner: runner, Scheduler: sched, Jobs: jobHub, Decision: decSvc,
		LettaBlocks: lettaBlocks, LettaSources: lettaSources, LettaToolRules: lettaToolRules, LettaSleepTime: lettaSleepTime,
	}
	pipe.StartSampler(context.Background())
	go pipe.RunSleepTimeLoop(context.Background())
	// Dispatcher Phase 1: recovery scan + background task claim loop.
	// BridgeFor is wired below; recovery deliveries queue into chats and
	// flush once bridges connect.
	pipe.StartDispatcher()

	saveSession := func(accountID string, session []byte) error {
		enc, err := sec.EncryptBytes(session)
		if err != nil {
			return err
		}
		_, err = st.DB().Exec(`UPDATE accounts SET session_enc=?,updated_at=? WHERE id=?`,
			enc, store.Now(), accountID)
		return err
	}
	// Inline button helper bot (Bot API): sends inline keyboards and
	// routes button presses back into the pipeline immediately.
	inlineSvc := inlinebot.New(st, sec, pipe.OnButtonClick)
	inlineSvc.Start(context.Background())

	tgMgr := telegram.NewManager(pipe.OnMessage, saveSession)
	tgMgr.SetEditHandler(pipe.OnEdit)
	tgMgr.DataDir = cfg.DataDir
	tgMgr.BioCheck = func(accountID string) bool {
		var v int
		err := st.DB().QueryRow(`SELECT COALESCE(auto_bio,0) FROM accounts WHERE id=?`, accountID).Scan(&v)
		return err == nil && v != 0
	}
	pipe.BridgeFor = tgMgr.Bridge
	walletSvc.WCOnUpdate = func(req *wallet.WCPaymentRequest) {
		if req == nil || req.AccountID == "" {
			return
		}
		targetChat := req.ChatID
		if targetChat == 0 {
			if acct, err := pipe.LoadAccount(req.AccountID); err == nil && acct.OperatorUserID != 0 {
				targetChat = acct.OperatorUserID
			}
		}
		if targetChat == 0 {
			return
		}
		br, ok := tgMgr.Bridge(req.AccountID)
		if !ok || br == nil {
			return
		}
		var text string
		switch req.Status {
		case "connected":
			text = fmt.Sprintf("🔗 WalletConnect 已連線（ID: %s）\n錢包地址：%s\n已送出 %s %s 付款交易請求，請在手機錢包確認簽署。",
				req.ID, req.WalletAddress, req.Amount, req.Token)
		case "submitted", "confirmed":
			text = fmt.Sprintf("✅ WalletConnect 付款已送出（ID: %s）\n金額：%s %s（%s）\nTx Hash: %s",
				req.ID, req.Amount, req.Token, strings.ToUpper(req.Chain), req.TxHash)
			if req.ExplorerURL != "" {
				text += "\n瀏覽器：" + req.ExplorerURL
			}
		case "rejected":
			if req.Error != "" {
				st.LogChat("warn", req.AccountID, targetChat, "walletconnect "+req.ID+" rejected: "+req.Error)
			}
			text = fmt.Sprintf("❌ WalletConnect 付款已被拒絕（ID: %s）", req.ID)
		case "expired":
			text = fmt.Sprintf("⏰ WalletConnect 付款請求已過期（ID: %s）", req.ID)
		case "failed":
			st.LogChat("error", req.AccountID, targetChat, "walletconnect "+req.ID+" failed: "+req.Error)
			text = fmt.Sprintf("❌ WalletConnect 付款失敗（ID: %s）", req.ID)
		default:
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = br.SendText(ctx, targetChat, text, 0)
	}

	pipe.ApprovePayment = func(ctx context.Context, accountID, intentID string) (string, error) {
		intent, err := walletSvc.ApprovePayment(ctx, intentID)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("付款完成 status=%s tx=%s", intent.Status, intent.TxHash), nil
	}
	pipe.RejectPayment = func(ctx context.Context, accountID, intentID string) (string, error) {
		if err := walletSvc.RejectPayment(intentID); err != nil {
			return "", err
		}
		return "付款已拒絕", nil
	}
	pipe.ToolsDeps = func(accountID string) *tools.Deps {
		cursorKey := cfg.CursorKey
		if enc := st.GetSetting("cursor_api_key_enc"); enc != "" {
			if v, err := sec.DecryptString(enc); err == nil && v != "" {
				cursorKey = v
			}
		}
		threshold := 0
		if v := st.GetSetting("tool_threshold"); v != "" {
			threshold, _ = strconv.Atoi(v)
		}
		return &tools.Deps{
			Store:           st,
			BridgeFor:       tgMgr.Bridge,
			DataDir:         cfg.DataDir,
			ToolThreshold:   threshold,
			Workspace:       cfg.Workspace,
			BrowserDir:      filepath.Join(cfg.DataDir, "browser-profile"),
			CursorKey:       cursorKey,
			Memory:          mem,
			LettaBlocks:     lettaBlocks,
			LettaSources:    lettaSources,
			LettaToolRules:  lettaToolRules,
			Vault:           vaultSvc,
			Wallet:          &walletAdapter{svc: walletSvc, notify: pipe.NotifyOperator, accountID: accountID, pipe: pipe, st: st},
			Schedule:        sched,
			WebSearchURL:    st.GetSetting("web_search_url"),
			NotifyOperator:  pipe.NotifyOperator,
			RequestApproval: pipe.RequestApproval,
			InlineButtons:   inlineSvc,
			MemoryGrant: func(accountID string, chatID int64, scope string) bool {
				return pipe.CheckGrant(accountID, chatID, "memory", pipeline.MemoryPattern(scope))
			},
		}
	}
	sched.Run = pipe.RunRoutine
	sched.Start()
	defer sched.Stop()

	static, err := staticHandler()
	if err != nil {
		return err
	}
	remoteBrowser := tools.NewRemoteBrowser(filepath.Join(cfg.DataDir, "browser-profile"))
	api := &adminapi.Server{
		Store: st, Secrets: sec, DataDir: cfg.DataDir,
		AdminUser: cfg.AdminUser, AdminPass: cfg.AdminPass,
		TG: tgAdapter{m: tgMgr}, Wallet: walletSvc, Scheduler: sched, Memory: mem, Vault: vaultSvc, Jobs: jobHub,
		LettaBlocks: lettaBlocks, LettaSources: lettaSources, LettaToolRules: lettaToolRules, LettaSleepTime: lettaSleepTime,
		TriggerSleepTime: func(ctx context.Context, accountID string, chatID int64) error {
			acct, err := pipe.LoadAccount(accountID)
			if err != nil {
				return err
			}
			ct := "group"
			if chatID > 0 {
				ct = "private"
			}
			return pipe.RunSleepTimeConsolidation(ctx, acct, chatID, ct)
		},
		RemoteBrowser:     remoteBrowser,
		Static:            static,
		OnSettingsChanged: inlineSvc.Reload,
		HelperBotUsername: inlineSvc.BotUsername,
		OnSecretSubmitted: pipe.OnSecretInputCompleted,
	}
	generated, err := api.EnsureAdmin()
	if err != nil {
		return err
	}
	if generated != "" {
		log.Printf("admin account created: user=%s password written to %s",
			cfg.AdminUser, filepath.Join(cfg.DataDir, "admin-credentials.txt"))
	}

	// Start enabled accounts with stored sessions.
	go startAccounts(api, st)
	pipe.StartInterruptedJobResume()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/{accountID}/{routineID}", webhookHandler(st, sched))
	mux.Handle("/", api.Handler())
	srv := &http.Server{Addr: cfg.Addr, Handler: mux,
		ReadHeaderTimeout: 10 * time.Second}
	log.Printf("tgagent listening on http://%s (data=%s)", cfg.Addr, cfg.DataDir)
	st.Log("info", "server started on "+cfg.Addr)
	return srv.ListenAndServe()
}

// eventSink writes agent run events to app_logs (core.EventSink).
type eventSink struct{ st *store.Store }

func (e eventSink) OnEvent(accountID, kind, detail string) {
	e.st.Log("info", fmt.Sprintf("agent_event account=%s kind=%s %s", accountID, kind, detail))
}

// webhookHandler fires a webhook-triggered routine:
// POST /hooks/{accountID}/{routineID} with X-Webhook-Secret header
// (or ?secret=) matching setting webhook_secret:<accountID> or the
// global webhook_secret. No secret configured = webhook disabled.
// The request body (<=8KB) is appended to the routine prompt.
func webhookHandler(st *store.Store, sched *scheduler.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		accountID := r.PathValue("accountID")
		routineID := r.PathValue("routineID")
		secret := st.GetSetting("webhook_secret:" + accountID)
		if secret == "" {
			secret = st.GetSetting("webhook_secret")
		}
		provided := r.Header.Get("X-Webhook-Secret")
		if provided == "" {
			provided = r.URL.Query().Get("secret")
		}
		if secret == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		routine, err := sched.Get(accountID, routineID)
		if err != nil {
			http.Error(w, "routine not found", http.StatusNotFound)
			return
		}
		if !routine.Enabled {
			http.Error(w, "routine disabled", http.StatusConflict)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
		extra := "[webhook 觸發]"
		if len(body) > 0 {
			extra += " body: " + string(body)
		}
		st.Audit(accountID, "routine", "webhook_trigger", routineID, "", "")
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if err := sched.Trigger(ctx, accountID, routineID, extra); err != nil {
				st.Log("warn", "webhook trigger: "+err.Error())
			}
		}()
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("accepted\n"))
	}
}

func startAccounts(api *adminapi.Server, st *store.Store) {
	rows, err := st.DB().Query(`SELECT id FROM accounts WHERE enabled=1 AND session_enc!=''`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		// ctx owns the MTProto connection: must be long-lived.
		if err := api.StartAccount(context.Background(), id); err != nil {
			log.Printf("start account %s: %v", id, err)
			st.Log("warn", fmt.Sprintf("start account %s failed: %v", id, err))
		}
	}
}

func staticHandler() (http.Handler, error) {
	sub, err := fs.Sub(webFS, "webdist")
	if err != nil {
		return nil, err
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if _, err := fs.Stat(sub, path); err != nil {
			// SPA fallback
			r.URL.Path = "/"
		}
		fileServer.ServeHTTP(w, r)
	}), nil
}

var _ = os.Getenv
