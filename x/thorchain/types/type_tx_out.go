package types

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gitlab.com/thorchain/thornode/v3/common"
)

// ExtendedOutboundSigningPeriodMultiplier is the shared lifetime multiplier
// for XMR and multi-step EVM outbounds.
const ExtendedOutboundSigningPeriodMultiplier int64 = 3

// MaxTxOutSigningTransactionPeriod returns the longest period for which an
// unobserved TxOutItem can remain live. Pending-balance callers use this as
// their scan bound, then apply SigningTransactionPeriod to each item.
func MaxTxOutSigningTransactionPeriod(signingPeriod int64) int64 {
	return signingPeriod * ExtendedOutboundSigningPeriodMultiplier
}

// MaxTxOutSigningTransactionPeriodForChain returns the longest live outbound
// period a chain can contain. XMR outbounds and EVM token/aggregator outbounds
// use the extended period; all other chains only need the standard window.
func MaxTxOutSigningTransactionPeriodForChain(chain common.Chain, signingPeriod int64) int64 {
	if chain.Equals(common.XMRChain) || chain.IsEVM() {
		return MaxTxOutSigningTransactionPeriod(signingPeriod)
	}
	return signingPeriod
}

// SigningTransactionPeriod returns the same per-item lifetime used by
// LackSigning. XMR and EVM token/aggregator outbounds need additional time for
// their sign, broadcast, and observation paths; all balance reservation paths
// must retain them for that entire interval.
func (m TxOutItem) SigningTransactionPeriod(signingPeriod int64) int64 {
	if m.Chain.Equals(common.XMRChain) || m.isEVMAggregator() || m.isEVMToken() {
		return MaxTxOutSigningTransactionPeriod(signingPeriod)
	}
	return signingPeriod
}

func (m TxOutItem) isEVMAggregator() bool {
	return m.Chain.IsEVM() && (m.Aggregator != "" ||
		m.AggregatorTargetAsset != "" ||
		(m.AggregatorTargetLimit != nil && !m.AggregatorTargetLimit.IsZero()))
}

func (m TxOutItem) isEVMToken() bool {
	return m.Chain.IsEVM() && !m.isEVMAggregator() &&
		!m.Coin.Asset.Equals(m.Chain.GetGasAsset())
}

// Valid check whether TxOutItem hold valid information
func (m TxOutItem) Valid() error {
	if m.Chain.IsEmpty() {
		return errors.New("chain cannot be empty")
	}
	if m.InHash.IsEmpty() {
		return errors.New("In Hash cannot be empty")
	}
	if m.ToAddress.IsEmpty() {
		return errors.New("To address cannot be empty")
	}
	if m.VaultPubKey.IsEmpty() {
		return errors.New("vault pubkey cannot be empty")
	}
	if m.GasRate == 0 {
		return errors.New("gas rate is zero")
	}
	if m.Chain.GetGasAsset().IsEmpty() {
		return errors.New("invalid base asset")
	}
	if err := m.Coin.Valid(); err != nil {
		return err
	}
	if err := m.MaxGas.Valid(); err != nil {
		return err
	}

	return nil
}

// Equals compare two tx out item
func (m TxOutItem) Equals(toi2 TxOutItem) bool {
	if !m.Chain.Equals(toi2.Chain) {
		return false
	}
	if !m.ToAddress.Equals(toi2.ToAddress) {
		return false
	}
	if !m.VaultPubKey.Equals(toi2.VaultPubKey) {
		return false
	}
	if !m.Coin.Equals(toi2.Coin) {
		return false
	}
	if !m.InHash.Equals(toi2.InHash) {
		return false
	}
	if m.Memo != toi2.Memo {
		return false
	}
	if m.GasRate != toi2.GasRate {
		return false
	}
	return true
}

// String implement stringer interface
func (m TxOutItem) String() string {
	sb := strings.Builder{}
	sb.WriteString("To Address:" + m.ToAddress.String())
	sb.WriteString("Asset:" + m.Coin.Asset.String())
	sb.WriteString("Amount:" + m.Coin.Amount.String())
	sb.WriteString("Memo:" + m.Memo)
	sb.WriteString("GasRate:" + strconv.FormatInt(m.GasRate, 10))
	return sb.String()
}

func (toi TxOutItem) GetModuleName() string {
	// toi.ModuleName is frequently "", assumed to be AsgardName by default.
	if toi.ModuleName == "" {
		return AsgardName
	}
	return toi.ModuleName
}

