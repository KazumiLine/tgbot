package adminapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tgagent/internal/jobs"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

func TestJobsAPIEndpointsAndSSE(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "api_jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sec, err := secrets.NewBox([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	hub := jobs.New(st)
	srv := &Server{Store: st, Secrets: sec, DataDir: t.TempDir(), AdminUser: "admin", AdminPass: "pass1234", Jobs: hub}
	if _, err := srv.EnsureAdmin(); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	cookie := &http.Cookie{Name: "tgagent_session", Value: srv.sessionToken()}

	ctx, jobID := hub.StartJob(context.Background(), store.AgentJob{
		ID:            "job-api-1",
		AccountID:     "acct1",
		ChatID:        42,
		ChatTitle:     "Operator",
		TriggerSource: "telegram_dm",
		UserPrompt:    "hello world",
	})
	hub.RecordStep(jobID, 1, "model_start", "", "iter 1", 0, false)

	// GET /api/jobs
	req := httptest.NewRequest("GET", "/api/jobs?limit=10", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("listJobs code=%d body=%s", rec.Code, rec.Body.String())
	}
	var list []store.AgentJob
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].ID != jobID {
		t.Fatalf("listJobs unexpected: err=%v list=%+v", err, list)
	}

	// GET /api/jobs/{id}
	req2 := httptest.NewRequest("GET", "/api/jobs/"+jobID, nil)
	req2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "model_start") {
		t.Fatalf("getJob code=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// POST /api/jobs/{id}/cancel
	req3 := httptest.NewRequest("POST", "/api/jobs/"+jobID+"/cancel", nil)
	req3.AddCookie(cookie)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != 200 || !strings.Contains(rec3.Body.String(), `"canceled":true`) {
		t.Fatalf("cancelJob code=%d body=%s", rec3.Code, rec3.Body.String())
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected cancelJob to cancel job context")
	}

	// GET /api/jobs/stream
	sctx, scancel := context.WithCancel(context.Background())
	req4 := httptest.NewRequest("GET", "/api/jobs/stream", nil).WithContext(sctx)
	req4.AddCookie(cookie)
	rec4 := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec4, req4)
		close(done)
	}()
	time.Sleep(40 * time.Millisecond)
	hub.FinishJob(jobID, "canceled", "", "canceled")
	time.Sleep(40 * time.Millisecond)
	scancel()
	<-done
	if ct := rec4.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if !strings.Contains(rec4.Body.String(), "event: job_finished") {
		t.Fatalf("expected job_finished SSE event, got: %s", rec4.Body.String())
	}
}
