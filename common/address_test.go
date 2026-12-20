package common

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcutil/bech32"
	dogchaincfg "github.com/eager7/dogd/chaincfg"
	"github.com/eager7/dogutil"
	bchchaincfg "github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchutil"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

type AddressSuite struct{}

var _ = Suite(&AddressSuite{})

func (s *AddressSuite) TestCanonicalPreservesOtherAddresses(c *C) {
	for _, addr := range []Address{
		NoAddress, NoopAddress,
		"t1h3iyd8qGvtJZ3V5CYryi5158h9RMkRhMU",
		"tmEp4k7dSU8eGj32uJPi2wBSGuiNaVFBLN7",
		"t3cNKv7UpFVqcmRJrvFCMiuzGj9ywpKtDP5",
		"t2BeXPVjcVq4XDf7dgW4w3mK6ZjoePxy7Gb",
		"1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gX",
		"0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		"thor1kljxxccrheghavaw97u78le6yy3sdj7h696nl4",
	} {
		c.Check(addr.Canonical(), Equals, addr, Commentf("address: %s", addr))
	}
}

func (s *AddressSuite) TestCanonicalPreservesSOLAddressStartingWithTex(c *C) {
	addr, err := NewAddress("tex" + strings.Repeat("1", 40))
	c.Assert(err, IsNil)
	c.Assert(addr.IsChain(SOLChain), Equals, true)
	c.Assert(addr.IsChain(ZECChain), Equals, false)
	c.Check(addr.Canonical(), Equals, addr)
}

func (s *AddressSuite) TestIsCurrentNetwork(c *C) {
	for _, tc := range []struct {
		addr  Address
		chain Chain
		want  bool
	}{
		{"0x90f2b1ae50e6018230e90a33f98c7844a0ab635a", ETHChain, true},
		{"0x90f2b1ae50e6018230e90a33f98c7844a0ab635a", AVAXChain, true},
		{"1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gX", BTCChain, CurrentChainNetwork != MockNet},
		{"mrX9vMRYLfVy1BnZbc5gZjuyaqH3ZW2ZHz", BTCChain, CurrentChainNetwork != MainNet},
	} {
		c.Check(tc.addr.IsCurrentNetwork(tc.chain), Equals, tc.want,
			Commentf("address: %s, chain: %s, network: %s", tc.addr, tc.chain, CurrentChainNetwork))
	}
}

// bech32TestAddress bech32- or bech32m-encodes a payload, followed by any extra
// 5-bit groups, with a valid checksum.
func bech32TestAddress(c *C, hrp string, payload []byte, bech32m bool, extra ...byte) string {
	words, err := bech32.ConvertBits(payload, 8, 5, true)
	c.Assert(err, IsNil)
	return bech32TestEncode(c, hrp, append(words, extra...), bech32m)
}

// segwitTestAddress bech32- or bech32m-encodes a witness version and program
// with a valid checksum, whether or not the result is a valid segwit address.
func segwitTestAddress(c *C, hrp string, version byte, program []byte, bech32m bool) string {
	words, err := bech32.ConvertBits(program, 8, 5, true)
	c.Assert(err, IsNil)
	return bech32TestEncode(c, hrp, append([]byte{version}, words...), bech32m)
}

func bech32TestEncode(c *C, hrp string, words []byte, bech32m bool) string {
	encode := bech32.Encode
	if bech32m {
		encode = bech32.EncodeM
	}
	addr, err := encode(hrp, words)
	c.Assert(err, IsNil)
	return addr
}

func testProgram(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + 1)
	}
	return b
}

