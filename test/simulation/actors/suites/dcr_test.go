package suites

import (
	rand "math/rand/v2"
	"testing"

	acommon "gitlab.com/thorchain/thornode/v3/test/simulation/actors/common"
)

func TestDCRCoverageRespectsEnabledFlag(t *testing.T) {
	prev := acommon.DCRChainEnabled()
	defer acommon.SetDCRChainEnabled(prev)

	acommon.SetDCRChainEnabled(false)
	disabledNames := actorNames(DCRCoverage(rand.New(rand.NewPCG(1, 2))))
	if disabledNames["VerifyLP-DCR.DCR"] {
		t.Fatal("expected DCRCoverage to be empty when DCR is disabled")
	}

	acommon.SetDCRChainEnabled(true)
	names := actorNames(DCRCoverage(rand.New(rand.NewPCG(1, 2))))
	for _, want := range []string{
		"VerifyLP-DCR.DCR",
		"Swap DCR.DCR => BTC.BTC",
		"Swap ETH.ETH => DCR.DCR",
		"SwapMemoless DCR.DCR => BTC.BTC",
		"SwapMemoless DCR.DCR => ETH.ETH",
		"WithdrawLP-DCR.DCR",
	} {
		if !names[want] {
			t.Fatalf("expected actor %q in DCR coverage suite", want)
		}
	}
}

func TestSwapsIncludeDeterministicDCRRoutesWhenEnabled(t *testing.T) {
	prev := acommon.DCRChainEnabled()
	defer acommon.SetDCRChainEnabled(prev)

	acommon.SetDCRChainEnabled(true)
	names := actorNames(Swaps(rand.New(rand.NewPCG(7, 9))))
	for _, want := range []string{
		"Swap DCR.DCR => BTC.BTC",
		"Swap ETH.ETH => DCR.DCR",
	} {
		if !names[want] {
			t.Fatalf("expected deterministic DCR swap actor %q in Swaps suite", want)
		}
	}
}
