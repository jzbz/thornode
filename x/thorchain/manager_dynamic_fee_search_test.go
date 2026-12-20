package thorchain

import (
	"math"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// probesT builds completed one-epoch probes from bps → mean signal pairs.
func probesT(pairs ...uint64) []types.DynamicFeeProbe {
	var out []types.DynamicFeeProbe
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, types.DynamicFeeProbe{Bps: pairs[i], SignalSum: cosmos.NewUint(pairs[i+1]), Epochs: 1})
	}
	return out
}

func (s *DynamicFeeMgrSuite) TestNextSearchBps(c *C) {
	tenK := cosmos.NewUint(10_000)
	zero := cosmos.ZeroUint()
	for _, tc := range []struct {
		name       string
		probes     []types.DynamicFeeProbe
		floor, cei uint64
		deadband   cosmos.Uint
		best, next uint64
		done       bool
	}{
		{name: "floor measured → ceiling", probes: probesT(1, 100), floor: 1, cei: 20, deadband: zero, best: 1, next: 20},
		{name: "floor best → midpoint", probes: probesT(1, 100, 20, 50), floor: 1, cei: 20, deadband: zero, best: 1, next: 10},
		{name: "ceiling best → midpoint", probes: probesT(1, 100, 20, 150), floor: 1, cei: 20, deadband: zero, best: 20, next: 10},
		{name: "middle best → larger gap", probes: probesT(1, 100, 10, 200, 20, 150), floor: 1, cei: 20, deadband: zero, best: 10, next: 15},
		{name: "equal gaps → lower side", probes: probesT(10, 100, 15, 200, 20, 150), floor: 1, cei: 20, deadband: zero, best: 15, next: 12},
		{name: "neighbours tested → done", probes: probesT(9, 1, 10, 2, 11, 1), floor: 9, cei: 11, deadband: zero, best: 10, done: true},
		{name: "floor best with tested neighbour → done", probes: probesT(1, 5, 2, 3), floor: 1, cei: 20, deadband: zero, best: 1, done: true},
		{name: "start mid-range → ceiling first", probes: probesT(4, 100), floor: 1, cei: 20, deadband: zero, best: 4, next: 20},
		{name: "start mid-range, ceiling worse → wider side", probes: probesT(4, 100, 20, 10), floor: 1, cei: 20, deadband: zero, best: 4, next: 12},
		{name: "start mid-range, upper side done → floor", probes: probesT(4, 100, 5, 10), floor: 1, cei: 5, deadband: zero, best: 4, next: 1},
		{name: "near-tie keeps lower bps", probes: probesT(1, 100, 20, 105), floor: 1, cei: 20, deadband: cosmos.NewUint(1000), best: 1, next: 10},
		{name: "clear win moves up", probes: probesT(1, 100, 20, 111), floor: 1, cei: 20, deadband: cosmos.NewUint(1000), best: 20, next: 10},
		{name: "near-tie below the peak still brackets the peak", probes: probesT(1, 100, 10, 109, 20, 95), floor: 1, cei: 20, deadband: cosmos.NewUint(1000), best: 1, next: 15},
		{name: "answer is the lowest bps within the deadband of the peak", probes: probesT(1, 100, 10, 118, 12, 120, 14, 130, 20, 95), floor: 1, cei: 20, deadband: cosmos.NewUint(1000), best: 12, next: 17},
		{name: "range moved away → restart at floor", probes: probesT(30, 100), floor: 1, cei: 20, deadband: zero, best: 1, next: 1},
	} {
		best, next, done := nextSearchBps(tc.probes, tc.floor, tc.cei, tc.deadband, tenK)
		c.Check(best, Equals, tc.best, Commentf(tc.name))
		c.Check(done, Equals, tc.done, Commentf(tc.name))
		if !tc.done {
			c.Check(next, Equals, tc.next, Commentf(tc.name))
		}
	}
}

// TestEndBlockSearchConvergesOnUnimodalCurve drives a fresh record through the
// whole search against revenue f(b) = b*(30-b), which peaks at 15 on [1, 20].
// It pins the probe order (floor, ceiling, midpoint, then halving around the
// best), the hand-off to the +/-step controller, and that the search costs a
// handful of epochs rather than one per bps value.
func (s *DynamicFeeMgrSuite) TestEndBlockSearchConvergesOnUnimodalCurve(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	var tested []uint64
	height := int64(10)
	for epoch := 0; epoch < 30; epoch++ {
		bps := dfm.GetDynamicBps(ctx, []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)}, common.BTCAsset, common.RuneAsset())
		tested = append(tested, bps)
		creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000_000), cosmos.NewUint(bps*(30-bps)))
		height += 10
		ctx = ctx.WithBlockHeight(height)
		c.Assert(endBlockT(ctx, k, dfm), IsNil)

		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		if rec.SearchDone {
			c.Check(rec.DynamicBps, Equals, uint64(15))
			c.Check(rec.History, HasLen, 0, Commentf("the +/-step controller starts fresh"))
			c.Check(rec.Probes, HasLen, len(tested), Commentf("probes stay visible after convergence"))
			break
		}
	}
	c.Check(tested, DeepEquals, []uint64{1, 20, 10, 15, 12, 17, 13, 14, 16})

	var converged bool
	for _, evt := range ctx.EventManager().Events() {
		if evt.Type != types.DynamicL1FeeUpdateEventType {
			continue
		}
		for _, attr := range evt.Attributes {
			if attr.Key == "reason" && attr.Value == "search_converged" {
				converged = true
			}
		}
	}
	c.Check(converged, Equals, true, Commentf("convergence emits an event even though bps may not change"))
}

// TestSearchDeadbandDoesNotDiscardThePeak runs the search against a curve whose
// early improvement (1 → 10) sits inside the 10% deadband while the peak (14)
// is 30% better. The deadband must not decide which side is discarded: the
// search has to test 14, and the answer is the lowest fee within the deadband
// of the peak's revenue rather than the floor.
func (s *DynamicFeeMgrSuite) TestSearchDeadbandDoesNotDiscardThePeak(c *C) {
	tenK, deadband := cosmos.NewUint(10_000), cosmos.NewUint(1000)
	// Unimodal revenue, linear between these points.
	pts := [][2]uint64{{1, 100}, {2, 101}, {3, 102}, {5, 104}, {10, 109}, {14, 130}, {20, 95}}
	revenue := func(b uint64) uint64 {
		for i := 1; i < len(pts); i++ {
			if b <= pts[i][0] {
				x0, y0, x1, y1 := pts[i-1][0], int64(pts[i-1][1]), pts[i][0], int64(pts[i][1])
				return uint64(y0 + (y1-y0)*int64(b-x0)/int64(x1-x0))
			}
		}
		return pts[len(pts)-1][1]
	}

	var probes []types.DynamicFeeProbe
	var tested []uint64
	bps := uint64(1)
	best, done := uint64(0), false
	for i := 0; i < 20 && !done; i++ {
		tested = append(tested, bps)
		probes = append(probes, probesT(bps, revenue(bps))...)
		best, bps, done = nextSearchBps(probes, 1, 20, deadband, tenK)
	}
	c.Assert(done, Equals, true)
	c.Check(tested, DeepEquals, []uint64{1, 20, 10, 15, 12, 17, 13, 14})
	// 14 (130) is the peak; 12 (119) is the lowest fee within 10% of it.
	c.Check(best, Equals, uint64(12))
}

