package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"tgagent/internal/secrets"
)

// TestSignerHelperProcess is not a real test: the subprocess test below
// re-executes this test binary with -test.run=TestSignerHelperProcess and
// TGAGENT_SIGNER_HELPER=1, and this function becomes the signer child.
func TestSignerHelperProcess(t *testing.T) {
	if os.Getenv("TGAGENT_SIGNER_HELPER") != "1" {
		t.Skip("helper process only")
	}
	args := []string{}
	for i, a := range os.Args {
		if a == "signer" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(RunSigner(args, os.Stdin, os.Stdout))
}

func testBox(t *testing.T) *secrets.Box {
	t.Helper()
	box, err := secrets.NewBox([]byte("test-master-key-0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

// runSignerJSON feeds one request line to RunSigner and parses the reply.
func runSignerJSON(t *testing.T, args []string, req signerRequest) signerResponse {
	t.Helper()
	body, _ := json.Marshal(req)
	var out bytes.Buffer
	code := RunSigner(args, bytes.NewReader(append(body, '\n')), &out)
	var resp signerResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("signer output not json (exit %d): %q", code, out.String())
	}
	if resp.OK && code != 0 {
		t.Fatalf("signer ok but exit %d", code)
	}
	if !resp.OK && code == 0 {
		t.Fatalf("signer failed but exit 0: %+v", resp)
	}
	return resp
}

func TestSignerImportViaRunSignerEnvKey(t *testing.T) {
	box := testBox(t)
	t.Setenv("TGAGENT_MASTER_KEY", base64.StdEncoding.EncodeToString(box.Key()))
	resp := runSignerJSON(t, nil, signerRequest{Op: "import", Chain: "tron", PrivKeyHex: testKeyHard})
	if !resp.OK || resp.Address != hardhatTron {
		t.Fatalf("import = %+v, want address %s", resp, hardhatTron)
	}
	plain, err := box.DecryptString(resp.PrivKeyEnc)
	if err != nil || plain != testKeyHard {
		t.Fatalf("enc does not decrypt to key: %v", err)
	}
	// Bad key and unknown op are refused.
	if resp := runSignerJSON(t, nil, signerRequest{Op: "import", Chain: "eth", PrivKeyHex: "abcd"}); resp.OK {
		t.Error("short key import should fail")
	}
	if resp := runSignerJSON(t, nil, signerRequest{Op: "sign_digest"}); resp.OK {
		t.Error("bare digest signing op must not exist")
	}
}

func TestSignerMasterKeyFile(t *testing.T) {
	box := testBox(t)
	t.Setenv("TGAGENT_MASTER_KEY", "")
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(box.Key())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp := runSignerJSON(t, []string{"--master-key-file", path},
		signerRequest{Op: "import", Chain: "eth", PrivKeyHex: testKey1})
	if !resp.OK || resp.Address != key1ETH {
		t.Fatalf("import via key file = %+v", resp)
	}
	// Missing key material is a clear failure, not a panic.
	resp = runSignerJSON(t, []string{"--master-key-file", filepath.Join(t.TempDir(), "nope.key")},
		signerRequest{Op: "import", Chain: "eth", PrivKeyHex: testKey1})
	// Falls back to data/master.key relative to cwd; in the repo that may
	// exist with a different key, in which case import still succeeds but
	// under the wrong key. Only assert failure when no fallback exists.
	if _, err := os.Stat(filepath.Join("data", "master.key")); err != nil && resp.OK {
		t.Error("import without any master key should fail")
	}
}

// tronSignFixture builds a token + request for a 2 TRX transfer.
func tronSignFixture(t *testing.T, box *secrets.Box, exp time.Time) signerRequest {
	t.Helper()
	enc, err := box.EncryptString(testKeyHard)
	if err != nil {
		t.Fatal(err)
	}
	ownerPayload, _ := parseTronAddress(hardhatTron)
	toPayload, _ := parseTronAddress(key1Tron)
	rawData, _ := json.Marshal(map[string]any{"contract": []any{map[string]any{
		"type": "TransferContract",
		"parameter": map[string]any{"value": map[string]any{
			"owner_address": hex.EncodeToString(ownerPayload),
			"to_address":    hex.EncodeToString(toPayload),
			"amount":        2_000_000,
		}},
	}}})
	token, err := mintApprovalToken(box.Key(), approvalPayload{
		IntentID: "intent-1", WalletID: "wallet-1", Chain: ChainTron, Asset: "TRX",
		ToAddress: key1Tron, Amount: "2", AmountUnits: "2000000", FeeCap: "0.5",
		Exp: exp.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signerRequest{
		Op: "sign_tron", WalletID: "wallet-1", WalletAddress: hardhatTron,
		PrivKeyEnc: enc, ApprovalToken: token, IntentID: "intent-1",
		Asset: "TRX", ToAddress: key1Tron, Amount: "2", AmountUnits: "2000000",
		FeeCap: "0.5", RawData: rawData, RawDataHex: "0a02cafebabe",
	}
}

func TestSignerTronTokenGate(t *testing.T) {
	box := testBox(t)
	now := time.Now()

	// Valid token signs; signature recovers to the wallet.
	req := tronSignFixture(t, box, now.Add(10*time.Minute))
	resp := handleSignerRequest(&req, box, now)
	if !resp.OK {
		t.Fatalf("valid sign_tron failed: %+v", resp)
	}
	sig := mustHex(t, resp.Signature)
	raw := mustHex(t, req.RawDataHex)
	digest := sha256.Sum256(raw)
	sig[64] -= 27
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil {
		t.Fatal(err)
	}
	if got := tronAddressFromPub(pub); got != hardhatTron {
		t.Errorf("recovered signer %s, want %s", got, hardhatTron)
	}

	// No token, expired token, and tampered amount are all refused.
	noToken := req
	noToken.ApprovalToken = ""
	if resp := handleSignerRequest(&noToken, box, now); resp.OK {
		t.Error("signing without approval token should be refused")
	}
	expired := tronSignFixture(t, box, now.Add(-time.Minute))
	if resp := handleSignerRequest(&expired, box, now); resp.OK ||
		!strings.Contains(resp.Error, "expired") {
		t.Errorf("expired token = %+v, want expiry refusal", resp)
	}
	tampered := req
	tampered.Amount, tampered.AmountUnits = "200", "200000000"
	if resp := handleSignerRequest(&tampered, box, now); resp.OK {
		t.Error("amount not matching token should be refused")
	}
	// Token minted under a different master key is refused.
	other, _ := secrets.NewBox([]byte("other-master-key-0123456789abcde"))
	forged := req
	forged.ApprovalToken, _ = mintApprovalToken(other.Key(), approvalPayload{
		IntentID: "intent-1", WalletID: "wallet-1", Chain: ChainTron, Asset: "TRX",
		ToAddress: key1Tron, Amount: "2", AmountUnits: "2000000", FeeCap: "0.5",
		Exp: now.Add(10 * time.Minute).Unix(),
	})
	if resp := handleSignerRequest(&forged, box, now); resp.OK {
		t.Error("token from another key should be refused")
	}
	// raw_data that pays someone else is refused even with a valid token.
	evil := req
	ownerPayload, _ := parseTronAddress(hardhatTron)
	evilPayload, _ := parseTronAddress(tronUSDTContract)
	evil.RawData, _ = json.Marshal(map[string]any{"contract": []any{map[string]any{
		"type": "TransferContract",
		"parameter": map[string]any{"value": map[string]any{
			"owner_address": hex.EncodeToString(ownerPayload),
			"to_address":    hex.EncodeToString(evilPayload),
			"amount":        2_000_000,
		}},
	}}})
	if resp := handleSignerRequest(&evil, box, now); resp.OK {
		t.Error("raw_data paying a different address should be refused")
	}
}

func TestSignerETHTokenGate(t *testing.T) {
	box := testBox(t)
	now := time.Now()
	enc, _ := box.EncryptString(testKeyHard)
	token, err := mintApprovalToken(box.Key(), approvalPayload{
		IntentID: "intent-2", WalletID: "wallet-2", Chain: ChainETH, Asset: "ETH",
		ToAddress: recipientETH, Amount: "1", AmountUnits: "1000000000000000000",
		FeeCap: "0.001", Exp: now.Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := signerRequest{
		Op: "sign_eth", WalletID: "wallet-2", WalletAddress: hardhatETH,
		PrivKeyEnc: enc, ApprovalToken: token, IntentID: "intent-2",
		Asset: "ETH", ToAddress: recipientETH, Amount: "1",
		AmountUnits: "1000000000000000000", FeeCap: "0.001",
		ETH: &ethTxParams{
			ChainID: 1, Nonce: 2, To: recipientETH, Value: "1000000000000000000",
			Gas: 21000, GasTipCap: "1500000000", GasFeeCap: "21500000000",
		},
	}
	resp := handleSignerRequest(&req, box, now)
	if !resp.OK {
		t.Fatalf("valid sign_eth failed: %+v", resp)
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(mustHex(t, strings.TrimPrefix(resp.RawTxHex, "0x"))); err != nil {
		t.Fatal(err)
	}
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(1)), tx)
	if err != nil || from.Hex() != hardhatETH {
		t.Errorf("sender = %v, %v; want %s", from, err, hardhatETH)
	}
	if tx.To().Hex() != recipientETH || tx.Value().String() != "1000000000000000000" {
		t.Errorf("tx to/value = %s/%s", tx.To(), tx.Value())
	}
	if resp.TxHash != tx.Hash().Hex() {
		t.Errorf("tx hash mismatch")
	}

	// Redirected recipient, inflated value, other chain, fee over cap,
	// and missing token are all refused.
	mutations := map[string]func(*signerRequest){
		"redirected to":  func(r *signerRequest) { r.ETH.To = key1ETH },
		"inflated value": func(r *signerRequest) { r.ETH.Value = "2000000000000000000" },
		"other chain":    func(r *signerRequest) { r.ETH.ChainID = 137 },
		"fee over cap":   func(r *signerRequest) { r.ETH.GasFeeCap = "100000000000" },
		"calldata":       func(r *signerRequest) { r.ETH.Data = "deadbeef" },
		"no token":       func(r *signerRequest) { r.ApprovalToken = "" },
	}
	for name, mut := range mutations {
		r := req
		eth := *req.ETH
		r.ETH = &eth
		mut(&r)
		if resp := handleSignerRequest(&r, box, now); resp.OK {
			t.Errorf("%s: signing should be refused", name)
		}
	}
	_ = common.HexToAddress // keep common import if assertions change
}

// TestSignerSubprocessEndToEnd runs the real child-process path: import
// and an approved TRON payment both spawn this test binary as signer.
func TestSignerSubprocessEndToEnd(t *testing.T) {
	svc := newTestService(t)
	svc.signerInProcess = false
	svc.SignerExecutable = os.Args[0]
	svc.signerArgs = []string{"-test.run=TestSignerHelperProcess", "--", "signer"}
	t.Setenv("TGAGENT_SIGNER_HELPER", "1")
	t.Setenv("TGAGENT_MASTER_KEY", base64.StdEncoding.EncodeToString(svc.sec.Key()))

	w, err := svc.CreateWallet("tron-sub", "tron", testKeyHard, "", "")
	if err != nil {
		t.Fatalf("create wallet via signer subprocess: %v", err)
	}
	if w.Address != hardhatTron {
		t.Fatalf("address = %s, want %s", w.Address, hardhatTron)
	}
	mock := &tronMock{recipientUSDT: big.NewInt(1)}
	node := httptest.NewServer(mock.handler(t, w.Address, key1Tron))
	defer node.Close()
	svc.tronGridURL = node.URL
	svc.providersOverride = []EnergyProvider{}

	intent, err := svc.ProposePayment(context.Background(), ProposeInput{
		WalletID: w.ID, Asset: "TRX", ToAddress: key1Tron, Amount: "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	done, err := svc.ApprovePayment(context.Background(), intent.ID)
	if err != nil {
		t.Fatalf("approve via signer subprocess: %v", err)
	}
	if done.Status != "confirmed" {
		t.Errorf("status = %s, want confirmed", done.Status)
	}
	verifyTronSignature(t, mock, w.Address)
}

// TestCallSignerFakeExecutable checks the parent protocol plumbing
// (request JSON on stdin, response JSON parsed, error propagation).
func TestCallSignerFakeExecutable(t *testing.T) {
	svc := newTestService(t)
	svc.signerInProcess = false
	dir := t.TempDir()
	stdinFile := filepath.Join(dir, "stdin.json")
	script := filepath.Join(dir, "fake-signer.sh")
	err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+stdinFile+"\n"+
		"echo '{\"ok\":true,\"address\":\"0xabc\"}'\n"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	svc.SignerExecutable = script
	svc.signerArgs = []string{"signer"}
	resp, err := svc.callSigner(context.Background(), &signerRequest{Op: "import", Chain: "eth", PrivKeyHex: testKey1})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Address != "0xabc" {
		t.Errorf("resp = %+v", resp)
	}
	sent, _ := os.ReadFile(stdinFile)
	var got signerRequest
	if err := json.Unmarshal(bytes.TrimSpace(sent), &got); err != nil || got.Op != "import" {
		t.Errorf("child received %q (err %v)", sent, err)
	}

	// Error response propagates as an error.
	err = os.WriteFile(script, []byte("#!/bin/sh\ncat > /dev/null\n"+
		"echo '{\"ok\":false,\"error\":\"signer: refusing\"}'\nexit 1\n"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.callSigner(context.Background(), &signerRequest{Op: "import"}); err == nil ||
		!strings.Contains(err.Error(), "refusing") {
		t.Errorf("error response err = %v", err)
	}
}
