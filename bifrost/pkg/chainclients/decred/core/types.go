package core

import (
	"fmt"
	"math"
	"strings"

	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrutil/v4"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/wire"

	"gitlab.com/thorchain/thornode/v3/common"
)

const (
	// DefaultMinRelayFeeAtomsPerKB is pinned daemon-independently at dcrd's
	// canonical DefaultMinRelayTxFee (10,000 atoms / 1,000 bytes = 10 atoms/byte).
	// Divisor is strictly 1,000 (never 1,024).
	DefaultMinRelayFeeAtomsPerKB int64 = 10_000

	// DefaultMinSatsPerByte and DefaultMaxSatsPerByte clamp posted network fee rates.
	DefaultMinSatsPerByte uint64 = 10
	DefaultMaxSatsPerByte uint64 = 500

	// DefaultMinConfirmations is the extra voted-block confirmation floor on top of
	// the mandatory 1-block PoS vote approval (1 => 2 PoS approvals / 3 raw blocks).
	DefaultMinConfirmations int64 = 1

	// EstimateAverageTxSize is posted with MsgNetworkFee so THORChain computes
	// MaxGas = (3/2) * 1500 * feeRate. At 10 atoms/B, MaxGas = 22,500 atoms,
	// covering a full 10-input (~2,005-byte) P2PKH outbound above dcrd's relay floor.
	EstimateAverageTxSize uint64 = 1500

	// MaxUTXOsToSpend is the default consolidation / spend target per outbound tx.
	MaxUTXOsToSpend = 10

	// DustThresholdAtoms matches common.DCRChain.DustThreshold() (0.0001 DCR),
	// safely above dcrd's consensus/mempool dust floor (6,030 P2PKH / 5,970 P2SH).
	DustThresholdAtoms uint64 = 10_000

	// MaxMemoBytes matches common.DCRChain.MaxMemoLength (250 bytes: THORChain constants.MaxMemoSize inside
	// OP_PUSHDATA1 inside dcrd's 256-byte MaxDataCarrierSizeV0).
	MaxMemoBytes = 250

	// Exact wire.MsgTx (TxSerializeFull) upper-bound byte sizes (no SegWit discount).
	TxOverheadSize  int64 = 15
	P2PKHInputSize  int64 = 166
	P2PKHOutputSize int64 = 36
	P2SHOutputSize  int64 = 34

	// VoteBitsApprovedMask is bit 0 of Decred's BlockHeader.VoteBits. When clear,
	// stakeholders disapproved the regular transaction tree of the parent block.
	VoteBitsApprovedMask uint16 = 0x0001

	// MinSpendableConfirmations enforces that unvoted tip UTXOs (confirmations == 1)
	// are NEVER selected for spending or counted in vault solvency until approved by
	// the subsequent PoS-voted block (confirmations >= 2).
	MinSpendableConfirmations int64 = 2

	// StandardScriptVerifyFlags matches dcrd's standard mempool script verification
	// flags (strict DER, Low-S, and NULLFAIL are unconditional in dcrd/txscript/v4).
	StandardScriptVerifyFlags = txscript.ScriptDiscourageUpgradableNops |
		txscript.ScriptVerifyCleanStack |
		txscript.ScriptVerifyCheckLockTimeVerify |
		txscript.ScriptVerifyCheckSequenceVerify |
		txscript.ScriptVerifySigPushOnly

	// Metric names matching THORChain's observer/signer convention.
	MetricMemoNonPrintable      = "memo_non_printable"
	MetricInvalidScriptVersion  = "invalid_script_version"
	MetricKeysignPartyNotFormed = "keysign_party_not_formed"
)

// TxCheckStatus represents the result of verifying an observed Decred
// transaction against live chain consensus and PoS VoteBits approval.
type TxCheckStatus int

const (
	// TxStatusUnknown indicates the check was inconclusive or the transaction
	// has not yet reached required approved confirmations.
	TxStatusUnknown TxCheckStatus = iota
	// TxStatusConfirmed indicates the transaction is in a PoS-approved canonical
	// block with sufficient confirmations.
	TxStatusConfirmed
	// TxStatusErrata indicates the transaction was orphaned, disapproved by PoS
	// VoteBits, or re-mined at a different height than observed.
	TxStatusErrata
)

