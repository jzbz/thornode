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
