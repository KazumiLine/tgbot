package wallet

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"rsc.io/qr"
)

const (
	defaultWCRelayURL = "wss://relay.walletconnect.com"
	defaultWCTTL      = 10 * time.Minute

	wcTagSessionPropose  = 1100
	wcTagSessionSettleOK = 1103
	wcTagSessionRequest  = 1108
	wcTagSessionDelete   = 1112
)

// WCPaymentRequest represents a WalletConnect v2 payment request stored in SQLite.
// No local private keys are needed: the user connects their own wallet (MetaMask,
// Trust Wallet, OKX, TokenPocket, etc.) and signs the transaction directly.
type WCPaymentRequest struct {
	ID            string            `json:"id"`
	AccountID     string            `json:"account_id"`
	ChatID        int64             `json:"chat_id"`
	Chain         string            `json:"chain"`
	ChainID       string            `json:"chain_id"`
	Token         string            `json:"token"`
	TokenAddress  string            `json:"token_address,omitempty"`
	ToAddress     string            `json:"to_address"`
	Amount        string            `json:"amount"`
	Memo          string            `json:"memo,omitempty"`
	WCURI         string            `json:"wc_uri"`
	QRPath        string            `json:"qr_path,omitempty"`
	WalletAddress string            `json:"wallet_address,omitempty"`
	Status        string            `json:"status"` // pending|connected|submitted|confirmed|rejected|expired|cancelled|failed
	TxHash        string            `json:"tx_hash,omitempty"`
	ExplorerURL   string            `json:"explorer_url,omitempty"`
	Error         string            `json:"error,omitempty"`
	DeepLinks     map[string]string `json:"deep_links,omitempty"`
	CreatedAt     string            `json:"created_at"`
	UpdatedAt     string            `json:"updated_at"`
	ExpiresAt     string            `json:"expires_at"`
}

// WCRequestInput are the parameters to create a WalletConnect payment request.
type WCRequestInput struct {
	AccountID     string `json:"account_id"`
	ChatID        int64  `json:"chat_id"`
	Chain         string `json:"chain"`         // eth|bsc|polygon|arbitrum|base|optimism|sepolia|tron
	Token         string `json:"token"`         // ETH|USDT|USDC|BNB|MATIC|POL|TRX or custom symbol
	TokenAddress  string `json:"token_address"` // optional custom ERC-20 / TRC-20 contract
	TokenDecimals int    `json:"token_decimals"`
	ToAddress     string `json:"to_address"`
	Amount        string `json:"amount"`
	Memo          string `json:"memo"`
	ExpiryMinutes int    `json:"expiry_minutes"` // default 10, max 30
}

type wcChainSpec struct {
	Canonical   string
	CAIP2       string // e.g. eip155:1 or tron:0x2b6653dc
	Namespace   string // eip155 or tron
	NativeAsset string
	NativeDec   int
	ExplorerTx  string // prefix before tx hash
	Tokens      map[string]wcTokenSpec
}

type wcTokenSpec struct {
	Address  string
	Decimals int
}

var wcChains = map[string]wcChainSpec{
	"eth": {
		Canonical: "eth", CAIP2: "eip155:1", Namespace: "eip155", NativeAsset: "ETH", NativeDec: 18,
		ExplorerTx: "https://etherscan.io/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: ethUSDTContract, Decimals: 6},
			"USDC": {Address: ethUSDCContract, Decimals: 6},
		},
	},
	"bsc": {
		Canonical: "bsc", CAIP2: "eip155:56", Namespace: "eip155", NativeAsset: "BNB", NativeDec: 18,
		ExplorerTx: "https://bscscan.com/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: "0x55d398326f99059fF775485246999027B3197955", Decimals: 18},
			"USDC": {Address: "0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d", Decimals: 18},
		},
	},
	"polygon": {
		Canonical: "polygon", CAIP2: "eip155:137", Namespace: "eip155", NativeAsset: "POL", NativeDec: 18,
		ExplorerTx: "https://polygonscan.com/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: "0xc2132D05D31c914a87C6611C10748AEb04B58e8F", Decimals: 6},
			"USDC": {Address: "0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359", Decimals: 6},
		},
	},
	"arbitrum": {
		Canonical: "arbitrum", CAIP2: "eip155:42161", Namespace: "eip155", NativeAsset: "ETH", NativeDec: 18,
		ExplorerTx: "https://arbiscan.io/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: "0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9", Decimals: 6},
			"USDC": {Address: "0xaf88d065e77c8cC2239327C5EDb3A432268e5831", Decimals: 6},
		},
	},
	"base": {
		Canonical: "base", CAIP2: "eip155:8453", Namespace: "eip155", NativeAsset: "ETH", NativeDec: 18,
		ExplorerTx: "https://basescan.org/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDC": {Address: "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", Decimals: 6},
		},
	},
	"optimism": {
		Canonical: "optimism", CAIP2: "eip155:10", Namespace: "eip155", NativeAsset: "ETH", NativeDec: 18,
		ExplorerTx: "https://optimistic.etherscan.io/tx/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: "0x94b008aA00579c1307B0EF2c499aD98a8ce58e58", Decimals: 6},
			"USDC": {Address: "0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85", Decimals: 6},
		},
	},
	"sepolia": {
		Canonical: "sepolia", CAIP2: "eip155:11155111", Namespace: "eip155", NativeAsset: "ETH", NativeDec: 18,
		ExplorerTx: "https://sepolia.etherscan.io/tx/",
		Tokens:     map[string]wcTokenSpec{},
	},
	"tron": {
		Canonical: "tron", CAIP2: "tron:0x2b6653dc", Namespace: "tron", NativeAsset: "TRX", NativeDec: 6,
		ExplorerTx: "https://tronscan.org/#/transaction/",
		Tokens: map[string]wcTokenSpec{
			"USDT": {Address: tronUSDTContract, Decimals: 6},
		},
	},
}

