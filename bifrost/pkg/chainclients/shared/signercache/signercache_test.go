package signercache

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
	. "gopkg.in/check.v1"
)

func TestPackage(t *testing.T) { TestingT(t) }

type SignerCacheSuite struct{}

var _ = Suite(&SignerCacheSuite{})

func newTestDB(c *C) *leveldb.DB {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	c.Assert(err, IsNil)
	return db
}

// -------------------------------------------------------------------------------------
// CacheStore tests
// -------------------------------------------------------------------------------------

func (s *SignerCacheSuite) TestNewCacheStore(c *C) {
	db := newTestDB(c)
	defer db.Close()

	store := NewCacheStore(db)
	c.Assert(store, NotNil)
	c.Assert(store.db, NotNil)
}

func (s *SignerCacheSuite) TestCacheStoreSetAndHasSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	hash := "abc123"

	// Initially not signed
	c.Assert(store.HasSigned(hash), Equals, false)

	// Set as signed
	err := store.SetSigned(hash, "vault", "tx")
	c.Assert(err, IsNil)

	// Now should be signed
	c.Assert(store.HasSigned(hash), Equals, true)
}

func (s *SignerCacheSuite) TestCacheStoreRecordsTransactionHash(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	txOutItemHash := "txout-hash-1"
	transactionHash := "tx-hash-1"

	err := store.SetSigned(txOutItemHash, "vault", transactionHash)
	c.Assert(err, IsNil)

	// Verify the mapping was stored by reading it back
	mapKey := store.getMapKey(transactionHash)
	value, err := db.Get([]byte(mapKey), nil)
	c.Assert(err, IsNil)
	c.Assert(string(value), Equals, txOutItemHash)
}

func (s *SignerCacheSuite) TestCacheStoreRemoveSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	txOutItemHash := "txout-hash-1"
	transactionHash := "tx-hash-1"

	// Set signed and create mapping
	err := store.SetSigned(txOutItemHash, "vault", transactionHash)
	c.Assert(err, IsNil)

	// Verify it's signed
	c.Assert(store.HasSigned(txOutItemHash), Equals, true)

	// Remove signed via transaction hash
	_, err = store.RemoveSigned(transactionHash)
	c.Assert(err, IsNil)

	// Now should no longer be signed
	c.Assert(store.HasSigned(txOutItemHash), Equals, false)
}

func (s *SignerCacheSuite) TestCacheStoreRemoveSignedNotFound(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	// Remove non-existent transaction hash should succeed (not found is OK)
	_, err := store.RemoveSigned("non-existent-hash")
	c.Assert(err, IsNil)
}

func (s *SignerCacheSuite) TestCacheStoreLatestRecordedTx(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	vaultKey := "vault-pubkey-1"
	transactionHash := "tx-hash-abc"

	// Set latest recorded tx
	err := store.SetSigned("item", vaultKey, transactionHash)
	c.Assert(err, IsNil)

	// Get latest recorded tx
	result, err := store.GetLatestRecordedTx(vaultKey)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, transactionHash)
}

func (s *SignerCacheSuite) TestCacheStoreGetLatestRecordedTxNotFound(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	// Get non-existent vault key
	result, err := store.GetLatestRecordedTx("non-existent")
	c.Assert(err, NotNil)
	c.Assert(result, Equals, "")
}

func (s *SignerCacheSuite) TestCacheStoreClose(c *C) {
	db := newTestDB(c)
	store := NewCacheStore(db)

	err := store.Close()
	c.Assert(err, IsNil)
}

func (s *SignerCacheSuite) TestCacheStoreKeyFormats(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	// Verify key prefix formats
	c.Assert(store.getSignedKey("hash1"), Equals, "signed-v6-hash1")
	c.Assert(store.getMapKey("txhash1"), Equals, "tx-map-v6-txhash1")
	c.Assert(store.getVaultKey("vaultkey1"), Equals, "vault-v6-vaultkey1")
}

func (s *SignerCacheSuite) TestCacheStoreSetSignedWithExpiryNotExpired(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	hash := "abc123"
	expiry := time.Now().Add(time.Hour).UnixMilli()
	c.Assert(store.SetSignedWithExpiry(hash, "vault", "tx-abc", expiry), IsNil)

	c.Assert(store.HasSigned(hash), Equals, true)
	signed, expired := store.HasSignedWithExpiry(hash)
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)

	// Tx hash is retrievable from the same entry.
	tx, ok := store.GetSignedTxHash(hash)
	c.Assert(ok, Equals, true)
	c.Assert(tx, Equals, "tx-abc")
}

func (s *SignerCacheSuite) TestCacheStoreSetSignedWithExpiryPastExpiryStillSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	hash := "abc123"
	// Expiry in the past. HasSigned still returns true; HasSignedWithExpiry reports
	// expired so callers can gate chain-side verification. The entry is not
	// removed on read — a re-sign could double-spend if the recorded broadcast
	// landed but observation consensus hasn't caught up.
	expiry := time.Now().Add(-time.Minute).UnixMilli()
	c.Assert(store.SetSignedWithExpiry(hash, "vault", "tx-abc", expiry), IsNil)

	c.Assert(store.HasSigned(hash), Equals, true)
	signed, expired := store.HasSignedWithExpiry(hash)
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, true)

	tx, ok := store.GetSignedTxHash(hash)
	c.Assert(ok, Equals, true)
	c.Assert(tx, Equals, "tx-abc")

	// Subsequent check returns the same — nothing was cleaned up.
	c.Assert(store.HasSigned(hash), Equals, true)
}

func (s *SignerCacheSuite) TestCacheStoreLegacySetSignedNeverExpires(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	hash := "legacy"
	c.Assert(store.SetSigned(hash, "vault", "tx"), IsNil)
	c.Assert(store.HasSigned(hash), Equals, true)

	// Legacy entries never report as expired.
	signed, expired := store.HasSignedWithExpiry(hash)
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)

	// Legacy entries do not carry a tx hash.
	_, ok := store.GetSignedTxHash(hash)
	c.Assert(ok, Equals, false)
}

func (s *SignerCacheSuite) TestCacheStoreHasSignedWithExpiryAbsent(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	signed, expired := store.HasSignedWithExpiry("missing")
	c.Assert(signed, Equals, false)
	c.Assert(expired, Equals, false)
}

func (s *SignerCacheSuite) TestCacheStoreGetSignedTxHash(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	// Absent entry.
	_, ok := store.GetSignedTxHash("unknown")
	c.Assert(ok, Equals, false)

	// An expiry-only entry (empty tx hash) returns false for GetSignedTxHash.
	c.Assert(store.SetSignedWithExpiry("empty-tx", "vault", "", time.Now().Add(time.Hour).UnixMilli()), IsNil)
	_, ok = store.GetSignedTxHash("empty-tx")
	c.Assert(ok, Equals, false)

	// An expiry entry with a tx hash returns the hash.
	c.Assert(store.SetSignedWithExpiry("item-1", "vault", "tx-1", time.Now().Add(time.Hour).UnixMilli()), IsNil)
	tx, ok := store.GetSignedTxHash("item-1")
	c.Assert(ok, Equals, true)
	c.Assert(tx, Equals, "tx-1")
}

