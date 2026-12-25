package core

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/decred/dcrd/chaincfg/chainhash"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"github.com/decred/dcrd/txscript/v4/stdscript"
	"github.com/decred/dcrd/wire"
	"github.com/hashicorp/go-multierror"
)

// TxBuildMode classifies special THORChain outbound fee-accounting rules.
type TxBuildMode uint8

const (
	// TxModeOutbound is a standard customer outbound or refund.
	TxModeOutbound TxBuildMode = iota
	// TxModeMigrate sweeps any unused MaxGas gap into the destination vault.
	TxModeMigrate
	// TxModeConsolidate deducts gas directly from the self-payment amount.
	TxModeConsolidate
)

func varIntSerializeSize(val uint64) int64 {
	switch {
	case val < 0xfd:
		return 1
	case val <= math.MaxUint16:
		return 3
	case val <= math.MaxUint32:
		return 5
	default:
		return 9
	}
}

// IsDustOutput implements dcrd's exact mempool dust policy
// (dcrd/internal/mempool/policy.go:isDust):
//
//	txOutSize = 8 (value) + 2 (script version) + varint(scriptLen) + scriptLen
//	isDust    <=> (value * 1000) / (3 * (txOutSize + 165)) < minRelayFeePerKB
//
// At 10,000 atoms / 1,000 B: P2PKH (25B) dust = 6,030 atoms; P2SH (23B) dust = 5,970 atoms.
func IsDustOutput(value int64, scriptLen int, minRelayFeePerKB int64) bool {
	if value <= 0 {
		return true
	}
	if minRelayFeePerKB <= 0 {
		return false
	}
	txOutSize := int64(8+2) + varIntSerializeSize(uint64(scriptLen)) + int64(scriptLen)
	totalSize := txOutSize + 165
	if value > math.MaxInt64/1000 {
		return false
	}
	return (value*1000)/(3*totalSize) < minRelayFeePerKB
}

// EstimateTxSize returns the exact upper-bound serialized size (in bytes,
// wire.TxSerializeFull) of a Decred P2PKH transaction with the given inputs,
// destination script length, optional OP_RETURN memo, and optional P2PKH change.
func EstimateTxSize(numInputs int, destScriptLen int, memo string, includeChange bool) int64 {
	if numInputs < 0 {
		numInputs = 0
	}
	numOutputs := 1
	if includeChange {
		numOutputs++
	}
	var memoOutSize int64
	if len(memo) > 0 {
		numOutputs++
		if script, err := stdscript.ProvablyPruneableScriptV0([]byte(memo)); err == nil {
			memoOutSize = 10 + varIntSerializeSize(uint64(len(script))) + int64(len(script))
		} else {
			// Fallback conservative estimate when caller passes an over-length memo.
			memoOutSize = 10 + 3 + 1 + 2 + int64(len(memo))
		}
	}

	// wire.TxSerializeFull overhead:
	// version (4) + varint(in) + varint(out) + locktime (4) + expiry (4) + varint(witness_in)
	base := int64(12) + 2*varIntSerializeSize(uint64(numInputs)) + varIntSerializeSize(uint64(numOutputs))
	destOutSize := int64(10) + varIntSerializeSize(uint64(destScriptLen)) + int64(destScriptLen)
	var changeOutSize int64
	if includeChange {
		changeOutSize = P2PKHOutputSize
	}
	return base + int64(numInputs)*P2PKHInputSize + destOutSize + changeOutSize + memoOutSize
}

// RelayFeeAtoms returns ceil(txSize * minRelayFeePerKB / 1000).
// Divisor is strictly 1,000 per dcrd consensus/mempool policy.
func RelayFeeAtoms(txSize int64, minRelayFeePerKB int64) uint64 {
	if txSize <= 0 || minRelayFeePerKB <= 0 {
		return 0
	}
	num := uint64(txSize) * uint64(minRelayFeePerKB)
	return (num + 999) / 1000
}

