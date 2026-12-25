package core

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrjson/v4"
	dcrtypes "github.com/decred/dcrd/rpc/jsonrpc/types/v4"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/txscript/v4/stdscript"
	"github.com/decred/dcrd/wire"
	"github.com/rs/zerolog"

	btypes "gitlab.com/thorchain/thornode/v3/bifrost/blockscanner/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

type staticVaults map[string]struct{}

func (v staticVaults) IsVaultAddress(addr string) bool {
	_, ok := v[addr]
	return ok
}

func (v staticVaults) VaultAddresses() []string {
	out := make([]string, 0, len(v))
	for a := range v {
		out = append(out, a)
	}
	return out
}

type mockDCRRPC struct {
	mu            sync.RWMutex
	tip           int64
	hashes        map[int64]string
	headers       map[string]*dcrtypes.GetBlockHeaderVerboseResult
	blocks        map[string]*dcrtypes.GetBlockVerboseResult
	txs           map[string]*dcrtypes.TxRawResult
	txouts        map[string]*dcrtypes.GetTxOutResult
	mempool       []string
	txDelay       time.Duration
	blockCountErr error
	mempoolErr    error
	txErr         map[string]error
	headerErr     map[string]error
	txoutErr      map[string]error
}

func newMockRPC() *mockDCRRPC {
	return &mockDCRRPC{
		hashes:  make(map[int64]string),
		headers: make(map[string]*dcrtypes.GetBlockHeaderVerboseResult),
		blocks:  make(map[string]*dcrtypes.GetBlockVerboseResult),
		txs:     make(map[string]*dcrtypes.TxRawResult),
		txouts:  make(map[string]*dcrtypes.GetTxOutResult),
	}
}

var _ rpc.DCRRPC = (*mockDCRRPC)(nil)

func (m *mockDCRRPC) GetBlockCount(_ context.Context) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.blockCountErr != nil {
		return 0, m.blockCountErr
	}
	return m.tip, nil
}

func (m *mockDCRRPC) GetBestBlockHash(_ context.Context) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hashes[m.tip], nil
}

func (m *mockDCRRPC) GetBlockHash(_ context.Context, height int64) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.hashes[height]
	if !ok {
		return "", &dcrjson.RPCError{Code: dcrjson.ErrRPCOutOfRange, Message: "Block number out of range"}
	}
	return h, nil
}

func (m *mockDCRRPC) GetBlockHeaderVerbose(_ context.Context, hash string) (*dcrtypes.GetBlockHeaderVerboseResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := m.headerErr[hash]; err != nil {
		return nil, err
	}
	hdr, ok := m.headers[hash]
	if !ok {
		return nil, &dcrjson.RPCError{Code: dcrjson.ErrRPCBlockNotFound, Message: "Block not found"}
	}
	cp := *hdr
	return &cp, nil
}

func (m *mockDCRRPC) GetBlockVerboseTx(_ context.Context, hash string) (*dcrtypes.GetBlockVerboseResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	blk, ok := m.blocks[hash]
	if !ok {
		return nil, &dcrjson.RPCError{Code: dcrjson.ErrRPCBlockNotFound, Message: "Block not found"}
	}
	cp := *blk
	return &cp, nil
}

func (m *mockDCRRPC) GetBlockVerbose(ctx context.Context, hash string) (*dcrtypes.GetBlockVerboseResult, error) {
	return m.GetBlockVerboseTx(ctx, hash)
}

func (m *mockDCRRPC) GetRawTransactionVerbose(_ context.Context, txid string) (*dcrtypes.TxRawResult, error) {
	m.mu.RLock()
	delay := m.txDelay
	customErr := m.txErr[txid]
	tx, ok := m.txs[txid]
	m.mu.RUnlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if customErr != nil {
		return nil, customErr
	}
	if !ok {
		return nil, &dcrjson.RPCError{Code: dcrjson.ErrRPCNoTxInfo, Message: "No information available about transaction"}
	}
	cp := *tx
	return &cp, nil
}

func (m *mockDCRRPC) GetTxOut(_ context.Context, txid string, vout uint32, _ int8, _ bool) (*dcrtypes.GetTxOutResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := fmt.Sprintf("%s:%d", txid, vout)
	if err := m.txoutErr[key]; err != nil {
		return nil, err
	}
	res := m.txouts[key]
	if res == nil {
		return nil, nil
	}
	cp := *res
	return &cp, nil
}

func (m *mockDCRRPC) GetBlockSubsidy(_ context.Context, _ int64, _ uint16) (*dcrtypes.GetBlockSubsidyResult, error) {
	return &dcrtypes.GetBlockSubsidyResult{Total: 495040000}, nil
}

func (m *mockDCRRPC) GetRawMempool(_ context.Context) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.mempoolErr != nil {
		return nil, m.mempoolErr
	}
	return append([]string(nil), m.mempool...), nil
}

func (m *mockDCRRPC) SendRawTransaction(_ context.Context, _ string, _ bool) (string, error) {
	return makeFakeTxID(0xef), nil
}

func (m *mockDCRRPC) GetBlockChainInfo(_ context.Context) (*dcrtypes.GetBlockChainInfoResult, error) {
	return &dcrtypes.GetBlockChainInfoResult{Blocks: m.tip}, nil
}

func TestExtractMemoRules(t *testing.T) {
	params := chaincfg.MainNetParams()

	makeNullOut := func(data []byte, ver uint16) dcrtypes.Vout {
		script, err := stdscript.ProvablyPruneableScriptV0(data)
		if err != nil {
			t.Fatalf("ProvablyPruneableScriptV0: %v", err)
		}
		return dcrtypes.Vout{
			Version:      ver,
			ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(script), Version: ver},
		}
	}

	// 1. Single 70-byte push (< 75 B)
	m70 := "=:THOR.RUNE:thor1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"
	got, bad := ExtractMemo(&dcrtypes.TxRawResult{Vout: []dcrtypes.Vout{makeNullOut([]byte(m70), 0)}}, params)
	if bad || got != m70 {
		t.Fatalf("70B memo: got (%q, %v)", got, bad)
	}

	// 2. 200-byte OP_PUSHDATA1 and 256-byte OP_PUSHDATA2 inbound memos
	m200 := "=:ZEC.ZEC:" + strings.Repeat("u", 190)
	got, bad = ExtractMemo(&dcrtypes.TxRawResult{Vout: []dcrtypes.Vout{makeNullOut([]byte(m200), 0)}}, params)
	if bad || got != m200 {
		t.Fatalf("200B OP_PUSHDATA1 memo: got (%q, %v)", got, bad)
	}
	m256 := strings.Repeat("A", 256)
	got, bad = ExtractMemo(&dcrtypes.TxRawResult{Vout: []dcrtypes.Vout{makeNullOut([]byte(m256), 0)}}, params)
	if bad || got != m256 {
		t.Fatalf("256B OP_PUSHDATA2 memo: got (%q, %v)", got, bad)
	}

	// 3. Concatenation across multiple version-0 OP_RETURN outputs; version!=0 ignored; bare OP_RETURN ignored.
	bareOpRet := dcrtypes.Vout{
		Version:      0,
		ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString([]byte{txscript.OP_RETURN})},
	}
	txMulti := &dcrtypes.TxRawResult{
		Vout: []dcrtypes.Vout{
			makeNullOut([]byte("part1:"), 0),
			bareOpRet,
			makeNullOut([]byte("IGNORED_VER1"), 1),
			makeNullOut([]byte("part2"), 0),
		},
	}
	got, bad = ExtractMemo(txMulti, params)
	if bad || got != "part1:part2" {
		t.Fatalf("multi OP_RETURN concat: got (%q, %v)", got, bad)
	}

	// 4. Non-printable byte -> empty memo + nonPrintable=true (triggers THORChain refund + metric).
	got, bad = ExtractMemo(&dcrtypes.TxRawResult{Vout: []dcrtypes.Vout{makeNullOut([]byte("SWAP\x00BAD"), 0)}}, params)
	if !bad || got != "" {
		t.Fatalf("expected non-printable memo to return (\"\", true), got (%q, %v)", got, bad)
	}
}

