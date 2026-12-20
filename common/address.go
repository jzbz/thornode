package common

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	xrp "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcutil"
	"github.com/btcsuite/btcutil/bech32"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkbech32 "github.com/cosmos/cosmos-sdk/types/bech32"
	dogchaincfg "github.com/eager7/dogd/chaincfg"
	"github.com/eager7/dogutil"
	eth "github.com/ethereum/go-ethereum/common"
	bchchaincfg "github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchutil"
	ltcchaincfg "github.com/ltcsuite/ltcd/chaincfg"
	"github.com/ltcsuite/ltcutil"
	"github.com/mr-tron/base58"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/zcash"
	ltctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/ltcd-txscript"
	"gitlab.com/thorchain/thornode/v3/common/crypto/ss58"

	"gitlab.com/thorchain/thornode/v3/common/cosmos"

	adacommon "github.com/blinklabs-io/gouroboros/ledger/common"
)

type Address string

const (
	NoAddress       = Address("")
	NoopAddress     = Address("noop")
	EVMNullAddress  = Address("0x0000000000000000000000000000000000000000")
	GaiaZeroAddress = Address("cosmos100000000000000000000000000000000708mjz")
	// TreasuryAddress is defined in address_treasury_*.go with build tags for network-specific addresses
)

var alphaNumRegex = regexp.MustCompile("^[:_A-Za-z0-9]*$")

// NewAddress create a new Address. Supports ETH/bech2/BTC/LTC/BCH/DOGE/XRP/XMR.
func NewAddress(address string) (Address, error) {
	if len(address) == 0 {
		return NoAddress, nil
	}

	if !alphaNumRegex.MatchString(address) {
		return NoAddress, fmt.Errorf("address format not supported: %s", address)
	}

	// Check is tron address
	if IsValidTRONAddress(address) {
		return Address(address), nil
	}

	if IsValidADAAddress(address) {
		return Address(address), nil
	}

	// Check is eth address
	if eth.IsHexAddress(address) {
		return Address(address), nil
	}

	// Check bech32 addresses, would succeed any string bech32 encoded (e.g. GAIA)
	_, _, err := bech32.Decode(address)
	if err == nil {
		return Address(address), nil
	}

	// Check is xrp address
	if IsValidXRPAddress(address) {
		return Address(address), nil
	}

	// Check is sol address
	if IsValidSOLAddress(address) {
		return Address(address), nil
	}

	// Check is xmr address
	if IsValidXMRAddress(address) {
		return Address(address), nil
	}

	if IsValidZECAddress(address) {
		return Address(address), nil
	}

	if IsValidSUIAddress(address) {
		return Address(address), nil
	}

	if IsValidTAOAddress(address) {
		return Address(address), nil
	}

	if IsValidDOTAddress(address) {
		return Address(address), nil
	}

	if IsValidDCRAddress(address) {
		return Address(address), nil
	}

	// Network-specific (with build tags) address checking.
	return newAddress(address)
}

func IsValidXRPAddress(address string) bool {
	// checks checksum and returns prefix (1 byte, 0x00) + account id (20 bytes)
	decoded, err := xrp.Base58CheckDecode(address)
	if err != nil {
		return false
	}

	return len(decoded) == 21 && decoded[0] == 0x00
}

func IsValidTRONAddress(address string) bool {
	if len(address) != 34 || address[:1] != "T" {
		return false
	}

	// prefix (1 byte, 0x41) + address (20 bytes) + checksum (4 bytes)
	decoded, err := base58.Decode(address)
	return err == nil && len(decoded) == 25 && decoded[0] == 0x41
}

func IsValidSOLAddress(address string) bool {
	decoded, err := base58.Decode(address)
	if err != nil {
		return false
	}

	return len(decoded) == 32
}

func IsValidTAOAddress(address string) bool {
	prefix, _, err := ss58.Decode(address)
	if err != nil {
		return false
	}
	return prefix == TAOChain.SS58Prefix()
}

func IsValidDOTAddress(address string) bool {
	prefix, _, err := ss58.Decode(address)
	if err != nil {
		return false
	}
	return prefix == DOTChain.SS58Prefix()
}