// MaxInputsForGas returns the maximum number of P2PKH inputs an outbound with
// destScriptLen and memo can include while staying within maxGasAtoms at dcrd's
// fixed minimum relay fee (10,000 atoms / 1,000 B). Returns (0, false) when
// maxGasAtoms is 0 (no cap).
func MaxInputsForGas(maxGasAtoms uint64, destScriptLen int, memo string) (int, bool) {
	if maxGasAtoms == 0 {
		return 0, false
	}
	relayRate := uint64(DefaultMinRelayFeeAtomsPerKB)
	if maxGasAtoms > math.MaxUint64/1000 {
		return 0, false
	}
	maxSize := maxGasAtoms * 1000 / relayRate
	base := uint64(EstimateTxSize(0, destScriptLen, memo, true))
	if maxSize < base+uint64(P2PKHInputSize) {
		return 0, true
	}
	n := (maxSize - base) / uint64(P2PKHInputSize)
	if n > math.MaxInt32 {
		return 0, false
	}
	return int(n), true
}

// SelectUTXOs deterministically selects spendable version-0 PoS-approved
// (Confirmations >= 2) UTXOs oldest-first, matching THORChain's BCH consolidation
// and largest-UTXO fallback rules so every Bifrost node produces the exact
// same unsigned transaction for TSS signing.
func SelectUTXOs(candidates []UTXO, targetAmount uint64, maxUTXOsToSpend int, maxInputs int, minDust uint64) []UTXO {
	if maxUTXOsToSpend <= 0 {
		maxUTXOsToSpend = MaxUTXOsToSpend
	}
	spendable := make([]UTXO, 0, len(candidates))
	for _, u := range candidates {
		if u.ScriptVersion != 0 || u.Tree != wire.TxTreeRegular || u.Value <= 0 {
			continue
		}
		if u.Confirmations < MinSpendableConfirmations {
			// Unvoted tip UTXOs (confirmations == 1) are never spent.
			continue
		}
		if uint64(u.Value) < minDust && !u.IsSelf {
			continue
		}
		if !stdscript.IsPubKeyHashScriptV0(u.ScriptPubKey) {
			continue
		}
		spendable = append(spendable, u)
	}

	// Deterministic oldest-first ordering: highest confirmations first, then lowest
	// creation height, then lexicographical txid, then ascending vout.
	sort.SliceStable(spendable, func(i, j int) bool {
		if spendable[i].Confirmations != spendable[j].Confirmations {
			return spendable[i].Confirmations > spendable[j].Confirmations
		}
		if spendable[i].Height != spendable[j].Height {
			return spendable[i].Height < spendable[j].Height
		}
		if spendable[i].TxID != spendable[j].TxID {
			return spendable[i].TxID < spendable[j].TxID
		}
		return spendable[i].Vout < spendable[j].Vout
	})

	pick := func(order []int) ([]UTXO, uint64) {
		picked := make([]UTXO, 0, len(order))
		var total uint64
		for _, idx := range order {
			u := spendable[idx]
			picked = append(picked, u)
			total += uint64(u.Value)
			if maxInputs > 0 && len(picked) >= maxInputs {
				break
			}
			if len(picked) >= maxUTXOsToSpend && total >= targetAmount {
				break
			}
		}
		return picked, total
	}

	order := make([]int, len(spendable))
	for i := range order {
		order[i] = i
	}
	result, total := pick(order)

	// Largest-UTXO fallback (mirrors THORChain BCH signer.go:186): when oldest UTXOs
	// within maxInputs cannot cover targetAmount, switch to largest-first while
	// preserving oldest-first tie breaking so all nodes remain deterministic.
	if maxInputs > 0 && len(result) >= maxInputs && total < targetAmount {
		sort.SliceStable(order, func(i, j int) bool {
			return spendable[order[i]].Value > spendable[order[j]].Value
		})
		result, _ = pick(order)
	}
	return result
}

// DecodePayScriptV0 decodes a canonical version-0 Decred P2PKH or P2SH address
// for params and returns its version-0 scriptPubKey.
func DecodePayScriptV0(address string, params *chaincfg.Params, requireP2PKH bool) ([]byte, error) {
	if params == nil {
		return nil, errors.New("chain params are required")
	}
	decoded, err := stdaddr.DecodeAddress(address, params)
	if err != nil {
		return nil, fmt.Errorf("invalid decred address %q: %w", address, err)
	}
	if decoded.String() != address {
		return nil, fmt.Errorf("non-canonical decred address %q", address)
	}
	switch addr := decoded.(type) {
	case *stdaddr.AddressPubKeyHashEcdsaSecp256k1V0:
		ver, script := addr.PaymentScript()
		if ver != 0 {
			return nil, fmt.Errorf("unsupported script version %d for address %q", ver, address)
		}
		return script, nil
	case *stdaddr.AddressScriptHashV0:
		if requireP2PKH {
			return nil, fmt.Errorf("vault address %q must be P2PKH ECDSA secp256k1", address)
		}
		ver, script := addr.PaymentScript()
		if ver != 0 {
			return nil, fmt.Errorf("unsupported script version %d for address %q", ver, address)
		}
		return script, nil
	default:
		return nil, fmt.Errorf("unsupported decred address type %T for %q", decoded, address)
	}
}