func TestApprovalBoundScannerAndVotingBlockDisapprovalReorg(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0x71, params)
	_, custAddr, custScript := testKeyAndAddr(t, 0x72, params)
	vaults := staticVaults{vaultAddr: {}}

	store := newTestStore(t)
	mock := newMockRPC()
	metrics := map[string]int{}
	var lock sync.Mutex

	var finality *FinalityChecker
	scanner, err := NewScanner(mock, store, ScannerConfig{
		Params:               params,
		MaxReorgRescanBlocks: 20,
		MinSatsPerByte:       10,
		MaxSatsPerByte:       500,
		MinConfirmations:     1,
		Logger:               zerolog.Nop(),
		OnMetric: func(name string) {
			metrics[name]++
		},
	}, &lock, func() {
		if finality != nil {
			finality.NotifyReorg()
		}
	})
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	finality = NewFinalityChecker(mock, store, scanner.CurrentHeight, &lock, zerolog.Nop())
	defer finality.Stop()

	// Seed customer funding tx (prevout for inbound swap).
	fundingTxID := makeFakeTxID(0x01)
	mock.txs[fundingTxID] = &dcrtypes.TxRawResult{
		Txid: fundingTxID,
		Vout: []dcrtypes.Vout{
			{N: 0, Value: 5.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 0}},
		},
	}

	memoScript, _ := stdscript.ProvablyPruneableScriptV0([]byte("=:THOR.RUNE:thor1dest"))
	swapTxID := makeFakeTxID(0x02)
	swapTx := dcrtypes.TxRawResult{
		Txid: swapTxID,
		Hex:  strings.Repeat("00", 300),
		Vin: []dcrtypes.Vin{
			{Txid: fundingTxID, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0},
		},
		Vout: []dcrtypes.Vout{
			{N: 0, Value: 2.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
			// Non-zero version output MUST be ignored and emit MetricInvalidScriptVersion!
			{N: 1, Value: 1.0, Version: 1, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 1}},
			{N: 2, Value: 0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(memoScript), Version: 0}},
		},
	}
	// Non-vault regular tx paying 20 atoms/byte (6,000 atoms / 300 bytes) for market fee rate.
	marketTx := dcrtypes.TxRawResult{
		Txid: makeFakeTxID(0x03),
		Hex:  strings.Repeat("00", 300),
		Vin:  []dcrtypes.Vin{{Txid: makeFakeTxID(0x99), Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 1.0}},
		Vout: []dcrtypes.Vout{{N: 0, Value: 0.99994, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 0}}},
	}
	// Stake tree tx paying vault MUST be completely ignored!
	stakeTx := dcrtypes.TxRawResult{
		Txid: makeFakeTxID(0x04),
		Vin:  []dcrtypes.Vin{{Txid: fundingTxID, Vout: 0, Tree: wire.TxTreeStake, AmountIn: 5.0}},
		Vout: []dcrtypes.Vout{{N: 0, Value: 4.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}},
	}

	// Build chain: B[100] (contains swapTx) -> B[101] (VoteBits=1 approves B[100]).
	h99 := makeFakeTxID(0x99)
	h100 := makeFakeTxID(0xa0)
	h101 := makeFakeTxID(0xa1)
	mock.tip = 101
	mock.hashes[99] = h99
	mock.hashes[100] = h100
	mock.hashes[101] = h101
	mock.headers[h100] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h100, PreviousHash: h99, NextHash: h101, Height: 100, Confirmations: 2, VoteBits: 1}
	mock.headers[h101] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h101, PreviousHash: h100, Height: 101, Confirmations: 1, VoteBits: 1}
	mock.blocks[h100] = &dcrtypes.GetBlockVerboseResult{
		Hash:         h100,
		PreviousHash: h99,
		Height:       100,
		RawTx:        []dcrtypes.TxRawResult{{Txid: makeFakeTxID(0xc0), Vin: []dcrtypes.Vin{{Coinbase: "01"}}}, swapTx, marketTx},
		RawSTx:       []dcrtypes.TxRawResult{stakeTx},
	}
	swapTxCopy := swapTx
	swapTxCopy.BlockHash = h100
	swapTxCopy.BlockHeight = 100
	swapTxCopy.Confirmations = 2
	mock.txs[swapTxID] = &swapTxCopy

	ctx := context.Background()
	// ApprovedHeight must be tip - 1 = 100 (never 101!).
	if ah, err := scanner.ApprovedHeight(ctx); err != nil || ah != 100 {
		t.Fatalf("expected ApprovedHeight=100, got %d, %v", ah, err)
	}
	// Fetching unvoted tip height 101 must return ErrUnavailableBlock.
	if _, err := scanner.FetchApprovedBlock(ctx, 101, vaults); err != btypes.ErrUnavailableBlock {
		t.Fatalf("expected ErrUnavailableBlock for unvoted tip 101, got %v", err)
	}

	// Scan approved height 100.
	res100, err := scanner.FetchApprovedBlock(ctx, 100, vaults)
	if err != nil {
		t.Fatalf("FetchApprovedBlock(100): %v", err)
	}
	if !res100.Approved || len(res100.ObservedTxs) != 1 {
		t.Fatalf("expected 1 approved tx at height 100, got approved=%v count=%d", res100.Approved, len(res100.ObservedTxs))
	}
	obs := res100.ObservedTxs[0]
	if obs.Tx != swapTxID || obs.Sender != custAddr || obs.To != vaultAddr || obs.Memo != "=:THOR.RUNE:thor1dest" {
		t.Fatalf("unexpected observation: %+v", obs)
	}
	if obs.Coins.GetCoin(common.DCRAsset).Amount.Uint64() != 2_0000_0000 {
		t.Fatalf("expected 2 DCR (ignoring version!=0 output), got %s", obs.Coins)
	}
	if metrics[MetricInvalidScriptVersion] == 0 {
		t.Fatalf("expected MetricInvalidScriptVersion to be recorded")
	}
	if res100.MarketFeeRate != 20 {
		t.Fatalf("expected non-vault market fee rate 20 atoms/B, got %d", res100.MarketFeeRate)
	}

	// Layer-2 Finality at tip=101 (hdrC.Confirmations == 2 => approvedExtraConfs == 0):
	// confirmRequired=0 (vault spend) => Confirmed; confirmRequired=1 (inbound) => Unknown!
	if st := finality.CheckObservationFinality(swapTxID, 100, 0); st != TxStatusConfirmed {
		t.Fatalf("expected Confirmed for confirm=0 at conf=2, got %v", st)
	}
	if st := finality.CheckObservationFinality(swapTxID, 100, 1); st != TxStatusUnknown {
		t.Fatalf("expected Unknown for confirm=1 at conf=2 (only 1 PoS vote), got %v", st)
	}

	// NOW SIMULATE SCENARIO 2: Voting-block replacement B[101] -> B[101]' with VoteBits=0x0000!
	// CRITICAL: B[100]'s hash stays IDENTICAL (h100), and dcrd --txindex STILL reports
	// swapTx.Confirmations = 3!
	h101Dis := makeFakeTxID(0xb1)
	h102Dis := makeFakeTxID(0xb2)
	mock.mu.Lock()
	mock.tip = 102
	mock.hashes[101] = h101Dis
	mock.hashes[102] = h102Dis
	mock.headers[h100] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h100, PreviousHash: h99, NextHash: h101Dis, Height: 100, Confirmations: 3, VoteBits: 1}
	mock.headers[h101Dis] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h101Dis, PreviousHash: h100, NextHash: h102Dis, Height: 101, Confirmations: 2, VoteBits: 0x0000} // DISAPPROVED!
	mock.headers[h102Dis] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h102Dis, PreviousHash: h101Dis, Height: 102, Confirmations: 1, VoteBits: 1}
	mock.blocks[h101Dis] = &dcrtypes.GetBlockVerboseResult{Hash: h101Dis, PreviousHash: h100, Height: 101}
	swapTxCopy.Confirmations = 3
	mock.txs[swapTxID] = &swapTxCopy
	mock.mu.Unlock()

	// Layer-2 FinalityChecker MUST reject swapTx as TxStatusErrata even BEFORE scanner advances!
	if st := finality.CheckObservationFinality(swapTxID, 100, 1); st != TxStatusErrata {
		t.Fatalf("Layer-2 FinalityChecker MUST return TxStatusErrata on VoteBits=0x0000 disapproval, got %v", st)
	}

	// Re-track swapTx as if Layer-1 ran first, and verify Layer-1 scanner detects the
	// voting-block hash change (BlockMeta[100].BlockHash=h101 != B[102].PreviousHash=h101Dis),
	// rolls back VaultUTXOStore, AND emits ErrataTx!
	_, _ = store.TrackObservedTx(swapTxID, 100)
	res101, err := scanner.FetchApprovedBlock(ctx, 101, vaults)
	if err != nil {
		t.Fatalf("FetchApprovedBlock(101) during voting-block reorg: %v", err)
	}
	if !res101.ReorgDetected {
		t.Fatalf("expected ReorgDetected=true on voting-block replacement B[101] -> B[101]'")
	}
	if len(res101.ErrataTxs) != 1 || res101.ErrataTxs[0].TxID != swapTxID {
		t.Fatalf("expected ErrataTx for %s, got %+v", swapTxID, res101.ErrataTxs)
	}
	// VaultUTXOStore MUST have rolled back swapTx's UTXO!
	unspentAfter, err := store.ListIndexedUnspent(vaultAddr)
	if err != nil || len(unspentAfter) != 0 {
		t.Fatalf("expected VaultUTXOStore rolled back to 0 UTXOs after disapproval, got %d, %v", len(unspentAfter), err)
	}
	// swapTx must now be untracked so Scenario 3 re-mining observes it cleanly once!
	if tracked, _ := store.IsObservedTx(swapTxID); tracked {
		t.Fatalf("expected disapproved swapTx to be untracked after ErrataTx")
	}
}

