package decision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

func testStoreAndSecrets(t *testing.T) (*store.Store, *secrets.Box) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, err := secrets.NewBox([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	return st, sec
}

func TestGeminiClientRequestAndResponse(t *testing.T) {
	var gotKey string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"q1": {"type": "noul", "noul": 0.91, "confidence": 0.91},
				"q2": {"type": "choice", "choice": "tech", "probabilities": {"tech": 0.88, "other": 0.12}, "confidence": 0.88},
				"q3": {"type": "score", "score": 2.4, "legend": {"0": "low", "1": "mid", "2": "high", "3": "crit"}, "probabilities": {"0": 0.0, "1": 0.1, "2": 0.4, "3": 0.5}, "confidence": 0.5}
			},
			"usage": {"total_input_tokens": 123, "total_output_tokens": 0, "total_tokens": 123}
		}`))
	}))
	defer srv.Close()

	cl := &GeminiClient{APIKey: "gm-key-123", Endpoint: srv.URL, HTTPClient: srv.Client()}
	resp, err := cl.Decide(context.Background(), Request{
		State: "系統故障了",
		Questions: map[string]Question{
			"q1": {Type: "noul", Instructions: "是故障嗎？", NoulCriteria: &NoulCriteria{True: "是故障", False: "非故障"}},
			"q2": {Type: "choice", Instructions: "哪一組？", ChoiceCriteria: map[string]string{"tech": "技術", "other": "其他"}},
			"q3": {Type: "score", Instructions: "嚴重度？", ScoreCriteria: []string{"low", "mid", "high", "crit"}},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if gotKey != "gm-key-123" {
		t.Fatalf("x-goog-api-key = %q", gotKey)
	}
	if gotBody["model"] != "gemini-decision-2" {
		t.Fatalf("model = %v", gotBody["model"])
	}
	inp, _ := gotBody["input"].(string)
	if !strings.HasSuffix(inp, GeminiEOFDelimiter) {
		t.Fatalf("missing EOF delimiter in input: %q", inp)
	}
	qs := gotBody["questions"].(map[string]any)
	q1 := qs["q1"].(map[string]any)
	crit := q1["criteria"].(map[string]any)
	if crit["true_description"] != "是故障" || crit["false_description"] != "非故障" {
		t.Fatalf("gemini noul criteria wrong: %v", crit)
	}
	if resp.Answers["q1"].Noul != 0.91 || resp.Answers["q2"].Choice != "tech" || resp.Answers["q3"].Score != 2.4 {
		t.Fatalf("unexpected answers: %+v", resp.Answers)
	}
	if resp.Usage.InputTokens != 123 || resp.Usage.OutputTokens != 0 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestGeminiClientBlockedPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"answers":{},"prompt_feedback":{"block_reason":"safety","block_reason_message":"blocked"}}`))
	}))
	defer srv.Close()
	cl := &GeminiClient{APIKey: "k", Endpoint: srv.URL, HTTPClient: srv.Client()}
	_, err := cl.Decide(context.Background(), Request{
		State:     "x",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "ok?"}},
	})
	if err == nil || !strings.Contains(err.Error(), "prompt blocked") {
		t.Fatalf("expected prompt blocked error, got %v", err)
	}
}

