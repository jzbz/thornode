package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
)

const (
	// DefaultConfirmationLookupTimeout bounds how long CheckObservationFinality
	// waits while THORChain Observer holds the global deck lock (o.lock). Lookups that
	// finish later remain cached for the next observer tick.
	DefaultConfirmationLookupTimeout = time.Second

	// DefaultMaxDepthResultAge bounds how long a completed async lookup remains
	// usable before re-querying dcrd (2 * THORChainBlockTime = 12s).
	DefaultMaxDepthResultAge = 12 * time.Second

	// unprovenTxGraceBlocks is how many scanner heights an unproven tx without a
	// known block waits before being dropped as errata.
	unprovenTxGraceBlocks = 2
)

var errStaleDepthLookup = errors.New("finality lookup predates a reorg or expired")

func dcrHash160(data []byte) []byte {
	return stdaddr.Hash160(data)
}

type txDepthResult struct {
	approvedExtraConfs int64 // hdrC.Confirmations - 2 when C is on-chain & VoteBits-approved
	approved           bool
	disapproved        bool
	reminedNewHeight   bool
	inMempool          bool
	unvotedTip         bool
	known              *TxBlock
	knownOnChain       bool
	scanBehind         bool
	scannerHeight      int64
	err                error
}

type depthLookup struct {
	done     chan struct{}
	reorgs   uint64
	finished time.Time
	result   txDepthResult
}

func (l *depthLookup) isDone() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// FinalityChecker implements Layer-2 VoteBits-aware finality verification for
// THORChain Observer's finalityChecker interface without blocking the global observer
// deck lock.
type FinalityChecker struct {
	rpc             rpc.DCRRPC
	store           *Store
	scannerHeightFn func() int64
	txBlockLock     *sync.Mutex
	logger          zerolog.Logger

	lookupTimeout time.Duration
	maxResultAge  time.Duration

	reorgs       atomic.Uint64
	depthLookups sync.Map // txid -> *depthLookup
	unprovenTxs  sync.Map // txid -> int64 (first scanner height)
	stopchan     chan struct{}
	stopOnce     sync.Once
}

// NewFinalityChecker creates a Layer-2 VoteBits-aware FinalityChecker.
func NewFinalityChecker(
	client rpc.DCRRPC,
	store *Store,
	scannerHeightFn func() int64,
	txBlockLock *sync.Mutex,
	logger zerolog.Logger,
) *FinalityChecker {
	if txBlockLock == nil {
		txBlockLock = &sync.Mutex{}
	}
	if scannerHeightFn == nil {
		scannerHeightFn = func() int64 { return 0 }
	}
	return &FinalityChecker{
		rpc:             client,
		store:           store,
		scannerHeightFn: scannerHeightFn,
		txBlockLock:     txBlockLock,
		logger:          logger.With().Str("module", "decred_finality").Logger(),
		lookupTimeout:   DefaultConfirmationLookupTimeout,
		maxResultAge:    DefaultMaxDepthResultAge,
		stopchan:        make(chan struct{}),
	}
}

// SetLookupTimeout overrides the per-call wait budget (primarily for tests).
func (f *FinalityChecker) SetLookupTimeout(d time.Duration) {
	if d > 0 {
		f.lookupTimeout = d
	}
}

// LookupTimeout returns the configured wait budget for finality lookups.
func (f *FinalityChecker) LookupTimeout() time.Duration {
	return f.lookupTimeout
}

// NotifyReorg increments the reorg generation counter, invalidating any in-flight
// or completed finality lookups started before the reorg.
func (f *FinalityChecker) NotifyReorg() {
	f.reorgs.Add(1)
}

// Stop unblocks any waiting ClaimTxDepth call during shutdown.
func (f *FinalityChecker) Stop() {
	f.stopOnce.Do(func() {
		close(f.stopchan)
	})
}

// StartTxDepth launches or returns an in-flight/fresh async finality lookup for
// (txid, observedHeight). Call from ConfirmationCountReady so all lookups for a
// ready deck execute concurrently before CheckObservationFinality runs.
func (f *FinalityChecker) StartTxDepth(txid string, observedHeight int64) *depthLookup {
	lookup := &depthLookup{
		done:   make(chan struct{}),
		reorgs: f.reorgs.Load(),
	}
	for {
		existing, loaded := f.depthLookups.LoadOrStore(txid, lookup)
		if !loaded {
			break
		}
		if prev, ok := existing.(*depthLookup); ok && (!prev.isDone() || f.isFresh(prev)) {
			return prev
		}
		if f.depthLookups.CompareAndSwap(txid, existing, lookup) {
			break
		}
	}
	go func() {
		lookup.result = f.lookupTxDepth(txid, observedHeight)
		lookup.finished = time.Now()
		close(lookup.done)
	}()
	return lookup
}

