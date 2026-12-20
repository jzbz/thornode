package thorchain

import (
	"errors"

	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/gogoproto/proto"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

var errInjected = errors.New("injected fault")

// faultyDynFeeKeeper injects failures into the dynamic-fee store accessors,
// and optionally swaps the codec the callers unmarshal iterator values with,
// so the error paths of the manager, querier, mimir handler and migration
// can run against a real store.
type faultyDynFeeKeeper struct {
	keeper.Keeper
	cdc                                      codec.BinaryCodec
	failGetRecord, failSetRecord, failSetAcc bool
	failDeleteAcc, failGetPool, failSetPool  bool
	failDeletePool, failDeleteAll            bool
	// nilOwnVolume returns accumulators as written before own pool volume
	// existed (a nil Uint); nilPoolVolume does the same for pool volume.
	nilOwnVolume     bool
	nilPoolVolume    bool
	failGetAcc       bool
	failSetNodeMimir bool
}

func (k *faultyDynFeeKeeper) SetNodeMimir(ctx cosmos.Context, key string, value int64, acc cosmos.AccAddress) error {
	if k.failSetNodeMimir {
		return errInjected
	}
	return k.Keeper.SetNodeMimir(ctx, key, value, acc)
}

func (k *faultyDynFeeKeeper) GetDynamicFeeAccumulator(ctx cosmos.Context, thorname, a, b string) (types.DynamicFeeAccumulator, error) {
	if k.failGetAcc {
		return types.DynamicFeeAccumulator{}, errInjected
	}
	acc, err := k.Keeper.GetDynamicFeeAccumulator(ctx, thorname, a, b)
	if k.nilOwnVolume {
		acc.OwnPoolVolumeTor = cosmos.Uint{}
	}
	if k.nilPoolVolume {
		acc.PoolVolumeTor = cosmos.Uint{}
	}
	return acc, err
}

func (k *faultyDynFeeKeeper) Cdc() codec.BinaryCodec {
	if k.cdc != nil {
		return k.cdc
	}
	return k.Keeper.Cdc()
}

func (k *faultyDynFeeKeeper) GetDynamicFeeRecord(ctx cosmos.Context, thorname, a, b string) (types.DynamicFeeRecord, error) {
	if k.failGetRecord {
		return types.DynamicFeeRecord{}, errInjected
	}
	return k.Keeper.GetDynamicFeeRecord(ctx, thorname, a, b)
}

func (k *faultyDynFeeKeeper) SetDynamicFeeRecord(ctx cosmos.Context, rec types.DynamicFeeRecord) error {
	if k.failSetRecord {
		return errInjected
	}
	return k.Keeper.SetDynamicFeeRecord(ctx, rec)
}

func (k *faultyDynFeeKeeper) SetDynamicFeeAccumulator(ctx cosmos.Context, acc types.DynamicFeeAccumulator) error {
	if k.failSetAcc {
		return errInjected
	}
	return k.Keeper.SetDynamicFeeAccumulator(ctx, acc)
}

func (k *faultyDynFeeKeeper) DeleteDynamicFeeAccumulator(ctx cosmos.Context, thorname, a, b string) error {
	if k.failDeleteAcc {
		return errInjected
	}
	return k.Keeper.DeleteDynamicFeeAccumulator(ctx, thorname, a, b)
}

func (k *faultyDynFeeKeeper) GetDynamicFeePoolAccumulator(ctx cosmos.Context, a, b string) (types.DynamicFeePoolAccumulator, error) {
	if k.failGetPool {
		return types.DynamicFeePoolAccumulator{}, errInjected
	}
	return k.Keeper.GetDynamicFeePoolAccumulator(ctx, a, b)
}

func (k *faultyDynFeeKeeper) SetDynamicFeePoolAccumulator(ctx cosmos.Context, acc types.DynamicFeePoolAccumulator) error {
	if k.failSetPool {
		return errInjected
	}
	return k.Keeper.SetDynamicFeePoolAccumulator(ctx, acc)
}

func (k *faultyDynFeeKeeper) DeleteDynamicFeePoolAccumulator(ctx cosmos.Context, a, b string) error {
	if k.failDeletePool {
		return errInjected
	}
	return k.Keeper.DeleteDynamicFeePoolAccumulator(ctx, a, b)
}

func (k *faultyDynFeeKeeper) DeleteAllDynamicFeeStateForThorname(ctx cosmos.Context, thorname string) error {
	if k.failDeleteAll {
		return errInjected
	}
	return k.Keeper.DeleteAllDynamicFeeStateForThorname(ctx, thorname)
}

// faultyCodec fails, or post-processes, unmarshals of the message types its
// predicates select. Everything else goes to the real codec.
type faultyCodec struct {
	codec.BinaryCodec
	fail   func(proto.Message) bool
	mutate func(proto.Message)
}

func (c faultyCodec) Unmarshal(bz []byte, ptr proto.Message) error {
	if c.fail != nil && c.fail(ptr) {
		return errInjected
	}
	if err := c.BinaryCodec.Unmarshal(bz, ptr); err != nil {
		return err
	}
	if c.mutate != nil {
		c.mutate(ptr)
	}
	return nil
}

func isPoolAcc(m proto.Message) bool {
	_, ok := m.(*types.DynamicFeePoolAccumulator)
	return ok
}

func isThornameAcc(m proto.Message) bool {
	_, ok := m.(*types.DynamicFeeAccumulator)
	return ok
}

// seedSealable credits one swap and the pair's pool volume for "tn" on
// BTC|RUNE so the next epoch boundary has something to seal. The swap goes
// first so it creates the record before the pool has traded this epoch.
func seedSealable(ctx cosmos.Context, dfm *DynamicFeeMgr) {
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(5_000))
}