// TestEndBlockSearchProbeEpochs pins that L1DynamicFeeProbeEpochs holds each
// tested value for that many sealed epochs before moving on.
func (s *DynamicFeeMgrSuite) TestEndBlockSearchProbeEpochs(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeProbeEpochs", 2)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	for i, want := range []uint64{1, 100} {
		creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000_000), cosmos.NewUint(100))
		ctx = ctx.WithBlockHeight(int64(10 * (i + 2)))
		c.Assert(endBlockT(ctx, k, dfm), IsNil)
		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(rec.DynamicBps, Equals, want, Commentf("epoch %d", i+1))
		c.Assert(rec.Probes, HasLen, 1)
		c.Check(rec.Probes[0].Epochs, Equals, uint64(i+1))
	}
}

// TestEndBlockSearchStartsFromCurrentBps covers records that predate the
// search (search_done unset): the search measures their current bps first
// instead of dropping them back to the floor.
func (s *DynamicFeeMgrSuite) TestEndBlockSearchStartsFromCurrentBps(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB,
		DynamicBps: 4,
		History: []types.DynamicFeeEpochRecord{
			{Epoch: 1, FeesTor: cosmos.NewUint(100), VolumeTor: cosmos.NewUint(1000), BpsAtClose: 3},
		},
	}), IsNil)

	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000_000), cosmos.NewUint(100))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(endBlockT(ctx, k, dfm), IsNil)

	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.Probes, HasLen, 1)
	c.Check(rec.Probes[0].Bps, Equals, uint64(4))
	c.Check(rec.DynamicBps, Equals, uint64(20), Commentf("the larger untested side is above 4"))
}

// TestGlobalModeSharesOneRecordAcrossPairs pins mode 2: every L1 pair credits
// and reads the thorname's single "*|*" record, and nothing is kept per pair.
func (s *DynamicFeeMgrSuite) TestGlobalModeSharesOneRecordAcrossPairs(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	aff, affBps := []string{"glob"}, []cosmos.Uint{cosmos.NewUint(100)}
	g := types.DynamicFeeGlobalPair

	dfm.CreditSwap(ctx, aff, affBps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(300), cosmos.NewUint(3), true)
	dfm.CreditSwap(ctx, aff, affBps, common.RuneAsset(), common.ETHAsset, cosmos.NewUint(200), cosmos.NewUint(2), true)

	acc, err := k.GetDynamicFeeAccumulator(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Check(acc.VolumeTor.Equal(cosmos.NewUint(500)), Equals, true)
	c.Check(acc.FeesTor.Equal(cosmos.NewUint(5)), Equals, true)
	c.Check(acc.SwapCount, Equals, uint64(2))
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	perPair, err := k.GetDynamicFeeAccumulator(ctx, "glob", btcA, btcB)
	c.Assert(err, IsNil)
	c.Check(perPair.VolumeTor.IsZero(), Equals, true, Commentf("global mode keeps no per-pair state"))

	rec, err := k.GetDynamicFeeRecord(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	rec.DynamicBps = 7
	c.Assert(k.SetDynamicFeeRecord(ctx, rec), IsNil)
	for _, target := range []common.Asset{common.BTCAsset, common.ETHAsset} {
		c.Check(dfm.GetDynamicBps(ctx, aff, affBps, common.RuneAsset(), target), Equals, uint64(7), Commentf("%s", target))
	}

	// Global monitor (4) accumulates into the same record but never charges.
	registerThorname(ctx, k, "globmon", types.DynamicFeeStateGlobalMonitor)
	monAff := []string{"globmon"}
	dfm.CreditSwap(ctx, monAff, affBps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	monAcc, err := k.GetDynamicFeeAccumulator(ctx, "globmon", g, g)
	c.Assert(err, IsNil)
	c.Check(monAcc.VolumeTor.Equal(cosmos.NewUint(100)), Equals, true)
	c.Check(dfm.GetDynamicBps(ctx, monAff, affBps, common.BTCAsset, common.RuneAsset()), Equals, uint64(0))
}

// TestGlobalModeSealUsesTradedPairsPoolVolume pins the global denominator:
// the epoch's volume on the pairs the thorname traded, less its own volume.
// Volume on a pair it never touched (LTC here) must not move its signal.
func (s *DynamicFeeMgrSuite) TestGlobalModeSealUsesTradedPairsPoolVolume(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	g := types.DynamicFeeGlobalPair
	aff, affBps := []string{"glob"}, []cosmos.Uint{cosmos.NewUint(100)}

	// The swaps go first so the record exists before the pools trade.
	dfm.CreditSwap(ctx, aff, affBps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000), cosmos.NewUint(10), true)
	dfm.CreditSwap(ctx, aff, affBps, common.RuneAsset(), common.ETHAsset, cosmos.NewUint(500), cosmos.NewUint(5), true)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(3_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(2_000))
	dfm.CreditPoolVolume(ctx, common.LTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))

	acc, err := k.GetDynamicFeeAccumulator(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	ethA, ethB, _ := dynamicFeePairKey(common.ETHAsset, common.RuneAsset())
	c.Check(acc.Pairs, DeepEquals, []string{btcA + "|" + btcB, ethA + "|" + ethB})
	c.Check(acc.OwnPoolVolumeTor.Equal(cosmos.NewUint(1_500)), Equals, true)

	resp, err := queryServer{mgr: mgr}.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Assert(resp.Entries, HasLen, 1)
	c.Check(resp.Entries[0].Pair, Equals, "*|*")
	c.Check(resp.Entries[0].PoolVolumeTor, Equals, "5000", Commentf("BTC and ETH only, not LTC"))
	c.Check(resp.Entries[0].OwnPoolVolumeTor, Equals, "1500")

	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)

	rec, err := k.GetDynamicFeeRecord(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1)
	c.Check(rec.History[0].PoolVolumeTor.Equal(cosmos.NewUint(5_000)), Equals, true)
	c.Check(rec.History[0].OwnPoolVolumeTor.Equal(cosmos.NewUint(1_500)), Equals, true)
	c.Assert(rec.Probes, HasLen, 1)
	// 15 fees over 3,500 of other swappers' volume, scaled by 1e12 and
	// rounded half up.
	c.Check(rec.Probes[0].SignalSum.Equal(cosmos.NewUint(4_285_714_286)), Equals, true)
}

// TestColdStartAtCeilingProbesDown pins that a record which converged at (or
// was clamped to) the ceiling still explores: a cold start that cannot probe
// up probes down, so the +/-step controller gets a bps change to evaluate
// instead of cold-starting in place forever.
func (s *DynamicFeeMgrSuite) TestColdStartAtCeilingProbesDown(c *C) {
	tenK, zero := cosmos.NewUint(10_000), cosmos.ZeroUint()
	at := func(bps uint64) types.DynamicFeeRecord {
		return types.DynamicFeeRecord{History: []types.DynamicFeeEpochRecord{{BpsAtClose: bps, FeesTor: cosmos.NewUint(1), PoolVolumeTor: types.SignalScale}}}
	}
	for _, tc := range []struct {
		name                        string
		old, floor, ceiling, expect uint64
	}{
		{name: "below ceiling probes up", old: 5, floor: 1, ceiling: 8, expect: 6},
		{name: "at ceiling probes down", old: 8, floor: 1, ceiling: 8, expect: 7},
		{name: "above a lowered ceiling clamps to it", old: 20, floor: 1, ceiling: 8, expect: 8},
		{name: "floor == ceiling cannot move", old: 4, floor: 4, ceiling: 4, expect: 4},
	} {
		reason, bps, _, _, _ := decideNextBps(at(tc.old), tc.old, tc.floor, tc.ceiling, 1, 3, zero, tenK, 0)
		c.Check(reason, Equals, "cold_start_probe", Commentf(tc.name))
		c.Check(bps, Equals, tc.expect, Commentf(tc.name))
	}

	// A cold start needs a measured newest entry: with other flow under
	// MinOtherFlowBPS (here the thorname is all of the pool) it holds, only
	// clamping into a lowered range. A capped entry still steps down.
	unmeasured := func(bps uint64, capped bool) types.DynamicFeeRecord {
		return types.DynamicFeeRecord{History: []types.DynamicFeeEpochRecord{{
			BpsAtClose: bps, FeesTor: cosmos.NewUint(1), PoolVolumeTor: types.SignalScale, OwnPoolVolumeTor: types.SignalScale, Capped: capped,
		}}}
	}
	reason, bps, _, _, _ := decideNextBps(unmeasured(5, false), 5, 1, 8, 1, 3, zero, tenK, 1_000)
	c.Check(reason, Equals, "hold")
	c.Check(bps, Equals, uint64(5))
	reason, bps, _, _, _ = decideNextBps(unmeasured(20, false), 20, 1, 8, 1, 3, zero, tenK, 1_000)
	c.Check(reason, Equals, "hold")
	c.Check(bps, Equals, uint64(8))
	reason, bps, _, _, _ = decideNextBps(unmeasured(5, true), 5, 1, 8, 1, 3, zero, tenK, 1_000)
	c.Check(reason, Equals, "cold_start_probe")
	c.Check(bps, Equals, uint64(4))

	// End to end: converged at the ceiling, revenue falling every epoch.
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 8)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB, DynamicBps: 8, SearchDone: true,
	}), IsNil)
	var seen []uint64
	for i := 0; i < 4; i++ {
		creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000_000), cosmos.NewUint(uint64(100-10*i)))
		ctx = ctx.WithBlockHeight(int64(20 + 10*i))
		c.Assert(endBlockT(ctx, k, dfm), IsNil)
		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		seen = append(seen, rec.DynamicBps)
	}
	// 8 -> 7: cold start, probing down because 8 is the ceiling. 7 -> 8: the
	// second cold start (the 8->7 change is the newest entry, so it is not
	// evaluated yet) probes up. Then the gradient rule runs: revenue fell after
	// the down move (reverse up, clamped at 8), then fell after the up move
	// (reverse down). Before the fix every value was 8.
	c.Check(seen, DeepEquals, []uint64{7, 8, 8, 7})
}

