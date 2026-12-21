// Package wallet manages TRON/ETH wallets, payment intents and the
// operator-approval payment flow.
//
// Private keys are encrypted at rest via secrets.Box and are only ever
// decrypted inside the one-shot signer subprocess (signer.go); the main
// process imports and signs through it and never decrypts a wallet key.
// Keys are never returned by any public API.
package wallet

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

const (
	ChainTron = "tron"
	ChainETH  = "eth"

	// TRON USDT (TRC-20) and ETH token contracts.
	tronUSDTContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	ethUSDTContract  = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	ethUSDCContract  = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"

	defaultTronGridURL = "https://api.trongrid.io"
	defaultETHRPCURL   = "https://ethereum-rpc.publicnode.com"
	// NOTE: the task brief said https://tronsave.io/api/v2; the live v2 API
	// base is https://api.tronsave.io (verified against TronSave docs).
	defaultTronSaveURL = "https://api.tronsave.io"
	defaultCatFeeURL   = "https://api.catfee.io"

	// TRON energy needed for a USDT transfer, and the burn price per unit.
	energyUSDTExisting = 65000
	energyUSDTNew      = 131000
	burnSunPerEnergy   = 100 // 100 sun/energy => 6.5 / 13.1 TRX if fully burned
)

var assetDecimals = map[string]map[string]int{
	ChainTron: {"TRX": 6, "USDT": 6},
	ChainETH:  {"ETH": 18, "USDT": 6, "USDC": 6},
}

func feeAsset(chain string) string {
	if chain == ChainTron {
		return "TRX"
	}
	return "ETH"
}

// Wallet is the public view of a wallet; it never contains key material.
type Wallet struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Chain       string `json:"chain"`
	Address     string `json:"address"`
	LimitSingle string `json:"limit_single"`
	LimitDaily  string `json:"limit_daily"`
	CreatedAt   string `json:"created_at"`
}

// Balance is one asset balance as a decimal string.
type Balance struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

// Service is the wallet module entry point.
type Service struct {
	st  *store.Store
	sec *secrets.Box

	httpClient *http.Client
	// Endpoint overrides; empty means defaults (eth may also come from the
	// eth_rpc_url setting). Tests point these at httptest servers.
	tronGridURL string
	tronSaveURL string
	catFeeURL   string
	ethRPCURL   string
	// providersOverride, when non-nil, replaces settings-derived providers.
	providersOverride []EnergyProvider

	pollInterval time.Duration
	pollTimeout  time.Duration
	now          func() time.Time

	// SignerExecutable overrides the signer subprocess binary
	// (default: os.Executable, i.e. this same binary with the "signer"
	// subcommand). SignerMasterKeyPath points the child at the
	// master.key file when TGAGENT_MASTER_KEY is not in the env;
	// main should set it to <data dir>/master.key.
	SignerExecutable    string
	SignerMasterKeyPath string
	// signerArgs overrides child argv (tests only; nil = ["signer", ...]).
	signerArgs []string
	// signerInProcess runs the signer handler in-process instead of
	// spawning the child. Test-only fallback; never enable in production.
	signerInProcess bool
	signerTimeout   time.Duration

	// WalletConnect v2 fields
	DataDir    string
	WCRelayURL string
	WCOnUpdate func(req *WCPaymentRequest)
	wcMu       sync.Mutex
	wcCancels  map[string]context.CancelFunc
}

// New creates a wallet Service.
func New(st *store.Store, sec *secrets.Box) *Service {
	s := &Service{
		st:           st,
		sec:          sec,
		httpClient:   &http.Client{Timeout: 20 * time.Second},
		pollInterval: 3 * time.Second,
		pollTimeout:  60 * time.Second,
		now:          time.Now,
	}
	s.migrateWC()
	return s
}

func (s *Service) db() *sql.DB { return s.st.DB() }

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Service) ts() string { return s.now().UTC().Format(time.RFC3339) }

// --- settings ---------------------------------------------------------------

func (s *Service) setting(key string) string {
	var v string
	_ = s.db().QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return strings.TrimSpace(v)
}

