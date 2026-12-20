package signercache

import (
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
)

// ErrSignerCacheUnavailable identifies storage failures for which the signer must retain its queued attempt.
var ErrSignerCacheUnavailable = errors.New("signer cache unavailable")

// LookupResult communicates the outcome of an on-chain verification call.
//
// The asymmetry between LookupAmbiguous and LookupNotFound is critical to the
// safety invariant: an RPC error or unknown response is NOT evidence of
// absence. Treating it as such caused the class of bugs in MR review — a
// transient RPC failure during the mimir-gated bypass produced duplicate
// broadcasts whenever the original was actually live.
type LookupResult int

const (
	// LookupAmbiguous indicates the verification call could not positively
	// confirm presence or absence (RPC error, unparsable response, empty
	// response that does not disambiguate unknown vs pending). Cache is
	// respected — re-signing could double-spend if the tx is on chain.
	LookupAmbiguous LookupResult = iota
	// LookupFound indicates the recorded broadcast is on chain. Cache is
	// respected — re-signing would land alongside the existing tx.
	LookupFound
	// LookupNotFound indicates the recorded broadcast is definitively absent
	// from the chain (positive "not found" signal, e.g. ethereum.NotFound,
	// gRPC codes.NotFound or btcjson code -5). Only a successful removal
	// of the verified receipt authorizes re-signing.
	LookupNotFound
	// LookupFailed indicates the recorded broadcast is finalized and execution
	// definitively failed without making the payment. The caller may recover,
	// but must not reuse the failed transaction. Keep its cache entry until a
	// new broadcast replaces it so retries and restarts retain that evidence.
	LookupFailed
)

// VerifyOnChainFunc verifies whether a recorded broadcast tx is on chain.
// Each chain provides its own implementation that distinguishes between the
// LookupResult outcomes. The function should not log; logging is the
// caller's responsibility based on the CacheCheck.Phase returned.
type VerifyOnChainFunc func(sig string) LookupResult

// GateFunc decides whether the operational gate is open for the verification
// path. It is called lazily — only when SignTxCacheCheck has determined the
// cache is expired and needs to consult the gate. Returning false short-
// circuits to PhaseExpiredGateOff (respect cache).
//
// Lazy evaluation matters: the gate typically reads an operator-controlled
// mimir flag via an HTTP round-trip. Calling it on every SignTx (even when
// there's no cache entry) is wasted work and doubles the load on thornode's
// mimir endpoint during incidents.
type GateFunc func() bool

// CacheCheckPhase identifies the decision path taken by SignTxCacheCheck. It
// is returned to the caller for structured logging without coupling the
// helper to any particular logger.
type CacheCheckPhase int

const (
	// PhaseNoEntry means there is no cache entry for this tx out item.
	// SignTx should proceed with signing.
	PhaseNoEntry CacheCheckPhase = iota
	// PhaseFresh means the cache entry exists and has not expired.
	// SignTx must skip signing.
	PhaseFresh
	// PhaseExpiredGateOff means the cache is past expiry but the operational
	// gate (e.g. SkipSignerCache mimir) is not enabled. SignTx must skip.
	PhaseExpiredGateOff
	// PhaseExpiredNoSig means the cache is expired and the gate is enabled,
	// but no broadcast hash is recorded — verification is impossible. SignTx
	// must skip (fail-closed).
	PhaseExpiredNoSig
	// PhaseVerifiedFound means verification confirmed the recorded broadcast
	// is on chain. SignTx must skip to avoid double-spend.
	PhaseVerifiedFound
	// PhaseVerifiedAmbiguous means verification could not confirm absence
	// (RPC error, ambiguous response). SignTx must skip (fail-closed).
	PhaseVerifiedAmbiguous
	// PhaseVerifiedAbsentCleared means verification confirmed the recorded
	// broadcast is absent from chain. The cache entry has been removed and
	// SignTx should proceed with re-signing.
	PhaseVerifiedAbsentCleared
	// PhaseVerifiedFailed means verification confirmed finalized execution
	// failure. SignTx may recover, but must replace the failed transaction.
	// The cache is retained until the replacement broadcast is recorded.
	PhaseVerifiedFailed
	// PhaseStoreError requires retrying the same queued attempt.
	PhaseStoreError
	// PhaseUnresolvedHold is a readable guard without a provable owner.
	PhaseUnresolvedHold
)

