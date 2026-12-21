package wallet

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// --- TRON addresses (base58check, 0x41 prefix) -------------------------------

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func base58Encode(b []byte) string {
	// Leading zero bytes become '1's.
	zeros := 0
	for zeros < len(b) && b[zeros] == 0 {
		zeros++
	}
	n := new(big.Int).SetBytes(b)
	base := big.NewInt(58)
	mod := new(big.Int)
	var rev []byte
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		rev = append(rev, base58Alphabet[mod.Int64()])
	}
	out := make([]byte, 0, zeros+len(rev))
	for i := 0; i < zeros; i++ {
		out = append(out, '1')
	}
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return string(out)
}

func base58Decode(s string) ([]byte, error) {
	n := big.NewInt(0)
	base := big.NewInt(58)
	for _, c := range s {
		idx := strings.IndexRune(base58Alphabet, c)
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", c)
		}
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(idx)))
	}
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	body := n.Bytes()
	out := make([]byte, zeros+len(body))
	copy(out[zeros:], body)
	return out, nil
}

// tronAddressBytes returns the 21-byte 0x41-prefixed address payload.
func tronAddressBytes(pub *ecdsa.PublicKey) []byte {
	eth := crypto.PubkeyToAddress(*pub)
	return append([]byte{0x41}, eth.Bytes()...)
}

func tronAddressFromPub(pub *ecdsa.PublicKey) string {
	return tronBase58(tronAddressBytes(pub))
}

func tronBase58(payload []byte) string {
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	full := append(append([]byte{}, payload...), h2[:4]...)
	return base58Encode(full)
}

// parseTronAddress validates a base58 T... address and returns its
// 21-byte payload. Hex (41...) addresses are also accepted.
func parseTronAddress(addr string) ([]byte, error) {
	addr = strings.TrimSpace(addr)
	if strings.HasPrefix(addr, "41") && len(addr) == 42 {
		b, err := hex.DecodeString(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid TRON address %q", addr)
		}
		return b, nil
	}
	raw, err := base58Decode(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid TRON address %q: %w", addr, err)
	}
	if len(raw) != 25 {
		return nil, fmt.Errorf("invalid TRON address %q: decoded length %d", addr, len(raw))
	}
	payload, check := raw[:21], raw[21:]
	if payload[0] != 0x41 {
		return nil, fmt.Errorf("invalid TRON address %q: bad prefix", addr)
	}
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	if !bytes.Equal(check, h2[:4]) {
		return nil, fmt.Errorf("invalid TRON address %q: checksum mismatch", addr)
	}
	return payload, nil
}

func validTronAddress(addr string) bool {
	_, err := parseTronAddress(addr)
	return err == nil
}

// --- TronGrid client ----------------------------------------------------------

func (s *Service) tronGridBase() string {
	if s.tronGridURL != "" {
		return strings.TrimRight(s.tronGridURL, "/")
	}
	return defaultTronGridURL
}