// secretSetting reads an *_enc setting and decrypts it; any failure means
// "not configured".
func (s *Service) secretSetting(key string) string {
	v := s.setting(key)
	if v == "" || s.sec == nil {
		return ""
	}
	plain, err := s.sec.DecryptString(v)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(plain)
}

// --- amount helpers ---------------------------------------------------------

// parseDecimal converts a non-negative decimal string to smallest units.
func parseDecimal(str string, decimals int) (*big.Int, error) {
	str = strings.TrimSpace(str)
	if str == "" {
		return nil, errors.New("amount is empty")
	}
	if strings.HasPrefix(str, "-") || strings.HasPrefix(str, "+") {
		return nil, fmt.Errorf("invalid amount %q", str)
	}
	parts := strings.Split(str, ".")
	if len(parts) > 2 {
		return nil, fmt.Errorf("invalid amount %q", str)
	}
	intPart := parts[0]
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
	}
	if intPart == "" && fracPart == "" {
		return nil, fmt.Errorf("invalid amount %q", str)
	}
	if len(fracPart) > decimals {
		// Reject precision that cannot be represented on-chain rather than
		// silently truncating money.
		if strings.TrimRight(fracPart[decimals:], "0") != "" {
			return nil, fmt.Errorf("amount %q has more than %d decimal places", str, decimals)
		}
		fracPart = fracPart[:decimals]
	}
	digits := intPart + fracPart + strings.Repeat("0", decimals-len(fracPart))
	for _, c := range digits {
		if c < '0' || c > '9' {
			return nil, fmt.Errorf("invalid amount %q", str)
		}
	}
	v, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, fmt.Errorf("invalid amount %q", str)
	}
	return v, nil
}

// formatUnits renders smallest units as a trimmed decimal string.
func formatUnits(v *big.Int, decimals int) string {
	if v == nil {
		return "0"
	}
	neg := v.Sign() < 0
	s := new(big.Int).Abs(v).String()
	if decimals > 0 {
		for len(s) <= decimals {
			s = "0" + s
		}
		intPart := s[:len(s)-decimals]
		fracPart := strings.TrimRight(s[len(s)-decimals:], "0")
		if fracPart != "" {
			s = intPart + "." + fracPart
		} else {
			s = intPart
		}
	}
	if neg {
		s = "-" + s
	}
	return s
}

// normalizeDecimal validates and canonicalizes a decimal string ("" stays "").
func normalizeDecimal(str string, decimals int) (string, error) {
	if strings.TrimSpace(str) == "" {
		return "", nil
	}
	v, err := parseDecimal(str, decimals)
	if err != nil {
		return "", err
	}
	return formatUnits(v, decimals), nil
}

func normalizeChain(chain string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(chain)) {
	case "tron", "trx", "trc20":
		return ChainTron, nil
	case "eth", "ethereum", "erc20":
		return ChainETH, nil
	default:
		return "", fmt.Errorf("unsupported chain %q (want tron or eth)", chain)
	}
}

func decimalsFor(chain, asset string) (int, error) {
	d, ok := assetDecimals[chain][strings.ToUpper(strings.TrimSpace(asset))]
	if !ok {
		return 0, fmt.Errorf("unsupported asset %q on chain %q", asset, chain)
	}
	return d, nil
}

// --- wallet CRUD ------------------------------------------------------------

