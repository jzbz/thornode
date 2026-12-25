package core

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/decred/dcrd/txscript/v4"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"github.com/decred/dcrd/wire"

	"gitlab.com/thorchain/thornode/v3/common"
)

func testKeyAndAddr(t *testing.T, seed byte, params *chaincfg.Params) (*secp256k1.PrivateKey, string, []byte) {
	t.Helper()
	var privBytes [32]byte
	for i := range privBytes {
		privBytes[i] = seed + byte(i)
	}
	priv := secp256k1.PrivKeyFromBytes(privBytes[:])
	pubAddr, err := stdaddr.NewAddressPubKeyEcdsaSecp256k1V0Raw(priv.PubKey().SerializeCompressed(), params)
	if err != nil {
		t.Fatalf("NewAddressPubKeyEcdsaSecp256k1V0Raw: %v", err)
	}
	pkhAddr := pubAddr.AddressPubKeyHash()
	_, script := pkhAddr.PaymentScript()
	return priv, pkhAddr.String(), script
}

func makeFakeTxID(b byte) string {
	var raw [32]byte
	for i := range raw {
		raw[i] = b
	}
	return hex.EncodeToString(raw[:])
}

func TestDustPolicyExactBoundaries(t *testing.T) {
	// P2PKH (25-byte script): 6,029 is dust, 6,030 is non-dust at 10,000 atoms/1,000B.
	if !IsDustOutput(6029, 25, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("expected 6029 atoms P2PKH to be dust")
	}
	if IsDustOutput(6030, 25, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("expected 6030 atoms P2PKH to be non-dust")
	}
	// P2SH (23-byte script): 5,969 is dust, 5,970 is non-dust.
	if !IsDustOutput(5969, 23, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("expected 5969 atoms P2SH to be dust")
	}
	if IsDustOutput(5970, 23, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("expected 5970 atoms P2SH to be non-dust")
	}
	if !IsDustOutput(0, 25, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("expected 0 atoms to be dust")
	}
}

func TestEstimateTxSizeAndMaxInputsForGas(t *testing.T) {
	// With EstimateAverageTxSize=1500 at 10 atoms/B, THORChain MaxGas = (3/2)*1500*10 = 22,500 atoms.
	maxGas := (3 * EstimateAverageTxSize / 2) * DefaultMinSatsPerByte
	if maxGas != 22500 {
		t.Fatalf("expected MaxGas=22500, got %d", maxGas)
	}
	// Verify a 10-input P2PKH outbound with a 70-byte OUT:<txid> memo fits inside MaxGas!
	memo := "OUT:" + strings.Repeat("a", 64)
	nInputs, capped := MaxInputsForGas(maxGas, 25, memo)
	if !capped {
		t.Fatalf("expected MaxInputsForGas to report capped=true")
	}
	if nInputs < 10 {
		t.Fatalf("expected MaxGas=%d to allow >=10 inputs with 68B memo, got %d", maxGas, nInputs)
	}
	// Even with a 250-byte max memo, 10 inputs + change should fit cleanly.
	memo250 := strings.Repeat("Z", MaxMemoBytes)
	size10 := EstimateTxSize(10, 25, memo250, true)
	if RelayFeeAtoms(size10, DefaultMinRelayFeeAtomsPerKB) > maxGas {
		t.Fatalf("10-input tx with 250B memo (%d bytes, min relay %d) exceeded MaxGas %d",
			size10, RelayFeeAtoms(size10, DefaultMinRelayFeeAtomsPerKB), maxGas)
	}
	// Tiny MaxGas below 1-input relay fee returns (0, true).
	zeroIn, capped := MaxInputsForGas(1000, 25, memo)
	if !capped || zeroIn != 0 {
		t.Fatalf("expected (0, true) for tiny MaxGas, got (%d, %v)", zeroIn, capped)
	}
}