// TestIsPayableCosmos checks that IsPayable accepts only the GAIA and NOBLE
// addresses the Cosmos SDK decodes as a MsgSend recipient, while IsChain stays
// permissive for every case.
func (s *AddressSuite) TestIsPayableCosmos(c *C) {
	for _, tc := range []struct {
		hrp   string
		chain Chain
	}{{"cosmos", GAIAChain}, {"noble", NOBLEChain}} {
		encode := func(payload []byte, bech32m bool, extra ...byte) string {
			return bech32TestAddress(c, tc.hrp, payload, bech32m, extra...)
		}
		for _, p := range []struct {
			addr    string
			payable bool
			info    string
		}{
			{encode(testProgram(20), false), true, "20-byte account"},
			{strings.ToUpper(encode(testProgram(20), false)), true, "20-byte account, upper case"},
			{encode(testProgram(32), false), true, "32-byte module or contract account"},
			{encode(testProgram(20), true), false, "bech32m"},
			{encode(nil, false), false, "empty payload"},
			{encode(testProgram(20), false, 0), false, "extra 5-bit group"},
			{encode(testProgram(1), false), false, "1-byte payload"},
			{encode(testProgram(25), false), false, "25-byte payload"},
		} {
			info := Commentf("%s on %s (%s)", p.addr, tc.chain, p.info)
			addr, err := NewAddress(p.addr)
			c.Assert(err, IsNil, info)
			c.Check(addr.IsChain(tc.chain), Equals, true, info)
			c.Check(addr.IsPayable(tc.chain), Equals, p.payable, info)
		}
	}
	c.Check(GaiaZeroAddress.IsPayable(GAIAChain), Equals, true)
	c.Check(Address("osmo1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5ue2ndd").IsPayable(GAIAChain), Equals, false)
}

// TestIsPayableTHOR checks that IsPayable accepts a THOR address only if
// nativeTxOut can decode it: this network's account prefix and a bech32, not
// bech32m, checksum. IsChain accepts all of them.
func (s *AddressSuite) TestIsPayableTHOR(c *C) {
	// THORChain account prefixes of the current network, restored afterwards,
	// as in TestGetThorAddressCache.
	config := cosmos.GetConfig()
	accPrefix, pubPrefix := config.GetBech32AccountAddrPrefix(), config.GetBech32AccountPubPrefix()
	defer config.SetBech32PrefixForAccount(accPrefix, pubPrefix)
	config.SetBech32PrefixForAccount("tthor", "tthorpub") // mocknet takes THORChain's prefix from the config
	current := THORChain.AddressPrefix(CurrentChainNetwork)
	config.SetBech32PrefixForAccount(current, current+"pub")

	cases := []struct {
		addr    string
		payable bool
		info    string
	}{
		{bech32TestAddress(c, current, testProgram(20), false), true, "20-byte account"},
		{bech32TestAddress(c, current, testProgram(32), false), true, "32-byte contract account"},
		{bech32TestAddress(c, current, testProgram(20), true), false, "bech32m"},
		{bech32TestAddress(c, current, nil, false), false, "empty payload"},
	}
	for _, hrp := range []string{"thor", "sthor", "tthor", "cthor"} {
		if hrp != current {
			cases = append(cases, struct {
				addr    string
				payable bool
				info    string
			}{bech32TestAddress(c, hrp, testProgram(20), false), false, "another network's prefix"})
		}
	}
	for _, tc := range cases {
		info := Commentf("%s (%s)", tc.addr, tc.info)
		addr := Address(tc.addr)
		c.Check(addr.IsChain(THORChain), Equals, true, info)
		c.Check(addr.IsPayable(THORChain), Equals, tc.payable, info)
	}
}