func (s *DynamicFeeMgrSuite) TestCreditPoolVolumeSkipsAndFaults(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())

	synthBTC, err := common.NewAsset("BTC/BTC")
	c.Assert(err, IsNil)
	newDynamicFeeMgr(k).CreditPoolVolume(ctx, synthBTC, common.RuneAsset(), cosmos.NewUint(100))
	synthA, synthB, ok := dynamicFeePairKey(synthBTC, common.RuneAsset())
	c.Check(ok, Equals, false, Commentf("non-L1 legs have no pair"))
	_ = synthA + synthB
	c.Check(loadDynamicFeePoolAccumulators(ctx, k), HasLen, 0, Commentf("non-L1 legs carry no pool volume"))

	for _, fk := range []*faultyDynFeeKeeper{{Keeper: k, failGetPool: true}, {Keeper: k, failSetPool: true}} {
		newDynamicFeeMgr(fk).CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(100))
	}
	acc, err := k.GetDynamicFeePoolAccumulator(ctx, btcA, btcB)
	c.Assert(err, IsNil)
	c.Check(acc.VolumeTor.IsZero(), Equals, true, Commentf("a failed read or write credits nothing"))
}

// TestEndBlockSurvivesStoreFaults pins that a store failure on one record
// neither aborts EndBlock nor loses or double counts the epoch's data: a span
// that could not be sealed is kept whole (fees and this epoch's pool volume)
// for the next boundary, and a sealed span whose accumulator could not be
// deleted is emptied so it is not sealed twice.
func (s *DynamicFeeMgrSuite) TestEndBlockSurvivesStoreFaults(c *C) {
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	for _, tc := range []struct {
		name     string
		gate     bool
		fault    func(*faultyDynFeeKeeper)
		keepsAcc bool
		// keepsPool: the kept span also carries this epoch's pool volume.
		keepsPool bool
		sealed    bool
	}{
		{name: "accumulator read fails", fault: func(f *faultyDynFeeKeeper) { f.failGetAcc = true }, keepsAcc: true},
		{name: "record write fails on seal", fault: func(f *faultyDynFeeKeeper) { f.failSetRecord = true }, keepsAcc: true, keepsPool: true},
		{name: "record write fails on roll", gate: true, fault: func(f *faultyDynFeeKeeper) { f.failSetRecord = true }, keepsAcc: true, keepsPool: true},
		{name: "accumulator write fails on roll", gate: true, fault: func(f *faultyDynFeeKeeper) { f.failSetAcc = true }, keepsAcc: true},
		{name: "accumulator delete fails", fault: func(f *faultyDynFeeKeeper) { f.failDeleteAcc = true }, sealed: true},
		{name: "pool delete fails", fault: func(f *faultyDynFeeKeeper) { f.failDeletePool = true }, sealed: true},
	} {
		ctx, mgr := setupManagerForTest(c)
		k := mgr.Keeper()
		setDynamicFeeTestMimirs(ctx, k)
		if tc.gate {
			k.SetMimir(ctx, "L1DynamicFeeMinSwaps", 100)
		}
		registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
		seedSealable(ctx, newDynamicFeeMgr(k))

		fk := &faultyDynFeeKeeper{Keeper: k}
		tc.fault(fk)
		ctx = ctx.WithBlockHeight(20)
		c.Assert(newDynamicFeeMgr(fk).EndBlock(ctx), IsNil, Commentf(tc.name))

		acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(acc.VolumeTor.IsZero(), Equals, !tc.keepsAcc, Commentf(tc.name))
		c.Check(acc.FeesTor.IsZero(), Equals, !tc.keepsAcc, Commentf(tc.name))
		c.Check(acc.PoolVolumeTor.Equal(cosmos.NewUint(5_000)), Equals, tc.keepsPool, Commentf(tc.name))
		rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(len(rec.History), Equals, map[bool]int{true: 1, false: 0}[tc.sealed], Commentf(tc.name))
	}
}

