package core

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/decred/dcrd/blockchain/standalone/v2"
	"github.com/decred/dcrd/chaincfg/v3"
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

// ScannerConfig configures the approval-bound Decred block scanner.
type ScannerConfig struct {
	Params               *chaincfg.Params
	MaxReorgRescanBlocks int64
	MinSatsPerByte       uint64
	MaxSatsPerByte       uint64
	MinConfirmations     int64
	MaxMempoolScanPerTry int
	Logger               zerolog.Logger
	OnMetric             MetricCallback
}

// Scanner implements Layer-1 approval-bound Decred block scanning, voting-block
// reorg/disapproval detection, TxTreeRegular + version-0 parsing, memo extraction,
// market fee calculation, and deterministic subsidy-only confirmation counting.
type Scanner struct {
	rpc          rpc.DCRRPC
	store        *Store
	params       *chaincfg.Params
	subsidyCache *standalone.SubsidyCache
	cfg          ScannerConfig
	logger       zerolog.Logger
	onMetric     MetricCallback

	currentHeight atomic.Int64
	reorgCount    atomic.Uint64
	txBlockLock   *sync.Mutex
	onReorg       func()
}

// NewScanner constructs a Decred core Scanner.
func NewScanner(client rpc.DCRRPC, store *Store, cfg ScannerConfig, txBlockLock *sync.Mutex, onReorg func()) (*Scanner, error) {
	if client == nil {
		return nil, fmt.Errorf("dcrd rpc client is required")
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if cfg.Params == nil {
		cfg.Params = chaincfg.MainNetParams()
	}
	if cfg.MaxReorgRescanBlocks <= 0 {
		cfg.MaxReorgRescanBlocks = 144
	}
	if cfg.MinSatsPerByte == 0 {
		cfg.MinSatsPerByte = DefaultMinSatsPerByte
	}
	if cfg.MaxSatsPerByte == 0 {
		cfg.MaxSatsPerByte = DefaultMaxSatsPerByte
	}
	if cfg.MinConfirmations <= 0 {
		cfg.MinConfirmations = DefaultMinConfirmations
	}
	if cfg.MaxMempoolScanPerTry <= 0 {
		cfg.MaxMempoolScanPerTry = 500
	}
	if txBlockLock == nil {
		txBlockLock = &sync.Mutex{}
	}
	return &Scanner{
		rpc:          client,
		store:        store,
		params:       cfg.Params,
		subsidyCache: standalone.NewSubsidyCache(cfg.Params),
		cfg:          cfg,
		logger:       cfg.Logger.With().Str("module", "decred_scanner").Logger(),
		onMetric:     cfg.OnMetric,
		txBlockLock:  txBlockLock,
		onReorg:      onReorg,
	}, nil
}

// ApprovedHeight returns max(0, bestHeight-1) so the scanner never observes an
// unvoted tip block before stakeholders cast VoteBits in the next block.
func (s *Scanner) ApprovedHeight(ctx context.Context) (int64, error) {
	tip, err := s.rpc.GetBlockCount(ctx)
	if err != nil {
		return 0, err
	}
	if tip <= 0 {
		return 0, nil
	}
	return tip - 1, nil
}

// CurrentHeight returns the last approved height processed by the scanner.
func (s *Scanner) CurrentHeight() int64 {
	return s.currentHeight.Load()
}

// SetCurrentHeight updates the scanner's last processed approved height.
func (s *Scanner) SetCurrentHeight(h int64) {
	s.currentHeight.Store(h)
}

// ReorgCount returns the number of reorgs detected since startup.
func (s *Scanner) ReorgCount() uint64 {
	return s.reorgCount.Load()
}

func (s *Scanner) emitMetric(name string) {
	if s.onMetric != nil {
		s.onMetric(name)
	}
}

// FetchApprovedBlock executes the full Layer-1 approval-bound scan for fetchHeight:
//  1. Fetches voting block V at fetchHeight+1 (returns ErrUnavailableBlock if unmined).
//  2. Detects PoW reorgs AND voting-block VoteBits flips via BlockMeta[h-1].BlockHash vs V.PreviousHash.
//  3. Checks V.VoteBits & 0x0001; disapproved blocks yield zero observations and zero UTXOs.
//  4. Parses B.RawTx ONLY (skipping coinbase and ignoring B.RawSTx), enforcing vout.Version == 0.
//  5. Updates VaultUTXOStore, BlockMeta, ObservedTx, and TxBlock atomically.
func (s *Scanner) FetchApprovedBlock(ctx context.Context, fetchHeight int64, vaults VaultResolver) (*BlockScanResult, error) {
	if fetchHeight < 0 {
		return nil, btypes.ErrUnavailableBlock
	}
	if vaults == nil {
		return nil, fmt.Errorf("%w: vault resolver is nil", rpc.ErrRetryableLookup)
	}

	// Step 1: Fetch voting block V at fetchHeight+1.
	vHash, err := s.rpc.GetBlockHash(ctx, fetchHeight+1)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return nil, btypes.ErrUnavailableBlock
		}
		return nil, fmt.Errorf("fail to get voting block hash at height %d: %w", fetchHeight+1, err)
	}
	vHdr, err := s.rpc.GetBlockHeaderVerbose(ctx, vHash)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return nil, btypes.ErrUnavailableBlock
		}
		return nil, fmt.Errorf("fail to get voting block header %s: %w", vHash, err)
	}
	if vHdr.Confirmations < 1 || vHdr.Hash == "" || vHdr.PreviousHash == "" {
		return nil, btypes.ErrUnavailableBlock
	}

	res := &BlockScanResult{
		Height:     fetchHeight,
		BlockHash:  vHdr.PreviousHash,
		VotingHash: vHdr.Hash,
		Approved:   (vHdr.VoteBits & VoteBitsApprovedMask) != 0,
	}

	// Step 2: Detect PoW reorgs AND voting-block replacements (B[h] -> B[h]').
	reorgRes, err := s.processReorg(ctx, fetchHeight, vHdr, vaults)
	if err != nil {
		return nil, fmt.Errorf("%w: fail to process decred reorg at height %d: %w", rpc.ErrRetryableLookup, fetchHeight, err)
	}
	if reorgRes != nil {
		res.ReorgDetected = true
		res.ErrataTxs = reorgRes.errataTxs
		res.RescannedTxs = reorgRes.rescannedTxs
	}

	// Step 3: If stakeholders disapproved B[fetchHeight], persist voting-block meta
	// with empty transactions and emit zero observations / zero UTXOs.
	if !res.Approved {
		s.logger.Warn().
			Int64("height", fetchHeight).
			Str("block_hash", vHdr.PreviousHash).
			Str("voting_hash", vHdr.Hash).
			Uint16("votebits", vHdr.VoteBits).
			Msg("regular transaction tree disapproved by stakeholders; skipping block")

		if err := s.store.SaveBlockMeta(&BlockMeta{
			Height:       fetchHeight,
			PreviousHash: vHdr.PreviousHash,
			BlockHash:    vHdr.Hash,
		}); err != nil {
			return nil, fmt.Errorf("fail to save disapproved block meta at %d: %w", fetchHeight, err)
		}
		s.commitReorg(reorgRes)
		s.currentHeight.Store(fetchHeight)
		s.pruneOldState(fetchHeight)
		return res, nil
	}

	// Step 4: Block is approved — fetch B[fetchHeight] with full decoded regular txs.
	blk, err := s.rpc.GetBlockVerboseTx(ctx, vHdr.PreviousHash)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return nil, btypes.ErrUnavailableBlock
		}
		return nil, fmt.Errorf("%w: fail to get approved block %s: %w", rpc.ErrRetryableLookup, vHdr.PreviousHash, err)
	}
	if blk.Height != fetchHeight || !strings.EqualFold(blk.Hash, vHdr.PreviousHash) {
		return nil, fmt.Errorf("%w: block header mismatch at height %d (got height %d hash %s)",
			rpc.ErrRetryableLookup, fetchHeight, blk.Height, blk.Hash)
	}

	obsTxs, createdUTXOs, spentUTXOs, marketFeeRate, err := s.extractBlockTxs(ctx, blk, vaults, false)
	if err != nil {
		return nil, err
	}
	res.ObservedTxs = obsTxs
	res.MarketFeeRate = marketFeeRate

	// Step 5: Persist VaultUTXOStore, BlockMeta (BlockHash = voting block V.Hash!),
	// and tracked observed txs/TxBlocks.
	if err := s.store.RecordApprovedBlockUTXOs(fetchHeight, createdUTXOs, spentUTXOs); err != nil {
		return nil, fmt.Errorf("%w: fail to record approved vault UTXOs at %d: %w", rpc.ErrRetryableLookup, fetchHeight, err)
	}

	if err := s.store.UpdateBlockMeta(fetchHeight, func(bm *BlockMeta) {
		bm.PreviousHash = vHdr.PreviousHash
		bm.BlockHash = vHdr.Hash
		for _, tx := range obsTxs {
			if vaults.IsVaultAddress(tx.Sender) {
				bm.AddSelfTransaction(tx.Tx)
			} else {
				bm.AddCustomerTransaction(tx.Tx)
			}
		}
	}); err != nil {
		return nil, fmt.Errorf("fail to save block meta at %d: %w", fetchHeight, err)
	}

	// Atomically track newly observed transactions and their TxBlock for Layer-2 finality.
	s.txBlockLock.Lock()
	filtered, trackErr := s.store.TrackObservedTxsWithBlocks(fetchHeight, blk.Hash, fetchHeight, obsTxs)
	s.txBlockLock.Unlock()
	if trackErr != nil {
		return nil, fmt.Errorf("%w: fail to track observed txs at height %d: %w", rpc.ErrRetryableLookup, fetchHeight, trackErr)
	}
	res.ObservedTxs = filtered

	s.commitReorg(reorgRes)
	s.currentHeight.Store(fetchHeight)
	s.pruneOldState(fetchHeight)
	return res, nil
}

