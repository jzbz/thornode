package suites

import (
	rand "math/rand/v2"

	"gitlab.com/thorchain/thornode/v3/common"
	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
	"gitlab.com/thorchain/thornode/v3/test/simulation/actors/core"
	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

// DCRCoverage exercises deterministic Decred L1 pool, swap, memoless swap, and LP withdrawal
// flows whenever DCR is enabled in the simulation profile (SIM_DCR=true / DCR_REQUIRED=1).
func DCRCoverage(rng *rand.Rand) *Actor {
	a := NewActor("DCRCoverage", rng)
	if !acommon.DCRChainEnabled() {
		return a
	}

	a.Append(core.NewVerifyLPActor(common.DCRAsset, rng))
	a.Append(core.NewSwapActor(common.DCRAsset, common.BTCAsset, rng))
	a.Append(core.NewSwapActor(common.ETHAsset, common.DCRAsset, rng))
	a.Append(core.NewSwapMemolessActor(common.DCRAsset, common.BTCAsset, core.MemolessTypeRef, rng))
	a.Append(core.NewSwapMemolessActor(common.DCRAsset, common.ETHAsset, core.MemolessTypeAmount, rng))
	a.Append(core.NewWithdrawLPActor(common.DCRAsset, rng))

	return a
}
