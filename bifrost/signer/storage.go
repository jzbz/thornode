package signer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/db"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

const (
	DefaultSignerLevelDBFolder = "signer_data"
	txOutPrefix                = "txout-v4-"
	cacheRepairPrefix          = "signer-cache-repair-v1-"
)

type TxStatus int

const (
	TxUnknown TxStatus = iota
	TxAvailable
	TxUnavailable
	TxSpent
)

type TxOutStoreItem struct {
	TxOutItem   types.TxOutItem
	Status      TxStatus
	Height      int64
	Index       int64
	Round7Retry bool
	Checkpoint  []byte
	SignedTx    []byte
	// PendingTxID is saved before submission. A restart cannot distinguish
	// a lost response from an accepted transaction. Repair only the cache,
	// never infer success or resubmit.
	PendingTxID  string `json:"PendingTxID,omitempty"`
	Observation  *types.TxInItem
	RetrievalKey string `json:"-"`
	// RetrievalKey is to ensure consistent KV overwrite/deletion after iterator retrieval;
	// the json "-" tag is to not store it in the KVStore.

	// SignedHeight is the THORChain height at the start of the signing attempt
	// that produced SignedTx, raised for a MIGRATE (once the MIGRATE window
	// gate is open) to the height its first broadcast ended at if that broadcast
	// failed and the read succeeded; 0 for items stored before it existed. A
	// signed MIGRATE's broadcast retries are counted from it (see
	// signedRetryExpired).
	SignedHeight int64 `json:",omitempty"`

	// FailedHeight is the THORChain height at the start of the first unsigned
	// attempt whose signing failed for a reason of its own (a keysign failure,
	// or a build or gas error on the item), not a retain such as a halt or a
	// pending state; 0 if none has. Such an item keeps the extended window
	// (signingWindowFor) only until one failedSigningWindow has passed from
	// both its height and FailedHeight (see unsignedExpired), so an item that
	// keeps failing does not hold its vault/chain lane for the extended window.
	FailedHeight int64 `json:",omitempty"`
}

func NewTxOutStoreItem(height int64, item types.TxOutItem, idx int64) TxOutStoreItem {
	return TxOutStoreItem{
		TxOutItem: item,
		Height:    height,
		Status:    TxAvailable,
		Index:     idx,
	}
}

func (s *TxOutStoreItem) Key() string {
	// If this is a retrieved item then refer to the same key-value pair
	// for overwriting/deletion, else newly derive it.
	if len(s.RetrievalKey) != 0 {
		return s.RetrievalKey
	}

	buf, _ := json.Marshal(struct {
		TxOutItem types.TxOutItem
		Height    int64
		Index     int64
	}{
		s.TxOutItem,
		s.Height,
		s.Index,
	})
	sha256Bytes := sha256.Sum256(buf)
	return fmt.Sprintf("%s%s", txOutPrefix, hex.EncodeToString(sha256Bytes[:]))
}

type SignerStorage interface {
	Set(item TxOutStoreItem) error
	Batch(items []TxOutStoreItem) error
	Get(key string) (TxOutStoreItem, error)
	Has(key string) bool
	CacheRepairPending(cacheHash string) (bool, error)
	Remove(item TxOutStoreItem) error
	// ClearFailedHeight clears the stored record's FailedHeight unless the
	// record is gone or now carries signed bytes or a terminal-round marker,
	// and reports whether it cleared it. It rewrites the stored record, not
	// item, so no other field reverts to the caller's copy.
	ClearFailedHeight(item TxOutStoreItem) (bool, error)
	// RecordCheckpoint writes item, which carries its own attempt's checkpoint,
	// terminal-round marker or signed bytes, over the stored record unless the
	// record now holds signed bytes other than item's (or, as a guard, a
	// terminal-round marker or pending submission item lacks), and reports
	// whether it wrote it.
	RecordCheckpoint(item TxOutStoreItem) (bool, error)
	// RemoveIfUnchanged removes the stored record for item only while its
	// signed bytes, SignedHeight, terminal-round marker and pending submission
	// still equal item's, and reports whether it removed it.
	RemoveIfUnchanged(item TxOutStoreItem) (bool, error)
	// MarkFailedAt sets FailedHeight to height on the stored record unless it
	// is gone, now carries signed bytes or a terminal-round marker, or already
	// has a FailedHeight, and reports whether it set it. Nothing else in the
	// record changes.
	MarkFailedAt(item TxOutStoreItem, height int64) (bool, error)
	// RecordSignedRetry writes item, with signed bytes kept for a broadcast
	// retry, over the stored record unless that is gone or now holds other
	// signed bytes or a terminal-round marker item lacks, keeping the larger
	// SignedHeight for the same bytes, and reports whether it wrote it.
	RecordSignedRetry(item TxOutStoreItem) (bool, error)
	List() []TxOutStoreItem
	OrderedLists() map[string][]TxOutStoreItem
	Close() error
}