func TestSubsidyOnlyConfirmationCounting(t *testing.T) {
	params := chaincfg.MainNetParams()
	_, vaultAddr, _ := testKeyAndAddr(t, 0x81, params)
	_, custAddr, _ := testKeyAndAddr(t, 0x82, params)
	vaults := staticVaults{vaultAddr: {}}

	scanner, err := NewScanner(newMockRPC(), newTestStore(t), ScannerConfig{
		Params:           params,
		MinConfirmations: 1,
		Logger:           zerolog.Nop(),
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}

	// Verify deterministic total subsidy at mainnet height 1,140,000 (~4.95 DCR, NOT 1% PoW ~0.0495 DCR).
	sub := scanner.TotalBlockSubsidy(1_140_000)
	if sub < 4_8000_0000 || sub > 5_1000_0000 {
		t.Fatalf("expected mainnet height 1,140,000 total subsidy ~4.95 DCR, got %d atoms", sub)
	}

	// 1. Vault-spend-only block returns 0 (finalizes immediately on PoS approval).
	vaultOnly := []ObservedTx{{Sender: vaultAddr, To: custAddr, Coins: common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(500_0000_0000))}}}
	if got := scanner.RequiredConfirmations(vaultOnly, 1_140_000, vaults, 100_000, 6); got != 0 {
		t.Fatalf("expected 0 confirmations for vault spend, got %d", got)
	}

	// 2. Small inbound (10 DCR) with 10x multiplier (~49.5 DCR/conf) hits floor minConfirmations=1.
	smallIn := []ObservedTx{{Sender: custAddr, To: vaultAddr, Coins: common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(10_0000_0000))}}}
	if got := scanner.RequiredConfirmations(smallIn, 1_140_000, vaults, 100_000, 6); got != 1 {
		t.Fatalf("expected floor 1 confirmation for 10 DCR inbound, got %d", got)
	}

	// 3. Medium inbound (160 DCR / ~49.5 DCR = 3 confirmations).
	medIn := []ObservedTx{{Sender: custAddr, To: vaultAddr, Coins: common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(160_0000_0000))}}}
	if got := scanner.RequiredConfirmations(medIn, 1_140_000, vaults, 100_000, 6); got != 3 {
		t.Fatalf("expected 3 confirmations for 160 DCR inbound, got %d", got)
	}

	// 4. Whale inbound (10,000 DCR) is capped by MaxConfirmations-DCR=6.
	whaleIn := []ObservedTx{{Sender: custAddr, To: vaultAddr, Coins: common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(10_000_0000_0000))}}}
	if got := scanner.RequiredConfirmations(whaleIn, 1_140_000, vaults, 100_000, 6); got != 6 {
		t.Fatalf("expected cap 6 confirmations for whale inbound, got %d", got)
	}
}

func TestFinalityCheckerTimeoutAndReorgInvalidation(t *testing.T) {
	store := newTestStore(t)
	mock := newMockRPC()
	txid := makeFakeTxID(0xf1)
	h10 := makeFakeTxID(0x10)
	h11 := makeFakeTxID(0x11)
	mock.headers[h10] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h10, NextHash: h11, Height: 10, Confirmations: 3, VoteBits: 1}
	mock.headers[h11] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h11, PreviousHash: h10, Height: 11, Confirmations: 2, VoteBits: 1}
	mock.txs[txid] = &dcrtypes.TxRawResult{Txid: txid, BlockHash: h10, BlockHeight: 10, Confirmations: 3}
	mock.txDelay = 80 * time.Millisecond

	fc := NewFinalityChecker(mock, store, func() int64 { return 11 }, nil, zerolog.Nop())
	defer fc.Stop()
	fc.SetLookupTimeout(20 * time.Millisecond)

	// 1. First call times out quickly without blocking the global observer lock.
	start := time.Now()
	if st := fc.CheckObservationFinality(txid, 10, 1); st != TxStatusUnknown {
		t.Fatalf("expected TxStatusUnknown on slow RPC timeout, got %v", st)
	}
	if elapsed := time.Since(start); elapsed > 60*time.Millisecond {
		t.Fatalf("expected bounded timeout wait, took %v", elapsed)
	}

	// 2. Wait for background lookup to finish; next call immediately claims cached Confirmed result.
	time.Sleep(100 * time.Millisecond)
	if st := fc.CheckObservationFinality(txid, 10, 1); st != TxStatusConfirmed {
		t.Fatalf("expected cached TxStatusConfirmed on follow-up call, got %v", st)
	}

	// 3. Reorg notification invalidates in-flight lookup!
	fc.SetLookupTimeout(200 * time.Millisecond)
	fc.StartTxDepth(txid, 10)
	time.Sleep(10 * time.Millisecond)
	fc.NotifyReorg()
	if st := fc.CheckObservationFinality(txid, 10, 1); st != TxStatusUnknown {
		t.Fatalf("expected stale lookup invalidated by NotifyReorg to return TxStatusUnknown, got %v", st)
	}
}

