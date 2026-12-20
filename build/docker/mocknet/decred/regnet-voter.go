package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/decred/dcrd/blockchain/v5/chaingen"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrutil/v4"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"github.com/decred/dcrd/wire"
)

const (
	// Deterministic regnet P2PKH address for the mocknet master mnemonic
	// ("master ... notice" at m/44'/931'/0'/0/0).
	defaultMasterAddr = "RsDv2wa4mz77MyAuDJrzXjqyF5Ht1Fnn65k"

	// Target master funding across multiple independent confirmed UTXOs so
	// simulation startup can fund all user accounts without waiting on change.
	defaultMasterTargetDCR = 3000
	utxoSplitsPerFundTx    = 1
	fundingTxFeeAtoms      = int64(10_000)
)

type rpcClient struct {
	endpoint string
	user     string
	pass     string
	http     *http.Client
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rawTxVerbose struct {
	TxID        string `json:"txid"`
	BlockHeight int64  `json:"blockheight"`
	BlockIndex  uint32 `json:"blockindex"`
	Vout        []struct {
		Value float64 `json:"value"`
		N     uint32  `json:"n"`
	} `json:"vout"`
}

func newRPCClient(host, user, pass, certPath string) (*rpcClient, error) {
	endpoint := host
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}

	transport := &http.Transport{}
	if strings.HasPrefix(endpoint, "https://") {
		pemBytes, err := os.ReadFile(certPath)
		if err != nil {
			return nil, fmt.Errorf("read tls cert %s: %w", certPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse tls cert %s", certPath)
		}
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		}
	}

	return &rpcClient{
		endpoint: endpoint,
		user:     user,
		pass:     pass,
		http: &http.Client{
			Transport: transport,
			Timeout:   15 * time.Second,
		},
	}, nil
}

func (c *rpcClient) call(ctx context.Context, method string, params []any, out any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(rpcRequest{
		JSONRPC: "1.0",
		ID:      1,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.user, c.pass)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && len(raw) == 0 {
		return fmt.Errorf("rpc %s: http status %d", method, resp.StatusCode)
	}

	var parsed rpcResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("rpc %s decode (status %d): %w", method, resp.StatusCode, err)
	}
	if parsed.Error != nil {
		return fmt.Errorf("rpc %s error %d: %s", method, parsed.Error.Code, parsed.Error.Message)
	}
	if out != nil && len(parsed.Result) > 0 && string(parsed.Result) != "null" {
		if err := json.Unmarshal(parsed.Result, out); err != nil {
			return fmt.Errorf("rpc %s result decode: %w", method, err)
		}
	}
	return nil
}

func (c *rpcClient) getBlockCount(ctx context.Context) (int64, error) {
	var h int64
	if err := c.call(ctx, "getblockcount", nil, &h); err != nil {
		return 0, err
	}
	return h, nil
}

func (c *rpcClient) getRawMempool(ctx context.Context) ([]string, error) {
	var txids []string
	if err := c.call(ctx, "getrawmempool", []any{false, "regular"}, &txids); err != nil {
		return nil, err
	}
	return txids, nil
}

func (c *rpcClient) getRawTxHex(ctx context.Context, txid string) (string, error) {
	var rawHex string
	if err := c.call(ctx, "getrawtransaction", []any{txid, 0}, &rawHex); err != nil {
		return "", err
	}
	return rawHex, nil
}