type reorgResult struct {
	affectedMetas []*BlockMeta
	errataTxs     []ErrataTx
	rescannedTxs  []ObservedTx
}

type replacementBlockData struct {
	height    int64
	blockHash string
	meta      *BlockMeta
	approved  bool
	txs       []ObservedTx
	created   []UTXO
	spent     []OutPoint
}

// processReorg checks whether BlockMeta[fetchHeight-1].BlockHash (the previous
// voting block hash(B[fetchHeight])) matches vHdr.PreviousHash (the current
// main-chain hash(B[fetchHeight])). A mismatch catches BOTH classic PoW reorgs
// AND Decred voting-block replacements B[h] -> B[h]' that flip VoteBits!
//
// Execution is strictly two-phase: Phase 1 performs all RPC fetches, replacement
// extractions, and ConfirmTxApproved checks in memory with zero LevelDB writes.
// Phase 2 mutates LevelDB only after every check succeeds, so a transient error
// or unvoted-tip TxStatusUnknown retry never leaves partially committed state.
func (s *Scanner) processReorg(
	ctx context.Context,
	fetchHeight int64,
	vHdr *dcrtypes.GetBlockHeaderVerboseResult,
	vaults VaultResolver,
) (*reorgResult, error) {
	if fetchHeight <= 0 {
		return nil, nil
	}
	prevMeta, err := s.store.GetBlockMeta(fetchHeight - 1)
	if err != nil {
		return nil, err
	}
	if prevMeta == nil || strings.EqualFold(prevMeta.BlockHash, vHdr.PreviousHash) {
		return nil, nil
	}

	s.logger.Warn().
		Int64("fetch_height", fetchHeight).
		Str("stored_voting_hash", prevMeta.BlockHash).
		Str("chain_block_hash", vHdr.PreviousHash).
		Msg("Decred reorg or voting-block replacement detected")

	// Phase 1: Walk back through stored BlockMetas to find the fork point.
	allMetas, err := s.store.GetBlockMetas()
	if err != nil {
		return nil, err
	}
	var affected []*BlockMeta
	earliestHeight := fetchHeight
	for i := len(allMetas) - 1; i >= 0; i-- {
		bm := allMetas[i]
		if bm.Height >= fetchHeight {
			continue
		}
		if fetchHeight-bm.Height > s.cfg.MaxReorgRescanBlocks {
			break
		}
		currVHash, err := s.rpc.GetBlockHash(ctx, bm.Height+1)
		if err != nil {
			return nil, fmt.Errorf("reorg getblockhash(%d): %w", bm.Height+1, err)
		}
		if strings.EqualFold(bm.BlockHash, currVHash) {
			break
		}
		affected = append(affected, bm)
		if bm.Height < earliestHeight {
			earliestHeight = bm.Height
		}
	}
	if len(affected) == 0 {
		return nil, nil
	}

	// Reverse affected so heights are processed ascending from fork point.
	for l, r := 0, len(affected)-1; l < r; l, r = l+1, r-1 {
		affected[l], affected[r] = affected[r], affected[l]
	}

	// Phase 1a: Fetch and parse replacement blocks in memory (zero DB writes).
	replacements := make([]replacementBlockData, 0, len(affected))
	for _, oldBM := range affected {
		h := oldBM.Height
		newVHash, err := s.rpc.GetBlockHash(ctx, h+1)
		if err != nil {
			return nil, fmt.Errorf("rescan getblockhash(%d): %w", h+1, err)
		}
		newVHdr, err := s.rpc.GetBlockHeaderVerbose(ctx, newVHash)
		if err != nil {
			return nil, fmt.Errorf("rescan getblockheader(%s): %w", newVHash, err)
		}
		if newVHdr.Confirmations < 1 || newVHdr.Hash == "" || newVHdr.PreviousHash == "" {
			return nil, fmt.Errorf("rescan voting block %s at height %d is not confirmed", newVHash, h+1)
		}
		newBM := &BlockMeta{
			Height:       h,
			PreviousHash: newVHdr.PreviousHash,
			BlockHash:    newVHdr.Hash,
		}
		rb := replacementBlockData{
			height: h,
			meta:   newBM,
		}
		if (newVHdr.VoteBits & VoteBitsApprovedMask) != 0 {
			blk, err := s.rpc.GetBlockVerboseTx(ctx, newVHdr.PreviousHash)
			if err != nil {
				return nil, fmt.Errorf("rescan getblock(%s): %w", newVHdr.PreviousHash, err)
			}
			if blk.Height != h || !strings.EqualFold(blk.Hash, newVHdr.PreviousHash) {
				return nil, fmt.Errorf("rescan block mismatch at height %d (got height %d hash %s)", h, blk.Height, blk.Hash)
			}
			txs, created, spent, _, err := s.extractBlockTxs(ctx, blk, vaults, false)
			if err != nil {
				return nil, fmt.Errorf("rescan extract height %d: %w", h, err)
			}
			for _, tx := range txs {
				if vaults.IsVaultAddress(tx.Sender) {
					newBM.AddSelfTransaction(tx.Tx)
				} else {
					newBM.AddCustomerTransaction(tx.Tx)
				}
			}
			rb.approved = true
			rb.blockHash = blk.Hash
			rb.txs = txs
			rb.created = created
			rb.spent = spent
		}
		replacements = append(replacements, rb)
	}

	// Phase 1b: Re-confirm every transaction previously observed in the affected blocks
	// before committing any LevelDB writes. Unlike Bitcoin, ConfirmTx MUST verify that
	// the tx is in an APPROVED block (nextHeader.VoteBits & 0x0001 == 1), NOT merely
	// present in dcrd --txindex!
	var errata []ErrataTx
	var errataTxIDs []string
	seenErrata := make(map[string]struct{})
	for _, oldBM := range affected {
		allOldTxs := append(append([]string(nil), oldBM.CustomerTransactions...), oldBM.SelfTransactions...)
		for _, txid := range allOldTxs {
			status, err := s.ConfirmTxApproved(ctx, txid)
			if err != nil || status == TxStatusUnknown {
				return nil, fmt.Errorf("fail to re-confirm reorged tx %s at height %d: %w", txid, oldBM.Height, err)
			}
			if status == TxStatusErrata {
				key := strings.ToLower(txid)
				if _, dup := seenErrata[key]; !dup {
					seenErrata[key] = struct{}{}
					errata = append(errata, ErrataTx{
						TxID:  txid,
						Chain: common.DCRChain,
					})
					errataTxIDs = append(errataTxIDs, txid)
				}
			}
		}
	}

	// Phase 2: All RPC lookups and re-confirmations succeeded; commit local state.
	if err := s.store.RollbackUTXOsFrom(earliestHeight); err != nil {
		return nil, fmt.Errorf("fail to rollback vault UTXOs from height %d: %w", earliestHeight, err)
	}
	for _, rb := range replacements {
		if !rb.approved {
			continue
		}
		if err := s.store.RecordApprovedBlockUTXOs(rb.height, rb.created, rb.spent); err != nil {
			return nil, fmt.Errorf("rescan record UTXOs height %d: %w", rb.height, err)
		}
	}

	var rescanned []ObservedTx
	s.txBlockLock.Lock()
	for _, txid := range errataTxIDs {
		// Untrack invalidated txs so if a later approved block re-mines one
		// (Scenario 3), the scanner observes it cleanly once.
		if err := s.store.UntrackObservedTx(txid); err != nil {
			s.txBlockLock.Unlock()
			return nil, fmt.Errorf("fail to untrack errata tx %s: %w", txid, err)
		}
		if err := s.store.DeleteTxBlock(txid); err != nil {
			s.txBlockLock.Unlock()
			return nil, fmt.Errorf("fail to delete errata tx block %s: %w", txid, err)
		}
	}
	for _, rb := range replacements {
		if !rb.approved || len(rb.txs) == 0 {
			continue
		}
		added, trackErr := s.store.TrackObservedTxsWithBlocks(rb.height, rb.blockHash, fetchHeight, rb.txs)
		if trackErr != nil {
			s.txBlockLock.Unlock()
			return nil, fmt.Errorf("rescan track observed txs height %d: %w", rb.height, trackErr)
		}
		rescanned = append(rescanned, added...)
	}
	s.txBlockLock.Unlock()

	for _, rb := range replacements {
		if err := s.store.SaveBlockMeta(rb.meta); err != nil {
			return nil, fmt.Errorf("fail to persist replacement block meta %d: %w", rb.height, err)
		}
	}

	return &reorgResult{
		affectedMetas: affected,
		errataTxs:     errata,
		rescannedTxs:  rescanned,
	}, nil
}