// ValidatePrintableASCII enforces the same printable ASCII range (0x20..0x7e)
// accepted by ExtractMemo so outbound transactions cannot carry memos that
// Decred's scanner would reject as non-printable.
func ValidatePrintableASCII(memo string) error {
	for i := 0; i < len(memo); i++ {
		if memo[i] < 0x20 || memo[i] > 0x7e {
			return fmt.Errorf("memo contains non-printable ASCII byte 0x%02x at offset %d", memo[i], i)
		}
	}
	return nil
}

// BuildUnsignedTx constructs a deterministic unsigned Decred wire.MsgTx
// (Version=1, Expiry=0, TxTreeRegular) with strict fee, dust, MaxGas, and
// 250-byte OP_RETURN enforcement.
func BuildUnsignedTx(req TxBuildRequest, mode TxBuildMode) (*UnsignedTx, error) {
	if req.Params == nil {
		return nil, errors.New("chain params are required")
	}
	if len([]byte(req.Memo)) > MaxMemoBytes {
		return nil, fmt.Errorf("memo length %d exceeds Decred maximum %d bytes", len([]byte(req.Memo)), MaxMemoBytes)
	}
	if err := ValidatePrintableASCII(req.Memo); err != nil {
		return nil, err
	}
	vaultScript, err := DecodePayScriptV0(req.FromVaultAddress, req.Params, true)
	if err != nil {
		return nil, fmt.Errorf("invalid vault address: %w", err)
	}

	toAddr := req.ToAddress
	if mode == TxModeConsolidate || req.IsConsolidate {
		mode = TxModeConsolidate
		toAddr = req.FromVaultAddress
	}
	destScript, err := DecodePayScriptV0(toAddr, req.Params, false)
	if err != nil {
		return nil, fmt.Errorf("invalid destination address: %w", err)
	}

	var nullDataScript []byte
	if len(req.Memo) > 0 {
		nullDataScript, err = stdscript.ProvablyPruneableScriptV0([]byte(req.Memo))
		if err != nil {
			return nil, fmt.Errorf("fail to build OP_RETURN script: %w", err)
		}
	}

	gasRate := req.GasRateAtomsPerB
	if gasRate < DefaultMinSatsPerByte {
		gasRate = DefaultMinSatsPerByte
	}
	if gasRate > DefaultMaxSatsPerByte {
		gasRate = DefaultMaxSatsPerByte
	}

	maxInputs, capped := MaxInputsForGas(req.MaxGasAtoms, len(destScript), req.Memo)
	if capped && maxInputs == 0 {
		return nil, fmt.Errorf("max gas %d atoms is below minimum relay fee for even 1 input", req.MaxGasAtoms)
	}
	if mode == TxModeConsolidate && maxInputs == 0 {
		limit := req.MaxUTXOsToSpend
		if limit <= 0 {
			limit = MaxUTXOsToSpend
		}
		maxInputs = limit
	}

	targetAmt := req.AmountAtoms
	if mode != TxModeConsolidate {
		if req.MaxGasAtoms > 0 {
			targetAmt += req.MaxGasAtoms
		} else {
			est1 := EstimateTxSize(1, len(destScript), req.Memo, true)
			targetAmt += uint64(est1) * gasRate
		}
	}

	selected := SelectUTXOs(req.UTXOs, targetAmt, req.MaxUTXOsToSpend, maxInputs, DustThresholdAtoms)
	if len(selected) == 0 {
		return nil, errors.New("no spendable PoS-approved vault UTXOs available")
	}

	var totalIn uint64
	for _, u := range selected {
		totalIn += uint64(u.Value)
	}

	includeChange := mode != TxModeConsolidate
	estSize := EstimateTxSize(len(selected), len(destScript), req.Memo, includeChange)
	feeAtoms := uint64(estSize) * gasRate

	minRelayFee := RelayFeeAtoms(estSize, DefaultMinRelayFeeAtomsPerKB)
	if feeAtoms < minRelayFee {
		feeAtoms = minRelayFee
	}
	maxSafetyFee := uint64(estSize) * DefaultMaxSatsPerByte
	if feeAtoms > maxSafetyFee {
		feeAtoms = maxSafetyFee
	}

	paymentAtoms := req.AmountAtoms
	if req.MaxGasAtoms > 0 {
		if feeAtoms > req.MaxGasAtoms {
			if minRelayFee > req.MaxGasAtoms {
				return nil, fmt.Errorf("minimum relay fee %d exceeds MaxGas %d for %d-byte tx", minRelayFee, req.MaxGasAtoms, estSize)
			}
			feeAtoms = req.MaxGasAtoms
		} else if mode == TxModeMigrate {
			// Sweep unused MaxGas gap into destination vault (mirrors THORChain BCH signer).
			paymentAtoms += req.MaxGasAtoms - feeAtoms
		}
	} else if mode == TxModeConsolidate {
		if paymentAtoms == 0 || paymentAtoms > totalIn {
			paymentAtoms = totalIn
		}
		if paymentAtoms <= feeAtoms {
			return nil, fmt.Errorf("consolidation amount %d does not cover fee %d", paymentAtoms, feeAtoms)
		}
		paymentAtoms -= feeAtoms
	}

	if paymentAtoms == 0 || paymentAtoms > math.MaxInt64 {
		return nil, fmt.Errorf("invalid payment amount %d atoms", paymentAtoms)
	}
	if IsDustOutput(int64(paymentAtoms), len(destScript), DefaultMinRelayFeeAtomsPerKB) {
		return nil, fmt.Errorf("payment amount %d atoms is below Decred dust floor", paymentAtoms)
	}
	if totalIn < paymentAtoms+feeAtoms {
		return nil, fmt.Errorf("insufficient vault funds: selected %d atoms < payment %d + fee %d", totalIn, paymentAtoms, feeAtoms)
	}

	changeAtoms := totalIn - paymentAtoms - feeAtoms
	if mode == TxModeConsolidate {
		// All remaining funds stay in the single self-output.
		paymentAtoms = totalIn - feeAtoms
		changeAtoms = 0
	} else if changeAtoms > 0 && changeAtoms < DustThresholdAtoms {
		// Drop sub-dust change into the miner fee so dcrd never rejects as dust.
		feeAtoms += changeAtoms
		changeAtoms = 0
	}

	msgTx := wire.NewMsgTx()
	msgTx.SerType = wire.TxSerializeFull
	msgTx.Version = 1
	msgTx.LockTime = 0
	msgTx.Expiry = wire.NoExpiryValue

	for _, u := range selected {
		txHash, err := chainhash.NewHashFromStr(u.TxID)
		if err != nil {
			return nil, fmt.Errorf("invalid utxo txid %q: %w", u.TxID, err)
		}
		outPoint := wire.NewOutPoint(txHash, u.Vout, wire.TxTreeRegular)
		txIn := wire.NewTxIn(outPoint, u.Value, nil)
		txIn.Sequence = wire.MaxTxInSequenceNum
		txIn.BlockHeight = wire.NullBlockHeight
		txIn.BlockIndex = wire.NullBlockIndex
		msgTx.AddTxIn(txIn)
	}

	// Output 0: destination payment (version 0).
	msgTx.AddTxOut(&wire.TxOut{
		Value:    int64(paymentAtoms),
		Version:  0,
		PkScript: destScript,
	})

	// Output 1 (optional): change back to vault (version 0).
	if changeAtoms > 0 {
		msgTx.AddTxOut(&wire.TxOut{
			Value:    int64(changeAtoms),
			Version:  0,
			PkScript: vaultScript,
		})
	}

	// Final output (optional): OP_RETURN memo (version 0, value 0).
	if len(nullDataScript) > 0 {
		msgTx.AddTxOut(&wire.TxOut{
			Value:    0,
			Version:  0,
			PkScript: nullDataScript,
		})
	}

	return &UnsignedTx{
		MsgTx:           msgTx,
		SelectedUTXOs:   selected,
		TotalInputAtoms: totalIn,
		PaymentAtoms:    paymentAtoms,
		ChangeAtoms:     changeAtoms,
		FeeAtoms:        feeAtoms,
		EstimatedSize:   estSize,
		VaultScript:     vaultScript,
	}, nil
}

