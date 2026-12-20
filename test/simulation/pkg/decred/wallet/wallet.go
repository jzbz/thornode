package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrutil/v4"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"github.com/decred/dcrd/wire"
	"github.com/rs/zerolog"

	dcrcore "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/core"
	dcrrpc "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
)

const (
	// DefaultFeeRateAtomsPerByte matches dcrd's DefaultMinRelayTxFee (10,000 atoms / 1,000 B).
	DefaultFeeRateAtomsPerByte = int64(10)
	// DefaultMaxInputsPerTx caps inputs per simulation transfer so master funding
	// and user swaps stay well under standard transaction size limits.
	DefaultMaxInputsPerTx = 64
	// DefaultRPCTimeout bounds individual simulation RPC calls.
	DefaultRPCTimeout = 30 * time.Second
)

// Config configures a pure-Go Decred simulation wallet talking directly to dcrd --txindex.
type Config struct {
	RPC          dcrrpc.DCRRPC
	Params       *chaincfg.Params
	PrivKey      *secp256k1.PrivateKey
	MaxMemoBytes int
	FeeRate      int64
	Logger       zerolog.Logger
}

// Wallet tracks UTXOs from dcrd --txindex using PoS VoteBits approval awareness
// and constructs/signs Decred version-0 transactions with OP_RETURN memos.
type Wallet struct {
	mu           sync.Mutex
	rpc          dcrrpc.DCRRPC
	params       *chaincfg.Params
	privKey      *secp256k1.PrivateKey
	address      string
	scriptPubKey []byte
	maxMemoBytes int
	feeRate      int64
	logger       zerolog.Logger

	// Incremental regular-tree UTXO index keyed by address -> "txid:vout".
	// Verified live against dcrd's gettxout before spending or reporting balances.
	lastScannedHeight int64
	lastScannedHash   string
	utxosByAddr       map[string]map[string]dcrcore.UTXO

	// Local reservation of outpoints spent by in-flight signed/broadcast txs
	// so rapid sequential transfers (e.g. master seeding 12 users) do not reuse
	// the same inputs before the next block mines.
	spentOutpoints map[string]struct{}
	pendingByTxID  map[string][]string
}

// New creates a new simulation wallet for the given secp256k1 private key and network params.
func New(cfg Config) (*Wallet, error) {
	if cfg.RPC == nil {
		return nil, errors.New("decred simulation wallet requires an RPC client")
	}
	if cfg.PrivKey == nil {
		return nil, errors.New("decred simulation wallet requires a private key")
	}
	params := cfg.Params
	if params == nil {
		params = chaincfg.RegNetParams()
	}
	pubAddr, err := stdaddr.NewAddressPubKeyEcdsaSecp256k1V0Raw(cfg.PrivKey.PubKey().SerializeCompressed(), params)
	if err != nil {
		return nil, fmt.Errorf("derive decred pubkey address: %w", err)
	}
	pkh := pubAddr.AddressPubKeyHash()
	_, pkScript := pkh.PaymentScript()

	feeRate := cfg.FeeRate
	if feeRate <= 0 {
		feeRate = DefaultFeeRateAtomsPerByte
	}
	maxMemo := cfg.MaxMemoBytes
	if maxMemo <= 0 {
		maxMemo = 250
	}

	return &Wallet{
		rpc:            cfg.RPC,
		params:         params,
		privKey:        cfg.PrivKey,
		address:        pkh.String(),
		scriptPubKey:   pkScript,
		maxMemoBytes:   maxMemo,
		feeRate:        feeRate,
		logger:         cfg.Logger,
		utxosByAddr:    make(map[string]map[string]dcrcore.UTXO),
		spentOutpoints: make(map[string]struct{}),
		pendingByTxID:  make(map[string][]string),
	}, nil
}

// Address returns the wallet's canonical version-0 ECDSA P2PKH address (Rs... on regnet).
func (w *Wallet) Address() string {
	return w.address
}

