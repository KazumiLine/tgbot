package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/scheduler"
	"tgagent/internal/store"
)

func TestWebhookHandler(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sched := scheduler.New(st)
	var mu sync.Mutex
	var ran []string
	sched.Run = func(ctx context.Context, r scheduler.Routine) error {
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, r.Prompt)
		return nil
	}
	r, err := sched.CreateFull(scheduler.Routine{AccountID: "a1", Name: "hook", Kind: "routine",
		Prompt: "處理 webhook", IntervalMinutes: 60, Enabled: true, TriggerType: "webhook"})
	if err != nil {
		t.Fatal(err)
	}
	handler := webhookHandler(st, sched)
	call := func(secret, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/a1/"+r.ID, strings.NewReader(body))
		req.SetPathValue("accountID", "a1")
		req.SetPathValue("routineID", r.ID)
		if secret != "" {
			req.Header.Set("X-Webhook-Secret", secret)
		}
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}
	// No secret configured: disabled.
	if code := call("anything", "x"); code != http.StatusForbidden {
		t.Fatalf("no-secret code=%d", code)
	}
	_ = st.SetSetting("webhook_secret:a1", "s3cret")
	if code := call("wrong", "x"); code != http.StatusForbidden {
		t.Fatalf("wrong-secret code=%d", code)
	}
	if code := call("s3cret", `{"event":"deploy"}`); code != http.StatusAccepted {
		t.Fatalf("ok code=%d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ran)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 1 || !strings.Contains(ran[0], "deploy") {
		t.Fatalf("ran=%v", ran)
	}
}