func TestMempoolVaultSpendsAndFinalityEdgeCases(t *testing.T) {
	params := chaincfg.RegNetParams()
	vaultPriv, vaultAddr, vaultScript := testKeyAndAddr(t, 0x91, params)
	_, custAddr, custScript := testKeyAndAddr(t, 0x92, params)
	vaults := staticVaults{vaultAddr: {}}

	store := newTestStore(t)
	mock := newMockRPC()
	scanner, err := NewScanner(mock, store, ScannerConfig{
		Params:           params,
		MinConfirmations: 1,
		Logger:           zerolog.Nop(),
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}

	// Build a genuine signed vault outbound so vin[0].ScriptSig carries the vault's compressed pubkey.
	prevVaultTxID := makeFakeTxID(0x50)
	mock.txs[prevVaultTxID] = &dcrtypes.TxRawResult{
		Txid: prevVaultTxID,
		Vout: []dcrtypes.Vout{
			{N: 0, Value: 4.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
		},
	}
	unsigned, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        custAddr,
		AmountAtoms:      1_0000_0000,
		Memo:             "OUT:abc123",
		GasRateAtomsPerB: 10,
		MaxGasAtoms:      22_500,
		UTXOs: []UTXO{{
			TxID: prevVaultTxID, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr,
			Value: 4_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 10, Confirmations: 5,
		}},
		Params: params,
	}, TxModeOutbound)
	if err != nil {
		t.Fatalf("BuildUnsignedTx: %v", err)
	}
	signed, err := SignAndVerifyTx(unsigned, &PrivateKeySigner{PrivKey: vaultPriv})
	if err != nil {
		t.Fatalf("SignAndVerifyTx: %v", err)
	}

	// Add both a vault outbound and a customer inbound to mempool; FetchMemPoolVaultSpends
	// MUST return ONLY the vault outbound!
	custFundingID := makeFakeTxID(0x51)
	mock.txs[custFundingID] = &dcrtypes.TxRawResult{
		Txid: custFundingID,
		Vout: []dcrtypes.Vout{{N: 0, Value: 2.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 0}}},
	}
	custInboundID := makeFakeTxID(0x52)
	mock.txs[custInboundID] = &dcrtypes.TxRawResult{
		Txid: custInboundID,
		Vin:  []dcrtypes.Vin{{Txid: custFundingID, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 2.0}},
		Vout: []dcrtypes.Vout{{N: 0, Value: 1.5, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}},
	}
	outVouts := make([]dcrtypes.Vout, len(signed.MsgTx.TxOut))
	for i, o := range signed.MsgTx.TxOut {
		outVouts[i] = dcrtypes.Vout{
			N: uint32(i), Value: DCRFromAtoms(o.Value), Version: o.Version,
			ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(o.PkScript), Version: o.Version},
		}
	}
	mock.txs[signed.TxID] = &dcrtypes.TxRawResult{
		Txid: signed.TxID,
		Hex:  hex.EncodeToString(signed.RawBytes),
		Vin: []dcrtypes.Vin{{
			Txid:      prevVaultTxID,
			Vout:      0,
			Tree:      wire.TxTreeRegular,
			AmountIn:  4.0,
			ScriptSig: &dcrtypes.ScriptSig{Hex: hex.EncodeToString(signed.MsgTx.TxIn[0].SignatureScript)},
		}},
		Vout: outVouts,
	}
	mock.mempool = []string{custInboundID, signed.TxID}

	mpTxs, err := scanner.FetchMemPoolVaultSpends(context.Background(), 20, vaults)
	if err != nil {
		t.Fatalf("FetchMemPoolVaultSpends: %v", err)
	}
	if len(mpTxs) != 1 || mpTxs[0].Tx != signed.TxID || mpTxs[0].Sender != vaultAddr || mpTxs[0].To != custAddr || mpTxs[0].Memo != "OUT:abc123" {
		t.Fatalf("expected only vault outbound in mempool scan, got %+v", mpTxs)
	}

	// Layer-2 Finality edge cases:
	height := int64(30)
	fc := NewFinalityChecker(mock, store, func() int64 { return height }, nil, zerolog.Nop())
	defer fc.Stop()

	// 1. Re-mined at different approved height -> TxStatusErrata.
	h31, h32 := makeFakeTxID(0x31), makeFakeTxID(0x32)
	reminedTx := makeFakeTxID(0x66)
	mock.headers[h31] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h31, NextHash: h32, Height: 31, Confirmations: 3, VoteBits: 1}
	mock.headers[h32] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h32, PreviousHash: h31, Height: 32, Confirmations: 2, VoteBits: 1}
	mock.txs[reminedTx] = &dcrtypes.TxRawResult{Txid: reminedTx, BlockHash: h31, BlockHeight: 31, Confirmations: 3}
	if st := fc.CheckObservationFinality(reminedTx, 25, 1); st != TxStatusErrata {
		t.Fatalf("expected TxStatusErrata when re-mined at height 31 vs observed 25, got %v", st)
	}

	// 2. Unvoted tip block (Confirmations == 1) -> TxStatusUnknown.
	tipTx := makeFakeTxID(0x67)
	hTip := makeFakeTxID(0x33)
	mock.headers[hTip] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: hTip, Height: 33, Confirmations: 1, VoteBits: 1}
	mock.txs[tipTx] = &dcrtypes.TxRawResult{Txid: tipTx, BlockHash: hTip, BlockHeight: 33, Confirmations: 1}
	if st := fc.CheckObservationFinality(tipTx, 33, 0); st != TxStatusUnknown {
		t.Fatalf("expected TxStatusUnknown for unvoted tip tx, got %v", st)
	}

	// 3. Missing tx without known block drops after unprovenTxGraceBlocks=2.
	mock.tip = 31 // approved tip = 30 == scanner height
	ghostTx := makeFakeTxID(0x68)
	if st := fc.CheckObservationFinality(ghostTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("expected TxStatusUnknown on first missing check, got %v", st)
	}
	height = 32
	mock.tip = 33
	if st := fc.CheckObservationFinality(ghostTx, 20, 1); st != TxStatusErrata {
		t.Fatalf("expected TxStatusErrata after unprovenTxGraceBlocks, got %v", st)
	}

	// 4. Disapproved block whose tx was re-inserted into dcrd mempool (BlockHash == ""
	// from getrawtransaction, while header(observedHeight).NextHash has VoteBits == 0x0000)
	// MUST return TxStatusErrata rather than stalling as inMempool!
	disTx := makeFakeTxID(0x69)
	h40, h41 := makeFakeTxID(0x40), makeFakeTxID(0x41)
	mock.hashes[40] = h40
	mock.hashes[41] = h41
	mock.headers[h40] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h40, NextHash: h41, Height: 40, Confirmations: 2, VoteBits: 1}
	mock.headers[h41] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h41, PreviousHash: h40, Height: 41, Confirmations: 1, VoteBits: 0x0000}
	mock.txs[disTx] = &dcrtypes.TxRawResult{Txid: disTx, BlockHash: "", Confirmations: 0}
	if st := fc.CheckObservationFinality(disTx, 40, 1); st != TxStatusErrata {
		t.Fatalf("expected TxStatusErrata for mempool-reinjected disapproved tx, got %v", st)
	}
}