// TestIsPayableBCHDOGE checks that IsPayable accepts a BCH address that
// converts to this network's cashaddr, as prepareTxOutItem does before queueing
// the outbound, and a DOGE address that passes the UTXO signer's decoding: this
// network's params, a round trip to the same string, and no pay-to-pubkey.
// IsChain accepts all of them.
func (s *AddressSuite) TestIsPayableBCHDOGE(c *C) {
	priv, _ := btcec.PrivKeyFromBytes(testProgram(32))
	compressed := priv.PubKey().SerializeCompressed()
	hash := bchutil.Hash160(compressed)

	bchParams, otherBCHParams := &bchchaincfg.MainNetParams, &bchchaincfg.RegressionNetParams
	dogeParams, otherDOGEParams := &dogchaincfg.MainNetParams, &dogchaincfg.RegressionNetParams
	if CurrentChainNetwork == MockNet {
		bchParams, otherBCHParams = otherBCHParams, bchParams
		dogeParams, otherDOGEParams = otherDOGEParams, dogeParams
	}
	bch := func(params *bchchaincfg.Params) string {
		addr, err := bchutil.NewAddressPubKeyHash(hash, params)
		c.Assert(err, IsNil)
		return addr.String()
	}
	bchLegacy := func(params *bchchaincfg.Params) string {
		addr, err := bchutil.NewLegacyAddressPubKeyHash(hash, params)
		c.Assert(err, IsNil)
		return addr.String()
	}
	doge := func(params *dogchaincfg.Params) string {
		addr, err := dogutil.NewAddressPubKeyHash(hash, params)
		c.Assert(err, IsNil)
		return addr.EncodeAddress()
	}
	pubKeyHex := hex.EncodeToString(compressed)
	uncompressedHex := hex.EncodeToString(priv.PubKey().SerializeUncompressed())

	for _, tc := range []struct {
		addr    string
		chain   Chain
		payable bool
		info    string
	}{
		{bch(bchParams), BCHChain, true, "cashaddr p2pkh"},
		{strings.ToUpper(bch(bchParams)), BCHChain, true, "cashaddr p2pkh, upper case"},
		{bchParams.CashAddressPrefix + ":" + bch(bchParams), BCHChain, true, "cashaddr with its prefix"},
		{bchLegacy(&bchchaincfg.MainNetParams), BCHChain, true, "mainnet legacy p2pkh"},
		{bchLegacy(&bchchaincfg.TestNet3Params), BCHChain, true, "testnet legacy p2pkh, converted to the same hash"},
		{bch(otherBCHParams), BCHChain, false, "another network's cashaddr"},
		{pubKeyHex, BCHChain, false, "compressed public key"},
		{uncompressedHex, BCHChain, false, "uncompressed public key"},
		{doge(dogeParams), DOGEChain, true, "p2pkh"},
		{doge(otherDOGEParams), DOGEChain, false, "another network's p2pkh"},
		{pubKeyHex, DOGEChain, false, "compressed public key"},
		{uncompressedHex, DOGEChain, false, "uncompressed public key"},
	} {
		info := Commentf("%s on %s (%s)", tc.addr, tc.chain, tc.info)
		addr := Address(tc.addr)
		c.Check(addr.IsChain(tc.chain), Equals, true, info)
		c.Check(addr.IsPayable(tc.chain), Equals, tc.payable, info)
		if tc.chain.Equals(BCHChain) && tc.payable {
			converted, err := ConvertToNewBCHAddressFormat(addr)
			c.Assert(err, IsNil, info)
			c.Check(converted.String(), Equals, bch(bchParams), info)
		}
	}
}

