package wallet

// Signer subprocess isolation.
//
// The same binary doubles as a one-shot signer: `tgagent signer
// [--master-key-file <path>]` reads exactly one JSON request line from
// stdin, writes exactly one JSON response line to stdout, and exits.
// The main process never decrypts a wallet private key: importing a key
// (op=import, returns address + encrypted key) and every signature
// (op=sign_tron / op=sign_eth) happen inside the child, which loads the
// master key itself from TGAGENT_MASTER_KEY or a master.key file path,
// decrypts, signs, zeroes the key bytes, and exits.
//
// Signing ops additionally require an approval_token: an HMAC (key
// derived from the master key) minted by ApprovePayment and bound to
// intent id + wallet + chain + asset + recipient + amount + fee cap +
// expiry. The signer verifies the token and that the transaction it is
// asked to sign actually matches the token (TRON raw_data contents, ETH
// to/value/calldata), so a stray or replayed request cannot move funds
// to a different destination or amount. Missing/expired/mismatched
// tokens are refused.
//
// Honest scope: this is a process boundary, not a privilege boundary.
// Child and parent run as the same OS user from the same binary, and the
// parent still holds the master key for other duties (settings/session
// encryption, minting approval tokens). The isolation keeps decrypted
// wallet keys out of the long-lived main process memory and makes every
// signature go through one auditable, token-gated path; it does not
// protect against a fully compromised main process or host account.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"tgagent/internal/secrets"
)

// approvalTokenTTL bounds how long a minted token stays valid. It must
// cover energy rental waits before signing, so it is minutes, not seconds.
const approvalTokenTTL = 15 * time.Minute

// ethTxParams is the EIP-1559 transaction the signer is asked to build
// and sign. Big integers travel as decimal strings.
type ethTxParams struct {
	ChainID   int64  `json:"chain_id"`
	Nonce     uint64 `json:"nonce"`
	To        string `json:"to"`
	Value     string `json:"value"` // wei, decimal
	Gas       uint64 `json:"gas"`
	GasTipCap string `json:"gas_tip_cap"` // wei, decimal
	GasFeeCap string `json:"gas_fee_cap"` // wei, decimal
	Data      string `json:"data"`        // hex, may be empty
}

// signerRequest is one JSON line on the signer's stdin.
type signerRequest struct {
	Op string `json:"op"` // import | sign_tron | sign_eth

	// import
	Chain      string `json:"chain,omitempty"`
	PrivKeyHex string `json:"privkey_hex,omitempty"`

	// signing (token-bound intent fields; must match the token payload)
	WalletID      string `json:"wallet_id,omitempty"`
	WalletAddress string `json:"wallet_address,omitempty"`
	PrivKeyEnc    string `json:"privkey_enc,omitempty"`
	ApprovalToken string `json:"approval_token,omitempty"`
	IntentID      string `json:"intent_id,omitempty"`
	Asset         string `json:"asset,omitempty"`
	ToAddress     string `json:"to_address,omitempty"`
	Amount        string `json:"amount,omitempty"`       // decimal, asset units
	AmountUnits   string `json:"amount_units,omitempty"` // smallest units, decimal
	FeeCap        string `json:"fee_cap,omitempty"`      // decimal, fee asset units

	// sign_tron: the signer verifies raw_data against the token-bound
	// intent, then signs sha256(raw_data_hex) itself. It deliberately
	// does not accept a bare digest: a digest alone cannot be checked
	// against the approved recipient/amount.
	RawData    json.RawMessage `json:"raw_data,omitempty"`
	RawDataHex string          `json:"raw_data_hex,omitempty"`

	// sign_eth
	ETH *ethTxParams `json:"eth,omitempty"`
}

// signerResponse is one JSON line on the signer's stdout.
type signerResponse struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	Address    string `json:"address,omitempty"`     // import
	PrivKeyEnc string `json:"privkey_enc,omitempty"` // import
	Signature  string `json:"signature,omitempty"`   // sign_tron, hex
	RawTxHex   string `json:"raw_tx_hex,omitempty"`  // sign_eth
	TxHash     string `json:"tx_hash,omitempty"`     // sign_eth
}

// --- approval token -----------------------------------------------------------

type approvalPayload struct {
	IntentID    string `json:"intent_id"`
	WalletID    string `json:"wallet_id"`
	Chain       string `json:"chain"`
	Asset       string `json:"asset"`
	ToAddress   string `json:"to_address"`
	Amount      string `json:"amount"`
	AmountUnits string `json:"amount_units"`
	FeeCap      string `json:"fee_cap"`
	Exp         int64  `json:"exp"` // unix seconds
}