func IsValidXMRAddress(address string) bool {
	// Standard addresses are 95/106 chars. Featured addresses are 97/108 chars.
	if len(address) != 95 && len(address) != 106 && len(address) != 97 && len(address) != 108 {
		return false
	}
	return xmrAddressValid(address)
}

func IsValidZECAddress(address string) bool {
	// Zcash transparent addresses start with specific prefixes
	// Mainnet: t1 (P2PKH), t3 (P2SH), tex1
	// Testnet: tm (P2PKH), tn (P2SH), textest1
	for _, prefix := range []string{"t1", "t2", "t3", "tm", "tex1", "textest1"} {
		if strings.HasPrefix(address, prefix) {
			var network string
			switch prefix {
			case "t1", "t3", "tex1":
				network = "mainnet"
			case "t2", "tm", "textest1":
				network = "testnet3"
			}

			_, err := zcash.DecodeAddress(address, network)
			return err == nil
		}
	}
	return false
}

func IsValidSUIAddress(address string) bool {
	if len(address) != 66 || address[:2] != "0x" {
		return false
	}
	_, err := hex.DecodeString(address[2:])
	return err == nil
}

func IsValidADAAddress(address string) bool {
	if !strings.HasPrefix(address, "addr1") && !strings.HasPrefix(address, "addr_test1") {
		return false
	}
	_, err := adacommon.NewAddress(address)
	return err == nil
}

// IsValidBCHAddress determinate whether the address is a valid new BCH address format
func (addr Address) IsValidBCHAddress() bool {
	// Check mainnet other formats
	bchAddr, err := bchutil.DecodeAddress(addr.String(), &bchchaincfg.MainNetParams)
	if err == nil {
		switch bchAddr.(type) {
		case *bchutil.LegacyAddressPubKeyHash, *bchutil.LegacyAddressScriptHash:
			return false
		}
		return true
	}
	bchAddr, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.TestNet3Params)
	if err == nil {
		switch bchAddr.(type) {
		case *bchutil.LegacyAddressPubKeyHash, *bchutil.LegacyAddressScriptHash:
			return false
		}
		return true
	}
	bchAddr, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.RegressionNetParams)
	if err == nil {
		switch bchAddr.(type) {
		case *bchutil.LegacyAddressPubKeyHash, *bchutil.LegacyAddressScriptHash:
			return false
		}
		return true
	}
	return false
}

// ConvertToNewBCHAddressFormat convert the given BCH to new address format
func ConvertToNewBCHAddressFormat(addr Address) (Address, error) {
	if !addr.IsChain(BCHChain) {
		return NoAddress, fmt.Errorf("address(%s) is not BCH chain", addr)
	}
	network := CurrentChainNetwork
	var param *bchchaincfg.Params
	switch network {
	case MockNet:
		param = &bchchaincfg.RegressionNetParams
	case MainNet, StageNet, ChainNet:
		param = &bchchaincfg.MainNetParams
	}
	bchAddr, err := bchutil.DecodeAddress(addr.String(), param)
	if err != nil {
		return NoAddress, fmt.Errorf("fail to decode address(%s), %w", addr, err)
	}
	return getBCHAddress(bchAddr, param)
}

func getBCHAddress(address bchutil.Address, cfg *bchchaincfg.Params) (Address, error) {
	switch address.(type) {
	case *bchutil.LegacyAddressPubKeyHash, *bchutil.AddressPubKeyHash:
		h, err := bchutil.NewAddressPubKeyHash(address.ScriptAddress(), cfg)
		if err != nil {
			return NoAddress, fmt.Errorf("fail to convert to new pubkey hash address: %w", err)
		}
		return NewAddress(h.String())
	case *bchutil.LegacyAddressScriptHash, *bchutil.AddressScriptHash:
		h, err := bchutil.NewAddressScriptHashFromHash(address.ScriptAddress(), cfg)
		if err != nil {
			return NoAddress, fmt.Errorf("fail to convert to new address script hash address: %w", err)
		}
		return NewAddress(h.String())
	}
	return NoAddress, fmt.Errorf("invalid address type")
}

