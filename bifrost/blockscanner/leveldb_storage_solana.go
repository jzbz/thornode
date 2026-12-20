package blockscanner

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/syndtr/goleveldb/leveldb"
	"gitlab.com/thorchain/thornode/v3/bifrost/db"
	"gitlab.com/thorchain/thornode/v3/config"
)

// LevelDBScannerStorageSolana is a scanner storage backed by level db
type LevelDBScannerStorageSolana struct {
	db *leveldb.DB
}

// SolanaAccountScanStatus indicates the scan status of a Solana account
type SolanaAccountScanStatus struct {
	LastSignature string `json:"last_signature"`
	LastSlot      uint64 `json:"last_slot"`
}

func accountScanStatusKey(account string) string {
	return fmt.Sprintf("scanstat-%s", account)
}

// NewLevelDBScannerStorageSolana create a new instance of LevelDBScannerStorageSolana
func NewLevelDBScannerStorageSolana(db *leveldb.DB) (*LevelDBScannerStorageSolana, error) {
	return &LevelDBScannerStorageSolana{db: db}, nil
}

// GetScanPos get current Scan Pos
func (ldbss *LevelDBScannerStorageSolana) GetScanStatus(account string) (string, uint64, error) {
	key := accountScanStatusKey(account)
	buf, err := ldbss.db.Get([]byte(key), nil)
	if err != nil {
		return "", 0, err
	}
	pos, _ := binary.Uvarint(buf)
	sig := string(buf[8:])
	return sig, pos, nil
}

// SetScanStatus writes the scan status alone, in the format used before the
// until-cursor's slot was recorded. It leaves the slot key untouched, so a new cursor
// written this way would keep the previous cursor's slot. The scanner writes through
// SetScanStatusWithSignatureSlot; tests use this to build a pre-upgrade record.
func (ldbss *LevelDBScannerStorageSolana) SetScanStatus(account, lastSignature string, lastSlot uint64) error {
	key := accountScanStatusKey(account)
	return ldbss.db.Put([]byte(key), encodeScanStatus(lastSignature, lastSlot), nil)
}

func encodeScanStatus(lastSignature string, lastSlot uint64) []byte {
	buf := make([]byte, 8+len(lastSignature))
	_ = binary.PutUvarint(buf, lastSlot)
	copy(buf[8:], lastSignature)
	return buf
}

func lastSignatureSlotKey(account string) string {
	return fmt.Sprintf("scanstat-sigslot-%s", account)
}

// GetLastSignatureSlot returns the slot of the account's last scanned signature (the
// until-cursor stored by SetScanStatusWithSignatureSlot). It is kept under its own key
// so records written before it existed still decode; for those, and for a cursor whose
// slot is unknown, it returns leveldb.ErrNotFound.
func (ldbss *LevelDBScannerStorageSolana) GetLastSignatureSlot(account string) (uint64, error) {
	buf, err := ldbss.db.Get([]byte(lastSignatureSlotKey(account)), nil)
	if err != nil {
		return 0, err
	}
	slot, _ := binary.Uvarint(buf)
	return slot, nil
}

// SetScanStatusWithSignatureSlot saves the scan status as SetScanStatus does, together
// with the slot of its last signature (0 if unknown), in one atomic write, so a stored
// cursor is never paired with another cursor's slot.
func (ldbss *LevelDBScannerStorageSolana) SetScanStatusWithSignatureSlot(account, lastSignature string, lastSlot, lastSigSlot uint64) error {
	batch := new(leveldb.Batch)
	batch.Put([]byte(accountScanStatusKey(account)), encodeScanStatus(lastSignature, lastSlot))
	slotKey := []byte(lastSignatureSlotKey(account))
	if lastSigSlot == 0 {
		batch.Delete(slotKey)
	} else {
		buf := make([]byte, binary.MaxVarintLen64)
		n := binary.PutUvarint(buf, lastSigSlot)
		batch.Put(slotKey, buf[:n])
	}
	return ldbss.db.Write(batch, nil)
}

// GetScanPos get current Scan Pos
func (ldbss *LevelDBScannerStorageSolana) GetScanPos() (uint64, error) {
	buf, err := ldbss.db.Get([]byte(ScanPosKey), nil)
	if err != nil {
		return 0, err
	}
	pos, _ := binary.Uvarint(buf)
	return pos, nil
}

// SetScanPos save current scan pos
func (ldbss *LevelDBScannerStorageSolana) SetScanPos(slot uint64) error {
	buf := make([]byte, 8)
	n := binary.PutUvarint(buf, slot)
	return ldbss.db.Put([]byte(ScanPosKey), buf[:n], nil)
}

func (ldbss *LevelDBScannerStorageSolana) Close() error {
	return ldbss.db.Close()
}

// ScannerStorage define the method need to be used by scanner
type ScannerStorageSolana interface {
	GetScanStatus(account string) (string, uint64, error)
	SetScanStatus(account, lastSignature string, lastSlot uint64) error // pre-slot format, see the method
	GetLastSignatureSlot(account string) (uint64, error)
	SetScanStatusWithSignatureSlot(account, lastSignature string, lastSlot, lastSigSlot uint64) error
	GetScanPos() (uint64, error)
	SetScanPos(block uint64) error
	GetInternalDb() *leveldb.DB
	io.Closer
}

// BlockScannerStorage
type BlockScannerStorageSolana struct {
	*LevelDBScannerStorageSolana
	db *leveldb.DB
}

func NewBlockScannerStorageSolana(levelDbFolder string, opts config.LevelDBOptions) (*BlockScannerStorageSolana, error) {
	ldb, err := db.NewLevelDB(levelDbFolder, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create level db: %w", err)
	}

	levelDbStorage, err := NewLevelDBScannerStorageSolana(ldb)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage: %w", err)
	}
	return &BlockScannerStorageSolana{
		LevelDBScannerStorageSolana: levelDbStorage,
		db:                          ldb,
	}, nil
}

func (s *BlockScannerStorageSolana) GetInternalDb() *leveldb.DB {
	return s.db
}
