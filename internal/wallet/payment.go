package wallet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// ProposeInput describes a requested payment. Amount is a decimal string in
// asset units. IdempotencyKey makes retries safe: proposing again with the
// same key returns the existing intent.
type ProposeInput struct {
	WalletID       string `json:"wallet_id"`
	Asset          string `json:"asset"`
	ToAddress      string `json:"to_address"`
	Amount         string `json:"amount"`
	Initiator      string `json:"initiator"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Intent is a payment intent and its state-machine status:
// proposed -> approved -> (renting) -> broadcast -> confirmed | failed,
// or proposed -> rejected.
type Intent struct {
	ID          string `json:"id"`
	WalletID    string `json:"wallet_id"`
	WalletLabel string `json:"wallet_label"`
	Chain       string `json:"chain"`
	Asset       string `json:"asset"`
	ToAddress   string `json:"to_address"`
	Amount      string `json:"amount"`
	FeeEstimate string `json:"fee_estimate"` // in TRX (tron) or ETH (eth)
	FeeCap      string `json:"fee_cap"`
	Status      string `json:"status"`
	TxHash      string `json:"tx_hash"`
	Error       string `json:"error"`
	Initiator   string `json:"initiator"`
	CreatedAt   string `json:"created_at"`
}

const intentSelect = `
SELECT p.id,p.wallet_id,COALESCE(w.label,''),p.chain,p.asset,p.to_address,p.amount,
       p.fee_estimate,p.fee_cap,p.status,p.tx_hash,p.error,p.initiator,p.created_at
FROM payment_intents p LEFT JOIN wallets w ON w.id=p.wallet_id`

func scanIntent(row interface{ Scan(...any) error }) (*Intent, error) {
	var in Intent
	err := row.Scan(&in.ID, &in.WalletID, &in.WalletLabel, &in.Chain, &in.Asset,
		&in.ToAddress, &in.Amount, &in.FeeEstimate, &in.FeeCap, &in.Status,
		&in.TxHash, &in.Error, &in.Initiator, &in.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &in, nil
}

// GetIntent returns one intent by id.
func (s *Service) GetIntent(id string) (*Intent, error) {
	in, err := scanIntent(s.db().QueryRow(intentSelect+` WHERE p.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("payment intent %s not found", id)
	}
	return in, err
}