// TestEndBlockPoolReadFaultHoldsTheSearch: without the pair's pool volume the
// sealed epoch cannot be normalized, so the search measures the same bps
// again instead of crediting a zero signal to it.
func (s *DynamicFeeMgrSuite) TestEndBlockPoolReadFaultHoldsTheSearch(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	seedSealable(ctx, newDynamicFeeMgr(k))

	ctx = ctx.WithBlockHeight(20)
	c.Assert(newDynamicFeeMgr(&faultyDynFeeKeeper{Keeper: k, failGetPool: true}).EndBlock(ctx), IsNil)

	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.DynamicBps, Equals, uint64(1))
	c.Check(rec.Probes, HasLen, 0, Commentf("an unnormalizable epoch is not a measurement"))
	c.Check(rec.SearchDone, Equals, false)
}

// TestEndBlockCodecFaults covers unreadable pool accumulators (skipped by the
// end-of-epoch clear) and accumulators written before pool volume existed
// (nil Uint, read as zero rather than panicking on the fold).
func (s *DynamicFeeMgrSuite) TestEndBlockCodecFaults(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	seedSealable(ctx, newDynamicFeeMgr(k))

	// EndBlock reads accumulators through GetDynamicFeeAccumulator, which
	// decodes with the keeper's own codec, so the old rows come from the
	// keeper wrapper rather than from the codec.
	fk := &faultyDynFeeKeeper{
		Keeper:        k,
		cdc:           faultyCodec{BinaryCodec: k.Cdc(), fail: isPoolAcc},
		nilOwnVolume:  true,
		nilPoolVolume: true,
	}

	ctx = ctx.WithBlockHeight(20)
	c.Assert(newDynamicFeeMgr(fk).EndBlock(ctx), IsNil)

	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1, Commentf("a nil pool volume reads as zero and still seals"))
	c.Check(rec.History[0].PoolVolumeTor.Equal(cosmos.NewUint(5_000)), Equals, true)
	c.Check(rec.History[0].OwnPoolVolumeTor.IsZero(), Equals, true, Commentf("a nil own pool volume reads as zero"))
	pool, err := k.GetDynamicFeePoolAccumulator(ctx, pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(pool.VolumeTor.IsZero(), Equals, false, Commentf("an unreadable pool accumulator is skipped, not cleared"))
}