// CreateWallet imports a private key, derives the address, and stores the
// key encrypted. The key itself is never returned.
func (s *Service) CreateWallet(label, chain, privKeyHex, limitSingle, limitDaily string) (*Wallet, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, errors.New("label is required")
	}
	chain, err := normalizeChain(chain)
	if err != nil {
		return nil, err
	}
	// Limits are denominated in the transferred asset's units; validate with
	// the finest precision we support so any asset amount can be compared.
	if limitSingle, err = normalizeDecimal(limitSingle, 18); err != nil {
		return nil, fmt.Errorf("limit_single: %w", err)
	}
	if limitDaily, err = normalizeDecimal(limitDaily, 18); err != nil {
		return nil, fmt.Errorf("limit_daily: %w", err)
	}

	// Import goes through the signer subprocess: it validates the key,
	// derives the address, and returns only the encrypted key. The main
	// process never derives from or encrypts the raw key itself (the key
	// string transits stdin to the child; it arrived via the admin API).
	resp, err := s.callSigner(context.Background(), &signerRequest{
		Op: "import", Chain: chain, PrivKeyHex: strings.TrimSpace(privKeyHex),
	})
	if err != nil {
		return nil, err
	}
	address, enc := resp.Address, resp.PrivKeyEnc

	var dup int
	_ = s.db().QueryRow(`SELECT COUNT(*) FROM wallets WHERE chain=? AND address=?`, chain, address).Scan(&dup)
	if dup > 0 {
		return nil, fmt.Errorf("wallet for %s address %s already exists", chain, address)
	}

	w := &Wallet{
		ID: newID(), Label: label, Chain: chain, Address: address,
		LimitSingle: limitSingle, LimitDaily: limitDaily, CreatedAt: s.ts(),
	}
	_, err = s.db().Exec(
		`INSERT INTO wallets(id,label,chain,address,privkey_enc,limit_single,limit_daily,created_at)
		 VALUES(?,?,?,?,?,?,?,?)`,
		w.ID, w.Label, w.Chain, w.Address, enc, w.LimitSingle, w.LimitDaily, w.CreatedAt)
	if err != nil {
		return nil, err
	}
	return w, nil
}

func parsePrivKey(privKeyHex string) ([]byte, error) {
	h := strings.TrimSpace(privKeyHex)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, errors.New("private key is not valid hex")
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("private key must be 32 bytes, got %d", len(b))
	}
	if new(big.Int).SetBytes(b).Sign() == 0 {
		return nil, errors.New("private key is zero")
	}
	return b, nil
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

const walletCols = `id,label,chain,address,limit_single,limit_daily,created_at`

func scanWallet(row interface{ Scan(...any) error }) (*Wallet, error) {
	var w Wallet
	err := row.Scan(&w.ID, &w.Label, &w.Chain, &w.Address, &w.LimitSingle, &w.LimitDaily, &w.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// ListWallets returns all wallets (no key material).
func (s *Service) ListWallets() ([]Wallet, error) {
	rows, err := s.db().Query(`SELECT ` + walletCols + ` FROM wallets ORDER BY created_at, label`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Wallet{}
	for rows.Next() {
		w, err := scanWallet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// GetWallet returns one wallet by id.
func (s *Service) GetWallet(id string) (*Wallet, error) {
	w, err := scanWallet(s.db().QueryRow(`SELECT `+walletCols+` FROM wallets WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("wallet %s not found", id)
	}
	return w, err
}

// DeleteWallet removes a wallet unless it has in-flight payment intents.
func (s *Service) DeleteWallet(id string) error {
	if _, err := s.GetWallet(id); err != nil {
		return err
	}
	var active int
	_ = s.db().QueryRow(
		`SELECT COUNT(*) FROM payment_intents WHERE wallet_id=? AND status IN ('proposed','approved','renting','broadcast')`,
		id).Scan(&active)
	if active > 0 {
		return fmt.Errorf("wallet %s has %d active payment intent(s); resolve them first", id, active)
	}
	_, err := s.db().Exec(`DELETE FROM wallets WHERE id=?`, id)
	return err
}

// walletPrivKeyEnc loads the encrypted key for the signer. Internal only.
func (s *Service) walletPrivKeyEnc(id string) (string, error) {
	var enc string
	err := s.db().QueryRow(`SELECT privkey_enc FROM wallets WHERE id=?`, id).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("wallet %s not found", id)
	}
	return enc, err
}

// Balances returns on-chain balances. Network failure is an error; no
// fabricated numbers are ever returned.
func (s *Service) Balances(ctx context.Context, id string) ([]Balance, error) {
	w, err := s.GetWallet(id)
	if err != nil {
		return nil, err
	}
	if w.Chain == ChainTron {
		return s.tronBalances(ctx, w.Address)
	}
	return s.ethBalances(ctx, w.Address)
}