func resolveWCChain(chain string) (wcChainSpec, error) {
	switch strings.ToLower(strings.TrimSpace(chain)) {
	case "eth", "ethereum", "mainnet", "erc20":
		return wcChains["eth"], nil
	case "bsc", "bnb", "bep20":
		return wcChains["bsc"], nil
	case "polygon", "matic", "pol":
		return wcChains["polygon"], nil
	case "arbitrum", "arb":
		return wcChains["arbitrum"], nil
	case "base":
		return wcChains["base"], nil
	case "optimism", "op":
		return wcChains["optimism"], nil
	case "sepolia":
		return wcChains["sepolia"], nil
	case "tron", "trx", "trc20":
		return wcChains["tron"], nil
	default:
		return wcChainSpec{}, fmt.Errorf("unsupported WalletConnect chain %q (supported: eth, bsc, polygon, arbitrum, base, optimism, sepolia, tron)", chain)
	}
}

// migrateWC creates the wc_payment_requests table if it doesn't exist.
func (s *Service) migrateWC() {
	if s.st == nil {
		return
	}
	_, _ = s.db().Exec(`CREATE TABLE IF NOT EXISTS wc_payment_requests(
		id TEXT PRIMARY KEY,
		account_id TEXT NOT NULL DEFAULT '',
		chat_id INTEGER NOT NULL DEFAULT 0,
		chain TEXT NOT NULL,
		chain_id TEXT NOT NULL DEFAULT '',
		token TEXT NOT NULL,
		token_address TEXT NOT NULL DEFAULT '',
		to_address TEXT NOT NULL,
		amount TEXT NOT NULL,
		memo TEXT NOT NULL DEFAULT '',
		wc_uri TEXT NOT NULL DEFAULT '',
		qr_path TEXT NOT NULL DEFAULT '',
		wallet_address TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending',
		tx_hash TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		expires_at TEXT NOT NULL
	);`)
}

// WCProjectID returns the configured WalletConnect Cloud / Reown Project ID.
func (s *Service) WCProjectID() string {
	if v := s.setting("walletconnect_project_id"); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("TGAGENT_WC_PROJECT_ID")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("WALLETCONNECT_PROJECT_ID"))
}

func (s *Service) wcRelayURL() string {
	if s.WCRelayURL != "" {
		return s.WCRelayURL
	}
	if v := s.setting("walletconnect_relay_url"); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("WALLETCONNECT_RELAY_URL")); v != "" {
		return v
	}
	return defaultWCRelayURL
}

// WCDeepLinks returns wallet deep links for a WalletConnect v2 pairing URI.
func WCDeepLinks(wcURI string) map[string]string {
	enc := url.QueryEscape(wcURI)
	return map[string]string{
		"metamask":    "https://metamask.app.link/wc?uri=" + enc,
		"trust":       "https://link.trustwallet.com/wc?uri=" + enc,
		"okx":         "okx://main/wc?uri=" + enc,
		"tokenpocket": "tpoutside://wc?uri=" + enc,
		"imtoken":     "imtokenv2://wc?uri=" + enc,
	}
}

func wcExplorerURL(chain, txHash string) string {
	if txHash == "" {
		return ""
	}
	spec, err := resolveWCChain(chain)
	if err != nil || spec.ExplorerTx == "" {
		return ""
	}
	return spec.ExplorerTx + txHash
}

