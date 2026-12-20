package common

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/blang/semver"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	dcrchaincfg "github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/crypto/blake256"
	"github.com/decred/dcrd/crypto/ripemd160"
	dcrsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
)

func mustDCRPubKey(t *testing.T, privHex string) (PubKey, []byte) {
	t.Helper()
	privBytes, err := hex.DecodeString(privHex)
	if err != nil {
		t.Fatalf("decode privkey hex: %v", err)
	}
	priv := dcrsecp.PrivKeyFromBytes(privBytes)
	compressed := priv.PubKey().SerializeCompressed()
	cosmosPK := &secp256k1.PubKey{Key: compressed}
	bech32PK, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, cosmosPK)
	if err != nil {
		t.Fatalf("bech32ify pubkey: %v", err)
	}
	pk, err := NewPubKey(bech32PK)
	if err != nil {
		t.Fatalf("NewPubKey: %v", err)
	}
	return pk, compressed
}

func blake256Hash160(data []byte) []byte {
	b := blake256.Sum256(data)
	r := ripemd160.New()
	_, _ = r.Write(b[:])
	return r.Sum(nil)
}

func sha256Hash160(data []byte) []byte {
	s := sha256.Sum256(data)
	r := ripemd160.New()
	_, _ = r.Write(s[:])
	return r.Sum(nil)
}

func TestDCRChainAndAssetMetadata(t *testing.T) {
	if err := DCRChain.Valid(); err != nil {
		t.Fatalf("DCRChain.Valid() failed: %v", err)
	}
	if !Chains(AllChains[:]).Has(DCRChain) {
		t.Fatal("DCRChain missing from AllChains")
	}
	if DCRChain.IsEVM() || DCRChain.IsUTXO() || DCRChain.IsSubstrate() {
		t.Fatal("DCRChain must not be classified as EVM, Bitcoin-family UTXO, or Substrate")
	}
	if got := DCRChain.GetSigningAlgo(); got != SigningAlgoSecp256k1 {
		t.Fatalf("GetSigningAlgo = %q, want %q", got, SigningAlgoSecp256k1)
	}
	if got := DCRChain.GetGasAsset(); !got.Equals(DCRAsset) {
		t.Fatalf("GetGasAsset = %s, want %s", got, DCRAsset)
	}
	units, perOne := DCRChain.GetGasUnits()
	if units != "satsperbyte" || !perOne.Equal(cosmos.NewUint(1e8)) {
		t.Fatalf("GetGasUnits = (%q, %s), want (satsperbyte, 100000000)", units, perOne)
	}
	if got := DCRChain.GetGasAssetDecimal(); got != 8 {
		t.Fatalf("GetGasAssetDecimal = %d, want 8", got)
	}
	if got := DCRChain.DustThreshold(); !got.Equal(cosmos.NewUint(10_000)) {
		t.Fatalf("DustThreshold = %s, want 10000", got)
	}
	if got := DCRChain.MaxMemoLength(); got != constants.MaxMemoSize {
		t.Fatalf("MaxMemoLength = %d, want %d", got, constants.MaxMemoSize)
	}
	if got := DCRChain.MaxOutboundMemoLength(); got != constants.MaxMemoSize {
		t.Fatalf("MaxOutboundMemoLength = %d, want %d", got, constants.MaxMemoSize)
	}
	if got := DCRChain.DefaultCoinbase(); got != 5.0 {
		t.Fatalf("DefaultCoinbase = %v, want 5.0", got)
	}
	if got := DCRChain.ApproximateBlockMilliseconds(); got != 300_000 {
		t.Fatalf("ApproximateBlockMilliseconds = %d, want 300000", got)
	}
	if DCRChain.InboundNotes() == "" || DCRChain.OutboundNotes() == "" {
		t.Fatal("InboundNotes and OutboundNotes must be populated for DCRChain")
	}
	if got := DCRAsset.ShortCode(); got != "dc" {
		t.Fatalf("DCRAsset.ShortCode() = %q, want dc", got)
	}
	expanded, err := NewAssetWithShortCodes(semver.MustParse("3.1.0"), "dc")
	if err != nil {
		t.Fatalf("NewAssetWithShortCodes(dc): %v", err)
	}
	if !expanded.Equals(DCRAsset) {
		t.Fatalf("short code dc expanded to %s, want %s", expanded, DCRAsset)
	}
}