// ListIntents returns the most recent intents, newest first.
func (s *Service) ListIntents(limit int) ([]Intent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db().Query(intentSelect+` ORDER BY p.created_at DESC, p.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Intent{}
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *in)
	}
	return out, rows.Err()
}

func (s *Service) intentByIdempotencyKey(key string) (*Intent, error) {
	in, err := scanIntent(s.db().QueryRow(intentSelect+` WHERE p.idempotency_key=?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return in, err
}

// checkLimits enforces per-transaction and daily limits. Daily usage counts
// confirmed payments today (UTC) for the same wallet+asset; when
// includeInFlight is set (approval time) broadcast payments count too, so
// parallel approvals cannot slip past the daily cap.
func (s *Service) checkLimits(w *Wallet, asset string, amountUnits *big.Int, decimals int, includeInFlight bool) error {
	if w.LimitSingle != "" {
		limit, err := parseDecimal(w.LimitSingle, decimals)
		if err != nil {
			return fmt.Errorf("wallet limit_single %q: %w", w.LimitSingle, err)
		}
		if limit.Sign() > 0 && amountUnits.Cmp(limit) > 0 {
			return fmt.Errorf("amount %s %s exceeds single-transaction limit %s", formatUnits(amountUnits, decimals), asset, w.LimitSingle)
		}
	}
	if w.LimitDaily != "" {
		limit, err := parseDecimal(w.LimitDaily, decimals)
		if err != nil {
			return fmt.Errorf("wallet limit_daily %q: %w", w.LimitDaily, err)
		}
		if limit.Sign() > 0 {
			statuses := `'confirmed'`
			if includeInFlight {
				statuses = `'confirmed','broadcast'`
			}
			today := s.now().UTC().Format("2006-01-02")
			rows, err := s.db().Query(
				`SELECT amount FROM payment_intents
				 WHERE wallet_id=? AND asset=? AND status IN (`+statuses+`)
				   AND substr(created_at,1,10)=?`, w.ID, asset, today)
			if err != nil {
				return err
			}
			defer rows.Close()
			total := new(big.Int).Set(amountUnits)
			for rows.Next() {
				var amt string
				if err := rows.Scan(&amt); err != nil {
					return err
				}
				v, err := parseDecimal(amt, decimals)
				if err != nil {
					continue
				}
				total.Add(total, v)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if total.Cmp(limit) > 0 {
				return fmt.Errorf("daily total %s %s would exceed daily limit %s", formatUnits(total, decimals), asset, w.LimitDaily)
			}
		}
	}
	return nil
}

// ProposePayment validates the request, estimates the fee (for TRON USDT:
// existing energy vs rental quotes vs burning TRX, cheapest wins;
// fee_cap = estimate*1.5 with a small floor), and stores a proposed intent.
// Nothing is signed or broadcast until ApprovePayment.
func (s *Service) ProposePayment(ctx context.Context, in ProposeInput) (*Intent, error) {
	if in.IdempotencyKey != "" {
		existing, err := s.intentByIdempotencyKey(in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return existing, nil
		}
	}
	w, err := s.GetWallet(in.WalletID)
	if err != nil {
		return nil, err
	}
	asset := strings.ToUpper(strings.TrimSpace(in.Asset))
	decimals, err := decimalsFor(w.Chain, asset)
	if err != nil {
		return nil, err
	}
	amountUnits, err := parseDecimal(in.Amount, decimals)
	if err != nil {
		return nil, err
	}
	if amountUnits.Sign() <= 0 {
		return nil, errors.New("amount must be greater than zero")
	}
	toAddress := strings.TrimSpace(in.ToAddress)
	if w.Chain == ChainTron {
		payload, err := parseTronAddress(toAddress)
		if err != nil {
			return nil, err
		}
		toAddress = tronBase58(payload) // canonical base58 form
	} else {
		if toAddress, err = normalizeETHAddress(toAddress); err != nil {
			return nil, err
		}
	}
	if err := s.checkLimits(w, asset, amountUnits, decimals, false); err != nil {
		return nil, err
	}

	var feeEstimate, feeCapStr string
	if w.Chain == ChainTron {
		feeEstimate, feeCapStr, err = s.estimateTronFee(ctx, w, asset, toAddress)
	} else {
		feeEstimate, feeCapStr, _, err = s.estimateETHFee(ctx, w, asset, toAddress, amountUnits)
	}
	if err != nil {
		return nil, fmt.Errorf("estimate fee: %w", err)
	}

	intent := &Intent{
		ID: newID(), WalletID: w.ID, WalletLabel: w.Label, Chain: w.Chain,
		Asset: asset, ToAddress: toAddress, Amount: formatUnits(amountUnits, decimals),
		FeeEstimate: feeEstimate, FeeCap: feeCapStr, Status: "proposed",
		Initiator: in.Initiator, CreatedAt: s.ts(),
	}
	expires := s.now().UTC().Add(time.Hour).Format(time.RFC3339)
	_, err = s.db().Exec(
		`INSERT INTO payment_intents(id,wallet_id,chain,asset,to_address,amount,fee_estimate,fee_cap,
		 status,tx_hash,error,idempotency_key,initiator,created_at,updated_at,expires_at)
		 VALUES(?,?,?,?,?,?,?,?,?,'','',?,?,?,?,?)`,
		intent.ID, intent.WalletID, intent.Chain, intent.Asset, intent.ToAddress,
		intent.Amount, intent.FeeEstimate, intent.FeeCap, intent.Status,
		in.IdempotencyKey, intent.Initiator, intent.CreatedAt, intent.CreatedAt, expires)
	if err != nil {
		// A concurrent propose with the same idempotency key may have won.
		if in.IdempotencyKey != "" {
			if existing, e2 := s.intentByIdempotencyKey(in.IdempotencyKey); e2 == nil && existing != nil {
				return existing, nil
			}
		}
		return nil, err
	}
	return intent, nil
}

// ConfirmationText renders the Telegram confirmation card for an intent.
func (s *Service) ConfirmationText(in *Intent) string {
	chainName := strings.ToUpper(in.Chain)
	if in.Chain == ChainTron {
		chainName = "TRON"
	} else if in.Chain == ChainETH {
		chainName = "Ethereum"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "💸 付款確認\n")
	fmt.Fprintf(&b, "鏈：%s\n", chainName)
	fmt.Fprintf(&b, "資產：%s\n", in.Asset)
	fmt.Fprintf(&b, "錢包：%s\n", in.WalletLabel)
	fmt.Fprintf(&b, "收款地址：%s\n", in.ToAddress)
	fmt.Fprintf(&b, "金額：%s %s\n", in.Amount, in.Asset)
	fmt.Fprintf(&b, "手續費估計：%s %s（上限 %s %s）\n", in.FeeEstimate, feeAsset(in.Chain), in.FeeCap, feeAsset(in.Chain))
	fmt.Fprintf(&b, "確認付款請回覆：approve %s\n", in.ID)
	fmt.Fprintf(&b, "取消請回覆：reject %s", in.ID)
	return b.String()
}

// RejectPayment moves a proposed intent to rejected.
func (s *Service) RejectPayment(id string) error {
	res, err := s.db().Exec(
		`UPDATE payment_intents SET status='rejected', updated_at=? WHERE id=? AND status='proposed'`,
		s.ts(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		in, err := s.GetIntent(id)
		if err != nil {
			return err
		}
		return fmt.Errorf("intent %s is %s, cannot reject", id, in.Status)
	}
	return nil
}

// ApprovePayment executes a proposed intent. Only the operator's approval
// should call this. The state machine is
// proposed -> approved -> (renting) -> broadcast -> confirmed/failed.
// Fees never exceed the intent's fee_cap: if energy rental fails, burning
// TRX is used only when it fits under the cap.
func (s *Service) ApprovePayment(ctx context.Context, id string) (*Intent, error) {
	in, err := s.GetIntent(id)
	if err != nil {
		return nil, err
	}
	if in.Status != "proposed" {
		return nil, fmt.Errorf("intent %s is %s, cannot approve", id, in.Status)
	}
	var expiresAt string
	_ = s.db().QueryRow(`SELECT expires_at FROM payment_intents WHERE id=?`, id).Scan(&expiresAt)
	if expiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, expiresAt); err == nil && s.now().UTC().After(exp) {
			_, _ = s.db().Exec(`UPDATE payment_intents SET status='failed', error='intent expired', updated_at=? WHERE id=? AND status='proposed'`, s.ts(), id)
			return nil, fmt.Errorf("intent %s expired at %s; propose again", id, expiresAt)
		}
	}
	w, err := s.GetWallet(in.WalletID)
	if err != nil {
		return nil, err
	}
	decimals, err := decimalsFor(in.Chain, in.Asset)
	if err != nil {
		return nil, err
	}
	amountUnits, err := parseDecimal(in.Amount, decimals)
	if err != nil {
		return nil, err
	}
	// Re-check limits at approval time, counting in-flight payments.
	if err := s.checkLimits(w, in.Asset, amountUnits, decimals, true); err != nil {
		return nil, err
	}

	// Claim the intent so a double-approve cannot double-pay.
	res, err := s.db().Exec(
		`UPDATE payment_intents SET status='approved', updated_at=? WHERE id=? AND status='proposed'`,
		s.ts(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("intent %s was already claimed", id)
	}
	in.Status = "approved"

	updateStatus := func(status, txHash, errText string) {
		_, _ = s.db().Exec(
			`UPDATE payment_intents SET status=?, tx_hash=CASE WHEN ?='' THEN tx_hash ELSE ? END,
			 error=?, updated_at=? WHERE id=?`,
			status, txHash, txHash, errText, s.ts(), id)
		in.Status = status
		if txHash != "" {
			in.TxHash = txHash
		}
		in.Error = errText
	}

	// Mint the approval token the signer subprocess will require. It is
	// bound to this intent's recipient/amount/fee cap and expires soon;
	// without it the signer refuses to sign anything.
	token, err := s.mintTokenForIntent(in, amountUnits)
	if err != nil {
		updateStatus("failed", "", err.Error())
		return in, err
	}

	var execErr error
	if in.Chain == ChainTron {
		execErr = s.executeTronPayment(ctx, in, w, amountUnits, token, updateStatus)
	} else {
		execErr = s.executeETHPayment(ctx, in, w, amountUnits, token, updateStatus)
	}
	if execErr != nil {
		if in.TxHash == "" {
			updateStatus("failed", "", execErr.Error())
		} else {
			updateStatus(in.Status, in.TxHash, execErr.Error())
		}
		return in, execErr
	}
	// Refresh from DB so the returned intent reflects persisted state.
	if fresh, err := s.GetIntent(id); err == nil {
		return fresh, nil
	}
	return in, nil
}
