package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ErrorClass classifies a model provider error for retry and failover decisions.
type ErrorClass int

const (
	ErrorNonRetryable ErrorClass = iota
	ErrorRateLimit
	ErrorOverload
	ErrorTransient
)

func (c ErrorClass) String() string {
	switch c {
	case ErrorRateLimit:
		return "rate_limit"
	case ErrorOverload:
		return "overload"
	case ErrorTransient:
		return "transient"
	default:
		return "non_retryable"
	}
}

type retryAfterKey struct{}

// retryAfterSlot is stored in context so cacheUsageTransport can record
// the Retry-After header from HTTP 429/503 responses even when the SDK
// drops response headers when formatting its error.
type retryAfterSlot struct {
	mu sync.Mutex
	d  time.Duration
}

func withRetryAfterSlot(ctx context.Context) (context.Context, *retryAfterSlot) {
	slot := &retryAfterSlot{}
	return context.WithValue(ctx, retryAfterKey{}, slot), slot
}

func recordRetryAfter(ctx context.Context, headerVal string) {
	if headerVal == "" {
		return
	}
	slot, ok := ctx.Value(retryAfterKey{}).(*retryAfterSlot)
	if !ok || slot == nil {
		return
	}
	if d := parseRetryAfterValue(headerVal); d > 0 {
		slot.mu.Lock()
		slot.d = d
		slot.mu.Unlock()
	}
}

func (s *retryAfterSlot) take() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	d := s.d
	s.d = 0
	s.mu.Unlock()
	return d
}

// parseRetryAfterValue parses RFC 7231 Retry-After header values
// (either integer/float seconds or an HTTP-date).
func parseRetryAfterValue(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(val, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	if ts, err := http.ParseTime(val); err == nil {
		if d := time.Until(ts); d > 0 {
			return d
		}
	}
	return 0
}

var retryAfterTextRe = regexp.MustCompile(`(?i)retry[- ]after[:=s]+(d+(?:.d+)?)s*(s|sec|secs|seconds|ms)?`)

// ClassifyModelError inspects a provider error (checking error text first,
// then HTTP status codes) and returns its ErrorClass plus any Retry-After
// duration embedded in the error text.
func ClassifyModelError(err error) (ErrorClass, time.Duration) {
	if err == nil {
		return ErrorNonRetryable, 0
	}
	if errors.Is(err, context.Canceled) {
		return ErrorNonRetryable, 0
	}
	msg := strings.ToLower(err.Error())

	var retryAfter time.Duration
	if m := retryAfterTextRe.FindStringSubmatch(msg); len(m) >= 2 {
		if v, perr := strconv.ParseFloat(m[1], 64); perr == nil && v > 0 {
			if len(m) >= 3 && m[2] == "ms" {
				retryAfter = time.Duration(v * float64(time.Millisecond))
			} else {
				retryAfter = time.Duration(v * float64(time.Second))
			}
		}
	}

	// 1. Non-retryable patterns checked FIRST so e.g. "429 insufficient_quota"
	//    or billing/auth errors fail fast instead of burning retries.
	nonRetryablePatterns := []string{
		"insufficient_quota",
		"insufficient balance",
		"insufficient_balance",
		"credit balance",
		"daily quota",
		"quota exceeded",
		"billing",
		"payment required",
		"invalid_api_key",
		"invalid api key",
		"incorrect api key",
		"authentication_error",
		"authentication failed",
		"unauthorized",
		"permission_denied",
		"forbidden",
		"model_not_found",
		"model not found",
		"does not exist",
		"context_length_exceeded",
		"maximum context length",
		"context window",
		"too many tokens",
		"prompt is too long",
		"invalid_request_error",
		"invalid_argument",
		"bad request",
		"status code: 400",
		"status code: 401",
		"status code: 402",
		"status code: 403",
		"status code: 404",
		"http 400",
		"http 401",
		"http 402",
		"http 403",
		"http 404",
		"401 unauthorized",
		"402 payment",
		"403 forbidden",
	}
	for _, pat := range nonRetryablePatterns {
		if strings.Contains(msg, pat) {
			return ErrorNonRetryable, 0
		}
	}

	// 2. Rate limit (429) — retryable, does NOT trigger overload failover.
	rateLimitPatterns := []string{
		"rate_limit",
		"rate limit",
		"too many requests",
		"resource_exhausted",
		"status code: 429",
		"http 429",
		" 429 ",
		"429:",
	}
	for _, pat := range rateLimitPatterns {
		if strings.Contains(msg, pat) {
			return ErrorRateLimit, retryAfter
		}
	}

	// 3. Overload / 5xx — retryable, counts toward consecutive overload failover.
	overloadPatterns := []string{
		"overloaded",
		"overload",
		"service unavailable",
		"temporarily unavailable",
		"bad gateway",
		"gateway timeout",
		"internal server error",
		"server_error",
		"capacity",
		"status code: 500",
		"status code: 502",
		"status code: 503",
		"status code: 504",
		"status code: 529",
		"http 500",
		"http 502",
		"http 503",
		"http 504",
		"http 529",
		" 500 ",
		" 502 ",
		" 503 ",
		" 504 ",
		" 529 ",
	}
	for _, pat := range overloadPatterns {
		if strings.Contains(msg, pat) {
			return ErrorOverload, retryAfter
		}
	}

	// 3b. Provider returned HTTP success with no usable completion
	//     (Relay occasionally answers 200 with empty choices) — retryable.
	emptyResponsePatterns := []string{
		"empty choices",
		"empty response",
		"empty completion",
		"no choices",
	}
	for _, pat := range emptyResponsePatterns {
		if strings.Contains(msg, pat) {
			return ErrorTransient, retryAfter
		}
	}

	// 4. Transient network / stream errors — retryable.
	transientPatterns := []string{
		"context deadline exceeded",
		"eof",
		"connection reset",
		"reset by peer",
		"broken pipe",
		"timeout",
		"timed out",
		"tls handshake",
		"dial tcp",
		"no such host",
		"temporary failure",
		"stream closed",
		"connection refused",
	}
	for _, pat := range transientPatterns {
		if strings.Contains(msg, pat) {
			return ErrorTransient, retryAfter
		}
	}

	return ErrorNonRetryable, 0
}

// RetryConfig controls exponential backoff, Retry-After caps, and overload failover.
type RetryConfig struct {
	MaxRetries                int           // default 6
	InitialBackoff            time.Duration // default 500ms
	MaxBackoff                time.Duration // default 32s
	MaxRetryAfterInteractive  time.Duration // default 60s
	MaxRetryAfterBackground   time.Duration // default 300s
	Jitter                    float64       // default 0.25 (±25%)
	OverloadFailoverThreshold int           // default 3 consecutive overloads
	Sleep                     func(ctx context.Context, d time.Duration) error
	OnRetry                   func(attempt int, class ErrorClass, wait time.Duration, err error)
	OnFailover                func(err error)
}

func (c RetryConfig) withDefaults() RetryConfig {
	if c.MaxRetries <= 0 {
		c.MaxRetries = 6
	}
	if c.InitialBackoff <= 0 {
		c.InitialBackoff = 500 * time.Millisecond
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 32 * time.Second
	}
	if c.MaxRetryAfterInteractive <= 0 {
		c.MaxRetryAfterInteractive = 60 * time.Second
	}
	if c.MaxRetryAfterBackground <= 0 {
		c.MaxRetryAfterBackground = 300 * time.Second
	}
	if c.Jitter <= 0 {
		c.Jitter = 0.25
	}
	if c.OverloadFailoverThreshold <= 0 {
		c.OverloadFailoverThreshold = 3
	}
	if c.Sleep == nil {
		c.Sleep = defaultRetrySleep
	}
	return c
}

func defaultRetrySleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c RetryConfig) computeWait(attempt int, retryAfter time.Duration, background bool) time.Duration {
	base := float64(c.InitialBackoff) * math.Pow(2, float64(attempt))
	if base > float64(c.MaxBackoff) {
		base = float64(c.MaxBackoff)
	}
	// Apply ±Jitter (e.g. ±25%).
	if c.Jitter > 0 {
		factor := 1.0 + (rand.Float64()*2-1)*c.Jitter
		base *= factor
	}
	wait := time.Duration(base)
	if retryAfter > 0 {
		capDur := c.MaxRetryAfterInteractive
		if background {
			capDur = c.MaxRetryAfterBackground
		}
		if retryAfter > capDur {
			retryAfter = capDur
		}
		if retryAfter > wait {
			wait = retryAfter
		}
	}
	return wait
}