// tronPost POSTs JSON to a TronGrid wallet endpoint and decodes the reply.
func (s *Service) tronPost(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tronGridBase()+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := s.secretSetting("tron_grid_api_key_enc"); key != "" {
		req.Header.Set("TRON-PRO-API-KEY", key)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("trongrid %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("trongrid %s: HTTP %d: %s", path, resp.StatusCode, truncate(string(data), 300))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("trongrid %s: decode: %w", path, err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// tronAccount is the subset of getaccount we need.
type tronAccount struct {
	Balance int64 `json:"balance"` // sun; absent for unactivated accounts
}

// tronResource is the subset of getaccountresource we need.
type tronResource struct {
	FreeNetLimit     int64 `json:"freeNetLimit"`
	FreeNetUsed      int64 `json:"freeNetUsed"`
	NetLimit         int64 `json:"NetLimit"`
	NetUsed          int64 `json:"NetUsed"`
	EnergyLimit      int64 `json:"EnergyLimit"`
	EnergyUsed       int64 `json:"EnergyUsed"`
	TotalEnergyLimit int64 `json:"TotalEnergyLimit"`
}

func (r *tronResource) energyAvailable() int64 {
	avail := r.EnergyLimit - r.EnergyUsed
	if avail < 0 {
		return 0
	}
	return avail
}

func (r *tronResource) bandwidthAvailable() int64 {
	avail := (r.FreeNetLimit - r.FreeNetUsed) + (r.NetLimit - r.NetUsed)
	if avail < 0 {
		return 0
	}
	return avail
}

func (s *Service) tronGetAccount(ctx context.Context, address string) (*tronAccount, error) {
	var acct tronAccount
	err := s.tronPost(ctx, "/wallet/getaccount", map[string]any{"address": address, "visible": true}, &acct)
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

func (s *Service) tronGetResource(ctx context.Context, address string) (*tronResource, error) {
	var res tronResource
	err := s.tronPost(ctx, "/wallet/getaccountresource", map[string]any{"address": address, "visible": true}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// tronTRC20Balance reads balanceOf(address) via triggerconstantcontract.
func (s *Service) tronTRC20Balance(ctx context.Context, contract, address string) (*big.Int, error) {
	payload, err := parseTronAddress(address)
	if err != nil {
		return nil, err
	}
	contractPayload, err := parseTronAddress(contract)
	if err != nil {
		return nil, err
	}
	param := make([]byte, 32)
	copy(param[12:], payload[1:]) // 20-byte account, left-padded
	var resp struct {
		Result struct {
			Result bool   `json:"result"`
			Code   string `json:"code"`
		} `json:"result"`
		ConstantResult []string `json:"constant_result"`
	}
	err = s.tronPost(ctx, "/wallet/triggerconstantcontract", map[string]any{
		"owner_address":     hex.EncodeToString(payload),
		"contract_address":  hex.EncodeToString(contractPayload),
		"function_selector": "balanceOf(address)",
		"parameter":         hex.EncodeToString(param),
		"visible":           false,
	}, &resp)
	if err != nil {
		return nil, err
	}
	if len(resp.ConstantResult) == 0 {
		return nil, errors.New("trongrid triggerconstantcontract: empty constant_result")
	}
	v, ok := new(big.Int).SetString(resp.ConstantResult[0], 16)
	if !ok {
		return nil, fmt.Errorf("trongrid: bad balance value %q", resp.ConstantResult[0])
	}
	return v, nil
}

func (s *Service) tronBalances(ctx context.Context, address string) ([]Balance, error) {
	acct, err := s.tronGetAccount(ctx, address)
	if err != nil {
		return nil, err
	}
	usdt, err := s.tronTRC20Balance(ctx, tronUSDTContract, address)
	if err != nil {
		return nil, err
	}
	return []Balance{
		{Asset: "TRX", Amount: formatUnits(big.NewInt(acct.Balance), 6)},
		{Asset: "USDT", Amount: formatUnits(usdt, 6)},
	}, nil
}

// tronEnergyNeeded decides 65k vs 131k from the recipient's USDT balance:
// an address that never held USDT costs roughly double.
func (s *Service) tronEnergyNeeded(ctx context.Context, toAddress string) (int, error) {
	bal, err := s.tronTRC20Balance(ctx, tronUSDTContract, toAddress)
	if err != nil {
		return 0, err
	}
	if bal.Sign() > 0 {
		return energyUSDTExisting, nil
	}
	return energyUSDTNew, nil
}

// feePlan is the cheapest way to cover a TRON USDT transfer's energy.
type feePlan struct {
	energyNeeded int
	shortfall    int            // energy still missing after existing resources
	burnTRX      string         // cost of burning TRX for the shortfall
	bestTRX      string         // cheapest option overall (0 if existing energy covers)
	provider     EnergyProvider // nil => burn (or no fee)
	rentEnergy   int
}

// planTronUSDTFee compares existing energy, provider rental quotes and
// burning TRX, returning the cheapest.
func (s *Service) planTronUSDTFee(ctx context.Context, fromAddress, toAddress string) (*feePlan, error) {
	needed, err := s.tronEnergyNeeded(ctx, toAddress)
	if err != nil {
		return nil, err
	}
	res, err := s.tronGetResource(ctx, fromAddress)
	if err != nil {
		return nil, err
	}
	plan := &feePlan{energyNeeded: needed}
	if avail := res.energyAvailable(); avail < int64(needed) {
		plan.shortfall = needed - int(avail)
	}
	burnSun := int64(plan.shortfall) * burnSunPerEnergy
	plan.burnTRX = formatUnits(big.NewInt(burnSun), 6)
	plan.bestTRX = plan.burnTRX
	if plan.shortfall == 0 {
		plan.bestTRX = "0"
		return plan, nil
	}
	// Rental minimums (TronSave requires >64000) make renting at least 65k.
	rent := plan.shortfall
	if rent < energyUSDTExisting {
		rent = energyUSDTExisting
	}
	plan.rentEnergy = rent
	best, _ := parseDecimal(plan.bestTRX, 6)
	for _, p := range s.energyProviders() {
		quote, err := p.Quote(ctx, fromAddress, rent)
		if err != nil {
			continue // provider unavailable; burning remains an option
		}
		q, err := parseDecimal(quote, 6)
		if err != nil {
			continue
		}
		if q.Cmp(best) < 0 {
			best = q
			plan.bestTRX = formatUnits(q, 6)
			plan.provider = p
		}
	}
	return plan, nil
}

// estimateTronFee returns (estimate, cap) in TRX for a proposed payment.
func (s *Service) estimateTronFee(ctx context.Context, w *Wallet, asset, toAddress string) (string, string, error) {
	switch asset {
	case "TRX":
		res, err := s.tronGetResource(ctx, w.Address)
		if err != nil {
			return "", "", err
		}
		// A TRX transfer is ~270 bandwidth; free bandwidth usually covers it.
		est := "0"
		if res.bandwidthAvailable() < 300 {
			est = "0.27" // 270 bytes * 1000 sun
		}
		return est, feeCap(est, "0.5"), nil
	case "USDT":
		plan, err := s.planTronUSDTFee(ctx, w.Address, toAddress)
		if err != nil {
			return "", "", err
		}
		return plan.bestTRX, feeCap(plan.bestTRX, "0.5"), nil
	default:
		return "", "", fmt.Errorf("unsupported asset %q on tron", asset)
	}
}

// feeCap is estimate*1.5 with a floor so a zero estimate still leaves room
// for the transaction's fee_limit / bandwidth burn.
func feeCap(estimate, floor string) string {
	est, err := parseDecimal(estimate, 18)
	if err != nil {
		est = big.NewInt(0)
	}
	cap := new(big.Int).Mul(est, big.NewInt(3))
	cap.Div(cap, big.NewInt(2))
	if f, err := parseDecimal(floor, 18); err == nil && cap.Cmp(f) < 0 {
		cap = f
	}
	return formatUnits(cap, 18)
}

// --- TRON transaction build / sign / broadcast -------------------------------

type tronTx struct {
	TxID       string          `json:"txID"`
	RawData    json.RawMessage `json:"raw_data"`
	RawDataHex string          `json:"raw_data_hex"`
	Signature  []string        `json:"signature,omitempty"`
}

// verifyTronRawData locally checks that the node-built transaction really
// does what the intent says before we sign it. The node is not trusted.
func verifyTronRawData(raw json.RawMessage, w *Wallet, asset, toAddress string, amountUnits *big.Int) error {
	var rd struct {
		Contract []struct {
			Type      string `json:"type"`
			Parameter struct {
				Value struct {
					OwnerAddress    string `json:"owner_address"`
					ToAddress       string `json:"to_address"`
					ContractAddress string `json:"contract_address"`
					Amount          int64  `json:"amount"`
					Data            string `json:"data"`
				} `json:"value"`
			} `json:"parameter"`
		} `json:"contract"`
	}
	if err := json.Unmarshal(raw, &rd); err != nil {
		return fmt.Errorf("parse raw_data: %w", err)
	}
	if len(rd.Contract) != 1 {
		return fmt.Errorf("raw_data has %d contracts, want 1", len(rd.Contract))
	}
	v := rd.Contract[0].Parameter.Value
	ownerPayload, err := parseTronAddress(w.Address)
	if err != nil {
		return err
	}
	if !strings.EqualFold(v.OwnerAddress, hex.EncodeToString(ownerPayload)) {
		return fmt.Errorf("raw_data owner %s does not match wallet %s", v.OwnerAddress, w.Address)
	}
	toPayload, err := parseTronAddress(toAddress)
	if err != nil {
		return err
	}
	switch asset {
	case "TRX":
		if rd.Contract[0].Type != "TransferContract" {
			return fmt.Errorf("raw_data contract type %s, want TransferContract", rd.Contract[0].Type)
		}
		if !strings.EqualFold(v.ToAddress, hex.EncodeToString(toPayload)) {
			return fmt.Errorf("raw_data to_address %s does not match intent %s", v.ToAddress, toAddress)
		}
		if !amountUnits.IsInt64() || v.Amount != amountUnits.Int64() {
			return fmt.Errorf("raw_data amount %d does not match intent %s", v.Amount, amountUnits)
		}
	case "USDT":
		if rd.Contract[0].Type != "TriggerSmartContract" {
			return fmt.Errorf("raw_data contract type %s, want TriggerSmartContract", rd.Contract[0].Type)
		}
		contractPayload, _ := parseTronAddress(tronUSDTContract)
		if !strings.EqualFold(v.ContractAddress, hex.EncodeToString(contractPayload)) {
			return fmt.Errorf("raw_data contract %s is not USDT", v.ContractAddress)
		}
		wantData := tronTransferData(toPayload, amountUnits)
		if !strings.EqualFold(v.Data, wantData) {
			return fmt.Errorf("raw_data call data does not match intent transfer")
		}
	default:
		return fmt.Errorf("unsupported asset %q", asset)
	}
	return nil
}

// tronTransferData ABI-encodes transfer(address,uint256) calldata (hex).
func tronTransferData(toPayload []byte, amountUnits *big.Int) string {
	selector := crypto.Keccak256([]byte("transfer(address,uint256)"))[:4]
	addrWord := make([]byte, 32)
	copy(addrWord[12:], toPayload[1:])
	amtWord := make([]byte, 32)
	amountUnits.FillBytes(amtWord)
	return hex.EncodeToString(append(append(append([]byte{}, selector...), addrWord...), amtWord...))
}

func (s *Service) tronBroadcast(ctx context.Context, tx *tronTx) error {
	var resp struct {
		Result  bool   `json:"result"`
		Code    string `json:"code"`
		Message string `json:"message"`
		TxID    string `json:"txid"`
	}
	body := map[string]any{
		"txID":         tx.TxID,
		"raw_data":     tx.RawData,
		"raw_data_hex": tx.RawDataHex,
		"signature":    tx.Signature,
	}
	if err := s.tronPost(ctx, "/wallet/broadcasttransaction", body, &resp); err != nil {
		return err
	}
	if !resp.Result {
		msg := resp.Message
		if decoded, err := hex.DecodeString(msg); err == nil && len(decoded) > 0 {
			msg = string(decoded)
		}
		return fmt.Errorf("broadcast rejected (%s): %s", resp.Code, msg)
	}
	return nil
}

// tronWaitReceipt polls gettransactioninfobyid until confirmed/failed or
// timeout. Returns ("confirmed"|"failed"|"", detail).
func (s *Service) tronWaitReceipt(ctx context.Context, txID string) (string, string) {
	deadline := time.Now().Add(s.pollTimeout)
	for {
		var info struct {
			ID      string `json:"id"`
			Receipt struct {
				Result string `json:"result"`
			} `json:"receipt"`
			Result string `json:"result"` // "FAILED" for TRX transfers that failed
		}
		err := s.tronPost(ctx, "/wallet/gettransactioninfobyid", map[string]any{"value": txID}, &info)
		if err == nil && info.ID != "" {
			switch {
			case info.Receipt.Result == "SUCCESS":
				return "confirmed", ""
			case info.Receipt.Result != "":
				return "failed", "receipt result " + info.Receipt.Result
			case info.Result == "FAILED":
				return "failed", "transaction failed on-chain"
			default:
				return "confirmed", "" // mined, no failure marker (plain TRX transfer)
			}
		}
		if time.Now().After(deadline) {
			return "", "receipt not seen within poll timeout"
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err().Error()
		case <-time.After(s.pollInterval):
		}
	}
}

// tronWaitEnergy polls until energyAvailable >= needed or timeout.
func (s *Service) tronWaitEnergy(ctx context.Context, address string, needed int) error {
	deadline := time.Now().Add(s.pollTimeout)
	for {
		res, err := s.tronGetResource(ctx, address)
		if err == nil && res.energyAvailable() >= int64(needed) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("energy did not arrive within %s", s.pollTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollInterval):
		}
	}
}

// executeTronPayment runs the approved TRON payment: rent energy if that is
// the cheapest option within the fee cap, build, verify, sign, broadcast,
// and wait for the receipt. updateStatus records state transitions.
func (s *Service) executeTronPayment(ctx context.Context, in *Intent, w *Wallet, amountUnits *big.Int, approvalToken string, updateStatus func(status, txHash, errText string)) error {
	capUnits, err := parseDecimal(in.FeeCap, 6)
	if err != nil {
		return fmt.Errorf("bad fee_cap %q", in.FeeCap)
	}

	if in.Asset == "USDT" {
		plan, err := s.planTronUSDTFee(ctx, w.Address, in.ToAddress)
		if err != nil {
			return err
		}
		if plan.shortfall > 0 && plan.provider != nil {
			bestUnits, _ := parseDecimal(plan.bestTRX, 6)
			if bestUnits.Cmp(capUnits) <= 0 {
				updateStatus("renting", "", "")
				_, rentErr := plan.provider.Rent(ctx, w.Address, plan.rentEnergy, in.FeeCap)
				if rentErr == nil {
					rentErr = s.tronWaitEnergy(ctx, w.Address, plan.energyNeeded)
				}
				if rentErr != nil {
					// Degrade to burning TRX, but only within the approved cap.
					burnUnits, _ := parseDecimal(plan.burnTRX, 6)
					if burnUnits.Cmp(capUnits) > 0 {
						return fmt.Errorf("energy rental failed (%v) and burn cost %s TRX exceeds fee cap %s TRX", rentErr, plan.burnTRX, in.FeeCap)
					}
				}
			}
		} else if plan.shortfall > 0 {
			burnUnits, _ := parseDecimal(plan.burnTRX, 6)
			if burnUnits.Cmp(capUnits) > 0 {
				return fmt.Errorf("burn cost %s TRX exceeds fee cap %s TRX", plan.burnTRX, in.FeeCap)
			}
		}
	}

	// Build the transaction via TronGrid.
	var tx tronTx
	ownerPayload, _ := parseTronAddress(w.Address)
	toPayload, _ := parseTronAddress(in.ToAddress)
	if in.Asset == "TRX" {
		if !amountUnits.IsInt64() {
			return errors.New("TRX amount too large")
		}
		err = s.tronPost(ctx, "/wallet/createtransaction", map[string]any{
			"owner_address": hex.EncodeToString(ownerPayload),
			"to_address":    hex.EncodeToString(toPayload),
			"amount":        amountUnits.Int64(),
			"visible":       false,
		}, &tx)
	} else {
		contractPayload, _ := parseTronAddress(tronUSDTContract)
		param := make([]byte, 64)
		copy(param[12:32], toPayload[1:])
		amountUnits.FillBytes(param[32:])
		var resp struct {
			Result struct {
				Result bool   `json:"result"`
				Code   string `json:"code"`
			} `json:"result"`
			Transaction tronTx `json:"transaction"`
			Error       string `json:"Error"`
		}
		err = s.tronPost(ctx, "/wallet/triggersmartcontract", map[string]any{
			"owner_address":     hex.EncodeToString(ownerPayload),
			"contract_address":  hex.EncodeToString(contractPayload),
			"function_selector": "transfer(address,uint256)",
			"parameter":         hex.EncodeToString(param),
			"fee_limit":         capUnits.Int64(),
			"call_value":        0,
			"visible":           false,
		}, &resp)
		if err == nil {
			if resp.Error != "" {
				return fmt.Errorf("triggersmartcontract: %s", resp.Error)
			}
			if !resp.Result.Result {
				return fmt.Errorf("triggersmartcontract rejected (%s)", resp.Result.Code)
			}
			tx = resp.Transaction
		}
	}
	if err != nil {
		return err
	}
	if tx.TxID == "" || tx.RawDataHex == "" {
		return errors.New("trongrid returned an incomplete transaction")
	}
	if err := verifyTronRawData(tx.RawData, w, in.Asset, in.ToAddress, amountUnits); err != nil {
		return fmt.Errorf("refusing to sign: %w", err)
	}

	enc, err := s.walletPrivKeyEnc(w.ID)
	if err != nil {
		return err
	}
	// Signing happens in the signer subprocess, which re-verifies
	// raw_data against the approval token before signing its digest.
	resp, err := s.callSigner(ctx, &signerRequest{
		Op: "sign_tron", WalletID: w.ID, WalletAddress: w.Address,
		PrivKeyEnc: enc, ApprovalToken: approvalToken,
		IntentID: in.ID, Asset: in.Asset, ToAddress: in.ToAddress,
		Amount: in.Amount, AmountUnits: amountUnits.String(), FeeCap: in.FeeCap,
		RawData: tx.RawData, RawDataHex: tx.RawDataHex,
	})
	if err != nil {
		return err
	}
	tx.Signature = []string{resp.Signature}
	if err := s.tronBroadcast(ctx, &tx); err != nil {
		return err
	}
	updateStatus("broadcast", tx.TxID, "")
	in.TxHash = tx.TxID

	status, detail := s.tronWaitReceipt(ctx, tx.TxID)
	switch status {
	case "confirmed":
		updateStatus("confirmed", tx.TxID, "")
		in.Status = "confirmed"
	case "failed":
		updateStatus("failed", tx.TxID, detail)
		in.Status = "failed"
		in.Error = detail
	default:
		// Still broadcast; leave status for later reconciliation.
		in.Status = "broadcast"
		in.Error = detail
	}
	return nil
}
