package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const (
	defaultGeminiEndpoint = "https://generativelanguage.googleapis.com/v1beta/decisions"
	geminiMaxQuestions    = 1000
)

// GeminiClient calls Google's Gemini Decisions API (v1beta/decisions).
type GeminiClient struct {
	APIKey     string
	ModelName  string
	Endpoint   string
	HTTPClient *http.Client
}

func (c *GeminiClient) Provider() string { return ProviderGemini }

func (c *GeminiClient) Model() string {
	if strings.TrimSpace(c.ModelName) != "" {
		return strings.TrimSpace(c.ModelName)
	}
	return DefaultGeminiModel
}

func (c *GeminiClient) endpoint() string {
	if strings.TrimSpace(c.Endpoint) != "" {
		return strings.TrimSpace(c.Endpoint)
	}
	return defaultGeminiEndpoint
}

func (c *GeminiClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

type geminiRequest struct {
	Model     string                    `json:"model"`
	Input     string                    `json:"input"`
	Questions map[string]geminiQuestion `json:"questions"`
}

type geminiQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

type geminiNoulCriteria struct {
	TrueDescription  string `json:"true_description,omitempty"`
	FalseDescription string `json:"false_description,omitempty"`
}

type geminiResponse struct {
	Answers map[string]struct {
		Type          string             `json:"type"`
		Noul          float64            `json:"noul"`
		Choice        string             `json:"choice"`
		Score         float64            `json:"score"`
		Probabilities map[string]float64 `json:"probabilities"`
		Confidence    float64            `json:"confidence"`
	} `json:"answers"`
	Usage struct {
		TotalInputTokens  int `json:"total_input_tokens"`
		TotalOutputTokens int `json:"total_output_tokens"`
	} `json:"usage"`
	PromptFeedback *struct {
		BlockReason        string `json:"block_reason"`
		BlockReasonMessage string `json:"block_reason_message"`
	} `json:"prompt_feedback"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// withGeminiEOFDelimiter appends the closing delimiter to avoid the Dec 2026
// long-input EOF bug on gemini-decision-2.
func withGeminiEOFDelimiter(state string) string {
	if strings.HasSuffix(state, GeminiEOFDelimiter) {
		return state
	}
	return state + GeminiEOFDelimiter
}

// Decide evaluates req via Gemini Decisions API, auto-batching if > 1,000 questions.
func (c *GeminiClient) Decide(ctx context.Context, req Request) (*Response, error) {
	if len(req.Questions) == 0 {
		return nil, &APIError{Provider: ProviderGemini, Message: "no questions"}
	}
	ids := make([]string, 0, len(req.Questions))
	for id := range req.Questions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	merged := &Response{
		Provider: ProviderGemini,
		Model:    c.Model(),
		Answers:  make(map[string]Answer, len(req.Questions)),
	}
	inputText := withGeminiEOFDelimiter(req.State)

	for start := 0; start < len(ids); start += geminiMaxQuestions {
		end := start + geminiMaxQuestions
		if end > len(ids) {
			end = len(ids)
		}
		batch := make(map[string]geminiQuestion, end-start)
		for _, id := range ids[start:end] {
			q := req.Questions[id]
			gq := geminiQuestion{
				Type:         q.Type,
				Instructions: q.Instructions,
			}
			switch q.Type {
			case "noul":
				if q.NoulCriteria != nil && (q.NoulCriteria.True != "" || q.NoulCriteria.False != "") {
					gq.Criteria = geminiNoulCriteria{
						TrueDescription:  q.NoulCriteria.True,
						FalseDescription: q.NoulCriteria.False,
					}
				}
			case "choice":
				gq.Criteria = q.ChoiceCriteria
			case "score":
				gq.Criteria = q.ScoreCriteria
			}
			batch[id] = gq
		}
		resp, err := c.doBatch(ctx, inputText, batch)
		if err != nil {
			return nil, err
		}
		for id, ans := range resp.Answers {
			merged.Answers[id] = ans
		}
		merged.Usage.InputTokens += resp.Usage.InputTokens
		merged.Usage.OutputTokens += resp.Usage.OutputTokens
	}
	return merged, nil
}

func (c *GeminiClient) doBatch(ctx context.Context, inputText string, questions map[string]geminiQuestion) (*Response, error) {
	payload := geminiRequest{
		Model:     c.Model(),
		Input:     inputText,
		Questions: questions,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build gemini request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.APIKey)

	httpResp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read gemini response: %w", err)
	}

	var parsed geminiResponse
	_ = json.Unmarshal(raw, &parsed)

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Status + ": " + parsed.Error.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, &APIError{
			Provider:    ProviderGemini,
			StatusCode:  httpResp.StatusCode,
			Message:     msg,
			CircuitTrip: shouldTripCircuit(httpResp.StatusCode, msg),
		}
	}

	if parsed.PromptFeedback != nil && parsed.PromptFeedback.BlockReason != "" {
		return nil, &APIError{
			Provider:   ProviderGemini,
			StatusCode: httpResp.StatusCode,
			Message:    "prompt blocked: " + parsed.PromptFeedback.BlockReason + " " + parsed.PromptFeedback.BlockReasonMessage,
		}
	}
	if len(parsed.Answers) == 0 {
		return nil, &APIError{
			Provider:   ProviderGemini,
			StatusCode: httpResp.StatusCode,
			Message:    "empty answers in response",
		}
	}

	out := &Response{
		Provider: ProviderGemini,
		Model:    c.Model(),
		Answers:  make(map[string]Answer, len(parsed.Answers)),
		Usage: Usage{
			InputTokens:  parsed.Usage.TotalInputTokens,
			OutputTokens: parsed.Usage.TotalOutputTokens,
		},
	}
	for id, a := range parsed.Answers {
		out.Answers[id] = Answer{
			Type:          a.Type,
			Noul:          a.Noul,
			Choice:        a.Choice,
			Score:         a.Score,
			Probabilities: a.Probabilities,
			Confidence:    a.Confidence,
		}
	}
	return out, nil
}