// TestGlobalModeMultiLegSwapCountsOnce pins that a double swap (two RUNE legs)
// counts as one swap and one swap's volume on a global record, while both legs'
// fees accrue. Per-pair records still count each leg on its own pair.
func (s *DynamicFeeMgrSuite) TestGlobalModeMultiLegSwapCountsOnce(c *C) {
	legs := func() []*EventSwap {
		mk := func(in, out common.Asset, inAmt uint64) *EventSwap {
			return &EventSwap{
				LiquidityFeeInRune: cosmos.NewUint(common.One),
				EmitAsset:          common.NewCoin(out, cosmos.NewUint(common.One)),
				InTx: common.NewTx(GetRandomTxHash(), GetRandomRUNEAddress(), GetRandomBTCAddress(),
					common.Coins{common.NewCoin(in, cosmos.NewUint(inAmt))}, common.Gas{}, ""),
			}
		}
		return []*EventSwap{
			mk(common.BTCAsset, common.RuneAsset(), common.One),    // BTC -> RUNE
			mk(common.RuneAsset(), common.ETHAsset, 10*common.One), // RUNE -> ETH
		}
	}
	affBps := []cosmos.Uint{cosmos.NewUint(100)}

	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	setupTorAnchorPool(c, ctx, k, 41_000_000)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	registerThorname(ctx, k, "pp", types.DynamicFeeStatePerPair)

	creditDynamicFeeForLegs(ctx, mgr, legs(), []string{"glob"}, affBps, true)
	g := types.DynamicFeeGlobalPair
	acc, err := k.GetDynamicFeeAccumulator(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Check(acc.SwapCount, Equals, uint64(1), Commentf("one user swap"))

	// Compare against the same legs credited per pair: the global record holds
	// the first leg's volume only, and both legs' fees. Clear the pool rows
	// first, as a boundary would: a record created after its pool traded this
	// epoch waits for the next boundary before measuring.
	newDynamicFeeMgr(k).clearPoolAccumulators(ctx)
	creditDynamicFeeForLegs(ctx, mgr, legs(), []string{"pp"}, affBps, true)
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	ethA, ethB, _ := dynamicFeePairKey(common.RuneAsset(), common.ETHAsset)
	btc, err := k.GetDynamicFeeAccumulator(ctx, "pp", btcA, btcB)
	c.Assert(err, IsNil)
	eth, err := k.GetDynamicFeeAccumulator(ctx, "pp", ethA, ethB)
	c.Assert(err, IsNil)
	c.Check(btc.SwapCount, Equals, uint64(1), Commentf("per-pair counts each leg's pair"))
	c.Check(eth.SwapCount, Equals, uint64(1))
	c.Check(acc.VolumeTor.Equal(btc.VolumeTor), Equals, true, Commentf("global volume is the first leg's"))
	c.Check(acc.FeesTor.Equal(btc.FeesTor.Add(eth.FeesTor)), Equals, true, Commentf("global fees are both legs'"))
	c.Check(acc.OwnPoolVolumeTor.Equal(btc.OwnPoolVolumeTor.Add(eth.OwnPoolVolumeTor)), Equals, true,
		Commentf("own pool volume counts every leg, matching the per-leg pool volume it is subtracted from"))
}

// sealWith seals one epoch for "tn" on BTC|RUNE with the given own volume,
// other swappers' volume and fees.
func sealWith(c *C, ctx cosmos.Context, dfm *DynamicFeeMgr, height int64, own, other, fees uint64) cosmos.Context {
	// The swap goes first so a new record is created before the pool trades.
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(own), cosmos.NewUint(fees))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(own+other))
	ctx = ctx.WithBlockHeight(height)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	return ctx
}