func TestVerifyTxPresenceVoteBits(t *testing.T) {
	mock := newMockRPC()
	ctx := context.Background()

	// 1. Not found -> TxPresenceNotFound.
	if got := VerifyTxPresence(ctx, mock, "deadbeef"); got != TxPresenceNotFound {
		t.Fatalf("missing tx: got %v, want TxPresenceNotFound", got)
	}

	// 2. Mempool tx (BlockHash == "") -> TxPresenceFound.
	mock.txs["mempooltx"] = &dcrtypes.TxRawResult{Txid: "mempooltx", BlockHash: "", Confirmations: 0}
	if got := VerifyTxPresence(ctx, mock, "mempooltx"); got != TxPresenceFound {
		t.Fatalf("mempool tx: got %v, want TxPresenceFound", got)
	}

	// 3. Unvoted tip tx (Confirmations == 1, NextHash == "") -> TxPresenceFound.
	mock.headers["tiphash"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "tiphash", Height: 50, Confirmations: 1, NextHash: ""}
	mock.txs["tiptx"] = &dcrtypes.TxRawResult{Txid: "tiptx", BlockHash: "tiphash", Confirmations: 1}
	if got := VerifyTxPresence(ctx, mock, "tiptx"); got != TxPresenceFound {
		t.Fatalf("unvoted tip tx: got %v, want TxPresenceFound", got)
	}

	// 4. PoS-approved block (VoteBits == 0x0001) -> TxPresenceFound.
	mock.headers["apphash"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "apphash", Height: 48, Confirmations: 3, NextHash: "appvote"}
	mock.headers["appvote"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "appvote", Height: 49, Confirmations: 2, VoteBits: 0x0001}
	mock.txs["apptx"] = &dcrtypes.TxRawResult{Txid: "apptx", BlockHash: "apphash", Confirmations: 3}
	if got := VerifyTxPresence(ctx, mock, "apptx"); got != TxPresenceFound {
		t.Fatalf("approved tx: got %v, want TxPresenceFound", got)
	}

	// 5. Stakeholder-disapproved block (VoteBits == 0x0000) EVEN WITH --txindex Confirmations == 5 -> TxPresenceNotFound!
	mock.headers["dishash"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "dishash", Height: 40, Confirmations: 5, NextHash: "disvote"}
	mock.headers["disvote"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "disvote", Height: 41, Confirmations: 4, VoteBits: 0x0000}
	mock.txs["distx"] = &dcrtypes.TxRawResult{Txid: "distx", BlockHash: "dishash", Confirmations: 5}
	if got := VerifyTxPresence(ctx, mock, "distx"); got != TxPresenceNotFound {
		t.Fatalf("disapproved txindex tx: got %v, want TxPresenceNotFound", got)
	}

	// 6. Orphaned tx (Confirmations == 0, BlockHash set) -> TxPresenceNotFound.
	mock.txs["orphantx"] = &dcrtypes.TxRawResult{Txid: "orphantx", BlockHash: "orphanhash", Confirmations: 0}
	if got := VerifyTxPresence(ctx, mock, "orphantx"); got != TxPresenceNotFound {
		t.Fatalf("orphaned tx: got %v, want TxPresenceNotFound", got)
	}

	// 7. Nil client / empty txid -> TxPresenceAmbiguous (fail closed).
	if got := VerifyTxPresence(ctx, nil, "apptx"); got != TxPresenceAmbiguous {
		t.Fatalf("nil client: got %v, want TxPresenceAmbiguous", got)
	}

	// 8. Disapproved block whose tx was returned to mempool -> TxPresenceFound!
	mock.mempool = []string{"distx"}
	if got := VerifyTxPresence(ctx, mock, "distx"); got != TxPresenceFound {
		t.Fatalf("disapproved tx back in mempool: got %v, want TxPresenceFound", got)
	}
	// 9. Mempool RPC error on disapproved block -> TxPresenceAmbiguous (fail closed).
	mock.mempoolErr = errors.New("mempool rpc fail")
	if got := VerifyTxPresence(ctx, mock, "distx"); got != TxPresenceAmbiguous {
		t.Fatalf("mempool error on disapproved tx: got %v, want TxPresenceAmbiguous", got)
	}
	mock.mempoolErr = nil
	mock.mempool = nil

	// 10. Transient tx RPC error -> TxPresenceAmbiguous; block header not found -> TxPresenceNotFound.
	mock.txErr = map[string]error{"errtx": errors.New("network blip")}
	if got := VerifyTxPresence(ctx, mock, "errtx"); got != TxPresenceAmbiguous {
		t.Fatalf("transient tx error: got %v, want TxPresenceAmbiguous", got)
	}
	mock.txs["noblocktx"] = &dcrtypes.TxRawResult{Txid: "noblocktx", BlockHash: "missinghdr", Confirmations: 2}
	if got := VerifyTxPresence(ctx, mock, "noblocktx"); got != TxPresenceNotFound {
		t.Fatalf("missing block header: got %v, want TxPresenceNotFound", got)
	}
}

