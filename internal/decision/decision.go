// Package decision provides a unified client for calibrated decision models
// (Google Gemini Decision 2 and Cloudflare Workers AI Clef-2) with per-provider
// circuit breaking and dynamic configuration from the tgagent settings store.
package decision

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

const (
	ProviderOff        = "off"
	ProviderGemini     = "gemini"
	ProviderCloudflare = "cloudflare"

	DefaultTimeout         = 3 * time.Second
	DefaultCircuitCooldown = 60 * time.Second
	DefaultGeminiModel     = "gemini-decision-2"
	DefaultClefModel       = "@cf/cloudflare/clef-2"

	DefaultToolThreshold    = 0.5
	DefaultReplyThreshold   = 0.7
	DefaultMemoryThreshold  = 0.5
	DefaultMemoryCandidates = 20

	// GeminiEOFDelimiter is appended to plain-text inputs sent to Gemini
	// Decision 2 to avoid the Dec 2026 long-input EOF truncation bug.
	GeminiEOFDelimiter = "\n---\nEND OF CONTEXT\n"
)

// ErrCircuitOpen is returned immediately when the active provider's circuit
// breaker is cooling down after a 429, quota, or auth failure.
var ErrCircuitOpen = errors.New("decision provider circuit breaker open")

// ErrDisabled is returned when decision_provider is "off" or unconfigured.
var ErrDisabled = errors.New("decision provider disabled")

// NoulCriteria describes what yes (near 1) and no (near 0) mean for a noul question.
type NoulCriteria struct {
	True  string
	False string
}

// Question is one typed decision question (noul, choice, or score).
type Question struct {
	Type           string            // "noul" | "choice" | "score"
	Instructions   string            // required question text
	NoulCriteria   *NoulCriteria     // optional for type=="noul"
	ChoiceCriteria map[string]string // required for type=="choice" (2..255 options)
	ScoreCriteria  []string          // required for type=="score" (2..10 levels)
}

// Request is a single batch of typed questions evaluated over shared state.
type Request struct {
	State     string
	Questions map[string]Question
}

// Answer is the calibrated result for one question.
type Answer struct {
	Type          string
	Noul          float64
	Choice        string
	Score         float64
	Probabilities map[string]float64
	Confidence    float64
}

// Usage reports token usage for a decision call (output tokens are always 0).
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Response is the unified result returned by any Decider implementation.
type Response struct {
	Provider string
	Model    string
	Answers  map[string]Answer
	Usage    Usage
}

// Decider evaluates a batch of decision questions over shared state.
type Decider interface {
	Decide(ctx context.Context, req Request) (*Response, error)
	Provider() string
	Model() string
}

// APIError represents an HTTP or protocol error from a decision provider.
type APIError struct {
	Provider    string
	StatusCode  int
	Message     string
	CircuitTrip bool
}

func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s decision API HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s decision API error: %s", e.Provider, e.Message)
}

func shouldTripCircuit(status int, msg string) bool {
	if status == http.StatusTooManyRequests || status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	low := strings.ToLower(msg)
	return strings.Contains(low, "quota") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "authentication error") ||
		strings.Contains(low, "api key not valid")
}

// Config holds the parsed decision settings from the store.
type Config struct {
	Provider             string
	GeminiAPIKey         string
	GeminiModel          string
	CloudflareAccountID  string
	CloudflareAPIToken   string
	ClefModel            string
	ToolSelection        bool
	SelectiveReply       bool
	MemoryRerank         bool
	ToolThreshold        float64
	ReplyThreshold       float64
	MemoryThreshold      float64
	MemoryCandidates     int
}

func parseBoolSetting(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseFloatSetting(v string, def float64) float64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 || f > 1 {
		return def
	}
	return f
}

func parseIntSetting(v string, def int) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// NormalizeProvider maps any provider string to off, gemini, or cloudflare.
func NormalizeProvider(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case ProviderGemini:
		return ProviderGemini
	case ProviderCloudflare:
		return ProviderCloudflare
	default:
		return ProviderOff
	}
}