func (s *SignerCacheSuite) TestCacheStoreRemoveSignedClearsSignedFlag(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	txOutItemHash := "txout-hash-1"
	transactionHash := "tx-hash-1"

	c.Assert(store.SetSignedWithExpiry(txOutItemHash, "vault", transactionHash, time.Now().Add(time.Hour).UnixMilli()), IsNil)
	c.Assert(store.HasSigned(txOutItemHash), Equals, true)
	sig, ok := store.GetSignedTxHash(txOutItemHash)
	c.Assert(ok, Equals, true)
	c.Assert(sig, Equals, transactionHash)

	_, err := store.RemoveSigned(transactionHash)
	c.Assert(err, IsNil)

	c.Assert(store.HasSigned(txOutItemHash), Equals, false)
	_, ok = store.GetSignedTxHash(txOutItemHash)
	c.Assert(ok, Equals, false)
}

func (s *SignerCacheSuite) TestCacheStoreHasSignedUnexpectedValueLength(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	// Write a value of unexpected length directly.
	c.Assert(db.Put([]byte(store.getSignedKey("bad")), []byte{1, 2, 3}, nil), IsNil)

	// Conservatively treat unrecognized formats as signed-and-not-expired so the
	// SOL client respects the cache without trying to verify on chain (nothing to
	// verify) and without re-broadcasting. Entry must remain in storage.
	c.Assert(store.HasSigned("bad"), Equals, true)
	signed, expired := store.HasSignedWithExpiry("bad")
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)
	_, err := db.Get([]byte(store.getSignedKey("bad")), nil)
	c.Assert(err, IsNil)
}

// -------------------------------------------------------------------------------------
// CacheManager tests
// -------------------------------------------------------------------------------------

func (s *SignerCacheSuite) TestNewSignerCacheManagerNilDB(c *C) {
	mgr, err := NewSignerCacheManager(nil)
	c.Assert(err, NotNil)
	c.Assert(mgr, IsNil)
	c.Assert(err.Error(), Equals, "db parameter is nil")
}

func (s *SignerCacheSuite) TestNewSignerCacheManagerSuccess(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	c.Assert(mgr, NotNil)
}

func (s *SignerCacheSuite) TestCacheManagerSetSignedAndHasSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	txOutItemHash := "txout-hash-1"
	vaultKey := "vault-key-1"
	transactionHash := "tx-hash-1"

	// Initially not signed
	c.Assert(mgr.HasSigned(txOutItemHash), Equals, false)

	// Set signed
	err = mgr.SetSigned(txOutItemHash, vaultKey, transactionHash)
	c.Assert(err, IsNil)

	// Now should be signed
	c.Assert(mgr.HasSigned(txOutItemHash), Equals, true)
}

func (s *SignerCacheSuite) TestCacheManagerGetLatestRecordedTx(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	vaultKey := "vault-key-1"
	transactionHash := "tx-hash-1"

	// Set signed to also set vault latest recorded tx
	err = mgr.SetSigned("txout-hash-1", vaultKey, transactionHash)
	c.Assert(err, IsNil)

	// Get latest recorded tx
	result, err := mgr.GetLatestRecordedTx(vaultKey)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, transactionHash)
}

func (s *SignerCacheSuite) TestCacheManagerRemoveSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	txOutItemHash := "txout-hash-1"
	vaultKey := "vault-key-1"
	transactionHash := "tx-hash-1"

	// Set signed
	err = mgr.SetSigned(txOutItemHash, vaultKey, transactionHash)
	c.Assert(err, IsNil)
	c.Assert(mgr.HasSigned(txOutItemHash), Equals, true)

	// Remove signed
	mgr.RemoveSigned(transactionHash)

	// Should no longer be signed
	c.Assert(mgr.HasSigned(txOutItemHash), Equals, false)
}

func (s *SignerCacheSuite) TestCacheManagerRemoveSignedNonExistent(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	// Remove non-existent - should not panic or error
	mgr.RemoveSigned("non-existent-hash")
}

func (s *SignerCacheSuite) TestCacheManagerMultipleTxOutItems(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	// Sign multiple txs
	err = mgr.SetSigned("txout-1", "vault-1", "tx-1")
	c.Assert(err, IsNil)
	err = mgr.SetSigned("txout-2", "vault-1", "tx-2")
	c.Assert(err, IsNil)
	err = mgr.SetSigned("txout-3", "vault-2", "tx-3")
	c.Assert(err, IsNil)

	// All should be signed
	c.Assert(mgr.HasSigned("txout-1"), Equals, true)
	c.Assert(mgr.HasSigned("txout-2"), Equals, true)
	c.Assert(mgr.HasSigned("txout-3"), Equals, true)

	// Latest recorded tx for vault-1 should be tx-2
	result, err := mgr.GetLatestRecordedTx("vault-1")
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "tx-2")

	// Latest recorded tx for vault-2 should be tx-3
	result, err = mgr.GetLatestRecordedTx("vault-2")
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "tx-3")

	// Remove txout-2
	mgr.RemoveSigned("tx-2")
	c.Assert(mgr.HasSigned("txout-2"), Equals, false)
	// Others still signed
	c.Assert(mgr.HasSigned("txout-1"), Equals, true)
	c.Assert(mgr.HasSigned("txout-3"), Equals, true)
}

// -------------------------------------------------------------------------------------
func (s *SignerCacheSuite) TestMayHaveSignedTx(c *C) {
	db := newTestDB(c)
	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	c.Assert(mgr.MayHaveSignedTx("broadcast-hash"), Equals, false)
	c.Assert(mgr.SetSigned("outbound-hash", "vault", "broadcast-hash"), IsNil)
	c.Assert(mgr.MayHaveSignedTx("broadcast-hash"), Equals, true)
	c.Assert(mgr.MayHaveSignedTx("outbound-hash"), Equals, false)
	mgr.RemoveSigned("broadcast-hash")
	c.Assert(mgr.MayHaveSignedTx("broadcast-hash"), Equals, false)

	c.Assert(db.Close(), IsNil)
	c.Assert(mgr.MayHaveSignedTx("broadcast-hash"), Equals, true)
}

func (s *SignerCacheSuite) TestCacheStoreRemoveSignedDBError(c *C) {
	db := newTestDB(c)
	store := NewCacheStore(db)

	// Set a transaction hash map entry
	err := store.SetSigned("txout-hash-1", "vault", "tx-hash-1")
	c.Assert(err, IsNil)

	// Close the DB to force errors on subsequent operations
	db.Close()

	// RemoveSigned should return an error when trying to get map key (db is closed)
	_, err = store.RemoveSigned("tx-hash-1")
	c.Assert(err, NotNil)
}

