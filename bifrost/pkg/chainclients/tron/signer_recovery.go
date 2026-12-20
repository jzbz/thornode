package tron

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron/api"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
)

// recordAcceptedBroadcast runs under the signer's LockTxOut boundary. Every
// production TRON signer-cache writer participates in that boundary. An older
// saved payload must not replace a newer payment record.
func (c *TronClient) recordAcceptedBroadcast(txOutItem types.TxOutItem, txID string, proof *signercache.ReplacementProof) error {
	return c.signerCacheManager.RecordAcceptedBroadcast(
		txOutItem.CacheHash(), txOutItem.CacheVault(c.GetChain()), txID,
		time.Now().Add(c.getSignerCacheExpiry()).UnixMilli(), proof, c.verifyCachedTransaction,
	)
}

// isTronTxID reports whether sig has the form of a TRON transaction ID.
func isTronTxID(sig string) bool {
	hash, err := hex.DecodeString(sig)
	return err == nil && len(hash) == sha256.Size
}

// classifySolidReceipt classifies one solidity-API receipt lookup for the cached
// attempt sig. Only a receipt bound to sig at a positive block height proves
// anything: SUCCESS is Found and a recognized execution failure is Failed.
// Everything else is Ambiguous, including {} for a transaction that is pending,
// unknown or outside the node's history: an empty lookup never proves absence,
// so the result is never NotFound. readFailed reports that the lookup itself
// failed rather than answering without proof, so a caller that asks several
// endpoints can tell an unreachable endpoint from an unproven one.
func classifySolidReceipt(sig string, info api.TransactionInfo, err error) (_ signercache.LookupResult, readFailed bool) {
	if err != nil {
		return signercache.LookupAmbiguous, true
	}
	if !strings.EqualFold(info.ID, sig) || info.BlockNumber <= 0 {
		return signercache.LookupAmbiguous, false
	}
	if info.Receipt.Result == "SUCCESS" {
		return signercache.LookupFound, false
	}
	if info.Result != "FAILED" {
		return signercache.LookupAmbiguous, false
	}
	// Explicit failures only: absent receipts, DEFAULT, UNKNOWN and future
	// execution results are not proof that no payment was made.
	switch info.Receipt.Result {
	case "REVERT", "BAD_JUMP_DESTINATION", "OUT_OF_MEMORY", "PRECOMPILED_CONTRACT",
		"STACK_TOO_SMALL", "STACK_TOO_LARGE", "ILLEGAL_OPERATION", "STACK_OVERFLOW",
		"OUT_OF_ENERGY", "OUT_OF_TIME", "JVM_STACK_OVER_FLOW", "TRANSFER_FAILED", "INVALID_CODE":
		return signercache.LookupFailed, false
	default:
		return signercache.LookupAmbiguous, false
	}
}