// TxPresence classifies a previously broadcast outbound for signer-cache
// recovery verification under SkipSignerCacheDCR.
type TxPresence int

const (
	// TxPresenceAmbiguous indicates RPC/header verification could not establish
	// absence; callers must fail closed and respect the signer cache.
	TxPresenceAmbiguous TxPresence = iota
	// TxPresenceFound indicates the transaction is live in mempool, in the
	// unvoted tip block, or in a PoS-approved canonical block.
	TxPresenceFound
	// TxPresenceNotFound indicates the transaction is absent, orphaned, or only
	// resides in a stakeholder-disapproved block (VoteBits & 0x0001 == 0).
	TxPresenceNotFound
)

// ChainParams returns the Decred network parameters corresponding to a THORChain network.
func ChainParams(net common.ChainNetwork) *chaincfg.Params {
	switch net {
	case common.MockNet:
		return chaincfg.RegNetParams()
	case common.TestNet:
		return chaincfg.TestNet3Params()
	case common.MainNet, common.StageNet, common.ChainNet:
		return chaincfg.MainNetParams()
	default:
		return chaincfg.MainNetParams()
	}
}

// AtomsFromDCR converts a DCR float64 RPC amount into exact integer atoms.
func AtomsFromDCR(v float64) (int64, error) {
	amt, err := dcrutil.NewAmount(v)
	if err != nil {
		return 0, err
	}
	if amt < 0 {
		return 0, fmt.Errorf("negative DCR amount: %f", v)
	}
	return int64(amt), nil
}

// DCRFromAtoms converts integer atoms to a float64 DCR value.
func DCRFromAtoms(atoms int64) float64 {
	return dcrutil.Amount(atoms).ToCoin()
}

// OutPoint uniquely identifies a Decred transaction output in TxTreeRegular.
type OutPoint struct {
	TxID string
	Vout uint32
}

// Key returns the canonical lowercase "<txid>:<vout>" representation.
func (o OutPoint) Key() string {
	return fmt.Sprintf("%s:%d", strings.ToLower(o.TxID), o.Vout)
}

// UTXO represents a spendable or tracked version-0 Decred regular-tree UTXO.
type UTXO struct {
	TxID          string `json:"txid"`
	Vout          uint32 `json:"vout"`
	Tree          int8   `json:"tree"`
	Address       string `json:"address"`
	Value         int64  `json:"value"`
	ScriptPubKey  []byte `json:"script_pub_key"`
	ScriptVersion uint16 `json:"script_version"`
	Height        int64  `json:"height"`
	Confirmations int64  `json:"confirmations"`
	IsSelf        bool   `json:"is_self"`
}

// BlockMeta tracks the voting-block hash and observed transactions for height.
//
// In Decred's approval-bound scanner, BlockMeta[h] stores:
//   - Height:       h (the voted block B[h])
//   - PreviousHash: hash(B[h])
//   - BlockHash:    hash(B[h+1]) (the voting block V whose VoteBits approved B[h])
//
// Storing hash(B[h+1]) as BlockHash guarantees that replacing B[h+1] with a
// disapproving B[h+1]' (even while B[h] stays on the main chain!) produces a
// hash mismatch when scanning h+1 and triggers automatic reorg/errata recovery.
type BlockMeta struct {
	Height               int64    `json:"height"`
	PreviousHash         string   `json:"previous_hash"`
	BlockHash            string   `json:"block_hash"`
	SelfTransactions     []string `json:"self_transactions,omitempty"`
	CustomerTransactions []string `json:"customer_transactions,omitempty"`
}

// AddSelfTransaction records a vault-originated txid in the block meta.
func (b *BlockMeta) AddSelfTransaction(txid string) {
	b.SelfTransactions = appendUniqueFold(b.SelfTransactions, txid)
}