func TestSelectUTXOsDeterministicAndLargestFallback(t *testing.T) {
	params := chaincfg.RegNetParams()
	_, vaultAddr, vaultScript := testKeyAndAddr(t, 0x11, params)

	candidates := []UTXO{
		// Unvoted tip (Confirmations == 1) MUST be excluded!
		{TxID: makeFakeTxID(0x01), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 9_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 200, Confirmations: 1},
		// Non-zero script version MUST be excluded!
		{TxID: makeFakeTxID(0x02), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 9_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 1, Height: 100, Confirmations: 50},
		// Dust non-self MUST be excluded!
		{TxID: makeFakeTxID(0x03), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 5000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 100, Confirmations: 50},
		// Two old small UTXOs (Confirmations=100, 99) + one newer whale UTXO (Confirmations=5).
		{TxID: makeFakeTxID(0x10), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 20_000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 10, Confirmations: 100},
		{TxID: makeFakeTxID(0x11), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 30_000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 11, Confirmations: 99},
		{TxID: makeFakeTxID(0x12), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 5_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 195, Confirmations: 5},
	}

	// Normal pick with maxInputs=0 picks all 3 valid UTXOs oldest-first (since maxUTXOsToSpend=10).
	picked := SelectUTXOs(candidates, 40_000, 10, 0, DustThresholdAtoms)
	if len(picked) != 3 {
		t.Fatalf("expected 3 valid spendable UTXOs, got %d", len(picked))
	}
	if picked[0].TxID != makeFakeTxID(0x10) || picked[1].TxID != makeFakeTxID(0x11) || picked[2].TxID != makeFakeTxID(0x12) {
		t.Fatalf("expected oldest-first ordering, got %+v", picked)
	}

	// Largest-UTXO fallback: maxInputs=2 and target=1_0000_0000.
	// Oldest 2 (20k + 30k = 50k) don't cover target -> must switch to largest-first (5 DCR + 30k)!
	fallback := SelectUTXOs(candidates, 1_0000_0000, 10, 2, DustThresholdAtoms)
	if len(fallback) != 2 {
		t.Fatalf("expected 2 UTXOs under maxInputs=2, got %d", len(fallback))
	}
	if fallback[0].Value != 5_0000_0000 || fallback[1].Value != 30_000 {
		t.Fatalf("expected largest-UTXO fallback [5 DCR, 30k], got [%d, %d]", fallback[0].Value, fallback[1].Value)
	}
}

// highSSigner deliberately returns a High-S (s > N/2) 64-byte signature to prove
// core.SignAndVerifyTx normalizes High-S to Low-S before DER encoding and script verification.
type highSSigner struct {
	priv     *secp256k1.PrivateKey
	sawHighS atomic.Bool
}

func (h *highSSigner) SignECDSA(sigHash []byte) ([]byte, error) {
	compact := ecdsa.SignCompact(h.priv, sigHash, true)
	var r, s secp256k1.ModNScalar
	r.SetByteSlice(compact[1:33])
	s.SetByteSlice(compact[33:65])
	// Negate Low-S to force High-S (s > N/2).
	if !s.IsOverHalfOrder() {
		s.Negate()
	}
	if !s.IsOverHalfOrder() {
		panic("expected High-S scalar")
	}
	h.sawHighS.Store(true)
	var out [64]byte
	r.PutBytesUnchecked(out[:32])
	s.PutBytesUnchecked(out[32:])
	return out[:], nil
}

func (h *highSSigner) CompressedPubKey() ([]byte, error) {
	return h.priv.PubKey().SerializeCompressed(), nil
}