// TestIsPayable checks that IsPayable accepts only what the UTXO signer's
// decoder can pay, while IsChain stays permissive for every case.
func (s *AddressSuite) TestIsPayable(c *C) {
	// IsPayable decodes with the signer's params for the current network:
	// regtest on mocknet, mainnet on mainnet, stagenet and chainnet. Base58 and
	// LTC taproot addresses decode only under their own network's params.
	regtest := CurrentChainNetwork == MockNet
	mainParams := !regtest && CurrentChainNetwork != TestNet
	for _, tc := range []struct {
		addr    string
		chain   Chain
		payable bool
		info    string
	}{
		{"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", BTCChain, true, "p2wpkh v0"},
		{"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4", BTCChain, true, "p2wpkh v0, upper case"},
		{"bc1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3", BTCChain, true, "p2wsh v0"},
		{"bc1pfy63nact82mfmts5jv87p2uayxqs29gf8070td7kzhwzx6zc9ruq9u7xy7", BTCChain, true, "p2tr v1, bech32m"},
		{"1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gX", BTCChain, mainParams, "mainnet p2pkh"},
		{"3QJmV3qfvL9SuYo34YihAf3sRCW3qSinyC", BTCChain, mainParams, "mainnet p2sh"},
		{"tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx", BTCChain, true, "testnet p2wpkh v0"},
		{"mrX9vMRYLfVy1BnZbc5gZjuyaqH3ZW2ZHz", BTCChain, regtest, "testnet/regtest p2pkh"},
		{"bcrt1qqqnde7kqe5sf96j6zf8jpzwr44dh4gkd3ehaqh", BTCChain, true, "regtest p2wpkh v0"},
		// Valid checksums that btcutil.DecodeAddress rejects.
		{"bc1rsqsdv43tvudk96d84prp78qlpdfu5w7z2fz83", BTCChain, false, "hash160 without the witness version: v3, 19-byte program, non-zero padding (mainnet inbound 0E1F3143…376F)"},
		{"bc1pw508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7k7grplx", BTCChain, false, "v1, 40-byte program, bech32"},
		{"BC1SW50QA3JX3S", BTCChain, false, "v16, bech32"},
		{"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kemeawh", BTCChain, false, "v0, bech32m"},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqh2y7hd", BTCChain, false, "v1, bech32"},
		{"BC1QR508D6QEJXTDG4Y5R3ZARVARYV98GJ9P", BTCChain, false, "v0, 16-byte program"},
		{"tb1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vpggkg4j", BTCChain, false, "v1, non-zero padding"},
		{"tb1rsqsdv43tvudk96d84prp78qlpdfu5w7j4w3vl", BTCChain, false, "testnet hash160 without the witness version"},
		{"tb1zqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusq3rqjsh", BTCChain, false, "testnet v2, bech32m"},
		{"tb1qrsqsdv43tvudk96d84prp78qlpdfu5w7k4nzf4", BTCChain, true, "testnet p2wpkh v0, same hash160"},
		// btcutil decodes this as v0 P2WPKH, which re-encodes as bc1q…; the
		// signer's round-trip check rejects it.
		{segwitTestAddress(c, "bc", 1, testProgram(20), true), BTCChain, false, "v1, 20-byte program, bech32m"},
		{segwitTestAddress(c, "ltc", 0, testProgram(20), false), LTCChain, true, "p2wpkh v0"},
		{segwitTestAddress(c, "ltc", 0, testProgram(32), false), LTCChain, true, "p2wsh v0"},
		{segwitTestAddress(c, "ltc", 1, testProgram(32), true), LTCChain, mainParams, "p2tr v1, bech32m"},
		{segwitTestAddress(c, "rltc", 1, testProgram(32), true), LTCChain, regtest, "regtest p2tr v1, bech32m"},
		{segwitTestAddress(c, "tltc", 1, testProgram(32), true), LTCChain, false, "testnet4 p2tr v1: no deployed signer uses testnet4 params"},
		{segwitTestAddress(c, "tltc", 0, testProgram(20), false), LTCChain, true, "testnet4 p2wpkh v0: v0 decodes under any prefix"},
		{segwitTestAddress(c, "rltc", 0, testProgram(20), false), LTCChain, true, "regtest p2wpkh v0"},
		// Valid checksums that ltctxscript.DecodeAddress rejects.
		{segwitTestAddress(c, "ltc", 2, testProgram(32), true), LTCChain, false, "v2, bech32m"},
		{segwitTestAddress(c, "ltc", 16, testProgram(2), true), LTCChain, false, "v16, bech32m"},
		{segwitTestAddress(c, "ltc", 1, testProgram(32), false), LTCChain, false, "v1, bech32"},
		{segwitTestAddress(c, "ltc", 0, testProgram(16), false), LTCChain, false, "v0, 16-byte program"},
		{segwitTestAddress(c, "ltc", 0, testProgram(20), true), LTCChain, false, "v0, bech32m"},
		{segwitTestAddress(c, "ltc", 1, testProgram(20), true), LTCChain, false, "v1, 20-byte program, bech32m"},
		// Other chains: IsPayable is IsChain.
		{"0x90f2b1ae50e6018230e90a33f98c7844a0ab635a", ETHChain, true, "eth"},
		{"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", ETHChain, false, "btc address on eth"},
	} {
		info := Commentf("%s on %s (%s)", tc.addr, tc.chain, tc.info)
		addr, err := NewAddress(tc.addr)
		c.Assert(err, IsNil, info)
		c.Check(addr.IsChain(tc.chain), Equals, tc.chain != ETHChain || tc.payable, info)
		c.Check(addr.IsPayable(tc.chain), Equals, tc.payable, info)
	}
}

// TestAddressEqualsXMRIsCaseSensitive documents that case is part of Monero
// base58 address identity.
func (s *AddressSuite) TestAddressEqualsXMRIsCaseSensitive(c *C) {
	original := Address("4abcDEF")
	caseVariant := Address("4Abcdef")

	c.Check(AddressEquals(XMRChain, original, original), Equals, true)
	c.Check(AddressEquals(XMRChain, original, caseVariant), Equals, false)
	c.Check(AddressEquals(XMRChain, original, Address(" "+original.String())), Equals, false)
}