// TestSearchHoldsWithoutOtherFlow: when the thorname is (nearly) the whole
// pool there is no outside reference to normalize against, so an epoch is
// recorded but not counted as a measurement of the fee.
func (s *DynamicFeeMgrSuite) TestSearchHoldsWithoutOtherFlow(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	// Other flow is 5% of the pool, under the 10% default.
	ctx = sealWith(c, ctx, dfm, 20, 950_000, 50_000, 100)
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.History, HasLen, 1, Commentf("the epoch is recorded"))
	c.Check(rec.Probes, HasLen, 0, Commentf("but it is not a measurement"))
	c.Check(rec.DynamicBps, Equals, uint64(1))

	// At 20% other flow it counts.
	ctx = sealWith(c, ctx, dfm, 30, 800_000, 200_000, 100)
	rec, err = k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.Probes, HasLen, 1)
	c.Check(rec.DynamicBps, Equals, uint64(100), Commentf("measured at the floor; on to the ceiling"))
}

// TestSearchFindsPeakForDominantAffiliate drives the whole search for an
// affiliate that is 90% of its pair's flow, with demand that falls with the
// fee so revenue peaks at 7 bps. Dividing by the whole pool's volume would
// reward the fee rate itself and settle near 15; dividing by other swappers'
// volume tracks revenue.
func (s *DynamicFeeMgrSuite) TestSearchFindsPeakForDominantAffiliate(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	const other = 1_000_000 // 10% of the pair at 1 bps
	volume := func(b uint64) uint64 { return uint64(9_000_000 * math.Exp(-float64(b-1)/7)) }
	height := int64(10)
	for epoch := 0; epoch < 30; epoch++ {
		b := dfm.GetDynamicBps(ctx, []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)}, common.BTCAsset, common.RuneAsset())
		v := volume(b)
		height += 10
		ctx = sealWith(c, ctx, dfm, height, v, other, v*b/10_000)
		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		if rec.SearchDone {
			c.Check(rec.DynamicBps >= 6 && rec.DynamicBps <= 8, Equals, true, Commentf("settled on %d", rec.DynamicBps))
			return
		}
	}
	c.Fatal("search did not converge")
}

// TestMonitorRecordsHistoryOnly: a monitor thorname's swaps pay the static
// minimum, so its record collects history but never searches or steps.
func (s *DynamicFeeMgrSuite) TestMonitorRecordsHistoryOnly(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPairMonitor)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	for i := int64(0); i < 3; i++ {
		ctx = sealWith(c, ctx, dfm, 20+10*i, 1_000, 1_000_000, 100)
	}
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.History, HasLen, 3)
	c.Check(rec.Probes, HasLen, 0)
	c.Check(rec.DynamicBps, Equals, uint64(1))
	c.Check(rec.SearchDone, Equals, false)
	for _, evt := range ctx.EventManager().Events() {
		c.Check(evt.Type, Not(Equals), types.DynamicL1FeeUpdateEventType)
	}

	qs := queryServer{mgr: mgr}
	byName, err := qs.queryDynamicL1FeesByThorname(ctx, &types.QueryDynamicL1FeesByThornameRequest{Thorname: "tn"})
	c.Assert(err, IsNil)
	c.Check(byName.Pairs[0].Phase, Equals, "monitor")
	all, err := qs.queryDynamicL1Fees(ctx, &types.QueryDynamicL1FeesRequest{})
	c.Assert(err, IsNil)
	c.Check(all.Entries[0].Phase, Equals, "monitor")
}

// TestSpanCapSealsBelowGate: a span that never clears the liquidity gate
// rolls until it has run L1DynamicFeeMaxEpochBlocks, then the next boundary
// seals it with what it has, so a fee too high to draw the gate's volume
// still gets measured.
func (s *DynamicFeeMgrSuite) TestSpanCapSealsBelowGate(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeMinSwaps", 5)
	k.SetMimir(ctx, "L1DynamicFeeMaxEpochBlocks", 30)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	ctx = ctx.WithBlockHeight(10)
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))
	for _, h := range []int64{20, 30} {
		ctx = ctx.WithBlockHeight(h)
		c.Assert(dfm.EndBlock(ctx), IsNil)
		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(rec.History, HasLen, 0, Commentf("height %d: below the gate and under the cap, it rolls", h))
	}

	ctx = ctx.WithBlockHeight(40)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1, Commentf("30 blocks reached: sealed below the gate"))
	c.Check(rec.History[0].Blocks, Equals, int64(30))
	c.Check(rec.History[0].SwapCount, Equals, uint64(1))
	c.Check(rec.History[0].Capped, Equals, true, Commentf("sealed by the cap below the gate"))
	c.Assert(rec.Probes, HasLen, 1)
	c.Check(rec.Probes[0].Capped, Equals, true)
	c.Check(rec.SpanStartHeight, Equals, int64(40), Commentf("the next span starts at the seal"))
	acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(acc.SwapCount, Equals, uint64(0), Commentf("the sealed accumulator is consumed"))

	var capped bool
	for _, evt := range ctx.EventManager().Events() {
		for _, attr := range evt.Attributes {
			if evt.Type == types.DynamicL1FeeUpdateEventType && attr.Key == "capped" && attr.Value == "true" {
				capped = true
			}
		}
	}
	c.Check(capped, Equals, true)

	qs := queryServer{mgr: mgr}
	byName, err := qs.queryDynamicL1FeesByThorname(ctx, &types.QueryDynamicL1FeesByThornameRequest{Thorname: "tn"})
	c.Assert(err, IsNil)
	c.Check(byName.Pairs[0].History[0].Blocks, Equals, int64(30))

	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	ctx = ctx.WithBlockHeight(47)
	current, err := qs.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Assert(current.Entries, HasLen, 1)
	c.Check(current.Entries[0].SpanBlocks, Equals, int64(7))
}