func (s *Scanner) commitReorg(reorgRes *reorgResult) {
	if reorgRes == nil {
		return
	}
	s.reorgCount.Add(1)
	if s.onReorg != nil {
		s.onReorg()
	}
}

// ConfirmTxApproved checks whether txid currently lives in a PoS-APPROVED block
// on the active chain (hdrC.Confirmations >= 2 && hdrNext.VoteBits & 0x0001 == 1).
// Returns TxStatusErrata if txid does not exist, lives only in an orphaned block,
// or lives in a stakeholder-disapproved block (even if dcrd --txindex still
// returns positive Confirmations for that disapproved block!).
func (s *Scanner) ConfirmTxApproved(ctx context.Context, txid string) (TxCheckStatus, error) {
	tx, err := s.rpc.GetRawTransactionVerbose(ctx, txid)
	if err != nil {
		if rpc.IsTxNotFoundErr(err) {
			return TxStatusErrata, nil
		}
		return TxStatusUnknown, err
	}
	if tx.BlockHash == "" {
		// Reverted to mempool (no longer in an approved block).
		return TxStatusErrata, nil
	}
	if tx.Confirmations < 1 {
		// Stale off-chain txindex entry.
		return TxStatusErrata, nil
	}
	hdrC, err := s.rpc.GetBlockHeaderVerbose(ctx, tx.BlockHash)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return TxStatusErrata, nil
		}
		return TxStatusUnknown, err
	}
	if hdrC.Confirmations < 1 {
		return TxStatusErrata, nil
	}
	if hdrC.Confirmations == 1 || hdrC.NextHash == "" {
		// Unvoted tip block — not approved yet; wait rather than emitting false errata.
		return TxStatusUnknown, nil
	}
	hdrNext, err := s.rpc.GetBlockHeaderVerbose(ctx, hdrC.NextHash)
	if err != nil {
		return TxStatusUnknown, err
	}
	if hdrNext.Confirmations < 1 {
		return TxStatusUnknown, nil
	}
	if (hdrNext.VoteBits & VoteBitsApprovedMask) == 0 {
		// Stakeholder-disapproved regular tree!
		return TxStatusErrata, nil
	}
	return TxStatusConfirmed, nil
}