func TestScannerExtendedReorgConfirmAndEdgeCases(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0xa1, params)
	_, _, custScript := testKeyAndAddr(t, 0xa2, params)
	vaults := staticVaults{vaultAddr: {}}

	// NewScanner validation & helper methods.
	if _, err := NewScanner(nil, newTestStore(t), ScannerConfig{Params: params}, nil, nil); err == nil {
		t.Fatalf("expected error on nil rpc")
	}
	if _, err := NewScanner(newMockRPC(), nil, ScannerConfig{Params: params}, nil, nil); err == nil {
		t.Fatalf("expected error on nil store")
	}
	if sDef, err := NewScanner(newMockRPC(), newTestStore(t), ScannerConfig{}, nil, nil); err != nil || sDef.cfg.Params == nil {
		t.Fatalf("expected default MainNetParams on empty ScannerConfig, got %v, %v", sDef, err)
	}

	store := newTestStore(t)
	mock := newMockRPC()
	metrics := map[string]int{}
	scanner, err := NewScanner(mock, store, ScannerConfig{
		Params:               params,
		MaxReorgRescanBlocks: 10,
		MinSatsPerByte:       10,
		MaxSatsPerByte:       500,
		MinConfirmations:     1,
		MaxMempoolScanPerTry: 5,
		Logger:               zerolog.Nop(),
		OnMetric:             func(name string) { metrics[name]++ },
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	scanner.SetCurrentHeight(5)
	if scanner.CurrentHeight() != 5 || scanner.ReorgCount() != 0 {
		t.Fatalf("unexpected height=%d reorgs=%d", scanner.CurrentHeight(), scanner.ReorgCount())
	}
	if scanner.ClampFeeRate(1) != 10 || scanner.ClampFeeRate(42) != 42 || scanner.ClampFeeRate(9999) != 500 {
		t.Fatalf("ClampFeeRate mismatch")
	}
	if scanner.TotalBlockSubsidy(0) != int64(5*common.One) {
		t.Fatalf("TotalBlockSubsidy(0) fallback mismatch")
	}
	if scanner.RequiredConfirmations(nil, 100, vaults, 0, 0) != 0 {
		t.Fatalf("empty txs should require 0 confirmations")
	}

	ctx := context.Background()
	if ah, err := scanner.ApprovedHeight(ctx); err != nil || ah != 0 {
		t.Fatalf("ApprovedHeight at tip 0: %d, %v", ah, err)
	}
	mock.blockCountErr = errors.New("rpc down")
	if _, err := scanner.ApprovedHeight(ctx); err == nil {
		t.Fatalf("expected ApprovedHeight error")
	}
	mock.blockCountErr = nil

	if _, err := scanner.FetchApprovedBlock(ctx, -1, vaults); err != btypes.ErrUnavailableBlock {
		t.Fatalf("negative height expected ErrUnavailableBlock, got %v", err)
	}
	if _, err := scanner.FetchApprovedBlock(ctx, 1, nil); err == nil {
		t.Fatalf("nil vaults expected error")
	}

	// Direct disapproved block scan (height 20 has voting block 21 with VoteBits=0x0000).
	h19, h20, h21 := makeFakeTxID(0x19), makeFakeTxID(0x20), makeFakeTxID(0x21)
	mock.hashes[20] = h20
	mock.hashes[21] = h21
	mock.headers[h21] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h21, PreviousHash: h20, Height: 21, Confirmations: 1, VoteBits: 0x0000}
	resDis, err := scanner.FetchApprovedBlock(ctx, 20, vaults)
	if err != nil || resDis.Approved || len(resDis.ObservedTxs) != 0 {
		t.Fatalf("disapproved block 20: res=%+v, err=%v", resDis, err)
	}

	// Multi-block PoW reorg with replacement approved block producing RescannedTxs + ErrataTxs!
	// Seed customer funding tx + old tx (will be orphaned) + new replacement tx (will be rescanned).
	fundTx := makeFakeTxID(0xf0)
	mock.txs[fundTx] = &dcrtypes.TxRawResult{
		Txid: fundTx,
		Vout: []dcrtypes.Vout{{N: 0, Value: 5.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 0}}},
	}
	oldTxID := makeFakeTxID(0xf1)
	newTxID := makeFakeTxID(0xf2)
	dustTxID := makeFakeTxID(0xf3)
	badMemoScript, _ := stdscript.ProvablyPruneableScriptV0([]byte("BAD\x01MEMO"))
	nonPrintableTxID := makeFakeTxID(0xf4)
	consolTxID := makeFakeTxID(0xf5)

	h22Old, h23Old := makeFakeTxID(0x22), makeFakeTxID(0x23)
	mock.hashes[22] = h22Old
	mock.hashes[23] = h23Old
	mock.headers[h22Old] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h22Old, PreviousHash: h21, NextHash: h23Old, Height: 22, Confirmations: 2, VoteBits: 1}
	mock.headers[h23Old] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h23Old, PreviousHash: h22Old, Height: 23, Confirmations: 1, VoteBits: 1}
	mock.blocks[h22Old] = &dcrtypes.GetBlockVerboseResult{
		Hash: h22Old, PreviousHash: h21, Height: 22,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: oldTxID, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 1.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
			// Below dust threshold inbound -> ignored.
			{Txid: dustTxID, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 0.00005, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
			// Non-printable memo inbound -> observed with empty memo + metric!
			{Txid: nonPrintableTxID, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{
					{N: 0, Value: 0.5, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
					{N: 1, Value: 0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(badMemoScript), Version: 0}},
				}},
		},
	}
	res22, err := scanner.FetchApprovedBlock(ctx, 22, vaults)
	if err != nil || len(res22.ObservedTxs) != 2 {
		t.Fatalf("FetchApprovedBlock(22): got %d obs, err=%v", len(res22.ObservedTxs), err)
	}
	if metrics[MetricMemoNonPrintable] == 0 {
		t.Fatalf("expected MetricMemoNonPrintable to increment")
	}

	// Now replace height 22 with an approved fork block containing newTxID (vault inbound) + consolTxID (vault self-consolidation),
	// while oldTxID & nonPrintableTxID disappear from chain!
	h22New, h23New, h24New := makeFakeTxID(0xd2), makeFakeTxID(0xd3), makeFakeTxID(0xd4)
	vaultPrevTx := makeFakeTxID(0xf9)
	mock.txs[vaultPrevTx] = &dcrtypes.TxRawResult{
		Txid: vaultPrevTx,
		Vout: []dcrtypes.Vout{{N: 0, Value: 3.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}},
	}
	mock.hashes[22] = h22New
	mock.hashes[23] = h23New
	mock.hashes[24] = h24New
	mock.headers[h22New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h22New, PreviousHash: h21, NextHash: h23New, Height: 22, Confirmations: 3, VoteBits: 1}
	mock.headers[h23New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h23New, PreviousHash: h22New, NextHash: h24New, Height: 23, Confirmations: 2, VoteBits: 1}
	mock.headers[h24New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h24New, PreviousHash: h23New, Height: 24, Confirmations: 1, VoteBits: 1}
	mock.blocks[h22New] = &dcrtypes.GetBlockVerboseResult{
		Hash: h22New, PreviousHash: h21, Height: 22,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: newTxID, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 1.25, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
			{Txid: consolTxID, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: vaultPrevTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 3.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 2.999, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
		},
	}
	mock.blocks[h23New] = &dcrtypes.GetBlockVerboseResult{Hash: h23New, PreviousHash: h22New, Height: 23}
	res23, err := scanner.FetchApprovedBlock(ctx, 23, vaults)
	if err != nil {
		t.Fatalf("FetchApprovedBlock(23) on reorg: %v", err)
	}
	if !res23.ReorgDetected || scanner.ReorgCount() != 1 || len(res23.RescannedTxs) != 2 || len(res23.ErrataTxs) != 2 {
		t.Fatalf("expected reorg with 2 rescanned + 2 errata, got reorg=%v count=%d rescanned=%d errata=%d",
			res23.ReorgDetected, scanner.ReorgCount(), len(res23.RescannedTxs), len(res23.ErrataTxs))
	}
	// Verify consolidation tx observed with Sender == To == vaultAddr!
	foundConsol := false
	for _, r := range res23.RescannedTxs {
		if r.Tx == consolTxID && r.Sender == vaultAddr && r.To == vaultAddr {
			foundConsol = true
		}
	}
	if !foundConsol {
		t.Fatalf("expected consolidation tx %s with Sender==To==vaultAddr in RescannedTxs: %+v", consolTxID, res23.RescannedTxs)
	}

	// ConfirmTxApproved exhaustive states.
	if st, err := scanner.ConfirmTxApproved(ctx, "missing"); err != nil || st != TxStatusErrata {
		t.Fatalf("ConfirmTxApproved missing: (%v, %v)", st, err)
	}
	mock.txs["mp"] = &dcrtypes.TxRawResult{Txid: "mp", BlockHash: ""}
	if st, err := scanner.ConfirmTxApproved(ctx, "mp"); err != nil || st != TxStatusErrata {
		t.Fatalf("ConfirmTxApproved mempool: (%v, %v)", st, err)
	}
	mock.txs["orph"] = &dcrtypes.TxRawResult{Txid: "orph", BlockHash: "hx", Confirmations: 0}
	if st, err := scanner.ConfirmTxApproved(ctx, "orph"); err != nil || st != TxStatusErrata {
		t.Fatalf("ConfirmTxApproved orphan: (%v, %v)", st, err)
	}
	mock.txs["nohdr"] = &dcrtypes.TxRawResult{Txid: "nohdr", BlockHash: "missinghdr2", Confirmations: 2}
	if st, err := scanner.ConfirmTxApproved(ctx, "nohdr"); err != nil || st != TxStatusErrata {
		t.Fatalf("ConfirmTxApproved missing hdr: (%v, %v)", st, err)
	}
	mock.headers["tiph"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "tiph", Confirmations: 1}
	mock.txs["tipt"] = &dcrtypes.TxRawResult{Txid: "tipt", BlockHash: "tiph", Confirmations: 1}
	if st, err := scanner.ConfirmTxApproved(ctx, "tipt"); err != nil || st != TxStatusUnknown {
		t.Fatalf("ConfirmTxApproved unvoted tip: (%v, %v)", st, err)
	}
	mock.headers["ok1"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "ok1", NextHash: "ok2", Confirmations: 2}
	mock.headers["ok2"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "ok2", Confirmations: 1, VoteBits: 1}
	mock.txs["okt"] = &dcrtypes.TxRawResult{Txid: "okt", BlockHash: "ok1", Confirmations: 2}
	if st, err := scanner.ConfirmTxApproved(ctx, "okt"); err != nil || st != TxStatusConfirmed {
		t.Fatalf("ConfirmTxApproved approved: (%v, %v)", st, err)
	}
	// resolveSender edge cases: version != 0 prevout, out-of-range vout.
	ver1Tx := makeFakeTxID(0xe8)
	mock.txs[ver1Tx] = &dcrtypes.TxRawResult{
		Txid: ver1Tx,
		Vout: []dcrtypes.Vout{{N: 0, Value: 1.0, Version: 1, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 1}}},
	}
	if sender, err := scanner.resolveSender(ctx, &dcrtypes.TxRawResult{Vin: []dcrtypes.Vin{{Txid: ver1Tx, Vout: 0}}}); err != nil || sender != "" {
		t.Fatalf("expected empty sender on prevout version!=0, got (%q, %v)", sender, err)
	}
	if _, err := scanner.resolveSender(ctx, &dcrtypes.TxRawResult{Vin: []dcrtypes.Vin{{Txid: ver1Tx, Vout: 9}}}); err == nil {
		t.Fatalf("expected error on out-of-range vout")
	}

	// FinalityChecker resolveMissingOrOffchain + dropGoneTx concurrent update race guard!
	height := int64(25)
	fc := NewFinalityChecker(mock, store, func() int64 { return height }, nil, zerolog.Nop())
	defer fc.Stop()

	// 1. Missing tx present in mempool -> Unknown.
	mpMissing := makeFakeTxID(0xc1)
	mock.mempool = []string{mpMissing}
	if st := fc.CheckObservationFinality(mpMissing, 20, 1); st != TxStatusUnknown {
		t.Fatalf("missing tx in mempool expected Unknown, got %v", st)
	}
	mock.mempool = nil

	// 2. Missing tx while scanner is behind approved tip -> scanBehind -> Unknown.
	behindTx := makeFakeTxID(0xc2)
	mock.tip = 35 // approvedTip=34 > height=25
	if st := fc.CheckObservationFinality(behindTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("scanBehind expected Unknown, got %v", st)
	}

	// 3. Missing tx with known TxBlock whose block is STILL on chain -> Unknown; when replaced -> Errata!
	knownTx := makeFakeTxID(0xc3)
	mock.tip = 26 // approvedTip=25 == height=25
	mock.hashes[19] = h19
	_ = store.SaveTxBlock(knownTx, TxBlock{Height: 19, BlockHash: h19, RecordedAt: 19})
	if st := fc.CheckObservationFinality(knownTx, 19, 1); st != TxStatusUnknown {
		t.Fatalf("known block still on chain expected Unknown, got %v", st)
	}
	mock.hashes[19] = makeFakeTxID(0x9a) // block at 19 left active chain!
	if st := fc.CheckObservationFinality(knownTx, 19, 1); st != TxStatusErrata {
		t.Fatalf("known block left chain expected Errata, got %v", st)
	}

	// 4. dropGoneTx concurrent TxBlock update guard returns Unknown instead of dropping newer observation!
	raceTx := makeFakeTxID(0xc4)
	_ = store.SaveTxBlock(raceTx, TxBlock{Height: 21, BlockHash: h21, RecordedAt: 21})
	staleChecked := &TxBlock{Height: 20, BlockHash: h20, RecordedAt: 20}
	if st := fc.dropGoneTx(raceTx, staleChecked); st != TxStatusUnknown {
		t.Fatalf("dropGoneTx with stale TxBlock expected Unknown, got %v", st)
	}
	if tb, _ := store.GetTxBlock(raceTx); tb == nil || tb.Height != 21 {
		t.Fatalf("expected newer TxBlock at height 21 to be preserved, got %+v", tb)
	}

	// 5. lookupTxDepth / resolveMissingOrOffchain transient RPC errors fail closed (Unknown).
	errTx := makeFakeTxID(0xc5)
	mock.txErr = map[string]error{errTx: errors.New("transient rpc err")}
	if st := fc.CheckObservationFinality(errTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("transient tx error expected Unknown, got %v", st)
	}
	delete(mock.txErr, errTx)

	// Orphaned tx.Confirmations == 0 -> resolveMissingOrOffchain -> Unknown (mempool error fails closed).
	mock.txs[errTx] = &dcrtypes.TxRawResult{Txid: errTx, BlockHash: h20, Confirmations: 0}
	mock.mempoolErr = errors.New("mempool down")
	if st := fc.CheckObservationFinality(errTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("mempool error expected Unknown, got %v", st)
	}
	mock.mempoolErr = nil

	// hdrC transient error & hdrNext transient error both fail closed (Unknown).
	mock.txs[errTx] = &dcrtypes.TxRawResult{Txid: errTx, BlockHash: "badhdr", Confirmations: 2}
	mock.headerErr = map[string]error{"badhdr": errors.New("hdr rpc err")}
	if st := fc.CheckObservationFinality(errTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("hdrC error expected Unknown, got %v", st)
	}
	mock.headers["goodhdr"] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: "goodhdr", NextHash: "badnext", Height: 20, Confirmations: 3}
	mock.headerErr["badnext"] = errors.New("next hdr err")
	mock.txs[errTx] = &dcrtypes.TxRawResult{Txid: errTx, BlockHash: "goodhdr", Confirmations: 3}
	if st := fc.CheckObservationFinality(errTx, 20, 1); st != TxStatusUnknown {
		t.Fatalf("hdrNext error expected Unknown, got %v", st)
	}
	mock.headerErr = nil

	// FetchApprovedBlock error branches: unconfirmed voting header & mismatched block height.
	mock.hashes[30] = makeFakeTxID(0x30)
	mock.hashes[31] = makeFakeTxID(0x31)
	mock.headers[mock.hashes[31]] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: mock.hashes[31], PreviousHash: mock.hashes[30], Height: 31, Confirmations: 0, VoteBits: 1}
	if _, err := scanner.FetchApprovedBlock(ctx, 30, vaults); err != btypes.ErrUnavailableBlock {
		t.Fatalf("expected ErrUnavailableBlock on voting Confirmations=0, got %v", err)
	}
	mock.headers[mock.hashes[31]].Confirmations = 1
	mock.blocks[mock.hashes[30]] = &dcrtypes.GetBlockVerboseResult{Hash: mock.hashes[30], Height: 999}
	if _, err := scanner.FetchApprovedBlock(ctx, 30, vaults); err == nil {
		t.Fatalf("expected error on block height mismatch")
	}

	// FetchMemPoolVaultSpends: RPC error, transient per-tx error untrack, duplicate skip, cap honored.
	mock.mempoolErr = errors.New("mempool offline")
	if _, err := scanner.FetchMemPoolVaultSpends(ctx, 30, vaults); err == nil {
		t.Fatalf("expected error on mempool RPC failure")
	}
	mock.mempoolErr = nil
	mock.txErr = map[string]error{"txfail": errors.New("transient")}
	mock.mempool = []string{"txfail", "txa", "txb", "txc", "txd", "txe", "txf"}
	if _, err := scanner.FetchMemPoolVaultSpends(ctx, 30, vaults); err != nil {
		t.Fatalf("FetchMemPoolVaultSpends with partial errors: %v", err)
	}
	// Re-run with same mempool hits duplicate skip path and respects MaxMempoolScanPerTry.
	if _, err := scanner.FetchMemPoolVaultSpends(ctx, 30, vaults); err != nil {
		t.Fatalf("FetchMemPoolVaultSpends second pass: %v", err)
	}
	mock.txErr = nil

	// calcTxFeeFromWitness edge cases (coinbase, zero AmountIn, totalIn < totalOut).
	if _, _, ok := calcTxFeeFromWitness(&dcrtypes.TxRawResult{Vin: []dcrtypes.Vin{{Coinbase: "01"}}}); ok {
		t.Fatalf("coinbase must not yield witness fee")
	}
	if _, _, ok := calcTxFeeFromWitness(&dcrtypes.TxRawResult{Vin: []dcrtypes.Vin{{AmountIn: 0}}}); ok {
		t.Fatalf("zero AmountIn must not yield witness fee")
	}
	if _, _, ok := calcTxFeeFromWitness(&dcrtypes.TxRawResult{
		Vin:  []dcrtypes.Vin{{AmountIn: 1.0}},
		Vout: []dcrtypes.Vout{{Value: 2.0}},
	}); ok {
		t.Fatalf("totalIn < totalOut must not yield witness fee")
	}
}

