package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// Test keys only (Hardhat account #0 and private key 1). Never real funds.
const (
	testKey1     = "0000000000000000000000000000000000000000000000000000000000000001"
	testKeyHard  = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	hardhatETH   = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
	hardhatTron  = "TYBNgWfhGuNzdLtjKtxXTfskAhTbMcqbaG"
	key1ETH      = "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf"
	key1Tron     = "TMVQGm1qAQYVdetCeGRRkTWYYrLXuHK2HC"
	recipientETH = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8" // Hardhat #1
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secrets.NewBox([]byte("test-master-key-0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, box)
	svc.signerInProcess = true   // test-only fallback; subprocess path covered in signer_test.go
	svc.pollInterval = 5_000_000 // 5ms
	svc.pollTimeout = 2_000_000_000
	return svc
}

func TestAddressDerivationVectors(t *testing.T) {
	svc := newTestService(t)
	w, err := svc.CreateWallet("eth1", "eth", testKey1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if w.Address != key1ETH {
		t.Errorf("eth address = %s, want %s", w.Address, key1ETH)
	}
	w, err = svc.CreateWallet("tron1", "tron", "0x"+testKey1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if w.Address != key1Tron {
		t.Errorf("tron address = %s, want %s", w.Address, key1Tron)
	}
	w, err = svc.CreateWallet("hardhat-eth", "eth", testKeyHard, "100", "1000")
	if err != nil {
		t.Fatal(err)
	}
	if w.Address != hardhatETH {
		t.Errorf("hardhat eth = %s, want %s", w.Address, hardhatETH)
	}
	w, err = svc.CreateWallet("hardhat-tron", "tron", testKeyHard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if w.Address != hardhatTron {
		t.Errorf("hardhat tron = %s, want %s", w.Address, hardhatTron)
	}
	// Private key must be encrypted at rest and never echoed back.
	var enc string
	if err := svc.db().QueryRow(`SELECT privkey_enc FROM wallets WHERE id=?`, w.ID).Scan(&enc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, testKeyHard) {
		t.Error("private key stored in plaintext")
	}
	if _, err := svc.CreateWallet("dup", "tron", testKeyHard, "", ""); err == nil {
		t.Error("duplicate wallet should be rejected")
	}
	if _, err := svc.CreateWallet("bad", "tron", "abcd", "", ""); err == nil {
		t.Error("short private key should be rejected")
	}
	if _, err := svc.CreateWallet("bad", "solana", testKey1, "", ""); err == nil {
		t.Error("unsupported chain should be rejected")
	}
	// CRUD round trip.
	list, err := svc.ListWallets()
	if err != nil || len(list) != 4 {
		t.Fatalf("ListWallets = %v, %v", list, err)
	}
	if err := svc.DeleteWallet(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetWallet(list[0].ID); err == nil {
		t.Error("deleted wallet still readable")
	}
}

func TestAmountConversion(t *testing.T) {
	cases := []struct {
		s         string
		decimals  int
		units     string
		canonical string
	}{
		{"1", 6, "1000000", "1"},
		{"1.5", 6, "1500000", "1.5"},
		{"0.000001", 6, "1", "0.000001"},
		{"0", 18, "0", "0"},
		{"2.25", 18, "2250000000000000000", "2.25"},
		{".5", 6, "500000", "0.5"},
		{"10.0000000", 6, "10000000", "10"},
	}
	for _, c := range cases {
		v, err := parseDecimal(c.s, c.decimals)
		if err != nil {
			t.Errorf("parseDecimal(%q,%d): %v", c.s, c.decimals, err)
			continue
		}
		if v.String() != c.units {
			t.Errorf("parseDecimal(%q,%d) = %s, want %s", c.s, c.decimals, v, c.units)
		}
		if got := formatUnits(v, c.decimals); got != c.canonical {
			t.Errorf("formatUnits(parseDecimal(%q)) = %q, want %q", c.s, got, c.canonical)
		}
	}
	for _, bad := range []string{"", "-1", "1.0000001", "abc", "1.2.3", "1e3", "+1"} {
		if _, err := parseDecimal(bad, 6); err == nil {
			t.Errorf("parseDecimal(%q,6) should fail", bad)
		}
	}
	if got := feeCap("4.23", "0.5"); got != "6.345" {
		t.Errorf("feeCap(4.23) = %s, want 6.345", got)
	}
	if got := feeCap("0", "0.5"); got != "0.5" {
		t.Errorf("feeCap(0) = %s, want floor 0.5", got)
	}
}

func TestTronAddressValidation(t *testing.T) {
	if !validTronAddress(tronUSDTContract) {
		t.Error("USDT contract address should validate")
	}
	if validTronAddress("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6x") {
		t.Error("corrupted checksum should not validate")
	}
	if validTronAddress(recipientETH) {
		t.Error("ETH address should not validate as TRON")
	}
	payload, err := parseTronAddress(hardhatTron)
	if err != nil {
		t.Fatal(err)
	}
	if got := tronBase58(payload); got != hardhatTron {
		t.Errorf("round trip = %s", got)
	}
}

// --- TRON mock node -----------------------------------------------------------

type tronMock struct {
	recipientUSDT *big.Int // balanceOf(recipient)
	senderEnergy  atomic.Int64
	broadcastSig  atomic.Value // string
	broadcastTx   atomic.Value // map[string]any
	receiptResult string
}

func (m *tronMock) handler(t *testing.T, owner, recipient string) http.Handler {
	ownerPayload, _ := parseTronAddress(owner)
	recipientPayload, _ := parseTronAddress(recipient)
	contractPayload, _ := parseTronAddress(tronUSDTContract)
	mux := http.NewServeMux()
	mux.HandleFunc("/wallet/getaccount", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"balance": 50_000_000})
	})
	mux.HandleFunc("/wallet/getaccountresource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"freeNetLimit": 600, "freeNetUsed": 0,
			"EnergyLimit": m.senderEnergy.Load(), "EnergyUsed": 0,
		})
	})
	mux.HandleFunc("/wallet/triggerconstantcontract", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Parameter string `json:"parameter"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		// balanceOf parameter ends with the 20-byte account.
		bal := big.NewInt(0)
		if strings.HasSuffix(strings.ToLower(body.Parameter), hex.EncodeToString(recipientPayload[1:])) {
			bal = m.recipientUSDT
		} else {
			bal = big.NewInt(123_456_789) // sender: 123.456789 USDT
		}
		json.NewEncoder(w).Encode(map[string]any{
			"result":          map[string]any{"result": true},
			"constant_result": []string{fmt.Sprintf("%064x", bal)},
		})
	})
	mux.HandleFunc("/wallet/triggersmartcontract", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Parameter string `json:"parameter"`
			FeeLimit  int64  `json:"fee_limit"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		amount := new(big.Int).SetBytes(mustHex(t, body.Parameter[64:]))
		rawData := map[string]any{"contract": []any{map[string]any{
			"type": "TriggerSmartContract",
			"parameter": map[string]any{"value": map[string]any{
				"owner_address":    hex.EncodeToString(ownerPayload),
				"contract_address": hex.EncodeToString(contractPayload),
				"data":             tronTransferData(recipientPayload, amount),
			}},
		}}}
		rawHex := "0a02deadbeef"
		txID := sha256.Sum256(mustHex(t, rawHex))
		json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{"result": true},
			"transaction": map[string]any{
				"txID": hex.EncodeToString(txID[:]), "raw_data": rawData, "raw_data_hex": rawHex,
			},
		})
	})
	mux.HandleFunc("/wallet/createtransaction", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Amount int64 `json:"amount"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		rawData := map[string]any{"contract": []any{map[string]any{
			"type": "TransferContract",
			"parameter": map[string]any{"value": map[string]any{
				"owner_address": hex.EncodeToString(ownerPayload),
				"to_address":    hex.EncodeToString(recipientPayload),
				"amount":        body.Amount,
			}},
		}}}
		rawHex := "0a02cafebabe"
		txID := sha256.Sum256(mustHex(t, rawHex))
		json.NewEncoder(w).Encode(map[string]any{
			"txID": hex.EncodeToString(txID[:]), "raw_data": rawData, "raw_data_hex": rawHex,
		})
	})
	mux.HandleFunc("/wallet/broadcasttransaction", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		m.broadcastTx.Store(body)
		if sigs, ok := body["signature"].([]any); ok && len(sigs) > 0 {
			m.broadcastSig.Store(sigs[0].(string))
		}
		json.NewEncoder(w).Encode(map[string]any{"result": true, "txid": body["txID"]})
	})
	mux.HandleFunc("/wallet/gettransactioninfobyid", func(w http.ResponseWriter, r *http.Request) {
		result := m.receiptResult
		if result == "" {
			result = "SUCCESS"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id": "abc", "receipt": map[string]any{"result": result},
		})
	})
	return mux
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// verifyTronSignature recovers the signer from the broadcast signature.
func verifyTronSignature(t *testing.T, mock *tronMock, wantAddress string) {
	t.Helper()
	sigHex, _ := mock.broadcastSig.Load().(string)
	if sigHex == "" {
		t.Fatal("no signature broadcast")
	}
	sig := mustHex(t, sigHex)
	if len(sig) != 65 {
		t.Fatalf("signature length %d", len(sig))
	}
	tx := mock.broadcastTx.Load().(map[string]any)
	raw := mustHex(t, tx["raw_data_hex"].(string))
	digest := sha256.Sum256(raw)
	sig[64] -= 27
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil {
		t.Fatal(err)
	}
	if got := tronAddressFromPub(pub); got != wantAddress {
		t.Errorf("recovered signer %s, want %s", got, wantAddress)
	}
}

func TestTronBalancesAndProposeApproveUSDTWithRental(t *testing.T) {
	svc := newTestService(t)
	w, err := svc.CreateWallet("tron-main", "tron", testKeyHard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	mock := &tronMock{recipientUSDT: big.NewInt(5_000_000)} // recipient holds USDT => 65k
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL

	// TronSave mock: quote 4.23 TRX, rent succeeds and energy arrives.
	var rented atomic.Bool
	tronsave := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/estimate-buy-resource":
			json.NewEncoder(rw).Encode(map[string]any{"error": false, "data": map[string]any{
				"unitPrice": 64, "durationSec": 900, "estimateTrx": 4_230_000, "availableResource": 65000,
			}})
		case "/v2/buy-resource":
			if r.Header.Get("apikey") != "ts-key" {
				rw.WriteHeader(401)
				json.NewEncoder(rw).Encode(map[string]any{"error": true, "message": "TSAS:107 INVALID_API_KEY"})
				return
			}
			rented.Store(true)
			mock.senderEnergy.Store(65000)
			json.NewEncoder(rw).Encode(map[string]any{"error": false, "data": map[string]any{"orderId": "order-1"}})
		default:
			rw.WriteHeader(404)
		}
	}))
	defer tronsave.Close()
	svc.providersOverride = []EnergyProvider{&TronSaveProvider{BaseURL: tronsave.URL, APIKey: "ts-key", HTTPClient: svc.httpClient}}

	balances, err := svc.Balances(context.Background(), w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if balances[0] != (Balance{Asset: "TRX", Amount: "50"}) || balances[1] != (Balance{Asset: "USDT", Amount: "123.456789"}) {
		t.Errorf("balances = %+v", balances)
	}

	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "USDT", ToAddress: key1Tron, Amount: "10.5",
		Initiator: "operator", IdempotencyKey: "k-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if intent.Status != "proposed" || intent.FeeEstimate != "4.23" || intent.FeeCap != "6.345" {
		t.Errorf("intent = %+v", intent)
	}
	// Idempotent re-propose returns the same intent.
	again, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "USDT", ToAddress: key1Tron, Amount: "10.5", IdempotencyKey: "k-1",
	})
	if err != nil || again.ID != intent.ID {
		t.Errorf("idempotent propose = %+v, %v", again, err)
	}
	card := svc.ConfirmationText(intent)
	for _, want := range []string{"TRON", "USDT", "tron-main", key1Tron, "10.5", "4.23", "approve " + intent.ID} {
		if !strings.Contains(card, want) {
			t.Errorf("confirmation card missing %q:\n%s", want, card)
		}
	}

	done, err := svc.ApprovePayment(context.Background(), intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "confirmed" || done.TxHash == "" {
		t.Errorf("approved intent = %+v", done)
	}
	if !rented.Load() {
		t.Error("energy was not rented")
	}
	verifyTronSignature(t, mock, w.Address)
	// Double approve must fail.
	if _, err := svc.ApprovePayment(context.Background(), intent.ID); err == nil {
		t.Error("second approve should fail")
	}
}

type fakeProvider struct {
	quote   string
	rentErr error
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Quote(ctx context.Context, address string, energy int) (string, error) {
	return f.quote, nil
}
func (f *fakeProvider) Rent(ctx context.Context, address string, energy int, max string) (string, error) {
	return "", f.rentErr
}

func TestTronRentalFailureDegradesToBurnWithinCap(t *testing.T) {
	svc := newTestService(t)
	w, _ := svc.CreateWallet("tron-main", "tron", testKeyHard, "", "")
	mock := &tronMock{recipientUSDT: big.NewInt(1)} // 65k energy, burn = 6.5 TRX
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL
	// Quote 5 TRX => cap 7.5; rent fails; burn 6.5 fits under cap.
	svc.providersOverride = []EnergyProvider{&fakeProvider{quote: "5", rentErr: errors.New("provider down")}}

	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "USDT", ToAddress: key1Tron, Amount: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if intent.FeeEstimate != "5" || intent.FeeCap != "7.5" {
		t.Fatalf("intent fees = %+v", intent)
	}
	done, err := svc.ApprovePayment(context.Background(), intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "confirmed" {
		t.Errorf("status = %s, want confirmed via burn fallback", done.Status)
	}
	verifyTronSignature(t, mock, w.Address)
}

func TestTronRentalFailureOverCapFails(t *testing.T) {
	svc := newTestService(t)
	w, _ := svc.CreateWallet("tron-main", "tron", testKeyHard, "", "")
	mock := &tronMock{recipientUSDT: big.NewInt(0)} // new recipient => 131k, burn 13.1
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL
	// Quote 2 TRX => cap 3; rent fails; burn 13.1 > cap => must fail, no broadcast.
	svc.providersOverride = []EnergyProvider{&fakeProvider{quote: "2", rentErr: errors.New("provider down")}}

	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "USDT", ToAddress: key1Tron, Amount: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := svc.ApprovePayment(context.Background(), intent.ID)
	if err == nil {
		t.Fatal("approve should fail when burn exceeds cap")
	}
	if done.Status != "failed" {
		t.Errorf("status = %s, want failed", done.Status)
	}
	if mock.broadcastSig.Load() != nil {
		t.Error("nothing should have been broadcast")
	}
}

func TestLimitsAndReject(t *testing.T) {
	svc := newTestService(t)
	w, _ := svc.CreateWallet("tron-main", "tron", testKeyHard, "5", "12")
	mock := &tronMock{recipientUSDT: big.NewInt(1)}
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL
	svc.providersOverride = []EnergyProvider{}

	// Single limit.
	if _, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "5.1",
	}); err == nil {
		t.Error("over single limit should fail")
	}
	// Daily limit: seed a confirmed 10 TRX payment today, then 3 more exceeds 12.
	now := svc.ts()
	_, err := svc.db().Exec(
		`INSERT INTO payment_intents(id,wallet_id,chain,asset,to_address,amount,status,created_at,updated_at)
		 VALUES('seed',?,'tron','TRX',?,'10','confirmed',?,?)`, w.ID, key1Tron, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "3",
	}); err == nil {
		t.Error("over daily limit should fail")
	}
	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if intent.FeeEstimate != "0" { // free bandwidth covers it
		t.Errorf("TRX fee estimate = %s, want 0", intent.FeeEstimate)
	}
	if err := svc.RejectPayment(intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.RejectPayment(intent.ID); err == nil {
		t.Error("rejecting a rejected intent should fail")
	}
	if _, err := svc.ApprovePayment(context.Background(), intent.ID); err == nil {
		t.Error("approving a rejected intent should fail")
	}
	// Bad inputs.
	for _, in := range []ProposeInput{
		{WalletID: w.ID, Asset: "TRX", ToAddress: "not-an-address", Amount: "1"},
		{WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "0"},
		{WalletID: w.ID, Asset: "DOGE", ToAddress: key1Tron, Amount: "1"},
		{WalletID: "nope", Asset: "TRX", ToAddress: key1Tron, Amount: "1"},
	} {
		if _, err := svc.ProposePayment(context.Background(), in); err == nil {
			t.Errorf("propose %+v should fail", in)
		}
	}
}

// --- ETH mock RPC -------------------------------------------------------------

func ethMockServer(t *testing.T, capturedRaw *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var result any
		switch req.Method {
		case "eth_getBalance":
			result = "0xde0b6b3a7640000" // 1 ETH
		case "eth_call":
			result = "0x" + fmt.Sprintf("%064x", big.NewInt(7_500_000)) // 7.5 tokens
		case "eth_getBlockByNumber":
			result = map[string]any{"baseFeePerGas": "0x2540be400"} // 10 gwei
		case "eth_maxPriorityFeePerGas":
			result = "0x59682f00" // 1.5 gwei
		case "eth_estimateGas":
			result = "0xc350" // 50000
		case "eth_getTransactionCount":
			result = "0x2"
		case "eth_sendRawTransaction":
			var raw string
			json.Unmarshal(req.Params[0], &raw)
			capturedRaw.Store(raw)
			result = "0x" + strings.Repeat("ab", 32)
		case "eth_getTransactionReceipt":
			result = map[string]any{"status": "0x1"}
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
			result = nil
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
}

func TestETHBalancesProposeApprove(t *testing.T) {
	svc := newTestService(t)
	w, err := svc.CreateWallet("eth-main", "eth", testKeyHard, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var captured atomic.Value
	rpc := ethMockServer(t, &captured)
	defer rpc.Close()
	svc.ethRPCURL = rpc.URL

	balances, err := svc.Balances(context.Background(), w.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []Balance{{"ETH", "1"}, {"USDT", "7.5"}, {"USDC", "7.5"}}
	for i := range want {
		if balances[i] != want[i] {
			t.Errorf("balance[%d] = %+v, want %+v", i, balances[i], want[i])
		}
	}

	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "USDT", ToAddress: strings.ToLower(recipientETH), Amount: "3.25",
		Initiator: "operator", IdempotencyKey: "eth-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// gas 50000*1.2=60000; est 60000*11.5gwei=0.00069; cap covers worst
	// 60000*21.5gwei=0.00129.
	if intent.FeeEstimate != "0.00069" || intent.FeeCap != "0.00129" {
		t.Errorf("fees = %s/%s", intent.FeeEstimate, intent.FeeCap)
	}
	if intent.ToAddress != recipientETH {
		t.Errorf("to address not checksummed: %s", intent.ToAddress)
	}
	card := svc.ConfirmationText(intent)
	if !strings.Contains(card, recipientETH) || !strings.Contains(card, "approve "+intent.ID) {
		t.Errorf("card:\n%s", card)
	}

	done, err := svc.ApprovePayment(context.Background(), intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "confirmed" || done.TxHash == "" {
		t.Errorf("done = %+v", done)
	}
	// Decode the signed raw tx and verify sender, target, data, EIP-1559.
	rawHex, _ := captured.Load().(string)
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(mustHex(t, strings.TrimPrefix(rawHex, "0x"))); err != nil {
		t.Fatal(err)
	}
	if tx.Type() != types.DynamicFeeTxType {
		t.Errorf("tx type = %d, want EIP-1559", tx.Type())
	}
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(1)), tx)
	if err != nil {
		t.Fatal(err)
	}
	if from.Hex() != hardhatETH {
		t.Errorf("sender = %s, want %s", from.Hex(), hardhatETH)
	}
	if tx.To().Hex() != ethUSDTContract {
		t.Errorf("to = %s, want USDT contract", tx.To().Hex())
	}
	wantData := erc20TransferData(common.HexToAddress(recipientETH), big.NewInt(3_250_000))
	if hex.EncodeToString(tx.Data()) != hex.EncodeToString(wantData) {
		t.Error("calldata mismatch")
	}
	if tx.Nonce() != 2 || tx.Gas() != 60000 {
		t.Errorf("nonce/gas = %d/%d", tx.Nonce(), tx.Gas())
	}
}

func TestBalancesNetworkFailureIsError(t *testing.T) {
	svc := newTestService(t)
	w, _ := svc.CreateWallet("eth-main", "eth", testKeyHard, "", "")
	svc.ethRPCURL = "http://127.0.0.1:1"
	if _, err := svc.Balances(context.Background(), w.ID); err == nil {
		t.Error("balances should error when RPC is unreachable, not fabricate data")
	}
}

// --- provider parsing ---------------------------------------------------------

func TestTronSaveQuoteParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["resourceAmount"].(float64) != 131000 {
			t.Errorf("resourceAmount = %v", body["resourceAmount"])
		}
		json.NewEncoder(w).Encode(map[string]any{"error": false, "data": map[string]any{
			"unitPrice": 64, "estimateTrx": 8_460_000, "availableResource": 200000,
		}})
	}))
	defer srv.Close()
	p := &TronSaveProvider{BaseURL: srv.URL}
	quote, err := p.Quote(context.Background(), hardhatTron, 131000)
	if err != nil {
		t.Fatal(err)
	}
	if quote != "8.46" {
		t.Errorf("quote = %s, want 8.46", quote)
	}
	// Rent without API key must fail clearly.
	if _, err := p.Rent(context.Background(), hardhatTron, 131000, "100"); err == nil ||
		!strings.Contains(err.Error(), "API key") {
		t.Errorf("rent without key err = %v", err)
	}
	// Insufficient supply.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"error": false, "data": map[string]any{
			"estimateTrx": 100, "availableResource": 10,
		}})
	}))
	defer srv2.Close()
	p2 := &TronSaveProvider{BaseURL: srv2.URL}
	if _, err := p2.Quote(context.Background(), hardhatTron, 65000); err == nil {
		t.Error("insufficient supply should error")
	}
}

func TestCatFeeQuoteParsingAndSigning(t *testing.T) {
	var gotSign, gotTS, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSign = r.Header.Get("CF-ACCESS-SIGN")
		gotTS = r.Header.Get("CF-ACCESS-TIMESTAMP")
		gotKey = r.Header.Get("CF-ACCESS-KEY")
		if r.URL.Path == "/v1/price" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"price": "1.82"}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"orderId": "cf-9"}})
	}))
	defer srv.Close()
	p := &CatFeeProvider{BaseURL: srv.URL, APIKey: "k", APISecret: "s"}
	quote, err := p.Quote(context.Background(), hardhatTron, 65000)
	if err != nil {
		t.Fatal(err)
	}
	if quote != "1.82" {
		t.Errorf("quote = %s, want 1.82", quote)
	}
	wantPath := "/v1/price?energy=65000&duration=1h&receiver=" + hardhatTron
	if gotKey != "k" || gotSign != catFeeSign("s", gotTS, "GET", wantPath) {
		t.Errorf("signing headers wrong: key=%s ts=%s sign=%s", gotKey, gotTS, gotSign)
	}
	orderID, err := p.Rent(context.Background(), hardhatTron, 65000, "2")
	if err != nil || orderID != "cf-9" {
		t.Errorf("rent = %q, %v", orderID, err)
	}
	if _, err := p.Rent(context.Background(), hardhatTron, 65000, "1"); err == nil {
		t.Error("rent above max price should fail")
	}
	// Sun-denominated price heuristic.
	if s, err := catFeeFindPrice([]byte(`{"data":{"totalPrice":1950000}}`)); err != nil || s != "1.95" {
		t.Errorf("sun price = %q, %v", s, err)
	}
	// Unconfigured provider errors clearly (caller degrades).
	p2 := &CatFeeProvider{BaseURL: srv.URL}
	if _, err := p2.Quote(context.Background(), hardhatTron, 65000); err == nil {
		t.Error("unconfigured catfee should error")
	}
}

func TestListIntents(t *testing.T) {
	svc := newTestService(t)
	w, _ := svc.CreateWallet("tron-main", "tron", testKeyHard, "", "")
	mock := &tronMock{recipientUSDT: big.NewInt(1)}
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL
	svc.providersOverride = []EnergyProvider{}
	for i := 0; i < 3; i++ {
		if _, err := svc.ProposePayment(context.Background(), ProposeInput{
			WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "1",
			IdempotencyKey: fmt.Sprintf("list-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := svc.ListIntents(2)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListIntents(2) = %d, %v", len(list), err)
	}
	if list[0].WalletLabel != "tron-main" {
		t.Errorf("wallet label not joined: %+v", list[0])
	}
}