// NormalizeAndVerifyECDSASig parses a raw 64-byte (R || S) ECDSA signature,
// enforces canonical Low-S (secp256k1 half-order negation, consensus-mandatory in
// dcrd), verifies against (sigHash, pubKey), and returns canonical BIP-66 DER bytes.
func NormalizeAndVerifyECDSASig(rawSig []byte, sigHash []byte, pubKey *secp256k1.PublicKey) ([]byte, error) {
	if len(rawSig) != 64 {
		return nil, fmt.Errorf("unexpected ECDSA signature length %d (want 64)", len(rawSig))
	}
	if len(sigHash) != 32 {
		return nil, fmt.Errorf("unexpected sighash length %d (want 32)", len(sigHash))
	}
	if pubKey == nil {
		return nil, errors.New("public key is nil")
	}

	var rScalar, sScalar secp256k1.ModNScalar
	if overflow := rScalar.SetByteSlice(rawSig[:32]); overflow || rScalar.IsZero() {
		return nil, errors.New("invalid ECDSA signature R scalar (zero or >= N)")
	}
	if overflow := sScalar.SetByteSlice(rawSig[32:]); overflow || sScalar.IsZero() {
		return nil, errors.New("invalid ECDSA signature S scalar (zero or >= N)")
	}

	// Consensus-mandatory Low-S normalization (dcrd rejects High-S with ErrSigHighS).
	if sScalar.IsOverHalfOrder() {
		sScalar.Negate()
	}

	sig := ecdsa.NewSignature(&rScalar, &sScalar)
	if !sig.Verify(sigHash, pubKey) {
		return nil, errors.New("ECDSA signature verification failed against vault public key")
	}
	return sig.Serialize(), nil
}