func (s *DynamicFeeMgrSuite) TestSearchStepEdges(c *C) {
	p := dynamicFeeParams{floorBps: 1, ceilingBps: 20, deadbandBps: cosmos.ZeroUint(), tenK: cosmos.NewUint(10_000), probeEpochs: 1}

	rec := types.DynamicFeeRecord{}
	reason, bps, _, _ := searchStep(&rec, 5, p)
	c.Check(reason, Equals, "hold", Commentf("no sealed epoch to credit"))
	c.Check(bps, Equals, uint64(5))

	rec = types.DynamicFeeRecord{History: []types.DynamicFeeEpochRecord{{FeesTor: cosmos.NewUint(10)}}}
	reason, bps, _, _ = searchStep(&rec, 5, p)
	c.Check(reason, Equals, "hold", Commentf("no pool volume to normalize against"))
	c.Check(bps, Equals, uint64(5))
	c.Check(rec.Probes, HasLen, 0)

	// A probe without a signal sum (as unmarshalled from an empty field).
	rec = types.DynamicFeeRecord{
		History: []types.DynamicFeeEpochRecord{{FeesTor: cosmos.NewUint(10), PoolVolumeTor: types.SignalScale}},
		Probes:  []types.DynamicFeeProbe{{Bps: 5}},
	}
	reason, bps, best, current := searchStep(&rec, 5, p)
	c.Check(reason, Equals, "search_probe")
	c.Check(bps, Equals, uint64(20), Commentf("(5, 20] is the larger untested side"))
	c.Check(best.Equal(cosmos.NewUint(10)), Equals, true)
	c.Check(current.Equal(cosmos.NewUint(10)), Equals, true)
}

func (s *DynamicFeeMgrSuite) TestNextSearchBpsDuplicateProbes(c *C) {
	best, _, done := nextSearchBps(probesT(5, 10, 5, 10, 4, 1, 6, 1), 4, 6, cosmos.ZeroUint(), cosmos.NewUint(10_000))
	c.Check(best, Equals, uint64(5))
	c.Check(done, Equals, true)
}

func (s *DynamicFeeMgrSuite) TestWindowMeanSignalSkipsUnnormalizedEntries(c *C) {
	history := []types.DynamicFeeEpochRecord{
		{FeesTor: cosmos.NewUint(100)},
		{FeesTor: cosmos.NewUint(300), PoolVolumeTor: types.SignalScale},
		{FeesTor: cosmos.NewUint(500), PoolVolumeTor: cosmos.ZeroUint()},
	}
	c.Check(meanSignal(windowSignals(history, 0, 3, 0)).Equal(cosmos.NewUint(300)), Equals, true)
	c.Check(meanSignal(windowSignals(history, 0, 1, 0)).IsZero(), Equals, true, Commentf("no normalizable entry"))
}

// TestMimirResetFaultRejectsChange: when the reset a whitelist change triggers
// fails, the vote fails. Its tx is then reverted, new value and vote with it,
// so no mode change commits over stale state.
func (s *DynamicFeeMgrSuite) TestMimirResetFaultRejectsChange(c *C) {
	ctx, k := setupKeeperForTest(c)
	FundModule(c, ctx, k, BondName, 100*common.One)
	na := GetRandomValidatorNode(NodeActive)
	c.Assert(k.SetNodeAccount(ctx, na), IsNil)
	k.SetMimir(ctx, "OperationalVotesMin", 1)
	k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-FOO", types.DynamicFeeStatePerPair)

	// Run in a cache context, as the tx does, and drop it on failure.
	txCtx, _ := ctx.CacheContext()
	handler := NewMimirHandler(NewDummyMgrWithKeeper(&faultyDynFeeKeeper{Keeper: k, failDeleteAll: true}))
	_, err := handler.Run(txCtx, NewMsgMimir("DYNAMICFEE-WHITELIST-FOO", types.DynamicFeeStateGlobal, na.NodeAddress))
	c.Assert(err, NotNil, Commentf("a failed reset fails the vote"))
	val, err := k.GetMimir(ctx, "DYNAMICFEE-WHITELIST-FOO")
	c.Assert(err, IsNil)
	c.Check(val, Equals, types.DynamicFeeStatePerPair, Commentf("the change does not commit without its reset"))
}