// TestAddressEqualsNonXMRPreservesLegacyBehavior protects the case-insensitive
// fallback used before the chain-aware helper was introduced.
func (s *AddressSuite) TestAddressEqualsNonXMRPreservesLegacyBehavior(c *C) {
	c.Check(AddressEquals(BTCChain, Address("legacyAddress"), Address("LEGACYaddress")), Equals, true)
}

// TestEquivalentAddressesDefersToAddressEquals documents that off the Zcash
// path the equivalence is exactly AddressEquals - notably the case-sensitive
// Monero comparison.
func (s *AddressSuite) TestEquivalentAddressesDefersToAddressEquals(c *C) {
	c.Check(EquivalentAddresses(XMRChain, Address("4abcDEF"), Address("4abcDEF")), Equals, true)
	c.Check(EquivalentAddresses(XMRChain, Address("4abcDEF"), Address("4Abcdef")), Equals, false)
	c.Check(EquivalentAddresses(BTCChain, Address("legacyAddress"), Address("LEGACYaddress")), Equals, true)
	c.Check(EquivalentAddresses(BTCChain, Address("legacyAddress"), Address("other")), Equals, false)
}

func (s *AddressSuite) TestAddress(c *C) {
	c.Assert(AllChains, HasLen, 20)

	c.Check(Address("").IsEmpty(), Equals, true)
	c.Check(NoAddress.Equals(Address("")), Equals, true)

	var notMockNet ChainNetwork
	switch CurrentChainNetwork {
	case StageNet:
		notMockNet = StageNet
	case ChainNet:
		notMockNet = ChainNet
	default:
		notMockNet = MainNet
	}

	addr, err := NewAddress("")
	c.Assert(err, IsNil)
	c.Assert(addr.String(), Equals, "")

	testCases := []struct {
		Address    string
		Chain      Chain  // chain to be checked against
		Chains     Chains // chains that also pass IsChain
		Network    ChainNetwork
		Info       string
		ShouldFail bool
	}{
		{
			Address:    "1lejrrtta9cgr49fuh7ktu3sddhe0ff7wenlpn6",
			ShouldFail: true,
		},
		{
			Address:    "bogus",
			ShouldFail: true,
		},
		{
			Address: "thor1kljxxccrheghavaw97u78le6yy3sdj7h696nl4",
			Chain:   THORChain,
			Network: notMockNet,
		},
		{
			Address: "tthor1x6m28lezv00ugcahqv5w2eagrm9396j2gf6zjpd4auf9mv4h",
			Chain:   THORChain,
			Network: MockNet,
		},
		{
			Address: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
			Chain:   ETHChain,
			Network: CurrentChainNetwork,
		},
		{
			Address:    "0x90f2b1ae50e6018230e90a33f98c7844a0ab635aaaaaaaaa",
			ShouldFail: true,
			Info:       "invalid length",
		},
		{
			Address:    "0x90f2b1ae50e6018230e90a33f98c7844a0ab63zz",
			ShouldFail: true,
			Info:       "invalid hex string",
		},
		{
			Address: "1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gX",
			Chain:   BTCChain,
			Chains:  Chains{BCHChain},
			Network: notMockNet,
			Info:    "mainnet p2pkh",
		},
		{
			Address: "mrX9vMRYLfVy1BnZbc5gZjuyaqH3ZW2ZHz",
			Chain:   BTCChain,
			Chains:  Chains{LTCChain, DOGEChain, BCHChain},
			Network: MockNet,
			Info:    "testnet p2pkh",
		},
		{
			Address: "12MzCDwodF9G1e7jfwLXfR164RNtx4BRVG",
			Chain:   BTCChain,
			Chains:  Chains{BCHChain},
			Network: notMockNet,
			Info:    "mainnet p2pkh",
		},
		{
			Address: "3QJmV3qfvL9SuYo34YihAf3sRCW3qSinyC",
			Chain:   BTCChain,
			Chains:  Chains{BCHChain},
			Network: notMockNet,
			Info:    "mainnet p2sh",
		},
		{
			Address: "3NukJ6fYZJ5Kk8bPjycAnruZkE5Q7UW7i8",
			Chain:   BTCChain,
			Chains:  Chains{BCHChain},
			Network: notMockNet,
			Info:    "mainnet p2sh",
		},
		{
			Address: "2NBFNJTktNa7GZusGbDbGKRZTxdK9VVez3n",
			Chain:   BTCChain,
			Chains:  Chains{BCHChain, DOGEChain},
			Network: MockNet,
			Info:    "mocknet p2sh",
		},
		{
			Address:    "02192d74d0cb94344c9569c2e77901573d8d7903c3ebec3a957724895dca52c6b4",
			ShouldFail: true,
			Info:       "mainnet p2pk compressed (0x02), UTXO SignTx unable to sign for (not a THORChain-supported format)",
		},
		{
			Address:    "03b0bd634234abbb1ba1e986e884185c61cf43e001f9137f23c2c409273eb16e65",
			ShouldFail: true,
			Info:       "mainnet p2pk compressed (0x03), UTXO SignTx unable to sign for (not a THORChain-supported format)",
		},
		{
			Address: "0411db93e1dcdb8a016b49840f8c53bc1eb68a382e97b1482ecad7b148a6909a5cb2" +
				"e0eaddfb84ccf9744464f82e160bfa9b8b64f9d4c03f999b8643f656b412a3",
			ShouldFail: true,
			Info:       "mainnet p2pk uncompressed (0x04), UTXO SignTx unable to sign for (not a THORChain-supported format)",
		},
		{
			Address: "06192d74d0cb94344c9569c2e77901573d8d7903c3ebec3a957724895dca52c6b4" +
				"0d45264838c0bd96852662ce6a847b197376830160c6d2eb5e6a4c44d33f453e",
			ShouldFail: true,
			Info:       "mainnet p2pk hybrid (0x06), UTXO SignTx unable to sign for (not a THORChain-supported format)",
		},
		{
			Address: "07b0bd634234abbb1ba1e986e884185c61cf43e001f9137f23c2c409273eb16e65" +
				"37a576782eba668a7ef8bd3b3cfb1edb7117ab65129b8a2e681f3c1e0908ef7b",
			ShouldFail: true,
			Info:       "mainnet p2pk hybrid (0x07), UTXO SignTx unable to sign for (not a THORChain-supported format)",
		},
		{
			Address: "BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4",
			Chain:   BTCChain,
			Chains:  Chains{DOGEChain},
			Network: notMockNet,
			Info:    "segwit mainnet p2wpkh v0",
		},
		{
			Address: "bc1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3",
			Chain:   BTCChain,
			Chains:  Chains{DOGEChain},
			Network: notMockNet,
			Info:    "segwit mainnet p2wsh v0",
		},
		{
			Address: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
			Chain:   BTCChain,
			Chains:  Chains{DOGEChain},
			Network: MockNet,
			Info:    "segwit mocknet p2wpkh v0",
		},
		{
			Address: "tb1qqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesrxh6hy",
			Chain:   BTCChain,
			Chains:  Chains{DOGEChain},
			Network: MockNet,
			Info:    "segwit mocknet p2wsh witness v0",
		},
		{
			Address: "bc1pw508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7k7grplx",
			Chain:   BTCChain,
			Network: notMockNet,
			Info:    "segwit mainnet witness v1",
		},
		{
			Address: "BC1SW50QA3JX3S",
			Chain:   BTCChain,
			Network: notMockNet,
			Info:    "segwit mainnet witness v16",
		},
		{
			Address: "bcrt1qqqnde7kqe5sf96j6zf8jpzwr44dh4gkd3ehaqh",
			Chain:   BTCChain,
			Chains:  Chains{DOGEChain},
			Network: MockNet,
		},
		{
			Address: "bc1pfy63nact82mfmts5jv87p2uayxqs29gf8070td7kzhwzx6zc9ruq9u7xy7",
			Chain:   BTCChain,
			Network: notMockNet,
			Info:    "Taproot mainnet (bech32m)",
		},
		{
			Address: "tc1qw508d6qejxtdg4y5r3zarvary0c5xw7kg3g4ty",
			Network: CurrentChainNetwork,
			Info:    "segwit invalid hrp bech32 succeed but IsChain fails",
		},
		{
			Address: "rQwpQ54X5gJyLGg4QGp3HSkjdf3u37NqiZ",
			Chain:   XRPChain,
			Network: CurrentChainNetwork,
			Info:    "Valid XRP address",
		},
		{
			Address: "r4KYDZBbcAaJJ5MQPwRR9apJ2p5EBz8bq8",
			Chain:   XRPChain,
			Network: CurrentChainNetwork,
			Info:    "Valid XRP address",
		},
		{
			Address:    "r4KYDZBbcAaJJ5MQPwRR9apJ2p5EBz8bq",
			ShouldFail: true,
			Info:       "XRP address that decodes, but has incorrect checksum",
		},
		{
			Address: "TKSrg7Ffs81r8QsLMfqRHG82hbFYz2Bw5W",
			Chain:   TRONChain,
			Network: CurrentChainNetwork,
		},
		{
			Address: "mtyBWSzMZaCxJ1xy9apJBZzXz648BZrpJg",
			Chain:   DOGEChain,
			Chains:  Chains{BTCChain, BCHChain, LTCChain},
			Network: MockNet,
		},
		{
			Address: "cosmos1vx6vkpn8mgk7tfv3x6n8kaypw080pa46lf7kjw",
			Chain:   GAIAChain,
			Network: CurrentChainNetwork,
		},
		{
			Address: "noble1vx6vkpn8mgk7tfv3x6n8kaypw080pa46h2t72q",
			Chain:   NOBLEChain,
			Network: CurrentChainNetwork,
		},
		{
			Address: "t1bgJzZzNhbXEgFcRo9XmJHdLadhEAbzFbh",
			Chain:   ZECChain,
			Network: notMockNet,
			Info:    "p2pkh address",
		},
		{
			Address: "t3cNKv7UpFVqcmRJrvFCMiuzGj9ywpKtDP5",
			Chain:   ZECChain,
			Network: notMockNet,
			Info:    "p2sh address",
		},
		{
			Address: "tex1cd8heyc2v8fwe7q78m88x7q9zs2fu82cth96vn",
			Chain:   ZECChain,
			Network: notMockNet,
			Info:    "tex address",
		},
		{
			Address: "tmTX4KQUn6G2jpVosTsqW9xJ6Bcn3hLu8Fx",
			Chain:   ZECChain,
			Network: MockNet,
			Info:    "p2pkh address",
		},
		{
			Address: "t2QMWxnax7xSzK7tbqzCQGYAuqeD7fkK7Mk",
			Chain:   ZECChain,
			Network: MockNet,
			Info:    "p2sh address",
		},
		{
			Address: "textest1cd8heyc2v8fwe7q78m88x7q9zs2fu82cje6vfg",
			Chain:   ZECChain,
			Network: MockNet,
			Info:    "tex address",
		},
		{
			Address: "0x3619ed62358db1c24fc0a180c6e2959cc79e22646c7cf3cb7ffa9cdeb0ab7698",
			Chain:   SUIChain,
			Network: CurrentChainNetwork,
		},
		{
			Address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
			Chain:   TAOChain,
			Network: CurrentChainNetwork,
			Info:    "SS58 address (Alice dev account)",
		},
		{
			Address: "addr1vyacmg042vn3r6g9e5uv25sjj4jmm27vewztphr9qrtafkgl35pq2",
			Chain:   ADAChain,
			Network: notMockNet,
		},
		{
			Address: "addr_test1vqacmg042vn3r6g9e5uv25sjj4jmm27vewztphr9qrtafkgyeqa00",
			Chain:   ADAChain,
			Network: MockNet,
		},
	}

	networks := []string{
		"testnet", "mainnet", "mocknet", "stagenet", "chainnet",
	}

	for _, tc := range testCases {
		info := fmt.Sprintf("'%s', (%s)", tc.Address, tc.Info)
		addr, err = NewAddress(tc.Address)
		if tc.ShouldFail {
			c.Assert(err, NotNil, Commentf(info))
			c.Assert(addr, Equals, NoAddress, Commentf(info))
			continue
		}

		// valid address
		c.Assert(err, IsNil)

		testChains := map[Chain]bool{}
		for _, chain := range append(tc.Chains, tc.Chain) {
			testChains[chain] = true
		}

		for chain := range testChains {
			for _, other := range AllChains {
				_, found := testChains[other]

				equal := false
				if chain.IsSubstrate() && other.IsSubstrate() {
					// different Substrate chains may use the same SS58 prefix
					// in MockNet and share the same address
					equal = chain.SS58Prefix() == other.SS58Prefix()
				} else {
					equal = chain.IsEVM() && other.IsEVM()
				}

				if found || equal {
					c.Assert(addr.IsChain(chain), Equals, true, Commentf("is %s: %s", chain, info))
					c.Assert(addr.GetNetwork(tc.Chain), Equals, tc.Network, Commentf("is %s: %s", networks[tc.Network], info))
				} else {
					c.Assert(addr.IsChain(other), Equals, false, Commentf("%s address matches %s, %s", chain, other, info))
				}
			}
		}

	}

	// Test invalid Noble address (wrong prefix)
	addr, err = NewAddress("cosmos1vx6vkpn8mgk7tfv3x6n8kaypw080pa46lf7kjw")
	c.Assert(err, IsNil)
	c.Check(addr.IsChain(NOBLEChain), Equals, false)

	// Test invalid GAIA address (wrong prefix)
	addr, err = NewAddress("noble1vx6vkpn8mgk7tfv3x6n8kaypw080pa46h2t72q")
	c.Assert(err, IsNil)
	c.Check(addr.IsChain(GAIAChain), Equals, false)
}

