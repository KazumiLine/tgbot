package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestCachedTokensExtractedFromUsage(t *testing.T) {
	cases := []struct {
		name, usage string
		want        int
	}{
		{"openai style", `"usage":{"prompt_tokens":1000,"completion_tokens":5,"total_tokens":1005,"prompt_tokens_details":{"cached_tokens":768}}`, 768},
		{"deepseek style", `"usage":{"prompt_tokens":1000,"completion_tokens":5,"total_tokens":1005,"prompt_cache_hit_tokens":640,"prompt_cache_miss_tokens":360}`, 640},
		{"no cache info", `"usage":{"prompt_tokens":1000,"completion_tokens":5,"total_tokens":1005}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],%s}`, c.usage)
			}))
			defer srv.Close()
			var got Usage
			runner := &Runner{OnUsage: func(_ string, _ Profile, u Usage) { got = u }}
			p := Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"}
			res, err := runner.Run(context.Background(), "a1", p, "sys", []*schema.Message{schema.UserMessage("hi")}, nil, 3)
			if err != nil {
				t.Fatal(err)
			}
			if res.Usage.Cached != c.want || got.Cached != c.want || got.Prompt != 1000 {
				t.Fatalf("run usage=%+v onUsage=%+v want cached=%d", res.Usage, got, c.want)
			}
			got = Usage{}
			if _, err := runner.Generate(context.Background(), "a1", p, "sys", "hi"); err != nil {
				t.Fatal(err)
			}
			if got.Cached != c.want {
				t.Fatalf("generate usage=%+v want cached=%d", got, c.want)
			}
		})
	}
}

func TestNormalizeCacheUsageKeepsExistingDetails(t *testing.T) {
	in := `{"usage":{"prompt_tokens":10,"prompt_cache_hit_tokens":3,"prompt_tokens_details":{"cached_tokens":7}}}`
	if out := string(normalizeCacheUsage([]byte(in))); out != in {
		t.Fatalf("existing cached_tokens overwritten: %s", out)
	}
	if out := string(normalizeCacheUsage([]byte(`{"choices":[]}`))); out != `{"choices":[]}` {
		t.Fatalf("unrelated body changed: %s", out)
	}
}
