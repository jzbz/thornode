package rpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrjson/v4"
)

func TestClientTLSCertVerification(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method != "getblockcount" {
			t.Errorf("unexpected method %q", req.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": 123456,
			"error":  nil,
			"id":     req.ID,
		})
	}))
	defer ts.Close()

	// Write the test server's self-signed certificate to a temporary rpc.cert file.
	certPath := filepath.Join(t.TempDir(), "rpc.cert")
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: ts.Certificate().Raw,
	})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}

	// 1. With valid rpc.cert, HTTPS call succeeds.
	c, err := NewClient(Config{
		Host:           ts.URL,
		User:           "thorchain",
		Pass:           "secret",
		TLSCertPath:    certPath,
		Timeout:        5 * time.Second,
		MaxRetries:     1,
		InitialBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient with cert: %v", err)
	}
	height, err := c.GetBlockCount(context.Background())
	if err != nil {
		t.Fatalf("GetBlockCount with valid cert failed: %v", err)
	}
	if height != 123456 {
		t.Fatalf("expected height 123456, got %d", height)
	}

	// 2. Without rpc.cert, self-signed HTTPS server MUST be rejected (no InsecureSkipVerify).
	cNoCert, err := NewClient(Config{
		Host:           ts.URL,
		Timeout:        5 * time.Second,
		MaxRetries:     2,
		InitialBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient without cert: %v", err)
	}
	if _, err := cNoCert.GetBlockCount(context.Background()); err == nil {
		t.Fatalf("expected TLS verification error without rpc.cert, got nil")
	}

	// 3. Invalid PEM cert file fails constructor immediately.
	badCert := filepath.Join(t.TempDir(), "bad.cert")
	if err := os.WriteFile(badCert, []byte("not a pem"), 0o600); err != nil {
		t.Fatalf("write bad cert: %v", err)
	}
	if _, err := NewClient(Config{Host: ts.URL, TLSCertPath: badCert}); err == nil {
		t.Fatalf("expected invalid PEM error, got nil")
	}
}

func TestClientMethodsAndAuth(t *testing.T) {
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("dcruser:dcrpass"))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != expectedAuth {
			t.Errorf("expected auth %q, got %q", expectedAuth, got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "getbestblockhash":
			result = "000000000000000000000000000000000000000000000000000000000000beef"
		case "getblockhash":
			if len(req.Params) != 1 || req.Params[0].(float64) != 100 {
				t.Errorf("getblockhash unexpected params: %#v", req.Params)
			}
			result = "0000000000000000000000000000000000000000000000000000000000000100"
		case "getblockheader":
			if len(req.Params) != 2 || req.Params[1] != true {
				t.Errorf("getblockheader unexpected params: %#v", req.Params)
			}
			result = map[string]any{
				"hash":              "0000000000000000000000000000000000000000000000000000000000000101",
				"previousblockhash": "0000000000000000000000000000000000000000000000000000000000000100",
				"height":            101,
				"confirmations":     2,
				"votebits":          1,
			}
		case "getblock":
			if len(req.Params) != 3 || req.Params[1] != true || req.Params[2] != true {
				t.Errorf("getblock unexpected params: %#v", req.Params)
			}
			result = map[string]any{
				"hash":   req.Params[0],
				"height": 100,
				"rawtx": []map[string]any{
					{"txid": "aaaa", "version": 1},
				},
			}
		case "getrawtransaction":
			if len(req.Params) != 2 || req.Params[1].(float64) != 1 {
				t.Errorf("getrawtransaction unexpected params: %#v", req.Params)
			}
			result = map[string]any{
				"txid":          req.Params[0],
				"confirmations": 5,
				"blockheight":   100,
			}
		case "gettxout":
			if len(req.Params) != 4 || req.Params[2].(float64) != 0 || req.Params[3] != false {
				t.Errorf("gettxout unexpected params: %#v", req.Params)
			}
			if req.Params[0] == "spent" {
				result = nil
			} else {
				result = map[string]any{
					"confirmations": 3,
					"value":         1.25,
					"scriptPubKey":  map[string]any{"version": 0, "hex": "76a914000000000000000000000000000000000000000088ac"},
				}
			}
		case "getblocksubsidy":
			if len(req.Params) != 2 || req.Params[0].(float64) != 1140000 || req.Params[1].(float64) != 5 {
				t.Errorf("getblocksubsidy unexpected params: %#v", req.Params)
			}
			result = map[string]any{"total": 495040000, "pow": 4950400, "pos": 440585600, "developer": 49504000}
		case "getrawmempool":
			result = []string{"tx1", "tx2"}
		case "sendrawtransaction":
			if len(req.Params) != 2 || req.Params[1] != true {
				t.Errorf("sendrawtransaction unexpected params: %#v", req.Params)
			}
			result = "deadbeef"
		default:
			t.Errorf("unexpected method %q", req.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil, "id": req.ID})
	}))
	defer ts.Close()

	c, err := NewClient(Config{
		Host:           ts.URL,
		User:           "dcruser",
		Pass:           "dcrpass",
		Timeout:        5 * time.Second,
		MaxRetries:     1,
		InitialBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	if h, err := c.GetBestBlockHash(ctx); err != nil || h == "" {
		t.Fatalf("GetBestBlockHash: %q, %v", h, err)
	}
	if h, err := c.GetBlockHash(ctx, 100); err != nil || h == "" {
		t.Fatalf("GetBlockHash: %q, %v", h, err)
	}
	hdr, err := c.GetBlockHeaderVerbose(ctx, "0000000000000000000000000000000000000000000000000000000000000101")
	if err != nil || hdr.VoteBits != 1 || hdr.Height != 101 {
		t.Fatalf("GetBlockHeaderVerbose: %+v, %v", hdr, err)
	}
	blk, err := c.GetBlockVerboseTx(ctx, "0000000000000000000000000000000000000000000000000000000000000100")
	if err != nil || len(blk.RawTx) != 1 || blk.RawTx[0].Txid != "aaaa" {
		t.Fatalf("GetBlockVerboseTx: %+v, %v", blk, err)
	}
	tx, err := c.GetRawTransactionVerbose(ctx, "aaaa")
	if err != nil || tx.Confirmations != 5 {
		t.Fatalf("GetRawTransactionVerbose: %+v, %v", tx, err)
	}
	utxo, err := c.GetTxOut(ctx, "unspent", 0, 0, false)
	if err != nil || utxo == nil || utxo.Confirmations != 3 || utxo.Value != 1.25 {
		t.Fatalf("GetTxOut unspent: %+v, %v", utxo, err)
	}
	spentUtxo, err := c.GetTxOut(ctx, "spent", 0, 0, false)
	if err != nil || spentUtxo != nil {
		t.Fatalf("GetTxOut spent expected (nil, nil), got (%+v, %v)", spentUtxo, err)
	}
	sub, err := c.GetBlockSubsidy(ctx, 1140000, 5)
	if err != nil || sub.Total != 495040000 {
		t.Fatalf("GetBlockSubsidy: %+v, %v", sub, err)
	}
	mp, err := c.GetRawMempool(ctx)
	if err != nil || len(mp) != 2 {
		t.Fatalf("GetRawMempool: %+v, %v", mp, err)
	}
	txid, err := c.SendRawTransaction(ctx, "01000000", true)
	if err != nil || txid != "deadbeef" {
		t.Fatalf("SendRawTransaction: %q, %v", txid, err)
	}
}

func TestClientRetryAndErrorClassification(t *testing.T) {
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := attempts.Add(1)
		switch req.Method {
		case "getblockcount":
			if n < 3 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": nil,
					"error":  map[string]any{"code": -32603, "message": "temporary internal error"},
					"id":     req.ID,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 42, "error": nil, "id": req.ID})
		case "getrawtransaction":
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": nil,
				"error":  map[string]any{"code": -5, "message": "No information available about transaction"},
				"id":     req.ID,
			})
		}
	}))
	defer ts.Close()

	c, err := NewClient(Config{
		Host:           ts.URL,
		Timeout:        5 * time.Second,
		MaxRetries:     4,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	h, err := c.GetBlockCount(context.Background())
	if err != nil || h != 42 {
		t.Fatalf("expected retry recovery to 42, got %d, %v", h, err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}

	// Definitive -5 error must NOT retry.
	attempts.Store(0)
	_, err = c.GetRawTransactionVerbose(context.Background(), "missing")
	if err == nil {
		t.Fatalf("expected error on missing tx")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt on definitive -5 error, got %d", attempts.Load())
	}
	if !IsTxNotFoundErr(err) {
		t.Fatalf("expected IsTxNotFoundErr=true for %v", err)
	}
	if errors.Is(ClassifyLookupError("lookup", err), ErrRetryableLookup) {
		t.Fatalf("definitive tx not found must not be retryable lookup error")
	}

	// -5 mentioning txindex must NOT be classified as definitive tx-not-found.
	txIndexErr := &dcrjson.RPCError{Code: dcrjson.ErrRPCNoTxInfo, Message: "The transaction index must be enabled with --txindex"}
	if IsTxNotFoundErr(txIndexErr) {
		t.Fatalf("txindex error must not be treated as tx not found")
	}

	// Transport/internal error MUST be retryable.
	if !errors.Is(ClassifyLookupError("lookup", errors.New("connection reset")), ErrRetryableLookup) {
		t.Fatalf("transport error must be classified as ErrRetryableLookup")
	}
	if !errors.Is(ClassifyLookupError("lookup", &dcrjson.RPCError{Code: errRPCInWarmup, Message: "loading"}), ErrRetryableLookup) {
		t.Fatalf("warmup error must be classified as ErrRetryableLookup")
	}

	// Duplicate tx and block-not-found classifiers.
	if !IsDuplicateTxErr(&dcrjson.RPCError{Code: dcrjson.ErrRPCDuplicateTx, Message: "dup"}) {
		t.Fatalf("expected ErrRPCDuplicateTx to match IsDuplicateTxErr")
	}
	if !IsDuplicateTxErr(&dcrjson.RPCError{Code: dcrjson.ErrRPCVerify, Message: "already have transaction abc"}) {
		t.Fatalf("expected duplicate phrase to match IsDuplicateTxErr")
	}
	if !IsBlockNotFoundErr(&dcrjson.RPCError{Code: dcrjson.ErrRPCOutOfRange, Message: "Block number out of range"}) {
		t.Fatalf("expected out-of-range to match IsBlockNotFoundErr")
	}
}