func (f *FinalityChecker) isFresh(l *depthLookup) bool {
	return l.reorgs == f.reorgs.Load() && time.Since(l.finished) <= f.maxResultAge
}

func (f *FinalityChecker) claimTxDepth(txid string, lookup *depthLookup, expired <-chan struct{}) (txDepthResult, bool) {
	select {
	case <-lookup.done:
	default:
		select {
		case <-lookup.done:
		case <-expired:
			return txDepthResult{}, false
		case <-f.stopchan:
			return txDepthResult{}, false
		}
	}
	f.depthLookups.CompareAndDelete(txid, lookup)
	if !f.isFresh(lookup) {
		return txDepthResult{err: errStaleDepthLookup}, true
	}
	return lookup.result, true
}

// CheckObservationFinality verifies live against dcrd that (txid, observedHeight):
//  1. Still lives on the active chain at observedHeight,
//  2. Has a successor voting block hdrNext on the active chain with VoteBits & 0x0001 == 1,
//  3. Satisfies approvedExtraConfs (hdrC.Confirmations - 2) >= confirmationRequired.
//
// Returns TxStatusErrata (and untracks txid via dropGoneTx) immediately if
// the block was disapproved by stakeholders, orphaned, or re-mined at a new height,
// even when dcrd --txindex still reports positive Confirmations!
func (f *FinalityChecker) CheckObservationFinality(txid string, observedHeight int64, confirmationRequired int64) TxCheckStatus {
	expired := make(chan struct{})
	timer := time.AfterFunc(f.lookupTimeout, func() { close(expired) })
	defer timer.Stop()

	return f.CheckObservationFinalityWithDeadline(txid, observedHeight, confirmationRequired, expired)
}

// CheckObservationFinalityWithDeadline verifies live finality like
// CheckObservationFinality while sharing a caller-supplied deadline channel across
// multiple observations in a single ConfirmationCountReady call.
func (f *FinalityChecker) CheckObservationFinalityWithDeadline(
	txid string,
	observedHeight int64,
	confirmationRequired int64,
	expired <-chan struct{},
) TxCheckStatus {
	lookup := f.StartTxDepth(txid, observedHeight)
	depth, answered := f.claimTxDepth(txid, lookup, expired)
	return f.decide(txid, observedHeight, depth, answered, confirmationRequired)
}

func (f *FinalityChecker) decide(
	txid string,
	observedHeight int64,
	depth txDepthResult,
	answered bool,
	confirmationRequired int64,
) TxCheckStatus {
	switch {
	case !answered:
		f.logger.Warn().Str("txid", txid).Dur("timeout", f.lookupTimeout).Msg("decred finality lookup timed out; retrying on next tick")
		return TxStatusUnknown
	case depth.err != nil:
		f.logger.Warn().Err(depth.err).Str("txid", txid).Msg("decred finality lookup failed; keeping on deck")
		return TxStatusUnknown
	case depth.disapproved:
		f.logger.Warn().Str("txid", txid).Int64("height", observedHeight).Msg("observed tx block disapproved by PoS VoteBits; dropping observation")
		return f.dropGoneTx(txid, depth.known)
	case depth.reminedNewHeight:
		f.logger.Warn().Str("txid", txid).Int64("observed_height", observedHeight).Msg("observed tx re-mined at a different height; dropping stale observation")
		return f.dropGoneTx(txid, depth.known)
	case depth.approved:
		f.unprovenTxs.Delete(txid)
		if depth.approvedExtraConfs >= confirmationRequired {
			return TxStatusConfirmed
		}
		return TxStatusUnknown
	case depth.unvotedTip:
		f.unprovenTxs.Delete(txid)
		return TxStatusUnknown
	case depth.inMempool:
		f.unprovenTxs.Delete(txid)
		f.logger.Warn().Str("txid", txid).Int64("height", observedHeight).Msg("observed tx reverted to mempool; waiting for re-mining")
		return TxStatusUnknown
	case depth.scanBehind:
		f.logger.Warn().Str("txid", txid).Int64("scanner_height", depth.scannerHeight).Msg("scanner behind approved tip; delaying errata decision")
		return TxStatusUnknown
	case depth.known != nil && depth.knownOnChain:
		f.unprovenTxs.Delete(txid)
		return TxStatusUnknown
	case depth.known != nil:
		f.logger.Warn().Str("txid", txid).Int64("block_height", depth.known.Height).Msg("observed tx block left active chain; dropping observation")
		return f.dropGoneTx(txid, depth.known)
	}

	first, seen := f.unprovenTxs.LoadOrStore(txid, depth.scannerHeight)
	firstHeight, _ := first.(int64)
	if !seen || depth.scannerHeight < firstHeight+unprovenTxGraceBlocks {
		return TxStatusUnknown
	}
	return f.dropGoneTx(txid, nil)
}