// extractBlockTxs parses ONLY blk.RawTx (TxTreeRegular), skipping coinbase and
// ignoring blk.RawSTx (stake tree). Enforces vout.Version == 0 everywhere.
func (s *Scanner) extractBlockTxs(
	ctx context.Context,
	blk *dcrtypes.GetBlockVerboseResult,
	vaults VaultResolver,
	mempoolOnly bool,
) ([]ObservedTx, []UTXO, []OutPoint, uint64, error) {
	var observed []ObservedTx
	var created []UTXO
	var spent []OutPoint

	var totalNonVaultFeeAtoms uint64
	var totalNonVaultBytes uint64

	for i := range blk.RawTx {
		tx := &blk.RawTx[i]
		if len(tx.Vin) == 0 || tx.Vin[0].IsCoinBase() {
			continue
		}

		// Record all regular-tree spends for VaultUTXOStore tracking.
		for _, vin := range tx.Vin {
			if vin.Tree == wire.TxTreeRegular && vin.Txid != "" {
				spent = append(spent, OutPoint{TxID: vin.Txid, Vout: vin.Vout})
			}
		}

		// Inspect outputs for vault payments (strict version-0 enforcement) and
		// stage vault UTXOs per tx so non-self dust outputs (< DustThresholdAtoms)
		// are never indexed in VaultUTXOStore.
		hasSpendableVaultOutput := false
		var txCreated []UTXO
		for _, vout := range tx.Vout {
			if vout.Version != 0 {
				if vout.Value > 0 {
					s.emitMetric(MetricInvalidScriptVersion)
				}
				continue
			}
			pkScript, err := hex.DecodeString(vout.ScriptPubKey.Hex)
			if err != nil {
				continue
			}
			st, addrs := stdscript.ExtractAddrsV0(pkScript, s.params)
			if st != stdscript.STPubKeyHashEcdsaSecp256k1 || len(addrs) != 1 {
				continue
			}
			addrStr := addrs[0].String()
			if vaults.IsVaultAddress(addrStr) {
				atoms, err := AtomsFromDCR(vout.Value)
				if err == nil && atoms > 0 {
					if uint64(atoms) >= DustThresholdAtoms {
						hasSpendableVaultOutput = true
					}
					txCreated = append(txCreated, UTXO{
						TxID:          tx.Txid,
						Vout:          vout.N,
						Tree:          wire.TxTreeRegular,
						Address:       addrStr,
						Value:         atoms,
						ScriptPubKey:  pkScript,
						ScriptVersion: 0,
						Height:        blk.Height,
					})
				}
			}
		}

		// Determine if this tx could be a vault spend without an unnecessary RPC
		// for unrelated user-to-user transactions.
		isCandidateSpend, err := s.isVaultSpendCandidate(tx, vaults)
		if err != nil {
			return nil, nil, nil, 0, fmt.Errorf("%w: check vault spend candidate %s: %w", rpc.ErrRetryableLookup, tx.Txid, err)
		}

		if !hasSpendableVaultOutput && !isCandidateSpend {
			// Pure non-vault regular tx (or unsolicited sub-dust spam): fold into
			// market fee rate using Decred's consensus witness vin.AmountIn (zero extra RPCs!).
			if feeAtoms, txBytes, ok := calcTxFeeFromWitness(tx); ok && txBytes > 0 {
				totalNonVaultFeeAtoms += feeAtoms
				totalNonVaultBytes += txBytes
			}
			continue
		}

		appendTxCreated := func(isVaultSender bool) {
			for _, u := range txCreated {
				if isVaultSender {
					u.IsSelf = true
					created = append(created, u)
				} else if uint64(u.Value) >= DustThresholdAtoms {
					created = append(created, u)
				}
			}
		}

		obs, isVaultRelated, isVaultSender, err := s.parseVaultTx(ctx, tx, blk.Height, vaults)
		if err != nil {
			if errors.Is(err, rpc.ErrRetryableLookup) {
				return nil, nil, nil, 0, err
			}
			appendTxCreated(false)
			s.logger.Warn().Err(err).Str("txid", tx.Txid).Msg("skipping malformed vault-related tx")
			continue
		}
		appendTxCreated(isVaultSender)
		if !isVaultRelated {
			if feeAtoms, txBytes, ok := calcTxFeeFromWitness(tx); ok && txBytes > 0 {
				totalNonVaultFeeAtoms += feeAtoms
				totalNonVaultBytes += txBytes
			}
			continue
		}
		if mempoolOnly && !isVaultSender {
			continue
		}
		if obs != nil {
			observed = append(observed, *obs)
		}
	}

	var marketFeeRate uint64
	if totalNonVaultBytes > 0 {
		// Round up to avoid underpaying on quiet blocks; caller clamps [Min, Max].
		marketFeeRate = (totalNonVaultFeeAtoms + totalNonVaultBytes - 1) / totalNonVaultBytes
	}
	return observed, created, spent, marketFeeRate, nil
}

