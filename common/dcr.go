package common

import (
	"fmt"

	dcrchaincfg "github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/txscript/v4/stdaddr"
)

const dcrMaxAddressLength = 64

var (
	dcrMainNetParams  = dcrchaincfg.MainNetParams()
	dcrTestNet3Params = dcrchaincfg.TestNet3Params()
	dcrRegNetParams   = dcrchaincfg.RegNetParams()

	// dcrAddrParams are the Decred networks whose canonical version-0 P2PKH
	// and P2SH addresses are recognized by THORChain.
	dcrAddrParams = []*dcrchaincfg.Params{
		dcrMainNetParams,
		dcrTestNet3Params,
		dcrRegNetParams,
	}
)

// dcrChainParamsForNetwork maps a THORChain ChainNetwork to the Decred network
// parameters it signs on: MainNet, StageNet, and ChainNet use Decred mainnet,
// TestNet uses testnet3, and MockNet uses regnet.
func dcrChainParamsForNetwork(cn ChainNetwork) *dcrchaincfg.Params {
	switch cn {
	case MockNet:
		return dcrRegNetParams
	case TestNet:
		return dcrTestNet3Params
	case MainNet, StageNet, ChainNet:
		return dcrMainNetParams
	default:
		return nil
	}
}

// dcrNetworkParams returns the Decred network parameters for CurrentChainNetwork.
func dcrNetworkParams() *dcrchaincfg.Params {
	if params := dcrChainParamsForNetwork(CurrentChainNetwork); params != nil {
		return params
	}
	return dcrMainNetParams
}

// decodeDCRAddressForParams decodes a canonical version-0 Decred P2PKH ECDSA
// secp256k1 (Ds/Ts/Rs) or P2SH (Dc/Tc/Rc) Base58Check address for a specific
// Decred network. Bare P2PK (Dk), Ed25519 (De), Schnorr (DS), and non-canonical
// encodings are rejected.
func decodeDCRAddressForParams(address string, params *dcrchaincfg.Params) (stdaddr.Address, bool) {
	if params == nil || address == "" || len(address) > dcrMaxAddressLength {
		return nil, false
	}
	decoded, err := stdaddr.DecodeAddress(address, params)
	if err != nil {
		return nil, false
	}
	switch decoded.(type) {
	case *stdaddr.AddressPubKeyHashEcdsaSecp256k1V0, *stdaddr.AddressScriptHashV0:
	default:
		return nil, false
	}
	if decoded.String() != address {
		return nil, false
	}
	return decoded, true
}

// decodeDCRAddress decodes a canonical version-0 Decred P2PKH ECDSA secp256k1
// or P2SH Base58Check address across all supported Decred networks.
func decodeDCRAddress(address string) (stdaddr.Address, *dcrchaincfg.Params, bool) {
	if address == "" || len(address) > dcrMaxAddressLength {
		return nil, nil, false
	}
	for _, params := range dcrAddrParams {
		if decoded, ok := decodeDCRAddressForParams(address, params); ok {
			return decoded, params, true
		}
	}
	return nil, nil, false
}

// IsValidDCRAddress reports whether address is a canonical version-0 Decred
// P2PKH (ECDSA secp256k1) or P2SH address for any supported Decred network.
func IsValidDCRAddress(address string) bool {
	_, _, ok := decodeDCRAddress(address)
	return ok
}

// dcrAddressPayable reports whether address is a canonical version-0 Decred
// P2PKH (Ds/Rs/Ts) or P2SH (Dc/Rc/Tc) address for CurrentChainNetwork.
func dcrAddressPayable(address string) bool {
	_, ok := decodeDCRAddressForParams(address, dcrNetworkParams())
	return ok
}

// deriveDCRAddressFromPubKey derives a canonical Decred version-0 ECDSA
// secp256k1 P2PKH address using Decred's BLAKE-256r14 + RIPEMD-160 Hash160
// (never SHA-256).
func deriveDCRAddressFromPubKey(pubKeyBytes []byte, cn ChainNetwork) (string, error) {
	if len(pubKeyBytes) != 33 {
		return "", fmt.Errorf("invalid compressed secp256k1 pubkey length %d", len(pubKeyBytes))
	}
	params := dcrChainParamsForNetwork(cn)
	if params == nil {
		params = dcrMainNetParams
	}
	pkAddr, err := stdaddr.NewAddressPubKeyEcdsaSecp256k1V0Raw(pubKeyBytes, params)
	if err != nil {
		return "", fmt.Errorf("fail to create decred pubkey address: %w", err)
	}
	return pkAddr.AddressPubKeyHash().String(), nil
}