func (s *DynamicFeeMgrSuite) TestMigrate21to22Faults(c *C) {
	c.Check(AppModule{}.ConsensusVersion() >= dynamicFeeGlobalModeConsensusVersion, Equals, true)

	for _, tc := range []struct {
		name  string
		fault func(*faultyDynFeeKeeper, keeper.Keeper)
		want  string
	}{
		{name: "accumulator unreadable", fault: func(f *faultyDynFeeKeeper, k keeper.Keeper) {
			f.cdc = faultyCodec{BinaryCodec: k.Cdc(), fail: isThornameAcc}
		}},
		{name: "accumulator delete fails", fault: func(f *faultyDynFeeKeeper, _ keeper.Keeper) { f.failDeleteAcc = true }},
		{name: "record unreadable", fault: func(f *faultyDynFeeKeeper, k keeper.Keeper) {
			f.cdc = faultyCodec{BinaryCodec: k.Cdc(), fail: func(m proto.Message) bool { _, ok := m.(*types.DynamicFeeRecord); return ok }}
		}},
		{name: "record write fails", fault: func(f *faultyDynFeeKeeper, _ keeper.Keeper) { f.failSetRecord = true }},
		{name: "whitelist mimir unreadable", fault: func(f *faultyDynFeeKeeper, k keeper.Keeper) {
			f.cdc = faultyCodec{BinaryCodec: k.Cdc(), fail: func(m proto.Message) bool { _, ok := m.(*types.ProtoInt64); return ok }}
		}, want: "read mimir .*"},
		{name: "whitelist vote unreadable", fault: func(f *faultyDynFeeKeeper, k keeper.Keeper) {
			f.cdc = faultyCodec{BinaryCodec: k.Cdc(), fail: func(m proto.Message) bool { _, ok := m.(*types.NodeMimirs); return ok }}
		}, want: "read node mimirs .*"},
		{name: "whitelist vote write fails", fault: func(f *faultyDynFeeKeeper, _ keeper.Keeper) { f.failSetNodeMimir = true }, want: "move node mimir vote .*"},
	} {
		ctx, mgr := setupManagerForTest(c)
		k := mgr.Keeper()
		k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-TN", 2)
		c.Assert(k.SetNodeMimir(ctx, "DYNAMICFEE-WHITELIST-TN", 2, GetRandomValidatorNode(NodeActive).NodeAddress), IsNil)
		c.Assert(k.SetDynamicFeeAccumulator(ctx, types.NewDynamicFeeAccumulator("tn", "BTC.BTC", "THOR.RUNE")), IsNil)
		c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{Thorname: "tn", PairAssetA: "BTC.BTC", PairAssetB: "THOR.RUNE", DynamicBps: 3}), IsNil)
		fk := &faultyDynFeeKeeper{Keeper: k}
		tc.fault(fk, k)
		mgr.K = fk
		err := NewMigrator(mgr).Migrate21to22(ctx)
		c.Check(err, NotNil, Commentf(tc.name))
		if tc.want != "" {
			c.Check(err, ErrorMatches, tc.want, Commentf(tc.name))
		}
	}
}

