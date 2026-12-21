package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func (s *Service) ethRPCBase() string {
	if s.ethRPCURL != "" {
		return s.ethRPCURL
	}
	if v := s.setting("eth_rpc_url"); v != "" {
		return v
	}
	return defaultETHRPCURL
}

// ethCall performs one JSON-RPC call and decodes result into out.
func (s *Service) ethCall(ctx context.Context, method string, params []any, out any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.ethRPCBase(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("eth rpc %s: %w", method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("eth rpc %s: HTTP %d: %s", method, resp.StatusCode, truncate(string(data), 300))
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("eth rpc %s: decode: %w", method, err)
	}
	if envelope.Error != nil {
		return fmt.Errorf("eth rpc %s: %s", method, envelope.Error.Message)
	}
	if out != nil {
		if err := json.Unmarshal(envelope.Result, out); err != nil {
			return fmt.Errorf("eth rpc %s: decode result: %w", method, err)
		}
	}
	return nil
}

func parseHexBig(s string) (*big.Int, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	if s == "" {
		return big.NewInt(0), nil
	}
	v, ok := new(big.Int).SetString(s, 16)
	if !ok {
		return nil, fmt.Errorf("bad hex quantity %q", s)
	}
	return v, nil
}

func hexQuantity(v *big.Int) string { return "0x" + v.Text(16) }

func erc20BalanceData(addr common.Address) string {
	selector := crypto.Keccak256([]byte("balanceOf(address)"))[:4]
	word := make([]byte, 32)
	copy(word[12:], addr.Bytes())
	return "0x" + hex.EncodeToString(append(append([]byte{}, selector...), word...))
}

func erc20TransferData(to common.Address, amount *big.Int) []byte {
	selector := crypto.Keccak256([]byte("transfer(address,uint256)"))[:4]
	addrWord := make([]byte, 32)
	copy(addrWord[12:], to.Bytes())
	amtWord := make([]byte, 32)
	amount.FillBytes(amtWord)
	return append(append(append([]byte{}, selector...), addrWord...), amtWord...)
}

func ethTokenContract(asset string) (string, bool) {
	switch asset {
	case "USDT":
		return ethUSDTContract, true
	case "USDC":
		return ethUSDCContract, true
	}
	return "", false
}

func (s *Service) ethBalances(ctx context.Context, address string) ([]Balance, error) {
	var balHex string
	if err := s.ethCall(ctx, "eth_getBalance", []any{address, "latest"}, &balHex); err != nil {
		return nil, err
	}
	wei, err := parseHexBig(balHex)
	if err != nil {
		return nil, err
	}
	out := []Balance{{Asset: "ETH", Amount: formatUnits(wei, 18)}}
	for _, asset := range []string{"USDT", "USDC"} {
		contract, _ := ethTokenContract(asset)
		var res string
		err := s.ethCall(ctx, "eth_call", []any{
			map[string]any{"to": contract, "data": erc20BalanceData(common.HexToAddress(address))},
			"latest",
		}, &res)
		if err != nil {
			return nil, err
		}
		v, err := parseHexBig(res)
		if err != nil {
			return nil, err
		}
		out = append(out, Balance{Asset: asset, Amount: formatUnits(v, 6)})
	}
	return out, nil
}

// ethGasParams returns (baseFee, tip) in wei. Tip falls back to 1.5 gwei
// when the node does not support eth_maxPriorityFeePerGas.
func (s *Service) ethGasParams(ctx context.Context) (baseFee, tip *big.Int, err error) {
	var block struct {
		BaseFeePerGas string `json:"baseFeePerGas"`
	}
	if err := s.ethCall(ctx, "eth_getBlockByNumber", []any{"latest", false}, &block); err != nil {
		return nil, nil, err
	}
	baseFee, err = parseHexBig(block.BaseFeePerGas)
	if err != nil {
		return nil, nil, err
	}
	tip = big.NewInt(1_500_000_000)
	var tipHex string
	if err := s.ethCall(ctx, "eth_maxPriorityFeePerGas", []any{}, &tipHex); err == nil {
		if v, err := parseHexBig(tipHex); err == nil && v.Sign() > 0 {
			tip = v
		}
	}
	return baseFee, tip, nil
}

// estimateETHFee returns (estimate, cap, gasLimit) with fee in ETH.
func (s *Service) estimateETHFee(ctx context.Context, w *Wallet, asset, toAddress string, amountUnits *big.Int) (string, string, uint64, error) {
	gasLimit := uint64(21000)
	if contract, isToken := ethTokenContract(asset); isToken {
		gasLimit = 65000
		call := map[string]any{
			"from": w.Address, "to": contract,
			"data": "0x" + hex.EncodeToString(erc20TransferData(common.HexToAddress(toAddress), amountUnits)),
		}
		var gasHex string
		if err := s.ethCall(ctx, "eth_estimateGas", []any{call}, &gasHex); err == nil {
			if v, err := parseHexBig(gasHex); err == nil && v.Sign() > 0 {
				// 20% headroom over the estimate.
				gasLimit = new(big.Int).Div(new(big.Int).Mul(v, big.NewInt(12)), big.NewInt(10)).Uint64()
			}
		}
	}
	baseFee, tip, err := s.ethGasParams(ctx)
	if err != nil {
		return "", "", 0, err
	}
	perGas := new(big.Int).Add(baseFee, tip)
	feeWei := new(big.Int).Mul(perGas, new(big.Int).SetUint64(gasLimit))
	est := formatUnits(feeWei, 18)
	// The cap must also cover the EIP-1559 worst case actually signed
	// (maxFee = 2*baseFee + tip), otherwise approval would routinely fail
	// its own cap check when baseFee >> tip.
	worstWei := new(big.Int).Mul(
		new(big.Int).Add(new(big.Int).Mul(baseFee, big.NewInt(2)), tip),
		new(big.Int).SetUint64(gasLimit))
	capStr := feeCap(est, "0.0001")
	if capWei, err := parseDecimal(capStr, 18); err == nil && capWei.Cmp(worstWei) < 0 {
		capStr = formatUnits(worstWei, 18)
	}
	return est, capStr, gasLimit, nil
}

// executeETHPayment signs an EIP-1559 transaction inside the signer,
// broadcasts it, and waits for the receipt.
func (s *Service) executeETHPayment(ctx context.Context, in *Intent, w *Wallet, amountUnits *big.Int, approvalToken string, updateStatus func(status, txHash, errText string)) error {
	_, _, gasLimit, err := s.estimateETHFee(ctx, w, in.Asset, in.ToAddress, amountUnits)
	if err != nil {
		return err
	}
	baseFee, tip, err := s.ethGasParams(ctx)
	if err != nil {
		return err
	}
	// maxFee = 2*baseFee + tip (standard headroom for base-fee spikes).
	maxFee := new(big.Int).Add(new(big.Int).Mul(baseFee, big.NewInt(2)), tip)
	capWei, err := parseDecimal(in.FeeCap, 18)
	if err != nil {
		return fmt.Errorf("bad fee_cap %q", in.FeeCap)
	}
	worst := new(big.Int).Mul(maxFee, new(big.Int).SetUint64(gasLimit))
	if worst.Cmp(capWei) > 0 {
		return fmt.Errorf("worst-case gas fee %s ETH exceeds fee cap %s ETH", formatUnits(worst, 18), in.FeeCap)
	}

	var nonceHex string
	if err := s.ethCall(ctx, "eth_getTransactionCount", []any{w.Address, "pending"}, &nonceHex); err != nil {
		return err
	}
	nonceBig, err := parseHexBig(nonceHex)
	if err != nil {
		return err
	}

	to := common.HexToAddress(in.ToAddress)
	params := &ethTxParams{
		ChainID:   1,
		Nonce:     nonceBig.Uint64(),
		GasTipCap: tip.String(),
		GasFeeCap: maxFee.String(),
		Gas:       gasLimit,
	}
	if contract, isToken := ethTokenContract(in.Asset); isToken {
		params.To = contract
		params.Value = "0"
		params.Data = hex.EncodeToString(erc20TransferData(to, amountUnits))
	} else {
		params.To = in.ToAddress
		params.Value = amountUnits.String()
	}

	enc, err := s.walletPrivKeyEnc(w.ID)
	if err != nil {
		return err
	}
	// Signing happens in the signer subprocess, which verifies the tx
	// fields against the approval token before signing.
	resp, err := s.callSigner(ctx, &signerRequest{
		Op: "sign_eth", WalletID: w.ID, WalletAddress: w.Address,
		PrivKeyEnc: enc, ApprovalToken: approvalToken,
		IntentID: in.ID, Asset: in.Asset, ToAddress: in.ToAddress,
		Amount: in.Amount, AmountUnits: amountUnits.String(), FeeCap: in.FeeCap,
		ETH: params,
	})
	if err != nil {
		return err
	}
	rawHex, txHash := resp.RawTxHex, resp.TxHash

	var sentHash string
	if err := s.ethCall(ctx, "eth_sendRawTransaction", []any{rawHex}, &sentHash); err != nil {
		return err
	}
	if sentHash != "" {
		txHash = sentHash
	}
	updateStatus("broadcast", txHash, "")
	in.TxHash = txHash

	status, detail := s.ethWaitReceipt(ctx, txHash)
	switch status {
	case "confirmed":
		updateStatus("confirmed", txHash, "")
		in.Status = "confirmed"
	case "failed":
		updateStatus("failed", txHash, detail)
		in.Status = "failed"
		in.Error = detail
	default:
		in.Status = "broadcast"
		in.Error = detail
	}
	return nil
}

func (s *Service) ethWaitReceipt(ctx context.Context, txHash string) (string, string) {
	deadline := time.Now().Add(s.pollTimeout)
	for {
		var receipt *struct {
			Status string `json:"status"`
		}
		err := s.ethCall(ctx, "eth_getTransactionReceipt", []any{txHash}, &receipt)
		if err == nil && receipt != nil {
			if receipt.Status == "0x1" {
				return "confirmed", ""
			}
			return "failed", "receipt status " + receipt.Status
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

var errInvalidETHAddress = errors.New("invalid ETH address")

func normalizeETHAddress(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if !common.IsHexAddress(addr) {
		return "", fmt.Errorf("%w: %q", errInvalidETHAddress, addr)
	}
	return common.HexToAddress(addr).Hex(), nil
}