func (f *FinalityChecker) lookupTxDepth(txid string, observedHeight int64) txDepthResult {
	ctx, cancel := context.WithTimeout(context.Background(), rpc.DefaultRPCTimeout)
	defer cancel()

	res := txDepthResult{scannerHeight: f.scannerHeightFn()}
	known, knownErr := f.store.GetTxBlock(txid)
	if knownErr == nil {
		res.known = known
	}

	tx, err := f.rpc.GetRawTransactionVerbose(ctx, txid)
	if err != nil {
		if !rpc.IsTxNotFoundErr(err) {
			res.err = err
			return res
		}
		return f.resolveMissingOrOffchain(ctx, txid, res)
	}

	if tx.BlockHash == "" {
		// In dcrd, PoS disapproval of B[h] re-inserts B[h]'s regular txs into the
		// mempool, and getrawtransaction searches the mempool BEFORE txindex.
		// Check whether the observed block at observedHeight was explicitly
		// disapproved by its voting block's VoteBits before treating the tx as
		// merely awaiting re-mining in mempool.
		if observedHeight > 0 {
			if disapproved, checkErr := f.isObservedBlockDisapproved(ctx, observedHeight, res.known); checkErr == nil && disapproved {
				res.disapproved = true
				return res
			}
		}
		res.inMempool = true
		return res
	}
	if tx.Confirmations < 1 {
		// Stale off-chain txindex entry.
		return f.resolveMissingOrOffchain(ctx, txid, res)
	}

	hdrC, err := f.rpc.GetBlockHeaderVerbose(ctx, tx.BlockHash)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return f.resolveMissingOrOffchain(ctx, txid, res)
		}
		res.err = fmt.Errorf("getblockheader(%s): %w", tx.BlockHash, err)
		return res
	}
	if hdrC.Confirmations < 1 {
		return f.resolveMissingOrOffchain(ctx, txid, res)
	}
	if hdrC.Confirmations == 1 || hdrC.NextHash == "" {
		// Unvoted tip block: never finalize before voting block confirms VoteBits.
		res.unvotedTip = true
		return res
	}

	hdrNext, err := f.rpc.GetBlockHeaderVerbose(ctx, hdrC.NextHash)
	if err != nil {
		res.err = fmt.Errorf("getblockheader next(%s): %w", hdrC.NextHash, err)
		return res
	}
	if hdrNext.Confirmations < 1 {
		res.err = fmt.Errorf("voting block %s not on active chain", hdrC.NextHash)
		return res
	}

	// CRITICAL LAYER-2 CHECK: even though dcrd --txindex reports tx.Confirmations > 0
	// and hdrC.Confirmations >= 2, bit 0 of hdrNext.VoteBits determines whether
	// B[C]'s regular transaction tree was approved or disapproved by PoS voters.
	if (hdrNext.VoteBits & VoteBitsApprovedMask) == 0 {
		res.disapproved = true
		return res
	}

	// If the tx was re-mined into a different approved block height than observed,
	// drop the stale observation so the scanner observes it cleanly at its true height.
	if observedHeight > 0 && int64(hdrC.Height) != observedHeight {
		res.reminedNewHeight = true
		return res
	}

	res.approved = true
	// hdrC.Confirmations == 2 => 1 PoS vote approval => 0 extra confirmations
	// (matches ConfirmationCountReady: currentBlockHeight - blockHeight == (tip-1) - h == hdrC.Confirmations - 2).
	res.approvedExtraConfs = hdrC.Confirmations - 2
	return res
}

func (f *FinalityChecker) isObservedBlockDisapproved(ctx context.Context, observedHeight int64, known *TxBlock) (bool, error) {
	var blockHash string
	if known != nil && known.Height == observedHeight && known.BlockHash != "" {
		blockHash = known.BlockHash
	} else {
		var err error
		blockHash, err = f.rpc.GetBlockHash(ctx, observedHeight)
		if err != nil {
			return false, err
		}
	}
	hdrC, err := f.rpc.GetBlockHeaderVerbose(ctx, blockHash)
	if err != nil || hdrC.Confirmations < 2 || hdrC.NextHash == "" {
		return false, err
	}
	hdrNext, err := f.rpc.GetBlockHeaderVerbose(ctx, hdrC.NextHash)
	if err != nil || hdrNext.Confirmations < 1 {
		return false, err
	}
	return (hdrNext.VoteBits & VoteBitsApprovedMask) == 0, nil
}

