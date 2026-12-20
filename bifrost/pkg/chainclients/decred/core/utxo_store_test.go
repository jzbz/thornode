package core

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/decred/dcrd/chaincfg/v3"
	dcrtypes "github.com/decred/dcrd/rpc/jsonrpc/types/v4"
	"github.com/decred/dcrd/wire"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatalf("open mem leveldb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return s
}

func TestVaultUTXOStoreLifecycleAndRollback(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0x61, params)
	store := newTestStore(t)

	tx1 := makeFakeTxID(0x01)
	tx2 := makeFakeTxID(0x02)
	tx3 := makeFakeTxID(0x03)

	// Height 10: vault receives tx1:0 (1 DCR) and tx2:0 (2 DCR).
	err := store.RecordApprovedBlockUTXOs(10, []UTXO{
		{TxID: tx1, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 10},
		{TxID: tx2, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 2_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 10},
		// Non-zero script version MUST be ignored!
		{TxID: tx1, Vout: 1, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 5_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 1, Height: 10},
	}, nil)
	if err != nil {
		t.Fatalf("RecordApprovedBlockUTXOs(10): %v", err)
	}

	unspent, err := store.ListIndexedUnspent(vaultAddr)
	if err != nil || len(unspent) != 2 {
		t.Fatalf("expected 2 unspent UTXOs at height 10, got %d, %v", len(unspent), err)
	}

	// Height 11: tx1:0 spent, creating change tx3:0 (0.5 DCR).
	err = store.RecordApprovedBlockUTXOs(11, []UTXO{
		{TxID: tx3, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 5000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 11, IsSelf: true},
	}, []OutPoint{{TxID: tx1, Vout: 0}})
	if err != nil {
		t.Fatalf("RecordApprovedBlockUTXOs(11): %v", err)
	}
	unspent, err = store.ListIndexedUnspent(vaultAddr)
	if err != nil || len(unspent) != 2 {
		t.Fatalf("expected 2 unspent UTXOs (tx2, tx3) at height 11, got %d, %v", len(unspent), err)
	}

	// Reorg/disapproval rolls back height 11: tx3:0 deleted, tx1:0 restored to unspent!
	if err := store.RollbackUTXOsFrom(11); err != nil {
		t.Fatalf("RollbackUTXOsFrom(11): %v", err)
	}
	unspent, err = store.ListIndexedUnspent(vaultAddr)
	if err != nil || len(unspent) != 2 {
		t.Fatalf("expected 2 unspent UTXOs (tx1, tx2) after rollback, got %d, %v", len(unspent), err)
	}
	seen := map[string]bool{}
	for _, u := range unspent {
		seen[u.TxID] = true
	}
	if !seen[tx1] || !seen[tx2] || seen[tx3] {
		t.Fatalf("unexpected UTXOs after rollback: %+v", seen)
	}

	// Verify live consensus filtering via GetVerifiedUTXOs:
	// tx1 has confirmations=1 (unvoted tip -> excluded!), tx2 has confirmations=3 (approved -> included!).
	mock := newMockRPC()
	mock.txouts[tx1+":0"] = &dcrtypes.GetTxOutResult{
		Confirmations: 1,
		Value:         1.0,
		ScriptPubKey:  dcrtypes.ScriptPubKeyResult{Version: 0, Hex: hex.EncodeToString(vaultScript)},
	}
	mock.txouts[tx2+":0"] = &dcrtypes.GetTxOutResult{
		Confirmations: 3,
		Value:         2.0,
		ScriptPubKey:  dcrtypes.ScriptPubKeyResult{Version: 0, Hex: hex.EncodeToString(vaultScript)},
	}

	verified, err := store.GetVerifiedUTXOs(context.Background(), mock, vaultAddr, MinSpendableConfirmations)
	if err != nil {
		t.Fatalf("GetVerifiedUTXOs: %v", err)
	}
	if len(verified) != 1 || verified[0].TxID != tx2 || verified[0].Confirmations != 3 || verified[0].Value != 2_0000_0000 {
		t.Fatalf("expected only approved tx2:0 (conf=3), got %+v", verified)
	}

	// Verify pruning, fee persistence, and BackfillVaults skipping disapproved blocks.
	if err := store.UpsertTransactionFee(12345, 420); err != nil {
		t.Fatalf("UpsertTransactionFee: %v", err)
	}
	fee, sz, err := store.GetTransactionFee()
	if err != nil || fee != 12345 || sz != 420 {
		t.Fatalf("GetTransactionFee: got (%d, %d, %v)", fee, sz, err)
	}

	// Mark tx1 spent at height 12, then prune before height 15 -> tx1 removed, tx2 kept.
	if err := store.RecordApprovedBlockUTXOs(12, nil, []OutPoint{{TxID: tx1, Vout: 0}}); err != nil {
		t.Fatalf("mark tx1 spent: %v", err)
	}
	if err := store.PruneSpentUTXOsBefore(15); err != nil {
		t.Fatalf("PruneSpentUTXOsBefore: %v", err)
	}
	if has, _ := store.HasTrackedVaultUTXO(tx1, 0); has {
		t.Fatalf("expected pruned spent tx1:0 to be removed")
	}
	if has, _ := store.HasTrackedVaultUTXO(tx2, 0); !has {
		t.Fatalf("expected unspent tx2:0 to remain")
	}
}