func TestBuildAndSignForcedHighSNormalization(t *testing.T) {
	params := chaincfg.MainNetParams()
	vaultPriv, vaultAddr, vaultScript := testKeyAndAddr(t, 0x22, params)
	_, destAddr, _ := testKeyAndAddr(t, 0x33, params)

	utxos := []UTXO{
		{TxID: makeFakeTxID(0xaa), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 1000, Confirmations: 5},
		{TxID: makeFakeTxID(0xbb), Vout: 1, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 2_0000_0000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 1001, Confirmations: 4},
	}

	// 200-byte memo (exercises OP_PUSHDATA1, e.g., shielded ZEC swap memo).
	memo200 := "OUT:" + strings.Repeat("x", 196)
	unsigned, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        destAddr,
		AmountAtoms:      1_5000_0000,
		Memo:             memo200,
		GasRateAtomsPerB: 10,
		MaxGasAtoms:      22500,
		MaxUTXOsToSpend:  10,
		UTXOs:            utxos,
		Params:           params,
	}, TxModeOutbound)
	if err != nil {
		t.Fatalf("BuildUnsignedTx: %v", err)
	}

	signer := &highSSigner{priv: vaultPriv}
	signed, err := SignAndVerifyTx(unsigned, signer)
	if err != nil {
		t.Fatalf("SignAndVerifyTx with forced High-S failed: %v", err)
	}
	if !signer.sawHighS.Load() {
		t.Fatalf("expected highSSigner to emit High-S signature")
	}
	if signed.SizeBytes > int(unsigned.EstimatedSize) {
		t.Fatalf("actual serialized size %d exceeded upper-bound estimate %d", signed.SizeBytes, unsigned.EstimatedSize)
	}
	if signed.MsgTx.Version != 1 || signed.MsgTx.Expiry != wire.NoExpiryValue {
		t.Fatalf("unexpected tx version=%d expiry=%d", signed.MsgTx.Version, signed.MsgTx.Expiry)
	}
	if len(signed.MsgTx.TxOut) != 3 {
		t.Fatalf("expected 3 outputs (payment, change, OP_RETURN), got %d", len(signed.MsgTx.TxOut))
	}
	// Verify OP_RETURN script starts with OP_RETURN (0x6a) + OP_PUSHDATA1 (0x4c) + 200 (0xc8).
	opRet := signed.MsgTx.TxOut[2].PkScript
	if len(opRet) != 203 || opRet[0] != txscript.OP_RETURN || opRet[1] != txscript.OP_PUSHDATA1 || opRet[2] != 200 {
		t.Fatalf("unexpected 200-byte OP_RETURN encoding: len=%d head=%x", len(opRet), opRet[:min(6, len(opRet))])
	}
	// Re-deserialize from raw bytes and verify txid matches!
	var decoded wire.MsgTx
	if err := decoded.Deserialize(bytes.NewReader(signed.RawBytes)); err != nil {
		t.Fatalf("deserialize signed tx: %v", err)
	}
	if decoded.TxHash().String() != signed.TxID {
		t.Fatalf("roundtrip txid mismatch: %s vs %s", decoded.TxHash(), signed.TxID)
	}
}