// SignAndVerifyTx signs every input of unsigned in parallel using signer,
// enforces Low-S normalization, verifies each signature against pubKey,
// executes dcrd's txscript.NewEngine across every input (catching strict DER,
// Low-S, NULLFAIL, and clean-stack violations), and serializes TxSerializeFull.
func SignAndVerifyTx(unsigned *UnsignedTx, signer Signer) (*SignedTx, error) {
	if unsigned == nil || unsigned.MsgTx == nil {
		return nil, errors.New("unsigned transaction is nil")
	}
	if signer == nil {
		return nil, errors.New("signer is nil")
	}
	if len(unsigned.MsgTx.TxIn) != len(unsigned.SelectedUTXOs) {
		return nil, fmt.Errorf("input count mismatch: tx has %d, utxos has %d", len(unsigned.MsgTx.TxIn), len(unsigned.SelectedUTXOs))
	}

	compPubKey, err := signer.CompressedPubKey()
	if err != nil {
		return nil, fmt.Errorf("fail to get signer compressed pubkey: %w", err)
	}
	if len(compPubKey) != 33 {
		return nil, fmt.Errorf("expected 33-byte compressed pubkey, got %d bytes", len(compPubKey))
	}
	dcrPubKey, err := secp256k1.ParsePubKey(compPubKey)
	if err != nil {
		return nil, fmt.Errorf("fail to parse secp256k1 pubkey: %w", err)
	}

	// Verify that signer's pubkey matches the vault's BLAKE-256 P2PKH scriptPubKey.
	expectedPKH := stdaddr.Hash160(compPubKey)
	if len(unsigned.VaultScript) > 0 {
		scriptHash := stdscript.ExtractPubKeyHashV0(unsigned.VaultScript)
		if !bytes.Equal(scriptHash, expectedPKH) {
			return nil, errors.New("signer public key does not match vault BLAKE-256 P2PKH script")
		}
	}

	msgTx := unsigned.MsgTx.Copy()
	msgTx.SerType = wire.TxSerializeFull
	prefixHash := msgTx.TxHash()

	n := len(msgTx.TxIn)
	sigScripts := make([][]byte, n)
	signErrs := make([]error, n)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			utxo := unsigned.SelectedUTXOs[idx]
			sigHash, err := txscript.CalcSignatureHash(
				utxo.ScriptPubKey,
				txscript.SigHashAll,
				msgTx,
				idx,
				&prefixHash,
			)
			if err != nil {
				signErrs[idx] = fmt.Errorf("input %d sighash: %w", idx, err)
				return
			}
			rawSig, err := signer.SignECDSA(sigHash)
			if err != nil {
				signErrs[idx] = fmt.Errorf("input %d sign: %w", idx, err)
				return
			}
			derSig, err := NormalizeAndVerifyECDSASig(rawSig, sigHash, dcrPubKey)
			if err != nil {
				signErrs[idx] = fmt.Errorf("input %d verify: %w", idx, err)
				return
			}
			sigWithType := append(append([]byte(nil), derSig...), byte(txscript.SigHashAll))
			sigScript, err := txscript.NewScriptBuilder().
				AddData(sigWithType).
				AddData(compPubKey).
				Script()
			if err != nil {
				signErrs[idx] = fmt.Errorf("input %d build sigScript: %w", idx, err)
				return
			}
			sigScripts[idx] = sigScript
		}(i)
	}
	wg.Wait()

	var merr *multierror.Error
	for _, sErr := range signErrs {
		if sErr != nil {
			merr = multierror.Append(merr, sErr)
		}
	}
	if merr != nil {
		return nil, merr
	}
	for i := 0; i < n; i++ {
		msgTx.TxIn[i].SignatureScript = sigScripts[i]
	}

	// Mandatory pre-broadcast txscript.NewEngine verification on every input.
	for i := 0; i < n; i++ {
		vm, err := txscript.NewEngine(
			unsigned.SelectedUTXOs[i].ScriptPubKey,
			msgTx,
			i,
			StandardScriptVerifyFlags,
			0,
			nil,
		)
		if err != nil {
			return nil, fmt.Errorf("input %d script engine init failed: %w", i, err)
		}
		if err := vm.Execute(); err != nil {
			return nil, fmt.Errorf("input %d script execution failed: %w", i, err)
		}
	}

	var buf bytes.Buffer
	if err := msgTx.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("fail to serialize signed decred tx: %w", err)
	}

	// Verify actual serialized size satisfies minimum relay fee.
	actualMinRelay := RelayFeeAtoms(int64(buf.Len()), DefaultMinRelayFeeAtomsPerKB)
	if unsigned.FeeAtoms < actualMinRelay {
		return nil, fmt.Errorf("signed tx size %d bytes requires min relay fee %d atoms, tx only pays %d atoms",
			buf.Len(), actualMinRelay, unsigned.FeeAtoms)
	}

	return &SignedTx{
		RawBytes:      buf.Bytes(),
		TxID:          msgTx.TxHash().String(),
		FeeAtoms:      unsigned.FeeAtoms,
		SizeBytes:     buf.Len(),
		ChangeAtoms:   unsigned.ChangeAtoms,
		PaymentAtoms:  unsigned.PaymentAtoms,
		SelectedUTXOs: unsigned.SelectedUTXOs,
		MsgTx:         msgTx,
	}, nil
}

// PrivateKeySigner signs Decred sighashes locally using an in-memory secp256k1
// private key (used for node-key signing and unit/regnet tests).
type PrivateKeySigner struct {
	PrivKey *secp256k1.PrivateKey
}

// SignECDSA produces a raw 64-byte (R || S) ECDSA signature for sigHash.
func (p *PrivateKeySigner) SignECDSA(sigHash []byte) ([]byte, error) {
	if p == nil || p.PrivKey == nil {
		return nil, errors.New("private key is nil")
	}
	compact := ecdsa.SignCompact(p.PrivKey, sigHash, true)
	if len(compact) != 65 {
		return nil, fmt.Errorf("unexpected compact signature length %d", len(compact))
	}
	return append([]byte(nil), compact[1:65]...), nil
}

// CompressedPubKey returns the 33-byte compressed secp256k1 public key.
func (p *PrivateKeySigner) CompressedPubKey() ([]byte, error) {
	if p == nil || p.PrivKey == nil {
		return nil, errors.New("private key is nil")
	}
	return p.PrivKey.PubKey().SerializeCompressed(), nil
}