type SignerStore struct {
	*blockscanner.LevelDBScannerStorage
	logger     zerolog.Logger
	db         *leveldb.DB
	passphrase string
	// writeMu orders writes: scanner admission (Batch) never overwrites an
	// update of the same record, and a compare-and-set method's read and
	// write (or delete) see no write in between.
	writeMu sync.Mutex
}

// NewSignerStore create a new instance of SignerStore. If no folder is given,
// an in memory implementation is used.
func NewSignerStore(levelDbFolder string, opts config.LevelDBOptions, passphrase string) (*SignerStore, error) {
	ldb, err := db.NewLevelDB(levelDbFolder, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create level db: %w", err)
	}

	levelDbStorage, err := blockscanner.NewLevelDBScannerStorage(ldb)
	if err != nil {
		return nil, fmt.Errorf("failed to create scanner storage: %w", err)
	}
	return &SignerStore{
		LevelDBScannerStorage: levelDbStorage,
		logger:                log.With().Str("module", "signer-storage").Logger(),
		db:                    ldb,
		passphrase:            passphrase,
	}, nil
}

func (s *SignerStore) Set(item TxOutStoreItem) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.putLocked(item)
}

// putLocked writes item under its key, with its payment's repair guard for a
// tracked submission (see tracksSubmission). Every write of a queue record
// goes through here or deleteLocked, so a compare-and-set write keeps the
// guard in step with the record as Set does. The caller holds s.writeMu.
func (s *SignerStore) putLocked(item TxOutStoreItem) error {
	key := item.Key()
	buf, err := json.Marshal(item)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to marshal to txout store item")
		return err
	}
	if item.tracksSubmission() {
		// Make the signed bytes and cross-vault guard durable together before
		// sending. An explicit rejection can return to a signed retry atomically.
		batch := new(leveldb.Batch)
		batch.Put([]byte(key), buf)
		if item.PendingTxID != "" {
			batch.Put(item.repairKey(), nil)
		} else {
			batch.Delete(item.repairKey())
		}
		return s.db.Write(batch, &opt.WriteOptions{Sync: item.PendingTxID != ""})
	}
	if err = s.db.Put([]byte(key), buf, nil); err != nil {
		s.logger.Error().Err(err).Msg("fail to set txout item")
		return err
	}
	return nil
}

// The caller of Remove can hold the pre-submission queue snapshot. Clear
// the matching guard even when that snapshot does not contain its ID.
func (item *TxOutStoreItem) tracksSubmission() bool {
	return item.PendingTxID != "" || item.TxOutItem.Chain == common.XRPChain || item.TxOutItem.Chain == common.TRONChain
}

func (item *TxOutStoreItem) repairKey() []byte {
	return []byte(cacheRepairPrefix + item.TxOutItem.CacheHash() + "/" + item.Key())
}

// CacheRepairPending checks every vault's outstanding submission for this
// payment. Releasing one attempt must not remove another attempt's guard.
func (s *SignerStore) CacheRepairPending(cacheHash string) (bool, error) {
	it := s.db.NewIterator(util.BytesPrefix([]byte(cacheRepairPrefix+cacheHash+"/")), nil)
	defer it.Release()
	found := it.First()
	return found, it.Error()
}

// Batch admits new scanner deliveries. A duplicate must never overwrite
// signed bytes, a checkpoint or an accepted payment awaiting cache repair.
func (s *SignerStore) Batch(items []TxOutStoreItem) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	batch := new(leveldb.Batch)
	for _, item := range items {
		key := item.Key()
		exists, err := s.db.Has([]byte(key), nil)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		buf, err := json.Marshal(item)
		if err != nil {
			s.logger.Error().Err(err).Msg("fail to marshal to txout store item")
			return err
		}
		batch.Put([]byte(key), buf)
		if item.PendingTxID != "" {
			batch.Put(item.repairKey(), nil)
		}
	}
	return s.db.Write(batch, nil)
}