// IsPayable reports whether an output on chain can pay addr, by applying the checks
// that Bifrost's signer (or nativeTxOut, for THORChain) makes when it pays. IsChain
// only checks that addr has the form of an address on chain, so it accepts strings
// that can never be paid. Check IsPayable where a user names an address to be paid,
// so the inbound is refunded instead.
//
// IsChain itself stays permissive: it also runs on swaps already in the queue,
// on queued outbounds and in genesis validation, where rejecting a stored
// address would strand funds rather than refund them.
//
// IsPayable does not replace IsCurrentNetwork: the BTC and LTC decoders accept
// segwit v0, and for BTC taproot, under any network's prefix, so a testnet bech32
// address can still be payable on mainnet. The BCH decoder likewise accepts any
// network's legacy address, which converts to this network's cashaddr for the
// same hash.
func (addr Address) IsPayable(chain Chain) bool {
	if !addr.IsChain(chain) {
		return false
	}
	switch chain {
	case BTCChain:
		// Unlike IsChain, the segwit decoders of BTC and LTC check the witness
		// version, program length, padding bits and bech32/bech32m variant.
		decoded, err := btcutil.DecodeAddress(addr.String(), signerParamsBTC())
		return err == nil && signerAccepts(addr, decoded)
	case LTCChain:
		// ltctxscript.DecodeAddress is ltcutil plus taproot. Its taproot decoder
		// requires the params' own prefix, so a taproot address is payable only
		// on the network its prefix names.
		decoded, err := ltctxscript.DecodeAddress(addr.String(), signerParamsLTC())
		return err == nil && signerAccepts(addr, decoded)
	case BCHChain:
		// The signer never sees addr itself: prepareTxOutItem queues the
		// converted address. So a legacy address, or a cashaddr written with
		// its "bitcoincash:" prefix, is payable if it converts.
		_, err := ConvertToNewBCHAddressFormat(addr)
		return err == nil
	case DOGEChain:
		decoded, err := dogutil.DecodeAddress(addr.String(), signerParamsDOGE())
		return err == nil && signerAccepts(addr, decoded)
	case GAIAChain, NOBLEChain:
		return cosmosAddressPayable(addr)
	case THORChain:
		// nativeTxOut pays RUNE to toi.ToAddress.AccAddress(), which also
		// requires this network's account prefix. If that fails, the swap has
		// already executed and the user loses the output.
		_, err := addr.AccAddress()
		return err == nil
	case XMRChain:
		return xmrAddressPayable(addr.String())
	case DCRChain:
		return dcrAddressPayable(addr.String())
	}
	return true
}

// cosmosAddressPayable reports whether addr decodes as the Cosmos SDK's bank
// module decodes a MsgSend recipient: bech32, not bech32m, with no incomplete
// 5-bit group and a non-empty payload. The SDK decodes the recipient only when
// the transaction executes, so an outbound to an address it rejects is included
// in a block and fails there, costing the vault a fee on every signing attempt.
// IsChain has checked the prefix.
//
// The length rule is this check's own policy, not the SDK's: the SDK's default
// address verifier accepts payloads of 1 to 255 bytes. Only 20-byte account
// addresses and 32-byte module, contract and interchain account addresses are
// treated as payable; no standard account type uses another length, so a
// destination of another length is refunded rather than paid.
func cosmosAddressPayable(addr Address) bool {
	_, decoded, err := sdkbech32.DecodeAndConvert(addr.String())
	return err == nil && (len(decoded) == 20 || len(decoded) == 32)
}

// signerParamsBTC returns the params Bifrost's BTC signer decodes outbound
// addresses with on this network (getChainCfgBTC in bifrost/pkg/chainclients/utxo).
func signerParamsBTC() *chaincfg.Params {
	switch CurrentChainNetwork {
	case MockNet:
		return &chaincfg.RegressionNetParams
	case TestNet:
		return &chaincfg.TestNet3Params
	default: // MainNet, StageNet, ChainNet
		return &chaincfg.MainNetParams
	}
}

// signerParamsLTC returns the params Bifrost's LTC signer decodes outbound
// addresses with on this network (getChainCfgLTC in bifrost/pkg/chainclients/utxo).
func signerParamsLTC() *ltcchaincfg.Params {
	switch CurrentChainNetwork {
	case MockNet:
		return &ltcchaincfg.RegressionNetParams
	case TestNet:
		return &ltcchaincfg.TestNet4Params
	default: // MainNet, StageNet, ChainNet
		return &ltcchaincfg.MainNetParams
	}
}