// approvalHMACKey derives the token-signing key from the (normalized)
// master key, so the raw master key is never used directly as an HMAC key.
func approvalHMACKey(masterKey []byte) []byte {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("tgagent/approval-token/v1"))
	return mac.Sum(nil)
}

func mintApprovalToken(masterKey []byte, p approvalPayload) (string, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, approvalHMACKey(masterKey))
	mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func verifyApprovalToken(masterKey []byte, token string, now time.Time) (*approvalPayload, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("signer: missing approval token; refusing to sign")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return nil, errors.New("signer: malformed approval token; refusing to sign")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("signer: malformed approval token; refusing to sign")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("signer: malformed approval token; refusing to sign")
	}
	mac := hmac.New(sha256.New, approvalHMACKey(masterKey))
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, errors.New("signer: approval token signature invalid; refusing to sign")
	}
	var p approvalPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, errors.New("signer: malformed approval token payload; refusing to sign")
	}
	if now.Unix() > p.Exp {
		return nil, errors.New("signer: approval token expired; refusing to sign")
	}
	return &p, nil
}

// mintTokenForIntent is called by ApprovePayment (main process) once the
// operator approval has claimed the intent.
func (s *Service) mintTokenForIntent(in *Intent, amountUnits *big.Int) (string, error) {
	if s.sec == nil {
		return "", errors.New("wallet: secrets box not configured")
	}
	return mintApprovalToken(s.sec.Key(), approvalPayload{
		IntentID:    in.ID,
		WalletID:    in.WalletID,
		Chain:       in.Chain,
		Asset:       in.Asset,
		ToAddress:   in.ToAddress,
		Amount:      in.Amount,
		AmountUnits: amountUnits.String(),
		FeeCap:      in.FeeCap,
		Exp:         s.now().Add(approvalTokenTTL).Unix(),
	})
}

// checkTokenMatchesRequest verifies the token and that every bound field
// equals what the request claims.
func checkTokenMatchesRequest(box *secrets.Box, req *signerRequest, chain string, now time.Time) (*approvalPayload, error) {
	p, err := verifyApprovalToken(box.Key(), req.ApprovalToken, now)
	if err != nil {
		return nil, err
	}
	mismatch := func(field string) error {
		return fmt.Errorf("signer: approval token %s does not match request; refusing to sign", field)
	}
	switch {
	case p.IntentID != req.IntentID:
		return nil, mismatch("intent_id")
	case p.WalletID != req.WalletID:
		return nil, mismatch("wallet_id")
	case p.Chain != chain:
		return nil, mismatch("chain")
	case p.Asset != req.Asset:
		return nil, mismatch("asset")
	case p.ToAddress != req.ToAddress:
		return nil, mismatch("to_address")
	case p.Amount != req.Amount:
		return nil, mismatch("amount")
	case p.AmountUnits != req.AmountUnits:
		return nil, mismatch("amount_units")
	case p.FeeCap != req.FeeCap:
		return nil, mismatch("fee_cap")
	}
	return p, nil
}

// --- signer core (runs in the child; also used by the in-process fallback) ---

// withDecryptedKey decrypts enc inside the signer, runs fn, zeroes the key.
func withDecryptedKey(box *secrets.Box, enc string, fn func(keyBytes []byte) error) error {
	plain, err := box.DecryptString(enc)
	if err != nil {
		return fmt.Errorf("decrypt private key: %w", err)
	}
	keyBytes, err := parsePrivKey(plain)
	if err != nil {
		return err
	}
	defer zero(keyBytes)
	return fn(keyBytes)
}

