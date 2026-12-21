package wallet

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// EnergyProvider rents TRON energy. Prices are decimal TRX strings.
type EnergyProvider interface {
	Name() string
	// Quote returns the total price in TRX for renting energy to address.
	Quote(ctx context.Context, address string, energy int) (priceTRX string, err error)
	// Rent places the order, refusing to pay more than maxPriceTRX.
	Rent(ctx context.Context, address string, energy int, maxPriceTRX string) (orderID string, err error)
}

// energyProviders builds the configured providers. The energy_provider
// setting ("tronsave" | "catfee") restricts to one provider; otherwise both
// are compared by price. Providers without credentials can still quote
// (TronSave estimate is unauthenticated) but cannot rent.
func (s *Service) energyProviders() []EnergyProvider {
	if s.providersOverride != nil {
		return s.providersOverride
	}
	tronsave := &TronSaveProvider{
		BaseURL:    s.tronSaveBase(),
		APIKey:     s.secretSetting("tronsave_api_key_enc"),
		HTTPClient: s.httpClient,
	}
	catfee := &CatFeeProvider{
		BaseURL:    s.catFeeBase(),
		APIKey:     s.secretSetting("catfee_api_key_enc"),
		APISecret:  s.secretSetting("catfee_secret_enc"),
		HTTPClient: s.httpClient,
	}
	switch strings.ToLower(s.setting("energy_provider")) {
	case "tronsave":
		return []EnergyProvider{tronsave}
	case "catfee":
		return []EnergyProvider{catfee}
	default:
		return []EnergyProvider{tronsave, catfee}
	}
}

func (s *Service) tronSaveBase() string {
	if s.tronSaveURL != "" {
		return strings.TrimRight(s.tronSaveURL, "/")
	}
	return defaultTronSaveURL
}

func (s *Service) catFeeBase() string {
	if s.catFeeURL != "" {
		return strings.TrimRight(s.catFeeURL, "/")
	}
	return defaultCatFeeURL
}

func doJSON(ctx context.Context, client *http.Client, method, url string, headers map[string]string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, data, err
}

// --- TronSave (https://api.tronsave.io, v2) ----------------------------------

// TronSaveProvider implements EnergyProvider against the TronSave v2 REST
// API: POST /v2/estimate-buy-resource (no auth) and POST /v2/buy-resource
// (apikey header, prepaid internal balance). Rental duration is 900s, the
// shortest tier, which is plenty for one transfer.
type TronSaveProvider struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

func (p *TronSaveProvider) Name() string { return "tronsave" }

func (p *TronSaveProvider) base() string {
	if p.BaseURL != "" {
		return strings.TrimRight(p.BaseURL, "/")
	}
	return defaultTronSaveURL
}