// signerParamsDOGE returns the params Bifrost's DOGE signer decodes outbound
// addresses with on this network (getChainCfgDOGE in bifrost/pkg/chainclients/utxo).
func signerParamsDOGE() *dogchaincfg.Params {
	if CurrentChainNetwork == MockNet {
		return &dogchaincfg.RegressionNetParams
	}
	return &dogchaincfg.MainNetParams
}

// signerAccepts applies the UTXO signer's checks after a successful decode: the
// decoded address must re-encode to addr, ignoring case, and must not be a
// pay-to-pubkey address. The re-encoding check rejects, for example, a bech32m
// witness v1 address with a 20-byte program, which btcutil decodes as a v0
// P2WPKH address that encodes differently.
func signerAccepts(addr Address, decoded fmt.Stringer) bool {
	switch decoded.(type) {
	case *btcutil.AddressPubKey, *ltcutil.AddressPubKey, *dogutil.AddressPubKey:
		return false
	}
	return strings.EqualFold(decoded.String(), addr.String())
}

// Note that this can have false positives, such as being unable to distinguish between ETH and AVAX.
func (addr Address) IsChain(chain Chain) bool {
	if chain.IsEVM() {
		addrStr := addr.String()
		return len(addrStr) == 42 && addrStr[:2] == "0x"
	}
	switch chain {
	case XRPChain:
		return IsValidXRPAddress(addr.String())
	case TRONChain:
		return IsValidTRONAddress(addr.String())
	case GAIAChain:
		// Note: Gaia does not use a special prefix for testnet
		prefix, _, _ := bech32.Decode(addr.String())
		return prefix == "cosmos"
	case NOBLEChain:
		prefix, _, _ := bech32.Decode(addr.String())
		return prefix == "noble"
	case THORChain:
		prefix, _, _ := bech32.Decode(addr.String())
		return prefix == "thor" || prefix == "tthor" || prefix == "sthor" || prefix == "cthor"
	case BTCChain:
		prefix, _, err := bech32.Decode(addr.String())
		if err == nil && (prefix == "bc" || prefix == "tb") {
			return true
		}
		// Check mainnet other formats
		_, err = btcutil.DecodeAddress(addr.String(), &chaincfg.MainNetParams)
		if err == nil {
			return true
		}
		// Check testnet other formats
		_, err = btcutil.DecodeAddress(addr.String(), &chaincfg.TestNet3Params)
		if err == nil {
			return true
		}
		return false
	case LTCChain:
		// Check bech32 (segwit v0) and bech32m (taproot) addresses
		prefix, _, _, err := bech32.DecodeGeneric(addr.String())
		if err == nil && (prefix == "ltc" || prefix == "tltc" || prefix == "rltc") {
			return true
		}
		// Check mainnet other formats
		_, err = ltcutil.DecodeAddress(addr.String(), &ltcchaincfg.MainNetParams)
		if err == nil {
			return true
		}
		// Check testnet other formats
		_, err = ltcutil.DecodeAddress(addr.String(), &ltcchaincfg.TestNet4Params)
		if err == nil {
			return true
		}
		return false
	case BCHChain:
		// Check mainnet other formats
		_, err := bchutil.DecodeAddress(addr.String(), &bchchaincfg.MainNetParams)
		if err == nil {
			return true
		}
		// Check testnet other formats
		_, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.TestNet3Params)
		if err == nil {
			return true
		}
		// Check mocknet / regression other formats
		_, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.RegressionNetParams)
		if err == nil {
			return true
		}
		return false
	case DOGEChain:
		// Check mainnet other formats
		_, err := dogutil.DecodeAddress(addr.String(), &dogchaincfg.MainNetParams)
		if err == nil {
			return true
		}
		// Check testnet other formats
		_, err = dogutil.DecodeAddress(addr.String(), &dogchaincfg.TestNet3Params)
		if err == nil {
			return true
		}
		// Check mocknet / regression other formats
		_, err = dogutil.DecodeAddress(addr.String(), &dogchaincfg.RegressionNetParams)
		if err == nil {
			return true
		}
		return false
	case SOLChain:
		return IsValidSOLAddress(addr.String())
	case TAOChain:
		return IsValidTAOAddress(addr.String())
	case DOTChain:
		return IsValidDOTAddress(addr.String())
	case XMRChain:
		return IsValidXMRAddress(addr.String())
	case ZECChain:
		return IsValidZECAddress(addr.String())
	case SUIChain:
		return IsValidSUIAddress(addr.String())
	case ADAChain:
		return IsValidADAAddress(addr.String())
	case DCRChain:
		return IsValidDCRAddress(addr.String())
	default:
		return true // if THORNode don't specifically check a chain yet, assume its ok.
	}
}