// GetHeight returns the current chain tip height from dcrd.
func (w *Wallet) GetHeight(ctx context.Context) (int64, error) {
	return w.rpc.GetBlockCount(ctx)
}

// GetBalance returns the total spendable unspent regular-tree balance (in atoms)
// for targetAddr (or the wallet's own address when targetAddr is empty).
func (w *Wallet) GetBalance(ctx context.Context, targetAddr string) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if targetAddr == "" {
		targetAddr = w.address
	}
	utxos, err := w.listUnspentLocked(ctx, targetAddr, false)
	if err != nil {
		return 0, err
	}
	var total uint64
	for _, u := range utxos {
		if u.Value > 0 {
			total += uint64(u.Value)
		}
	}
	return total, nil
}

// SignTransfer builds, signs, and verifies a Decred transaction sending amountAtoms
// to toAddr with an optional UTF-8 OP_RETURN memo.
func (w *Wallet) SignTransfer(ctx context.Context, toAddr string, amountAtoms uint64, memo string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if amountAtoms == 0 {
		return nil, errors.New("transfer amount must be positive")
	}
	if len(memo) > w.maxMemoBytes {
		return nil, fmt.Errorf("memo length %d exceeds max %d bytes", len(memo), w.maxMemoBytes)
	}

	utxos, err := w.listUnspentLocked(ctx, w.address, true)
	if err != nil {
		return nil, fmt.Errorf("list spendable decred utxos: %w", err)
	}
	if len(utxos) == 0 {
		return nil, fmt.Errorf("no spendable decred utxos available for %s", w.address)
	}

	// Sort largest-first so transfers consume the fewest inputs possible.
	sort.Slice(utxos, func(i, j int) bool {
		if utxos[i].Value != utxos[j].Value {
			return utxos[i].Value > utxos[j].Value
		}
		if utxos[i].TxID != utxos[j].TxID {
			return utxos[i].TxID < utxos[j].TxID
		}
		return utxos[i].Vout < utxos[j].Vout
	})
	if len(utxos) > DefaultMaxInputsPerTx {
		utxos = utxos[:DefaultMaxInputsPerTx]
	}

	destAddr, err := stdaddr.DecodeAddress(toAddr, w.params)
	if err != nil {
		return nil, fmt.Errorf("decode destination address %q: %w", toAddr, err)
	}
	ver, destScript := destAddr.PaymentScript()
	if ver != 0 {
		return nil, fmt.Errorf("unsupported destination script version %d", ver)
	}

	// Select minimal prefix of UTXOs that covers amountAtoms + estimated fee.
	selected := make([]dcrcore.UTXO, 0, len(utxos))
	var selectedTotal int64
	var estFee int64
	for _, u := range utxos {
		selected = append(selected, u)
		selectedTotal += u.Value
		estSize := dcrcore.EstimateTxSize(len(selected), len(destScript), memo, true)
		estFee = estSize * w.feeRate
		if estFee < 10_000 {
			estFee = 10_000
		}
		if selectedTotal >= int64(amountAtoms)+estFee {
			break
		}
	}
	if selectedTotal < int64(amountAtoms)+estFee {
		return nil, fmt.Errorf("insufficient decred balance for %s: have %d atoms, need %d + %d fee",
			w.address, selectedTotal, amountAtoms, estFee)
	}

	// Generous MaxGasAtoms ceiling for BuildUnsignedTx (exact fee is computed from
	// GasRateAtomsPerB and serialized wire size).
	maxGas := estFee * 4
	if maxGas < 100_000 {
		maxGas = 100_000
	}

	unsigned, err := dcrcore.BuildUnsignedTx(dcrcore.TxBuildRequest{
		FromVaultAddress: w.address,
		ToAddress:        toAddr,
		AmountAtoms:      amountAtoms,
		Memo:             memo,
		GasRateAtomsPerB: uint64(w.feeRate),
		MaxGasAtoms:      uint64(maxGas),
		MaxUTXOsToSpend:  len(selected),
		UTXOs:            selected,
		Params:           w.params,
	}, dcrcore.TxModeOutbound)
	if err != nil {
		return nil, fmt.Errorf("build decred tx: %w", err)
	}

	signed, err := dcrcore.SignAndVerifyTx(unsigned, &dcrcore.PrivateKeySigner{PrivKey: w.privKey})
	if err != nil {
		return nil, fmt.Errorf("sign decred tx: %w", err)
	}

	txid := signed.TxID
	spentKeys := make([]string, 0, len(unsigned.SelectedUTXOs))
	for _, u := range unsigned.SelectedUTXOs {
		key := outpointKey(u.TxID, u.Vout)
		w.spentOutpoints[key] = struct{}{}
		spentKeys = append(spentKeys, key)
	}
	w.pendingByTxID[txid] = spentKeys

	return signed.RawBytes, nil
}