func (c *rpcClient) getRawTxVerbose(ctx context.Context, txid string) (*rawTxVerbose, error) {
	var out rawTxVerbose
	if err := c.call(ctx, "getrawtransaction", []any{txid, 1}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *rpcClient) submitBlock(ctx context.Context, blk *wire.MsgBlock) error {
	var buf bytes.Buffer
	if err := blk.Serialize(&buf); err != nil {
		return fmt.Errorf("serialize block %d: %w", blk.Header.Height, err)
	}
	var res any
	if err := c.call(ctx, "submitblock", []any{hex.EncodeToString(buf.Bytes())}, &res); err != nil {
		return fmt.Errorf("submitblock height %d: %w", blk.Header.Height, err)
	}
	if res != nil {
		return fmt.Errorf("submitblock height %d rejected: %v", blk.Header.Height, res)
	}
	return nil
}

type voter struct {
	mu                sync.Mutex
	params            *chaincfg.Params
	rpc               *rpcClient
	gen               *chaingen.Generator
	blockSeq          int64
	tipName           string
	masterAddr        string
	masterScript      []byte
	masterTargetAtoms int64
	masterFundedAtoms int64
	masterUTXOs       int
	disapproveNext    bool
	// pendingCoinbase holds the tip block whose coinbase outs will only be saved
	// once the following block approves it (VoteBits & 1 == 1), ensuring a
	// disapproved block's invalidated coinbase is never spent for future tickets.
	coinbaseQueue [][]chaingen.SpendableOut
	pendingOuts   []chaingen.SpendableOut
	ready         bool
}

func newVoter(params *chaincfg.Params, rpc *rpcClient, masterAddr string, masterTargetDCR int64) (*voter, error) {
	decoded, err := stdaddr.DecodeAddress(masterAddr, params)
	if err != nil {
		return nil, fmt.Errorf("decode master address %q: %w", masterAddr, err)
	}
	ver, script := decoded.PaymentScript()
	if ver != 0 {
		return nil, fmt.Errorf("unsupported master address script version %d", ver)
	}
	gen, err := chaingen.MakeGenerator(params)
	if err != nil {
		return nil, fmt.Errorf("chaingen.MakeGenerator: %w", err)
	}
	return &voter{
		params:            params,
		rpc:               rpc,
		gen:               &gen,
		masterAddr:        masterAddr,
		masterScript:      script,
		masterTargetAtoms: masterTargetDCR * int64(dcrutil.AtomsPerCoin),
	}, nil
}

func (v *voter) pushCoinbaseOutsFromTip() []chaingen.SpendableOut {
	tip := v.gen.Tip()
	coinbase := tip.Transactions[0]
	// Under chaingen's original treasury semantics, coinbase output 0 is the
	// dev/treasury P2SH output, output 1 is the OP_RETURN commitment, and
	// outputs 2..7 are the 6 OP_TRUE PoW reward outputs (matching
	// Generator.SaveTipCoinbaseOuts).
	outs := make([]chaingen.SpendableOut, 0, 6)
	for i := uint32(2); i < uint32(len(coinbase.TxOut)); i++ {
		if coinbase.TxOut[i].Value == 0 {
			continue
		}
		outs = append(outs, chaingen.MakeSpendableOut(tip, 0, i))
	}
	return outs
}

func (v *voter) popMatureCoinbaseOuts() []chaingen.SpendableOut {
	if len(v.coinbaseQueue) == 0 {
		return nil
	}
	outs := v.coinbaseQueue[0]
	v.coinbaseQueue = v.coinbaseQueue[1:]
	return outs
}

func (v *voter) bootstrap(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	height, err := v.rpc.getBlockCount(ctx)
	if err != nil {
		return fmt.Errorf("getblockcount: %w", err)
	}
	if height > 0 {
		return fmt.Errorf("dcrd regnet already at height %d (expected fresh height 0 for chaingen voter)", height)
	}

	// Block 1: premine / initial block.
	b1 := v.gen.CreateBlockOne("b1", 0)
	if err := v.rpc.submitBlock(ctx, b1); err != nil {
		return err
	}
	v.tipName = "b1"

	// Mature coinbase warmup blocks (height 2 .. CoinbaseMaturity+1).
	for i := uint16(0); i < v.params.CoinbaseMaturity; i++ {
		name := fmt.Sprintf("bm%d", i+2)
		blk := v.gen.NextBlock(name, nil, nil)
		if err := v.rpc.submitBlock(ctx, blk); err != nil {
			return err
		}
		v.tipName = name
		v.coinbaseQueue = append(v.coinbaseQueue, v.pushCoinbaseOutsFromTip())
	}

	// Fill ticket pool and advance past StakeValidationHeight while funding the
	// mocknet master address from mature coinbases.
	targetPoolSize := int(v.params.TicketPoolSize) * int(v.params.TicketsPerBlock)
	ticketsPurchased := 0
	minBootstrapHeight := v.params.StakeValidationHeight + 6

	for {
		curHeight := int64(v.gen.Tip().Header.Height)
		if curHeight >= minBootstrapHeight && v.masterFundedAtoms >= v.masterTargetAtoms {
			break
		}

		outs := v.popMatureCoinbaseOuts()
		if len(outs) == 0 {
			return fmt.Errorf("coinbase queue exhausted at height %d", curHeight)
		}

		var ticketOuts []chaingen.SpendableOut
		if ticketsPurchased < targetPoolSize || curHeight >= v.params.StakeValidationHeight-1 {
			ticketOuts = outs[1:]
			ticketsPurchased += len(ticketOuts)
		}

		var fundTx *wire.MsgTx
		var fundedAmount int64
		var fundedOutputs int
		if v.masterFundedAtoms < v.masterTargetAtoms && curHeight >= v.params.StakeValidationHeight {
			fundTx, fundedAmount, fundedOutputs = v.buildMasterFundTx(&outs[0])
		}

		name := fmt.Sprintf("boot%d", curHeight+1)
		var mungers []func(*wire.MsgBlock)
		if fundTx != nil {
			mungers = append(mungers, func(b *wire.MsgBlock) {
				b.AddTransaction(fundTx)
			})
		}

		blk := v.gen.NextBlock(name, nil, ticketOuts, mungers...)
		if err := v.rpc.submitBlock(ctx, blk); err != nil {
			return err
		}
		v.tipName = name
		if v.pendingOuts != nil {
			v.coinbaseQueue = append(v.coinbaseQueue, v.pendingOuts)
		}
		v.pendingOuts = v.pushCoinbaseOutsFromTip()
		if fundTx != nil {
			v.masterFundedAtoms += fundedAmount
			v.masterUTXOs += fundedOutputs
		}
	}

	// Mine two extra PoS-approved blocks so the last master funding tx is
	// PoS-approved and confirmed before readiness is advertised.
	for i := 0; i < 2; i++ {
		if _, _, err := v.mineOneLocked(ctx, false); err != nil {
			return err
		}
	}

	v.ready = true
	log.Printf("regnet voter ready: height=%d hash=%s master=%s funded=%.8f DCR (%d UTXOs)",
		v.gen.Tip().Header.Height,
		v.gen.Tip().BlockHash(),
		v.masterAddr,
		float64(v.masterFundedAtoms)/float64(dcrutil.AtomsPerCoin),
		v.masterUTXOs,
	)
	return nil
}

func (v *voter) buildMasterFundTx(coinbaseOut *chaingen.SpendableOut) (*wire.MsgTx, int64, int) {
	tx := v.gen.CreateSpendTx(coinbaseOut, dcrutil.Amount(fundingTxFeeAtoms))
	if len(tx.TxOut) == 0 || tx.TxOut[0].Value <= fundingTxFeeAtoms {
		return nil, 0, 0
	}
	total := tx.TxOut[0].Value
	splits := utxoSplitsPerFundTx
	each := total / int64(splits)
	if each < 100_000 {
		splits = 1
		each = total
	}
	tx.TxOut = make([]*wire.TxOut, 0, splits)
	remaining := total
	for i := 0; i < splits; i++ {
		val := each
		if i == splits-1 {
			val = remaining
		}
		remaining -= val
		tx.TxOut = append(tx.TxOut, &wire.TxOut{
			Value:    val,
			Version:  0,
			PkScript: v.masterScript,
		})
	}
	return tx, total, len(tx.TxOut)
}

func (v *voter) fetchMempoolTxs(ctx context.Context) []*wire.MsgTx {
	txids, err := v.rpc.getRawMempool(ctx)
	if err != nil || len(txids) == 0 {
		return nil
	}

	var txs []*wire.MsgTx
	for _, txid := range txids {
		rawHex, err := v.rpc.getRawTxHex(ctx, txid)
		if err != nil {
			continue
		}
		rawBytes, err := hex.DecodeString(rawHex)
		if err != nil {
			continue
		}
		msgTx := wire.NewMsgTx()
		if err := msgTx.Deserialize(bytes.NewReader(rawBytes)); err != nil {
			continue
		}

		// Populate fraud proofs from confirmed parent transactions. Any tx
		// spending an unconfirmed mempool parent is deferred to the next block.
		ready := true
		for i, in := range msgTx.TxIn {
			prev, err := v.rpc.getRawTxVerbose(ctx, in.PreviousOutPoint.Hash.String())
			if err != nil || prev.BlockHeight <= 0 {
				ready = false
				break
			}
			msgTx.TxIn[i].BlockHeight = uint32(prev.BlockHeight)
			msgTx.TxIn[i].BlockIndex = prev.BlockIndex
			if int(in.PreviousOutPoint.Index) < len(prev.Vout) {
				amt, amtErr := dcrutil.NewAmount(prev.Vout[in.PreviousOutPoint.Index].Value)
				if amtErr == nil {
					msgTx.TxIn[i].ValueIn = int64(amt)
				}
			}
		}
		if ready {
			txs = append(txs, msgTx)
		}
	}
	return txs
}

func (v *voter) mineOne(ctx context.Context, includeMempool bool) (*wire.MsgBlock, int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mineOneLocked(ctx, includeMempool)
}

func (v *voter) mineOneLocked(ctx context.Context, includeMempool bool) (*wire.MsgBlock, int, error) {
	prevTip := v.tipName
	outs := v.popMatureCoinbaseOuts()
	if len(outs) == 0 {
		return nil, 0, errors.New("mature coinbase queue empty")
	}
	ticketOuts := outs[1:]

	disapprove := v.disapproveNext
	v.disapproveNext = false

	var mempoolTxs []*wire.MsgTx
	if includeMempool {
		mempoolTxs = v.fetchMempoolTxs(ctx)
	}

	buildAndSubmit := func(txs []*wire.MsgTx) (*wire.MsgBlock, error) {
		v.blockSeq++
		name := fmt.Sprintf("m%d", v.blockSeq)
		var mungers []func(*wire.MsgBlock)
		if disapprove {
			mungers = append(mungers, func(b *wire.MsgBlock) {
				v.gen.ReplaceVoteBits(0x0000)(b)
				b.Header.VoteBits = 0x0000
			})
		}
		for _, tx := range txs {
			txCopy := tx.Copy()
			mungers = append(mungers, func(b *wire.MsgBlock) {
				b.AddTransaction(txCopy)
			})
		}
		blk := v.gen.NextBlock(name, nil, ticketOuts, mungers...)
		if err := v.rpc.submitBlock(ctx, blk); err != nil {
			v.gen.SetTip(prevTip)
			return nil, err
		}
		v.tipName = name
		return blk, nil
	}

	blk, err := buildAndSubmit(mempoolTxs)
	included := len(mempoolTxs)
	if err != nil && len(mempoolTxs) > 0 {
		log.Printf("submitblock with %d mempool txs failed (%v); retrying empty approved block", len(mempoolTxs), err)
		blk, err = buildAndSubmit(nil)
		included = 0
	}
	if err != nil {
		// Return unused coinbase outs to the front of the queue on failure.
		v.coinbaseQueue = append([][]chaingen.SpendableOut{outs}, v.coinbaseQueue...)
		return nil, 0, err
	}

	// Only push the previous block's coinbase outputs into the spendable queue
	// when this block's PoS votes approved it (VoteBits & 1 == 1).
	if !disapprove && v.pendingOuts != nil {
		v.coinbaseQueue = append(v.coinbaseQueue, v.pendingOuts)
	}
	v.pendingOuts = v.pushCoinbaseOutsFromTip()

	if disapprove {
		log.Printf("mined DISAPPROVAL block height=%d hash=%s (VoteBits=0x0000)", blk.Header.Height, blk.BlockHash())
	} else if included > 0 {
		log.Printf("mined block height=%d hash=%s txs=%d (VoteBits=0x0001)", blk.Header.Height, blk.BlockHash(), included)
	}
	return blk, included, nil
}

func (v *voter) statusJSON() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()

	height := uint32(0)
	hash := ""
	if tip := v.gen.Tip(); tip != nil {
		height = tip.Header.Height
		hash = tip.BlockHash().String()
	}
	payload, _ := json.Marshal(map[string]any{
		"ready":               v.ready,
		"height":              height,
		"hash":                hash,
		"master_address":      v.masterAddr,
		"master_funded_atoms": v.masterFundedAtoms,
		"master_utxos":        v.masterUTXOs,
		"disapprove_next":     v.disapproveNext,
	})
	return payload
}