// String returns a human-readable label for the phase, suitable for log
// messages.
func (p CacheCheckPhase) String() string {
	switch p {
	case PhaseNoEntry:
		return "no cache entry, proceeding with sign"
	case PhaseFresh:
		return "transaction signed before, ignore"
	case PhaseExpiredGateOff:
		return "signer cache expired but mimir not set, respecting cache"
	case PhaseExpiredNoSig:
		return "signer cache expired but no recorded tx hash, respecting cache"
	case PhaseVerifiedFound:
		return "cached broadcast confirmed on chain, respecting signer cache"
	case PhaseVerifiedAmbiguous:
		return "could not confirm absence on chain, respecting signer cache"
	case PhaseVerifiedAbsentCleared:
		return "expired cached broadcast not found on chain, clearing signer cache for re-sign"
	case PhaseStoreError:
		return "signer cache unavailable, retrying later"
	case PhaseUnresolvedHold:
		return "signer cache ownership unresolved, keeping guard"
	case PhaseVerifiedFailed:
		return "cached broadcast finalized with failed execution, retaining signer cache for recovery"
	}
	return "unknown phase"
}

// CacheCheck describes the outcome of SignTxCacheCheck.
type CacheCheck struct {
	// SkipSign prevents signing. Check the returned error first so a store
	// failure cannot be mistaken for a successful skip. Only PhaseNoEntry,
	// PhaseVerifiedAbsentCleared and PhaseVerifiedFailed allow signing.
	SkipSign bool
	// Phase identifies which branch was taken; useful for logging.
	Phase CacheCheckPhase
	// Sig is the recorded broadcast hash, when one was retrieved (empty in
	// PhaseNoEntry, PhaseFresh, PhaseExpiredGateOff, PhaseExpiredNoSig).
	Sig string
	// failed is populated only after revalidating an unpaired payment.
	failed *ReplacementProof
}

// ReplacementProof binds a definitive failed execution to one payment
// snapshot and the exact replacement signed within the outbound lock.
type ReplacementProof struct {
	item        string
	replacement string
	previous    SignedSnapshot
}

func (r SignedSnapshot) replaceableBy(hash string) bool {
	owner, _ := r.ownership()
	return owner != "" && hash != "" && !sameTxHash(owner, hash) &&
		r.embeddedHash() != "" && !r.replaced.present && !r.priorCancels.present &&
		!r.permanent() && isExpired([]byte(r.signed))
}

func (p ReplacementProof) matches(item, hash string, current SignedSnapshot) bool {
	return p.item == item && sameTxHash(p.replacement, hash) &&
		p.previous == current && current.replaceableBy(hash)
}

// BindReplacement may be called only after signing has produced a transaction ID.
func (c CacheCheck) BindReplacement(hash string) *ReplacementProof {
	if c.failed == nil || !c.failed.previous.replaceableBy(hash) {
		return nil
	}
	bound := *c.failed
	bound.replacement = hash
	return &bound
}

// Noteworthy marks recovery, uncertainty and storage failures for warning logs.
func (c CacheCheck) Noteworthy() bool {
	switch c.Phase {
	case PhaseVerifiedAmbiguous, PhaseVerifiedAbsentCleared, PhaseVerifiedFailed, PhaseStoreError, PhaseUnresolvedHold:
		return true
	}
	return false
}