// retryingChatModel wraps a ToolCallingChatModel with error classification,
// exponential backoff, Retry-After support, and optional overload failover.
type retryingChatModel struct {
	primary  model.ToolCallingChatModel
	fallback model.ToolCallingChatModel
	cfg      RetryConfig

	mu                   sync.Mutex
	consecutiveOverloads int
	usingFallback        bool
}

func newRetryingChatModel(primary, fallback model.ToolCallingChatModel, cfg RetryConfig) *retryingChatModel {
	return &retryingChatModel{
		primary:  primary,
		fallback: fallback,
		cfg:      cfg.withDefaults(),
	}
}

func (m *retryingChatModel) activeModel() model.ToolCallingChatModel {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usingFallback && m.fallback != nil {
		return m.fallback
	}
	return m.primary
}

func (m *retryingChatModel) recordSuccess() {
	m.mu.Lock()
	m.consecutiveOverloads = 0
	m.mu.Unlock()
}

func (m *retryingChatModel) recordClass(class ErrorClass, err error) (switchedToFallback bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if class == ErrorOverload {
		m.consecutiveOverloads++
		if !m.usingFallback && m.fallback != nil && m.consecutiveOverloads >= m.cfg.OverloadFailoverThreshold {
			m.usingFallback = true
			m.consecutiveOverloads = 0
			return true
		}
		return false
	}
	m.consecutiveOverloads = 0
	return false
}

// defaultModelCallTimeout bounds one individual model call so a hung
// provider request aborts early and can be retried or wrapped up instead
// of silently burning minutes of the job budget.
const defaultModelCallTimeout = 90 * time.Second