func (s *SignerCacheSuite) TestCacheManagerSetSignedWithExpiry(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	txOutItemHash := "txout-hash-1"
	vaultKey := "vault-key-1"
	transactionHash := "tx-hash-1"

	c.Assert(mgr.HasSigned(txOutItemHash), Equals, false)
	_, ok := mgr.GetSignedTxHash(txOutItemHash)
	c.Assert(ok, Equals, false)

	expiry := time.Now().Add(time.Hour).UnixMilli()
	c.Assert(mgr.SetSignedWithExpiry(txOutItemHash, vaultKey, transactionHash, expiry), IsNil)

	c.Assert(mgr.HasSigned(txOutItemHash), Equals, true)

	sig, ok := mgr.GetSignedTxHash(txOutItemHash)
	c.Assert(ok, Equals, true)
	c.Assert(sig, Equals, transactionHash)

	latest, err := mgr.GetLatestRecordedTx(vaultKey)
	c.Assert(err, IsNil)
	c.Assert(latest, Equals, transactionHash)
}

func (s *SignerCacheSuite) TestReceiptReplaySkipsExistingKeysWithoutWriting(c *C) {
	db := newTestDB(c)
	defer db.Close()
	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	c.Assert(mgr.SetSignedWithExpiry("pending", "vault", "current", 1), IsNil)
	c.Assert(mgr.SetSigned("final", "vault", "confirmed"), IsNil)
	c.Assert(db.SetReadOnly(), IsNil)

	// Any attempted write, including a redundant index update, would fail.
	for _, item := range []string{"pending", "final"} {
		c.Assert(mgr.SetSignedWithExpiryIfAbsent(item, "late", 2), IsNil)
	}
	c.Assert(mgr.SetSignedWithExpiryIfAbsent("missing", "late", 2), Equals, leveldb.ErrReadOnly)
}

func (s *SignerCacheSuite) TestCacheManagerSetSignedWithExpiryPastExpiryStillSigned(c *C) {
	db := newTestDB(c)
	defer db.Close()

	mgr, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)

	hash := "txout-hash-1"
	expired := time.Now().Add(-time.Minute).UnixMilli()
	c.Assert(mgr.SetSignedWithExpiry(hash, "vault", "tx", expired), IsNil)

	// Past-expiry entries are preserved so chain-side verification can decide
	// whether to keep or remove them. HasSignedWithExpiry surfaces the expiry
	// status for callers that need to gate on it.
	c.Assert(mgr.HasSigned(hash), Equals, true)
	signed, isExpired := mgr.HasSignedWithExpiry(hash)
	c.Assert(signed, Equals, true)
	c.Assert(isExpired, Equals, true)

	tx, ok := mgr.GetSignedTxHash(hash)
	c.Assert(ok, Equals, true)
	c.Assert(tx, Equals, "tx")
}

func (s *SignerCacheSuite) TestCacheStoreLatestRecordedTxOverwrite(c *C) {
	db := newTestDB(c)
	defer db.Close()
	store := NewCacheStore(db)

	vaultKey := "vault-key-1"

	// Set first tx
	err := store.SetSigned("item", vaultKey, "tx-1")
	c.Assert(err, IsNil)
	result, err := store.GetLatestRecordedTx(vaultKey)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "tx-1")

	// Overwrite with second tx
	err = store.SetSigned("item", vaultKey, "tx-2")
	c.Assert(err, IsNil)
	result, err = store.GetLatestRecordedTx(vaultKey)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "tx-2")
}

func (s *SignerCacheSuite) TestProtectSignedPreservesTransactionAndVaultMetadata(c *C) {
	db := newTestDB(c)
	defer db.Close()
	manager, err := NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	c.Assert(manager.SetSignedWithExpiry("payment", "vault-b", "broadcast-b", time.Now().Add(-time.Hour).UnixMilli()), IsNil)
	c.Assert(manager.ProtectSigned("payment"), IsNil)
	signed, expired := manager.HasSignedWithExpiry("payment")
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)
	current, err := manager.GetTransactionHash("payment")
	c.Assert(err, IsNil)
	c.Assert(current, Equals, "broadcast-b")
	latest, err := manager.GetLatestRecordedTx("vault-b")
	c.Assert(err, IsNil)
	c.Assert(latest, Equals, "broadcast-b")
	_, err = manager.GetLatestRecordedTx("vault-a")
	c.Assert(err, Equals, leveldb.ErrNotFound)
}

type cacheFixture struct {
	*CacheManager
	store *CacheStore
	t     *testing.T
}

func newCacheFixture(t *testing.T) cacheFixture {
	t.Helper()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store := NewCacheStore(db)
	m, err := NewSignerCacheManagerWithStorage(store)
	require.NoError(t, err)
	return cacheFixture{CacheManager: m, store: store, t: t}
}

func (f cacheFixture) record(hash string) {
	f.t.Helper()
	require.NoError(f.t, f.SetSignedWithExpiry("item", "vault", hash, 1))
}

func (f cacheFixture) observe(hash string) {
	f.t.Helper()
	require.NoError(f.t, f.SetSigned("item", "vault", hash))
}

func (f cacheFixture) cancel(hash string, expiry int64, want bool) {
	f.t.Helper()
	ok, err := f.RecordCancelIfCurrent("item", "vault", "0xa", hash, expiry)
	require.NoError(f.t, err)
	require.Equal(f.t, want, ok)
}

func (f cacheFixture) key(key string, want []byte) {
	f.t.Helper()
	got, err := f.store.db.Get([]byte(key), nil)
	if want == nil {
		require.ErrorIs(f.t, err, leveldb.ErrNotFound, key)
		return
	}
	require.NoError(f.t, err, key)
	require.Equal(f.t, want, got, key)
}

func (f cacheFixture) entry(signed []byte, forward, replaced string) {
	f.t.Helper()
	f.key("signed-v6-item", signed)
	for prefix, hash := range map[string]string{"txout-map-v1-": forward, "txout-replaced-v1-": replaced} {
		var want []byte
		if hash != "" {
			want = []byte(hash)
		}
		f.key(prefix+"item", want)
	}
}

func TestBroadcastAfterSignTimeRepair(t *testing.T) {
	f := newCacheFixture(t)
	require.NoError(t, f.SetSignedWithExpiryIfAbsent("item", "old", 2))
	f.record("new")
	f.RemoveSigned("old")
	f.entry(encodeSigned(1, "new"), "new", "")

	// A second broadcast has no authority to replace the first real one.
	f.record("other")
	f.RemoveSigned("new")
	f.RemoveSigned("other")
	f.entry([]byte{signedConflict}, "new", "")
}

func TestSignTimeRepairPromotedDuringVerification(t *testing.T) {
	f := newCacheFixture(t)
	require.NoError(t, f.SetSignedWithExpiryIfAbsent("item", "same", 1))
	check, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
		// The receipt bytes match, but the broadcast now owns the payment.
		f.record("same")
		return LookupNotFound
	})
	require.NoError(t, err)
	require.True(t, check.SkipSign)
	require.Equal(t, PhaseVerifiedAmbiguous, check.Phase)
	f.entry(encodeSigned(1, "same"), "same", "")
	f.key(replayPrefix+"item", nil)
}