// TestQueryDynamicFeeSearchFields covers the search fields on both record
// endpoints, a per-pair in-progress entry, and records written before pool
// volume existed (nil Uint, reported as "0").
func (s *DynamicFeeMgrSuite) TestQueryDynamicFeeSearchFields(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "tn", PairAssetA: pairA, PairAssetB: pairB,
		DynamicBps: 15, SearchDone: true,
		Probes: []types.DynamicFeeProbe{
			{Bps: 10, SignalSum: cosmos.NewUint(400), Epochs: 2},
			{Bps: 15, SignalSum: cosmos.NewUint(225), Epochs: 1},
		},
		History: []types.DynamicFeeEpochRecord{{Epoch: 3, VolumeTor: cosmos.NewUint(1), FeesTor: cosmos.NewUint(1), PoolVolumeTor: cosmos.NewUint(9)}},
	}), IsNil)
	seedSealable(ctx, newDynamicFeeMgr(k))

	qs := queryServer{mgr: mgr}
	all, err := qs.queryDynamicL1Fees(ctx, &types.QueryDynamicL1FeesRequest{})
	c.Assert(err, IsNil)
	c.Assert(all.Entries, HasLen, 1)
	c.Check(all.Entries[0].Phase, Equals, "track")

	byName, err := qs.queryDynamicL1FeesByThorname(ctx, &types.QueryDynamicL1FeesByThornameRequest{Thorname: "tn"})
	c.Assert(err, IsNil)
	c.Assert(byName.Pairs, HasLen, 1)
	c.Check(byName.Pairs[0].Phase, Equals, "track")
	c.Check(byName.Pairs[0].Probes, DeepEquals, []types.DynamicL1FeeProbe{
		{Bps: 10, Signal: "200", Epochs: 2},
		{Bps: 15, Signal: "225", Epochs: 1},
	})

	current, err := qs.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Assert(current.Entries, HasLen, 1)
	c.Check(current.Entries[0].PoolVolumeTor, Equals, "5000", Commentf("per-pair entries add their pair's live pool volume"))

	// Pre-pool-volume rows unmarshal with a nil Uint.
	mgr.K = &faultyDynFeeKeeper{Keeper: k, cdc: faultyCodec{BinaryCodec: k.Cdc(), mutate: func(m proto.Message) {
		switch v := m.(type) {
		case *types.DynamicFeeRecord:
			for i := range v.History {
				v.History[i].PoolVolumeTor = cosmos.Uint{}
			}
		case *types.DynamicFeeAccumulator:
			v.PoolVolumeTor = cosmos.Uint{}
		}
	}}}
	byName, err = qs.queryDynamicL1FeesByThorname(ctx, &types.QueryDynamicL1FeesByThornameRequest{Thorname: "tn"})
	c.Assert(err, IsNil)
	c.Check(byName.Pairs[0].History[0].PoolVolumeTor, Equals, "0")
	current, err = qs.queryDynamicL1FeesCurrent(ctx, &types.QueryDynamicL1FeesCurrentRequest{})
	c.Assert(err, IsNil)
	c.Check(current.Entries[0].PoolVolumeTor, Equals, "5000")
}

// TestCreditSwapOldAccumulator: an accumulator written before own pool volume
// existed (nil Uint) is credited rather than panicking.
func (s *DynamicFeeMgrSuite) TestCreditSwapOldAccumulator(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	newDynamicFeeMgr(&faultyDynFeeKeeper{Keeper: k, nilOwnVolume: true}).CreditSwap(ctx, []string{"tn"}, []cosmos.Uint{cosmos.NewUint(100)},
		common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000), cosmos.NewUint(10), true)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(acc.OwnPoolVolumeTor.Equal(cosmos.NewUint(1_000)), Equals, true)
}