func (s *SignerStore) Get(keyString string) (item TxOutStoreItem, err error) {
	key := []byte(keyString)

	ok, err := s.db.Has(key, nil)
	if !ok || err != nil {
		return
	}
	buf, _ := s.db.Get(key, nil)
	if err = json.Unmarshal(buf, &item); err != nil {
		s.logger.Error().Err(err).Msg("fail to unmarshal to txout store item")
		return item, err
	}
	// Record the key so not needing to successfully rederive to overwrite/delete the key-value pair.
	item.RetrievalKey = keyString
	return
}

// Has check whether the given key exist in key value store
func (s *SignerStore) Has(key string) (ok bool) {
	ok, _ = s.db.Has([]byte(key), nil)
	return
}

// Remove remove the given item from key values store
func (s *SignerStore) Remove(item TxOutStoreItem) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.deleteLocked(item)
}

// deleteLocked removes item's record and, for a tracked chain, its repair
// guard. The caller holds s.writeMu.
func (s *SignerStore) deleteLocked(item TxOutStoreItem) error {
	if item.tracksSubmission() {
		batch := new(leveldb.Batch)
		batch.Delete([]byte(item.Key()))
		batch.Delete(item.repairKey())
		return s.db.Write(batch, nil)
	}
	return s.db.Delete([]byte(item.Key()), nil)
}

// loadLocked reads the stored record for key, keyed for a write back under
// key (see RetrievalKey). The caller holds s.writeMu.
func (s *SignerStore) loadLocked(key []byte) (TxOutStoreItem, bool, error) {
	var stored TxOutStoreItem
	buf, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return stored, false, nil
	}
	if err != nil {
		return stored, false, err
	}
	if err = json.Unmarshal(buf, &stored); err != nil {
		return stored, false, err
	}
	stored.RetrievalKey = string(key)
	return stored, true, nil
}

// unexposed reports whether a stored record has no signed bytes and no
// terminal-round marker, so a write from an earlier copy cannot lose a
// signature.
func unexposed(stored TxOutStoreItem) bool {
	return len(stored.SignedTx) == 0 && !stored.Round7Retry
}

// keepsStored reports whether the stored record must not be replaced by item:
// it holds signed bytes other than item's, or a terminal-round marker item
// lacks.
func keepsStored(stored, item TxOutStoreItem) bool {
	return (len(stored.SignedTx) > 0 && !bytes.Equal(stored.SignedTx, item.SignedTx)) || (stored.Round7Retry && !item.Round7Retry)
}

// ClearFailedHeight clears FailedHeight on the stored record for item, under
// the write lock, if the record is still unexposed (see unexposed).
func (s *SignerStore) ClearFailedHeight(item TxOutStoreItem) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	key := []byte(item.Key())
	stored, ok, err := s.loadLocked(key)
	if err != nil || !ok || !unexposed(stored) || stored.FailedHeight == 0 {
		return false, err
	}
	stored.FailedHeight = 0
	return true, s.putLocked(stored)
}

// MarkFailedAt sets FailedHeight to height on the stored record for item,
// under the write lock, only if that record is unexposed (see unexposed) and
// has no FailedHeight yet. Nothing else in the record changes: the caller's
// copy may predate gas or a checkpoint a signing routine saved since.
func (s *SignerStore) MarkFailedAt(item TxOutStoreItem, height int64) (bool, error) {
	if height <= 0 {
		return false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	key := []byte(item.Key())
	stored, ok, err := s.loadLocked(key)
	if err != nil || !ok || !unexposed(stored) || stored.FailedHeight != 0 {
		return false, err
	}
	stored.FailedHeight = height
	return true, s.putLocked(stored)
}

// RecordSignedRetry writes item, which carries signed bytes kept for a
// broadcast retry, over the stored record under the write lock. A record that
// holds other signed bytes, or a terminal-round marker item lacks, is kept. For
// the same bytes the larger SignedHeight is kept: a routine that outlived its
// timeout may have raised it after this retry loaded its copy, and the retry's
// failure must not roll it back. A record that is gone stays gone: the bytes
// were saved before their first broadcast, so a missing record was removed
// since, by a broadcast that landed or by the window prune.
func (s *SignerStore) RecordSignedRetry(item TxOutStoreItem) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	key := []byte(item.Key())
	stored, ok, err := s.loadLocked(key)
	if err != nil || !ok || keepsStored(stored, item) {
		return false, err
	}
	if bytes.Equal(stored.SignedTx, item.SignedTx) && stored.SignedHeight > item.SignedHeight {
		item.SignedHeight = stored.SignedHeight
	}
	return true, s.putLocked(item)
}

