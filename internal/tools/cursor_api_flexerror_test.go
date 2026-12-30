package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tgagent/internal/core"
)

func TestCursorFlexTextAcceptsStringAndObject(t *testing.T) {
	cases := map[string]string{
		`{"error":"boom"}`: "boom",
		`{"error":{"message":"worker offline","code":"unavailable"}}`: "worker offline (unavailable)",
		`{"error":{"code":"expired"}}`:                                "expired",
		`{"error":null}`:                                              "",
		`{"error":{"error":{"message":"nested"}}}`:                    "nested",
	}
	for in, want := range cases {
		var info CursorRunInfo
		if err := json.Unmarshal([]byte(in), &info); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if info.Error.String() != want {
			t.Errorf("%s: got %q want %q", in, info.Error, want)
		}
	}
	var info CursorRunInfo
	if err := json.Unmarshal([]byte(`{"result":{"text":"done"},"status":"FINISHED"}`), &info); err != nil {
		t.Fatalf("object result: %v", err)
	}
}

// objectErrorPolls serves a run whose poll responses carry an
// object-shaped "error" field. failAfter object errors end in ERROR;
// otherwise the run finishes.
func objectErrorPolls(t *testing.T, polls *int32, failAtEnd bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents":
			fmt.Fprint(w, `{"agent":{"id":"bc-obj-1","status":"ACTIVE","url":"https://cursor.com/agents/bc-obj-1","latestRunId":"run-o1"},"run":{"id":"run-o1","agentId":"bc-obj-1","status":"CREATING"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents/bc-obj-1/runs/run-o1":
			n := atomic.AddInt32(polls, 1)
			switch {
			case n <= 8:
				// Object-shaped error while the run is still going.
				fmt.Fprint(w, `{"id":"run-o1","agentId":"bc-obj-1","status":"RUNNING","error":{"message":"transient worker hiccup","code":"retry"}}`)
			case failAtEnd:
				fmt.Fprint(w, `{"id":"run-o1","agentId":"bc-obj-1","status":"ERROR","error":{"message":"worker ran out of disk","code":"resource_exhausted"}}`)
			default:
				fmt.Fprint(w, `{"id":"run-o1","agentId":"bc-obj-1","status":"FINISHED","result":"問題清單整理完成"}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestCursorAPIObjectErrorKeepsPollingAndFinishes(t *testing.T) {
	var polls int32
	srv := objectErrorPolls(t, &polls, false)
	defer srv.Close()
	d := &Deps{Store: openCursorTestStore(t), CursorKey: "key_obj", CursorAPIBaseURL: srv.URL, CursorPollInterval: 5 * 1000 * 1000}
	out, err := runCursorTask(context.Background(), d, core.ToolContext{AccountID: "a", ChatID: 1, Initiator: "operator", FullAccess: true, RunID: "job-obj"},
		cursorTaskOpts{Workspace: "/var/www/html/dc-cog-clone", Prompt: "分析"})
	if err != nil {
		t.Fatalf("object-shaped error must not fail the run: %v (out=%s)", err, out)
	}
	if !strings.Contains(out, "問題清單整理完成") || atomic.LoadInt32(&polls) < 9 {
		t.Fatalf("unexpected out=%s polls=%d", out, polls)
	}
}

func TestCursorAPIObjectErrorSurfacesMessage(t *testing.T) {
	var polls int32
	srv := objectErrorPolls(t, &polls, true)
	defer srv.Close()
	d := &Deps{Store: openCursorTestStore(t), CursorKey: "key_obj", CursorAPIBaseURL: srv.URL, CursorPollInterval: 5 * 1000 * 1000}
	_, err := runCursorTask(context.Background(), d, core.ToolContext{AccountID: "a", ChatID: 1, Initiator: "operator", FullAccess: true, RunID: "job-obj2"},
		cursorTaskOpts{Workspace: "/var/www/html/dc-cog-clone", Prompt: "分析"})
	if err == nil || !strings.Contains(err.Error(), "worker ran out of disk") || !strings.Contains(err.Error(), "resource_exhausted") {
		t.Fatalf("expected API error message surfaced, got %v", err)
	}
	if strings.Contains(err.Error(), "decode") {
		t.Fatalf("decode error leaked: %v", err)
	}
}
