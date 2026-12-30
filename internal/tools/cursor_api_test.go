package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

type cursorTestBridge struct {
	core.Bridge
	downloads map[int]*core.DownloadedMedia
}

func (b *cursorTestBridge) Connected() bool { return true }

func (b *cursorTestBridge) DownloadMedia(ctx context.Context, chatID int64, msgID int) (*core.DownloadedMedia, error) {
	if dm, ok := b.downloads[msgID]; ok {
		return dm, nil
	}
	return nil, os.ErrNotExist
}

func openCursorTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCursorAPILaunchPollFinish(t *testing.T) {
	const secretKey = "key_super_secret_cursor_12345"
	st := openCursorTestStore(t)
	_ = st.CreateAgentJob(store.AgentJob{ID: "job-1", AccountID: "acct-1", ChatID: -1001, Status: "running"})

	var (
		mu         sync.Mutex
		gotAuth    string
		gotReq     CreateCursorAgentRequest
		pollCounts int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := r.BasicAuth()
		mu.Lock()
		if ok {
			gotAuth = user
		}
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents":
			var req CreateCursorAgentRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create req: %v", err)
			}
			mu.Lock()
			gotReq = req
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(CreateCursorAgentResponse{
				Agent: CursorAgentInfo{
					ID:          "bc-test-1",
					Name:        "fix bug",
					Status:      "ACTIVE",
					URL:         "https://cursor.com/agents/bc-test-1",
					LatestRunID: "run-1",
				},
				Run: CursorRunInfo{
					ID:      "run-1",
					AgentID: "bc-test-1",
					Status:  "CREATING",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents/bc-test-1/runs/run-1":
			n := atomic.AddInt32(&pollCounts, 1)
			status := "RUNNING"
			result := ""
			var git *CursorRunGit
			if n >= 2 {
				status = "FINISHED"
				result = "Fixed the report filter and added tests."
				git = &CursorRunGit{
					Branches: []CursorGitBranch{{
						RepoURL: "origin.cursor.com/moumoux001/dc-cog-clone",
						Branch:  "cursor/fix-report-1234",
						PRURL:   "https://origin.cursor.com/moumoux001/dc-cog-clone/pull/99",
					}},
				}
			}
			_ = json.NewEncoder(w).Encode(CursorRunInfo{
				ID:      "run-1",
				AgentID: "bc-test-1",
				Status:  status,
				Result:  CursorFlexText(result),
				Git:     git,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var notices []string
	var launchedAgentID string
	d := &Deps{
		Store:              st,
		CursorKey:          secretKey,
		CursorAPIBaseURL:   srv.URL,
		CursorPollInterval: 10 * time.Millisecond,
		OnCursorAgentLaunched: func(jobID, agentID, runID, agentURL string) {
			launchedAgentID = agentID
		},
		OnCursorNotice: func(ctx context.Context, runID, text string) int {
			notices = append(notices, text)
			return 777
		},
	}
	tc := core.ToolContext{
		AccountID:    "acct-1",
		ChatID:       -1001,
		Initiator:    "operator",
		FullAccess:   true,
		RunID:        "job-1",
		UserText:     "幫我修報表搜尋",
		TriggerMsgID: 500,
	}

	out, err := runCursorTask(context.Background(), d, tc, cursorTaskOpts{
		Workspace: "/var/www/html/dc-cog-clone",
		Prompt:    "修報表精確搜尋",
	})
	if err != nil {
		t.Fatalf("runCursorTask failed: %v", err)
	}
	if gotAuth != secretKey {
		t.Fatalf("expected Basic auth with API key, got %q", gotAuth)
	}
	if gotReq.Env == nil || gotReq.Env.Type != "machine" || gotReq.Env.Name != "vultr" {
		t.Fatalf("unexpected env target: %+v", gotReq.Env)
	}
	if len(gotReq.Repos) != 1 || gotReq.Repos[0].URL != DefaultCursorRepoURL || gotReq.Repos[0].StartingRef != "master" {
		t.Fatalf("unexpected repos: %+v", gotReq.Repos)
	}
	if launchedAgentID != "bc-test-1" {
		t.Fatalf("expected OnCursorAgentLaunched bc-test-1, got %q", launchedAgentID)
	}
	if len(notices) == 0 || !strings.Contains(notices[0], "https://cursor.com/agents/bc-test-1") {
		t.Fatalf("expected chat notice with agent URL, got %v", notices)
	}
	if !strings.Contains(out, "Fixed the report filter") || !strings.Contains(out, "cursor/fix-report-1234") || !strings.Contains(out, "/pull/99") {
		t.Fatalf("unexpected output: %s", out)
	}
	if strings.Contains(out, secretKey) || strings.Contains(strings.Join(notices, " "), secretKey) {
		t.Fatalf("API key leaked!")
	}
	job, _, err := st.GetAgentJob("job-1")
	if err != nil {
		t.Fatalf("GetAgentJob: %v", err)
	}
	if job.CursorAgentID != "bc-test-1" || job.CursorRunID != "run-1" || job.CursorAgentURL != "https://cursor.com/agents/bc-test-1" {
		t.Fatalf("job cursor metadata not saved: %+v", job)
	}
	ca, err := st.GetCursorAgent("bc-test-1")
	if err != nil || ca.Status != "idle" || ca.ProgressMsgID != 777 || ca.TriggerMsgID != 500 {
		t.Fatalf("cursor_agents record mismatch: %+v err=%v", ca, err)
	}
	co, ok := d.TakeCursorOutcome("job-1")
	if !ok || !strings.Contains(co.Reply, "Fixed the report filter") {
		t.Fatalf("expected recorded CursorOutcome, got %+v ok=%v", co, ok)
	}
}

func TestCursorAPIFailureAndMissingKeyFallbackToCLI(t *testing.T) {
	const secretKey = "key_do_not_leak_999"
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	wsDir := filepath.Join(dir, "ws")
	_ = os.MkdirAll(binDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)
	script := "#!/bin/sh\necho '{\"type\":\"result\",\"result\":\"cli-fallback-ok\",\"session_id\":\"s-cli\"}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "cursor-agent"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	// 1. API returns 500 and even echoes the key in the error body -> must redact & fallback to CLI.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream error with " + secretKey))
	}))
	defer srv.Close()

	var notices []string
	d := &Deps{
		Workspace:        wsDir,
		CursorKey:        secretKey,
		CursorAPIBaseURL: srv.URL,
		OnCursorNotice: func(ctx context.Context, runID, text string) int {
			notices = append(notices, text)
			return 0
		},
	}
	tc := core.ToolContext{Initiator: "operator", FullAccess: true, RunID: "r-fb-1", UserText: "修 bug"}
	out, err := runCursorTask(context.Background(), d, tc, cursorTaskOpts{Workspace: wsDir, Prompt: "修 bug"})
	if err != nil {
		t.Fatalf("expected CLI fallback to succeed, got err: %v", err)
	}
	if !strings.Contains(out, "cli-fallback-ok") || !strings.Contains(out, "fallback") {
		t.Fatalf("expected fallback CLI output, got: %s", out)
	}
	if strings.Contains(out, secretKey) || strings.Contains(strings.Join(notices, " "), secretKey) {
		t.Fatalf("API key leaked in fallback output or notice!")
	}
	if len(notices) == 0 || !strings.Contains(notices[0], "本機 Cursor CLI") {
		t.Fatalf("expected clear fallback notice in chat, got: %v", notices)
	}

	// 2. Missing key -> emits missing-key notice and runs local CLI.
	notices = nil
	d.CursorKey = ""
	out2, err2 := runCursorTask(context.Background(), d, tc, cursorTaskOpts{Workspace: wsDir, Prompt: "修 bug"})
	if err2 != nil {
		t.Fatalf("expected missing-key CLI fallback to succeed, got err: %v", err2)
	}
	if !strings.Contains(out2, "cli-fallback-ok") {
		t.Fatalf("expected CLI output, got: %s", out2)
	}
	if len(notices) == 0 || !strings.Contains(notices[0], "尚未設定 Cursor API Key") {
		t.Fatalf("expected missing-key notice, got: %v", notices)
	}
}