// RecordCheckpoint writes item over the stored record under the write lock,
// unless that record now holds signed bytes other than item's. A signing
// routine that outlived its timeout can persist SignedTx after a retry loaded
// its copy, and the retry's failure must not replace those bytes with its own
// checkpoint. A terminal-round marker item lacks also keeps the stored record:
// only processTransaction sets that marker, and a timed-out routine's result
// is discarded, so this is a guard, not a race seen today. A record that is
// gone is written, as before: the write can carry this attempt's own
// terminal-round marker, which must not be lost.
func (s *SignerStore) RecordCheckpoint(item TxOutStoreItem) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	key := []byte(item.Key())
	stored, ok, err := s.loadLocked(key)
	if err != nil {
		return false, err
	}
	// A pending submission item lacks is kept too: only a broadcast result
	// may clear it (see Set).
	if ok && (keepsStored(stored, item) || (stored.PendingTxID != "" && item.PendingTxID == "")) {
		return false, nil
	}
	return true, s.putLocked(item)
}

// RemoveIfUnchanged deletes the stored record for item under the write lock
// only while its signed bytes, SignedHeight, terminal-round marker and pending
// submission still equal item's; a tracked chain's repair guard goes with it
// (deleteLocked). A copy judged past its signing window says nothing about a
// record that a signing routine which outlived its timeout has since signed,
// or whose SignedHeight it raised after a failed first broadcast: that record
// keeps its own window. For an unsigned, unmarked copy, such as the halt
// prune's, it removes the record only while that is still unexposed.
func (s *SignerStore) RemoveIfUnchanged(item TxOutStoreItem) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	key := []byte(item.Key())
	stored, ok, err := s.loadLocked(key)
	if err != nil || !ok {
		return false, err
	}
	if !bytes.Equal(stored.SignedTx, item.SignedTx) || stored.SignedHeight != item.SignedHeight ||
		stored.Round7Retry != item.Round7Retry || stored.PendingTxID != item.PendingTxID {
		return false, nil
	}
	return true, s.deleteLocked(item)
}

// List send back tx out to retry depending on arg failed only
func (s *SignerStore) List() []TxOutStoreItem {
	iterator := s.db.NewIterator(util.BytesPrefix([]byte(txOutPrefix)), nil)
	defer iterator.Release()
	var results []TxOutStoreItem
	for iterator.Next() {
		buf := iterator.Value()
		if len(buf) == 0 {
			continue
		}

		var item TxOutStoreItem
		if err := json.Unmarshal(buf, &item); err != nil {
			s.logger.Error().Err(err).Msg("fail to unmarshal to txout store item")
			continue
		}

		// ignore already spent items
		if item.Status == TxSpent {
			continue
		}

		// Record the key so not needing to successfully rederive to overwrite/delete the key-value pair.
		item.RetrievalKey = string(iterator.Key())

		results = append(results, item)
	}

	// Ensure that we sort our list by block height (lowest to highest), then
	// by Hash. This makes best efforts to ensure that each node is iterating
	// through their list of items as closely as possible
	sort.SliceStable(results, func(i, j int) bool { return results[i].TxOutItem.Hash() < results[j].TxOutItem.Hash() })
	sort.SliceStable(results, func(i, j int) bool { return results[i].Height < results[j].Height })
	return results
}

// OrderedLists
func (s *SignerStore) OrderedLists() map[string][]TxOutStoreItem {
	lists := make(map[string][]TxOutStoreItem)
	for _, item := range s.List() {
		key := fmt.Sprintf("%s-%s", item.TxOutItem.Chain.String(), item.TxOutItem.VaultPubKey.String())
		if _, ok := lists[key]; !ok {
			lists[key] = make([]TxOutStoreItem, 0)
		}
		lists[key] = append(lists[key], item)
	}
	return lists
}

// Close underlying db
func (s *SignerStore) Close() error {
	return s.db.Close()
}

func (s *SignerStore) GetInternalDb() *leveldb.DB {
	return s.db
}