func TestFinalizedReceiptRespectsOwnership(t *testing.T) {
	f := newCacheFixture(t)
	f.record("pending")
	require.NoError(t, f.RecordFinalized("item", "vault", "final"))
	f.RemoveSigned("pending")
	require.NoError(t, f.SetSignedWithExpiryIfAbsent("item", "late", 1))
	f.entry([]byte{signedPermanent}, "final", "")

	// A second finalized payment cannot take release authority.
	require.NoError(t, f.RecordFinalized("item", "other", "different"))
	f.RemoveSigned("final")
	f.RemoveSigned("different")
	f.entry([]byte{signedConflict}, "final", "")

	f = newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	require.NoError(t, f.RecordFinalized("item", "other", "different"))
	f.RemoveSigned("0xc")
	f.entry([]byte{signedConflict}, "0xc", "0xa")
}

func TestStaleRemovalKeepsPayment(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.observe("o")
	f.RemoveSigned("0xa")
	f.entry([]byte{signedConflict}, "0xa", "")
	f.key("tx-map-v6-0xa", []byte("item"))
}

func TestStaleRemovalAfterReschedule(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	f.RemoveSigned("0xc")
	f.entry(nil, "", "")
	f.record("0xb")
	removed, err := f.RemoveDroppedSigned("0xa")
	require.NoError(t, err)
	require.False(t, removed)
	f.RemoveSigned("0xa")
	f.entry(encodeSigned(1, "0xb"), "0xb", "")
	f.key("tx-map-v6-0xb", []byte("item"))
}

func TestConflictingObservationRetainsCancelEvidence(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	f.observe("o")
	f.entry([]byte{signedConflict}, "0xc", "0xa")

	for _, hash := range []string{"0xa", "0xc"} {
		f.RemoveSigned(hash)
		f.entry([]byte{signedConflict}, "0xc", "0xa")
		f.key(txMapPrefix+hash, []byte("item"))
	}
}

func TestOriginalObservationKeepsCancelCompanion(t *testing.T) {
	for _, hash := range []string{"0xc", "0xa"} {
		t.Run(hash, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			f.cancel("0xc", 1, true)
			f.observe("a")

			f.entry(encodeSigned(math.MaxInt64, "0xc"), "0xc", "0xa")
			f.key(txMapPrefix+"a", []byte("item"))
			f.key(vaultCachePrefix+"vault", []byte("a"))
			f.RemoveSigned(hash)
			f.entry(nil, "", "")
			f.key(txMapPrefix+hash, nil)
		})
	}
}

func TestObservationWithUnknownCancelOwner(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	expiry := time.Now().Add(time.Hour).UnixMilli()
	f.cancel("0xc", expiry, true)
	require.NoError(t, f.store.db.Put([]byte(txOutMapPrefix+"item"), []byte("0xd"), nil))
	f.observe("a")
	f.entry(encodeSigned(expiry, "0xc"), "0xd", "0xa")
	f.key(conflictPrefix+"item", []byte{signedConflict})
	_, err := f.GetTransactionHash("item")
	require.ErrorIs(t, err, ErrSignerCacheConflict)
}

func TestObservationOfCancelOrWithReadError(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		f := newCacheFixture(t)
		f.record("0xa")
		f.cancel("0xc", 1, true)
		f.observe("c")
		f.entry(encodeSigned(math.MaxInt64, "0xc"), "0xc", "0xa")
	})
	t.Run("read error", func(t *testing.T) {
		f := newCacheFixture(t)
		f.record("0xa")
		f.cancel("0xc", 1, true)
		f.store.beforeReadKey = func(key string) error {
			if key == replacedPrefix+"item" {
				return errors.New("companion read failed")
			}
			return nil
		}
		f.observe("a")
		f.entry(encodeSigned(1, "0xc"), "0xc", "0xa")
		f.key(conflictPrefix+"item", []byte{signedConflict})
	})
}

func TestConflictingBroadcastRetainsCancelEvidence(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	f.record("0xb")
	f.entry([]byte{signedConflict}, "0xc", "0xa")

	f.RemoveSigned("0xa")
	f.entry([]byte{signedConflict}, "0xc", "0xa")
	f.key(txMapPrefix+"0xb", []byte("item"))
}

func TestBroadcastRecordsDespiteReadError(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.observe("a")
	f.cancel("0xc", 1, true)

	var logs bytes.Buffer
	f.store.logger = zerolog.New(&logs)
	f.store.beforeReadKey = func(string) error { return errors.New("read failed") }
	require.NoError(t, f.SetSignedWithExpiry("item", "vault", "0xb", 2))

	f.entry(encodeSigned(math.MaxInt64, "0xc"), "0xc", "0xa")
	f.key(conflictPrefix+"item", []byte{signedConflict})
	f.key(txMapPrefix+"0xb", []byte("item"))
	f.key(vaultCachePrefix+"vault", []byte("0xb"))
	require.Contains(t, logs.String(), `"level":"warn"`)
}

func TestBroadcastKeepsPermanentEntryDespiteMetadataReadError(t *testing.T) {
	for _, tc := range []struct {
		name, failedKey string
	}{
		{"forward", txOutMapPrefix + "item"},
		{"companion", replacedPrefix + "item"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCacheFixture(t)
			if tc.name == "forward" {
				f.observe("o")
			} else {
				f.observe("a")
				f.cancel("0xc", 1, true)
			}
			var logs bytes.Buffer
			f.store.logger = zerolog.New(&logs)
			f.store.beforeReadKey = func(key string) error {
				if key == tc.failedKey {
					return errors.New("metadata read failed")
				}
				return nil
			}
			f.record("0xb")
			if tc.name == "forward" {
				f.entry([]byte{signedPermanent}, "o", "")
				f.key(conflictPrefix+"item", []byte{signedConflict})
			} else {
				f.entry(encodeSigned(math.MaxInt64, "0xc"), "0xc", "0xa")
				f.key(conflictPrefix+"item", []byte{signedConflict})
			}
			f.key(txMapPrefix+"0xb", []byte("item"))
			f.key(vaultCachePrefix+"vault", []byte("0xb"))
			require.Contains(t, logs.String(), `"level":"warn"`)
			require.Contains(t, logs.String(), "metadata read failed")
		})
	}
}

func TestReleaseCancelPair(t *testing.T) {
	for _, hash := range []string{"0xa", "0xc"} {
		t.Run(hash, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			f.cancel("0xc", 1, true)
			f.RemoveSigned(hash)
			f.entry(nil, "", "")
			f.key(txMapPrefix+hash, nil)
			other := "0xa"
			if hash == other {
				other = "0xc"
			}
			f.key(txMapPrefix+other, []byte("item"))
		})
	}
}

func TestDroppedHashKeepsPair(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	for _, hash := range []string{"0xa", "0xc"} {
		removed, err := f.RemoveDroppedSigned(hash)
		require.NoError(t, err)
		require.False(t, removed)
		f.entry(encodeSigned(1, "0xc"), "0xc", "0xa")
		f.key(txMapPrefix+hash, []byte("item"))
	}
}