// modelCallTimeout can be overridden in tests.
var modelCallTimeout = defaultModelCallTimeout

// emptyResponseMaxRetries bounds retries of empty-choices / empty-response
// replies (short backoff, then fail so the caller can notify the user).
const emptyResponseMaxRetries = 2

func isEmptyResponseError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, pat := range []string{"empty choices", "empty response", "empty completion", "no choices"} {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	return false
}

// withModelCallTimeout derives a per-call context bounded by
// modelCallTimeout and by the parent deadline.
func withModelCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if modelCallTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, modelCallTimeout)
}

// perCallTimedOut reports whether err came from the per-call timeout while
// the parent context is still alive.
func perCallTimedOut(ctx, cctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && cctx.Err() == context.DeadlineExceeded
}

func (m *retryingChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	bg := false
	if h := runHooksFromContext(ctx); h != nil {
		bg = h.Background
	}
	rctx, slot := withRetryAfterSlot(ctx)
	var lastErr error
	emptyFailures := 0
	for attempt := 0; attempt <= m.cfg.MaxRetries; attempt++ {
		cctx, cancel := withModelCallTimeout(rctx)
		out, err := m.activeModel().Generate(cctx, input, opts...)
		timedOut := perCallTimedOut(ctx, cctx, err)
		cancel()
		if err == nil {
			m.recordSuccess()
			return out, nil
		}
		if timedOut {
			err = fmt.Errorf("model call timed out after %s: %w", modelCallTimeout, err)
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
		if isEmptyResponseError(err) {
			emptyFailures++
			if emptyFailures > emptyResponseMaxRetries {
				return nil, err
			}
		}
		class, textRetryAfter := ClassifyModelError(err)
		headerRetryAfter := slot.take()
		retryAfter := headerRetryAfter
		if textRetryAfter > retryAfter {
			retryAfter = textRetryAfter
		}
		if class == ErrorNonRetryable {
			return nil, err
		}
		if switched := m.recordClass(class, err); switched {
			if m.cfg.OnFailover != nil {
				m.cfg.OnFailover(err)
			}
			// Immediately try fallback without sleeping.
			continue
		}
		if attempt == m.cfg.MaxRetries {
			return nil, err
		}
		wait := m.cfg.computeWait(attempt, retryAfter, bg)
		if m.cfg.OnRetry != nil {
			m.cfg.OnRetry(attempt+1, class, wait, err)
		}
		if serr := m.cfg.Sleep(ctx, wait); serr != nil {
			return nil, fmt.Errorf("retry cancelled after %v: %w", lastErr, serr)
		}
	}
	return nil, lastErr
}

func (m *retryingChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	bg := false
	if h := runHooksFromContext(ctx); h != nil {
		bg = h.Background
	}
	rctx, slot := withRetryAfterSlot(ctx)
	var lastErr error
	emptyFailures := 0
	for attempt := 0; attempt <= m.cfg.MaxRetries; attempt++ {
		// Streaming is disabled for agent runs (EnableStreaming: false);
		// the per-call cap is enforced on Generate.
		out, err := m.activeModel().Stream(rctx, input, opts...)
		timedOut := false
		if err == nil {
			m.recordSuccess()
			return out, nil
		}
		if timedOut {
			err = fmt.Errorf("model call timed out after %s: %w", modelCallTimeout, err)
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
		if isEmptyResponseError(err) {
			emptyFailures++
			if emptyFailures > emptyResponseMaxRetries {
				return nil, err
			}
		}
		class, textRetryAfter := ClassifyModelError(err)
		headerRetryAfter := slot.take()
		retryAfter := headerRetryAfter
		if textRetryAfter > retryAfter {
			retryAfter = textRetryAfter
		}
		if class == ErrorNonRetryable {
			return nil, err
		}
		if switched := m.recordClass(class, err); switched {
			if m.cfg.OnFailover != nil {
				m.cfg.OnFailover(err)
			}
			continue
		}
		if attempt == m.cfg.MaxRetries {
			return nil, err
		}
		wait := m.cfg.computeWait(attempt, retryAfter, bg)
		if m.cfg.OnRetry != nil {
			m.cfg.OnRetry(attempt+1, class, wait, err)
		}
		if serr := m.cfg.Sleep(ctx, wait); serr != nil {
			return nil, fmt.Errorf("retry cancelled after %v: %w", lastErr, serr)
		}
	}
	return nil, lastErr
}

func (m *retryingChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	p, err := m.primary.WithTools(tools)
	if err != nil {
		return nil, err
	}
	var fb model.ToolCallingChatModel
	if m.fallback != nil {
		fb, err = m.fallback.WithTools(tools)
		if err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	overloads := m.consecutiveOverloads
	usingFB := m.usingFallback
	m.mu.Unlock()
	return &retryingChatModel{
		primary:              p,
		fallback:             fb,
		cfg:                  m.cfg,
		consecutiveOverloads: overloads,
		usingFallback:        usingFB,
	}, nil
}
