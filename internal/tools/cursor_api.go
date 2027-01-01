package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

const (
	DefaultCursorAPIBaseURL   = "https://api.cursor.com"
	DefaultCursorPollInterval = 5 * time.Second
	DefaultCursorEnvType      = "machine"
	DefaultCursorEnvName      = "vultr"
	DefaultCursorRepoURL      = "https://origin.cursor.com/moumoux001/dc-cog-clone"
	DefaultCursorRepoRef      = "master"

	// Cursor API settings keys in store.
	CursorRepoURLSettingKey      = "cursor_repo_url"
	CursorRepoRefSettingKey      = "cursor_repo_ref"
	CursorEnvTypeSettingKey      = "cursor_env_type"
	CursorEnvNameSettingKey      = "cursor_env_name"
	CursorModelSettingKey        = "cursor_model"
	CursorProjectReposSettingKey = "cursor_project_repos"
)

// CursorMeResponse is returned by GET /v0/me.
type CursorMeResponse struct {
	APIKeyName string `json:"apiKeyName"`
	CreatedAt  string `json:"createdAt"`
	UserEmail  string `json:"userEmail"`
}

// CursorPromptImage is an image input for Cursor Cloud Agents API v1.
type CursorPromptImage struct {
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	URL      string `json:"url,omitempty"`
}

// CursorPrompt is the prompt payload for CreateAgent and SendFollowup.
type CursorPrompt struct {
	Text   string              `json:"text"`
	Images []CursorPromptImage `json:"images,omitempty"`
}

// CursorModelSelection selects a specific model ID on POST /v1/agents.
type CursorModelSelection struct {
	ID string `json:"id"`
}

// CursorEnvTarget selects cloud VM, self-hosted pool, or My Machines worker.
type CursorEnvTarget struct {
	Type string `json:"type"`           // cloud | pool | machine
	Name string `json:"name,omitempty"` // pool or machine name
}

// CursorRepoSpec specifies a repository and starting ref for POST /v1/agents.
type CursorRepoSpec struct {
	URL         string `json:"url"`
	StartingRef string `json:"startingRef,omitempty"`
	PRURL       string `json:"prUrl,omitempty"`
}

// CreateCursorAgentRequest is the body of POST /v1/agents.
type CreateCursorAgentRequest struct {
	Prompt CursorPrompt          `json:"prompt"`
	Model  *CursorModelSelection `json:"model,omitempty"`
	Name   string                `json:"name,omitempty"`
	Env    *CursorEnvTarget      `json:"env,omitempty"`
	Repos  []CursorRepoSpec      `json:"repos,omitempty"`
}

// CursorAgentInfo is the durable agent object returned by v1 endpoints.
type CursorAgentInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"` // ACTIVE | IDLE | ARCHIVED
	URL         string `json:"url"`
	LatestRunID string `json:"latestRunId"`
}

// CursorGitBranch describes a branch/PR pushed by the agent.
type CursorGitBranch struct {
	RepoURL string `json:"repoUrl,omitempty"`
	Branch  string `json:"branch,omitempty"`
	PRURL   string `json:"prUrl,omitempty"`
}

// CursorRunGit holds pushed branches for a run.
type CursorRunGit struct {
	Branches []CursorGitBranch `json:"branches,omitempty"`
}

// CursorFlexText is a run field that the Cursor API may return either as
// a string or as an object (e.g. {"message":..., "code":...}) or array.
// It always decodes to text so an unexpected shape never fails the poll.
type CursorFlexText string

func (t CursorFlexText) String() string { return string(t) }

func (t *CursorFlexText) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*t = ""
		return nil
	}
	switch b[0] {
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = CursorFlexText(s)
	case '{':
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			*t = CursorFlexText(string(b))
			return nil
		}
		msg := ""
		for _, k := range []string{"message", "error", "detail", "details", "reason", "description"} {
			if raw, ok := m[k]; ok {
				var sub CursorFlexText
				if sub.UnmarshalJSON(raw) == nil && strings.TrimSpace(string(sub)) != "" {
					msg = strings.TrimSpace(string(sub))
					break
				}
			}
		}
		code := ""
		if raw, ok := m["code"]; ok {
			var c CursorFlexText
			if c.UnmarshalJSON(raw) == nil {
				code = strings.TrimSpace(string(c))
			}
		}
		switch {
		case msg != "" && code != "":
			*t = CursorFlexText(msg + " (" + code + ")")
		case msg != "":
			*t = CursorFlexText(msg)
		case code != "":
			*t = CursorFlexText(code)
		default:
			*t = CursorFlexText(string(b))
		}
	default:
		// Numbers, booleans, arrays: keep a compact rendering.
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			*t = CursorFlexText(string(b))
			return nil
		}
		if arr, ok := v.([]any); ok {
			parts := make([]string, 0, len(arr))
			for _, it := range arr {
				ib, _ := json.Marshal(it)
				var sub CursorFlexText
				_ = sub.UnmarshalJSON(ib)
				if s := strings.TrimSpace(string(sub)); s != "" {
					parts = append(parts, s)
				}
			}
			*t = CursorFlexText(strings.Join(parts, "; "))
			return nil
		}
		*t = CursorFlexText(strings.Trim(string(b), `"`))
	}
	return nil
}