func TestCancelRequiresCurrentPayment(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.RemoveSigned("0xa")
	f.cancel("0xc", 1, false)
	f.entry(nil, "", "")
	f.observe("o")
	f.cancel("0xc", 1, false)
	f.key("tx-map-v6-0xc", nil)
	f.key("vault-v6-vault", []byte("o"))
	f.RemoveSigned("0xc")
	f.entry([]byte{1}, "o", "")
}

func TestCancelKeepsPermanentEntry(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.observe("a")
	f.cancel("0xc", 1, true)
	signed, expired := f.HasSignedWithExpiry("item")
	require.True(t, signed)
	require.False(t, expired)
	f.entry(encodeSigned(math.MaxInt64, "0xc"), "0xc", "0xa")
	f.record("b")
	f.entry([]byte{signedConflict}, "0xc", "0xa")
}

func TestCancelReplayAndReplacement(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc", 1, true)
	f.cancel("0xc", 2, true)
	f.entry(encodeSigned(1, "0xc"), "0xc", "0xa")
	f.cancel("0xc2", 3, true)
	f.cancel("C", 4, true)
	f.entry(encodeSigned(3, "0xc2"), "0xc2", "0xa")
	f.RemoveSigned("0xa")
	f.entry(nil, "", "")
}

func TestSecondCancelKeepsPermanentEntry(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.observe("a")
	f.cancel("0xc", 1, true)
	f.cancel("0xc2", 2, true)

	signed, expired := f.HasSignedWithExpiry("item")
	require.True(t, signed)
	require.False(t, expired)
	f.entry(encodeSigned(math.MaxInt64, "0xc2"), "0xc2", "0xa")
	f.RemoveSigned("C")
	f.entry(nil, "", "")
	f.key(priorCancelsPrefix+"item", nil)
}

func TestHashSpellings(t *testing.T) {
	f := newCacheFixture(t)
	upper := strings.Repeat("ABCD", 16)
	lower := strings.ToLower(upper)
	f.observe(upper)
	f.RemoveSigned("0x" + lower)
	f.entry(nil, "", "")
	f.key(txMapPrefix+upper, nil)

	for _, spelling := range []string{"0x" + upper, "0X" + lower} {
		f.observe(spelling)
		require.True(t, f.MayHaveSignedTx(spelling))
		require.False(t, f.MayHaveSignedTx(lower))
		f.RemoveSigned(lower)
		f.entry(nil, "", "")
		f.key(txMapPrefix+spelling, nil)
	}

	f.observe("5Kdfx")
	f.RemoveSigned("5KDFX")
	f.entry([]byte{1}, "5Kdfx", "")
	require.False(t, sameTxHash("5Kdfx", "5KDFX"))
	// A lowercase reverse key makes an unwanted fallback observable even
	// when the owner comparison would subsequently reject the removal.
	f.observe("5kdfx")
	_, key, err := f.store.resolveItem("5KDFX")
	require.NoError(t, err)
	require.Empty(t, key)
}

func TestLegacyUppercaseReverseKey(t *testing.T) {
	f := newCacheFixture(t)
	upper := strings.Repeat("ABCD", 16)
	for key, value := range map[string][]byte{"signed-v6-item": {1}, "txout-map-v1-item": []byte(upper), txMapPrefix + upper: []byte("item")} {
		require.NoError(t, f.store.db.Put([]byte(key), value, nil))
	}
	f.RemoveSigned(strings.ToLower(upper))
	f.entry(nil, "", "")
	f.key(txMapPrefix+upper, nil)
}

func TestUnknownOwnerKeepsEntry(t *testing.T) {
	f := newCacheFixture(t)
	f.observe("0xa")
	require.NoError(t, f.store.db.Delete([]byte("txout-map-v1-item"), nil))
	f.RemoveSigned("0xa")
	f.entry([]byte{1}, "", "")
	f.key("tx-map-v6-0xa", []byte("item"))

	require.NoError(t, f.store.db.Put([]byte("signed-v6-item"), encodeSigned(1, "0xa"), nil))
	require.NoError(t, f.store.db.Put([]byte("txout-map-v1-item"), []byte("0xb"), nil))
	f.RemoveSigned("0xa")
	f.entry(encodeSigned(1, "0xa"), "0xb", "")
	f.key("tx-map-v6-0xa", []byte("item"))
}

func TestBroadcastKeepsObservation(t *testing.T) {
	for _, observed := range []string{"o", "b"} {
		f := newCacheFixture(t)
		f.observe(observed)
		f.record("0xb")
		if observed == "b" {
			f.entry([]byte{1}, observed, "")
		} else {
			f.entry([]byte{signedConflict}, "o", "")
		}
		f.key("tx-map-v6-0xb", []byte("item"))
		f.key("vault-v6-vault", []byte("0xb"))
		if observed == "o" {
			f.RemoveSigned("0xb")
			f.entry([]byte{signedConflict}, "o", "")
		}
	}
}

func TestAmbiguousReverseKeys(t *testing.T) {
	f := newCacheFixture(t)
	var logs bytes.Buffer
	f.store.logger = zerolog.New(&logs)
	lower := strings.Repeat("abcd", 16)
	upper := strings.ToUpper(lower)
	require.NoError(t, f.SetSigned("item", "vault", lower))
	require.NoError(t, f.SetSigned("other", "vault", upper))
	f.RemoveSigned("0x" + lower)
	f.entry([]byte{1}, lower, "")
	f.key("signed-v6-other", []byte{1})
	f.key("txout-map-v1-other", []byte(upper))
	f.key(txMapPrefix+upper, []byte("other"))
	f.key(txMapPrefix+lower, []byte("item"))
	require.Contains(t, logs.String(), `"level":"warn"`)
}

func TestBatchWriteFailure(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	snap, err := f.store.SnapshotSigned("item")
	require.NoError(t, err)
	failure := errors.New("write failed")
	f.store.beforeWrite = func() error { return failure }
	assertIntact := func() {
		t.Helper()
		f.entry(encodeSigned(1, "0xa"), "0xa", "")
		f.key("vault-v6-vault", []byte("0xa"))
		f.key("tx-map-v6-0xa", []byte("item"))
		f.key("tx-map-v6-b", nil)
		f.key("tx-map-v6-0xc", nil)
	}
	require.ErrorIs(t, f.SetSigned("item", "vault", "b"), failure)
	assertIntact()
	require.ErrorIs(t, f.SetSignedWithExpiry("item", "vault", "b", 2), failure)
	assertIntact()
	for _, op := range []func() (bool, error){
		func() (bool, error) { return f.RecordCancelIfCurrent("item", "vault", "0xa", "0xc", 2) },
		func() (bool, error) { return f.RemoveDroppedSigned("0xa") },
		func() (bool, error) { return f.store.RemoveSigned("0xa") },
		func() (bool, error) { return f.store.RemoveSignedIfUnchanged("item", snap) },
	} {
		ok, writeErr := op()
		require.ErrorIs(t, writeErr, failure)
		require.False(t, ok)
		assertIntact()
	}
	f.RemoveSigned("0xa")
	assertIntact()
}