func (toi TxOutItem) GetMemo() string {
	if toi.OriginalMemo != "" {
		return toi.OriginalMemo
	}
	return toi.Memo
}

// Hash returns a sha256 hash that uniquely represents the TxOutItem.
// This matches bifrost/thorclient/types/tx_out.go TxOutItem.Hash() to ensure
// THORNode and Bifrost use the same deterministic ordering when processing outbounds.
func (toi TxOutItem) Hash() string {
	// Bifrost uses Coins (slice) which formats as "<amount> <asset>" for single coin.
	// THORNode uses Coin (singular) which has the same String() format.
	str := fmt.Sprintf("%s|%s|%s|%s|%s|%s", toi.Chain, toi.ToAddress, toi.VaultPubKey, toi.Coin, toi.Memo, toi.InHash)
	return fmt.Sprintf("%X", sha256.Sum256([]byte(str)))
}

// NewTxOut creates a new TxOut.
func NewTxOut(height int64) *TxOut {
	return &TxOut{
		Height:  height,
		TxArray: make([]TxOutItem, 0),
	}
}

// IsEmpty to determinate whether there are txitm in this TxOut
func (m *TxOut) IsEmpty() bool {
	return len(m.TxArray) == 0
}

// Valid check every item in it's internal txarray, return an error if it is not valid
func (m *TxOut) Valid() error {
	for _, tx := range m.TxArray {
		if err := tx.Valid(); err != nil {
			return err
		}
	}
	return nil
}

// IsMigrateMemoForHeight reports whether memo is a MIGRATE for exactly this
// height: the item a retiring vault's PendingTxBlockHeights entry refers to.
// Other txouts at the same height are not that migrate.
func IsMigrateMemoForHeight(memo string, height int64) bool {
	base, _, _ := strings.Cut(memo, "|")
	parts := strings.SplitN(base, ":", 3)
	if len(parts) < 2 || !strings.EqualFold(parts[0], "migrate") {
		return false
	}
	memoHeight, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && memoHeight == height
}

// MigrateKeepsBaseWindow reports chains whose MIGRATE bifrost signs only within
// the ordinary per-item signing period, not the extended MIGRATE window.
//   - TRON: a transaction expires a fixed time after its item's THORChain
//     block, so a TRON MIGRATE cannot land later.
//   - SOL: the durable-nonce gate learns of a vault's earlier outbound from the
//     outbound queue, which lists an item only within that period. A durable
//     MIGRATE signed later would be invisible to a later outbound from the same
//     vault, which could then sign with the same nonce. A recent-blockhash
//     MIGRATE expires with its blockhash anyway.
//
// Solvency's pending-migrate extension uses the same list, so it does not net
// out such a migrate past that period; the ordinary rolling scan still nets it
// for its own (Mimir-adjusted) period. ZEC is not listed: its expiry counts ZEC
// blocks, and the ZEC client refuses an expired item before signing
// (ErrTxExpired), so the signer bounds it already.
func MigrateKeepsBaseWindow(chain common.Chain) bool {
	return chain.Equals(common.TRONChain) || chain.Equals(common.SOLChain)
}

// PendingMigrateLapsed reports whether a retiring vault's pending MIGRATE
// marker, ageRef reference blocks old, has stopped counting as pending, given
// the migrate lifetime (lifetimeRef) and FundMigrationInterval
// (refMigrateInterval), both in reference blocks. refMigrateInterval is read
// only for a marker past the lifetime, so the common case costs no Mimir read.
//
// While migration rounds run, a marker counts until migrateFunds marks its
// migrate stale and removes it. migrateFunds does that only in the block in
// which the round replaces the migrate (a scheduled reissue, a dust burn, or an
// emptied vault), and not while the chain is solvency-halted. So a migrate that
// may have left the wallet unobserved is never left uncounted before its
// reissue is pending: a late spend at the mark cannot halt the chain through a
// gap with nothing to net, and a halt already in place can still net it at its
// cutoff. Without migration rounds nothing marks a migrate, so its marker
// lapses at the lifetime, as before.
//
// GetPendingOutbounds, the solvency check and the asset_backing invariant all
// apply this rule, so they agree on which migrates are pending. The solvency
// check also stops netting a TRON or SOL migrate after its base window
// (MigrateKeepsBaseWindow); the others keep counting it.
func PendingMigrateLapsed(ageRef, lifetimeRef int64, refMigrateInterval func() int64) bool {
	return ageRef > lifetimeRef && refMigrateInterval() <= 0
}