func storeFailure(sig string, err error) (CacheCheck, error) {
	return CacheCheck{SkipSign: true, Phase: PhaseStoreError, Sig: sig}, fmt.Errorf("%w: %w", ErrSignerCacheUnavailable, err)
}

// SignTxCacheCheck allows signing on a miss. Readable unresolved guards and
// fresh entries skip signing. Only expired records consult the gate and RPC.
// Verify payment, current cancel, then payment again outside the store lock.
// Recovery after failure and deletion after absence both require an unchanged
// snapshot. A storage error must reach the signer so it retains the checkpoint.
func (cm *CacheManager) SignTxCacheCheck(
	cacheHash string,
	gateFn GateFunc,
	verifyFn VerifyOnChainFunc,
) (CacheCheck, error) {
	snap, err := cm.storageAccessor.SnapshotSigned(cacheHash)
	if errors.Is(err, leveldb.ErrNotFound) {
		return CacheCheck{Phase: PhaseNoEntry}, nil
	}
	if err != nil {
		return storeFailure("", err)
	}
	if owner, _ := snap.ownership(); owner == "" {
		return CacheCheck{SkipSign: true, Phase: PhaseUnresolvedHold, Sig: snap.embeddedHash()}, nil
	}
	if !isExpired([]byte(snap.signed)) {
		return CacheCheck{SkipSign: true, Phase: PhaseFresh}, nil
	}
	if gateFn == nil || !gateFn() {
		return CacheCheck{SkipSign: true, Phase: PhaseExpiredGateOff}, nil
	}
	sig := snap.embeddedHash()
	if sig == "" {
		return CacheCheck{SkipSign: true, Phase: PhaseExpiredNoSig}, nil
	}

	// A node can switch between the payment and its cancel during verification.
	// Check the payment on both sides of a negative lookup for the cancel.
	paired := snap.replaced.present && !sameTxHash(snap.replaced.value, sig)
	if paired {
		if check := verificationHold(snap.replaced.value, verifyFn(snap.replaced.value)); check.SkipSign {
			return check, nil
		}
	}
	result := verifyFn(sig)
	if check := verificationHold(sig, result); check.SkipSign {
		return check, nil
	}
	if paired {
		if payment := verificationHold(snap.replaced.value, verifyFn(snap.replaced.value)); payment.SkipSign {
			return payment, nil
		}
	}
	if result == LookupFailed {
		// Verification can block on RPC while another vault records a newer
		// broadcast or an observer records success. Evidence about the old
		// attempt does not authorize replacing the current cache entry.
		current, readErr := cm.storageAccessor.SnapshotSigned(cacheHash)
		if readErr != nil && !errors.Is(readErr, leveldb.ErrNotFound) {
			return storeFailure(sig, readErr)
		}
		if readErr != nil || current != snap || !isExpired([]byte(current.signed)) {
			return CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: sig}, nil
		}
		check := CacheCheck{Phase: PhaseVerifiedFailed, Sig: sig}
		if !snap.replaced.present && !snap.priorCancels.present {
			check.failed = &ReplacementProof{item: cacheHash, previous: snap}
		}
		return check, nil
	}
	cleared, err := cm.storageAccessor.RemoveSignedIfUnchanged(cacheHash, snap)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return storeFailure(sig, err)
	}
	if !cleared || err != nil {
		return CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: sig}, nil
	}
	return CacheCheck{Phase: PhaseVerifiedAbsentCleared, Sig: sig}, nil
}

// verificationHold identifies results that require keeping the signing guard.
func verificationHold(sig string, result LookupResult) CacheCheck {
	switch result {
	case LookupFound:
		return CacheCheck{SkipSign: true, Phase: PhaseVerifiedFound, Sig: sig}
	case LookupNotFound, LookupFailed:
		return CacheCheck{}
	default: // LookupAmbiguous
		return CacheCheck{SkipSign: true, Phase: PhaseVerifiedAmbiguous, Sig: sig}
	}
}