type tronSaveEnvelope struct {
	Error   bool            `json:"error"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (p *TronSaveProvider) call(ctx context.Context, path string, body any, auth bool) (json.RawMessage, error) {
	headers := map[string]string{}
	if auth {
		if p.APIKey == "" {
			return nil, errors.New("tronsave: API key not configured (tronsave_api_key_enc)")
		}
		headers["apikey"] = p.APIKey
	}
	status, data, err := doJSON(ctx, p.HTTPClient, http.MethodPost, p.base()+path, headers, body)
	if err != nil {
		return nil, fmt.Errorf("tronsave %s: %w", path, err)
	}
	var env tronSaveEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("tronsave %s: HTTP %d, undecodable response: %s", path, status, truncate(string(data), 200))
	}
	if env.Error || status != http.StatusOK {
		return nil, fmt.Errorf("tronsave %s: HTTP %d: %s", path, status, env.Message)
	}
	return env.Data, nil
}

func tronSaveOrderBody(address string, energy int) map[string]any {
	return map[string]any{
		"receiver":       address,
		"resourceType":   "ENERGY",
		"resourceAmount": energy,
		"durationSec":    900,
		"unitPrice":      "MEDIUM",
	}
}

// Quote prices the rental via estimate-buy-resource; estimateTrx is in sun.
func (p *TronSaveProvider) Quote(ctx context.Context, address string, energy int) (string, error) {
	data, err := p.call(ctx, "/v2/estimate-buy-resource", tronSaveOrderBody(address, energy), false)
	if err != nil {
		return "", err
	}
	var est struct {
		EstimateTrx       json.Number `json:"estimateTrx"`
		AvailableResource json.Number `json:"availableResource"`
		UnitPrice         json.Number `json:"unitPrice"`
	}
	if err := json.Unmarshal(data, &est); err != nil {
		return "", fmt.Errorf("tronsave estimate: decode: %w", err)
	}
	if avail, err := est.AvailableResource.Int64(); err == nil && avail < int64(energy) {
		return "", fmt.Errorf("tronsave: only %d energy available, need %d", avail, energy)
	}
	sun, ok := new(big.Int).SetString(est.EstimateTrx.String(), 10)
	if !ok {
		return "", fmt.Errorf("tronsave estimate: bad estimateTrx %q", est.EstimateTrx.String())
	}
	return formatUnits(sun, 6), nil
}

// Rent buys energy with a per-unit price ceiling derived from maxPriceTRX.
func (p *TronSaveProvider) Rent(ctx context.Context, address string, energy int, maxPriceTRX string) (string, error) {
	quote, err := p.Quote(ctx, address, energy)
	if err != nil {
		return "", err
	}
	q, err := parseDecimal(quote, 6)
	if err != nil {
		return "", err
	}
	maxSun, err := parseDecimal(maxPriceTRX, 6)
	if err != nil {
		return "", fmt.Errorf("tronsave: bad max price %q", maxPriceTRX)
	}
	if q.Cmp(maxSun) > 0 {
		return "", fmt.Errorf("tronsave quote %s TRX exceeds max %s TRX", quote, maxPriceTRX)
	}
	// maxPriceAccepted is sun per energy unit; never accept above burn price.
	maxUnit := new(big.Int).Div(maxSun, big.NewInt(int64(energy))).Int64()
	if maxUnit > burnSunPerEnergy {
		maxUnit = burnSunPerEnergy
	}
	body := tronSaveOrderBody(address, energy)
	body["options"] = map[string]any{
		"allowPartialFill":                 true,
		"preventDuplicateIncompleteOrders": true,
		"maxPriceAccepted":                 maxUnit,
	}
	data, err := p.call(ctx, "/v2/buy-resource", body, true)
	if err != nil {
		return "", err
	}
	var order struct {
		OrderID string `json:"orderId"`
	}
	if err := json.Unmarshal(data, &order); err != nil || order.OrderID == "" {
		return "", fmt.Errorf("tronsave buy-resource: no orderId in response %s", truncate(string(data), 200))
	}
	return order.OrderID, nil
}

// --- CatFee (https://api.catfee.io) — PARTIAL / UNVERIFIED -------------------
//
// Public CatFee docs (docs.catfee.io) confirm: API key + secret, requests
// signed HMAC-SHA256(timestamp + method + requestPath) base64-encoded, ISO
// 8601 UTC timestamp, 1h rental duration, order fields including receiver /
// energy / duration. The exact endpoint paths, header names and response
// field names are NOT fully published in the pages we could access, so this
// implementation follows the documented signing scheme with best-effort
// paths (/v1/price, /v1/order) and tolerant response parsing. Every failure
// returns a clear error and the caller degrades to TronSave / burning TRX.
// Verify against a real CatFee account before relying on it in production.
type CatFeeProvider struct {
	BaseURL    string
	APIKey     string
	APISecret  string
	HTTPClient *http.Client
}

func (p *CatFeeProvider) Name() string { return "catfee" }

func (p *CatFeeProvider) base() string {
	if p.BaseURL != "" {
		return strings.TrimRight(p.BaseURL, "/")
	}
	return defaultCatFeeURL
}

// catFeeSign implements the documented signing scheme.
func catFeeSign(secret, timestamp, method, requestPath string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + method + requestPath))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (p *CatFeeProvider) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	if p.APIKey == "" || p.APISecret == "" {
		return nil, errors.New("catfee: API key/secret not configured (catfee_api_key_enc / catfee_secret_enc)")
	}
	timestamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	headers := map[string]string{
		"CF-ACCESS-KEY":       p.APIKey,
		"CF-ACCESS-TIMESTAMP": timestamp,
		"CF-ACCESS-SIGN":      catFeeSign(p.APISecret, timestamp, method, path),
	}
	status, data, err := doJSON(ctx, p.HTTPClient, method, p.base()+path, headers, body)
	if err != nil {
		return nil, fmt.Errorf("catfee %s %s: %w", method, path, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("catfee %s %s: HTTP %d: %s (endpoint unverified, see energy.go)", method, path, status, truncate(string(data), 200))
	}
	// Surface API-level errors in common envelope shapes.
	var env struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Success *bool           `json:"success"`
	}
	if json.Unmarshal(data, &env) == nil {
		if env.Success != nil && !*env.Success {
			return nil, fmt.Errorf("catfee %s %s: %s%s", method, path, env.Message, env.Msg)
		}
		if len(env.Code) > 0 {
			code := strings.Trim(string(env.Code), `"`)
			if code != "0" && code != "200" && code != "SUCCESS" && code != "success" {
				return nil, fmt.Errorf("catfee %s %s: code %s: %s%s", method, path, code, env.Message, env.Msg)
			}
		}
	}
	return data, nil
}