// CursorRunInfo is returned by POST /v1/agents (initial run) and GET /v1/agents/{id}/runs/{runId}.
type CursorRunInfo struct {
	ID         string         `json:"id"`
	AgentID    string         `json:"agentId"`
	Status     string         `json:"status"` // CREATING | RUNNING | WAITING_FOR_BACKGROUND_WORK | FINISHED | ERROR | CANCELLED | EXPIRED
	DurationMS int64          `json:"durationMs,omitempty"`
	Result     CursorFlexText `json:"result,omitempty"`
	Error      CursorFlexText `json:"error,omitempty"`
	Git        *CursorRunGit  `json:"git,omitempty"`
}

// CreateCursorAgentResponse is returned by POST /v1/agents.
type CreateCursorAgentResponse struct {
	Agent CursorAgentInfo `json:"agent"`
	Run   CursorRunInfo   `json:"run"`
}

// CursorFollowupRequest is the body of POST /v1/agents/{id}/runs.
type CursorFollowupRequest struct {
	Prompt   CursorPrompt `json:"prompt"`
	Delivery string       `json:"delivery,omitempty"` // "" or "steer"
}

// CursorFollowupResponse is returned by POST /v1/agents/{id}/runs.
type CursorFollowupResponse struct {
	ID       string         `json:"id,omitempty"`
	AgentID  string         `json:"agentId,omitempty"`
	Status   string         `json:"status,omitempty"`
	Delivery string         `json:"delivery,omitempty"` // steered | queued
	RunID    string         `json:"runId,omitempty"`
	Run      *CursorRunInfo `json:"run,omitempty"`
}

// CursorAPIError represents a non-2xx HTTP response from Cursor API.
type CursorAPIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *CursorAPIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("cursor api HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("cursor api HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("cursor api HTTP %d", e.StatusCode)
}

// sanitizeCursorSecret strips the API key from any error or text so it never
// leaks into logs, tool outputs, or chat messages.
func sanitizeCursorSecret(s, apiKey string) string {
	if apiKey == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, apiKey, "[REDACTED]")
}

// CursorAPIClient talks to Cursor Cloud Agents API (v1 + /v0/me).
type CursorAPIClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

func NewCursorAPIClient(baseURL, apiKey string, hc *http.Client) *CursorAPIClient {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultCursorAPIBaseURL
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &CursorAPIClient{
		BaseURL:    baseURL,
		APIKey:     strings.TrimSpace(apiKey),
		HTTPClient: hc,
	}
}