// AddCustomerTransaction records a customer inbound txid in the block meta.
func (b *BlockMeta) AddCustomerTransaction(txid string) {
	for _, s := range b.SelfTransactions {
		if strings.EqualFold(s, txid) {
			return
		}
	}
	b.CustomerTransactions = appendUniqueFold(b.CustomerTransactions, txid)
}

// TransactionHashExists reports whether txid is recorded in either list.
func (b *BlockMeta) TransactionHashExists(txid string) bool {
	for _, s := range b.CustomerTransactions {
		if strings.EqualFold(s, txid) {
			return true
		}
	}
	for _, s := range b.SelfTransactions {
		if strings.EqualFold(s, txid) {
			return true
		}
	}
	return false
}

func appendUniqueFold(slice []string, item string) []string {
	for _, s := range slice {
		if strings.EqualFold(s, item) {
			return slice
		}
	}
	return append(slice, item)
}

// TxBlock records the height and block hash where an observed transaction was
// last seen by the scanner.
type TxBlock struct {
	Height     int64  `json:"height"`
	BlockHash  string `json:"block_hash"`
	RecordedAt int64  `json:"recorded_at"`
}

// ObservedTx is the chain-agnostic representation of a THORChain inbound or outbound
// observation extracted from an approved Decred regular-tree transaction.
type ObservedTx struct {
	BlockHeight int64        `json:"block_height"`
	Tx          string       `json:"tx"`
	Sender      string       `json:"sender"`
	To          string       `json:"to"`
	Coins       common.Coins `json:"coins"`
	Memo        string       `json:"memo"`
	Gas         common.Gas   `json:"gas"`
}

// ErrataTx signals that a previously observed transaction was invalidated by a
// PoW reorg or PoS VoteBits disapproval.
type ErrataTx struct {
	TxID  string
	Chain common.Chain
}

// BlockScanResult holds all outputs produced by scanning a single approved height.
type BlockScanResult struct {
	Height        int64
	BlockHash     string
	VotingHash    string
	Approved      bool
	ObservedTxs   []ObservedTx
	RescannedTxs  []ObservedTx
	ErrataTxs     []ErrataTx
	ReorgDetected bool
	MarketFeeRate uint64 // atoms per byte from non-vault regular txs (0 if none)
}

// VaultResolver provides the active/retiring vault address set for scanning.
type VaultResolver interface {
	IsVaultAddress(addr string) bool
	VaultAddresses() []string
}

// MetricCallback receives observer/signer error metric labels.
type MetricCallback func(name string)

// Signer abstracts ECDSA secp256k1 signing (TSS or node private key).
// SignECDSA must return a 64-byte raw (R || S) signature; Low-S normalization,
// ecdsa.Verify, BIP-66 DER encoding, and txscript.NewEngine verification are
// enforced unconditionally by core.SignAndVerifyTx.
type Signer interface {
	SignECDSA(sigHash []byte) ([]byte, error)
	CompressedPubKey() ([]byte, error)
}

// TxBuildRequest specifies the parameters to construct an unsigned Decred outbound
// or consolidation transaction.
type TxBuildRequest struct {
	FromVaultAddress string
	ToAddress        string
	AmountAtoms      uint64
	Memo             string
	GasRateAtomsPerB uint64
	MaxGasAtoms      uint64
	MaxUTXOsToSpend  int
	UTXOs            []UTXO
	Params           *chaincfg.Params
	IsConsolidate    bool
}

// UnsignedTx holds a constructed Decred wire.MsgTx and its selected input metadata.
type UnsignedTx struct {
	MsgTx           *wire.MsgTx
	SelectedUTXOs   []UTXO
	TotalInputAtoms uint64
	PaymentAtoms    uint64
	ChangeAtoms     uint64
	FeeAtoms        uint64
	EstimatedSize   int64
	VaultScript     []byte
}

// SignedTx holds the fully signed, txscript-verified Decred transaction bytes.
type SignedTx struct {
	RawBytes      []byte
	TxID          string
	FeeAtoms      uint64
	SizeBytes     int
	ChangeAtoms   uint64
	PaymentAtoms  uint64
	SelectedUTXOs []UTXO
	MsgTx         *wire.MsgTx
}

func safeUint64FromInt64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func safeInt64FromUint64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
