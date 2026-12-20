package signercache

import (
	"errors"
	"fmt"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/syndtr/goleveldb/leveldb"
)

// StorageAccessor is the signer cache's storage API. Each compound operation
// reads or updates a complete cache record.
type StorageAccessor interface {
	HasSigned(item string) bool
	SignedEntryExists(item string) (bool, error)
	HasSignedWithExpiry(item string) (signed, expired bool)
	HasTransactionHash(hash string) (bool, error)
	GetTransactionHash(item string) (string, error)
	GetSignedTxHash(item string) (string, bool)
	GetLatestRecordedTx(vault string) (string, error)
	RecordPermanentIfCompatible(item, vault, hash string) error
	RecordFinalized(item, vault, hash string) error
	RecordReplacementIfUnchanged(item, vault, hash string, expiry int64, proof ReplacementProof) error
	SetSignedWithExpiry(item, vault, hash string, expiry int64) error
	SetSignedWithExpiryIfAbsent(item, hash string, expiry int64) error
	ProtectSigned(item string) error
	RecordCancelIfCurrent(item, vault, original, cancel string, expiry int64) (bool, error)
	RemoveSigned(hash string) (bool, error)
	RemoveDroppedSigned(hash string) (bool, error)
	SnapshotSigned(item string) (SignedSnapshot, error)
	RemoveSignedIfUnchanged(item string, snap SignedSnapshot) (bool, error)
}

// CacheManager maintain a store of the transaction that signer already signed
type CacheManager struct {
	logger          zerolog.Logger
	storageAccessor StorageAccessor
}

// NewSignerCacheManager create a new instance of CacheManager
func NewSignerCacheManager(db *leveldb.DB) (*CacheManager, error) {
	if db == nil {
		return nil, fmt.Errorf("db parameter is nil")
	}
	return NewSignerCacheManagerWithStorage(NewCacheStore(db))
}

// NewSignerCacheManagerWithStorage creates a manager over the given storage.
func NewSignerCacheManagerWithStorage(storage StorageAccessor) (*CacheManager, error) {
	if storage == nil {
		return nil, fmt.Errorf("storage parameter is nil")
	}
	return &CacheManager{
		logger:          log.With().Str("module", "SignerCacheManager").Logger(),
		storageAccessor: storage,
	}, nil
}

// SetSigned retains the permanent-recording API for existing callers.
func (cm *CacheManager) SetSigned(item, vault, hash string) error {
	return cm.RecordPermanentIfCompatible(item, vault, hash)
}

// RecordPermanentIfCompatible protects a payment without superseding another
// accepted identity. Both provisional and final observations retain the
// guard because neither proves the order of competing broadcasts.
func (cm *CacheManager) RecordPermanentIfCompatible(item, vault, hash string) error {
	return cm.storageAccessor.RecordPermanentIfCompatible(item, vault, hash)
}

// RecordFinalized records a successful scanner-confirmed payment. Unlike a
// sign-time observation it can supersede an unpaired, expiring receipt.
func (cm *CacheManager) RecordFinalized(item, vault, hash string) error {
	return cm.storageAccessor.RecordFinalized(item, vault, hash)
}

// RecordAcceptedBroadcast is for chains with definitive failure receipts.
// Saved retries have no sign-time proof. Verify the previous identity outside
// the store mutex, then require exactly the same record at replacement time.
func (cm *CacheManager) RecordAcceptedBroadcast(item, vault, hash string, expiry int64, proof *ReplacementProof, verify VerifyOnChainFunc) error {
	var expected ReplacementProof
	if proof != nil {
		expected = *proof
	} else {
		prev, err := cm.storageAccessor.SnapshotSigned(item)
		if err == nil && prev.replaceableBy(hash) && verify != nil && verify(prev.embeddedHash()) == LookupFailed {
			expected = ReplacementProof{item: item, replacement: hash, previous: prev}
		}
		// Even after a read error, this accepted broadcast needs a durable
		// guard. The locked write re-reads and cannot replace without proof.
	}
	return cm.storageAccessor.RecordReplacementIfUnchanged(item, vault, hash, expiry, expected)
}

// SetSignedWithExpiry records a broadcast and its absolute expiry. A conflict
// with another live payment creates a permanent reconciliation hold.
func (cm *CacheManager) SetSignedWithExpiry(txOutItemHash, vaultKey, transactionHash string, expiryUnixMs int64) error {
	return cm.storageAccessor.SetSignedWithExpiry(txOutItemHash, vaultKey, transactionHash, expiryUnixMs)
}