func (f *FinalityChecker) resolveMissingOrOffchain(ctx context.Context, txid string, res txDepthResult) txDepthResult {
	mp, err := f.rpc.GetRawMempool(ctx)
	if err != nil {
		res.err = fmt.Errorf("getrawmempool: %w", err)
		return res
	}
	for _, id := range mp {
		if strings.EqualFold(id, txid) {
			res.inMempool = true
			return res
		}
	}

	tip, err := f.rpc.GetBlockCount(ctx)
	if err != nil {
		res.err = fmt.Errorf("getblockcount: %w", err)
		return res
	}
	approvedTip := tip - 1
	if approvedTip < 0 {
		approvedTip = 0
	}
	if approvedTip > res.scannerHeight {
		res.scanBehind = true
		return res
	}

	if res.known != nil {
		hash, err := f.rpc.GetBlockHash(ctx, res.known.Height)
		if err != nil {
			res.err = fmt.Errorf("getblockhash(%d): %w", res.known.Height, err)
			return res
		}
		res.knownOnChain = strings.EqualFold(hash, res.known.BlockHash)
	}
	return res
}

// dropGoneTx untracks txid and deletes its TxBlock under txBlockLock so a future
// approved block re-mining the transaction observes it cleanly once. If the
// scanner already updated TxBlock to a newer block while this lookup ran,
// returns TxStatusUnknown so the next tick checks the new block instead.
func (f *FinalityChecker) dropGoneTx(txid string, checked *TxBlock) TxCheckStatus {
	f.txBlockLock.Lock()
	defer f.txBlockLock.Unlock()

	known, err := f.store.GetTxBlock(txid)
	if err != nil {
		f.logger.Err(err).Str("txid", txid).Msg("fail to read tx block during dropGoneTx")
		return TxStatusUnknown
	}
	if checked != nil && known != nil && *known != *checked {
		f.logger.Info().Str("txid", txid).Msg("scanner updated tx block concurrently; re-checking")
		return TxStatusUnknown
	}
	if err := f.store.UntrackObservedTx(txid); err != nil {
		f.logger.Err(err).Str("txid", txid).Msg("fail to untrack observed tx")
		return TxStatusUnknown
	}
	if known != nil {
		if err := f.store.DeleteTxBlock(txid); err != nil {
			f.logger.Err(err).Str("txid", txid).Msg("fail to delete tx block")
		}
	}
	f.unprovenTxs.Delete(txid)
	return TxStatusErrata
}

// VerifyTxPresence checks whether a previously broadcast outbound txid is live
// on Decred (mempool, unvoted tip, or PoS-approved canonical block) versus
// definitively absent (not found, orphaned, or stakeholder-disapproved even
// when dcrd --txindex still reports positive Confirmations). Transient RPC
// errors return TxPresenceAmbiguous so the caller fails closed.
func VerifyTxPresence(ctx context.Context, client rpc.DCRRPC, txid string) TxPresence {
	if client == nil || strings.TrimSpace(txid) == "" {
		return TxPresenceAmbiguous
	}
	tx, err := client.GetRawTransactionVerbose(ctx, txid)
	if err != nil {
		if rpc.IsTxNotFoundErr(err) {
			return TxPresenceNotFound
		}
		return TxPresenceAmbiguous
	}
	if tx == nil {
		return TxPresenceAmbiguous
	}
	if tx.BlockHash == "" {
		// Still pending in mempool; do not allow re-sign.
		return TxPresenceFound
	}
	if tx.Confirmations < 1 {
		// Orphaned off-chain txindex entry.
		return TxPresenceNotFound
	}
	hdrC, err := client.GetBlockHeaderVerbose(ctx, tx.BlockHash)
	if err != nil {
		if rpc.IsBlockNotFoundErr(err) {
			return TxPresenceNotFound
		}
		return TxPresenceAmbiguous
	}
	if hdrC == nil || hdrC.Confirmations < 1 {
		return TxPresenceNotFound
	}
	if hdrC.Confirmations == 1 || hdrC.NextHash == "" {
		// Mined in the unvoted tip block; still live, do not re-sign.
		return TxPresenceFound
	}
	hdrNext, err := client.GetBlockHeaderVerbose(ctx, hdrC.NextHash)
	if err != nil || hdrNext == nil || hdrNext.Confirmations < 1 {
		return TxPresenceAmbiguous
	}
	if (hdrNext.VoteBits & VoteBitsApprovedMask) == 0 {
		// Stakeholder-disapproved regular tree: outputs were rolled back even
		// though dcrd --txindex reports positive confirmations. Double-check
		// mempool in case dcrd re-queued the tx after disapproval.
		mempoolTxs, mErr := client.GetRawMempool(ctx)
		if mErr != nil {
			return TxPresenceAmbiguous
		}
		for _, id := range mempoolTxs {
			if strings.EqualFold(id, txid) {
				return TxPresenceFound
			}
		}
		return TxPresenceNotFound
	}
	return TxPresenceFound
}