// Broadcast submits raw signed transaction bytes via sendrawtransaction and returns
// the canonical BLAKE-256 txid. Duplicate-tx errors are treated as idempotent success.
func (w *Wallet) Broadcast(ctx context.Context, signedBytes []byte) (string, error) {
	if len(signedBytes) == 0 {
		return "", errors.New("empty signed decred transaction")
	}
	msgTx := wire.NewMsgTx()
	if err := msgTx.Deserialize(bytes.NewReader(signedBytes)); err != nil {
		return "", fmt.Errorf("deserialize signed decred tx: %w", err)
	}
	expectedTxID := msgTx.TxHash().String()
	rawHex := hex.EncodeToString(signedBytes)

	txid, err := w.rpc.SendRawTransaction(ctx, rawHex, true)
	if err != nil {
		if isAlreadyBroadcastErr(err) {
			return expectedTxID, nil
		}
		// Release reserved inputs when broadcast failed so subsequent retries can use them.
		w.mu.Lock()
		w.releasePendingLocked(expectedTxID)
		w.mu.Unlock()
		return "", fmt.Errorf("broadcast decred tx %s: %w", expectedTxID, err)
	}
	if txid == "" {
		txid = expectedTxID
	}
	return txid, nil
}

func (w *Wallet) releasePendingLocked(txid string) {
	keys, ok := w.pendingByTxID[txid]
	if !ok {
		return
	}
	for _, key := range keys {
		delete(w.spentOutpoints, key)
	}
	delete(w.pendingByTxID, txid)
}