func TestDCRPubKeyDerivationUsesBLAKE256NotSHA256(t *testing.T) {
	pk, compressed := mustDCRPubKey(t, "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	addr, err := pk.GetAddress(DCRChain)
	if err != nil {
		t.Fatalf("pk.GetAddress(DCRChain): %v", err)
	}

	params := dcrNetworkParams()
	expected, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(blake256Hash160(compressed), params)
	if err != nil {
		t.Fatalf("NewAddressPubKeyHashEcdsaSecp256k1V0: %v", err)
	}
	if addr.String() != expected.String() {
		t.Fatalf("derived DCR address = %s, want BLAKE-256r14 address %s", addr, expected)
	}

	// Ensure SHA-256 Hash160 produces a different address and was NOT used.
	wrongSHA256, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(sha256Hash160(compressed), params)
	if err != nil {
		t.Fatalf("sha256 wrong addr: %v", err)
	}
	if addr.String() == wrongSHA256.String() {
		t.Fatalf("derived address unexpectedly matched SHA-256 Hash160 (%s)", addr)
	}

	if !DCRChain.IsValidAddress(addr) {
		t.Fatalf("DCRChain.IsValidAddress(%s) = false, want true", addr)
	}
	if !addr.IsPayable(DCRChain) {
		t.Fatalf("addr.IsPayable(DCRChain) = false, want true")
	}
	if !addr.IsCurrentNetwork(DCRChain) {
		t.Fatalf("addr.IsCurrentNetwork(DCRChain) = false, want true")
	}
	if !addr.IsChain(DCRChain) {
		t.Fatalf("addr.IsChain(DCRChain) = false, want true")
	}
	if got := addr.GetChain(); got != DCRChain {
		t.Fatalf("addr.GetChain() = %s, want DCR", got)
	}

	// Verify PubKeySet routes DCR through Secp256k1.
	pks := NewPubKeySet(pk, EmptyPubKey)
	setAddr, err := pks.GetAddress(DCRChain)
	if err != nil || setAddr != addr {
		t.Fatalf("PubKeySet.GetAddress(DCRChain) = (%s, %v), want (%s, nil)", setAddr, err, addr)
	}

	// Verify MappedAccAddress produces a deterministic 20-byte cosmos address.
	mapped, err := addr.MappedAccAddress()
	if err != nil {
		t.Fatalf("MappedAccAddress: %v", err)
	}
	if len(mapped) != 20 {
		t.Fatalf("MappedAccAddress len = %d, want 20", len(mapped))
	}
}

func TestDCRAddressValidationAndPayability(t *testing.T) {
	_, compressed := mustDCRPubKey(t, "1112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f30")
	h160 := blake256Hash160(compressed)

	makeP2PKH := func(p *dcrchaincfg.Params) string {
		a, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(h160, p)
		if err != nil {
			t.Fatal(err)
		}
		return a.String()
	}
	makeP2SH := func(p *dcrchaincfg.Params) string {
		a, err := stdaddr.NewAddressScriptHashV0FromHash(h160, p)
		if err != nil {
			t.Fatal(err)
		}
		return a.String()
	}
	makeP2PK := func(p *dcrchaincfg.Params) string {
		a, err := stdaddr.NewAddressPubKeyEcdsaSecp256k1V0Raw(compressed, p)
		if err != nil {
			t.Fatal(err)
		}
		return a.String()
	}
	makeEd25519 := func(p *dcrchaincfg.Params) string {
		a, err := stdaddr.NewAddressPubKeyHashEd25519V0(h160, p)
		if err != nil {
			t.Fatal(err)
		}
		return a.String()
	}
	makeSchnorr := func(p *dcrchaincfg.Params) string {
		a, err := stdaddr.NewAddressPubKeyHashSchnorrSecp256k1V0(h160, p)
		if err != nil {
			t.Fatal(err)
		}
		return a.String()
	}

	mainP2PKH := makeP2PKH(dcrMainNetParams) // Ds...
	mainP2SH := makeP2SH(dcrMainNetParams)   // Dc...
	regP2PKH := makeP2PKH(dcrRegNetParams)   // Rs...
	regP2SH := makeP2SH(dcrRegNetParams)     // Rc...
	testP2PKH := makeP2PKH(dcrTestNet3Params)
	testP2SH := makeP2SH(dcrTestNet3Params)

	// Valid canonical P2PKH & P2SH across all networks must parse via NewAddress and IsValidDCRAddress.
	for _, s := range []string{mainP2PKH, mainP2SH, regP2PKH, regP2SH, testP2PKH, testP2SH} {
		if !IsValidDCRAddress(s) {
			t.Fatalf("IsValidDCRAddress(%s) = false, want true", s)
		}
		addr, err := NewAddress(s)
		if err != nil {
			t.Fatalf("NewAddress(%s) failed: %v", s, err)
		}
		if !addr.IsChain(DCRChain) {
			t.Fatalf("%s.IsChain(DCRChain) = false", s)
		}
		for _, other := range AllChains {
			if other == DCRChain {
				continue
			}
			if addr.IsChain(other) {
				t.Fatalf("DCR address %s unexpectedly matched chain %s", s, other)
			}
		}
	}

	// Unsupported Decred address types (Dk bare P2PK, De Ed25519, DS Schnorr) must be rejected everywhere.
	unsupported := []string{
		makeP2PK(dcrMainNetParams),
		makeEd25519(dcrMainNetParams),
		makeSchnorr(dcrMainNetParams),
		makeP2PK(dcrRegNetParams),
		makeEd25519(dcrRegNetParams),
		makeSchnorr(dcrRegNetParams),
		mainP2PKH[:len(mainP2PKH)-1] + "1", // corrupted checksum
		"",
		"DsInvalid",
	}
	for _, bad := range unsupported {
		if IsValidDCRAddress(bad) {
			t.Fatalf("IsValidDCRAddress(%q) = true, want false", bad)
		}
		if dcrAddressPayable(bad) {
			t.Fatalf("dcrAddressPayable(%q) = true, want false", bad)
		}
	}

	// Network-strict payability & IsValidAddress checks.
	if CurrentChainNetwork == MockNet {
		if !Address(regP2PKH).IsPayable(DCRChain) || !Address(regP2SH).IsPayable(DCRChain) {
			t.Fatal("regnet Rs/Rc addresses must be payable on MockNet")
		}
		if Address(mainP2PKH).IsPayable(DCRChain) || Address(mainP2SH).IsPayable(DCRChain) {
			t.Fatal("mainnet Ds/Dc addresses must NOT be payable on MockNet")
		}
		if Address(testP2PKH).IsPayable(DCRChain) || Address(testP2SH).IsPayable(DCRChain) {
			t.Fatal("testnet Ts/Tc addresses must NOT be payable on MockNet")
		}
		if !DCRChain.IsValidAddress(Address(regP2SH)) {
			t.Fatal("DCRChain.IsValidAddress must accept P2SH Rc on MockNet")
		}
		if DCRChain.IsValidAddress(Address(mainP2PKH)) {
			t.Fatal("DCRChain.IsValidAddress must reject mainnet Ds on MockNet")
		}
	} else {
		if !Address(mainP2PKH).IsPayable(DCRChain) || !Address(mainP2SH).IsPayable(DCRChain) {
			t.Fatal("mainnet Ds/Dc addresses must be payable on non-MockNet")
		}
		if Address(regP2PKH).IsPayable(DCRChain) || Address(regP2SH).IsPayable(DCRChain) {
			t.Fatal("regnet Rs/Rc addresses must NOT be payable on non-MockNet")
		}
		if Address(testP2PKH).IsPayable(DCRChain) || Address(testP2SH).IsPayable(DCRChain) {
			t.Fatal("testnet Ts/Tc addresses must NOT be payable on non-MockNet")
		}
		if !DCRChain.IsValidAddress(Address(mainP2SH)) {
			t.Fatal("DCRChain.IsValidAddress must accept P2SH Dc on mainnet")
		}
		if DCRChain.IsValidAddress(Address(regP2PKH)) {
			t.Fatal("DCRChain.IsValidAddress must reject regnet Rs on mainnet")
		}
	}

	// Base58Check case-sensitivity in AddressEquals.
	if !AddressEquals(DCRChain, Address(mainP2PKH), Address(mainP2PKH)) {
		t.Fatal("AddressEquals identical DCR addresses returned false")
	}
	flipped := "ds" + mainP2PKH[2:]
	if AddressEquals(DCRChain, Address(mainP2PKH), Address(flipped)) {
		t.Fatal("AddressEquals must be case-sensitive for DCRChain")
	}
}

func FuzzDecodeDCRAddress(f *testing.F) {
	f.Add("")
	f.Add("DsQxuVRvS4eaJ42dhQEsCXauPervAWCHuxd")
	f.Add("Dcq11111111111111111111111111111111")
	f.Add("RsPSo245577788899900011122233344455")
	f.Fuzz(func(t *testing.T, input string) {
		decoded, params, ok := decodeDCRAddress(input)
		if !ok {
			if decoded != nil || params != nil {
				t.Fatalf("decodeDCRAddress(%q) returned non-nil with ok=false", input)
			}
			return
		}
		if decoded == nil || params == nil {
			t.Fatalf("decodeDCRAddress(%q) returned nil with ok=true", input)
		}
		if decoded.String() != input {
			t.Fatalf("non-canonical roundtrip: %q != %q", decoded.String(), input)
		}
		if !IsValidDCRAddress(input) {
			t.Fatalf("IsValidDCRAddress(%q) disagreed with decodeDCRAddress", input)
		}
	})
}

func FuzzNewAddressDCR(f *testing.F) {
	f.Add("DsQxuVRvS4eaJ42dhQEsCXauPervAWCHuxd")
	f.Add("bogus")
	f.Fuzz(func(t *testing.T, input string) {
		addr, err := NewAddress(input)
		if IsValidDCRAddress(input) {
			if err != nil {
				t.Fatalf("NewAddress rejected valid DCR address %q: %v", input, err)
			}
			if !addr.IsChain(DCRChain) {
				t.Fatalf("valid DCR address %q failed IsChain(DCRChain)", input)
			}
		}
	})
}