// RequestWCPayment creates a WalletConnect v2 pairing + QR code PNG, persists the
// request in SQLite, connects to the WalletConnect Relay, publishes wc_sessionPropose,
// and runs a background goroutine to handle session settlement and transaction signing.
func (s *Service) RequestWCPayment(ctx context.Context, in WCRequestInput) (*WCPaymentRequest, error) {
	projectID := s.WCProjectID()
	if projectID == "" {
		return nil, fmt.Errorf("WalletConnect Project ID 尚未設定。請至 https://cloud.reown.com 免費建立 Project ID，並在後台「設定 -> WalletConnect Project ID」或環境變數 TGAGENT_WC_PROJECT_ID 填入後再試。")
	}

	chainSpec, err := resolveWCChain(in.Chain)
	if err != nil {
		return nil, err
	}
	token := strings.ToUpper(strings.TrimSpace(in.Token))
	if token == "" {
		token = chainSpec.NativeAsset
	}
	if chainSpec.Canonical == "polygon" && token == "MATIC" {
		token = "POL"
	}

	// Validate recipient address
	toAddr := strings.TrimSpace(in.ToAddress)
	if chainSpec.Namespace == "eip155" {
		toAddr, err = normalizeETHAddress(toAddr)
		if err != nil {
			return nil, fmt.Errorf("invalid EVM recipient address: %w", err)
		}
	} else {
		if !validTronAddress(toAddr) {
			return nil, fmt.Errorf("invalid TRON recipient address: %q", toAddr)
		}
	}

	// Resolve token contract & decimals
	var tokenAddr string
	decimals := chainSpec.NativeDec
	isNative := token == chainSpec.NativeAsset
	if !isNative {
		if ts, ok := chainSpec.Tokens[token]; ok {
			tokenAddr = ts.Address
			decimals = ts.Decimals
		} else if strings.TrimSpace(in.TokenAddress) != "" {
			if chainSpec.Namespace == "eip155" {
				tokenAddr, err = normalizeETHAddress(in.TokenAddress)
				if err != nil {
					return nil, fmt.Errorf("invalid token_address: %w", err)
				}
			} else {
				tokenAddr = strings.TrimSpace(in.TokenAddress)
				if !validTronAddress(tokenAddr) {
					return nil, fmt.Errorf("invalid TRON token_address: %q", tokenAddr)
				}
			}
			if in.TokenDecimals > 0 {
				decimals = in.TokenDecimals
			} else {
				decimals = 6
			}
		} else {
			return nil, fmt.Errorf("unsupported token %q on %s (provide token_address for custom tokens)", token, chainSpec.Canonical)
		}
	}

	amountUnits, err := parseDecimal(in.Amount, decimals)
	if err != nil || amountUnits.Sign() <= 0 {
		return nil, fmt.Errorf("invalid payment amount %q", in.Amount)
	}

	ttl := defaultWCTTL
	if in.ExpiryMinutes > 0 {
		if in.ExpiryMinutes > 30 {
			in.ExpiryMinutes = 30
		}
		ttl = time.Duration(in.ExpiryMinutes) * time.Minute
	}

	// Generate pairing symmetric key & topic
	symKey := make([]byte, 32)
	if _, err := rand.Read(symKey); err != nil {
		return nil, err
	}
	topicHash := sha256.Sum256(symKey)
	pairingTopic := hex.EncodeToString(topicHash[:])
	now := s.now().UTC()
	exp := now.Add(ttl)

	wcURI := fmt.Sprintf("wc:%s@2?relay-protocol=irn&symKey=%s&expiryTimestamp=%d",
		pairingTopic, hex.EncodeToString(symKey), exp.Unix())

	// Render QR code PNG
	id := newID()
	qrPath := ""
	if code, qerr := qr.Encode(wcURI, qr.M); qerr == nil {
		dir := filepath.Join(s.wcQRDir())
		if mkErr := os.MkdirAll(dir, 0o700); mkErr == nil {
			p := filepath.Join(dir, id+".png")
			if wErr := os.WriteFile(p, code.PNG(), 0o600); wErr == nil {
				qrPath = p
			}
		}
	}

	req := &WCPaymentRequest{
		ID:           id,
		AccountID:    in.AccountID,
		ChatID:       in.ChatID,
		Chain:        chainSpec.Canonical,
		ChainID:      chainSpec.CAIP2,
		Token:        token,
		TokenAddress: tokenAddr,
		ToAddress:    toAddr,
		Amount:       strings.TrimSpace(in.Amount),
		Memo:         strings.TrimSpace(in.Memo),
		WCURI:        wcURI,
		QRPath:       qrPath,
		Status:       "pending",
		DeepLinks:    WCDeepLinks(wcURI),
		CreatedAt:    now.Format(time.RFC3339),
		UpdatedAt:    now.Format(time.RFC3339),
		ExpiresAt:    exp.Format(time.RFC3339),
	}

	// Connect to WalletConnect Relay and publish wc_sessionPropose synchronously
	// so the URI is immediately live before we send it to Telegram!
	sessCtx, cancel := context.WithDeadline(context.Background(), exp)
	relayConn, proposerPriv, proposerPub, proposeID, err := s.wcDialAndPropose(ctx, projectID, pairingTopic, symKey, chainSpec)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect WalletConnect relay: %w", err)
	}

	_, err = s.db().Exec(`INSERT INTO wc_payment_requests(
		id,account_id,chat_id,chain,chain_id,token,token_address,to_address,amount,memo,
		wc_uri,qr_path,wallet_address,status,tx_hash,error,created_at,updated_at,expires_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		req.ID, req.AccountID, req.ChatID, req.Chain, req.ChainID, req.Token, req.TokenAddress,
		req.ToAddress, req.Amount, req.Memo, req.WCURI, req.QRPath, "", req.Status, "", "",
		req.CreatedAt, req.UpdatedAt, req.ExpiresAt)
	if err != nil {
		_ = relayConn.Close()
		cancel()
		return nil, err
	}

	s.wcMu.Lock()
	if s.wcCancels == nil {
		s.wcCancels = map[string]context.CancelFunc{}
	}
	s.wcCancels[req.ID] = cancel
	s.wcMu.Unlock()

	go s.runWCSession(sessCtx, cancel, relayConn, req, chainSpec, amountUnits, isNative, pairingTopic, symKey, proposerPriv, proposerPub, proposeID)
	return req, nil
}

func (s *Service) wcQRDir() string {
	if s.DataDir != "" {
		return filepath.Join(s.DataDir, "wc-qr")
	}
	return filepath.Join(os.TempDir(), "tgagent-wc-qr")
}

// GetWCPayment returns a WalletConnect payment request by ID.
func (s *Service) GetWCPayment(id string) (*WCPaymentRequest, error) {
	row := s.db().QueryRow(`SELECT id,account_id,chat_id,chain,chain_id,token,token_address,to_address,amount,memo,
		wc_uri,qr_path,wallet_address,status,tx_hash,error,created_at,updated_at,expires_at
		FROM wc_payment_requests WHERE id=?`, id)
	return scanWCRequest(row)
}

// ListWCPayments returns recent WalletConnect payment requests (newest first).
func (s *Service) ListWCPayments(limit int) ([]WCPaymentRequest, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db().Query(`SELECT id,account_id,chat_id,chain,chain_id,token,token_address,to_address,amount,memo,
		wc_uri,qr_path,wallet_address,status,tx_hash,error,created_at,updated_at,expires_at
		FROM wc_payment_requests ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WCPaymentRequest
	for rows.Next() {
		r, err := scanWCRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// CancelWCPayment cancels an active pending/connected WalletConnect payment request.
func (s *Service) CancelWCPayment(id string) (*WCPaymentRequest, error) {
	req, err := s.GetWCPayment(id)
	if err != nil {
		return nil, err
	}
	if req.Status != "pending" && req.Status != "connected" {
		return nil, fmt.Errorf("request %s is already %s", id, req.Status)
	}
	s.wcMu.Lock()
	cancel := s.wcCancels[id]
	delete(s.wcCancels, id)
	s.wcMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.updateWCStatus(id, "cancelled", req.WalletAddress, "", "cancelled by operator")
	return s.GetWCPayment(id)
}

func scanWCRequest(row interface{ Scan(...any) error }) (*WCPaymentRequest, error) {
	var r WCPaymentRequest
	err := row.Scan(&r.ID, &r.AccountID, &r.ChatID, &r.Chain, &r.ChainID, &r.Token, &r.TokenAddress,
		&r.ToAddress, &r.Amount, &r.Memo, &r.WCURI, &r.QRPath, &r.WalletAddress,
		&r.Status, &r.TxHash, &r.Error, &r.CreatedAt, &r.UpdatedAt, &r.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if r.WCURI != "" {
		r.DeepLinks = WCDeepLinks(r.WCURI)
	}
	if r.TxHash != "" {
		r.ExplorerURL = wcExplorerURL(r.Chain, r.TxHash)
	}
	return &r, nil
}

func (s *Service) updateWCStatus(id, status, walletAddr, txHash, errText string) {
	_, _ = s.db().Exec(`UPDATE wc_payment_requests SET status=?,
		wallet_address=CASE WHEN ?='' THEN wallet_address ELSE ? END,
		tx_hash=CASE WHEN ?='' THEN tx_hash ELSE ? END,
		error=?, updated_at=? WHERE id=?`,
		status, walletAddr, walletAddr, txHash, txHash, errText, s.ts(), id)
	if s.WCOnUpdate != nil {
		if fresh, err := s.GetWCPayment(id); err == nil {
			s.WCOnUpdate(fresh)
		}
	}
}

// --- WalletConnect v2 Relay Protocol (IRN + Envelope Type 0 + X25519/HKDF) ---

var wcRPCSeq atomic.Int64

func nextWCRPCID() int64 {
	return time.Now().UnixMilli()*1000 + (wcRPCSeq.Add(1) % 1000)
}

// buildWCRelayAuthJWT builds an EdDSA did:key JWT for WalletConnect v2 Relay authentication.
func buildWCRelayAuthJWT(aud string, now time.Time) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	// multicodec ed25519-pub = 0xed 0x01
	mc := append([]byte{0xed, 0x01}, pub...)
	iss := "did:key:z" + base58Encode(mc)
	subBytes := make([]byte, 32)
	_, _ = rand.Read(subBytes)
	headerJSON, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT"})
	payloadJSON, _ := json.Marshal(map[string]any{
		"iss": iss,
		"sub": hex.EncodeToString(subBytes),
		"aud": aud,
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON)
	sig := ed25519.Sign(priv, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// wcEncryptType0 encrypts a plaintext JSON-RPC message using WC v2 Envelope Type 0
// (0x00 || 12-byte IV || ChaCha20-Poly1305 ciphertext), base64-encoded.
func wcEncryptType0(symKey, plaintext []byte) (string, error) {
	aead, err := chacha20poly1305.New(symKey)
	if err != nil {
		return "", err
	}
	iv := make([]byte, chacha20poly1305.NonceSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, iv, plaintext, nil)
	buf := make([]byte, 1+len(iv)+len(sealed))
	buf[0] = 0x00
	copy(buf[1:1+len(iv)], iv)
	copy(buf[1+len(iv):], sealed)
	return base64.StdEncoding.EncodeToString(buf), nil
}

// wcDecryptType0 decrypts a base64-encoded WC v2 Envelope Type 0 message.
func wcDecryptType0(symKey []byte, encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, err
	}
	minLen := 1 + chacha20poly1305.NonceSize + chacha20poly1305.Overhead
	if len(raw) < minLen {
		return nil, errors.New("wc envelope too short")
	}
	if raw[0] != 0x00 {
		return nil, fmt.Errorf("unsupported wc envelope type %d", raw[0])
	}
	aead, err := chacha20poly1305.New(symKey)
	if err != nil {
		return nil, err
	}
	iv := raw[1 : 1+chacha20poly1305.NonceSize]
	ct := raw[1+chacha20poly1305.NonceSize:]
	return aead.Open(nil, iv, ct, nil)
}

// wcDeriveSessionKey derives the 32-byte session symmetric key and hex topic
// from proposer X25519 private key and responder X25519 public key using HKDF-SHA256.
func wcDeriveSessionKey(privKey, peerPubKey []byte) (symKey []byte, topic string, err error) {
	shared, err := curve25519.X25519(privKey, peerPubKey)
	if err != nil {
		return nil, "", err
	}
	r := hkdf.New(sha256.New, shared, nil, nil)
	symKey = make([]byte, 32)
	if _, err := io.ReadFull(r, symKey); err != nil {
		return nil, "", err
	}
	h := sha256.Sum256(symKey)
	return symKey, hex.EncodeToString(h[:]), nil
}

type wcRPCMsg struct {
	ID      int64           `json:"id"`
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wcRPCError     `json:"error,omitempty"`
}

type wcRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Service) wcDialAndPropose(ctx context.Context, projectID, pairingTopic string, pairingSymKey []byte, chainSpec wcChainSpec) (
	conn *websocket.Conn, proposerPriv, proposerPub []byte, proposeID int64, err error) {

	relayBase := strings.TrimRight(s.wcRelayURL(), "/")
	jwtTok, err := buildWCRelayAuthJWT(relayBase, s.now().UTC())
	if err != nil {
		return nil, nil, nil, 0, err
	}
	wsURL := fmt.Sprintf("%s/?projectId=%s&auth=%s", relayBase, url.QueryEscape(projectID), url.QueryEscape(jwtTok))
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, _, err = websocket.DefaultDialer.DialContext(dialCtx, wsURL, nil)
	if err != nil {
		return nil, nil, nil, 0, err
	}

	// Generate X25519 proposer keypair
	proposerPriv = make([]byte, 32)
	if _, err := rand.Read(proposerPriv); err != nil {
		_ = conn.Close()
		return nil, nil, nil, 0, err
	}
	proposerPub, err = curve25519.X25519(proposerPriv, curve25519.Basepoint)
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, 0, err
	}

	// Subscribe to pairing topic
	if err := wcRelaySend(conn, "irn_subscribe", map[string]any{"topic": pairingTopic}); err != nil {
		_ = conn.Close()
		return nil, nil, nil, 0, err
	}

	// Build wc_sessionPropose
	methods := []string{"eth_sendTransaction"}
	events := []string{"chainChanged", "accountsChanged"}
	if chainSpec.Namespace == "tron" {
		methods = []string{"tron_signTransaction", "tron_signMessage"}
		events = []string{}
	}
	proposeID = nextWCRPCID()
	proposePayload, _ := json.Marshal(map[string]any{
		"id":      proposeID,
		"jsonrpc": "2.0",
		"method":  "wc_sessionPropose",
		"params": map[string]any{
			"relays": []map[string]string{{"protocol": "irn"}},
			"proposer": map[string]any{
				"publicKey": hex.EncodeToString(proposerPub),
				"metadata": map[string]any{
					"name":        "TGAgent",
					"description": "Telegram Agent Payment Request",
					"url":         "https://github.com/KazumiLine/tgbot",
					"icons":       []string{},
				},
			},
			"requiredNamespaces": map[string]any{},
			"optionalNamespaces": map[string]any{
				chainSpec.Namespace: map[string]any{
					"chains":  []string{chainSpec.CAIP2},
					"methods": methods,
					"events":  events,
				},
			},
		},
	})
	encMsg, err := wcEncryptType0(pairingSymKey, proposePayload)
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, 0, err
	}
	if err := wcRelaySend(conn, "irn_publish", map[string]any{
		"topic":   pairingTopic,
		"message": encMsg,
		"ttl":     300,
		"tag":     wcTagSessionPropose,
		"prompt":  true,
	}); err != nil {
		_ = conn.Close()
		return nil, nil, nil, 0, err
	}
	return conn, proposerPriv, proposerPub, proposeID, nil
}

func wcRelaySend(conn *websocket.Conn, method string, params any) error {
	return conn.WriteJSON(map[string]any{
		"id":      nextWCRPCID(),
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (s *Service) runWCSession(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	req *WCPaymentRequest,
	chainSpec wcChainSpec,
	amountUnits *big.Int,
	isNative bool,
	pairingTopic string,
	pairingSymKey []byte,
	proposerPriv, _ []byte,
	proposeID int64,
) {
	defer func() {
		cancel()
		_ = conn.Close()
		s.wcMu.Lock()
		delete(s.wcCancels, req.ID)
		s.wcMu.Unlock()
	}()

	// Close websocket when context expires or is cancelled so ReadMessage unblocks.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	var (
		sessionTopic   string
		sessionSymKey  []byte
		txRequestID    int64
		connectedAddr  string
		tronUnsignedTx *tronTx
		finished       bool
	)

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if !finished {
				cur, gerr := s.GetWCPayment(req.ID)
				if gerr == nil && (cur.Status == "pending" || cur.Status == "connected") {
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						s.updateWCStatus(req.ID, "expired", connectedAddr, "", "payment request expired")
					} else if errors.Is(ctx.Err(), context.Canceled) {
						// CancelWCPayment already set cancelled status.
					} else {
						s.updateWCStatus(req.ID, "failed", connectedAddr, "", "relay disconnected: "+err.Error())
					}
				}
			}
			return
		}

		var env wcRPCMsg
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.Method != "irn_subscription" {
			continue
		}
		// Acknowledge subscription delivery per IRN spec.
		_ = conn.WriteJSON(map[string]any{"id": env.ID, "jsonrpc": "2.0", "result": true})

		var subParams struct {
			Data struct {
				Topic   string `json:"topic"`
				Message string `json:"message"`
				Tag     int    `json:"tag"`
			} `json:"data"`
		}
		if err := json.Unmarshal(env.Params, &subParams); err != nil {
			continue
		}

		topic := subParams.Data.Topic
		var plain []byte
		switch topic {
		case pairingTopic:
			plain, err = wcDecryptType0(pairingSymKey, subParams.Data.Message)
		case sessionTopic:
			if sessionSymKey != nil {
				plain, err = wcDecryptType0(sessionSymKey, subParams.Data.Message)
			} else {
				continue
			}
		default:
			continue
		}
		if err != nil {
			continue
		}

		var inner wcRPCMsg
		if err := json.Unmarshal(plain, &inner); err != nil {
			continue
		}

		// 1. Response to wc_sessionPropose on pairing topic
		if topic == pairingTopic && inner.ID == proposeID {
			if inner.Error != nil {
				finished = true
				s.updateWCStatus(req.ID, "rejected", "", "", inner.Error.Message)
				return
			}
			var propRes struct {
				ResponderPublicKey string `json:"responderPublicKey"`
			}
			if err := json.Unmarshal(inner.Result, &propRes); err != nil || propRes.ResponderPublicKey == "" {
				continue
			}
			peerPub, err := hex.DecodeString(propRes.ResponderPublicKey)
			if err != nil || len(peerPub) != 32 {
				continue
			}
			sk, st, err := wcDeriveSessionKey(proposerPriv, peerPub)
			if err != nil {
				continue
			}
			sessionSymKey = sk
			sessionTopic = st
			_ = wcRelaySend(conn, "irn_subscribe", map[string]any{"topic": sessionTopic})
			continue
		}

		// 2. Incoming wc_sessionSettle on session topic
		if topic == sessionTopic && inner.Method == "wc_sessionSettle" {
			// Acknowledge wc_sessionSettle
			ackJSON, _ := json.Marshal(map[string]any{"id": inner.ID, "jsonrpc": "2.0", "result": true})
			if encAck, err := wcEncryptType0(sessionSymKey, ackJSON); err == nil {
				_ = wcRelaySend(conn, "irn_publish", map[string]any{
					"topic":   sessionTopic,
					"message": encAck,
					"ttl":     300,
					"tag":     wcTagSessionSettleOK,
					"prompt":  false,
				})
			}

			var settle struct {
				Namespaces map[string]struct {
					Accounts []string `json:"accounts"`
				} `json:"namespaces"`
			}
			_ = json.Unmarshal(inner.Params, &settle)
			connectedAddr = extractCAIP10Address(settle.Namespaces[chainSpec.Namespace].Accounts, chainSpec.CAIP2)
			s.updateWCStatus(req.ID, "connected", connectedAddr, "", "")

			// Immediately send the payment transaction request to the connected wallet!
			var rpcMethod string
			var rpcParams any
			if chainSpec.Namespace == "eip155" {
				rpcMethod = "eth_sendTransaction"
				txObj := map[string]string{"from": connectedAddr}
				if isNative {
					txObj["to"] = req.ToAddress
					txObj["value"] = hexQuantity(amountUnits)
				} else {
					txObj["to"] = req.TokenAddress
					txObj["value"] = "0x0"
					txObj["data"] = "0x" + hex.EncodeToString(erc20TransferData(common.HexToAddress(req.ToAddress), amountUnits))
				}
				rpcParams = []any{txObj}
			} else {
				// TRON: build unsigned transaction via TronGrid, ask wallet to sign via tron_signTransaction
				unsigned, berr := s.buildUnsignedTronTx(ctx, connectedAddr, req.ToAddress, req.Token, req.TokenAddress, amountUnits, isNative)
				if berr != nil {
					finished = true
					s.updateWCStatus(req.ID, "failed", connectedAddr, "", "build TRON tx: "+berr.Error())
					return
				}
				tronUnsignedTx = unsigned
				rpcMethod = "tron_signTransaction"
				rpcParams = map[string]any{
					"address":     connectedAddr,
					"transaction": unsigned,
				}
			}

			txRequestID = nextWCRPCID()
			reqPayload, _ := json.Marshal(map[string]any{
				"id":      txRequestID,
				"jsonrpc": "2.0",
				"method":  "wc_sessionRequest",
				"params": map[string]any{
					"chainId": chainSpec.CAIP2,
					"request": map[string]any{
						"method": rpcMethod,
						"params": rpcParams,
					},
				},
			})
			if encReq, err := wcEncryptType0(sessionSymKey, reqPayload); err == nil {
				_ = wcRelaySend(conn, "irn_publish", map[string]any{
					"topic":   sessionTopic,
					"message": encReq,
					"ttl":     300,
					"tag":     wcTagSessionRequest,
					"prompt":  true,
				})
			}
			continue
		}

		// 3. Response to wc_sessionRequest (tx hash or signed tx or user rejection)
		if topic == sessionTopic && txRequestID != 0 && inner.ID == txRequestID {
			finished = true
			if inner.Error != nil {
				status := "failed"
				msg := inner.Error.Message
				low := strings.ToLower(msg)
				if inner.Error.Code == 4001 || inner.Error.Code == 5000 || strings.Contains(low, "reject") || strings.Contains(low, "cancel") || strings.Contains(low, "denied") {
					status = "rejected"
				}
				s.updateWCStatus(req.ID, status, connectedAddr, "", msg)
				wcPublishSessionDelete(conn, sessionTopic, sessionSymKey)
				return
			}

			if chainSpec.Namespace == "eip155" {
				var txHash string
				if err := json.Unmarshal(inner.Result, &txHash); err != nil || txHash == "" {
					// Some wallets return {"result":"0x..."}
					var wrap struct {
						Result string `json:"result"`
					}
					_ = json.Unmarshal(inner.Result, &wrap)
					txHash = wrap.Result
				}
				if txHash == "" {
					s.updateWCStatus(req.ID, "failed", connectedAddr, "", "empty tx hash returned by wallet")
				} else {
					s.updateWCStatus(req.ID, "submitted", connectedAddr, txHash, "")
				}
				wcPublishSessionDelete(conn, sessionTopic, sessionSymKey)
				return
			}

			// TRON: wallet returns signed transaction; broadcast via TronGrid
			var signed tronTx
			if err := json.Unmarshal(inner.Result, &signed); err != nil || signed.TxID == "" {
				var wrap struct {
					Result tronTx `json:"result"`
				}
				if err2 := json.Unmarshal(inner.Result, &wrap); err2 == nil && wrap.Result.TxID != "" {
					signed = wrap.Result
				}
			}
			if signed.TxID == "" && tronUnsignedTx != nil {
				signed.TxID = tronUnsignedTx.TxID
			}
			if err := s.tronBroadcast(ctx, &signed); err != nil {
				s.updateWCStatus(req.ID, "failed", connectedAddr, signed.TxID, "broadcast TRON tx: "+err.Error())
			} else {
				s.updateWCStatus(req.ID, "submitted", connectedAddr, signed.TxID, "")
			}
			wcPublishSessionDelete(conn, sessionTopic, sessionSymKey)
			return
		}

		// 4. Peer deleted session before completing
		if topic == sessionTopic && inner.Method == "wc_sessionDelete" {
			finished = true
			s.updateWCStatus(req.ID, "rejected", connectedAddr, "", "wallet disconnected session")
			return
		}
	}
}

