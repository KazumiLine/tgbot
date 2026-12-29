package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

const (
	defaultClefBaseURL = "https://api.cloudflare.com/client/v4"
	clefMaxQuestions   = 64
)

// ClefClient calls Cloudflare Workers AI System One decision models
// (default @cf/cloudflare/clef-2).
type ClefClient struct {
	AccountID  string
	APIToken   string
	ModelName  string
	BaseURL    string
	HTTPClient *http.Client
}

func (c *ClefClient) Provider() string { return ProviderCloudflare }

func (c *ClefClient) Model() string {
	if strings.TrimSpace(c.ModelName) != "" {
		return strings.TrimSpace(c.ModelName)
	}
	return DefaultClefModel
}

// modelSelector returns the short model selector required in the Clef request
// body (e.g. "@cf/cloudflare/clef-2" -> "clef-2").
func (c *ClefClient) modelSelector() string {
	m := c.Model()
	if i := strings.LastIndex(m, "/"); i >= 0 && i+1 < len(m) {
		return m[i+1:]
	}
	return m
}

func (c *ClefClient) endpoint() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		base = defaultClefBaseURL
	}
	return fmt.Sprintf("%s/accounts/%s/ai/run/%s", base, url.PathEscape(c.AccountID), c.Model())
}

func (c *ClefClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

type clefRequest struct {
	Model     string                  `json:"model"`
	State     string                  `json:"state"`
	Questions map[string]clefQuestion `json:"questions"`
}

type clefQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

type clefNoulCriteria struct {
	True  string `json:"true,omitempty"`
	False string `json:"false,omitempty"`
}

type clefPayload struct {
	Model   string `json:"model"`
	Answers map[string]struct {
		Type          string             `json:"type"`
		Noul          float64            `json:"noul"`
		Choice        string             `json:"choice"`
		Score         float64            `json:"score"`
		Probabilities map[string]float64 `json:"probabilities"`
		Confidence    float64            `json:"confidence"`
	} `json:"answers"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type clefEnvelope struct {
	Result  *clefPayload `json:"result"`
	Success *bool        `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	// Unwrapped fields (Workers AI binding / direct System One responses).
	clefPayload
}

// Decide evaluates req via Cloudflare Clef, auto-batching when len(Questions) > 64.
func (c *ClefClient) Decide(ctx context.Context, req Request) (*Response, error) {
	if len(req.Questions) == 0 {
		return nil, &APIError{Provider: ProviderCloudflare, Message: "no questions"}
	}
	ids := make([]string, 0, len(req.Questions))
	for id := range req.Questions {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	merged := &Response{
		Provider: ProviderCloudflare,
		Model:    c.Model(),
		Answers:  make(map[string]Answer, len(req.Questions)),
	}

	for start := 0; start < len(ids); start += clefMaxQuestions {
		end := start + clefMaxQuestions
		if end > len(ids) {
			end = len(ids)
		}
		batch := make(map[string]clefQuestion, end-start)
		for _, id := range ids[start:end] {
			q := req.Questions[id]
			cq := clefQuestion{
				Type:         q.Type,
				Instructions: q.Instructions,
			}
			switch q.Type {
			case "noul":
				if q.NoulCriteria != nil && (q.NoulCriteria.True != "" || q.NoulCriteria.False != "") {
					cq.Criteria = clefNoulCriteria{
						True:  q.NoulCriteria.True,
						False: q.NoulCriteria.False,
					}
				}
			case "choice":
				cq.Criteria = q.ChoiceCriteria
			case "score":
				cq.Criteria = q.ScoreCriteria
			}
			batch[id] = cq
		}
		resp, err := c.doBatch(ctx, req.State, batch)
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

func (c *ClefClient) doBatch(ctx context.Context, state string, questions map[string]clefQuestion) (*Response, error) {
	payload := clefRequest{
		Model:     c.modelSelector(),
		State:     state,
		Questions: questions,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal clef request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build clef request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIToken)

	httpResp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read clef response: %w", err)
	}

	var env clefEnvelope
	_ = json.Unmarshal(raw, &env)

	errMsg := func() string {
		if len(env.Errors) > 0 {
			var parts []string
			for _, e := range env.Errors {
				parts = append(parts, fmt.Sprintf("%d:%s", e.Code, e.Message))
			}
			return strings.Join(parts, "; ")
		}
		s := strings.TrimSpace(string(raw))
		if len(s) > 300 {
			s = s[:300]
		}
		return s
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		msg := errMsg()
		return nil, &APIError{
			Provider:    ProviderCloudflare,
			StatusCode:  httpResp.StatusCode,
			Message:     msg,
			CircuitTrip: shouldTripCircuit(httpResp.StatusCode, msg),
		}
	}

	if env.Success != nil && !*env.Success {
		msg := errMsg()
		return nil, &APIError{
			Provider:    ProviderCloudflare,
			StatusCode:  httpResp.StatusCode,
			Message:     msg,
			CircuitTrip: shouldTripCircuit(httpResp.StatusCode, msg),
		}
	}

	// Accept both wrapped ({"result": {...}}) and unwrapped responses.
	var data *clefPayload
	if env.Result != nil && len(env.Result.Answers) > 0 {
		data = env.Result
	} else if len(env.Answers) > 0 {
		data = &env.clefPayload
	}
	if data == nil {
		return nil, &APIError{
			Provider:   ProviderCloudflare,
			StatusCode: httpResp.StatusCode,
			Message:    "empty answers in response",
		}
	}

	out := &Response{
		Provider: ProviderCloudflare,
		Model:    c.Model(),
		Answers:  make(map[string]Answer, len(data.Answers)),
		Usage: Usage{
			InputTokens:  data.Usage.InputTokens,
			OutputTokens: data.Usage.OutputTokens,
		},
	}
	for id, a := range data.Answers {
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