// handleSignerRequest executes one signer request. It is the entire
// signer: the subprocess entry point and the test-only in-process
// fallback both funnel through here, so protocol behavior is identical.
func handleSignerRequest(req *signerRequest, box *secrets.Box, now time.Time) signerResponse {
	fail := func(err error) signerResponse { return signerResponse{Error: err.Error()} }
	if box == nil {
		return fail(errors.New("signer: master key not loaded"))
	}
	switch req.Op {
	case "import":
		chain, err := normalizeChain(req.Chain)
		if err != nil {
			return fail(err)
		}
		keyBytes, err := parsePrivKey(req.PrivKeyHex)
		if err != nil {
			return fail(err)
		}
		defer zero(keyBytes)
		priv, err := crypto.ToECDSA(keyBytes)
		if err != nil {
			return fail(fmt.Errorf("invalid private key: %w", err))
		}
		address := crypto.PubkeyToAddress(priv.PublicKey).Hex()
		if chain == ChainTron {
			address = tronAddressFromPub(&priv.PublicKey)
		}
		enc, err := box.EncryptString(hex.EncodeToString(keyBytes))
		if err != nil {
			return fail(fmt.Errorf("encrypt private key: %w", err))
		}
		return signerResponse{OK: true, Address: address, PrivKeyEnc: enc}

	case "sign_tron":
		p, err := checkTokenMatchesRequest(box, req, ChainTron, now)
		if err != nil {
			return fail(err)
		}
		amountUnits, ok := new(big.Int).SetString(p.AmountUnits, 10)
		if !ok {
			return fail(errors.New("signer: bad amount_units in approval token"))
		}
		if len(req.RawData) == 0 || req.RawDataHex == "" {
			return fail(errors.New("signer: sign_tron requires raw_data and raw_data_hex"))
		}
		if err := verifyTronRawData(req.RawData, &Wallet{Address: req.WalletAddress},
			p.Asset, p.ToAddress, amountUnits); err != nil {
			return fail(fmt.Errorf("signer: refusing to sign: %w", err))
		}
		// Enforce the approved fee cap against raw_data.fee_limit when present.
		var rd struct {
			FeeLimit int64 `json:"fee_limit"`
		}
		if json.Unmarshal(req.RawData, &rd) == nil && rd.FeeLimit > 0 {
			capUnits, err := parseDecimal(p.FeeCap, 6)
			if err != nil {
				return fail(fmt.Errorf("signer: bad fee_cap in approval token: %w", err))
			}
			if big.NewInt(rd.FeeLimit).Cmp(capUnits) > 0 {
				return fail(fmt.Errorf("signer: raw_data fee_limit %d exceeds approved fee cap %s TRX; refusing to sign", rd.FeeLimit, p.FeeCap))
			}
		}
		raw, err := hex.DecodeString(req.RawDataHex)
		if err != nil {
			return fail(fmt.Errorf("signer: bad raw_data_hex: %w", err))
		}
		digest := sha256.Sum256(raw)
		var sigHex string
		err = withDecryptedKey(box, req.PrivKeyEnc, func(keyBytes []byte) error {
			priv, err := crypto.ToECDSA(keyBytes)
			if err != nil {
				return err
			}
			// The decrypted key must belong to the wallet the token names.
			if got := tronAddressFromPub(&priv.PublicKey); got != req.WalletAddress {
				return fmt.Errorf("signer: key address %s does not match wallet %s; refusing to sign", got, req.WalletAddress)
			}
			sig, err := crypto.Sign(digest[:], priv)
			if err != nil {
				return err
			}
			sig[64] += 27 // TRON uses v = 27/28
			sigHex = hex.EncodeToString(sig)
			return nil
		})
		if err != nil {
			return fail(err)
		}
		return signerResponse{OK: true, Signature: sigHex}

	case "sign_eth":
		p, err := checkTokenMatchesRequest(box, req, ChainETH, now)
		if err != nil {
			return fail(err)
		}
		if req.ETH == nil {
			return fail(errors.New("signer: sign_eth requires eth tx params"))
		}
		tx, err := buildVerifiedETHTx(p, req.ETH)
		if err != nil {
			return fail(err)
		}
		var rawHex, txHash string
		err = withDecryptedKey(box, req.PrivKeyEnc, func(keyBytes []byte) error {
			priv, err := crypto.ToECDSA(keyBytes)
			if err != nil {
				return err
			}
			if got := crypto.PubkeyToAddress(priv.PublicKey).Hex(); !strings.EqualFold(got, req.WalletAddress) {
				return fmt.Errorf("signer: key address %s does not match wallet %s; refusing to sign", got, req.WalletAddress)
			}
			signed, err := types.SignNewTx(priv, types.LatestSignerForChainID(tx.ChainID), tx)
			if err != nil {
				return err
			}
			raw, err := signed.MarshalBinary()
			if err != nil {
				return err
			}
			rawHex = "0x" + hex.EncodeToString(raw)
			txHash = signed.Hash().Hex()
			return nil
		})
		if err != nil {
			return fail(err)
		}
		return signerResponse{OK: true, RawTxHex: rawHex, TxHash: txHash}

	default:
		return fail(fmt.Errorf("signer: unknown op %q", req.Op))
	}
}