// TestPairVolumeHelpers: the per-pair span volume stays sorted and unique,
// skips zero and nil credits, and sums only the requested pairs.
func (s *DynamicFeeMgrSuite) TestPairVolumeHelpers(c *C) {
	acc := types.NewDynamicFeeAccumulator("tn", types.DynamicFeeGlobalPair, types.DynamicFeeGlobalPair)
	acc.AddPairPoolVolume("ETH.ETH|THOR.RUNE", cosmos.NewUint(30))
	acc.AddPairPoolVolume("BTC.BTC|THOR.RUNE", cosmos.NewUint(10))
	acc.AddPairPoolVolume("BTC.BTC|THOR.RUNE", cosmos.NewUint(5))
	acc.AddPairPoolVolume("DOGE.DOGE|THOR.RUNE", cosmos.ZeroUint())
	acc.AddPairPoolVolume("DOGE.DOGE|THOR.RUNE", cosmos.Uint{})
	c.Assert(acc.PairPoolVolumes, HasLen, 2)
	c.Check(acc.PairPoolVolumes[0].Pair, Equals, "BTC.BTC|THOR.RUNE")
	c.Check(acc.PairPoolVolumes[0].VolumeTor.Equal(cosmos.NewUint(15)), Equals, true)
	c.Check(acc.PairPoolVolumes[1].Pair, Equals, "ETH.ETH|THOR.RUNE")

	// An entry decoded without a volume (nil Uint) is credited, not panicked on.
	acc.PairPoolVolumes[1].VolumeTor = cosmos.Uint{}
	acc.AddPairPoolVolume("ETH.ETH|THOR.RUNE", cosmos.NewUint(7))
	c.Check(acc.PairsPoolVolume([]string{"ETH.ETH|THOR.RUNE"}).Equal(cosmos.NewUint(7)), Equals, true)

	c.Check(acc.PairsPoolVolume([]string{"BTC.BTC|THOR.RUNE", "ETH.ETH|THOR.RUNE", "AVAX.AVAX|THOR.RUNE"}).Equal(cosmos.NewUint(22)), Equals, true)
	c.Check(acc.PairsPoolVolume(nil).IsZero(), Equals, true)
}

// TestLoadPoolAccumulatorsSkipsBadRows: an unreadable pool accumulator is
// skipped rather than failing the epoch.
func (s *DynamicFeeMgrSuite) TestLoadPoolAccumulatorsSkipsBadRows(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	newDynamicFeeMgr(k).CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(700))
	c.Check(loadDynamicFeePoolAccumulators(ctx, k), HasLen, 1)
	fk := &faultyDynFeeKeeper{Keeper: k, cdc: faultyCodec{BinaryCodec: k.Cdc(), fail: isPoolAcc}}
	c.Check(loadDynamicFeePoolAccumulators(ctx, fk), HasLen, 0)
}

// TestEndEpochSkipsAndOldRows: a record whose thorname is no longer enrolled
// (its whitelist key deleted outright) is left for pruning, and an
// accumulator written before own pool volume existed seals normally.
func (s *DynamicFeeMgrSuite) TestEndEpochSkipsAndOldRows(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	registerThorname(ctx, k, "gone", 0)
	registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	acc := types.NewDynamicFeeAccumulator("gone", pairA, pairB)
	acc.SwapCount, acc.VolumeTor = 1, cosmos.NewUint(1_000)
	c.Assert(k.SetDynamicFeeAccumulator(ctx, acc), IsNil)
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{Thorname: "gone", PairAssetA: pairA, PairAssetB: pairB, DynamicBps: 4, SpanStartHeight: 1}), IsNil)

	dfm := newDynamicFeeMgr(k)
	creditOneSwap(ctx, dfm, "tn", cosmos.NewUint(1_000), cosmos.NewUint(10))
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(10_000))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(newDynamicFeeMgr(&faultyDynFeeKeeper{Keeper: k, nilOwnVolume: true}).EndBlock(ctx), IsNil)

	gone, err := k.GetDynamicFeeRecord(ctx, "gone", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(gone.History, HasLen, 0, Commentf("not enrolled: not sealed"))
	rec, err := k.GetDynamicFeeRecord(ctx, "tn", pairA, pairB)
	c.Assert(err, IsNil)
	c.Check(rec.History, HasLen, 1, Commentf("a nil own volume reads as zero and still seals"))
}