func TestReorgTwoPhaseRetryPreservesRescannedTxsAndDustExclusion(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0xb1, params)
	_, _, custScript := testKeyAndAddr(t, 0xb2, params)
	vaults := staticVaults{vaultAddr: {}}

	store := newTestStore(t)
	mock := newMockRPC()
	scanner, err := NewScanner(mock, store, ScannerConfig{
		Params:               params,
		MaxReorgRescanBlocks: 20,
		MinSatsPerByte:       10,
		MaxSatsPerByte:       500,
		MinConfirmations:     1,
		Logger:               zerolog.Nop(),
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}

	ctx := context.Background()
	fundTx := makeFakeTxID(0xd0)
	mock.txs[fundTx] = &dcrtypes.TxRawResult{
		Txid: fundTx,
		Vout: []dcrtypes.Vout{{N: 0, Value: 5.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(custScript), Version: 0}}},
	}

	// 1. Dust exclusion: single 6,030-atom output AND split two-output 6,030+6,030 (=12,060)
	//    must neither be observed nor indexed in VaultUTXOStore.
	oldTx := makeFakeTxID(0xd1)
	singleDustTx := makeFakeTxID(0xd2)
	splitDustTx := makeFakeTxID(0xd3)
	h9, h10, h11 := makeFakeTxID(0x09), makeFakeTxID(0x10), makeFakeTxID(0x11)
	mock.hashes[9] = h9
	mock.hashes[10] = h10
	mock.hashes[11] = h11
	mock.headers[h10] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h10, PreviousHash: h9, NextHash: h11, Height: 10, Confirmations: 2, VoteBits: 1}
	mock.headers[h11] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h11, PreviousHash: h10, Height: 11, Confirmations: 1, VoteBits: 1}
	mock.blocks[h10] = &dcrtypes.GetBlockVerboseResult{
		Hash: h10, PreviousHash: h9, Height: 10,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: oldTx, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 1.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
			{Txid: singleDustTx, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: DCRFromAtoms(6030), Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
			{Txid: splitDustTx, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{
					{N: 0, Value: DCRFromAtoms(6030), Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
					{N: 1, Value: DCRFromAtoms(6030), Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
				}},
		},
	}

	res10, err := scanner.FetchApprovedBlock(ctx, 10, vaults)
	if err != nil {
		t.Fatalf("FetchApprovedBlock(10): %v", err)
	}
	if len(res10.ObservedTxs) != 1 || res10.ObservedTxs[0].Tx != oldTx {
		t.Fatalf("expected only oldTx observed (dust excluded), got %+v", res10.ObservedTxs)
	}
	if has, _ := store.HasTrackedVaultUTXO(singleDustTx, 0); has {
		t.Fatalf("single 6,030-atom dust must not be indexed in VaultUTXOStore")
	}
	if has, _ := store.HasTrackedVaultUTXO(splitDustTx, 0); has {
		t.Fatalf("split 6,030-atom dust vout 0 must not be indexed in VaultUTXOStore")
	}
	if has, _ := store.HasTrackedVaultUTXO(splitDustTx, 1); has {
		t.Fatalf("split 6,030-atom dust vout 1 must not be indexed in VaultUTXOStore")
	}

	// 2. Two-phase processReorg retry: reorg height 10 to a fork with a brand-new txNew
	//    while oldTx was re-mined into the unvoted tip block 12 (Confirmations == 1 -> TxStatusUnknown).
	//    First attempt MUST fail without writing txNew to ObservedTx; second attempt after
	//    tip approval MUST succeed and emit txNew in RescannedTxs!
	txNew := makeFakeTxID(0xd4)
	h10New, h11New, h12New, h13New := makeFakeTxID(0xe0), makeFakeTxID(0xe1), makeFakeTxID(0xe2), makeFakeTxID(0xe3)
	mock.hashes[10] = h10New
	mock.hashes[11] = h11New
	mock.hashes[12] = h12New
	mock.headers[h10New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h10New, PreviousHash: h9, NextHash: h11New, Height: 10, Confirmations: 3, VoteBits: 1}
	mock.headers[h11New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h11New, PreviousHash: h10New, NextHash: h12New, Height: 11, Confirmations: 2, VoteBits: 1}
	mock.headers[h12New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h12New, PreviousHash: h11New, Height: 12, Confirmations: 1, VoteBits: 1}
	mock.blocks[h10New] = &dcrtypes.GetBlockVerboseResult{
		Hash: h10New, PreviousHash: h9, Height: 10,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: txNew, Hex: strings.Repeat("00", 200), Vin: []dcrtypes.Vin{{Txid: fundTx, Vout: 0, Tree: wire.TxTreeRegular, AmountIn: 5.0}},
				Vout: []dcrtypes.Vout{{N: 0, Value: 2.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}}}},
		},
	}
	mock.blocks[h11New] = &dcrtypes.GetBlockVerboseResult{Hash: h11New, PreviousHash: h10New, Height: 11}
	// oldTx currently sits in unvoted tip block h12New (Confirmations == 1).
	mock.txs[oldTx] = &dcrtypes.TxRawResult{Txid: oldTx, BlockHash: h12New, BlockHeight: 12, Confirmations: 1}

	if _, err := scanner.FetchApprovedBlock(ctx, 11, vaults); err == nil {
		t.Fatalf("expected retryable error while oldTx is in unvoted tip")
	}
	// CRITICAL: txNew MUST NOT have been prematurely tracked in ObservedTx!
	if tracked, _ := store.IsObservedTx(txNew); tracked {
		t.Fatalf("txNew must NOT be marked observed when processReorg fails on unvoted tip")
	}
	// oldTx's UTXO must also remain intact until Phase 2 commits.
	if has, _ := store.HasTrackedVaultUTXO(oldTx, 0); !has {
		t.Fatalf("VaultUTXOStore must not be rolled back before ConfirmTxApproved succeeds")
	}

	// Now block 13 approves block 12 -> oldTx is confirmed, retry succeeds and emits txNew!
	mock.hashes[13] = h13New
	mock.headers[h12New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h12New, PreviousHash: h11New, NextHash: h13New, Height: 12, Confirmations: 2, VoteBits: 1}
	mock.headers[h13New] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h13New, PreviousHash: h12New, Height: 13, Confirmations: 1, VoteBits: 1}
	mock.txs[oldTx].Confirmations = 2

	res11, err := scanner.FetchApprovedBlock(ctx, 11, vaults)
	if err != nil {
		t.Fatalf("FetchApprovedBlock(11) retry after tip approval: %v", err)
	}
	if !res11.ReorgDetected || len(res11.ErrataTxs) != 0 {
		t.Fatalf("expected reorg with 0 errata (oldTx confirmed in 12), got reorg=%v errata=%+v", res11.ReorgDetected, res11.ErrataTxs)
	}
	if len(res11.RescannedTxs) != 1 || res11.RescannedTxs[0].Tx != txNew {
		t.Fatalf("expected txNew emitted in RescannedTxs on retry, got %+v", res11.RescannedTxs)
	}
}