// LoadConfig reads current decision settings from st, decrypting secrets via sec.
func LoadConfig(st *store.Store, sec *secrets.Box) Config {
	cfg := Config{
		Provider:         ProviderOff,
		GeminiModel:      DefaultGeminiModel,
		ClefModel:        DefaultClefModel,
		ToolThreshold:    DefaultToolThreshold,
		ReplyThreshold:   DefaultReplyThreshold,
		MemoryThreshold:  DefaultMemoryThreshold,
		MemoryCandidates: DefaultMemoryCandidates,
	}
	if st == nil {
		return cfg
	}
	cfg.Provider = NormalizeProvider(st.GetSetting("decision_provider"))
	if m := strings.TrimSpace(st.GetSetting("gemini_decision_model")); m != "" {
		cfg.GeminiModel = m
	}
	cfg.CloudflareAccountID = strings.TrimSpace(st.GetSetting("cloudflare_account_id"))
	if m := strings.TrimSpace(st.GetSetting("clef_model")); m != "" {
		cfg.ClefModel = m
	}
	if sec != nil {
		if enc := st.GetSetting("gemini_api_key_enc"); enc != "" {
			if plain, err := sec.DecryptString(enc); err == nil {
				cfg.GeminiAPIKey = strings.TrimSpace(plain)
			}
		}
		if enc := st.GetSetting("cloudflare_api_token_enc"); enc != "" {
			if plain, err := sec.DecryptString(enc); err == nil {
				cfg.CloudflareAPIToken = strings.TrimSpace(plain)
			}
		}
	}
	cfg.ToolSelection = parseBoolSetting(st.GetSetting("decision_tool_selection"))
	cfg.SelectiveReply = parseBoolSetting(st.GetSetting("decision_selective_reply"))
	cfg.MemoryRerank = parseBoolSetting(st.GetSetting("decision_memory_rerank"))
	cfg.ToolThreshold = parseFloatSetting(st.GetSetting("decision_tool_threshold"), DefaultToolThreshold)
	cfg.ReplyThreshold = parseFloatSetting(st.GetSetting("decision_reply_threshold"), DefaultReplyThreshold)
	cfg.MemoryThreshold = parseFloatSetting(st.GetSetting("decision_memory_threshold"), DefaultMemoryThreshold)
	cfg.MemoryCandidates = parseIntSetting(st.GetSetting("decision_memory_candidates"), DefaultMemoryCandidates)
	return cfg
}

// Service manages dynamic provider selection, timeouts, and per-provider
// circuit breaking across calls.
type Service struct {
	Store          *store.Store
	Secrets        *secrets.Box
	HTTPClient     *http.Client
	Timeout        time.Duration
	Cooldown       time.Duration
	Now            func() time.Time
	GeminiEndpoint string // optional override for tests
	ClefBaseURL    string // optional override for tests
	Override       Decider

	mu          sync.Mutex
	circuitOpen map[string]time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return DefaultTimeout
}

func (s *Service) cooldown() time.Duration {
	if s.Cooldown > 0 {
		return s.Cooldown
	}
	return DefaultCircuitCooldown
}

// Config returns the current decision configuration from the store.
func (s *Service) Config() Config {
	return LoadConfig(s.Store, s.Secrets)
}

// IsCircuitOpen reports whether the given provider is currently in cooldown.
func (s *Service) IsCircuitOpen(provider string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.circuitOpen == nil {
		return false
	}
	until, ok := s.circuitOpen[provider]
	return ok && s.now().Before(until)
}

// TripCircuit opens the circuit breaker for provider for the cooldown duration.
func (s *Service) TripCircuit(provider string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.circuitOpen == nil {
		s.circuitOpen = map[string]time.Time{}
	}
	s.circuitOpen[provider] = s.now().Add(s.cooldown())
}

// ResetCircuit clears the circuit breaker state for all providers.
func (s *Service) ResetCircuit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.circuitOpen = nil
}

// Decide evaluates req using the currently configured provider (or Override).
func (s *Service) Decide(ctx context.Context, req Request) (*Response, error) {
	if len(req.Questions) == 0 {
		return nil, errors.New("decision request has no questions")
	}
	var dec Decider
	if s.Override != nil {
		dec = s.Override
	} else {
		cfg := s.Config()
		switch cfg.Provider {
		case ProviderGemini:
			if cfg.GeminiAPIKey == "" {
				return nil, fmt.Errorf("%w: gemini api key not configured", ErrDisabled)
			}
			dec = &GeminiClient{
				APIKey:     cfg.GeminiAPIKey,
				ModelName:  cfg.GeminiModel,
				Endpoint:   s.GeminiEndpoint,
				HTTPClient: s.HTTPClient,
			}
		case ProviderCloudflare:
			if cfg.CloudflareAccountID == "" || cfg.CloudflareAPIToken == "" {
				return nil, fmt.Errorf("%w: cloudflare credentials not configured", ErrDisabled)
			}
			dec = &ClefClient{
				AccountID:  cfg.CloudflareAccountID,
				APIToken:   cfg.CloudflareAPIToken,
				ModelName:  cfg.ClefModel,
				BaseURL:    s.ClefBaseURL,
				HTTPClient: s.HTTPClient,
			}
		default:
			return nil, ErrDisabled
		}
	}

	prov := dec.Provider()
	if s.IsCircuitOpen(prov) {
		return nil, fmt.Errorf("%w (%s)", ErrCircuitOpen, prov)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	dctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()

	resp, err := dec.Decide(dctx, req)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.CircuitTrip {
			s.TripCircuit(prov)
		}
		return nil, err
	}
	return resp, nil
}