// TestGlobalEmptySpanUsesLastPairs: a global record that drew no swaps is
// sealed empty at the cap against the pools it traded as of its last seal.
func (s *DynamicFeeMgrSuite) TestGlobalEmptySpanUsesLastPairs(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	setDynamicFeeTestMimirs(ctx, k)
	k.SetMimir(ctx, "L1DynamicFeeMaxEpochBlocks", 10)
	dfm := newDynamicFeeMgr(k)
	registerThorname(ctx, k, "glob", types.DynamicFeeStateGlobal)
	g := types.DynamicFeeGlobalPair
	btcA, btcB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "glob", PairAssetA: g, PairAssetB: g, DynamicBps: 9, SpanStartHeight: 10,
		Pairs: []string{btcA + "|" + btcB},
	}), IsNil)
	dfm.CreditPoolVolume(ctx, common.BTCAsset, common.RuneAsset(), cosmos.NewUint(4_000))
	dfm.CreditPoolVolume(ctx, common.ETHAsset, common.RuneAsset(), cosmos.NewUint(9_000))
	ctx = ctx.WithBlockHeight(20)
	c.Assert(dfm.EndBlock(ctx), IsNil)

	rec, err := k.GetDynamicFeeRecord(ctx, "glob", g, g)
	c.Assert(err, IsNil)
	c.Assert(rec.History, HasLen, 1)
	c.Check(rec.History[0].PoolVolumeTor.Equal(cosmos.NewUint(4_000)), Equals, true, Commentf("BTC only: the pair it traded"))
	c.Check(rec.History[0].FeesTor.IsZero(), Equals, true)
}

// TestCreditSwapFaultsCreditNothing: a memo whose affiliates all carry zero
// bps selects nobody, and a failed record or accumulator read or write leaves
// no partial credit behind.
func (s *DynamicFeeMgrSuite) TestCreditSwapFaultsCreditNothing(c *C) {
	pairA, pairB, _ := dynamicFeePairKey(common.BTCAsset, common.RuneAsset())
	for _, tc := range []struct {
		name  string
		bps   uint64
		fault func(*faultyDynFeeKeeper)
	}{
		{name: "zero affiliate bps", bps: 0, fault: func(*faultyDynFeeKeeper) {}},
		{name: "record read fails", bps: 100, fault: func(f *faultyDynFeeKeeper) { f.failGetRecord = true }},
		{name: "record create fails", bps: 100, fault: func(f *faultyDynFeeKeeper) { f.failSetRecord = true }},
		{name: "accumulator read fails", bps: 100, fault: func(f *faultyDynFeeKeeper) { f.failGetAcc = true }},
		{name: "accumulator write fails", bps: 100, fault: func(f *faultyDynFeeKeeper) { f.failSetAcc = true }},
	} {
		ctx, mgr := setupManagerForTest(c)
		k := mgr.Keeper()
		setDynamicFeeTestMimirs(ctx, k)
		registerThorname(ctx, k, "tn", types.DynamicFeeStatePerPair)
		fk := &faultyDynFeeKeeper{Keeper: k}
		tc.fault(fk)
		global := newDynamicFeeMgr(fk).CreditSwap(ctx, []string{"tn"}, []cosmos.Uint{cosmos.NewUint(tc.bps)},
			common.BTCAsset, common.RuneAsset(), cosmos.NewUint(1_000), cosmos.NewUint(10), true)
		c.Check(global, Equals, false, Commentf(tc.name))
		acc, err := k.GetDynamicFeeAccumulator(ctx, "tn", pairA, pairB)
		c.Assert(err, IsNil)
		c.Check(acc.VolumeTor.IsZero(), Equals, true, Commentf(tc.name))
	}
}