// Note that this will always return ETHChain for an AVAXChain address,
// so perhaps only use it when determining a network (e.g. mainnet/testnet).
func (addr Address) GetChain() Chain {
	for _, chain := range []Chain{ETHChain, THORChain, BTCChain, LTCChain, BCHChain, DOGEChain, GAIAChain, AVAXChain, XRPChain, TRONChain, SOLChain, XMRChain, ZECChain, SUIChain, TAOChain, DOTChain, ADAChain, DCRChain} {
		if addr.IsChain(chain) {
			return chain
		}
	}
	return EmptyChain
}

// IsCurrentNetwork checks network compatibility for an already validated address.
// ZEC requires an exact network match; other chains use SoftEquals.
func (addr Address) IsCurrentNetwork(chain Chain) bool {
	if chain.Equals(ZECChain) {
		_, err := zcash.DecodeAddress(addr.String(), ZECNetworkName())
		return err == nil
	}
	if chain.Equals(DCRChain) {
		return dcrAddressPayable(addr.String())
	}
	return CurrentChainNetwork.SoftEquals(addr.GetNetwork(chain))
}

func (addr Address) GetNetwork(chain Chain) ChainNetwork {
	currentNetwork := CurrentChainNetwork
	mainNetPredicate := func() ChainNetwork {
		if currentNetwork == MockNet {
			return MainNet
		}
		return currentNetwork
	}
	// EVM addresses don't have different prefixes per network
	if chain.IsEVM() {
		return currentNetwork
	}
	switch chain {
	case THORChain:
		prefix, _, _ := bech32.Decode(addr.String())
		if strings.EqualFold(prefix, "thor") {
			return mainNetPredicate()
		}
		if strings.EqualFold(prefix, "tthor") {
			return MockNet
		}
		if strings.EqualFold(prefix, "sthor") {
			return StageNet
		}
		if strings.EqualFold(prefix, "cthor") {
			return ChainNet
		}
	case BTCChain:
		prefix, _, _ := bech32.Decode(addr.String())
		switch prefix {
		case "bc":
			return mainNetPredicate()
		case "bcrt", "tb":
			return MockNet
		default:
			_, err := btcutil.DecodeAddress(addr.String(), &chaincfg.MainNetParams)
			if err == nil {
				return mainNetPredicate()
			}
			_, err = btcutil.DecodeAddress(addr.String(), &chaincfg.TestNet3Params)
			if err == nil {
				return MockNet
			}
			_, err = btcutil.DecodeAddress(addr.String(), &chaincfg.RegressionNetParams)
			if err == nil {
				return MockNet
			}
		}
	case LTCChain:
		// DecodeGeneric handles both bech32 (segwit v0) and bech32m (taproot)
		prefix, _, _, _ := bech32.DecodeGeneric(addr.String())
		switch prefix {
		case "ltc":
			return mainNetPredicate()
		case "rltc", "tltc":
			return MockNet
		default:
			_, err := ltcutil.DecodeAddress(addr.String(), &ltcchaincfg.MainNetParams)
			if err == nil {
				return mainNetPredicate()
			}
			_, err = ltcutil.DecodeAddress(addr.String(), &ltcchaincfg.TestNet4Params)
			if err == nil {
				return MockNet
			}
			_, err = ltcutil.DecodeAddress(addr.String(), &ltcchaincfg.RegressionNetParams)
			if err == nil {
				return MockNet
			}
		}
	case BCHChain:
		// Check mainnet other formats
		_, err := bchutil.DecodeAddress(addr.String(), &bchchaincfg.MainNetParams)
		if err == nil {
			return mainNetPredicate()
		}
		// Check testnet other formats
		_, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.TestNet3Params)
		if err == nil {
			return MockNet
		}
		// Check mocknet / regression other formats
		_, err = bchutil.DecodeAddress(addr.String(), &bchchaincfg.RegressionNetParams)
		if err == nil {
			return MockNet
		}
	case DOGEChain:
		// Check mainnet other formats
		_, err := dogutil.DecodeAddress(addr.String(), &dogchaincfg.MainNetParams)
		if err == nil {
			return mainNetPredicate()
		}
		// Check testnet other formats
		_, err = dogutil.DecodeAddress(addr.String(), &dogchaincfg.TestNet3Params)
		if err == nil {
			return MockNet
		}
		// Check mocknet / regression other formats
		_, err = dogutil.DecodeAddress(addr.String(), &dogchaincfg.RegressionNetParams)
		if err == nil {
			return MockNet
		}
	case SOLChain, SUIChain, TAOChain, DOTChain:
		return currentNetwork
	case XMRChain:
		if info, ok := xmrAddressInfoFromString(addr.String()); ok {
			if info.isFeatured {
				if !isSupportedFeaturedNetworkByte(info.networkByte) {
					return MockNet
				}
				if info.featuredSubaddress || (!info.featuredSubaddress && !info.featuredIntegrated && !info.featuredGuaranteed) {
					return mainNetPredicate()
				}
				return MockNet
			}
			switch info.networkByte {
			case xmrPrimaryNetworkByte, xmrIntegratedNetworkByte, xmrSubaddressNetworkByte:
				if currentNetwork == MockNet {
					return MockNet
				}
				return mainNetPredicate()
			}
			return MockNet
		}
	case ZECChain:
		// Determine network based on address prefix
		if !addr.IsChain(chain) {
			return currentNetwork
		}

		for _, prefix := range []string{"tex1", "t1", "t3", "textest1", "tm", "t2"} {
			if strings.HasPrefix(addr.String(), prefix) {
				switch prefix {
				case "t1", "t3", "tex1":
					return mainNetPredicate()
				case "t2", "tm", "textest1":
					return MockNet
				}
			}
		}
	case ADAChain:
		addrStr := addr.String()
		if strings.HasPrefix(addrStr, "addr1") {
			return mainNetPredicate()
		}

		if strings.HasPrefix(addrStr, "addr_test1") {
			return MockNet
		}
	case DCRChain:
		_, params, ok := decodeDCRAddress(addr.String())
		if !ok {
			return currentNetwork
		}
		switch params {
		case dcrMainNetParams:
			return mainNetPredicate()
		case dcrRegNetParams, dcrTestNet3Params:
			return MockNet
		}
	}
	return currentNetwork
}

