package wallet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/curve25519"
)

func TestWCMissingProjectID(t *testing.T) {
	t.Setenv("TGAGENT_WC_PROJECT_ID", "")
	t.Setenv("WALLETCONNECT_PROJECT_ID", "")
	svc := newTestService(t)
	_, err := svc.RequestWCPayment(context.Background(), WCRequestInput{
		Chain: "eth", Token: "USDT", ToAddress: "0x1111111111111111111111111111111111111111", Amount: "10",
	})
	if err == nil || !strings.Contains(err.Error(), "Project ID") {
		t.Fatalf("expected missing Project ID error, got: %v", err)
	}
}

func TestWCEnvelopeAndSessionKeyDerivation(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	msg := []byte(`{"id":1,"jsonrpc":"2.0","method":"test"}`)
	enc, err := wcEncryptType0(key, msg)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := wcDecryptType0(key, enc)
	if err != nil {
		t.Fatal(err)
	}
	if string(dec) != string(msg) {
		t.Fatalf("got %q want %q", dec, msg)
	}

	// X25519 + HKDF symmetry between proposer and responder
	privA, privB := make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(privA)
	_, _ = rand.Read(privB)
	pubA, _ := curve25519.X25519(privA, curve25519.Basepoint)
	pubB, _ := curve25519.X25519(privB, curve25519.Basepoint)

	skA, topicA, err := wcDeriveSessionKey(privA, pubB)
	if err != nil {
		t.Fatal(err)
	}
	skB, topicB, err := wcDeriveSessionKey(privB, pubA)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(skA) != hex.EncodeToString(skB) || topicA != topicB {
		t.Fatalf("session key mismatch: %s vs %s", topicA, topicB)
	}

	jwtTok, err := buildWCRelayAuthJWT("wss://relay.walletconnect.com", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(jwtTok, ".")) != 3 {
		t.Fatalf("invalid JWT: %s", jwtTok)
	}
}