func wcPublishSessionDelete(conn *websocket.Conn, sessionTopic string, sessionSymKey []byte) {
	if sessionTopic == "" || sessionSymKey == nil {
		return
	}
	delJSON, _ := json.Marshal(map[string]any{
		"id":      nextWCRPCID(),
		"jsonrpc": "2.0",
		"method":  "wc_sessionDelete",
		"params":  map[string]any{"code": 6000, "message": "payment flow finished"},
	})
	if enc, err := wcEncryptType0(sessionSymKey, delJSON); err == nil {
		_ = wcRelaySend(conn, "irn_publish", map[string]any{
			"topic":   sessionTopic,
			"message": enc,
			"ttl":     60,
			"tag":     wcTagSessionDelete,
			"prompt":  false,
		})
	}
}

// extractCAIP10Address extracts the address part from CAIP-10 accounts like
// ["eip155:1:0xabc..."], preferring an exact match on preferredCAIP2.
func extractCAIP10Address(accounts []string, preferredCAIP2 string) string {
	var fallback string
	for _, acc := range accounts {
		parts := strings.SplitN(acc, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0]+":"+parts[1] == preferredCAIP2 {
			return parts[2]
		}
		if fallback == "" {
			fallback = parts[2]
		}
	}
	return fallback
}

func (s *Service) buildUnsignedTronTx(ctx context.Context, fromAddr, toAddr, token, tokenAddr string, amountUnits *big.Int, isNative bool) (*tronTx, error) {
	if isNative {
		var tx tronTx
		err := s.tronPost(ctx, "/wallet/createtransaction", map[string]any{
			"owner_address": fromAddr,
			"to_address":    toAddr,
			"amount":        amountUnits.Int64(),
			"visible":       true,
		}, &tx)
		if err != nil {
			return nil, err
		}
		if tx.TxID == "" {
			return nil, errors.New("trongrid returned empty transaction")
		}
		return &tx, nil
	}
	toPayload, err := parseTronAddress(toAddr)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Transaction tronTx `json:"transaction"`
	}
	err = s.tronPost(ctx, "/wallet/triggersmartcontract", map[string]any{
		"owner_address":     fromAddr,
		"contract_address":  tokenAddr,
		"function_selector": "transfer(address,uint256)",
		"parameter":         tronTransferData(toPayload, amountUnits),
		"fee_limit":         50_000_000,
		"visible":           true,
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Transaction.TxID == "" {
		return nil, errors.New("trongrid returned empty TRC-20 transaction")
	}
	return &resp.Transaction, nil
}
