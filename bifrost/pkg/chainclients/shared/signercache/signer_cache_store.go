package signercache

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const (
	signedCachePrefix  = "signed-v6-"
	txMapPrefix        = "tx-map-v6-"
	txOutMapPrefix     = "txout-map-v1-"
	replacedPrefix     = "txout-replaced-v1-"
	priorCancelsPrefix = "txout-prior-cancels-v1-"
	conflictPrefix     = "txout-conflict-v1-"
	replayPrefix       = "txout-replay-v1-"
	vaultCachePrefix   = "vault-v6-"
)

// signedExpiryBytes prefixes the embedded hash with a big-endian expiry in
// Unix milliseconds. MaxInt64 keeps the hash permanently. A single byte {1}
// is also permanent and relies on txout-map-v1- for ownership. Without that
// map it is an ownerless hold. txout-replaced-v1- names the original payment,
// txout-prior-cancels-v1- lists its superseded cancels. Historical tx-map-v6-
// keys serve the receipt gate and alone never authorize release.
// {2} permanently revokes release authority. The old forward mapping and
// cancellation group remain as evidence for explicit reconciliation. When
// overwriting signed-v6- could lose the only record of a payment, store
// {2} separately in txout-conflict-v1- and leave the signed value intact.
const (
	signedExpiryBytes      = 8
	signedPermanent   byte = 1
	signedConflict    byte = 2
)

// ErrSignerCacheConflict means the guard is durable but has no release authority.
var ErrSignerCacheConflict = errors.New("signer cache conflict, reconciliation required")

// CacheStore serializes signer-cache ownership transitions and their indexes.
type CacheStore struct {
	mu             sync.Mutex
	beforeReadKey  func(key string) error // Test hooks run under mu.
	beforeWrite    func() error
	afterOwnerRead func()
	logger         zerolog.Logger
	db             *leveldb.DB
}

// NewCacheStore create a new instance of CacheStore
func NewCacheStore(db *leveldb.DB) *CacheStore {
	return &CacheStore{
		db:     db,
		logger: log.With().Str("module", "signer-cache").Logger(),
	}
}

func (s *CacheStore) getSignedKey(hash string) string {
	return signedCachePrefix + hash
}

func (s *CacheStore) getMapKey(txHash string) string {
	return txMapPrefix + txHash
}

func (s *CacheStore) getVaultKey(vaultKey string) string {
	return vaultCachePrefix + vaultKey
}

func (s *CacheStore) getTxOutKey(txOutItemHash string) string {
	return txOutMapPrefix + txOutItemHash
}

// HasSigned returns true if a signed-cache entry exists for the given hash.
// Use HasSignedWithExpiry if you also need to know whether the entry is past its
// expiry timestamp.
func (s *CacheStore) HasSigned(hash string) bool {
	signed, _ := s.HasSignedWithExpiry(hash)
	return signed
}