// TestSpanCapSealsEmptySpan: a fee so high that nobody swaps still gets
// measured. Once the span reaches the cap with no swaps at all, it is sealed
// empty, which reads as zero revenue and moves the search on. The empty seal
// is not activity, so an idle record still ages towards pruning. Monitor
// records are never sealed empty.
func (s *DynamicFeeMgrSuite) TestSpanCapSealsEmptySpan(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	k.SetMimir(ctx, "L1DynamicFeeMaxEpochBlocks", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	registerThorname(ctx, k, "mon", types.DynamicFeeStatePerPairMonitor)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	for _, tn := range []string{"tn", "mon"} {
		c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
			Thorname: tn, PairAssetA: pairA, PairAssetB: pairB,
			DynamicBps: 20, LastActiveEpoch: 1, SpanStartHeight: 10,
			Probes: []types.DynamicFeeProbe{{Bps: 1, SignalSum: cosmos.NewUint(500), Epochs: 1}},
		}), IsNil)
	}

	// Other swappers keep trading; "tn" draws no swaps at 20 bps.
	for _, h := range []int64{20, 30} {
		dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))
		ctx = ctx.WithBlockHeight(h)
		c.Assert(dfm.EndBlock(ctx), IsNil)
	}

	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1, Commentf("sealed empty at the cap"))
	c.Check(rec.History[0].FeesTor.IsZero(), Equals, true)
	c.Check(rec.History[0].Blocks, Equals, int64(20))
	c.Assert(rec.Probes, HasLen, 2)
	c.Check(rec.Probes[1].Bps, Equals, uint64(20))
	c.Check(rec.Probes[1].Mean().IsZero(), Equals, true, Commentf("zero revenue at 20 bps"))
	c.Check(rec.DynamicBps, Equals, uint64(10), Commentf("1 beat 20, so the search tests the midpoint"))
	c.Check(rec.LastActiveEpoch, Equals, uint64(1), Commentf("an empty seal is not activity"))
	c.Check(rec.History[0].PoolVolumeTor.Equal(cosmos.NewUint(20_000)), Equals, true,
		Commentf("both idle epochs' other flow is in the denominator, got %s", rec.History[0].PoolVolumeTor))
	c.Check(rec.History[0].Capped, Equals, true, Commentf("sealed by the cap alone, with both gates off"))
	c.Check(rec.Probes[1].Capped, Equals, true)

	mon, err := k.GetDynamicFeeRecord(ctx, "mon", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(mon.History, HasLen, 0, Commentf("monitor records are never sealed empty"))
}

// TestSpanStartsForRecordsWithoutOne: a record from before span tracking (no
// start height) starts its span at the first boundary instead of being sealed
// by the cap on the spot.
func (s *DynamicFeeMgrSuite) TestSpanStartsForRecordsWithoutOne(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeMaxEpochBlocks", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB, DynamicBps: 9}), IsNil)

	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))
	ctx = ctx.WithBlockHeight(100)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.SpanStartHeight, Equals, int64(100))
	c.Check(rec.History, HasLen, 0)
	c.Check(rec.DynamicBps, Equals, uint64(9))
}

// TestIdleEpochsFoldIntoSpanDenominator: a span's pool volume covers every
// epoch its Blocks counts, including idle ones before the thorname's first
// swap. Otherwise a fee that delays flow would shrink the denominator and read
// as a higher signal. Idle epochs leave a volume-only accumulator that is not
// activity; pruning an idle record also drops it.
func (s *DynamicFeeMgrSuite) TestIdleEpochsFoldIntoSpanDenominator(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	registerThorname(ctx, k, "mon", types.DynamicFeeStatePerPairMonitor)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	g := types.DynamicFeeGlobalPair
	own := cosmos.NewUint(1_000_000)
	fees := cosmos.NewUint(10_000)
	other := cosmos.NewUint(4_000_000)

	// Epoch ending at 20: every thorname swaps and seals.
	for _, tn := range []string{"tn", "mon", "glob"} {
		creditOneSwap(ctx, dfm, tn, own, fees)
	}
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), own.MulUint64(3).Add(other))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)

	// Epoch ending at 30: only other swappers trade the pair.
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), other)
	ctx = ctx.WithBlockHeight(30)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	for _, key := range [][3]string{{"tn", pairA, pairB}, {"mon", pairA, pairB}, {"glob", g, g}} {
		acc, err := k.GetDynamicFeeAccumulator(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Check(acc.PoolVolumeTor.Equal(other), Equals, true, Commentf("%s carries the idle epoch's other flow", key[0]))
		c.Check(acc.SwapCount, Equals, uint64(0))
		rec, err := k.GetDynamicFeeRecord(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Check(rec.History, HasLen, 1, Commentf("%s: an idle epoch does not seal", key[0]))
		c.Check(rec.LastActiveEpoch, Equals, uint64(2), Commentf("%s: an idle epoch is not activity", key[0]))
	}

	// Epoch ending at 40: the thornames swap again and seal a 20-block span.
	for _, tn := range []string{"tn", "mon", "glob"} {
		creditOneSwap(ctx, dfm, tn, own, fees)
	}
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), own.MulUint64(3).Add(other))
	ctx = ctx.WithBlockHeight(40)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	want := own.MulUint64(3).Add(other).Add(other)
	for _, key := range [][3]string{{"tn", pairA, pairB}, {"mon", pairA, pairB}, {"glob", g, g}} {
		rec, err := k.GetDynamicFeeRecord(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Assert(rec.History, HasLen, 2, Commentf("%s", key[0]))
		h := rec.History[1]
		c.Check(h.Blocks, Equals, int64(20), Commentf("%s", key[0]))
		c.Check(h.PoolVolumeTor.Equal(want), Equals, true,
			Commentf("%s: span covers 2 epochs, pool volume %s, want %s", key[0], h.PoolVolumeTor, want))
		acc, err := k.GetDynamicFeeAccumulator(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Check(acc.PoolVolumeTor.IsZero(), Equals, true, Commentf("%s: the seal consumes the accumulator", key[0]))
	}

	// An idle epoch with no other flow either stores nothing.
	ctx = ctx.WithBlockHeight(50)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	iter := k.GetDynamicFeeAccumulatorIterator(ctx)
	c.Check(iter.Valid(), Equals, false)
	iter.Close()

	// Pruning an idle record drops its volume-only accumulator too.
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), other)
	ctx = ctx.WithBlockHeight(10 * int64(types.MaxDynamicFeeHistory+4))
	c.Assert(dfm.EndBlock(ctx), IsNil)
	iter = k.GetDynamicFeeRecordIterator(ctx)
	c.Check(iter.Valid(), Equals, false, Commentf("idle past the history window: pruned"))
	iter.Close()
	iter = k.GetDynamicFeeAccumulatorIterator(ctx)
	c.Check(iter.Valid(), Equals, false, Commentf("no accumulator outlives its record"))
	iter.Close()
}