func TestWalletConnectEndToEndFlow(t *testing.T) {
	runFlow := func(t *testing.T, rejectTx bool) {
		svc := newTestService(t)
		svc.DataDir = t.TempDir()
		_ = svc.st.SetSetting("walletconnect_project_id", "test-project-id")

		var (
			mu       sync.Mutex
			seenReqs []map[string]any
			statuses []string
			doneCh   = make(chan *WCPaymentRequest, 1)
		)
		svc.WCOnUpdate = func(req *WCPaymentRequest) {
			mu.Lock()
			statuses = append(statuses, req.Status)
			mu.Unlock()
			if req.Status == "submitted" || req.Status == "rejected" || req.Status == "failed" {
				select {
				case doneCh <- req:
				default:
				}
			}
		}

		// Capture pairingSymKey from the created request URI so mock wallet can "scan" the QR code
		symKeyCh := make(chan []byte, 1)
		upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			// The read loop and the background proposal handler share this connection.
			var writeMu sync.Mutex
			writeJSON := func(v any) error {
				writeMu.Lock()
				defer writeMu.Unlock()
				return conn.WriteJSON(v)
			}

			var pairingTopic, sessionTopic string
			var pairingSymKey, sessionSymKey []byte
			var proposeMsg string

			walletPriv := make([]byte, 32)
			_, _ = rand.Read(walletPriv)
			walletPub, _ := curve25519.X25519(walletPriv, curve25519.Basepoint)

			push := func(topic string, symKey []byte, payload any) {
				raw, _ := json.Marshal(payload)
				enc, _ := wcEncryptType0(symKey, raw)
				_ = writeJSON(map[string]any{
					"id":      nextWCRPCID(),
					"jsonrpc": "2.0",
					"method":  "irn_subscription",
					"params": map[string]any{
						"id":   "sub1",
						"data": map[string]any{"topic": topic, "message": enc},
					},
				})
			}

			// Wait for symKey in background once propose arrives
			handlePropose := func() {
				pairingSymKey = <-symKeyCh
				plain, err := wcDecryptType0(pairingSymKey, proposeMsg)
				if err != nil {
					return
				}
				var prop wcRPCMsg
				_ = json.Unmarshal(plain, &prop)
				var pp struct {
					Proposer struct {
						PublicKey string `json:"publicKey"`
					} `json:"proposer"`
				}
				_ = json.Unmarshal(prop.Params, &pp)
				dappPub, _ := hex.DecodeString(pp.Proposer.PublicKey)
				sessionSymKey, sessionTopic, _ = wcDeriveSessionKey(walletPriv, dappPub)

				// Send wc_sessionPropose response on pairingTopic
				push(pairingTopic, pairingSymKey, map[string]any{
					"id":      prop.ID,
					"jsonrpc": "2.0",
					"result": map[string]any{
						"relay":              map[string]string{"protocol": "irn"},
						"responderPublicKey": hex.EncodeToString(walletPub),
					},
				})
			}

			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var rpc wcRPCMsg
				if json.Unmarshal(data, &rpc) != nil {
					continue
				}
				if rpc.Method == "irn_subscribe" {
					var p struct {
						Topic string `json:"topic"`
					}
					_ = json.Unmarshal(rpc.Params, &p)
					_ = writeJSON(map[string]any{"id": rpc.ID, "jsonrpc": "2.0", "result": "ok"})
					if pairingTopic == "" {
						pairingTopic = p.Topic
					} else if sessionTopic != "" && p.Topic == sessionTopic {
						push(sessionTopic, sessionSymKey, map[string]any{
							"id":      nextWCRPCID(),
							"jsonrpc": "2.0",
							"method":  "wc_sessionSettle",
							"params": map[string]any{
								"namespaces": map[string]any{
									"eip155": map[string]any{
										"accounts": []string{"eip155:1:0x2222222222222222222222222222222222222222"},
									},
								},
							},
						})
					}
				} else if rpc.Method == "irn_publish" {
					var p struct {
						Topic   string `json:"topic"`
						Message string `json:"message"`
						Tag     int    `json:"tag"`
					}
					_ = json.Unmarshal(rpc.Params, &p)
					_ = writeJSON(map[string]any{"id": rpc.ID, "jsonrpc": "2.0", "result": true})
					if p.Topic == pairingTopic && p.Tag == wcTagSessionPropose {
						proposeMsg = p.Message
						go handlePropose()
					} else if p.Topic == sessionTopic && p.Tag == wcTagSessionRequest {
						plain, err := wcDecryptType0(sessionSymKey, p.Message)
						if err != nil {
							continue
						}
						var inner wcRPCMsg
						_ = json.Unmarshal(plain, &inner)
						var reqParams map[string]any
						_ = json.Unmarshal(inner.Params, &reqParams)
						mu.Lock()
						seenReqs = append(seenReqs, reqParams)
						mu.Unlock()
						if rejectTx {
							push(sessionTopic, sessionSymKey, map[string]any{
								"id":      inner.ID,
								"jsonrpc": "2.0",
								"error":   map[string]any{"code": 4001, "message": "User rejected the request"},
							})
						} else {
							push(sessionTopic, sessionSymKey, map[string]any{
								"id":      inner.ID,
								"jsonrpc": "2.0",
								"result":  "0xdeadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678",
							})
						}
					}
				}
			}
		}))
		defer srv.Close()

		svc.WCRelayURL = "ws" + strings.TrimPrefix(srv.URL, "http")

		req, err := svc.RequestWCPayment(context.Background(), WCRequestInput{
			AccountID: "acct1",
			ChatID:    12345,
			Chain:     "eth",
			Token:     "USDT",
			ToAddress: "0x1111111111111111111111111111111111111111",
			Amount:    "25.5",
			Memo:      "server renewal",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(req.WCURI, "wc:") || !strings.Contains(req.WCURI, "@2?relay-protocol=irn&symKey=") {
			t.Fatalf("unexpected wc_uri: %s", req.WCURI)
		}
		if req.QRPath == "" {
			t.Fatal("expected QR PNG to be generated")
		}
		if info, err := os.Stat(req.QRPath); err != nil || info.Size() == 0 {
			t.Fatalf("QR file invalid: %v", err)
		}
		if req.DeepLinks["metamask"] == "" || req.DeepLinks["trust"] == "" {
			t.Fatalf("missing deep links: %+v", req.DeepLinks)
		}

		// Simulate wallet scanning QR code by extracting symKey from wc_uri
		symHex := strings.Split(strings.Split(req.WCURI, "symKey=")[1], "&")[0]
		symBytes, _ := hex.DecodeString(symHex)
		symKeyCh <- symBytes

		select {
		case finalReq := <-doneCh:
			if rejectTx {
				if finalReq.Status != "rejected" {
					t.Fatalf("got status %q want rejected", finalReq.Status)
				}
			} else {
				if finalReq.Status != "submitted" {
					t.Fatalf("got status %q want submitted (err=%s)", finalReq.Status, finalReq.Error)
				}
				if finalReq.TxHash != "0xdeadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678" {
					t.Fatalf("unexpected tx_hash: %s", finalReq.TxHash)
				}
				if !strings.Contains(finalReq.ExplorerURL, "etherscan.io/tx/0xdeadbeef") {
					t.Fatalf("unexpected explorer url: %s", finalReq.ExplorerURL)
				}
				if finalReq.WalletAddress != "0x2222222222222222222222222222222222222222" {
					t.Fatalf("unexpected wallet_address: %s", finalReq.WalletAddress)
				}
				mu.Lock()
				if len(seenReqs) != 1 {
					t.Fatalf("expected 1 wc_sessionRequest, got %d", len(seenReqs))
				}
				reqBytes, _ := json.Marshal(seenReqs[0])
				mu.Unlock()
				// Verify ERC-20 transfer selector (0xa9059cbb) and USDT contract address
				if !strings.Contains(string(reqBytes), "0xa9059cbb") || !strings.Contains(strings.ToLower(string(reqBytes)), strings.ToLower(ethUSDTContract)) {
					t.Fatalf("expected ERC-20 USDT transfer calldata, got: %s", string(reqBytes))
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for WalletConnect flow to finish")
		}
	}

	t.Run("ApproveERC20", func(t *testing.T) { runFlow(t, false) })
	t.Run("UserRejected", func(t *testing.T) { runFlow(t, true) })
}

func TestWalletConnectCancel(t *testing.T) {
	svc := newTestService(t)
	svc.DataDir = t.TempDir()
	_ = svc.st.SetSetting("walletconnect_project_id", "test-project-id")

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	svc.WCRelayURL = "ws" + strings.TrimPrefix(srv.URL, "http")

	req, err := svc.RequestWCPayment(context.Background(), WCRequestInput{
		Chain: "bsc", Token: "BNB", ToAddress: "0x1111111111111111111111111111111111111111", Amount: "0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := svc.CancelWCPayment(req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != "cancelled" {
		t.Fatalf("got status %q want cancelled", cancelled.Status)
	}
	if _, err := svc.CancelWCPayment(req.ID); err == nil {
		t.Fatal("double cancel should fail")
	}
}