func (addr Address) AccAddress() (cosmos.AccAddress, error) {
	return cosmos.AccAddressFromBech32(addr.String())
}

func (addr Address) Equals(addr2 Address) bool {
	return strings.EqualFold(addr.String(), addr2.String())
}

// AddressEquals compares addresses using the identity rules of their chain.
// Monero and Decred base58 encodings are case-sensitive; legacy chains retain
// Address.Equals.
func AddressEquals(chain Chain, addr, addr2 Address) bool {
	if chain.Equals(XMRChain) || chain.Equals(DCRChain) {
		return addr.String() == addr2.String()
	}
	return addr.Equals(addr2)
}

// EquivalentAddresses reports whether two addresses name the same destination
// on the given chain, allowing for chain specific alternative encodings of the
// same address.
//
// Zcash TEX and P2PKH encodings identify the same destination.
func EquivalentAddresses(chain Chain, addr, addr2 Address) bool {
	if AddressEquals(chain, addr, addr2) {
		return true
	}
	if !chain.Equals(ZECChain) {
		return false
	}
	return texAddressOrSelf(addr).Equals(texAddressOrSelf(addr2))
}

// texAddressOrSelf returns the tex encoding of a Zcash P2PKH address, or the
// address unchanged when it has no tex form (it may already be one).
func texAddressOrSelf(addr Address) Address {
	tex, err := addr.ToTexAddress()
	if err != nil {
		return addr
	}
	return tex
}

