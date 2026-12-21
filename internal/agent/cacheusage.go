package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// cacheUsageTransport normalizes provider prompt-cache usage fields.
// OpenAI-compatible providers report cached prompt tokens as
// usage.prompt_tokens_details.cached_tokens, which the SDK maps to
// TokenUsage.PromptTokenDetails.CachedTokens. DeepSeek (and some
// gateways proxying it) instead report usage.prompt_cache_hit_tokens;
// when only that field is present this transport copies it into
// prompt_tokens_details.cached_tokens so it is recorded uniformly.
type cacheUsageTransport struct {
	base http.RoundTripper
}

func (t cacheUsageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		recordRetryAfter(req.Context(), resp.Header.Get("Retry-After"))
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "json") || strings.Contains(ct, "event-stream") ||
		resp.Header.Get("Content-Encoding") != "" {
		return resp, nil
	}
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, rerr
	}
	if nb := normalizeCacheUsage(body); !bytes.Equal(nb, body) {
		body = nb
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		resp.ContentLength = int64(len(body))
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// normalizeCacheUsage copies usage.prompt_cache_hit_tokens into
// usage.prompt_tokens_details.cached_tokens when the latter is absent
// or zero. Returns body unchanged when nothing needs normalizing.
func normalizeCacheUsage(body []byte) []byte {
	if !bytes.Contains(body, []byte("prompt_cache_hit_tokens")) {
		return body
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return body
	}
	usageRaw, ok := root["usage"]
	if !ok || string(usageRaw) == "null" {
		return body
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(usageRaw, &usage) != nil {
		return body
	}
	var hit int
	if hr, ok := usage["prompt_cache_hit_tokens"]; !ok || json.Unmarshal(hr, &hit) != nil || hit <= 0 {
		return body
	}
	details := map[string]json.RawMessage{}
	if dr, ok := usage["prompt_tokens_details"]; ok && string(dr) != "null" {
		if json.Unmarshal(dr, &details) != nil {
			return body
		}
	}
	var cached int
	if cr, ok := details["cached_tokens"]; ok {
		_ = json.Unmarshal(cr, &cached)
	}
	if cached > 0 {
		return body
	}
	details["cached_tokens"] = json.RawMessage(strconv.Itoa(hit))
	db, err := json.Marshal(details)
	if err != nil {
		return body
	}
	usage["prompt_tokens_details"] = db
	ub, err := json.Marshal(usage)
	if err != nil {
		return body
	}
	root["usage"] = ub
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}