func TestCursorAPICancelOnContextAbort(t *testing.T) {
	st := openCursorTestStore(t)
	var cancelCalled int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents":
			_ = json.NewEncoder(w).Encode(CreateCursorAgentResponse{
				Agent: CursorAgentInfo{ID: "bc-cancel-1", URL: "https://cursor.com/agents/bc-cancel-1", LatestRunID: "run-c1"},
				Run:   CursorRunInfo{ID: "run-c1", AgentID: "bc-cancel-1", Status: "RUNNING"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents/bc-cancel-1/runs/run-c1":
			_ = json.NewEncoder(w).Encode(CursorRunInfo{ID: "run-c1", AgentID: "bc-cancel-1", Status: "RUNNING"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents/bc-cancel-1/runs/run-c1/cancel":
			atomic.AddInt32(&cancelCalled, 1)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "run-c1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Deps{
		Store:              st,
		CursorKey:          "key_cancel_test",
		CursorAPIBaseURL:   srv.URL,
		CursorPollInterval: 10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(45 * time.Millisecond)
		cancel()
	}()
	tc := core.ToolContext{AccountID: "a1", ChatID: -100, Initiator: "operator", FullAccess: true, RunID: "job-c1", UserText: "長任務"}
	_, err := runCursorTask(ctx, d, tc, cursorTaskOpts{Workspace: "/tmp", Prompt: "長任務"})
	if err == nil {
		t.Fatalf("expected error on canceled context")
	}
	if atomic.LoadInt32(&cancelCalled) != 1 {
		t.Fatalf("expected remote CancelRun to be called once, got %d", atomic.LoadInt32(&cancelCalled))
	}
	ca, err := st.GetCursorAgent("bc-cancel-1")
	if err != nil || ca.Status != "canceled" {
		t.Fatalf("expected cursor_agents status=canceled, got %+v err=%v", ca, err)
	}
}

func TestCursorAPIAttachments(t *testing.T) {
	st := openCursorTestStore(t)
	mem := memory.New(st)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	stageDir := filepath.Join(tmp, "cursor-attachments")
	_ = os.MkdirAll(dataDir, 0o700)

	// Sensitive file inside DataDir (must be blocked).
	secretFile := filepath.Join(dataDir, "master.key")
	_ = os.WriteFile(secretFile, []byte("TOP_SECRET_MASTER_KEY"), 0o600)

	// Small PNG image (1x1 transparent PNG bytes).
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	imgPath := filepath.Join(tmp, "shot.png")
	_ = os.WriteFile(imgPath, pngBytes, 0o644)

	// Small text log file -> should be inlined.
	smallLog := filepath.Join(tmp, "error.log")
	_ = os.WriteFile(smallLog, []byte("ERROR: settlement mismatch on YB02\n"), 0o644)

	// Large text file (> 32KB) -> should be staged to stageDir and referenced by path.
	largeLog := filepath.Join(tmp, "big.log")
	_ = os.WriteFile(largeLog, bytes.Repeat([]byte("line of log output\n"), 3000), 0o644)

	// Record replied-to message in memory so reply-chain walk finds msg 101 -> msg 100.
	_ = mem.RecordWithMeta("a1", -200, "group", 1, "毛毛", "user", "[檔案: error.log]", 100, 0, "", "", "")
	_ = mem.RecordWithMeta("a1", -200, "group", 1, "毛毛", "user", "[圖片]", 101, 100, "", "", "")

	br := &cursorTestBridge{
		downloads: map[int]*core.DownloadedMedia{
			100: {Path: smallLog, Filename: "error.log", MIME: "text/plain"},
			101: {Path: imgPath, Filename: "shot.png", MIME: "image/png"},
		},
	}

	var gotReq CreateCursorAgentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents":
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			_ = json.NewEncoder(w).Encode(CreateCursorAgentResponse{
				Agent: CursorAgentInfo{ID: "bc-att-1", URL: "https://cursor.com/agents/bc-att-1", LatestRunID: "run-a1"},
				Run:   CursorRunInfo{ID: "run-a1", AgentID: "bc-att-1", Status: "FINISHED", Result: CursorFlexText("Got attachments")},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Deps{
		Store:               st,
		Memory:              mem,
		Bridge:              br,
		DataDir:             dataDir,
		CursorKey:           "key_att_test",
		CursorAPIBaseURL:    srv.URL,
		CursorAttachmentDir: stageDir,
		CursorPollInterval:  5 * time.Millisecond,
	}
	tc := core.ToolContext{
		AccountID:    "a1",
		ChatID:       -200,
		Initiator:    "operator",
		FullAccess:   true,
		RunID:        "job-att",
		UserText:     "把這個檔案跟截圖轉給 cursor",
		TriggerMsgID: 102,
		ReplyToID:    101,
	}

	out, err := runCursorTask(context.Background(), d, tc, cursorTaskOpts{
		Workspace:   tmp,
		Prompt:      "檢查附件",
		Attachments: []string{largeLog, secretFile},
	})
	if err != nil {
		t.Fatalf("runCursorTask with attachments failed: %v", err)
	}
	if len(gotReq.Prompt.Images) != 1 || gotReq.Prompt.Images[0].MIMEType != "image/png" {
		t.Fatalf("expected 1 PNG image in prompt.images, got %+v", gotReq.Prompt.Images)
	}
	if !strings.Contains(gotReq.Prompt.Text, "ERROR: settlement mismatch on YB02") {
		t.Fatalf("expected small log to be inlined into prompt.text")
	}
	if !strings.Contains(gotReq.Prompt.Text, stageDir) || !strings.Contains(gotReq.Prompt.Text, "big.log") {
		t.Fatalf("expected large log to be staged to %s, prompt=%s", stageDir, gotReq.Prompt.Text)
	}
	if strings.Contains(gotReq.Prompt.Text, "TOP_SECRET_MASTER_KEY") {
		t.Fatalf("sensitive file from DataDir leaked into prompt!")
	}
	if !strings.Contains(out, "attachments_sent: images=1 files=2") {
		t.Fatalf("expected attachment counts in output, got: %s", out)
	}
}

func TestCursorFollowupRoutingAndAmbiguity(t *testing.T) {
	st := openCursorTestStore(t)
	mem := memory.New(st)

	var (
		mu          sync.Mutex
		lastPath    string
		lastBody    CursorFollowupRequest
		agentStatus = "ACTIVE"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/agents/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/agents/")
			mu.Lock()
			stVal := agentStatus
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(CursorAgentInfo{ID: id, Status: stVal, URL: "https://cursor.com/agents/" + id})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runs"):
			var req CursorFollowupRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			lastPath = r.URL.Path
			lastBody = req
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(CursorFollowupResponse{Delivery: "steered", RunID: "run-99"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Seed two running agents in the same chat.
	_ = st.UpsertCursorAgent(store.CursorAgent{
		AgentID: "bc-1", JobID: "j1", AccountID: "a1", ChatID: -300,
		AgentURL: "https://cursor.com/agents/bc-1", Status: "running",
		TriggerMsgID: 200, ProgressMsgID: 201, PromptPreview: "修報表搜尋",
	})
	_ = st.UpsertCursorAgent(store.CursorAgent{
		AgentID: "bc-2", JobID: "j2", AccountID: "a1", ChatID: -300,
		AgentURL: "https://cursor.com/agents/bc-2", Status: "running",
		TriggerMsgID: 210, ProgressMsgID: 211, PromptPreview: "修帳房提案",
	})

	d := &Deps{
		Store:            st,
		Memory:           mem,
		CursorKey:        "key_followup_test",
		CursorAPIBaseURL: srv.URL,
	}

	// 1. No reply + 2 active agents -> must report ambiguity so bot asks which one.
	tcAmbig := core.ToolContext{AccountID: "a1", ChatID: -300, Initiator: "operator", FullAccess: true}
	outAmbig, err := runCursorFollowup(context.Background(), d, tcAmbig, "", "幫我跟cursor補說要加測試", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error on ambiguity: %v", err)
	}
	if !strings.Contains(outAmbig, "ambiguous_cursor_agent") || !strings.Contains(outAmbig, "bc-1") || !strings.Contains(outAmbig, "bc-2") {
		t.Fatalf("expected ambiguity list with bc-1 and bc-2, got: %s", outAmbig)
	}

	// 2. Replying to bc-2's progress message (211) -> routes directly to bc-2 with delivery="steer".
	tcReply := core.ToolContext{AccountID: "a1", ChatID: -300, Initiator: "operator", FullAccess: true, ReplyToID: 211}
	outReply, err := runCursorFollowup(context.Background(), d, tcReply, "", "順便把錯誤提示改成中文", nil, nil)
	if err != nil {
		t.Fatalf("reply followup failed: %v", err)
	}
	if lastPath != "/v1/agents/bc-2/runs" || lastBody.Delivery != "steer" || !strings.Contains(outReply, "delivery=steered") {
		t.Fatalf("expected steer to bc-2, got path=%s body=%+v out=%s", lastPath, lastBody, outReply)
	}

	// 3. Mark bc-2 idle; now only bc-1 is running -> no reply resolves uniquely to bc-1.
	_ = st.UpdateCursorAgentStatus("bc-2", "run-99", "idle")
	outSingle, err := runCursorFollowup(context.Background(), d, tcAmbig, "", "補一下邊界條件", nil, nil)
	if err != nil {
		t.Fatalf("single active followup failed: %v", err)
	}
	if lastPath != "/v1/agents/bc-1/runs" || !strings.Contains(outSingle, "bc-1") {
		t.Fatalf("expected unique active agent bc-1, got path=%s out=%s", lastPath, outSingle)
	}

	// 4. Explicit follow-up on idle agent -> delivery omitted (starts new run).
	mu.Lock()
	agentStatus = "IDLE"
	mu.Unlock()
	_, err = runCursorFollowup(context.Background(), d, tcAmbig, "bc-2", "再補一個單元測試", nil, nil)
	if err != nil {
		t.Fatalf("idle followup failed: %v", err)
	}
	if lastPath != "/v1/agents/bc-2/runs" || lastBody.Delivery != "" {
		t.Fatalf("expected normal follow-up (empty delivery) for idle agent, got path=%s body=%+v", lastPath, lastBody)
	}
}