func TestBuildTxModesAndErrorPaths(t *testing.T) {
	params := chaincfg.MainNetParams()
	vaultPriv, vaultAddr, vaultScript := testKeyAndAddr(t, 0x44, params)
	otherPriv, destAddr, _ := testKeyAndAddr(t, 0x55, params)

	// P2SH destination (Dc...)
	p2shAddr, err := stdaddr.NewAddressScriptHashV0FromHash(make([]byte, 20), params)
	if err != nil {
		t.Fatalf("NewAddressScriptHashV0FromHash: %v", err)
	}

	utxos := []UTXO{
		{TxID: makeFakeTxID(0xcc), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 50_000_000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 100, Confirmations: 10},
	}

	// 1. P2SH destination + Migrate mode sweeps unused MaxGas gap into destination vault.
	mig, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        p2shAddr.String(),
		AmountAtoms:      10_000_000,
		Memo:             "MIGRATE:100",
		GasRateAtomsPerB: 10,
		MaxGasAtoms:      22_500,
		UTXOs:            utxos,
		Params:           params,
	}, TxModeMigrate)
	if err != nil {
		t.Fatalf("TxModeMigrate build failed: %v", err)
	}
	expectedGap := uint64(22_500) - mig.FeeAtoms
	if mig.PaymentAtoms != 10_000_000+expectedGap {
		t.Fatalf("expected migrate payment %d (with gap %d), got %d", 10_000_000+expectedGap, expectedGap, mig.PaymentAtoms)
	}

	// 2. Consolidation mode sends all inputs back to vault minus fee, single non-memo output.
	cons, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        vaultAddr,
		AmountAtoms:      50_000_000,
		Memo:             "CONSOLIDATE",
		GasRateAtomsPerB: 10,
		UTXOs:            utxos,
		Params:           params,
	}, TxModeConsolidate)
	if err != nil {
		t.Fatalf("TxModeConsolidate build failed: %v", err)
	}
	if cons.ChangeAtoms != 0 || cons.PaymentAtoms+cons.FeeAtoms != 50_000_000 {
		t.Fatalf("unexpected consolidate accounting: pay=%d fee=%d change=%d", cons.PaymentAtoms, cons.FeeAtoms, cons.ChangeAtoms)
	}
	if len(cons.MsgTx.TxOut) != 2 { // self output + OP_RETURN
		t.Fatalf("expected 2 outputs in consolidate tx, got %d", len(cons.MsgTx.TxOut))
	}
	if _, err := SignAndVerifyTx(cons, &PrivateKeySigner{PrivKey: vaultPriv}); err != nil {
		t.Fatalf("sign consolidate tx: %v", err)
	}

	// 3. Sub-dust change (< 10,000 atoms) is dropped into miner fee instead of creating dust output.
	subDustUtxo := []UTXO{
		{TxID: makeFakeTxID(0xdd), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 105_000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 100, Confirmations: 10},
	}
	subDustTx, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        destAddr,
		AmountAtoms:      98_000,
		GasRateAtomsPerB: 10,
		MaxGasAtoms:      22_500,
		UTXOs:            subDustUtxo,
		Params:           params,
	}, TxModeOutbound)
	if err != nil {
		t.Fatalf("sub-dust build failed: %v", err)
	}
	if subDustTx.ChangeAtoms != 0 || len(subDustTx.MsgTx.TxOut) != 1 {
		t.Fatalf("expected sub-dust change dropped (1 output), got change=%d outputs=%d", subDustTx.ChangeAtoms, len(subDustTx.MsgTx.TxOut))
	}

	// 4. Memo > 250 bytes or containing non-printable ASCII rejected.
	if _, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        destAddr,
		AmountAtoms:      100_000,
		Memo:             strings.Repeat("a", MaxMemoBytes+1),
		UTXOs:            utxos,
		Params:           params,
	}, TxModeOutbound); err == nil {
		t.Fatalf("expected error for memo > 250 bytes")
	}
	for _, badMemo := range []string{"OUT:abc|€", "OUT:abc\x00", "OUT:abc\n", "OUT:abc\x7f"} {
		if _, err := BuildUnsignedTx(TxBuildRequest{
			FromVaultAddress: vaultAddr,
			ToAddress:        destAddr,
			AmountAtoms:      100_000,
			Memo:             badMemo,
			UTXOs:            utxos,
			Params:           params,
		}, TxModeOutbound); err == nil {
			t.Fatalf("expected non-printable memo %q to be rejected by BuildUnsignedTx", badMemo)
		}
	}
	// Exact 250-byte printable ASCII memo succeeds and round-trips through ExtractMemo.
	maxPrintable := "OUT:" + strings.Repeat("Z", MaxMemoBytes-4)
	ok250, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        destAddr,
		AmountAtoms:      100_000,
		Memo:             maxPrintable,
		GasRateAtomsPerB: 10,
		MaxGasAtoms:      22_500,
		UTXOs:            utxos,
		Params:           params,
	}, TxModeOutbound)
	if err != nil {
		t.Fatalf("expected 250-byte printable ASCII memo to succeed, got %v", err)
	}
	if err := ValidatePrintableASCII(maxPrintable); err != nil {
		t.Fatalf("ValidatePrintableASCII(maxPrintable): %v", err)
	}
	if len(ok250.MsgTx.TxOut) != 3 {
		t.Fatalf("expected 3 outputs for 250-byte memo outbound, got %d", len(ok250.MsgTx.TxOut))
	}

	// 5. Wrong signer key rejected (must match vault BLAKE-256 P2PKH).
	if _, err := SignAndVerifyTx(cons, &PrivateKeySigner{PrivKey: otherPriv}); err == nil {
		t.Fatalf("expected mismatch error when signing with wrong vault private key")
	}

	// 6. Corrupted signature rejected by NormalizeAndVerifyECDSASig / NULLFAIL guard.
	badSig := make([]byte, 64)
	badSig[31] = 1
	badSig[63] = 1
	if _, err := NormalizeAndVerifyECDSASig(badSig, make([]byte, 32), vaultPriv.PubKey()); err == nil {
		t.Fatalf("expected invalid ECDSA signature to fail verification")
	}
	if _, err := NormalizeAndVerifyECDSASig(make([]byte, 64), make([]byte, 32), vaultPriv.PubKey()); err == nil {
		t.Fatalf("expected zero R/S signature to fail verification")
	}
	if _, err := NormalizeAndVerifyECDSASig(make([]byte, 63), make([]byte, 32), vaultPriv.PubKey()); err == nil {
		t.Fatalf("expected 63-byte signature to fail verification")
	}
}

