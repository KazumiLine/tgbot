package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

func TestCursorBatchAttachmentsWithoutMsgIDs(t *testing.T) {
	st := openCursorTestStore(t)
	mem := memory.New(st)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	mediaDir := filepath.Join(dataDir, "media", "a1")
	stageDir := filepath.Join(tmp, "cursor-attachments")
	_ = os.MkdirAll(mediaDir, 0o700)
	docA := filepath.Join(mediaDir, "a.docx")
	docB := filepath.Join(mediaDir, "b.docx")
	_ = os.WriteFile(docA, []byte("DOCX-A-CONTENT-UNIQUE"), 0o644)
	_ = os.WriteFile(docB, []byte("DOCX-B-CONTENT-UNIQUE"), 0o644)

	br := &cursorTestBridge{downloads: map[int]*core.DownloadedMedia{
		1004: {Path: docA, Filename: "a.docx"},
		1005: {Path: docB, Filename: "b.docx"},
	}}
	var gotReq CreateCursorAgentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/agents" {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			_ = json.NewEncoder(w).Encode(CreateCursorAgentResponse{
				Agent: CursorAgentInfo{ID: "bc-batch", LatestRunID: "run-b"},
				Run:   CursorRunInfo{ID: "run-b", AgentID: "bc-batch", Status: "FINISHED", Result: CursorFlexText("ok")},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	d := &Deps{Store: st, Memory: mem, Bridge: br, DataDir: dataDir, CursorKey: "k", CursorAPIBaseURL: srv.URL, CursorAttachmentDir: stageDir, CursorPollInterval: 5 * time.Millisecond}
	tc := core.ToolContext{
		AccountID: "a1", ChatID: 7818297399, Initiator: "operator", FullAccess: true, RunID: "job-batch",
		UserText: "請直接交給cursor去讀檔案判斷", TriggerMsgID: 1003, BatchMsgIDs: []int{1003, 1004, 1005},
	}
	_, err := runCursorTask(context.Background(), d, tc, cursorTaskOpts{Workspace: tmp, Prompt: "讀取檔案 " + docA})
	if err != nil {
		t.Fatal(err)
	}
	text := gotReq.Prompt.Text
	if !strings.Contains(text, "DOCX-A-CONTENT-UNIQUE") || !strings.Contains(text, "DOCX-B-CONTENT-UNIQUE") {
		t.Fatalf("batch attachments not staged without msg_ids: %s", text)
	}
	if strings.Contains(text, mediaDir) {
		t.Fatalf("data-dir media path was not rewritten: %s", text)
	}
}

func TestCursorWorkerMismatchNotRedispatched(t *testing.T) {
	st := openCursorTestStore(t)
	var creates int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/agents" {
			atomic.AddInt32(&creates, 1)
			_ = json.NewEncoder(w).Encode(CreateCursorAgentResponse{
				Agent: CursorAgentInfo{ID: "bc-mm", LatestRunID: "run-mm"},
				Run: CursorRunInfo{ID: "run-mm", AgentID: "bc-mm", Status: "ERROR",
					Error: CursorFlexText("Self-hosted workers were connected, but none matched this run's labels (name=vultr, repo=moumoux001/dc-cog-clone).")},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	d := &Deps{Store: st, CursorKey: "k", CursorAPIBaseURL: srv.URL, CursorPollInterval: 5 * time.Millisecond}
	tc := core.ToolContext{AccountID: "a1", ChatID: 1, Initiator: "operator", FullAccess: true, RunID: "job-mm", UserText: "分析"}
	out, err := runCursorTask(context.Background(), d, tc, cursorTaskOpts{Workspace: "/tmp", Prompt: "分析"})
	if err == nil || !strings.Contains(out, "不要重新派工") {
		t.Fatalf("mismatch not reported clearly: out=%q err=%v", out, err)
	}
	out2, err2 := runCursorTask(context.Background(), d, tc, cursorTaskOpts{Workspace: "/tmp", Prompt: "分析"})
	if err2 == nil || !strings.Contains(out2, "不要用同樣方式重新派工") {
		t.Fatalf("second dispatch not blocked: out=%q err=%v", out2, err2)
	}
	if atomic.LoadInt32(&creates) != 1 {
		t.Fatalf("expected one create, got %d", creates)
	}
}

func TestCursorContinuationRerunBecomesFresh(t *testing.T) {
	tc := core.ToolContext{Initiator: "operator", UserText: "再一次 給cursor修改 請幫我確認檔案內哪些是問題"}
	got := cursorPromptFor(tc, "延續上一輪，只輸出問題清單，不要重複輸出疑問")
	if strings.Contains(got, "只輸出問題清單") || !strings.Contains(got, "從頭完整處理") {
		t.Fatalf("continuation rerun not rewritten: %q", got)
	}
	keep := cursorPromptFor(core.ToolContext{Initiator: "operator", UserText: "繼續上一輪，只補剩下的"}, "延續上一輪，只補剩餘的部分")
	if !strings.Contains(keep, "延續上一輪") {
		t.Fatalf("user-requested continuation was rewritten: %q", keep)
	}
}