// SignedEntryExists distinguishes a missing signed key from an unreadable one.
func (s *CacheStore) SignedEntryExists(item string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.signedValue(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// HasSignedWithExpiry returns whether a signed-cache entry exists for the given
// hash, and whether its expiry timestamp has passed. Legacy entries (written by
// SetSigned without an expiry) report expired=false. Unknown formats report
// signed=true, expired=false — treated conservatively so we never re-sign on the
// basis of a value we don't understand.
//
// Entries are never removed on read. Invalidation happens explicitly via
// RemoveSigned, and callers that re-sign based on expiry must first verify the
// recorded broadcast is absent from the chain: deleting on expiry alone can
// double-spend when thorchain observation consensus lags actual on-chain inclusion.
func (s *CacheStore) HasSignedWithExpiry(hash string) (signed, expired bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.signedValue(hash)
	if err != nil {
		s.logger.Debug().Msgf("key:%s has signed: false", s.getSignedKey(hash))
		return false, false
	}
	return true, isExpired(value)
}

func isExpired(value []byte) bool {
	return len(value) >= signedExpiryBytes && time.Now().UnixMilli() >= int64(binary.BigEndian.Uint64(value))
}

// HasTransactionHash checks the reverse index used by RemoveSigned.
func (s *CacheStore) HasTransactionHash(transactionHash string) (bool, error) {
	return s.db.Has([]byte(s.getMapKey(transactionHash)), nil)
}

func (s *CacheStore) GetTransactionHash(txOutItemHash string) (string, error) {
	snap, err := s.SnapshotSigned(txOutItemHash)
	if err != nil {
		return "", err
	}
	owner, _ := snap.ownership()
	if owner == "" {
		return "", ErrSignerCacheConflict
	}
	return owner, nil
}

// GetSignedTxHash returns the broadcast transaction hash recorded for the given tx out
// item hash, or ("", false) if none is recorded. Only entries written by
// SetSignedWithExpiry carry a tx hash; legacy SetSigned entries return ("", false).
func (s *CacheStore) GetSignedTxHash(txOutItemHash string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.signedValue(txOutItemHash)
	if err != nil || len(value) <= signedExpiryBytes {
		return "", false
	}
	return string(value[signedExpiryBytes:]), true
}

func (s *CacheStore) GetLatestRecordedTx(vaultKey string) (string, error) {
	key := s.getVaultKey(vaultKey)
	hash, err := s.db.Get([]byte(key), nil)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// Close underlying db
func (s *CacheStore) Close() error {
	return s.db.Close()
}

// Keep presence separate so an empty stored value compares unequal to a missing key.
type optionalValue struct {
	value   string
	present bool
}

func (s *CacheStore) optional(key string) (optionalValue, error) {
	b, err := s.readKey(key)
	if errors.Is(err, leveldb.ErrNotFound) {
		return optionalValue{}, nil
	}
	if err != nil {
		return optionalValue{}, err
	}
	return optionalValue{value: string(b), present: true}, nil
}

func (s *CacheStore) readKey(key string) ([]byte, error) {
	if s.beforeReadKey != nil {
		if err := s.beforeReadKey(key); err != nil {
			return nil, err
		}
	}
	return s.db.Get([]byte(key), nil)
}

// SignedSnapshot holds the exact values used to verify and release an entry.
type SignedSnapshot struct {
	signed                          string
	forward, replaced, priorCancels optionalValue
	replay                          optionalValue
}

func (r SignedSnapshot) embeddedHash() string {
	if len(r.signed) > signedExpiryBytes {
		return r.signed[signedExpiryBytes:]
	}
	return ""
}

func (r SignedSnapshot) conflict() bool {
	return len(r.signed) == 1 && r.signed[0] == signedConflict
}

func (r SignedSnapshot) owner() string {
	switch {
	case r.conflict():
		return ""
	case (len(r.signed) == 1 && r.signed[0] == signedPermanent) || len(r.signed) == signedExpiryBytes:
		return r.forward.value
	case len(r.signed) > signedExpiryBytes:
		hash := r.embeddedHash()
		if !r.forward.present || sameTxHash(hash, r.forward.value) {
			return hash
		}
	}
	return ""
}

// ownership validates both the owner and the entire cancellation group.
// The raw JSON list stays in the snapshot so equality covers every byte.
// An empty owner forbids release, including through a dropped payment.
func (r SignedSnapshot) ownership() (string, []string) {
	owner := r.owner()
	if owner == "" || (r.replaced.present && r.replaced.value == "") {
		return "", nil
	}
	if !r.priorCancels.present {
		return owner, nil
	}
	var prior []string
	if !r.replaced.present || json.Unmarshal([]byte(r.priorCancels.value), &prior) != nil || len(prior) == 0 {
		return "", nil
	}
	for i, hash := range prior {
		if hash == "" || sameTxHash(hash, owner) || sameTxHash(hash, r.replaced.value) || containsHash(prior[:i], hash) {
			return "", nil
		}
	}
	return owner, prior
}

func containsHash(hashes []string, hash string) bool {
	return slices.ContainsFunc(hashes, func(h string) bool { return sameTxHash(h, hash) })
}

func (r SignedSnapshot) permanent() bool {
	return len(r.signed) == 1 || (len(r.signed) >= signedExpiryBytes && binary.BigEndian.Uint64([]byte(r.signed)) == math.MaxInt64)
}

// signedValue requires mu. A separate hold overrides even a missing or
// unreadable primary key. Never infer absence if the hold lookup fails.
func (s *CacheStore) signedValue(item string) ([]byte, error) {
	_, err := s.readKey(conflictPrefix + item)
	if err == nil {
		return []byte{signedConflict}, nil
	}
	if !errors.Is(err, leveldb.ErrNotFound) {
		return nil, err
	}
	return s.readKey(s.getSignedKey(item))
}

// readSigned requires mu. Only a missing signed key returns ErrNotFound.
// It retains the signed value even if a metadata read fails.
func (s *CacheStore) readSigned(item string) (r SignedSnapshot, err error) {
	b, err := s.signedValue(item)
	if err != nil {
		return r, err
	}
	r.signed = string(b)
	// Historical metadata has no authority for a held item. Even if a
	// companion is unreadable, a readable hold is a successful skip.
	if r.conflict() {
		return r, nil
	}
	r.forward, err = s.optional(s.getTxOutKey(item))
	if err == nil {
		r.replaced, err = s.optional(replacedPrefix + item)
	}
	if err == nil {
		r.priorCancels, err = s.optional(priorCancelsPrefix + item)
	}
	if err == nil && !r.permanent() && !r.replaced.present {
		r.replay, err = s.optional(replayPrefix + item)
	}
	return r, err
}

// SnapshotSigned reads the signed entry and its companion indexes together.
func (s *CacheStore) SnapshotSigned(item string) (SignedSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readSigned(item)
}

func hexDigits(hash string) string {
	if strings.HasPrefix(hash, "0x") || strings.HasPrefix(hash, "0X") {
		hash = hash[2:]
	}
	for _, digit := range hash {
		if !(digit >= '0' && digit <= '9' || digit >= 'a' && digit <= 'f' || digit >= 'A' && digit <= 'F') {
			return ""
		}
	}
	return hash
}

func sameTxHash(a, b string) bool {
	if a == b {
		return true
	}
	digits := hexDigits(a)
	return digits != "" && strings.EqualFold(digits, hexDigits(b))
}

func encodeSigned(expiry int64, hash string) []byte {
	value := make([]byte, signedExpiryBytes, signedExpiryBytes+len(hash))
	binary.BigEndian.PutUint64(value, uint64(expiry))
	return append(value, hash...)
}

func (s *CacheStore) write(batch *leveldb.Batch, options *opt.WriteOptions) error {
	if s.beforeWrite != nil {
		if err := s.beforeWrite(); err != nil {
			return err
		}
	}
	return s.db.Write(batch, options)
}

// recordBatch retains earlier reverse keys for the receipt gate.
func (s *CacheStore) recordBatch(item, vault, hash string) *leveldb.Batch {
	batch := new(leveldb.Batch)
	batch.Put([]byte(s.getMapKey(hash)), []byte(item))
	batch.Put([]byte(s.getVaultKey(vault)), []byte(hash))
	return batch
}

func (s *CacheStore) putOwner(batch *leveldb.Batch, item, hash string, signed []byte) {
	batch.Put([]byte(s.getSignedKey(item)), signed)
	batch.Put([]byte(s.getTxOutKey(item)), []byte(hash))
	batch.Delete([]byte(replayPrefix + item))
}

func clearCancellation(batch *leveldb.Batch, item string) {
	batch.Delete([]byte(replacedPrefix + item))
	batch.Delete([]byte(priorCancelsPrefix + item))
}

// putConflictHold retains all receipt, owner and cancellation evidence. Only
// reconciliation outside normal signing can restore authority after a conflict.
func (s *CacheStore) putConflictHold(batch *leveldb.Batch, item string, current SignedSnapshot, readErr error) {
	embedded := current.embeddedHash()
	unreadable := readErr != nil && !errors.Is(readErr, leveldb.ErrNotFound)
	if unreadable || (embedded != "" && current.forward.present && !sameTxHash(embedded, current.forward.value)) {
		// No retry can guarantee recovery of the old bytes during an outage.
		// Keep every original key and put only the guard beside them.
		batch.Put([]byte(conflictPrefix+item), []byte{signedConflict})
		return
	}
	batch.Put([]byte(s.getSignedKey(item)), []byte{signedConflict})
	if !current.forward.present && embedded != "" {
		batch.Put([]byte(s.getTxOutKey(item)), []byte(embedded))
	}
}

// SetSigned is the compatibility entry point for permanent recording.
func (s *CacheStore) SetSigned(item, vault, hash string) error {
	return s.RecordPermanentIfCompatible(item, vault, hash)
}

func (s *CacheStore) RecordPermanentIfCompatible(item, vault, hash string) error {
	return s.record(item, vault, hash, []byte{signedPermanent}, recordOptions{})
}

func (s *CacheStore) RecordFinalized(item, vault, hash string) error {
	return s.record(item, vault, hash, []byte{signedPermanent}, recordOptions{finalized: true})
}

// SetSignedWithExpiry can take precedence over a sign-time repair. A different
// accepted broadcast still requires verified failure before replacement.
func (s *CacheStore) SetSignedWithExpiry(item, vault, hash string, expiry int64) error {
	return s.record(item, vault, hash, encodeSigned(expiry, hash), recordOptions{})
}

type recordOptions struct {
	proof     *ReplacementProof
	finalized bool
}

// Only a finalized observation can supersede a pending broadcast. A real
// broadcast also wins a race against a provisional sign-time repair.
func (opts recordOptions) canSupersedePending(r SignedSnapshot, permanent bool) bool {
	if r.permanent() || r.embeddedHash() == "" || r.replaced.present || r.priorCancels.present {
		return false
	}
	return opts.finalized || (!permanent && opts.proof == nil && r.replay.present && r.replay.value == r.signed)
}

// record serializes accepted broadcasts, permanent observations and verified
// replacements. A stale proof follows the ordinary conservative write path.
func (s *CacheStore) record(item, vault, hash string, signed []byte, opts recordOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readSigned(item)
	batch := s.recordBatch(item, vault, hash)
	owner, prior := current.ownership()
	permanent := len(signed) == 1
	proof := opts.proof
	// XRP and TRON always pass a proof pointer, even for an empty proof.
	// Their queue guard can be retired only after the payment or conflict
	// hold is durable in this separate database.
	options := &opt.WriteOptions{Sync: proof != nil}
	switch {
	case errors.Is(err, leveldb.ErrNotFound):
		s.putOwner(batch, item, hash, signed)
		clearCancellation(batch, item)
	case current.conflict():
		// Only the receipt index and vault cursor advance.
	case err == nil && owner != "" && current.replaced.present && (sameTxHash(owner, hash) || sameTxHash(current.replaced.value, hash) || containsHash(prior, hash)):
		if permanent {
			batch.Put([]byte(s.getSignedKey(item)), encodeSigned(math.MaxInt64, owner))
		}
	case err == nil && owner != "" && sameTxHash(owner, hash):
		if !current.permanent() && (permanent || proof == nil) {
			s.putOwner(batch, item, hash, signed)
		}
	case err == nil && proof != nil && proof.matches(item, hash, current):
		s.putOwner(batch, item, hash, signed)
	case err == nil && owner != "" && hash != "" && opts.canSupersedePending(current, permanent):
		s.putOwner(batch, item, hash, signed)
	default:
		s.putConflictHold(batch, item, current, err)
		if writeErr := s.write(batch, options); writeErr != nil {
			return writeErr
		}
		s.logger.Warn().Err(err).Str("txout_hash", item).Str("transaction_hash", hash).
			Str("previous_owner", owner).Str("embedded_hash", current.embeddedHash()).
			Str("forward_hash", current.forward.value).Msg(ErrSignerCacheConflict.Error())
		if proof != nil {
			return ErrSignerCacheConflict
		}
		return nil
	}
	if writeErr := s.write(batch, options); writeErr != nil {
		return writeErr
	}
	if proof != nil && current.conflict() {
		return ErrSignerCacheConflict
	}
	return nil
}

// SetSignedWithExpiryIfAbsent repairs a missing receipt on a sign-time
// replay. Leave existing receipts and the vault's latest broadcast alone.
func (s *CacheStore) SetSignedWithExpiryIfAbsent(item, hash string, expiry int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.signedValue(item)
	if err == nil {
		return nil
	}
	if !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("check signed receipt: %w", err)
	}
	batch := new(leveldb.Batch)
	signed := encodeSigned(expiry, hash)
	s.putOwner(batch, item, hash, signed)
	// Keep the exact repaired receipt so a later broadcast can distinguish
	// it from a competing broadcast, including after a restart.
	batch.Put([]byte(replayPrefix+item), signed)
	batch.Put([]byte(s.getMapKey(hash)), []byte(item))
	clearCancellation(batch, item)
	return s.write(batch, nil)
}

// RecordReplacementIfUnchanged handles an accepted XRP or TRON payment.
// An empty proof is a saved attempt without verified replacement authority.
// Duplicate acceptance never renews the previous expiry on these chains.
func (s *CacheStore) RecordReplacementIfUnchanged(item, vault, hash string, expiry int64, proof ReplacementProof) error {
	return s.record(item, vault, hash, encodeSigned(expiry, hash), recordOptions{proof: &proof})
}

// ProtectSigned makes a resolved record permanent, or creates a bare hold. Keep the
// embedded owner even for a legacy entry without a forward mapping.
func (s *CacheStore) ProtectSigned(item string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readSigned(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		// A bare hold must not reauthorize a historical forward key.
		batch := new(leveldb.Batch)
		s.putConflictHold(batch, item, current, err)
		return s.write(batch, nil)
	}
	if err != nil {
		return err
	}
	owner, _ := current.ownership()
	if owner == "" || current.permanent() {
		return nil
	}
	batch := new(leveldb.Batch)
	batch.Put([]byte(s.getSignedKey(item)), encodeSigned(math.MaxInt64, owner))
	return s.write(batch, nil)
}

// RecordCancelIfCurrent records a cancel while the entry protects its original payment.
func (s *CacheStore) RecordCancelIfCurrent(item, vault, original, cancel string, expiry int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readSigned(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, prior := current.ownership()
	if owner == "" || cancel == "" || sameTxHash(original, cancel) {
		s.warnOwner(item, original, owner)
		return false, nil
	}
	if current.replaced.present {
		if !sameTxHash(current.replaced.value, original) {
			return false, nil
		}
		if sameTxHash(owner, cancel) || containsHash(prior, cancel) {
			return true, nil
		}
		original = current.replaced.value
		if !sameTxHash(owner, original) {
			prior = append(prior, owner)
		}
	} else if !sameTxHash(owner, original) {
		return false, nil
	}
	if current.permanent() {
		expiry = math.MaxInt64
	}
	batch := s.recordBatch(item, vault, cancel)
	s.putOwner(batch, item, cancel, encodeSigned(expiry, cancel))
	batch.Put([]byte(replacedPrefix+item), []byte(original))
	if len(prior) > 0 {
		encoded, encodeErr := json.Marshal(prior)
		if encodeErr != nil {
			return false, encodeErr
		}
		batch.Put([]byte(priorCancelsPrefix+item), encoded)
	}
	err = s.write(batch, nil)
	return err == nil, err
}

func (s *CacheStore) warnOwner(item, hash, owner string) {
	if owner == "" {
		owner = "unknown"
	}
	s.logger.Warn().Str("txout_hash", item).Str("transaction_hash", hash).Str("owner", owner).Msg("keeping signer cache entry")
}

// resolveItem prefers an exact hit. All fallback hits must agree on the item.
// Return the actual reverse key so release can delete the spelling it read.
func (s *CacheStore) resolveItem(hash string) (item, key string, err error) {
	exact := s.getMapKey(hash)
	found, err := s.optional(exact)
	if err != nil || found.present {
		return found.value, exact, err
	}
	digits := hexDigits(hash)
	if digits == "" {
		return "", "", nil
	}
	lower, upper := strings.ToLower(digits), strings.ToUpper(digits)
	for _, spelling := range []string{lower, upper, "0x" + lower, "0x" + upper, "0X" + lower, "0X" + upper} {
		if spelling == hash {
			continue
		}
		candidate := s.getMapKey(spelling)
		found, err = s.optional(candidate)
		if err != nil {
			return "", "", err
		}
		if !found.present {
			continue
		}
		if key == "" {
			item, key = found.value, candidate
		} else if item != found.value {
			s.logger.Warn().Str("transaction_hash", hash).Str("txout_hash", item).Str("other_txout_hash", found.value).Msg("ambiguous reverse lookup")
			return "", "", nil
		}
	}
	return item, key, nil
}

// RemoveSigned releases an entry through its owner or an active cancellation group member.
func (s *CacheStore) RemoveSigned(hash string) (bool, error) {
	return s.removeSigned(hash, false)
}

// RemoveDroppedSigned releases an entry only through its unpaired owner.
func (s *CacheStore) RemoveDroppedSigned(hash string) (bool, error) {
	return s.removeSigned(hash, true)
}

func (s *CacheStore) removeSigned(hash string, dropped bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, key, err := s.resolveItem(hash)
	if err != nil || key == "" {
		return false, err
	}
	current, err := s.readSigned(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, prior := current.ownership()
	if s.afterOwnerRead != nil {
		s.afterOwnerRead()
	}
	matches := sameTxHash(owner, hash)
	if current.replaced.present || current.priorCancels.present {
		matches = !dropped && (matches || sameTxHash(current.replaced.value, hash) || containsHash(prior, hash))
	}
	if owner == "" || !matches {
		s.warnOwner(item, hash, owner)
		return false, nil
	}
	return s.release(item, key)
}

// RemoveSignedIfUnchanged releases an entry if it still matches the snapshot.
func (s *CacheStore) RemoveSignedIfUnchanged(item string, snap SignedSnapshot) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readSigned(item)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	if err != nil || current != snap {
		return false, err
	}
	if owner, _ := current.ownership(); owner == "" || current.embeddedHash() == "" || !isExpired([]byte(current.signed)) {
		return false, nil
	}
	key := s.getMapKey(snap.embeddedHash())
	reverse, err := s.optional(key)
	if err != nil {
		return false, err
	}
	if !reverse.present || reverse.value != item {
		key = ""
	}
	return s.release(item, key)
}

// release requires mu and a reverse key already resolved to item under mu.
func (s *CacheStore) release(item, reverseKey string) (bool, error) {
	batch := new(leveldb.Batch)
	batch.Delete([]byte(s.getSignedKey(item)))
	batch.Delete([]byte(s.getTxOutKey(item)))
	batch.Delete([]byte(replayPrefix + item))
	clearCancellation(batch, item)
	if reverseKey != "" {
		batch.Delete([]byte(reverseKey))
	}
	err := s.write(batch, nil)
	return err == nil, err
}