func (w *Wallet) syncBlocksLocked(ctx context.Context) (int64, error) {
	tipHeight, err := w.rpc.GetBlockCount(ctx)
	if err != nil {
		return 0, fmt.Errorf("getblockcount: %w", err)
	}

	// Verify cached tip hash still lies on the best chain; rescan from height 1 on reorg.
	if w.lastScannedHeight > 0 {
		if w.lastScannedHeight > tipHeight {
			w.resetCacheLocked()
		} else {
			curHash, hErr := w.rpc.GetBlockHash(ctx, w.lastScannedHeight)
			if hErr != nil || curHash != w.lastScannedHash {
				w.resetCacheLocked()
			}
		}
	}

	// Above StakeValidationHeight, block H's regular tree is only approved once
	// block H+1 exists with VoteBits & 1 == 1. Keep tipHeight-1 as the scan bound
	// once PoS voting is active so disapproved regular txs are never indexed.
	maxScanHeight := tipHeight
	if tipHeight >= w.params.StakeValidationHeight {
		maxScanHeight = tipHeight - 1
	}

	for h := w.lastScannedHeight + 1; h <= maxScanHeight; h++ {
		blkHash, err := w.rpc.GetBlockHash(ctx, h)
		if err != nil {
			return 0, fmt.Errorf("getblockhash(%d): %w", h, err)
		}

		approved := true
		if h >= w.params.StakeValidationHeight {
			nextHash, err := w.rpc.GetBlockHash(ctx, h+1)
			if err != nil {
				return 0, fmt.Errorf("getblockhash(%d): %w", h+1, err)
			}
			nextHdr, err := w.rpc.GetBlockHeaderVerbose(ctx, nextHash)
			if err != nil {
				return 0, fmt.Errorf("getblockheader(%d): %w", h+1, err)
			}
			approved = (nextHdr.VoteBits & 0x0001) == 0x0001
		}

		if approved {
			blk, err := w.rpc.GetBlockVerboseTx(ctx, blkHash)
			if err != nil {
				return 0, fmt.Errorf("getblock(%d): %w", h, err)
			}
			for _, tx := range blk.RawTx {
				// Clear any local pending reservation once the tx confirms in an approved block.
				if _, pending := w.pendingByTxID[tx.Txid]; pending {
					delete(w.pendingByTxID, tx.Txid)
				}
				for _, in := range tx.Vin {
					if in.Txid == "" {
						continue
					}
					w.removeOutpointLocked(outpointKey(in.Txid, in.Vout))
				}
				for _, vout := range tx.Vout {
					if vout.ScriptPubKey.Version != 0 || len(vout.ScriptPubKey.Addresses) != 1 {
						continue
					}
					amt, amtErr := dcrutil.NewAmount(vout.Value)
					if amtErr != nil || amt <= 0 {
						continue
					}
					scriptBytes, hexErr := hex.DecodeString(vout.ScriptPubKey.Hex)
					if hexErr != nil {
						continue
					}
					addr := vout.ScriptPubKey.Addresses[0]
					if w.utxosByAddr[addr] == nil {
						w.utxosByAddr[addr] = make(map[string]dcrcore.UTXO)
					}
					w.utxosByAddr[addr][outpointKey(tx.Txid, vout.N)] = dcrcore.UTXO{
						TxID:          tx.Txid,
						Vout:          vout.N,
						Tree:          wire.TxTreeRegular,
						Address:       addr,
						Value:         int64(amt),
						ScriptPubKey:  scriptBytes,
						ScriptVersion: vout.ScriptPubKey.Version,
						Height:        h,
					}
				}
			}
		}

		w.lastScannedHeight = h
		w.lastScannedHash = blkHash
	}

	return tipHeight, nil
}

func (w *Wallet) listUnspentLocked(ctx context.Context, addr string, excludeLocalSpent bool) ([]dcrcore.UTXO, error) {
	tipHeight, err := w.syncBlocksLocked(ctx)
	if err != nil {
		return nil, err
	}

	candidates := w.utxosByAddr[addr]
	if len(candidates) == 0 {
		return nil, nil
	}

	result := make([]dcrcore.UTXO, 0, len(candidates))
	var stale []string
	for key, u := range candidates {
		if excludeLocalSpent {
			if _, reserved := w.spentOutpoints[key]; reserved {
				continue
			}
		}
		txOut, err := w.rpc.GetTxOut(ctx, u.TxID, u.Vout, wire.TxTreeRegular, true)
		if err != nil {
			return nil, fmt.Errorf("gettxout(%s:%d): %w", u.TxID, u.Vout, err)
		}
		if txOut == nil {
			stale = append(stale, key)
			continue
		}
		if txOut.Coinbase && txOut.Confirmations < int64(w.params.CoinbaseMaturity) {
			continue
		}
		u.Confirmations = txOut.Confirmations
		if u.Confirmations <= 0 && tipHeight >= u.Height {
			u.Confirmations = tipHeight - u.Height + 1
		}
		result = append(result, u)
	}
	for _, key := range stale {
		delete(candidates, key)
		delete(w.spentOutpoints, key)
	}
	return result, nil
}

func (w *Wallet) removeOutpointLocked(key string) {
	delete(w.spentOutpoints, key)
	for _, byKey := range w.utxosByAddr {
		delete(byKey, key)
	}
}

func (w *Wallet) resetCacheLocked() {
	w.lastScannedHeight = 0
	w.lastScannedHash = ""
	w.utxosByAddr = make(map[string]map[string]dcrcore.UTXO)
}

func outpointKey(txid string, vout uint32) string {
	return fmt.Sprintf("%s:%d", txid, vout)
}

func isAlreadyBroadcastErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already have transaction") ||
		strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "transaction already exists in the blockchain")
}