func TestBackfillVaultsSkipsDisapprovedBlocks(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0x62, params)
	store := newTestStore(t)
	mock := newMockRPC()

	// Height 20: approved (VoteBits=1), creates txA.
	// Height 21: disapproved (VoteBits=0), creates txB -> MUST BE SKIPPED!
	h20, h21, h22 := makeFakeTxID(0x20), makeFakeTxID(0x21), makeFakeTxID(0x22)
	txA, txB := makeFakeTxID(0xaa), makeFakeTxID(0xbb)
	mock.hashes[20] = h20
	mock.hashes[21] = h21
	mock.hashes[22] = h22
	mock.headers[h21] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h21, PreviousHash: h20, Height: 21, Confirmations: 2, VoteBits: 1}
	mock.headers[h22] = &dcrtypes.GetBlockHeaderVerboseResult{Hash: h22, PreviousHash: h21, Height: 22, Confirmations: 1, VoteBits: 0}
	mock.blocks[h20] = &dcrtypes.GetBlockVerboseResult{
		Hash: h20, Height: 20,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: txA, Vin: []dcrtypes.Vin{{Txid: makeFakeTxID(0x01), Vout: 0}}, Vout: []dcrtypes.Vout{
				{N: 0, Value: 3.5, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
			}},
		},
	}
	mock.blocks[h21] = &dcrtypes.GetBlockVerboseResult{
		Hash: h21, Height: 21,
		RawTx: []dcrtypes.TxRawResult{
			{Txid: txB, Vin: []dcrtypes.Vin{{Txid: makeFakeTxID(0x02), Vout: 0}}, Vout: []dcrtypes.Vout{
				{N: 0, Value: 9.0, Version: 0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Hex: hex.EncodeToString(vaultScript), Version: 0}},
			}},
		},
	}

	err := store.BackfillVaults(context.Background(), mock, params, map[string]struct{}{vaultAddr: {}}, 20, 21)
	if err != nil {
		t.Fatalf("BackfillVaults: %v", err)
	}
	unspent, err := store.ListIndexedUnspent(vaultAddr)
	if err != nil || len(unspent) != 1 || unspent[0].TxID != txA {
		t.Fatalf("expected only approved txA in backfilled store, got %+v, %v", unspent, err)
	}
	if bh, err := store.GetVaultBackfillHeight(vaultAddr); err != nil || bh != 21 {
		t.Fatalf("expected backfill height 21, got %d, %v", bh, err)
	}
}