func TestRemovalSerializesObservation(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	done := make(chan struct{})
	var writeErr error
	f.store.afterOwnerRead = func() {
		started := make(chan struct{})
		go func() {
			close(started)
			writeErr = f.SetSigned("item", "vault", "o")
			close(done)
		}()
		<-started
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond):
		}
	}
	f.RemoveSigned("0xa")
	<-done
	require.NoError(t, writeErr)
	f.entry([]byte{1}, "o", "")
}

func TestCancelMembershipSurvivesReopenAndReplay(t *testing.T) {
	for _, winner := range []string{"0xa", "C1", "0xc2"} {
		t.Run(winner, func(t *testing.T) {
			dir := t.TempDir()
			db, err := leveldb.OpenFile(dir, nil)
			require.NoError(t, err)
			cache, err := NewSignerCacheManager(db)
			require.NoError(t, err)
			require.NoError(t, cache.SetSignedWithExpiry("item", "vault", "0xa", 1))
			for _, cancel := range []string{"0xc1", "0xc2", "0XC1"} {
				recorded, recordErr := cache.RecordCancelIfCurrent("item", "vault", "A", cancel, 2)
				require.NoError(t, recordErr)
				require.True(t, recorded)
			}
			require.NoError(t, db.Close())
			db, err = leveldb.OpenFile(dir, nil)
			require.NoError(t, err)
			defer db.Close()
			store := NewCacheStore(db)
			before, err := store.SnapshotSigned("item")
			require.NoError(t, err)
			require.Equal(t, "0xc2", before.owner())
			require.Equal(t, string(encodeSigned(2, "0xc2")), before.signed)
			for _, replay := range []string{"0xa", "0xc1", "0xc2"} {
				require.NoError(t, store.SetSignedWithExpiry("item", "vault", replay, 55))
				dropped, dropErr := store.RemoveDroppedSigned(replay)
				require.NoError(t, dropErr)
				require.False(t, dropped)
				after, readErr := store.SnapshotSigned("item")
				require.NoError(t, readErr)
				require.Equal(t, before, after)
			}
			removed, err := store.RemoveSigned(winner)
			require.NoError(t, err)
			require.True(t, removed)
			require.False(t, store.HasSigned("item"))
			for _, prefix := range []string{txOutMapPrefix, replacedPrefix, priorCancelsPrefix} {
				found, readErr := db.Has([]byte(prefix+"item"), nil)
				require.NoError(t, readErr)
				require.False(t, found)
			}
		})
	}
}

func TestConflictRevokesAuthorityAcrossRestart(t *testing.T) {
	for _, cause := range []string{"broadcast", "permanent", "read failure"} {
		t.Run(cause, func(t *testing.T) {
			dir := t.TempDir()
			open := func() cacheFixture {
				db, err := leveldb.OpenFile(dir, nil)
				require.NoError(t, err)
				store := NewCacheStore(db)
				cm, err := NewSignerCacheManagerWithStorage(store)
				require.NoError(t, err)
				return cacheFixture{cm, store, t}
			}
			f := open()
			f.record("0xa")
			check, err := f.SignTxCacheCheck("item", gateOn, func(string) LookupResult { return LookupFailed })
			require.NoError(t, err)
			proof := check.BindReplacement("0xb")
			require.NotNil(t, proof)
			f.cancel("0xc1", 1, true)
			f.cancel("0xc2", 1, true)
			before, err := f.store.SnapshotSigned("item")
			require.NoError(t, err)
			switch cause {
			case "broadcast":
				f.record("0xb")
			case "permanent":
				require.NoError(t, f.RecordPermanentIfCompatible("item", "vault", "0xb"))
			case "read failure":
				f.store.beforeReadKey = func(string) error { return leveldb.ErrClosed }
				require.NoError(t, f.RecordPermanentIfCompatible("item", "vault", "0xb"))
				f.store.beforeReadKey = nil
			}
			assertHeld := func() {
				t.Helper()
				if cause == "read failure" {
					f.entry([]byte(before.signed), "0xc2", "0xa")
					f.key(conflictPrefix+"item", []byte{signedConflict})
				} else {
					f.entry([]byte{signedConflict}, "0xc2", "0xa")
				}
				f.key(priorCancelsPrefix+"item", []byte(`["0xc1"]`))
				for _, h := range []string{"0xa", "0xc1", "0xc2", "0xb"} {
					require.True(t, f.MayHaveSignedTx(h))
				}
				signed, expired := f.HasSignedWithExpiry("item")
				require.True(t, signed)
				require.False(t, expired)
				present, readErr := f.SignedEntryExists("item")
				require.NoError(t, readErr)
				require.True(t, present)
				owner, readErr := f.SignedOwner("item")
				require.NoError(t, readErr)
				require.Empty(t, owner)
				hash, readErr := f.GetTransactionHash("item")
				require.ErrorIs(t, readErr, ErrSignerCacheConflict)
				require.Empty(t, hash)
				_, ok := f.GetSignedTxHash("item")
				require.False(t, ok)
				check, readErr := f.SignTxCacheCheck("item", nil, nil)
				require.NoError(t, readErr)
				require.Equal(t, CacheCheck{SkipSign: true, Phase: PhaseUnresolvedHold}, check)
			}
			f.key(vaultCachePrefix+"vault", []byte("0xb"))
			for pass := 0; pass < 2; pass++ {
				if pass == 1 {
					require.NoError(t, f.store.Close())
					f = open()
				}
				assertHeld()
				require.NoError(t, f.ProtectSigned("item"))
				assertHeld()
				for _, hash := range []string{"0xa", "0xc1", "0xc2", "0xb"} {
					f.RemoveSigned(hash)
					removed, dropErr := f.RemoveDroppedSigned(hash)
					require.NoError(t, dropErr)
					require.False(t, removed)
					assertHeld()
					f.observe(hash)
					assertHeld()
					f.record(hash)
					f.observe(hash)
					assertHeld()
				}
				f.cancel("0xc3", 1, false)
				current, snapErr := f.store.SnapshotSigned("item")
				require.NoError(t, snapErr)
				for _, snap := range []SignedSnapshot{before, current} {
					removed, removeErr := f.store.RemoveSignedIfUnchanged("item", snap)
					require.NoError(t, removeErr)
					require.False(t, removed)
				}
				require.ErrorIs(t, f.RecordAcceptedBroadcast("item", "vault", "0xb", 2, proof, nil), ErrSignerCacheConflict)
				assertHeld()
			}
			require.NoError(t, f.store.Close())
		})
	}
}

func TestLegacyHoldAndEmbeddedOwner(t *testing.T) {
	f := newCacheFixture(t)
	put := func(value []byte) { require.NoError(t, f.store.db.Put([]byte(signedCachePrefix+"item"), value, nil)) }
	put(encodeSigned(1, "0xa"))
	require.NoError(t, f.ProtectSigned("item"))
	f.entry(encodeSigned(math.MaxInt64, "0xa"), "", "")
	f.observe("0xb")
	f.entry([]byte{2}, "0xa", "")
	f = newCacheFixture(t)
	put([]byte{1})
	f.observe("0xb")
	f.entry([]byte{2}, "", "")
}