// isVaultSpendCandidate checks fast local signals (VaultUTXOStore hit OR P2PKH
// scriptSig pubkey hashing via BLAKE-256 to a known vault address) so non-vault
// transactions never trigger prevout RPCs.
func (s *Scanner) isVaultSpendCandidate(tx *dcrtypes.TxRawResult, vaults VaultResolver) (bool, error) {
	if len(tx.Vin) == 0 || tx.Vin[0].IsCoinBase() {
		return false, nil
	}
	// Signal 1: Any input matches a tracked vault UTXO in LevelDB.
	for _, vin := range tx.Vin {
		if vin.Tree == wire.TxTreeRegular && vin.Txid != "" {
			tracked, err := s.store.HasTrackedVaultUTXO(vin.Txid, vin.Vout)
			if err != nil {
				return false, err
			}
			if tracked {
				return true, nil
			}
		}
	}
	// Signal 2: vin[0] scriptSig pushes a 33-byte compressed pubkey whose
	// BLAKE-256 P2PKH address belongs to vaults (handles cold/unindexed vault spends).
	if tx.Vin[0].ScriptSig != nil && tx.Vin[0].ScriptSig.Hex != "" {
		if sigScript, err := hex.DecodeString(tx.Vin[0].ScriptSig.Hex); err == nil {
			if addr := extractP2PKHAddrFromSigScript(sigScript, s.params); addr != "" && vaults.IsVaultAddress(addr) {
				return true, nil
			}
		}
	}
	return false, nil
}