func (addr Address) IsEmpty() bool {
	return strings.TrimSpace(addr.String()) == ""
}

func (addr Address) IsNoop() bool {
	return addr.Equals(NoopAddress)
}

func (addr Address) String() string {
	return string(addr)
}

func (addr Address) MappedAccAddress() (cosmos.AccAddress, error) {
	if addr.GetChain().IsEVM() {
		return cosmos.AccAddressFromHexUnsafe(
			strings.TrimPrefix(addr.String(), "0x"),
		)
	}

	// Non-bech32 chains (XMR, SOL, XRP, TRON, TAO, DOT, DCR): hash the address to a
	// deterministic 20-byte AccAddress since there is no natural bech32 mapping.
	chain := addr.GetChain()
	if chain.Equals(XMRChain) || chain.Equals(SOLChain) || chain.Equals(XRPChain) || chain.Equals(TRONChain) || chain.Equals(TAOChain) || chain.Equals(DOTChain) || chain.Equals(DCRChain) {
		hash := sha256.Sum256([]byte(addr.String()))
		return cosmos.AccAddress(hash[:20]), nil
	}

	_, data, err := bech32.Decode(addr.String())
	if err != nil {
		return nil, err
	}
	encoded, err := bech32.Encode(sdk.GetConfig().GetBech32AccountAddrPrefix(), data)
	if err != nil {
		return nil, err
	}

	return cosmos.AccAddressFromBech32(encoded)
}

// Canonical normalizes supported alternative address encodings to the form used
// internally for storage and matching. Chain-specific conversions belong here
// so callers do not need to handle each encoding themselves.
//
// It currently converts Zcash TEX addresses to transparent addresses on the
// current network. If no conversion applies or conversion fails, it returns the
// original address. It does not validate addresses.
func (addr Address) Canonical() Address {
	if strings.HasPrefix(addr.String(), "tex") {
		if converted, err := ConvertToZECTransparentAddress(addr); err == nil {
			return converted
		}
	}
	return addr
}

// ConvertToZECTransparentAddress converts a Zcash TEX address to its Base58Check
// P2PKH encoding on the current network: t1 on mainnet, or tm on mocknet.
func ConvertToZECTransparentAddress(addr Address) (Address, error) {
	addrStr := addr.String()
	if !strings.HasPrefix(addrStr, "tex") {
		return NoAddress, fmt.Errorf("address(%s) is not a TEX address", addr)
	}

	zecAddr, err := zcash.DecodeAddress(addrStr, ZECNetworkName())
	if err != nil {
		return NoAddress, fmt.Errorf("fail to decode ZEC address(%s): %w", addr, err)
	}
	return Address(zecAddr.String()), nil
}

// ZECNetworkName returns the Zcash address network for the current build:
// testnet3 on mocknet, mainnet otherwise.
func ZECNetworkName() string {
	if CurrentChainNetwork == MockNet {
		return "testnet3"
	}
	return "mainnet"
}

// ToTexAddress returns the tex address for a Zcash P2PKH address
func (addr Address) ToTexAddress() (Address, error) {
	addrStr := addr.String()

	if !addr.IsChain(ZECChain) {
		return NoAddress, fmt.Errorf("%s is no Zcash address", addrStr)
	}

	if addrStr[:2] != "t1" && addrStr[:2] != "tm" {
		return NoAddress, fmt.Errorf("%s is no P2PKH address", addrStr)
	}

	network := ZECNetworkName()
	prefix := "tex"
	if network == "testnet3" {
		prefix = "textest"
	}

	zecAddr, err := zcash.DecodeAddress(addrStr, network)
	if err != nil {
		return NoAddress, err
	}

	var bz []byte
	bz, err = bech32.ConvertBits(zecAddr.ScriptAddress(), 8, 5, true)
	if err != nil {
		return NoAddress, err
	}

	var texAddr string
	texAddr, err = bech32.EncodeM(prefix, bz)
	if err != nil {
		return NoAddress, err
	}

	return Address(texAddr), nil
}