func TestConflictPreservesLegacySignedEvidence(t *testing.T) {
	for _, cause := range []string{"disagree", "forward read", "companion read", "transient signed read"} {
		t.Run(cause, func(t *testing.T) {
			dir := t.TempDir()
			open := func() cacheFixture {
				db, err := leveldb.OpenFile(dir, nil)
				require.NoError(t, err)
				store := NewCacheStore(db)
				cm, err := NewSignerCacheManagerWithStorage(store)
				require.NoError(t, err)
				return cacheFixture{cm, store, t}
			}
			f := open()
			original := encodeSigned(1, "embedded")
			put := func(key string, value []byte) {
				require.NoError(t, f.store.db.Put([]byte(key), value, nil))
			}
			// A legacy write could persist the signed value before the indexes.
			put(signedCachePrefix+"item", original)
			forward := ""
			if cause == "disagree" || cause == "forward read" {
				forward = "different"
				put(txOutMapPrefix+"item", []byte(forward))
				put(txMapPrefix+"embedded", []byte("other-item"))
			}
			put(replacedPrefix+"item", []byte("original"))
			put(priorCancelsPrefix+"item", []byte(`["prior"]`))
			failedKey := map[string]string{
				"forward read":          txOutMapPrefix + "item",
				"companion read":        replacedPrefix + "item",
				"transient signed read": signedCachePrefix + "item",
			}[cause]
			f.store.beforeReadKey = func(key string) error {
				if key == failedKey {
					failedKey = ""
					return errors.New("transient read failure")
				}
				return nil
			}
			f.observe("new")
			require.Empty(t, failedKey)
			require.NoError(t, f.store.Close())
			f = open()
			defer f.store.Close()
			f.record("later")
			for _, id := range []string{"embedded", "different", "original", "prior", "new", "later"} {
				f.RemoveSigned(id)
			}
			f.entry(original, forward, "original")
			f.key(conflictPrefix+"item", []byte{signedConflict})
			f.key(priorCancelsPrefix+"item", []byte(`["prior"]`))
			if forward != "" {
				f.key(txMapPrefix+"embedded", []byte("other-item"))
			}
			_, err := f.GetTransactionHash("item")
			require.ErrorIs(t, err, ErrSignerCacheConflict)
		})
	}
}

func TestObservationOfSupersededCancel(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc1", 1, true)
	f.cancel("0xc2", 1, true)
	f.observe("C1")
	f.entry(encodeSigned(math.MaxInt64, "0xc2"), "0xc2", "0xa")
	f.key(priorCancelsPrefix+"item", []byte(`["0xc1"]`))
	f.RemoveSigned("0xc1")
	require.False(t, f.HasSigned("item"))
}

func TestLatePaymentCannotDisplaceNewerOwner(t *testing.T) {
	for _, state := range []string{"pending", "finalized", "cancel group"} {
		for _, event := range []string{"observed", "saved replay"} {
			t.Run(state+"/"+event, func(t *testing.T) {
				f := newCacheFixture(t)
				// Release A through its cancel, leaving its reverse mapping.
				f.record("0xa")
				f.cancel("0xc", 1, true)
				f.RemoveSigned("0xc")
				require.False(t, f.HasSigned("item"))
				require.True(t, f.MayHaveSignedTx("0xa"))
				require.NoError(t, f.SetSignedWithExpiry("item", "vault2", "0xb", time.Now().Add(time.Hour).UnixMilli()))
				want := "0xb"
				if state == "finalized" {
					f.observe("0xb")
				} else if state == "cancel group" {
					ok, err := f.RecordCancelIfCurrent("item", "vault2", "0xb", "0xd", 1)
					require.NoError(t, err)
					require.True(t, ok)
					want = "0xd"
				}
				owner, err := f.SignedOwner("item")
				require.NoError(t, err)
				require.Equal(t, want, owner)
				if event == "saved replay" {
					f.record("0xa")
				} else {
					f.observe("A")
				}
				f.RemoveSigned("0xa")
				check, err := f.SignTxCacheCheck("item", nil, nil)
				require.NoError(t, err)
				require.True(t, check.SkipSign)
				require.Equal(t, PhaseUnresolvedHold, check.Phase)
			})
		}
	}
}

func TestMalformedCancelMetadataHolds(t *testing.T) {
	for _, raw := range []string{"orphan", "invalid JSON", "[]", "[\"0xA\"]", "[\"0xC\"]", "[\"1\",\"0x1\"]"} {
		t.Run(raw, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			if raw != "orphan" {
				f.cancel("0xc", 1, true)
			} else {
				raw = "[\"0xc1\"]"
			}
			require.NoError(t, f.store.db.Put([]byte(priorCancelsPrefix+"item"), []byte(raw), nil))
			for _, hash := range []string{"0xa", "0xc"} {
				f.RemoveSigned(hash)
				removed, err := f.RemoveDroppedSigned(hash)
				require.NoError(t, err)
				require.False(t, removed)
			}
			f.cancel("0xc2", 1, false)
			check, err := f.SignTxCacheCheck("item", gateOn, nil)
			require.NoError(t, err)
			require.True(t, check.SkipSign)
			require.Equal(t, PhaseUnresolvedHold, check.Phase)
		})
	}
}

func TestLegacyReverseIndexDoesNotProveCancellation(t *testing.T) {
	for _, receipt := range []string{"original", "owner"} {
		t.Run(receipt, func(t *testing.T) {
			f := newCacheFixture(t)
			// A pre-upgrade cancel and a rescheduled payment share this layout.
			for key, value := range map[string][]byte{
				"signed-v6-item": encodeSigned(1, "X"), "txout-map-v1-item": []byte("X"),
				"tx-map-v6-A": []byte("item"), "tx-map-v6-X": []byte("item"),
			} {
				require.NoError(t, f.store.db.Put([]byte(key), value, nil))
			}
			if receipt == "owner" {
				f.RemoveSigned("X")
			} else {
				f.RemoveSigned("A")
				f.entry(encodeSigned(1, "X"), "X", "")
				verify := recordingVerify{result: LookupNotFound}
				check, err := f.SignTxCacheCheck("item", gateOn, verify.fn)
				require.NoError(t, err)
				require.Equal(t, PhaseVerifiedAbsentCleared, check.Phase)
				require.Equal(t, []string{"X"}, verify.calls)
			}
			f.entry(nil, "", "")
		})
	}
}

func TestOwnershipReadErrors(t *testing.T) {
	for _, key := range []string{conflictPrefix + "item", txMapPrefix + "A", txMapPrefix + "0xa", txOutMapPrefix + "item", replacedPrefix + "item", priorCancelsPrefix + "item"} {
		t.Run(key, func(t *testing.T) {
			f := newCacheFixture(t)
			f.record("0xa")
			f.store.beforeReadKey = func(k string) error {
				if k == key {
					return leveldb.ErrClosed
				}
				return nil
			}
			removed, err := f.store.RemoveSigned("A")
			require.ErrorIs(t, err, leveldb.ErrClosed)
			require.False(t, removed)
			if !strings.HasPrefix(key, txMapPrefix) {
				recorded, recordErr := f.RecordCancelIfCurrent("item", "vault", "0xa", "0xc", 1)
				require.ErrorIs(t, recordErr, leveldb.ErrClosed)
				require.False(t, recorded)
			}
			f.entry(encodeSigned(1, "0xa"), "0xa", "")
		})
	}
}