// catFeeFindPrice tolerantly extracts a TRX price from a response document.
// Values that look like sun (>= 100000) are converted to TRX.
func catFeeFindPrice(data []byte) (string, error) {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	keys := []string{"totalPrice", "priceTrx", "priceTRX", "amountTrx", "price", "amount", "trx", "cost", "total"}
	var walk func(v any) (string, bool)
	walk = func(v any) (string, bool) {
		switch t := v.(type) {
		case map[string]any:
			for _, k := range keys {
				if raw, ok := t[k]; ok {
					if s, ok := numericString(raw); ok {
						return s, true
					}
				}
			}
			for _, child := range t {
				if s, ok := walk(child); ok {
					return s, true
				}
			}
		case []any:
			for _, child := range t {
				if s, ok := walk(child); ok {
					return s, true
				}
			}
		}
		return "", false
	}
	s, ok := walk(doc)
	if !ok {
		return "", fmt.Errorf("catfee: no price field in response %s", truncate(string(data), 200))
	}
	v, err := parseDecimal(s, 6)
	if err != nil {
		// Maybe an integer sun amount with more precision than 6dp TRX allows.
		if sun, ok := new(big.Int).SetString(s, 10); ok {
			return formatUnits(sun, 6), nil
		}
		return "", fmt.Errorf("catfee: bad price %q", s)
	}
	// Heuristic: a "price" of e.g. 1950000 is sun, not 1.95M TRX.
	if v.Cmp(big.NewInt(100_000_000_000)) >= 0 { // >= 100,000 TRX in micro units
		return formatUnits(v, 12), nil
	}
	return formatUnits(v, 6), nil
}

func numericString(v any) (string, bool) {
	switch t := v.(type) {
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case string:
		if _, err := parseDecimal(t, 18); err == nil {
			return t, true
		}
	}
	return "", false
}

func (p *CatFeeProvider) Quote(ctx context.Context, address string, energy int) (string, error) {
	path := fmt.Sprintf("/v1/price?energy=%d&duration=1h&receiver=%s", energy, address)
	data, err := p.call(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	return catFeeFindPrice(data)
}

func (p *CatFeeProvider) Rent(ctx context.Context, address string, energy int, maxPriceTRX string) (string, error) {
	quote, err := p.Quote(ctx, address, energy)
	if err != nil {
		return "", err
	}
	q, err := parseDecimal(quote, 6)
	if err != nil {
		return "", err
	}
	maxSun, err := parseDecimal(maxPriceTRX, 6)
	if err != nil {
		return "", fmt.Errorf("catfee: bad max price %q", maxPriceTRX)
	}
	if q.Cmp(maxSun) > 0 {
		return "", fmt.Errorf("catfee quote %s TRX exceeds max %s TRX", quote, maxPriceTRX)
	}
	body := map[string]any{
		"receiver": address,
		"energy":   strconv.Itoa(energy),
		"duration": "1h",
	}
	data, err := p.call(ctx, http.MethodPost, "/v1/order", body)
	if err != nil {
		return "", err
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	if id := findStringField(doc, []string{"orderId", "order_id", "id", "orderNo"}); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("catfee: no order id in response %s", truncate(string(data), 200))
}

func findStringField(v any, keys []string) string {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range keys {
			if raw, ok := t[k]; ok {
				switch s := raw.(type) {
				case string:
					if s != "" {
						return s
					}
				case float64:
					return strconv.FormatFloat(s, 'f', -1, 64)
				}
			}
		}
		for _, child := range t {
			if s := findStringField(child, keys); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range t {
			if s := findStringField(child, keys); s != "" {
				return s
			}
		}
	}
	return ""
}