func TestClefClientWrappedAndUnwrappedAndBatching(t *testing.T) {
	for _, wrapped := range []bool{true, false} {
		t.Run(fmt.Sprintf("wrapped=%v", wrapped), func(t *testing.T) {
			var calls atomic.Int32
			var maxBatch atomic.Int32
			var gotAuth, gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				gotAuth = r.Header.Get("Authorization")
				gotPath = r.URL.Path
				var body struct {
					Model     string                    `json:"model"`
					State     string                    `json:"state"`
					Questions map[string]map[string]any `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if body.Model != "clef-2" {
					t.Fatalf("model selector = %q, want clef-2", body.Model)
				}
				if int32(len(body.Questions)) > maxBatch.Load() {
					maxBatch.Store(int32(len(body.Questions)))
				}
				if len(body.Questions) > 64 {
					t.Fatalf("batch exceeded 64: %d", len(body.Questions))
				}
				// Verify Clef uses "true"/"false" in criteria, not true_description.
				for _, q := range body.Questions {
					if crit, ok := q["criteria"].(map[string]any); ok {
						if _, hasTD := crit["true_description"]; hasTD {
							t.Fatalf("clef received gemini criteria key: %v", crit)
						}
					}
				}
				answers := map[string]any{}
				for id := range body.Questions {
					answers[id] = map[string]any{"type": "noul", "noul": 0.75}
				}
				inner := map[string]any{
					"model":   "clef-2",
					"answers": answers,
					"usage":   map[string]any{"input_tokens": 50, "output_tokens": 0},
				}
				w.Header().Set("Content-Type", "application/json")
				if wrapped {
					_ = json.NewEncoder(w).Encode(map[string]any{"result": inner, "success": true, "errors": []any{}})
				} else {
					_ = json.NewEncoder(w).Encode(inner)
				}
			}))
			defer srv.Close()

			qs := map[string]Question{}
			for i := 0; i < 70; i++ {
				qs[fmt.Sprintf("q_%02d", i)] = Question{
					Type:         "noul",
					Instructions: "yes?",
					NoulCriteria: &NoulCriteria{True: "yes", False: "no"},
				}
			}
			cl := &ClefClient{
				AccountID:  "acct123",
				APIToken:   "cf-tok",
				ModelName:  "@cf/cloudflare/clef-2",
				BaseURL:    srv.URL,
				HTTPClient: srv.Client(),
			}
			resp, err := cl.Decide(context.Background(), Request{State: "hello", Questions: qs})
			if err != nil {
				t.Fatalf("Decide: %v", err)
			}
			if gotAuth != "Bearer cf-tok" {
				t.Fatalf("auth = %q", gotAuth)
			}
			if gotPath != "/accounts/acct123/ai/run/@cf/cloudflare/clef-2" {
				t.Fatalf("path = %q", gotPath)
			}
			if calls.Load() != 2 {
				t.Fatalf("calls = %d, want 2 (64 + 6)", calls.Load())
			}
			if maxBatch.Load() != 64 {
				t.Fatalf("maxBatch = %d, want 64", maxBatch.Load())
			}
			if len(resp.Answers) != 70 {
				t.Fatalf("answers = %d, want 70", len(resp.Answers))
			}
			if resp.Usage.InputTokens != 100 {
				t.Fatalf("usage = %+v", resp.Usage)
			}
		})
	}
}

func TestServiceCircuitBreakerOn429(t *testing.T) {
	st, sec := testStoreAndSecrets(t)
	enc, _ := sec.EncryptString("gm-key")
	_ = st.SetSetting("decision_provider", "gemini")
	_ = st.SetSetting("gemini_api_key_enc", enc)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	svc := &Service{
		Store:          st,
		Secrets:        sec,
		HTTPClient:     srv.Client(),
		GeminiEndpoint: srv.URL,
		Cooldown:       60 * time.Second,
		Now:            func() time.Time { return now },
	}

	req := Request{State: "s", Questions: map[string]Question{"q": {Type: "noul", Instructions: "ok?"}}}
	// First call hits HTTP 429 and trips circuit breaker.
	if _, err := svc.Decide(context.Background(), req); err == nil {
		t.Fatal("expected 429 error")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	// Second call within 60s returns ErrCircuitOpen without hitting server.
	_, err := svc.Decide(context.Background(), req)
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server should not be hit while circuit open, hits = %d", hits.Load())
	}
	// After 61s circuit closes and retries.
	now = now.Add(61 * time.Second)
	_, _ = svc.Decide(context.Background(), req)
	if hits.Load() != 2 {
		t.Fatalf("expected retry after cooldown, hits = %d", hits.Load())
	}
}