// extractP2PKHAddrFromSigScript checks if sigScript ends with a 33-byte
// compressed secp256k1 pubkey push and returns its BLAKE-256 P2PKH address.
func extractP2PKHAddrFromSigScript(sigScript []byte, params *chaincfg.Params) string {
	tok := txscript.MakeScriptTokenizer(0, sigScript)
	var pushes [][]byte
	for tok.Next() {
		if d := tok.Data(); len(d) > 0 {
			pushes = append(pushes, d)
		}
	}
	if tok.Err() != nil || len(pushes) != 2 {
		return ""
	}
	pubBytes := pushes[1]
	if len(pubBytes) != 33 || (pubBytes[0] != 0x02 && pubBytes[0] != 0x03) {
		return ""
	}
	// Derive via stdaddr (RIPEMD160(BLAKE256(pubBytes))).
	addr, err := stdscriptPubKeyToP2PKH(pubBytes, params)
	if err != nil {
		return ""
	}
	return addr
}

func stdscriptPubKeyToP2PKH(compPubKey []byte, params *chaincfg.Params) (string, error) {
	pkScript, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_DUP).
		AddOp(txscript.OP_HASH160).
		AddData(hash160Blake256(compPubKey)).
		AddOp(txscript.OP_EQUALVERIFY).
		AddOp(txscript.OP_CHECKSIG).
		Script()
	if err != nil {
		return "", err
	}
	st, addrs := stdscript.ExtractAddrsV0(pkScript, params)
	if st != stdscript.STPubKeyHashEcdsaSecp256k1 || len(addrs) != 1 {
		return "", fmt.Errorf("failed to extract P2PKH address")
	}
	return addrs[0].String(), nil
}

// hash160Blake256 computes RIPEMD160(BLAKE256(data)) via dcrd's stdaddr package.
func hash160Blake256(data []byte) []byte {
	// Delegate directly to dcrd/txscript/v4/stdaddr.Hash160 via Decode/New helper:
	// imported in txbuilder.go via stdaddr.Hash160.
	return dcrHash160(data)
}

// parseVaultTx constructs an ObservedTx for a vault inbound or vault outbound tx.
func (s *Scanner) parseVaultTx(
	ctx context.Context,
	tx *dcrtypes.TxRawResult,
	height int64,
	vaults VaultResolver,
) (*ObservedTx, bool, bool, error) {
	sender, err := s.resolveSender(ctx, tx)
	if err != nil {
		return nil, false, false, err
	}
	if sender == "" {
		return nil, false, false, nil
	}

	isVaultSender := vaults.IsVaultAddress(sender)
	memo, nonPrintable := ExtractMemo(tx, s.params)
	if nonPrintable {
		s.emitMetric(MetricMemoNonPrintable)
	}

	var destAddr string
	var totalAtoms uint64

	if isVaultSender {
		// Vault outbound / migration / consolidation:
		// First non-vault output (version 0) is the destination; if all outputs pay
		// the sender vault itself, treat as consolidation (self-to-self).
		for _, vout := range tx.Vout {
			if vout.Version != 0 {
				continue
			}
			pkScript, err := hex.DecodeString(vout.ScriptPubKey.Hex)
			if err != nil {
				continue
			}
			st, addrs := stdscript.ExtractAddrsV0(pkScript, s.params)
			if st == stdscript.STNullData || len(addrs) != 1 {
				continue
			}
			if st != stdscript.STPubKeyHashEcdsaSecp256k1 && st != stdscript.STScriptHash {
				continue
			}
			addr := addrs[0].String()
			if addr == sender {
				continue
			}
			atoms, err := AtomsFromDCR(vout.Value)
			if err != nil || atoms <= 0 {
				continue
			}
			if destAddr == "" {
				destAddr = addr
			}
			if addr == destAddr {
				totalAtoms += uint64(atoms)
			}
		}
		if destAddr == "" {
			// Consolidation back to sender vault.
			for _, vout := range tx.Vout {
				if vout.Version != 0 {
					continue
				}
				pkScript, err := hex.DecodeString(vout.ScriptPubKey.Hex)
				if err != nil {
					continue
				}
				st, addrs := stdscript.ExtractAddrsV0(pkScript, s.params)
				if st != stdscript.STPubKeyHashEcdsaSecp256k1 || len(addrs) != 1 {
					continue
				}
				if addrs[0].String() == sender {
					if atoms, err := AtomsFromDCR(vout.Value); err == nil && atoms > 0 {
						destAddr = sender
						totalAtoms += uint64(atoms)
					}
				}
			}
		}
	} else {
		// Customer inbound: find the first version-0 P2PKH output paying a vault
		// and sum all outputs paying that vault address.
		for _, vout := range tx.Vout {
			if vout.Version != 0 {
				continue
			}
			pkScript, err := hex.DecodeString(vout.ScriptPubKey.Hex)
			if err != nil {
				continue
			}
			st, addrs := stdscript.ExtractAddrsV0(pkScript, s.params)
			if st != stdscript.STPubKeyHashEcdsaSecp256k1 || len(addrs) != 1 {
				continue
			}
			addr := addrs[0].String()
			if !vaults.IsVaultAddress(addr) {
				continue
			}
			atoms, err := AtomsFromDCR(vout.Value)
			if err != nil || atoms <= 0 || uint64(atoms) < DustThresholdAtoms {
				continue
			}
			if destAddr == "" {
				destAddr = addr
			}
			if addr == destAddr {
				totalAtoms += uint64(atoms)
			}
		}
		// Enforce dust threshold on customer inbounds (0.0001 DCR = 10,000 atoms).
		if totalAtoms < DustThresholdAtoms {
			return nil, false, false, nil
		}
	}

	if destAddr == "" || totalAtoms == 0 {
		return nil, false, isVaultSender, nil
	}

	feeAtoms, _, _ := calcTxFeeFromWitness(tx)
	var gas common.Gas
	if feeAtoms > 0 {
		gas = common.Gas{common.NewCoin(common.DCRAsset, cosmos.NewUint(feeAtoms))}
	}

	obs := &ObservedTx{
		BlockHeight: height,
		Tx:          tx.Txid,
		Sender:      sender,
		To:          destAddr,
		Coins:       common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(totalAtoms))},
		Memo:        memo,
		Gas:         gas,
	}
	return obs, true, isVaultSender, nil
}