// buildVerifiedETHTx builds the EIP-1559 tx only if it exactly matches the
// token-bound intent (recipient, amount, asset contract, fee cap).
func buildVerifiedETHTx(p *approvalPayload, e *ethTxParams) (*types.DynamicFeeTx, error) {
	if e.ChainID != 1 {
		return nil, fmt.Errorf("signer: unsupported chain_id %d; refusing to sign", e.ChainID)
	}
	amountUnits, ok := new(big.Int).SetString(p.AmountUnits, 10)
	if !ok {
		return nil, errors.New("signer: bad amount_units in approval token")
	}
	parse := func(name, s string) (*big.Int, error) {
		v, ok := new(big.Int).SetString(strings.TrimSpace(s), 10)
		if !ok || v.Sign() < 0 {
			return nil, fmt.Errorf("signer: bad %s %q", name, s)
		}
		return v, nil
	}
	value, err := parse("value", e.Value)
	if err != nil {
		return nil, err
	}
	tip, err := parse("gas_tip_cap", e.GasTipCap)
	if err != nil {
		return nil, err
	}
	feeCapPerGas, err := parse("gas_fee_cap", e.GasFeeCap)
	if err != nil {
		return nil, err
	}
	data, err := hex.DecodeString(strings.TrimPrefix(e.Data, "0x"))
	if err != nil {
		return nil, fmt.Errorf("signer: bad data hex: %w", err)
	}
	// Worst-case fee must fit the approved fee cap.
	capWei, err := parseDecimal(p.FeeCap, 18)
	if err != nil {
		return nil, fmt.Errorf("signer: bad fee_cap in approval token: %w", err)
	}
	worst := new(big.Int).Mul(feeCapPerGas, new(big.Int).SetUint64(e.Gas))
	if worst.Cmp(capWei) > 0 {
		return nil, fmt.Errorf("signer: worst-case gas fee %s ETH exceeds approved fee cap %s ETH; refusing to sign",
			formatUnits(worst, 18), p.FeeCap)
	}

	to := common.HexToAddress(e.To)
	if contract, isToken := ethTokenContract(p.Asset); isToken {
		if !strings.EqualFold(e.To, contract) {
			return nil, fmt.Errorf("signer: tx to %s is not the %s contract; refusing to sign", e.To, p.Asset)
		}
		if value.Sign() != 0 {
			return nil, errors.New("signer: token transfer must carry zero ETH value; refusing to sign")
		}
		want := erc20TransferData(common.HexToAddress(p.ToAddress), amountUnits)
		if !bytes.Equal(data, want) {
			return nil, errors.New("signer: calldata does not match approved recipient/amount; refusing to sign")
		}
	} else if p.Asset == "ETH" {
		if !strings.EqualFold(e.To, p.ToAddress) {
			return nil, fmt.Errorf("signer: tx to %s does not match approved recipient %s; refusing to sign", e.To, p.ToAddress)
		}
		if value.Cmp(amountUnits) != 0 {
			return nil, errors.New("signer: tx value does not match approved amount; refusing to sign")
		}
		if len(data) != 0 {
			return nil, errors.New("signer: native ETH transfer must not carry calldata; refusing to sign")
		}
	} else {
		return nil, fmt.Errorf("signer: unsupported asset %q", p.Asset)
	}
	return &types.DynamicFeeTx{
		ChainID:   big.NewInt(e.ChainID),
		Nonce:     e.Nonce,
		GasTipCap: tip,
		GasFeeCap: feeCapPerGas,
		Gas:       e.Gas,
		To:        &to,
		Value:     value,
		Data:      data,
	}, nil
}

// --- master key loading (child side) ------------------------------------------

// masterKeyMaterial mirrors internal/config: a base64 32-byte
// TGAGENT_MASTER_KEY is used raw, anything else is a passphrase that
// secrets.NewBox hashes.
func masterKeyMaterial(v string) []byte {
	if raw, err := base64.StdEncoding.DecodeString(v); err == nil && len(raw) == 32 {
		return raw
	}
	return []byte(v)
}