func TestStoreEdgeCasesPruningAndBackfillCancel(t *testing.T) {
	if _, err := NewStore(nil); err == nil {
		t.Fatalf("expected NewStore(nil) to fail")
	}
	store := newTestStore(t)
	if err := store.SaveBlockMeta(nil); err == nil {
		t.Fatalf("expected SaveBlockMeta(nil) to fail")
	}
	if fee, sz, err := store.GetTransactionFee(); err != nil || fee != 0 || sz != 0 {
		t.Fatalf("expected (0, 0, nil) when no fee recorded, got (%d, %d, %v)", fee, sz, err)
	}
	if bh, err := store.GetVaultBackfillHeight("never"); err != nil || bh != 0 {
		t.Fatalf("expected backfill height 0 when absent, got %d, %v", bh, err)
	}

	// BlockMeta CRUD + PruneBlockMeta (with and without allow predicate) + DeleteBlockMeta.
	for _, h := range []int64{10, 11, 12, 15} {
		bm := &BlockMeta{Height: h, BlockHash: makeFakeTxID(byte(h))}
		bm.AddSelfTransaction(makeFakeTxID(byte(h + 100)))
		bm.AddCustomerTransaction(makeFakeTxID(byte(h + 100))) // ignored since already in SelfTransactions
		bm.AddCustomerTransaction(makeFakeTxID(byte(h + 200)))
		if !bm.TransactionHashExists(makeFakeTxID(byte(h+100))) || !bm.TransactionHashExists(makeFakeTxID(byte(h+200))) || bm.TransactionHashExists("nope") {
			t.Fatalf("BlockMeta.TransactionHashExists mismatch")
		}
		if err := store.SaveBlockMeta(bm); err != nil {
			t.Fatalf("SaveBlockMeta(%d): %v", h, err)
		}
	}
	if err := store.DeleteBlockMeta(12); err != nil {
		t.Fatalf("DeleteBlockMeta(12): %v", err)
	}
	if bm, err := store.GetBlockMeta(12); err != nil || bm != nil {
		t.Fatalf("expected deleted BlockMeta 12 to be nil, got %+v, %v", bm, err)
	}
	if err := store.PruneBlockMeta(15, func(bm *BlockMeta) bool { return bm.Height == 10 }); err != nil {
		t.Fatalf("PruneBlockMeta filtered: %v", err)
	}
	metas, err := store.GetBlockMetas()
	if err != nil || len(metas) != 2 || metas[0].Height != 11 || metas[1].Height != 15 {
		t.Fatalf("expected heights [11, 15], got %+v, %v", metas, err)
	}
	if err := store.PruneBlockMeta(10, nil); err != nil {
		t.Fatalf("PruneBlockMeta no-op: %v", err)
	}

	// ObservedTx, TxBlock, and MempoolTx duplicate/untrack/prune paths.
	tx1, tx2 := makeFakeTxID(0xd1), makeFakeTxID(0xd2)
	if added, err := store.TrackObservedTx(tx1, 10); err != nil || !added {
		t.Fatalf("TrackObservedTx first: (%v, %v)", added, err)
	}
	if added, err := store.TrackObservedTx(tx1, 10); err != nil || added {
		t.Fatalf("TrackObservedTx duplicate: (%v, %v)", added, err)
	}
	_, _ = store.TrackObservedTx(tx2, 20)
	if err := store.PruneObservedTxBeforeHeight(15); err != nil {
		t.Fatalf("PruneObservedTxBeforeHeight: %v", err)
	}
	if has, _ := store.IsObservedTx(tx1); has {
		t.Fatalf("expected tx1 pruned")
	}
	if has, _ := store.IsObservedTx(tx2); !has {
		t.Fatalf("expected tx2 retained")
	}

	_ = store.SaveTxBlock(tx1, TxBlock{Height: 10, BlockHash: "h10", RecordedAt: 10})
	_ = store.SaveTxBlock(tx2, TxBlock{Height: 20, BlockHash: "h20", RecordedAt: 20})
	if err := store.PruneTxBlocksBeforeHeight(15); err != nil {
		t.Fatalf("PruneTxBlocksBeforeHeight: %v", err)
	}
	if tb, _ := store.GetTxBlock(tx1); tb != nil {
		t.Fatalf("expected tx1 TxBlock pruned")
	}
	if tb, _ := store.GetTxBlock(tx2); tb == nil || tb.Height != 20 {
		t.Fatalf("expected tx2 TxBlock retained, got %+v", tb)
	}

	if added, err := store.TrackMempoolTx(tx1); err != nil || !added {
		t.Fatalf("TrackMempoolTx first: (%v, %v)", added, err)
	}
	if added, err := store.TrackMempoolTx(tx1); err != nil || added {
		t.Fatalf("TrackMempoolTx dup: (%v, %v)", added, err)
	}
	_, _ = store.TrackMempoolTx(tx2)
	if err := store.UntrackMempoolTx(tx1); err != nil {
		t.Fatalf("UntrackMempoolTx: %v", err)
	}
	if err := store.PruneMempoolTx(func(id string) bool { return id == tx2 }); err != nil {
		t.Fatalf("PruneMempoolTx: %v", err)
	}
	if added, err := store.TrackMempoolTx(tx2); err != nil || !added {
		t.Fatalf("expected tx2 re-trackable after prune")
	}

	// Intra-block create+spend, rescan preserves SpentHeight, and GetVerifiedUTXOs filters.
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0x65, params)
	intraTx := makeFakeTxID(0xe1)
	if err := store.RecordApprovedBlockUTXOs(30, []UTXO{
		{TxID: intraTx, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 30},
	}, []OutPoint{{TxID: intraTx, Vout: 0}}); err != nil {
		t.Fatalf("intra-block spend: %v", err)
	}
	// Rescanning the same created UTXO must preserve its spent state.
	if err := store.RecordApprovedBlockUTXOs(30, []UTXO{
		{TxID: intraTx, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 30},
	}, nil); err != nil {
		t.Fatalf("rescan spent utxo: %v", err)
	}
	if unspent, err := store.ListIndexedUnspent(vaultAddr); err != nil || len(unspent) != 0 {
		t.Fatalf("expected 0 unspent after intra-block spend, got %d, %v", len(unspent), err)
	}

	// GetVerifiedUTXOs excludes version!=0, spent (nil), and clamps minConfirmations<2.
	txGood := makeFakeTxID(0xe2)
	txBadVer := makeFakeTxID(0xe3)
	txGone := makeFakeTxID(0xe4)
	_ = store.RecordApprovedBlockUTXOs(31, []UTXO{
		{TxID: txGood, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 31},
		{TxID: txBadVer, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 2_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 31},
		{TxID: txGone, Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 3_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 31},
	}, nil)
	mock := newMockRPC()
	mock.txouts[txGood+":0"] = &dcrtypes.GetTxOutResult{Confirmations: 2, Value: 1.0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Version: 0, Hex: hex.EncodeToString(vaultScript)}}
	mock.txouts[txBadVer+":0"] = &dcrtypes.GetTxOutResult{Confirmations: 5, Value: 2.0, ScriptPubKey: dcrtypes.ScriptPubKeyResult{Version: 1, Hex: hex.EncodeToString(vaultScript)}}
	// txGone absent => nil from mock.GetTxOut
	verified, err := store.GetVerifiedUTXOs(context.Background(), mock, vaultAddr, 0)
	if err != nil || len(verified) != 1 || verified[0].TxID != txGood {
		t.Fatalf("expected only txGood, got %+v, %v", verified, err)
	}

	// BackfillVaults no-op & context cancellation.
	if err := store.BackfillVaults(context.Background(), mock, params, nil, 1, 10); err != nil {
		t.Fatalf("empty vaults backfill should succeed: %v", err)
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.BackfillVaults(cancelledCtx, mock, params, map[string]struct{}{vaultAddr: {}}, 0, 5); err == nil {
		t.Fatalf("expected cancelled context error in BackfillVaults")
	}
}