// resolveSender extracts the single refund-safe sender address from vin[0]'s
// previous output, enforcing Version == 0 and standard P2PKH/P2SH script type.
func (s *Scanner) resolveSender(ctx context.Context, tx *dcrtypes.TxRawResult) (string, error) {
	if len(tx.Vin) == 0 || tx.Vin[0].IsCoinBase() || tx.Vin[0].Txid == "" {
		return "", nil
	}
	prevTx, err := s.rpc.GetRawTransactionVerbose(ctx, tx.Vin[0].Txid)
	if err != nil {
		return "", rpc.ClassifyLookupError(fmt.Sprintf("get prev tx %s", tx.Vin[0].Txid), err)
	}
	voutIdx := tx.Vin[0].Vout
	if int(voutIdx) >= len(prevTx.Vout) {
		return "", fmt.Errorf("prev tx %s has no vout %d", tx.Vin[0].Txid, voutIdx)
	}
	prevOut := prevTx.Vout[voutIdx]
	if prevOut.Version != 0 {
		s.emitMetric(MetricInvalidScriptVersion)
		return "", nil
	}
	pkScript, err := hex.DecodeString(prevOut.ScriptPubKey.Hex)
	if err != nil {
		return "", fmt.Errorf("invalid prevout script hex in %s:%d: %w", tx.Vin[0].Txid, voutIdx, err)
	}
	st, addrs := stdscript.ExtractAddrsV0(pkScript, s.params)
	if len(addrs) != 1 {
		return "", nil
	}
	if st != stdscript.STPubKeyHashEcdsaSecp256k1 && st != stdscript.STScriptHash {
		return "", nil
	}
	return addrs[0].String(), nil
}

// ExtractMemo concatenates all version-0 OP_RETURN (STNullData) payloads in vout
// order using Decred's two-step MakeScriptTokenizer(0, pkScript):
//   - Step 1: tok.Next() parses OP_RETURN (tok.Data() == nil)
//   - Step 2: tok.Next() parses the canonical push (1-byte, OP_PUSHDATA1, OP_PUSHDATA2)
//
// Bare OP_RETURN (0x6a) yields empty bytes. If any extracted byte is outside
// printable ASCII (0x20..0x7e), returns ("", true) so THORChain cleanly refunds the
// inbound and increments observer_errors_total{error_name="memo_non_printable"}.
func ExtractMemo(tx *dcrtypes.TxRawResult, _ *chaincfg.Params) (string, bool) {
	var buf []byte
	for _, vout := range tx.Vout {
		if vout.Version != 0 {
			continue
		}
		pkScript, err := hex.DecodeString(vout.ScriptPubKey.Hex)
		if err != nil || len(pkScript) == 0 {
			continue
		}
		if stdscript.DetermineScriptTypeV0(pkScript) != stdscript.STNullData {
			continue
		}
		tok := txscript.MakeScriptTokenizer(0, pkScript)
		if !tok.Next() || tok.Opcode() != txscript.OP_RETURN {
			continue
		}
		if tok.Next() {
			data := tok.Data()
			if len(data) > 0 {
				buf = append(buf, data...)
			}
		}
		if tok.Err() != nil {
			continue
		}
	}
	if len(buf) == 0 {
		return "", false
	}
	for _, b := range buf {
		if b < 0x20 || b > 0x7e {
			return "", true
		}
	}
	return string(buf), false
}

// calcTxFeeFromWitness computes exact transaction fee in atoms and byte size
// directly from Decred's consensus witness vin.AmountIn (zero extra RPCs).
func calcTxFeeFromWitness(tx *dcrtypes.TxRawResult) (uint64, uint64, bool) {
	if len(tx.Vin) == 0 || tx.Vin[0].IsCoinBase() {
		return 0, 0, false
	}
	var totalIn int64
	for _, vin := range tx.Vin {
		if vin.AmountIn <= 0 {
			return 0, 0, false
		}
		atoms, err := AtomsFromDCR(vin.AmountIn)
		if err != nil || atoms <= 0 {
			return 0, 0, false
		}
		totalIn += atoms
	}
	var totalOut int64
	for _, vout := range tx.Vout {
		atoms, err := AtomsFromDCR(vout.Value)
		if err != nil || atoms < 0 {
			return 0, 0, false
		}
		totalOut += atoms
	}
	if totalIn < totalOut {
		return 0, 0, false
	}
	txBytes := uint64(len(tx.Hex) / 2)
	return uint64(totalIn - totalOut), txBytes, true
}