func TestFinalityCheckerSharedDeadlineBudget(t *testing.T) {
	store := newTestStore(t)
	mock := newMockRPC()
	mock.txDelay = 120 * time.Millisecond
	h10, h11 := makeFakeTxID(0x10), makeFakeTxID(0x11)
	mock.headers[h10] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h10, NextHash: h11, Height: 10, Confirmations: 3, VoteBits: 1}
	mock.headers[h11] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h11, PreviousHash: h10, Height: 11, Confirmations: 2, VoteBits: 1}

	txIDs := []string{makeFakeTxID(0x01), makeFakeTxID(0x02), makeFakeTxID(0x03), makeFakeTxID(0x04), makeFakeTxID(0x05)}
	for _, id := range txIDs {
		mock.txs[id] = &dcrtypes.TxRawResult{Txid: id, BlockHash: h10, BlockHeight: 10, Confirmations: 3}
	}

	fc := NewFinalityChecker(mock, store, func() int64 { return 11 }, nil, zerolog.Nop())
	defer fc.Stop()
	fc.SetLookupTimeout(30 * time.Millisecond)

	for _, id := range txIDs {
		fc.StartTxDepth(id, 10)
	}

	// Single shared deadline across all 5 slow items must complete in ~1 timeout (~30ms), NOT 5 * 30ms = 150ms.
	expired := make(chan struct{})
	timer := time.AfterFunc(fc.LookupTimeout(), func() { close(expired) })
	defer timer.Stop()

	start := time.Now()
	for _, id := range txIDs {
		if st := fc.CheckObservationFinalityWithDeadline(id, 10, 1, expired); st != TxStatusUnknown {
			t.Fatalf("expected TxStatusUnknown on slow batch, got %v", st)
		}
	}
	if elapsed := time.Since(start); elapsed > 90*time.Millisecond {
		t.Fatalf("shared deadline exceeded single timeout budget: took %v for %d items", elapsed, len(txIDs))
	}
}