func (c *CursorAPIClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	if c == nil || c.APIKey == "" {
		return errors.New("cursor API key is not configured")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return errors.New(sanitizeCursorSecret(err.Error(), c.APIKey))
	}
	req.SetBasicAuth(c.APIKey, "")
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return errors.New(sanitizeCursorSecret(err.Error(), c.APIKey))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return errors.New(sanitizeCursorSecret(err.Error(), c.APIKey))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &CursorAPIError{StatusCode: resp.StatusCode}
		var parsed struct {
			Error   any    `json:"error"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &parsed) == nil {
			apiErr.Code = parsed.Code
			apiErr.Message = parsed.Message
			if m, ok := parsed.Error.(map[string]any); ok {
				if apiErr.Code == "" {
					if v, ok := m["code"].(string); ok {
						apiErr.Code = v
					}
				}
				if apiErr.Message == "" {
					if v, ok := m["message"].(string); ok {
						apiErr.Message = v
					}
				}
			} else if s, ok := parsed.Error.(string); ok && apiErr.Message == "" {
				apiErr.Message = s
			}
		}
		if apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(truncate(string(raw), 300))
		}
		apiErr.Message = sanitizeCursorSecret(apiErr.Message, c.APIKey)
		return apiErr
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("cursor api decode response: %w", err)
		}
	}
	return nil
}

// TestConnection verifies the API key via GET /v0/me.
func (c *CursorAPIClient) TestConnection(ctx context.Context) (*CursorMeResponse, error) {
	var out CursorMeResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v0/me", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TestCursorAPIKey validates an API key against GET /v0/me.
func TestCursorAPIKey(ctx context.Context, baseURL, apiKey string) (*CursorMeResponse, error) {
	return NewCursorAPIClient(baseURL, apiKey, &http.Client{Timeout: 15 * time.Second}).TestConnection(ctx)
}

func (c *CursorAPIClient) CreateAgent(ctx context.Context, req CreateCursorAgentRequest) (*CreateCursorAgentResponse, error) {
	var out CreateCursorAgentResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/agents", req, &out); err != nil {
		return nil, err
	}
	if out.Agent.ID == "" {
		return nil, errors.New("cursor api returned empty agent id")
	}
	if out.Agent.URL == "" {
		out.Agent.URL = "https://cursor.com/agents/" + out.Agent.ID
	}
	if out.Run.ID == "" && out.Agent.LatestRunID != "" {
		out.Run.ID = out.Agent.LatestRunID
	}
	return &out, nil
}

func (c *CursorAPIClient) GetAgent(ctx context.Context, agentID string) (*CursorAgentInfo, error) {
	var out CursorAgentInfo
	if err := c.doJSON(ctx, http.MethodGet, "/v1/agents/"+url.PathEscape(agentID), nil, &out); err != nil {
		return nil, err
	}
	if out.URL == "" && out.ID != "" {
		out.URL = "https://cursor.com/agents/" + out.ID
	}
	return &out, nil
}

func (c *CursorAPIClient) GetRun(ctx context.Context, agentID, runID string) (*CursorRunInfo, error) {
	var out CursorRunInfo
	path := "/v1/agents/" + url.PathEscape(agentID) + "/runs/" + url.PathEscape(runID)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *CursorAPIClient) CancelRun(ctx context.Context, agentID, runID string) error {
	path := "/v1/agents/" + url.PathEscape(agentID) + "/runs/" + url.PathEscape(runID) + "/cancel"
	return c.doJSON(ctx, http.MethodPost, path, nil, nil)
}

func (c *CursorAPIClient) SendFollowup(ctx context.Context, agentID string, prompt CursorPrompt, steer bool) (*CursorFollowupResponse, error) {
	req := CursorFollowupRequest{Prompt: prompt}
	if steer {
		req.Delivery = "steer"
	}
	var out CursorFollowupResponse
	path := "/v1/agents/" + url.PathEscape(agentID) + "/runs"
	if err := c.doJSON(ctx, http.MethodPost, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CursorAPIConfig holds resolved target settings for one cursor_task dispatch.
type CursorAPIConfig struct {
	EnvType string // machine | pool | cloud
	EnvName string
	RepoURL string
	RepoRef string
	Model   string
}

// ResolveCursorAPIConfig resolves target env/repo/ref/model from store settings and per-call overrides.
func ResolveCursorAPIConfig(st *store.Store, workspace, repoOverride, refOverride, modelOverride string) CursorAPIConfig {
	cfg := CursorAPIConfig{
		EnvType: DefaultCursorEnvType,
		EnvName: DefaultCursorEnvName,
		RepoURL: DefaultCursorRepoURL,
		RepoRef: DefaultCursorRepoRef,
	}
	if st != nil {
		if v := strings.ToLower(strings.TrimSpace(st.GetSetting(CursorEnvTypeSettingKey))); v == "cloud" || v == "pool" || v == "machine" {
			cfg.EnvType = v
		}
		if v := strings.TrimSpace(st.GetSetting(CursorEnvNameSettingKey)); v != "" {
			cfg.EnvName = v
		} else if cfg.EnvType == "cloud" {
			cfg.EnvName = ""
		}
		if v := strings.TrimSpace(st.GetSetting(CursorRepoURLSettingKey)); v != "" {
			cfg.RepoURL = v
		}
		if v := strings.TrimSpace(st.GetSetting(CursorRepoRefSettingKey)); v != "" {
			cfg.RepoRef = v
		}
		if v := strings.TrimSpace(st.GetSetting(CursorModelSettingKey)); v != "" {
			cfg.Model = v
		}
		// Per-project mapping: lines of "workspace_path=repo_url[@ref]".
		if rawMap := strings.TrimSpace(st.GetSetting(CursorProjectReposSettingKey)); rawMap != "" && strings.TrimSpace(workspace) != "" {
			wsClean := strings.TrimRight(strings.TrimSpace(workspace), "/")
			for _, line := range strings.Split(rawMap, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				k, v, ok := strings.Cut(line, "=")
				if !ok {
					continue
				}
				if strings.TrimRight(strings.TrimSpace(k), "/") == wsClean {
					v = strings.TrimSpace(v)
					if idx := strings.LastIndex(v, "@"); idx > strings.LastIndex(v, "/") {
						cfg.RepoURL = strings.TrimSpace(v[:idx])
						if r := strings.TrimSpace(v[idx+1:]); r != "" {
							cfg.RepoRef = r
						}
					} else if v != "" {
						cfg.RepoURL = v
					}
					break
				}
			}
		}
	}
	if v := strings.TrimSpace(repoOverride); v != "" {
		cfg.RepoURL = v
	}
	if v := strings.TrimSpace(refOverride); v != "" {
		cfg.RepoRef = v
	}
	if v := strings.TrimSpace(modelOverride); v != "" {
		cfg.Model = v
	}
	return cfg
}

// isCursorDecodeError reports whether a Cursor API call failed only
// because the response body could not be decoded.
func isCursorDecodeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "cursor api decode response")
}

func isCursorRunTerminal(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "FINISHED", "ERROR", "CANCELLED", "EXPIRED":
		return true
	default:
		return false
	}
}

func (d *Deps) cursorPollInterval() time.Duration {
	if d != nil && d.CursorPollInterval > 0 {
		return d.CursorPollInterval
	}
	return DefaultCursorPollInterval
}

func (d *Deps) emitCursorNotice(ctx context.Context, runID, agentID, text string) {
	if d == nil || d.OnCursorNotice == nil || strings.TrimSpace(text) == "" {
		return
	}
	msgID := d.OnCursorNotice(ctx, runID, text)
	if msgID > 0 && agentID != "" && d.Store != nil {
		_ = d.Store.UpdateCursorAgentProgressMsg(agentID, msgID)
	}
}

type cursorTaskOpts struct {
	Workspace   string
	Prompt      string
	Model       string
	Resume      bool
	RepoURL     string
	RepoRef     string
	Attachments []string
	MsgIDs      []int
}

func runCursorTask(ctx context.Context, d *Deps, tc core.ToolContext, opts cursorTaskOpts) (string, error) {
	apiKey := ""
	if d != nil {
		apiKey = strings.TrimSpace(d.CursorKey)
	}
	if apiKey == "" {
		d.emitCursorNotice(ctx, tc.RunID, "", "尚未設定 Cursor API Key，這次先改用本機 Cursor CLI 處理")
		out, err := runCursorCLI(ctx, d, tc, opts.Workspace, opts.Prompt, opts.Model, opts.Resume)
		if out != "" {
			out = "[fallback: no Cursor API key configured, used local Cursor CLI]\n" + out
		}
		return out, err
	}
	if prev, ok := d.cursorWorkerMismatchFor(tc.RunID); ok {
		// A previous dispatch in this turn found no matching worker.
		// Re-dispatching the same way would fail again: report instead.
		msg := "cursor api not dispatched: 先前這輪派工失敗，原因是沒有符合條件的 Cursor worker（" + prev + "）。不要用同樣方式重新派工；請直接告訴使用者 Cursor worker 沒有接到任務、需要檢查 worker 名稱設定。"
		d.noteCursorOutcome(tc.RunID, CursorOutcome{Err: msg, Prompt: opts.Prompt})
		return msg, errors.New(msg)
	}
	return runCursorAPI(ctx, d, tc, apiKey, opts)
}

func runCursorAPI(ctx context.Context, d *Deps, tc core.ToolContext, apiKey string, opts cursorTaskOpts) (string, error) {
	cfg := ResolveCursorAPIConfig(d.Store, opts.Workspace, opts.RepoURL, opts.RepoRef, opts.Model)
	fullPrompt := cursorPromptFor(tc, opts.Prompt)
	// Media paths inside the data dir are rewritten to staged copies the
	// self-hosted worker can read.
	fullPrompt, stagedFromPrompt := stageCursorPromptMediaPaths(d, fullPrompt)

	att := collectCursorAttachments(ctx, d, tc, opts.Attachments, opts.MsgIDs, cfg.EnvType)
	att.FileCount += stagedFromPrompt
	if att.TextAppendix != "" {
		fullPrompt = fullPrompt + "\n\n" + att.TextAppendix
	}

	req := CreateCursorAgentRequest{
		Prompt: CursorPrompt{
			Text:   fullPrompt,
			Images: att.Images,
		},
		Name: cursorAgentDisplayName(tc.UserText, opts.Prompt),
	}
	if cfg.Model != "" {
		req.Model = &CursorModelSelection{ID: cfg.Model}
	}
	if cfg.EnvType != "" {
		env := &CursorEnvTarget{Type: cfg.EnvType}
		if cfg.EnvName != "" {
			env.Name = cfg.EnvName
		}
		req.Env = env
	}
	if cfg.RepoURL != "" {
		req.Repos = []CursorRepoSpec{{
			URL:         cfg.RepoURL,
			StartingRef: cfg.RepoRef,
		}}
	}

	client := NewCursorAPIClient(d.CursorAPIBaseURL, apiKey, d.CursorHTTPClient)
	created, err := client.CreateAgent(ctx, req)
	if err != nil {
		safeErr := sanitizeCursorSecret(err.Error(), apiKey)
		if d.Store != nil {
			d.Store.LogChat("warn", tc.AccountID, tc.ChatID, "cursor api launch failed, falling back to local CLI: "+safeErr)
		}
		d.emitCursorNotice(ctx, tc.RunID, "", "Cursor API 派工失敗，先改用本機 Cursor CLI 處理")
		cliOut, cliErr := runCursorCLI(ctx, d, tc, opts.Workspace, opts.Prompt, opts.Model, opts.Resume)
		prefix := fmt.Sprintf("[fallback: Cursor API launch failed (%s), used local Cursor CLI]\n", safeErr)
		return prefix + cliOut, cliErr
	}

	agentID := created.Agent.ID
	runID := created.Run.ID
	agentURL := created.Agent.URL

	// Persist on agent_jobs and cursor_agents before polling.
	if d.Store != nil {
		_ = d.Store.UpdateAgentJobCursor(tc.RunID, agentID, runID, agentURL)
		_ = d.Store.UpsertCursorAgent(store.CursorAgent{
			AgentID:       agentID,
			JobID:         tc.RunID,
			AccountID:     tc.AccountID,
			ChatID:        tc.ChatID,
			RunID:         runID,
			AgentURL:      agentURL,
			Workspace:     opts.Workspace,
			RepoURL:       cfg.RepoURL,
			Status:        "running",
			TriggerMsgID:  tc.TriggerMsgID,
			PromptPreview: cursorAgentDisplayName(tc.UserText, opts.Prompt),
		})
	}
	if d.OnCursorAgentLaunched != nil {
		d.OnCursorAgentLaunched(tc.RunID, agentID, runID, agentURL)
	}
	d.emitCursorNotice(ctx, tc.RunID, agentID, fmt.Sprintf("已交給 Cursor 處理：%s", agentURL))

	// Poll status under the Cursor budget & deadline logic.
	cctx, cancel := cursorRunContext(ctx, d.CursorBudget())
	defer cancel()

	runInfo := &created.Run
	pollEvery := d.cursorPollInterval()
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	consecutivePollErrs := 0
	for !isCursorRunTerminal(runInfo.Status) {
		select {
		case <-cctx.Done():
			cancelReason := "canceled"
			if errors.Is(cctx.Err(), context.DeadlineExceeded) {
				cancelReason = "timeout"
			}
			// Best-effort remote cancel on operator takeover, admin cancel, or timeout.
			cancelCtx, cancelDone := context.WithTimeout(context.Background(), 10*time.Second)
			if runID != "" {
				_ = client.CancelRun(cancelCtx, agentID, runID)
			}
			cancelDone()
			if d.Store != nil {
				st := "canceled"
				if cancelReason == "timeout" {
					st = "failed"
				}
				_ = d.Store.UpdateCursorAgentStatus(agentID, runID, st)
			}
			cerr := fmt.Errorf("cursor api run %s (%s): %w", cancelReason, agentURL, cctx.Err())
			d.noteCursorOutcome(tc.RunID, CursorOutcome{Err: cerr.Error(), Prompt: fullPrompt})
			return fmt.Sprintf("cursor api %s (agent=%s url=%s)", cancelReason, agentID, agentURL), cerr
		case <-ticker.C:
			if runID == "" {
				ag, err := client.GetAgent(cctx, agentID)
				if err != nil {
					if cctx.Err() == nil && isCursorDecodeError(err) {
						log.Printf("cursor api poll agent decode failed (agent=%s), keep polling: %s",
							agentID, sanitizeCursorSecret(err.Error(), apiKey))
						continue
					}
					consecutivePollErrs++
					if consecutivePollErrs >= 6 {
						cerr := fmt.Errorf("cursor api poll agent failed: %s", sanitizeCursorSecret(err.Error(), apiKey))
						if d.Store != nil {
							_ = d.Store.UpdateCursorAgentStatus(agentID, runID, "failed")
						}
						d.noteCursorOutcome(tc.RunID, CursorOutcome{Err: cerr.Error(), Prompt: fullPrompt})
						return fmt.Sprintf("cursor api error (agent=%s url=%s)", agentID, agentURL), cerr
					}
					continue
				}
				consecutivePollErrs = 0
				if ag.LatestRunID != "" {
					runID = ag.LatestRunID
					if d.Store != nil {
						_ = d.Store.UpdateAgentJobCursor(tc.RunID, agentID, runID, agentURL)
						_ = d.Store.UpdateCursorAgentStatus(agentID, runID, "running")
					}
				}
				if strings.EqualFold(ag.Status, "IDLE") || strings.EqualFold(ag.Status, "ARCHIVED") {
					runInfo.Status = "FINISHED"
				}
				continue
			}
			next, err := client.GetRun(cctx, agentID, runID)
			if err != nil {
				if cctx.Err() != nil {
					continue
				}
				if isCursorDecodeError(err) {
					// The run may still be going: never mark it failed
					// because one response could not be decoded.
					log.Printf("cursor api poll decode failed (agent=%s run=%s), keep polling: %s",
						agentID, runID, sanitizeCursorSecret(err.Error(), apiKey))
					continue
				}
				consecutivePollErrs++
				if consecutivePollErrs >= 6 {
					cerr := fmt.Errorf("cursor api poll failed: %s", sanitizeCursorSecret(err.Error(), apiKey))
					if d.Store != nil {
						_ = d.Store.UpdateCursorAgentStatus(agentID, runID, "failed")
					}
					d.noteCursorOutcome(tc.RunID, CursorOutcome{Err: cerr.Error(), Prompt: fullPrompt})
					return fmt.Sprintf("cursor api error (agent=%s url=%s)", agentID, agentURL), cerr
				}
				continue
			}
			consecutivePollErrs = 0
			runInfo = next
		}
	}

	statusUpper := strings.ToUpper(strings.TrimSpace(runInfo.Status))
	if d.Store != nil {
		st := "idle"
		switch statusUpper {
		case "ERROR", "EXPIRED":
			st = "failed"
		case "CANCELLED":
			st = "canceled"
		}
		_ = d.Store.UpdateCursorAgentStatus(agentID, runID, st)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "cursor api done (status=%s agent=%s run=%s url=%s env=%s)\n",
		statusUpper, agentID, runID, agentURL, cfg.EnvType)
	if len(att.Images) > 0 || att.FileCount > 0 {
		fmt.Fprintf(&sb, "attachments_sent: images=%d files=%d\n", len(att.Images), att.FileCount)
	}
	if len(att.Warnings) > 0 {
		fmt.Fprintf(&sb, "attachment_warnings: %s\n", strings.Join(att.Warnings, "; "))
	}
	if strings.TrimSpace(runInfo.Result.String()) != "" {
		sb.WriteString(strings.TrimSpace(runInfo.Result.String()))
		sb.WriteString("\n")
	}
	if runInfo.Git != nil && len(runInfo.Git.Branches) > 0 {
		sb.WriteString("--- git branches ---\n")
		for _, br := range runInfo.Git.Branches {
			line := br.Branch
			if br.RepoURL != "" {
				line = br.RepoURL + " @ " + br.Branch
			}
			if br.PRURL != "" {
				line += " (PR: " + br.PRURL + ")"
			}
			sb.WriteString(line + "\n")
		}
	}
	// If running on a local self-hosted machine worker and workspace exists locally, include git diff --stat.
	if cfg.EnvType == "machine" && strings.TrimSpace(opts.Workspace) != "" {
		if _, statErr := os.Stat(opts.Workspace); statErr == nil {
			sb.WriteString("--- git diff --stat ---\n")
			sb.WriteString(gitDiffStat(ctx, opts.Workspace))
		}
	}
	out := sanitizeCursorSecret(sb.String(), apiKey)

	if statusUpper != "FINISHED" {
		errDetail := strings.TrimSpace(runInfo.Error.String())
		if errDetail == "" {
			errDetail = statusUpper
		}
		if isCursorWorkerMismatch(errDetail) {
			d.markCursorWorkerMismatch(tc.RunID, errDetail)
			msg := fmt.Sprintf("Cursor 任務沒有啟動：沒有符合條件的自架 worker（%s）。agent=%s url=%s。這不是檔案或內容的問題，用同樣設定重新派工也會失敗，請不要重新派工，直接回報使用者需要檢查 Cursor worker 名稱設定。", sanitizeCursorSecret(errDetail, apiKey), agentID, agentURL)
			d.noteCursorOutcome(tc.RunID, CursorOutcome{Err: msg, Prompt: fullPrompt})
			return msg, errors.New(msg)
		}
		cerr := fmt.Errorf("cursor api run ended with status %s: %s", statusUpper, sanitizeCursorSecret(errDetail, apiKey))
		d.noteCursorOutcome(tc.RunID, CursorOutcome{
			Reply:  sanitizeCursorSecret(strings.TrimSpace(runInfo.Result.String()), apiKey),
			Err:    cerr.Error(),
			Prompt: fullPrompt,
		})
		return out, cerr
	}
	d.noteCursorOutcome(tc.RunID, CursorOutcome{
		Reply:  sanitizeCursorSecret(strings.TrimSpace(runInfo.Result.String()), apiKey),
		Prompt: fullPrompt,
	})
	return out, nil
}

func cursorAgentDisplayName(userText, modelPrompt string) string {
	src := strings.TrimSpace(userText)
	if src == "" {
		src = strings.TrimSpace(modelPrompt)
	}
	src = strings.TrimPrefix(src, "【對方原話】")
	src = strings.TrimSpace(src)
	if idx := strings.IndexByte(src, '\n'); idx > 0 {
		src = strings.TrimSpace(src[:idx])
	}
	r := []rune(src)
	if len(r) > 80 {
		return string(r[:80])
	}
	if len(r) == 0 {
		return "tgagent task"
	}
	return src
}

var cursorAgentURLRe = regexp.MustCompile(`https://cursor\.com/agents/([a-zA-Z0-9_-]+)`)

// resolveCursorFollowupTarget finds the Cursor agent for a follow-up request:
// 1. Explicit agent_id parameter
// 2. Reply chain (matching trigger/progress/final msg_id or cursor.com/agents/<id> link)
// 3. Active running Cursor agent(s) in this chat
// 4. Recent idle Cursor agent(s) in this chat (within 24h)
// Returns (target, ambiguousCandidates, err).
func resolveCursorFollowupTarget(d *Deps, tc core.ToolContext, explicitAgentID string) (*store.CursorAgent, []store.CursorAgent, error) {
	if explicit := strings.TrimSpace(explicitAgentID); explicit != "" {
		if d.Store != nil {
			if ca, err := d.Store.GetCursorAgent(explicit); err == nil && ca != nil {
				return ca, nil, nil
			}
		}
		return &store.CursorAgent{
			AgentID:  explicit,
			AgentURL: "https://cursor.com/agents/" + explicit,
			Status:   "running",
		}, nil, nil
	}

	// 2. Walk reply chain up to cursorReplyChainMaxHops.
	if tc.ReplyToID > 0 && d.Store != nil {
		curID := tc.ReplyToID
		seen := map[int]bool{}
		for hop := 0; hop < cursorReplyChainMaxHops && curID > 0 && !seen[curID]; hop++ {
			seen[curID] = true
			if ca, err := d.Store.FindCursorAgentByMsgID(tc.AccountID, tc.ChatID, curID); err == nil && ca != nil {
				return ca, nil, nil
			}
			if d.Memory == nil {
				break
			}
			entry, err := d.Memory.FindByTGMsgID(tc.AccountID, tc.ChatID, curID)
			if err != nil || entry == nil {
				break
			}
			if m := cursorAgentURLRe.FindStringSubmatch(entry.Content); len(m) == 2 {
				if ca, err := d.Store.GetCursorAgent(m[1]); err == nil && ca != nil {
					return ca, nil, nil
				}
				return &store.CursorAgent{
					AgentID:  m[1],
					AgentURL: "https://cursor.com/agents/" + m[1],
					Status:   "running",
				}, nil, nil
			}
			curID = entry.ReplyToID
		}
	}

	// 3 & 4. Check chat's Cursor agents.
	if d.Store == nil {
		return nil, nil, errors.New("沒有找到可追補的 Cursor 任務")
	}
	list, err := d.Store.ListChatCursorAgents(tc.AccountID, tc.ChatID, 20)
	if err != nil {
		return nil, nil, err
	}
	var running, recentIdle []store.CursorAgent
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	for _, ca := range list {
		switch ca.Status {
		case "running":
			running = append(running, ca)
		case "idle", "finished":
			if t, err := time.Parse(time.RFC3339, ca.UpdatedAt); err != nil || t.After(cutoff) {
				recentIdle = append(recentIdle, ca)
			}
		}
	}
	if len(running) == 1 {
		return &running[0], nil, nil
	}
	if len(running) > 1 {
		return nil, running, nil
	}
	if len(recentIdle) == 1 {
		return &recentIdle[0], nil, nil
	}
	if len(recentIdle) > 1 {
		return nil, recentIdle[:minInt(len(recentIdle), 5)], nil
	}
	return nil, nil, errors.New("這個聊天室裡目前沒有進行中或近期可追補的 Cursor 任務")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func runCursorFollowup(ctx context.Context, d *Deps, tc core.ToolContext, agentID, prompt string, attachments []string, msgIDs []int) (string, error) {
	apiKey := ""
	if d != nil {
		apiKey = strings.TrimSpace(d.CursorKey)
	}
	if apiKey == "" {
		return "", errors.New("尚未設定 Cursor API Key，無法對雲端 Cursor 任務送出追補訊息")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", errors.New("prompt is required for cursor_followup")
	}

	target, ambiguous, err := resolveCursorFollowupTarget(d, tc, agentID)
	if err != nil {
		return "", err
	}
	if len(ambiguous) > 0 {
		var sb strings.Builder
		sb.WriteString("ambiguous_cursor_agent: 找到多個可能的 Cursor 任務，請向使用者確認要追補哪一個：\n")
		for i, ca := range ambiguous {
			fmt.Fprintf(&sb, "%d. [%s] %s (%s) — %s\n", i+1, ca.Status, ca.PromptPreview, ca.AgentID, ca.AgentURL)
		}
		return sb.String(), nil
	}

	cfg := ResolveCursorAPIConfig(d.Store, target.Workspace, "", "", "")
	att := collectCursorAttachments(ctx, d, tc, attachments, msgIDs, cfg.EnvType)
	prompt, stagedFromPrompt := stageCursorPromptMediaPaths(d, prompt)
	att.FileCount += stagedFromPrompt
	fullPrompt := prompt
	if att.TextAppendix != "" {
		fullPrompt = fullPrompt + "\n\n" + att.TextAppendix
	}

	client := NewCursorAPIClient(d.CursorAPIBaseURL, apiKey, d.CursorHTTPClient)

	// Check whether the agent is currently running so we choose steer vs normal follow-up.
	steer := target.Status == "running"
	if ag, gerr := client.GetAgent(ctx, target.AgentID); gerr == nil && ag != nil {
		steer = strings.EqualFold(ag.Status, "ACTIVE")
		if ag.URL != "" {
			target.AgentURL = ag.URL
		}
	}

	resp, err := client.SendFollowup(ctx, target.AgentID, CursorPrompt{
		Text:   fullPrompt,
		Images: att.Images,
	}, steer)
	if err != nil && steer {
		// If steering isn't available for the account, try normal follow-up if the run finished in the meantime.
		var apiErr *CursorAPIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 403 || apiErr.StatusCode == 400) {
			resp2, err2 := client.SendFollowup(ctx, target.AgentID, CursorPrompt{
				Text:   fullPrompt,
				Images: att.Images,
			}, false)
			if err2 == nil {
				resp, err = resp2, nil
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("cursor followup failed: %s", sanitizeCursorSecret(err.Error(), apiKey))
	}

	delivery := resp.Delivery
	newRunID := resp.RunID
	if newRunID == "" && resp.Run != nil {
		newRunID = resp.Run.ID
	}
	if newRunID == "" {
		newRunID = resp.ID
	}
	if delivery == "" {
		delivery = "new_run"
	}
	if d.Store != nil {
		_ = d.Store.UpdateCursorAgentStatus(target.AgentID, newRunID, "running")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "cursor followup sent (agent=%s delivery=%s", target.AgentID, delivery)
	if newRunID != "" {
		fmt.Fprintf(&sb, " run=%s", newRunID)
	}
	fmt.Fprintf(&sb, " url=%s)", target.AgentURL)
	if len(att.Images) > 0 || att.FileCount > 0 {
		fmt.Fprintf(&sb, " attachments(images=%d files=%d)", len(att.Images), att.FileCount)
	}
	if len(att.Warnings) > 0 {
		fmt.Fprintf(&sb, " warnings: %s", strings.Join(att.Warnings, "; "))
	}
	return sanitizeCursorSecret(sb.String(), apiKey), nil
}

// isCursorWorkerMismatch reports a run that never started because no
// self-hosted worker matched the requested labels.
func isCursorWorkerMismatch(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "none matched") ||
		strings.Contains(low, "no matching worker") ||
		strings.Contains(low, "no worker matched") ||
		(strings.Contains(low, "startup_failed") && strings.Contains(low, "worker"))
}

func (d *Deps) markCursorWorkerMismatch(runID, detail string) {
	if d == nil || runID == "" {
		return
	}
	d.cursorMismatchMu.Lock()
	defer d.cursorMismatchMu.Unlock()
	if d.cursorMismatch == nil {
		d.cursorMismatch = map[string]string{}
	}
	d.cursorMismatch[runID] = detail
}

func (d *Deps) cursorWorkerMismatchFor(runID string) (string, bool) {
	if d == nil || runID == "" {
		return "", false
	}
	d.cursorMismatchMu.Lock()
	defer d.cursorMismatchMu.Unlock()
	v, ok := d.cursorMismatch[runID]
	return v, ok
}

// RunCursorTaskSync executes one cursor_task synchronously. It is the
// background dispatch executor's entry point (and the feature-flag-off
// fallback path); foreground calls go through Deps.DispatchCursor.
func RunCursorTaskSync(ctx context.Context, d *Deps, tc core.ToolContext, req CursorTaskRequest) (string, error) {
	return runCursorTask(ctx, d, tc, cursorTaskOpts(req))
}

// PollCursorRun resumes polling an already-launched Cursor Cloud Agent
// run after a process restart, instead of creating a duplicate agent.
// agentID/runID come from the task's cursor:launched checkpoint.
func PollCursorRun(ctx context.Context, d *Deps, tc core.ToolContext, agentID, runID, agentURL, workspace string) (string, error) {
	apiKey := ""
	if d != nil {
		apiKey = d.CursorKey
	}
	if apiKey == "" {
		return "", errors.New("cursor api key not configured; cannot resume polling launched agent " + agentID)
	}
	if agentURL == "" {
		agentURL = "https://cursor.com/agents/" + agentID
	}
	client := NewCursorAPIClient(d.CursorAPIBaseURL, apiKey, d.CursorHTTPClient)
	pollEvery := d.cursorPollInterval()
	consecutiveErrs := 0
	for {
		var runInfo *CursorRunInfo
		if runID != "" {
			next, err := client.GetRun(ctx, agentID, runID)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				consecutiveErrs++
				if consecutiveErrs >= 6 {
					return "", fmt.Errorf("cursor api resume poll failed: %s", sanitizeCursorSecret(err.Error(), apiKey))
				}
			} else {
				consecutiveErrs = 0
				runInfo = next
			}
		} else {
			ag, err := client.GetAgent(ctx, agentID)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				consecutiveErrs++
				if consecutiveErrs >= 6 {
					return "", fmt.Errorf("cursor api resume poll agent failed: %s", sanitizeCursorSecret(err.Error(), apiKey))
				}
			} else {
				consecutiveErrs = 0
				runID = ag.LatestRunID
				if strings.EqualFold(ag.Status, "IDLE") || strings.EqualFold(ag.Status, "ARCHIVED") {
					runInfo = &CursorRunInfo{Status: "FINISHED"}
				}
			}
		}
		if runInfo != nil && isCursorRunTerminal(runInfo.Status) {
			statusUpper := strings.ToUpper(strings.TrimSpace(runInfo.Status))
			if d.Store != nil {
				st := "idle"
				switch statusUpper {
				case "ERROR", "EXPIRED":
					st = "failed"
				case "CANCELLED":
					st = "canceled"
				}
				_ = d.Store.UpdateCursorAgentStatus(agentID, runID, st)
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "cursor api done (status=%s agent=%s run=%s url=%s resumed=true)\n", statusUpper, agentID, runID, agentURL)
			if strings.TrimSpace(runInfo.Result.String()) != "" {
				sb.WriteString(strings.TrimSpace(runInfo.Result.String()) + "\n")
			}
			if runInfo.Git != nil && len(runInfo.Git.Branches) > 0 {
				sb.WriteString("--- git branches ---\n")
				for _, br := range runInfo.Git.Branches {
					line := br.Branch
					if br.RepoURL != "" {
						line = br.RepoURL + " @ " + br.Branch
					}
					if br.PRURL != "" {
						line += " (PR: " + br.PRURL + ")"
					}
					sb.WriteString(line + "\n")
				}
			}
			out := sanitizeCursorSecret(sb.String(), apiKey)
			d.noteCursorOutcome(tc.RunID, CursorOutcome{
				Reply: sanitizeCursorSecret(strings.TrimSpace(runInfo.Result.String()), apiKey),
			})
			if statusUpper != "FINISHED" {
				errDetail := strings.TrimSpace(runInfo.Error.String())
				if errDetail == "" {
					errDetail = statusUpper
				}
				return out, fmt.Errorf("cursor api run ended with status %s: %s", statusUpper, sanitizeCursorSecret(errDetail, apiKey))
			}
			return out, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// RunCursorFollowupSync sends a steering follow-up to a launched Cursor
// agent (background task steer forwarding).
func RunCursorFollowupSync(ctx context.Context, d *Deps, tc core.ToolContext, agentID, prompt string) (string, error) {
	return runCursorFollowup(ctx, d, tc, agentID, prompt, nil, nil)
}