func (s *AddressSuite) TestAddressMapping(c *C) {
	// bech32
	addr, err := NewAddress("thor1x6m28lezv00ugcahqv5w2eagrm9396j2gf6zjpd4aulvagh5")
	c.Check(err, IsNil)
	mapped, err := addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(mapped.String(), Equals, "cosmos1x6m28lezv00ugcahqv5w2eagrm9396j2gf6zjpd4aulq9g5n")

	// evm
	addr, err = NewAddress("0x90f2b1ae50e6018230e90a33f98c7844a0ab635a")
	c.Check(err, IsNil)
	mapped, err = addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(mapped.String(), Equals, "cosmos1jretrtjsucqcyv8fpgelnrrcgjs2kc66pfx7w6")

	mapped, err = EVMNullAddress.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(mapped.String(), Equals, "cosmos1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqnrql8a")

	// segwit
	addr, err = NewAddress("bc1pfy63nact82mfmts5jv87p2uayxqs29gf8070td7kzhwzx6zc9ruq9u7xy7")
	c.Check(err, IsNil)
	mapped, err = addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(mapped.String(), Equals, "cosmos1pfy63nact82mfmts5jv87p2uayxqs29gf8070td7kzhwzx6zc9ruqdehkrz")

	// Non-bech32 chains (XRP, SOL, XMR, TRON, TAO, DOT) use hash-based mapping.
	addr, err = NewAddress("r4KYDZBbcAaJJ5MQPwRR9apJ2p5EBz8bq8")
	c.Check(err, IsNil)
	mapped, err = addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(len(mapped), Equals, 20)

	addr, err = NewAddress("TKSrg7Ffs81r8QsLMfqRHG82hbFYz2Bw5W")
	c.Check(err, IsNil)
	mapped, err = addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(len(mapped), Equals, 20)

	addr, err = NewAddress("BEcrPLugbAY1zEJGUNYgzcsxMi72rPeVwG6qKm96LK5g")
	c.Check(err, IsNil)
	mapped, err = addr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(len(mapped), Equals, 20)

	// SS58 addresses (TAO/DOT). Test determinism by mapping the same
	// address twice and asserting equality, plus that two distinct
	// SS58 addresses map to distinct AccAddresses.
	taoAddr, err := NewAddress("5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY")
	c.Check(err, IsNil)
	mappedTAO1, err := taoAddr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(len(mappedTAO1), Equals, 20)
	mappedTAO2, err := taoAddr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(mappedTAO1.Equals(mappedTAO2), Equals, true)

	dotAddr, err := NewAddress("5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty")
	c.Check(err, IsNil)
	mappedDOT, err := dotAddr.MappedAccAddress()
	c.Check(err, IsNil)
	c.Check(len(mappedDOT), Equals, 20)
	c.Check(mappedTAO1.Equals(mappedDOT), Equals, false)
}