// TestCappedReadingsOnlyLower pins that a span sealed by the time cap below the
// liquidity gate is too thin to raise the fee: in the search it never
// displaces a lower-fee best (though it counts as tested), and in the +/-step
// controller a raise becomes capped_hold and a cold start probes down. Lowering
// the fee on a capped reading is allowed.
func (s *DynamicFeeMgrSuite) TestCappedReadingsOnlyLower(c *C) {
	tenK, zero := cosmos.NewUint(10_000), cosmos.ZeroUint()

	// Search: the capped 20 reads far better than 1 but cannot win.
	probes := []types.DynamicFeeProbe{
		{Bps: 1, SignalSum: cosmos.NewUint(100), Epochs: 1},
		{Bps: 20, SignalSum: cosmos.NewUint(900), Epochs: 1, Capped: true},
	}
	best, next, done := nextSearchBps(probes, 1, 20, zero, tenK)
	c.Check(best, Equals, uint64(1))
	c.Check(done, Equals, false)
	c.Check(next, Equals, uint64(10), Commentf("20 counts as tested: the gap (1, 20) is next"))
	// A capped lower reading that looks better may keep the fee low.
	probes = []types.DynamicFeeProbe{
		{Bps: 4, SignalSum: cosmos.NewUint(900), Epochs: 1, Capped: true},
		{Bps: 8, SignalSum: cosmos.NewUint(100), Epochs: 1},
	}
	best, _, _ = nextSearchBps(probes, 1, 20, zero, tenK)
	c.Check(best, Equals, uint64(4))

	// Tracker.
	hist := func(capped bool, bps []uint64, fees []uint64) types.DynamicFeeRecord {
		rec := types.DynamicFeeRecord{SearchDone: true}
		for i := range bps {
			rec.History = append(rec.History, types.DynamicFeeEpochRecord{BpsAtClose: bps[i], FeesTor: cosmos.NewUint(fees[i]), PoolVolumeTor: types.SignalScale})
		}
		rec.History[len(rec.History)-1].Capped = capped
		return rec
	}
	// Up 5 -> 6 and revenue rose: continue_up normally, held when capped.
	reason, bps, _, _, _ := decideNextBps(hist(false, []uint64{5, 6, 6}, []uint64{100, 200, 200}), 6, 1, 20, 1, 3, zero, tenK, 0)
	c.Check(reason, Equals, "continue_up")
	c.Check(bps, Equals, uint64(7))
	reason, bps, _, _, _ = decideNextBps(hist(true, []uint64{5, 6, 6}, []uint64{100, 200, 200}), 6, 1, 20, 1, 3, zero, tenK, 0)
	c.Check(reason, Equals, "capped_hold")
	c.Check(bps, Equals, uint64(6))
	// Up 5 -> 6 and revenue fell: reverse_down is allowed when capped.
	reason, bps, _, _, _ = decideNextBps(hist(true, []uint64{5, 6, 6}, []uint64{200, 100, 100}), 6, 1, 20, 1, 3, zero, tenK, 0)
	c.Check(reason, Equals, "reverse_down")
	c.Check(bps, Equals, uint64(5))
	// Cold start on a capped reading probes down.
	reason, bps, _, _, _ = decideNextBps(hist(true, []uint64{6}, []uint64{100}), 6, 1, 20, 1, 3, zero, tenK, 0)
	c.Check(reason, Equals, "cold_start_probe")
	c.Check(bps, Equals, uint64(5))
}

// TestGlobalSpanCountsLatePairsWholeSpan: a global span measures every pair
// its thorname traded over the whole span, including epochs before it first
// traded that pair. Summing only the pairs known at each epoch would drop
// ETH's first-epoch volume here and read the span's signal too high.
func (s *DynamicFeeMgrSuite) TestGlobalSpanCountsLatePairsWholeSpan(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeMinSwaps", 2)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	g := types.DynamicFeeGlobalPair
	bps := []cosmos.Uint{cosmos.NewUint(100)}

	// Epoch ending at 20: one BTC swap (below the gate, rolls). ETH trades
	// without the thorname.
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(2_000))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	acc, err := k.GetDynamicFeeAccumulator(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Check(acc.PoolVolumeTor.Equal(cosmos.NewUint(1_000)), Equals, true, Commentf("only BTC traded so far: %s", acc.PoolVolumeTor))
	c.Check(acc.PairsPoolVolume([]string{"ETH.ETH|THOR.RUNE"}).Equal(cosmos.NewUint(2_000)), Equals, true, Commentf("ETH's volume is kept for later"))

	// Epoch ending at 30: the thorname trades ETH for the first time.
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(300), cosmos.NewUint(3), true)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(500))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(3_000))

	// The live query reports what the seal will record.
	resp, err := queryServer{mgr: mgr}.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Assert(resp.Entries, HasLen, 1)
	c.Check(resp.Entries[0].PoolVolumeTor, Equals, "6500")

	ctx = ctx.WithBlockHeight(30)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	rec, err := k.GetDynamicFeeRecord(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1)
	h := rec.History[0]
	c.Check(h.PoolVolumeTor.Equal(cosmos.NewUint(6_500)), Equals, true,
		Commentf("BTC 1000+500 and ETH 2000+3000 over both epochs, got %s", h.PoolVolumeTor))
	c.Check(h.OwnPoolVolumeTor.Equal(cosmos.NewUint(400)), Equals, true)
	c.Check(rec.Pairs, DeepEquals, []string{"BTC.BTC|THOR.RUNE", "ETH.ETH|THOR.RUNE"})
}