// loadSignerBox loads the master key the same way the server does:
// TGAGENT_MASTER_KEY env first, then an explicit --master-key-file path,
// then $TGAGENT_DATA_DIR/master.key, then data/master.key.
func loadSignerBox(keyFile string) (*secrets.Box, error) {
	if v := os.Getenv("TGAGENT_MASTER_KEY"); v != "" {
		return secrets.NewBox(masterKeyMaterial(v))
	}
	candidates := []string{}
	if keyFile != "" {
		candidates = append(candidates, keyFile)
	}
	if dir := os.Getenv("TGAGENT_DATA_DIR"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "master.key"))
	}
	candidates = append(candidates, filepath.Join("data", "master.key"))
	var lastErr error
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(dec) != 32 {
			return nil, fmt.Errorf("signer: master key file %s is not base64 32-byte key", path)
		}
		return secrets.NewBox(dec)
	}
	return nil, fmt.Errorf("signer: master key not found (set TGAGENT_MASTER_KEY or pass --master-key-file): %v", lastErr)
}

// RunSigner is the signer subprocess body: args are what follows the
// "signer" subcommand. It reads one JSON request line, writes one JSON
// response line, and returns a process exit code.
func RunSigner(args []string, stdin io.Reader, stdout io.Writer) int {
	keyFile := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--master-key-file" && i+1 < len(args):
			keyFile = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--master-key-file="):
			keyFile = strings.TrimPrefix(args[i], "--master-key-file=")
		default:
			fmt.Fprintf(os.Stderr, "signer: unknown argument %q\n", args[i])
			return 2
		}
	}
	enc := json.NewEncoder(stdout)
	box, err := loadSignerBox(keyFile)
	if err != nil {
		_ = enc.Encode(signerResponse{Error: err.Error()})
		return 1
	}
	line, err := bufio.NewReader(io.LimitReader(stdin, 4<<20)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		_ = enc.Encode(signerResponse{Error: "signer: reading request: " + err.Error()})
		return 1
	}
	var req signerRequest
	if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
		_ = enc.Encode(signerResponse{Error: "signer: bad request json: " + err.Error()})
		return 1
	}
	resp := handleSignerRequest(&req, box, time.Now())
	_ = enc.Encode(resp)
	if !resp.OK {
		return 1
	}
	return 0
}

// RunSignerCommand is the entry point main wires up for the "signer"
// subcommand:
//
//	if len(os.Args) > 1 && os.Args[1] == "signer" {
//		os.Exit(wallet.RunSignerCommand())
//	}
func RunSignerCommand() int {
	return RunSigner(os.Args[2:], os.Stdin, os.Stdout)
}

// --- parent side: spawn the signer --------------------------------------------

// resolveMasterKeyPath finds the master.key file to hand the child, or ""
// when the child can use TGAGENT_MASTER_KEY from the inherited env (or
// its own default search). The key itself is never passed via argv.
func (s *Service) resolveMasterKeyPath() string {
	if s.SignerMasterKeyPath != "" {
		return s.SignerMasterKeyPath
	}
	if os.Getenv("TGAGENT_MASTER_KEY") != "" {
		return ""
	}
	candidates := []string{}
	if dir := os.Getenv("TGAGENT_DATA_DIR"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "master.key"))
	}
	candidates = append(candidates, filepath.Join("data", "master.key"))
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}

// callSigner runs one signer request, by default in a child process
// (os.Executable + "signer"). signerInProcess is a test-only fallback
// that runs the identical handler in-process; production code must not
// enable it.
func (s *Service) callSigner(ctx context.Context, req *signerRequest) (*signerResponse, error) {
	if s.signerInProcess {
		resp := handleSignerRequest(req, s.sec, s.now())
		if !resp.OK {
			return nil, errors.New(resp.Error)
		}
		return &resp, nil
	}
	exe := s.SignerExecutable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("signer: locate executable: %w", err)
		}
	}
	args := s.signerArgs
	if args == nil {
		args = []string{"signer"}
		if path := s.resolveMasterKeyPath(); path != "" {
			args = append(args, "--master-key-file", path)
		}
	}
	timeout := s.signerTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdin = bytes.NewReader(append(body, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	// The signer prints exactly one JSON line; scan for it so stray
	// output cannot corrupt parsing.
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var resp signerResponse
		if json.Unmarshal([]byte(line), &resp) != nil {
			continue
		}
		if !resp.OK {
			if resp.Error == "" {
				resp.Error = "signer failed"
			}
			return nil, errors.New(resp.Error)
		}
		return &resp, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("signer subprocess timed out after %s (is the signer subcommand wired in main?)", timeout)
	}
	detail := strings.TrimSpace(stderr.String())
	if detail != "" {
		detail = ": " + truncate(detail, 300)
	}
	return nil, fmt.Errorf("signer subprocess failed (%v)%s", runErr, detail)
}