type failingSigner struct {
	pub []byte
	err error
}

func (f *failingSigner) SignECDSA(_ []byte) ([]byte, error) { return nil, f.err }
func (f *failingSigner) CompressedPubKey() ([]byte, error)  { return f.pub, nil }

func TestTxBuilderAndTypesEdgeCases(t *testing.T) {
	// ChainParams, AtomsFromDCR, safe converters, OutPoint.Key.
	if ChainParams(common.MockNet).Name != chaincfg.RegNetParams().Name ||
		ChainParams(common.TestNet).Name != chaincfg.TestNet3Params().Name ||
		ChainParams(common.MainNet).Name != chaincfg.MainNetParams().Name ||
		ChainParams(common.StageNet).Name != chaincfg.MainNetParams().Name ||
		ChainParams(common.ChainNetwork(99)).Name != chaincfg.MainNetParams().Name {
		t.Fatalf("unexpected ChainParams mapping")
	}
	if _, err := AtomsFromDCR(-1.0); err == nil {
		t.Fatalf("expected error for negative DCR")
	}
	if _, err := AtomsFromDCR(math.NaN()); err == nil {
		t.Fatalf("expected error for NaN DCR")
	}
	if safeUint64FromInt64(-5) != 0 || safeUint64FromInt64(42) != 42 {
		t.Fatalf("safeUint64FromInt64 mismatch")
	}
	if safeInt64FromUint64(math.MaxUint64) != math.MaxInt64 || safeInt64FromUint64(7) != 7 {
		t.Fatalf("safeInt64FromUint64 mismatch")
	}
	if got := (OutPoint{TxID: "ABCDEF", Vout: 3}).Key(); got != "abcdef:3" {
		t.Fatalf("OutPoint.Key mismatch: %q", got)
	}

	// varIntSerializeSize all tiers, IsDustOutput & RelayFeeAtoms edge cases.
	if varIntSerializeSize(0) != 1 || varIntSerializeSize(0xfd) != 3 ||
		varIntSerializeSize(0x10000) != 5 || varIntSerializeSize(1<<40) != 9 {
		t.Fatalf("varIntSerializeSize tier mismatch")
	}
	if IsDustOutput(1, 25, 0) || IsDustOutput(math.MaxInt64, 25, DefaultMinRelayFeeAtomsPerKB) {
		t.Fatalf("IsDustOutput boundary mismatch")
	}
	if RelayFeeAtoms(0, DefaultMinRelayFeeAtomsPerKB) != 0 || RelayFeeAtoms(1, DefaultMinRelayFeeAtomsPerKB) != 10 {
		t.Fatalf("RelayFeeAtoms boundary mismatch")
	}
	if EstimateTxSize(-1, 25, strings.Repeat("x", 600), false) <= 0 {
		t.Fatalf("EstimateTxSize negative input / long memo fallback mismatch")
	}
	if n, capped := MaxInputsForGas(0, 25, ""); capped || n != 0 {
		t.Fatalf("MaxInputsForGas(0) expected (0, false), got (%d, %v)", n, capped)
	}

	params := chaincfg.MainNetParams()
	vaultPriv, vaultAddr, vaultScript := testKeyAndAddr(t, 0x46, params)
	_, destAddr, _ := testKeyAndAddr(t, 0x47, params)
	p2shAddr, _ := stdaddr.NewAddressScriptHashV0FromHash(make([]byte, 20), params)

	// DecodePayScriptV0 error paths.
	if _, err := DecodePayScriptV0(vaultAddr, nil, true); err == nil {
		t.Fatalf("expected error on nil params")
	}
	if _, err := DecodePayScriptV0("not-an-addr", params, false); err == nil {
		t.Fatalf("expected error on invalid address")
	}
	if _, err := DecodePayScriptV0(p2shAddr.String(), params, true); err == nil {
		t.Fatalf("expected error for P2SH when requireP2PKH=true")
	}
	altAddr, err := stdaddr.NewAddressPubKeyHashEd25519V0(make([]byte, 20), params)
	if err == nil {
		if _, err := DecodePayScriptV0(altAddr.String(), params, false); err == nil {
			t.Fatalf("expected error for Ed25519 alt-sig address")
		}
	}

	// BuildUnsignedTx error & consolidation cap paths (regression for strict MaxUTXOsToSpend cap!).
	manyUTXOs := make([]UTXO, 15)
	for i := range manyUTXOs {
		manyUTXOs[i] = UTXO{
			TxID: makeFakeTxID(byte(0x70 + i)), Vout: 0, Tree: wire.TxTreeRegular,
			Address: vaultAddr, Value: 100_000, ScriptPubKey: vaultScript,
			ScriptVersion: 0, Height: int64(10 + i), Confirmations: int64(50 - i),
		}
	}
	cons, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        vaultAddr,
		AmountAtoms:      1_000_000, // exact sum of 10 oldest UTXOs
		Memo:             "consolidate",
		GasRateAtomsPerB: 999999, // clamped to DefaultMaxSatsPerByte
		MaxUTXOsToSpend:  10,
		UTXOs:            manyUTXOs,
		Params:           params,
	}, TxModeConsolidate)
	if err != nil {
		t.Fatalf("consolidate 10-of-15 failed: %v", err)
	}
	if len(cons.SelectedUTXOs) != 10 {
		t.Fatalf("expected consolidation to cap strictly at MaxUTXOsToSpend=10 inputs, got %d", len(cons.SelectedUTXOs))
	}

	// MaxGas below actual rate clamps fee to MaxGas when minRelay <= MaxGas; rejects when minRelay > MaxGas.
	clampedTx, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr,
		ToAddress:        destAddr,
		AmountAtoms:      50_000,
		GasRateAtomsPerB: 200,
		MaxGasAtoms:      5_000,
		UTXOs:            manyUTXOs[:2],
		Params:           params,
	}, TxModeOutbound)
	if err != nil || clampedTx.FeeAtoms != 5_000 {
		t.Fatalf("expected fee clamped to MaxGas=5000, got tx=%+v, err=%v", clampedTx, err)
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr, ToAddress: destAddr, AmountAtoms: 50_000,
		MaxGasAtoms: 500, UTXOs: manyUTXOs[:1], Params: params,
	}, TxModeOutbound); err == nil {
		t.Fatalf("expected error for tiny MaxGas")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: vaultAddr, ToAddress: destAddr, Params: nil}, TxModeOutbound); err == nil {
		t.Fatalf("expected nil params error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: "bad", ToAddress: destAddr, Params: params}, TxModeOutbound); err == nil {
		t.Fatalf("expected bad vault addr error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: vaultAddr, ToAddress: "bad", Params: params}, TxModeOutbound); err == nil {
		t.Fatalf("expected bad dest addr error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: vaultAddr, ToAddress: destAddr, AmountAtoms: 50_000, Params: params}, TxModeOutbound); err == nil {
		t.Fatalf("expected no spendable UTXOs error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: vaultAddr, ToAddress: destAddr, AmountAtoms: 1_000, UTXOs: manyUTXOs[:1], Params: params}, TxModeOutbound); err == nil {
		t.Fatalf("expected dust payment error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{FromVaultAddress: vaultAddr, ToAddress: destAddr, AmountAtoms: 99_000, UTXOs: manyUTXOs[:1], Params: params}, TxModeOutbound); err == nil {
		t.Fatalf("expected insufficient vault funds error")
	}
	if _, err := BuildUnsignedTx(TxBuildRequest{
		FromVaultAddress: vaultAddr, ToAddress: vaultAddr, AmountAtoms: 1_000,
		UTXOs:  []UTXO{{TxID: makeFakeTxID(0x88), Vout: 0, Tree: wire.TxTreeRegular, Address: vaultAddr, Value: 1_000, ScriptPubKey: vaultScript, ScriptVersion: 0, Height: 1, Confirmations: 5, IsSelf: true}},
		Params: params,
	}, TxModeConsolidate); err == nil {
		t.Fatalf("expected consolidation fee-exceeds-amount error")
	}

	// SignAndVerifyTx & PrivateKeySigner error paths.
	if _, err := SignAndVerifyTx(nil, &PrivateKeySigner{PrivKey: vaultPriv}); err == nil {
		t.Fatalf("expected nil unsigned error")
	}
	if _, err := SignAndVerifyTx(clampedTx, nil); err == nil {
		t.Fatalf("expected nil signer error")
	}
	if _, err := (&PrivateKeySigner{}).SignECDSA(make([]byte, 32)); err == nil {
		t.Fatalf("expected nil privkey SignECDSA error")
	}
	if _, err := (&PrivateKeySigner{}).CompressedPubKey(); err == nil {
		t.Fatalf("expected nil privkey CompressedPubKey error")
	}
	if _, err := SignAndVerifyTx(clampedTx, &failingSigner{pub: []byte{1, 2, 3}}); err == nil {
		t.Fatalf("expected bad pubkey len error")
	}
	if _, err := SignAndVerifyTx(clampedTx, &failingSigner{pub: vaultPriv.PubKey().SerializeCompressed(), err: errors.New("tss boom")}); err == nil {
		t.Fatalf("expected signing error propagation")
	}
	// NormalizeAndVerifyECDSASig invalid sighash / nil pubkey / zero S.
	if _, err := NormalizeAndVerifyECDSASig(make([]byte, 64), make([]byte, 16), vaultPriv.PubKey()); err == nil {
		t.Fatalf("expected bad sighash len error")
	}
	if _, err := NormalizeAndVerifyECDSASig(make([]byte, 64), make([]byte, 32), nil); err == nil {
		t.Fatalf("expected nil pubkey error")
	}
	zeroS := make([]byte, 64)
	zeroS[31] = 1
	if _, err := NormalizeAndVerifyECDSASig(zeroS, make([]byte, 32), vaultPriv.PubKey()); err == nil {
		t.Fatalf("expected zero S error")
	}
}