// TestGlobalPairSetFixedAtFirstSeal: once a global record has sealed a span,
// its pair set no longer follows the swaps credited to it. A swap tagged with
// the thorname on a pair it does not trade cannot pull that pair's volume into
// the denominator of the span it lands in, and a span in which the thorname
// skips one of its pairs is still measured against that pair.
func (s *DynamicFeeMgrSuite) TestGlobalPairSetFixedAtFirstSeal(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	g := types.DynamicFeeGlobalPair
	bps := []cosmos.Uint{cosmos.NewUint(100)}
	pools := func(btc, eth, bnb uint64) {
		dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(btc))
		dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(eth))
		dfm.CreditPoolVolume(ctx, common.BNBBEP20Asset, common.RuneAsset(), cosmos.NewUint(bnb))
	}
	seal := func(height int64) types.DynamicFeeEpochRecord {
		ctx = ctx.WithBlockHeight(height)
		c.Assert(dfm.EndBlock(ctx), IsNil)
		rec, err := k.GetDynamicFeeRecord(ctx, "glob", g, g)
		c.Assert(err, IsNil)
		c.Check(rec.Pairs, DeepEquals, []string{"BTC.BTC|THOR.RUNE", "ETH.ETH|THOR.RUNE"})
		latest, ok := rec.LatestHistory()
		c.Assert(ok, Equals, true)
		return latest
	}

	// First span: the thorname trades BTC and ETH, which fixes its pair set.
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	pools(1_000, 2_000, 50_000)
	c.Check(seal(20).PoolVolumeTor.Equal(cosmos.NewUint(3_000)), Equals, true)

	// Second span: a third party tags the thorname on a large BNB swap.
	// Neither BNB's pool volume nor the swap's own volume may enter the
	// signal: own volume off the set would be subtracted from a pool total
	// that never included it and leave the span unmeasured.
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.BNBBEP20Asset, common.RuneAsset(), cosmos.NewUint(2_900), cosmos.NewUint(0), true)
	pools(1_000, 2_000, 50_000)
	h := seal(30)
	c.Check(h.PoolVolumeTor.Equal(cosmos.NewUint(3_000)), Equals, true, Commentf("BNB's pool must stay out, got %s", h.PoolVolumeTor))
	c.Check(h.OwnPoolVolumeTor.Equal(cosmos.NewUint(100)), Equals, true, Commentf("BNB's own volume must stay out, got %s", h.OwnPoolVolumeTor))
	_, measured := h.NormalizedSignal(0)
	c.Check(measured, Equals, true)

	// Third span: the thorname trades BTC only; ETH still counts.
	dfm.CreditSwap(ctx, []string{"glob"}, bps, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100), cosmos.NewUint(1), true)
	pools(1_000, 2_000, 50_000)
	h = seal(40)
	c.Check(h.PoolVolumeTor.Equal(cosmos.NewUint(3_000)), Equals, true, Commentf("ETH's pool must stay in, got %s", h.PoolVolumeTor))
}

// TestCurrentQueryIdleGlobalUsesLastPairs: an idle global accumulator has no
// pairs of its own; the live query falls back to the record's last-seal pairs
// for the in-progress slice, as the seal does.
func (s *DynamicFeeMgrSuite) TestCurrentQueryIdleGlobalUsesLastPairs(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	g := types.DynamicFeeGlobalPair
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "glob", PairAssetA: g, PairAssetB: g, DynamicBps: 9, SpanStartHeight: 10,
		Pairs:   []string{btcA + "|" + btcB},
		History: []types.DynamicFeeEpochRecord{{Epoch: 1, FeesTor: cosmos.NewUint(1), PoolVolumeTor: cosmos.NewUint(1)}},
	}), IsNil)

	// An idle epoch leaves a volume-only accumulator.
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(4_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(9_000))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	acc, err := k.GetDynamicFeeAccumulator(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Check(acc.Pairs, HasLen, 0)
	c.Check(acc.PoolVolumeTor.Equal(cosmos.NewUint(4_000)), Equals, true)

	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(5_000))
	resp, err := queryServer{mgr: mgr}.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Assert(resp.Entries, HasLen, 1)
	c.Check(resp.Entries[0].PoolVolumeTor, Equals, "5000", Commentf("BTC's rolled 4000 plus its live 1000; ETH is not a traded pair"))
}

// TestEmptyCapSealIsCappedWithoutGates: with both liquidity thresholds at zero
// an empty span still seals only through the time cap, so it is capped. A
// tracking record that earned nothing must not take an upward cold-start step
// on it.
func (s *DynamicFeeMgrSuite) TestEmptyCapSealIsCappedWithoutGates(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	k.SetMimir(ctx, "L1DynamicFeeMaxEpochBlocks", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB,
		DynamicBps: 9, LastActiveEpoch: 1, SpanStartHeight: 10, SearchDone: true,
	}), IsNil)

	for _, h := range []int64{20, 30} {
		dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))
		ctx = ctx.WithBlockHeight(h)
		c.Assert(dfm.EndBlock(ctx), IsNil)
	}

	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1)
	c.Check(rec.History[0].Capped, Equals, true)
	c.Check(rec.DynamicBps, Equals, uint64(8), Commentf("a capped cold start steps down, never up"))
}

// TestLoweredCeilingAppliesWhileUnmeasurable: governance lowers the ceiling
// below a record's bps while the record cannot be measured (no outside flow).
// The swap fee drops to the ceiling at once, and the next boundary moves the
// record there and restarts its span instead of holding the old bps.
func (s *DynamicFeeMgrSuite) TestLoweredCeilingAppliesWhileUnmeasurable(c *C) {
	for _, tc := range []struct {
		name       string
		searchDone bool
		minSwaps   int64
	}{
		{name: "search, unmeasurable epoch"},
		{name: "tracking, rolling below the gate", searchDone: true, minSwaps: 100},
	} {
		ctx, mgr := setupManagerForTest(c)
		k := mgr.Keeper()
		setDynamicFeeTestMimirs(ctx, k)
		k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
		k.SetMimir(ctx, "L1DynamicFeeMinSwaps", tc.minSwaps)
		dfm := newDynamicFeeMgr(k)
		registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
		pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
		c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
			Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB,
			DynamicBps: 20, LastActiveEpoch: 1, SpanStartHeight: 10, SearchDone: tc.searchDone,
			Probes: []types.DynamicFeeProbe{{Bps: 1, SignalSum: cosmos.NewUint(500), Epochs: 1}},
		}), IsNil)
		aff, affBps := []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)}
		c.Check(dfm.GetDynamicBps(ctx, aff, affBps, common.BTCAsset, common.RuneAsset()), Equals, uint64(20), Commentf(tc.name))

		k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 8)
		c.Check(dfm.GetDynamicBps(ctx, aff, affBps, common.BTCAsset, common.RuneAsset()), Equals, uint64(8),
			Commentf("%s: the lowered ceiling applies to the next swap", tc.name))

		// The thorname is the whole pool, so the epoch cannot be normalized.
		creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
		dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
		ctx = ctx.WithBlockHeight(20)
		c.Assert(dfm.EndBlock(ctx), IsNil)

		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(rec.DynamicBps, Equals, uint64(8), Commentf(tc.name))
		c.Check(rec.SpanStartHeight, Equals, int64(20), Commentf("%s: the mixed-price span restarts", tc.name))
		c.Check(rec.History, HasLen, 0, Commentf(tc.name))
		acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(acc.SwapCount, Equals, uint64(0), Commentf(tc.name))
		var reasons []string
		for _, e := range ctx.EventManager().Events() {
			if e.Type != types.DynamicL1FeeUpdateEventType {
				continue
			}
			for _, a := range e.Attributes {
				if a.Key == "reason" {
					reasons = append(reasons, a.Value)
				}
			}
		}
		c.Check(reasons, DeepEquals, []string{"bounds_changed"}, Commentf(tc.name))

		// The next boundary measures at the new ceiling.
		ctx = sealWith(c, ctx, dfm, 30, 1_000, 9_000, 10)
		rec, err = k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(rec.DynamicBps <= 8, Equals, true, Commentf("%s: got %d", tc.name, rec.DynamicBps))
	}
}