func parseBlockTime(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

func envOr(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

func waitForDCRD(ctx context.Context, host, user, pass, certPath string) (*rpcClient, error) {
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		client, err := newRPCClient(host, user, pass, certPath)
		if err == nil {
			if _, err = client.getBlockCount(ctx); err == nil {
				return client, nil
			}
		}
		lastErr = err
		time.Sleep(250 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for dcrd RPC at %s: %w", host, lastErr)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rpcHost := envOr("DCRD_RPC_HOST", "127.0.0.1:19561")
	rpcUser := envOr("DCRD_RPC_USER", "thorchain")
	rpcPass := envOr("DCRD_RPC_PASS", "password")
	certPath := envOr("DCRD_RPC_CERT", "/var/data/decred/rpc.cert")
	masterAddr := envOr("DCR_MASTER_ADDR", defaultMasterAddr)
	ctlListen := envOr("DCR_VOTER_CTL_LISTEN", "")
	blockTime := parseBlockTime(os.Getenv("BLOCK_TIME"), 2*time.Second)

	targetDCR := int64(defaultMasterTargetDCR)
	if raw := strings.TrimSpace(os.Getenv("DCR_MASTER_TARGET_DCR")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			targetDCR = parsed
		}
	}

	rpc, err := waitForDCRD(ctx, rpcHost, rpcUser, rpcPass, certPath)
	if err != nil {
		log.Fatalf("dcrd connect failed: %v", err)
	}

	v, err := newVoter(chaincfg.RegNetParams(), rpc, masterAddr, targetDCR)
	if err != nil {
		log.Fatalf("init regnet voter: %v", err)
	}

	if ctlListen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(v.statusJSON())
		})
		mux.HandleFunc("/disapprove-next", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			v.mu.Lock()
			v.disapproveNext = true
			v.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(v.statusJSON())
		})
		mux.HandleFunc("/mine", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			blk, txs, mineErr := v.mineOne(r.Context(), true)
			if mineErr != nil {
				http.Error(w, mineErr.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"height": blk.Header.Height,
				"hash":   blk.BlockHash().String(),
				"txs":    txs,
			})
		})

		srv := &http.Server{Addr: ctlListen, Handler: mux}
		go func() {
			log.Printf("regnet voter control HTTP listening on %s", ctlListen)
			if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				log.Printf("control server error: %v", serveErr)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}

	if err := v.bootstrap(ctx); err != nil {
		log.Fatalf("regnet bootstrap failed: %v", err)
	}

	ticker := time.NewTicker(blockTime)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("regnet voter shutting down")
			return
		case <-ticker.C:
			if _, _, err := v.mineOne(ctx, true); err != nil {
				log.Printf("mine tick error: %v", err)
			}
		}
	}
}
