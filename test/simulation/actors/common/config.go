package common

import "gitlab.com/thorchain/thornode/v3/common"

////////////////////////////////////////////////////////////////////////////////////////
// Config
////////////////////////////////////////////////////////////////////////////////////////

var allSimChains = []common.Chain{
	common.AVAXChain,
	common.BASEChain,
	common.BCHChain,
	common.BTCChain,
	common.DOGEChain,
	common.ETHChain,
	common.GAIAChain,
	common.LTCChain,
	common.XRPChain,
	common.TRONChain,
	common.SOLChain,
	common.XMRChain,
	common.POLChain,
	common.ZECChain,
	common.DCRChain,
}

var (
	xmrEnabled = true
	dcrEnabled = false
	SimChains  = activeSimChains()
)

// SetXMRChainEnabled toggles whether generic simulation suites include XMR.
func SetXMRChainEnabled(enabled bool) {
	xmrEnabled = enabled
	SimChains = activeSimChains()
}

// XMRChainEnabled reports whether generic simulation suites currently include XMR.
func XMRChainEnabled() bool {
	return xmrEnabled
}

// SetDCRChainEnabled toggles whether generic simulation suites include DCR.
func SetDCRChainEnabled(enabled bool) {
	dcrEnabled = enabled
	SimChains = activeSimChains()
}

// DCRChainEnabled reports whether generic simulation suites currently include DCR.
func DCRChainEnabled() bool {
	return dcrEnabled
}

// activeSimChains returns the canonical simulation chain set filtered by opt-in flags.
func activeSimChains() []common.Chain {
	chains := make([]common.Chain, 0, len(allSimChains))
	for _, chain := range allSimChains {
		if !xmrEnabled && chain.Equals(common.XMRChain) {
			continue
		}
		if !dcrEnabled && chain.Equals(common.DCRChain) {
			continue
		}
		chains = append(chains, chain)
	}
	return chains
}

// MocknetValidatorNames names the mocknet cluster validators in the order of
// OpConfig.NodeUsers (mocknetValidatorMnemonics in cmd/mocknet.go). "dog" runs
// the thornode and bifrost compose services; the others run thornode-<name> and
// bifrost-<name>.
var MocknetValidatorNames = []string{"dog", "cat", "fox", "pig", "frog"}

// DivergentValidator is the validator whose bifrost
// build/docker/docker-compose.divergence.yml perturbs; the others keep the
// default environment.
const DivergentValidator = "cat"