// TestBoundsRestoredWithinSpanStillRestartsIt: governance lowers the ceiling,
// a swap pays it, and the ceiling is restored before the boundary. The span
// holds a swap charged below the record's bps, so it must not be credited to
// that bps: the swap restarts the span at the clamped value, and the boundary
// starts a fresh one instead of sealing the mixed one.
func (s *DynamicFeeMgrSuite) TestBoundsRestoredWithinSpanStillRestartsIt(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB,
		DynamicBps: 20, LastActiveEpoch: 1, SpanStartHeight: 10,
		Probes: []types.DynamicFeeProbe{{Bps: 1, SignalSum: cosmos.NewUint(500), Epochs: 1}},
	}), IsNil)
	aff, affBps := []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)}

	// A swap at the record's own price, then one under the lowered ceiling.
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(20))
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 8)
	c.Assert(dfm.GetDynamicBps(ctx, aff, affBps, common.BTCAsset, common.RuneAsset()), Equals, uint64(8))
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(8))

	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.DynamicBps, Equals, uint64(8), Commentf("the record adopts the price the swap paid"))
	c.Check(rec.SpanStartHeight, Equals, dynamicFeeSpanPending, Commentf("measurement waits for the boundary"))
	acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(acc.SwapCount, Equals, uint64(0), Commentf("the mixed-price span is dropped"))

	// Governance restores the ceiling before the boundary; outside flow makes
	// the epoch measurable.
	k.SetMimir(ctx, "L1DynamicFeeCeilingBPS", 20)
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(8))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(30_000))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)

	rec, err = k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	for _, p := range rec.Probes {
		c.Check(p.Bps == 20 && p.Epochs > 0, Equals, false, Commentf("mixed-price span credited to the 20-bps probe: %+v", p))
	}
	c.Check(rec.History, HasLen, 0)
	c.Check(rec.DynamicBps, Equals, uint64(8))
	c.Check(rec.SpanStartHeight, Equals, int64(20), Commentf("the first clean span starts at the boundary"))

	var reasons []string
	for _, e := range ctx.EventManager().Events() {
		if e.Type != types.DynamicL1FeeUpdateEventType {
			continue
		}
		for _, a := range e.Attributes {
			if a.Key == "reason" {
				reasons = append(reasons, a.Value)
			}
		}
	}
	c.Check(reasons, DeepEquals, []string{"bounds_changed"})
}

// TestRecordCreatedAfterPoolTradedWaitsForBoundary: a record created mid-epoch
// after its pool already traded would be measured against volume from before
// it existed. It charges its floor at once but starts measuring at the next
// boundary, so its first span and the pool's line up.
func (s *DynamicFeeMgrSuite) TestRecordCreatedAfterPoolTradedWaitsForBoundary(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	g := types.DynamicFeeGlobalPair
	aff, affBps := []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)}

	// Outside flow trades first, before either thorname is enrolled in a
	// record: on BTC for the per-pair record, on ETH for the global one.
	ctx = ctx.WithBlockHeight(5)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(50_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(50_000))
	// Each swap's own leg is credited to the pool first, as on the swap path.
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
	creditOneSwap(ctx, dfm, "glob", cosmos.NewUint(1_000), cosmos.NewUint(10))

	for _, key := range [][3]string{{"tn", pairA, pairB}, {"glob", g, g}} {
		rec, err := k.GetDynamicFeeRecord(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Check(rec.SpanStartHeight, Equals, dynamicFeeSpanPending, Commentf(key[0]))
		c.Check(rec.DynamicBps, Equals, uint64(1), Commentf(key[0]))
		acc, err := k.GetDynamicFeeAccumulator(ctx, key[0], key[1], key[2])
		c.Assert(err, IsNil)
		c.Check(acc.SwapCount, Equals, uint64(0), Commentf("%s: nothing measured before the boundary", key[0]))
	}
	c.Check(dfm.GetDynamicBps(ctx, aff, affBps, common.BTCAsset, common.RuneAsset()), Equals, uint64(1), Commentf("charges its floor"))
	resp, err := queryServer{mgr: mgr}.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Check(resp.Entries, HasLen, 0)

	// A late epoch number would let the prune below delete a record that has
	// never been active.
	ctx = ctx.WithBlockHeight(int64(types.MaxDynamicFeeHistory+2) * 10)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	start := ctx.BlockHeight()
	for _, key := range [][3]string{{"tn", pairA, pairB}, {"glob", g, g}} {
		started, getErr := k.GetDynamicFeeRecord(ctx, key[0], key[1], key[2])
		c.Assert(getErr, IsNil)
		c.Check(started.Thorname, Equals, key[0], Commentf("%s: kept by the prune", key[0]))
		c.Check(started.SpanStartHeight, Equals, start, Commentf("%s: first span starts at the boundary", key[0]))
		c.Check(started.History, HasLen, 0, Commentf(key[0]))
	}

	// The first span measures only flow after the boundary.
	ctx = ctx.WithBlockHeight(start + 1)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000))
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(9_000))
	ctx = ctx.WithBlockHeight(start + 10)
	c.Assert(dfm.EndBlock(ctx), IsNil)
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1)
	c.Check(rec.History[0].Blocks, Equals, int64(10))
	c.Check(rec.History[0].PoolVolumeTor.Equal(cosmos.NewUint(10_000)), Equals, true,
		Commentf("pool volume covers the span only, got %s", rec.History[0].PoolVolumeTor))
}

// TestZeroFloorRecordKeepsItsSpan: at a zero floor a new record has no bps and
// no history, which used to read as "not created yet" and restarted its span
// on every swap, so the time cap never came.
func (s *DynamicFeeMgrSuite) TestZeroFloorRecordKeepsItsSpan(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeFloorBPS", 0)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	ctx = ctx.WithBlockHeight(11)
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	ctx = ctx.WithBlockHeight(15)
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.DynamicBps, Equals, uint64(0))
	c.Check(rec.SpanStartHeight, Equals, int64(11))
}