// FetchMemPoolVaultSpends scans dcrd's mempool ONLY for vault-originated spends
// (outbound/migration/consolidation), matching THORChain's BCH FetchMemPool contract
// so THORChain learns promptly that a vault outbound has been broadcast without
// ever crediting unconfirmed customer inbounds.
func (s *Scanner) FetchMemPoolVaultSpends(ctx context.Context, height int64, vaults VaultResolver) ([]ObservedTx, error) {
	txIDs, err := s.rpc.GetRawMempool(ctx)
	if err != nil {
		return nil, fmt.Errorf("fail to get decred mempool: %w", err)
	}
	inMempool := make(map[string]struct{}, len(txIDs))
	for _, id := range txIDs {
		inMempool[strings.ToLower(id)] = struct{}{}
	}
	if err := s.store.PruneMempoolTx(func(txid string) bool {
		_, ok := inMempool[strings.ToLower(txid)]
		return !ok
	}); err != nil {
		s.logger.Err(err).Msg("fail to prune stale decred mempool cache")
	}

	var out []ObservedTx
	looked := 0
	for _, txid := range txIDs {
		if looked >= s.cfg.MaxMempoolScanPerTry {
			break
		}
		added, err := s.store.TrackMempoolTx(txid)
		if err != nil || !added {
			continue
		}
		looked++
		tx, err := s.rpc.GetRawTransactionVerbose(ctx, txid)
		if err != nil {
			_ = s.store.UntrackMempoolTx(txid)
			continue
		}
		cand, err := s.isVaultSpendCandidate(tx, vaults)
		if err != nil {
			_ = s.store.UntrackMempoolTx(txid)
			continue
		}
		if !cand {
			continue
		}
		obs, isVaultRelated, isVaultSender, err := s.parseVaultTx(ctx, tx, height, vaults)
		if err != nil {
			if errors.Is(err, rpc.ErrRetryableLookup) {
				_ = s.store.UntrackMempoolTx(txid)
			}
			continue
		}
		if isVaultRelated && isVaultSender && obs != nil {
			out = append(out, *obs)
		}
	}
	return out, nil
}

// ClampFeeRate clamps a raw market fee rate (atoms/byte) to [MinSatsPerByte, MaxSatsPerByte].
func (s *Scanner) ClampFeeRate(raw uint64) uint64 {
	if raw < s.cfg.MinSatsPerByte {
		return s.cfg.MinSatsPerByte
	}
	if raw > s.cfg.MaxSatsPerByte {
		return s.cfg.MaxSatsPerByte
	}
	return raw
}

// TotalBlockSubsidy returns the deterministic total Decred block subsidy in atoms
// (PoW + PoS + Treasury, NEVER the 1% PoW-only coinbase and NEVER miner fees)
// via dcrd's standalone.SubsidyCache.
func (s *Scanner) TotalBlockSubsidy(blockHeight int64) int64 {
	if blockHeight <= 0 {
		return int64(5 * common.One) // DefaultCoinbase fallback (5.0 DCR)
	}
	sub := s.subsidyCache.CalcBlockSubsidy(blockHeight)
	if sub <= 0 {
		return int64(5 * common.One)
	}
	return sub
}

// RequiredConfirmations computes the additional voted-block confirmations required
// for a set of observed transactions at blockHeight:
//   - Zero-inbound (vault-spend-only) blocks return 0 (finalize immediately once PoS-approved).
//   - Customer inbounds use deterministic total block subsidy (PoW+PoS+Treasury),
//     confMultiplierBasisPoints (default 10000 = 1x total subsidy ~4.95 DCR/conf when Mimir unset;
//     e.g. 100000 = 10x total subsidy ~50 DCR/conf),
//     maxConfirmations cap (e.g. 6), and minConfirmations floor (default 1).
func (s *Scanner) RequiredConfirmations(
	txs []ObservedTx,
	blockHeight int64,
	vaults VaultResolver,
	confMultiplierBasisPoints int64,
	maxConfirmations uint64,
) int64 {
	if len(txs) == 0 {
		return 0
	}
	var totalInboundValue uint64
	for _, item := range txs {
		if vaults != nil && vaults.IsVaultAddress(item.Sender) {
			// Vault outbounds / migrations / consolidations finalize upon PoS approval.
			continue
		}
		totalInboundValue += item.Coins.GetCoin(common.DCRAsset).Amount.Uint64()
	}
	if totalInboundValue == 0 {
		return 0
	}

	subsidy := uint64(s.TotalBlockSubsidy(blockHeight))
	if confMultiplierBasisPoints <= 0 {
		confMultiplierBasisPoints = 10_000 // 1x fallback when Mimir unset
	}
	confValue := (subsidy * uint64(confMultiplierBasisPoints)) / 10_000
	if confValue == 0 {
		confValue = 1
	}

	confirm := totalInboundValue / confValue
	if maxConfirmations > 0 && confirm > maxConfirmations {
		confirm = maxConfirmations
	}
	result := safeInt64FromUint64(confirm)
	if result < s.cfg.MinConfirmations {
		result = s.cfg.MinConfirmations
	}
	return result
}

func (s *Scanner) pruneOldState(height int64) {
	pruneBefore := height - s.cfg.MaxReorgRescanBlocks
	if pruneBefore <= 0 {
		return
	}
	if err := s.store.PruneBlockMeta(pruneBefore, nil); err != nil {
		s.logger.Err(err).Int64("height", pruneBefore).Msg("fail to prune old decred block metas")
	}
	if err := s.store.PruneObservedTxBeforeHeight(pruneBefore); err != nil {
		s.logger.Err(err).Int64("height", pruneBefore).Msg("fail to prune old observed txs")
	}
	if err := s.store.PruneTxBlocksBeforeHeight(pruneBefore); err != nil {
		s.logger.Err(err).Int64("height", pruneBefore).Msg("fail to prune old tx blocks")
	}
	if err := s.store.PruneSpentUTXOsBefore(pruneBefore); err != nil {
		s.logger.Err(err).Int64("height", pruneBefore).Msg("fail to prune old spent vault UTXOs")
	}
}