// SetSignedWithExpiryIfAbsent restores a missing broadcast receipt on replay.
// Leave the vault's latest transaction unchanged because a replay can arrive
// after a newer broadcast from the same vault.
func (cm *CacheManager) SetSignedWithExpiryIfAbsent(txOutItemHash, transactionHash string, expiryUnixMs int64) error {
	return cm.storageAccessor.SetSignedWithExpiryIfAbsent(txOutItemHash, transactionHash, expiryUnixMs)
}

// SignedEntryExists checks presence without conflating a storage failure with a miss.
func (cm *CacheManager) SignedEntryExists(item string) (bool, error) {
	found, err := cm.storageAccessor.SignedEntryExists(item)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrSignerCacheUnavailable, err)
	}
	return found, nil
}

// SignedOwner reads the owner of a legacy consolidation in one snapshot.
// A missing or unresolved record cannot prove its inputs are disjoint.
func (cm *CacheManager) SignedOwner(item string) (string, error) {
	snap, err := cm.storageAccessor.SnapshotSigned(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSignerCacheUnavailable, err)
	}
	owner, _ := snap.ownership()
	return owner, nil
}

// HasSigned check whether the given tx out item has been signed before
func (cm *CacheManager) HasSigned(txOutItemHash string) bool {
	return cm.storageAccessor.HasSigned(txOutItemHash)
}

// HasSignedWithExpiry returns whether an entry exists for the given tx out item
// hash and whether its expiry timestamp has passed. Callers that invalidate based
// on expiry should also verify on chain before removing the entry; see the store
// doc for why.
func (cm *CacheManager) HasSignedWithExpiry(txOutItemHash string) (signed, expired bool) {
	return cm.storageAccessor.HasSignedWithExpiry(txOutItemHash)
}

// GetSignedTxHash returns the broadcast transaction hash recorded for the given tx out
// item hash, or ("", false) if none is recorded. Only entries written via
// SetSignedWithExpiry carry a tx hash.
func (cm *CacheManager) GetSignedTxHash(txOutItemHash string) (string, bool) {
	return cm.storageAccessor.GetSignedTxHash(txOutItemHash)
}

func (cm *CacheManager) GetLatestRecordedTx(vaultKey string) (string, error) {
	return cm.storageAccessor.GetLatestRecordedTx(vaultKey)
}

func (cm *CacheManager) GetTransactionHash(txOutItemHash string) (string, error) {
	return cm.storageAccessor.GetTransactionHash(txOutItemHash)
}

// MayHaveSignedTx checks the broadcast hash. Scanners need the receipt on a hit
// or a read error so a failed outbound can release its signing lock.
func (cm *CacheManager) MayHaveSignedTx(transactionHash string) bool {
	found, err := cm.storageAccessor.HasTransactionHash(transactionHash)
	if err != nil {
		cm.logger.Err(err).Str("transaction_hash", transactionHash).Msg("failed to check signed transaction")
		return true
	}
	return found
}

// RemoveSigned releases only the current owner, or a payment or cancel
// belonging to its active cancellation group. Stale reverse keys confer no rights.
func (cm *CacheManager) RemoveSigned(transactionHash string) {
	if _, err := cm.storageAccessor.RemoveSigned(transactionHash); err != nil {
		cm.logger.Err(err).Msgf("fail to remove signed transaction hash: %s", transactionHash)
	}
}

// ProtectSigned makes a resolved existing payment permanent. Conflicting
// and unresolved entries cannot be promoted or assigned release authority.
func (cm *CacheManager) ProtectSigned(txOutItemHash string) error {
	return cm.storageAccessor.ProtectSigned(txOutItemHash)
}

// RemoveDroppedSigned releases a dropped payment only if it owns an unpaired entry.
func (cm *CacheManager) RemoveDroppedSigned(transactionHash string) (bool, error) {
	return cm.storageAccessor.RemoveDroppedSigned(transactionHash)
}

// RecordCancelIfCurrent records an accepted cancel while the original payment
// still owns the entry or is the payment replaced by its current cancel.
func (cm *CacheManager) RecordCancelIfCurrent(item, vault, original, cancel string, expiry int64) (bool, error) {
	return cm.storageAccessor.RecordCancelIfCurrent(item, vault, original, cancel, expiry)
}