func TestPriorCancelsDoNotChangeVerificationOrder(t *testing.T) {
	f := newCacheFixture(t)
	f.record("0xa")
	f.cancel("0xc1", 1, true)
	f.cancel("0xc2", 1, true)
	verify := recordingVerify{result: LookupNotFound}
	got, err := f.SignTxCacheCheck("item", gateOn, verify.fn)
	require.NoError(t, err)
	require.Equal(t, []string{"0xa", "0xc2", "0xa"}, verify.calls)
	require.Equal(t, PhaseVerifiedAbsentCleared, got.Phase)
	f.entry(nil, "", "")
	f.key(priorCancelsPrefix+"item", nil)
}

func TestFailedHoldWritePreservesOriginal(t *testing.T) {
	f := newCacheFixture(t)
	f.observe("0xa")
	f.store.beforeWrite = func() error { return leveldb.ErrReadOnly }
	require.ErrorIs(t, f.SetSignedWithExpiry("item", "vault", "0xb", 1), leveldb.ErrReadOnly)
	f.entry([]byte{1}, "0xa", "")
	f.key(txMapPrefix+"0xb", nil)
	f.key(vaultCachePrefix+"vault", []byte("0xa"))
}

func TestCacheReadAPIsDistinguishAbsenceAndFailure(t *testing.T) {
	f := newCacheFixture(t)
	exists, err := f.SignedEntryExists("item")
	require.NoError(t, err)
	require.False(t, exists)
	owner, err := f.SignedOwner("item")
	require.NoError(t, err)
	require.Empty(t, owner)
	f.record("0xa")
	exists, err = f.SignedEntryExists("item")
	require.NoError(t, err)
	require.True(t, exists)
	f.store.beforeReadKey = func(string) error { return leveldb.ErrClosed }
	_, err = f.SignedEntryExists("item")
	require.ErrorIs(t, err, ErrSignerCacheUnavailable)
	require.ErrorIs(t, err, leveldb.ErrClosed)
	_, err = f.SignedOwner("item")
	require.ErrorIs(t, err, ErrSignerCacheUnavailable)
	require.ErrorIs(t, err, leveldb.ErrClosed)
}

func TestRepeatedReadFailuresNeverOverwriteLegacyEvidence(t *testing.T) {
	for _, present := range []bool{false, true} {
		dir := t.TempDir()
		db, err := leveldb.OpenFile(dir, nil)
		require.NoError(t, err)
		store := NewCacheStore(db)
		original := encodeSigned(1, "legacy-only")
		if present {
			require.NoError(t, db.Put([]byte(signedCachePrefix+"item"), original, nil))
		}
		failSigned := func(key string) error {
			if key == signedCachePrefix+"item" {
				return leveldb.ErrClosed
			}
			return nil
		}
		store.beforeReadKey = failSigned
		require.NoError(t, store.RecordPermanentIfCompatible("item", "vault", "accepted"))
		store.beforeReadKey = func(string) error { return leveldb.ErrClosed }
		require.NoError(t, store.RecordPermanentIfCompatible("item", "vault", "another"))
		require.NoError(t, db.Close())
		db, err = leveldb.OpenFile(dir, nil)
		require.NoError(t, err)
		store = NewCacheStore(db)
		cm, err := NewSignerCacheManagerWithStorage(store)
		require.NoError(t, err)
		for _, hook := range []func(string) error{failSigned, nil} {
			store.beforeReadKey = hook
			got, checkErr := cm.SignTxCacheCheck("item", gateOn, func(string) LookupResult {
				t.Fatal("looked up a held payment")
				return LookupNotFound
			})
			require.NoError(t, checkErr)
			require.True(t, got.SkipSign)
			require.Equal(t, PhaseUnresolvedHold, got.Phase)
			signed, expired := cm.HasSignedWithExpiry("item")
			require.True(t, signed)
			require.False(t, expired)
			exists, readErr := cm.SignedEntryExists("item")
			require.NoError(t, readErr)
			require.True(t, exists)
			_, ok := cm.GetSignedTxHash("item")
			require.False(t, ok)
			_, readErr = cm.GetTransactionHash("item")
			require.ErrorIs(t, readErr, ErrSignerCacheConflict)
			cm.RemoveSigned("accepted")
			require.NoError(t, cm.SetSignedWithExpiry("item", "vault", "later", 1))
			require.NoError(t, cm.ProtectSigned("item"))
		}
		f := cacheFixture{cm, store, t}
		f.key(conflictPrefix+"item", []byte{signedConflict})
		if !present {
			original = nil
		}
		f.entry(original, "", "")
		for _, id := range []string{"accepted", "another", "later"} {
			f.key(txMapPrefix+id, []byte("item"))
		}
		require.NoError(t, db.Close())
	}
}

// Intercept the actual LevelDB journal sync. A close/reopen test alone
// cannot tell a buffered write from a durable one.
type journalSyncStorage struct {
	storage.Storage
	syncErr error
}

type journalSyncWriter struct {
	storage.Writer
	store *journalSyncStorage
}

func (s *journalSyncStorage) Create(fd storage.FileDesc) (storage.Writer, error) {
	w, err := s.Storage.Create(fd)
	if err != nil || fd.Type != storage.TypeJournal {
		return w, err
	}
	return &journalSyncWriter{Writer: w, store: s}, nil
}

func (w *journalSyncWriter) Sync() error {
	if w.store.syncErr != nil {
		return w.store.syncErr
	}
	return w.Writer.Sync()
}

func TestAcceptedBroadcastRequiresJournalSync(t *testing.T) {
	for _, initial := range []string{"new", "replay", "replacement", "conflict", "held"} {
		t.Run(initial, func(t *testing.T) {
			st := &journalSyncStorage{Storage: storage.NewMemStorage()}
			db, err := leveldb.Open(st, nil)
			require.NoError(t, err)
			defer db.Close()
			cm, err := NewSignerCacheManager(db)
			require.NoError(t, err)
			verify := func(string) LookupResult { return LookupFound }
			switch initial {
			case "replay":
				require.NoError(t, cm.SetSignedWithExpiry("item", "vault", "current", 1))
			case "replacement":
				require.NoError(t, cm.SetSignedWithExpiry("item", "vault", "old", 1))
				verify = func(string) LookupResult { return LookupFailed }
			case "conflict", "held":
				require.NoError(t, cm.SetSigned("item", "vault", "old"))
				if initial == "held" {
					require.NoError(t, cm.SetSigned("item", "vault", "another"))
				}
			}
			st.syncErr = errors.New("journal sync failed")
			err = cm.RecordAcceptedBroadcast("item", "vault", "current", 2, nil, verify)
			require.ErrorIs(t, err, st.syncErr)
			require.NotErrorIs(t, err, ErrSignerCacheConflict)
		})
	}
}
