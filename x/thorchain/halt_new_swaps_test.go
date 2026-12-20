package thorchain

import (
	"strings"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/app/params"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// HaltNewSwaps / Halt<Chain>NewSwaps refuse new swaps at ingress (observed L1
// inbounds are refunded, native MsgDeposit swaps fail), while swaps already
// queued keep executing so the queue drains. HaltTrading still freezes both.
type HaltNewSwapsSuite struct{}

var _ = Suite(&HaltNewSwapsSuite{})

// runObservedSwap sends a finalised 3 ETH inbound with the given memo through
// the observed-tx handler, after applying the mimirs. It reports whether the
// inbound was refunded to its sender and whether it reached a swap queue.
func runObservedSwap(c *C, memo string, mimirs map[string]int64) (refunded, queued bool) {
	ctx, mgr := setupManagerForTest(c)
	helper := NewObservedTxInHandlerTestHelper(mgr.Keeper())
	mgr.K = helper
	msg := setupAnLegitObservedTx(ctx, helper, c)
	msg.Txs[0].Tx.Memo = memo
	// analyze-ignore(map-iteration): test setup, order doesn't matter
	for key, value := range mimirs {
		helper.Keeper.SetMimir(ctx, key, value)
	}
	result, err := NewObservedTxInHandler(mgr).Run(ctx, msg)
	c.Assert(err, IsNil)
	c.Assert(result, NotNil)

	tx := msg.Txs[0].Tx
	txOut, err := helper.GetTxOut(ctx, ctx.BlockHeight())
	c.Assert(err, IsNil)
	for _, item := range txOut.TxArray {
		if item.InHash.Equals(tx.ID) && item.ToAddress.Equals(tx.FromAddress) {
			refunded = true
		}
	}
	if _, err = helper.Keeper.GetSwapQueueItem(ctx, tx.ID, 0); err == nil {
		queued = true
	}
	if _, err = helper.Keeper.GetAdvSwapQueueItem(ctx, tx.ID, 0); err == nil {
		queued = true
	}
	return refunded, queued
}

func (s *HaltNewSwapsSuite) TestIngress(c *C) {
	swapMemo := "=:THOR.RUNE:" + GetRandomTHORAddress().String()
	toBTCMemo := "=:BTC.BTC:" + GetRandomBTCAddress().String()
	testCases := []struct {
		name     string
		memo     string
		mimirs   map[string]int64
		refunded bool
		queued   bool
	}{
		{"no halt: queued", swapMemo, nil, false, true},
		{"source chain halted: refunded", swapMemo, map[string]int64{"HaltETHNewSwaps": 1}, true, false},
		{"target chain halted: refunded", toBTCMemo, map[string]int64{"HaltBTCNewSwaps": 1}, true, false},
		{"THORChain has no per-chain key: queued", swapMemo, map[string]int64{"HaltTHORNewSwaps": 1}, false, true},
		{"global halt: refunded", swapMemo, map[string]int64{"HaltNewSwaps": 1}, true, false},
		{"other chain halted: queued", swapMemo, map[string]int64{"HaltBTCNewSwaps": 1}, false, true},
		{"halt at a future height: queued", swapMemo, map[string]int64{"HaltNewSwaps": 1_000_000_000}, false, true},
		{"halt voted off (0): queued", swapMemo, map[string]int64{"HaltNewSwaps": 0}, false, true},
		{"add liquidity is not a swap: not refunded", "add:ETH.ETH", map[string]int64{"HaltNewSwaps": 1}, false, false},
	}
	for _, tc := range testCases {
		refunded, queued := runObservedSwap(c, tc.memo, tc.mimirs)
		c.Check(refunded, Equals, tc.refunded, Commentf(tc.name))
		c.Check(queued, Equals, tc.queued, Commentf(tc.name))
	}
}

// A streaming swap queued before the halt is still selected each interval
// under Halt<Chain>NewSwaps; HaltTrading still skips it.
func (s *HaltNewSwapsSuite) TestLegacyQueueStillSelects(c *C) {
	ctx, k := setupKeeperForTest(c)
	queue := newSwapQueue(k)

	ethAddr := GetRandomETHAddress()
	tx := common.NewTx(
		GetRandomTxHash(), ethAddr, ethAddr,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One*100))),
		common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One))},
		"",
	)
	msg := NewMsgSwap(tx, common.BTCAsset, GetRandomBTCAddress(), cosmos.ZeroUint(), common.NoAddress, cosmos.ZeroUint(), "", "", nil, types.SwapType_market, 10, 20, types.SwapVersion_v1, GetRandomBech32Addr())
	c.Assert(k.SetSwapQueueItem(ctx, *msg, 0), IsNil)
	swp := msg.GetStreamingSwap()
	swp.LastHeight = ctx.BlockHeight()
	k.SetStreamingSwap(ctx, swp)
	ctx = ctx.WithBlockHeight(swp.LastHeight + int64(swp.Interval))

	k.SetMimir(ctx, "HaltETHNewSwaps", 1)
	k.SetMimir(ctx, "HaltBTCNewSwaps", 1)
	items, err := queue.FetchQueue(ctx)
	c.Assert(err, IsNil)
	c.Check(items, HasLen, 1)

	k.SetMimir(ctx, "HaltETHTrading", 1)
	items, err = queue.FetchQueue(ctx)
	c.Assert(err, IsNil)
	c.Check(items, HasLen, 0)
}

// A streaming market swap and a live resting limit order queued before the
// halt are still ready (and not done) under the new-swap keys; HaltTrading
// still skips them.
func (s *HaltNewSwapsSuite) TestAdvQueueStillReady(c *C) {
	for _, swapType := range []types.SwapType{types.SwapType_market, types.SwapType_limit} {
		ctx, k := setupKeeperForTest(c)
		k.SetMimir(ctx, constants.EnableAdvSwapQueue.String(), int64(types.AdvSwapQueueModeEnabled))
		vm := newSwapQueueAdv(k)
		msg := MsgSwap{
			Tx:                 common.Tx{Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(100))}},
			TargetAsset:        common.BTCAsset,
			SwapType:           swapType,
			InitialBlockHeight: ctx.BlockHeight() - 1,
			// For a limit swap, Interval is its TTL: 100 blocks, placed a block ago.
			State: &types.SwapState{
				Quantity: 10, Interval: 100, LastHeight: ctx.BlockHeight() - 1,
				Deposit: cosmos.NewUint(100), In: cosmos.ZeroUint(),
			},
		}
		if swapType == types.SwapType_market {
			msg.State.Interval = 1
		}
		c.Assert(vm.isSwapReady(ctx, msg), Equals, true, Commentf(swapType.String()))
		c.Assert(vm.IsDone(ctx, msg), Equals, false, Commentf(swapType.String()))

		k.SetMimir(ctx, "HaltNewSwaps", 1)
		k.SetMimir(ctx, "HaltETHNewSwaps", 1)
		c.Check(vm.isSwapReady(ctx, msg), Equals, true, Commentf(swapType.String()))
		c.Check(vm.IsDone(ctx, msg), Equals, false, Commentf(swapType.String()))

		k.SetMimir(ctx, "HaltTrading", 1)
		c.Check(vm.isSwapReady(ctx, msg), Equals, false, Commentf(swapType.String()))
	}
}

// A resting limit order that reaches its TTL under Halt<Chain>NewSwaps is
// settled as expired, and its limit index entry goes with it. The regression
// suite's queue endpoints read only the items, so a stale index would pass
// there; this checks the index itself.
func (s *HaltNewSwapsSuite) TestLimitExpiryClearsIndex(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	k.SetMimir(ctx, constants.EnableAdvSwapQueue.String(), int64(types.AdvSwapQueueModeEnabled))
	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.BalanceRune = cosmos.NewUint(10000 * common.One)
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.Status = PoolAvailable
	c.Assert(k.SetPool(ctx, pool), IsNil)
	vault := GetRandomVault()
	vault.AddFunds(common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))})
	c.Assert(k.SetVault(ctx, vault), IsNil)

	vaultAddr, err := vault.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	dest := GetRandomTHORAddress()
	const ttl = 5
	msg := NewMsgSwap(
		common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.ETHChain,
			FromAddress: GetRandomETHAddress(),
			ToAddress:   vaultAddr,
			Coins:       common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One))},
			Gas:         common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10000))},
			Memo:        "=<:THOR.RUNE:" + dest.String(),
		}, common.RuneAsset(), dest, cosmos.NewUint(1_000_000*common.One), common.NoAddress, cosmos.ZeroUint(),
		"", "", nil, types.SwapType_limit, 0, ttl, types.SwapVersion_v2, GetRandomBech32Addr(),
	)
	vm := newSwapQueueAdv(k)
	c.Assert(vm.AddSwapQueueItem(ctx, mgr, msg), IsNil)
	queued, err := k.GetAdvSwapQueueItem(ctx, msg.Tx.ID, 0)
	c.Assert(err, IsNil)
	ok, err := k.HasAdvSwapQueueIndex(ctx, queued)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true, Commentf("index written when the order rests"))
	c.Assert(k.AdvSwapQueueIndexesEmpty(ctx), Equals, false)

	k.SetMimir(ctx, "HaltETHNewSwaps", 1)
	ctx = ctx.WithBlockHeight(queued.InitialBlockHeight + ttl).WithEventManager(cosmos.NewEventManager())
	c.Assert(vm.EndBlock(ctx, mgr, false), IsNil)

	expired := false
	for _, e := range ctx.EventManager().Events() {
		for _, a := range e.Attributes {
			if e.Type == "refund" && a.Key == "reason" && a.Value == "limit swap expired" {
				expired = true
			}
		}
	}
	c.Check(expired, Equals, true, Commentf("limit swap expired refund"))
	c.Check(k.HasAdvSwapQueueItem(ctx, msg.Tx.ID, 0), Equals, false, Commentf("item removed"))
	ok, err = k.HasAdvSwapQueueIndex(ctx, queued)
	c.Assert(err, IsNil)
	c.Check(ok, Equals, false, Commentf("index entry removed"))
	c.Check(k.AdvSwapQueueIndexesEmpty(ctx), Equals, true, Commentf("no index left"))
}

// A market swap queued before the halt executes under Halt<Chain>NewSwaps:
// execution re-runs SwapHandler.validate, which doesn't check the new keys.
// Under Halt<Chain>Trading the legacy queue refunds it instead (streaming swaps
// and advanced-queue swaps are skipped rather than refunded).
func (s *HaltNewSwapsSuite) TestQueuedSwapExecutes(c *C) {
	for _, tc := range []struct {
		key      string
		executes bool
	}{
		{"HaltETHNewSwaps", true},
		{"HaltNewSwaps", true},
		{"HaltETHTrading", false},
	} {
		ctx, mgr := setupManagerForTest(c)
		pool := NewPool()
		pool.Asset = common.ETHAsset
		pool.BalanceRune = cosmos.NewUint(10000 * common.One)
		pool.BalanceAsset = cosmos.NewUint(100 * common.One)
		pool.Status = PoolAvailable
		c.Assert(mgr.Keeper().SetPool(ctx, pool), IsNil)
		// the RUNE payout needs an active asgard vault outside mocknet
		c.Assert(mgr.Keeper().SetVault(ctx, GetRandomVault()), IsNil)

		dest := GetRandomTHORAddress()
		msg := NewMsgSwap(
			common.Tx{
				ID:          GetRandomTxHash(),
				Chain:       common.ETHChain,
				FromAddress: GetRandomETHAddress(),
				ToAddress:   GetRandomETHAddress(),
				Coins:       common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One))},
				Gas:         common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10000))},
				Memo:        "=:THOR.RUNE:" + dest.String(),
			}, common.RuneAsset(), dest, cosmos.ZeroUint(), common.NoAddress, cosmos.ZeroUint(),
			"", "", nil, types.SwapType_market, 0, 0, types.SwapVersion_v1, GetRandomBech32Addr(),
		)
		c.Assert(addSwap(ctx, mgr, *msg), IsNil)
		c.Assert(ctx.BlockHeight() >= 1, Equals, true)
		mgr.Keeper().SetMimir(ctx, tc.key, 1)

		ctx = ctx.WithEventManager(cosmos.NewEventManager())
		c.Assert(newSwapQueue(mgr.Keeper()).EndBlock(ctx, mgr), IsNil)

		swapped, haltRefund := false, false
		for _, e := range ctx.EventManager().Events() {
			for _, a := range e.Attributes {
				if e.Type == "swap" && a.Key == "id" && a.Value == msg.Tx.ID.String() {
					swapped = true
				}
				if e.Type == "refund" && a.Key == "reason" && strings.Contains(a.Value, "trading is halted") {
					haltRefund = true
				}
			}
		}
		c.Check(swapped, Equals, tc.executes, Commentf("%s: swap event", tc.key))
		c.Check(haltRefund, Equals, !tc.executes, Commentf("%s: trading-halt refund", tc.key))
		_, err := mgr.Keeper().GetSwapQueueItem(ctx, msg.Tx.ID, 0)
		c.Check(err, NotNil, Commentf("%s: swap left the queue", tc.key))
	}
}

// inbound_addresses reports new_swaps_paused per chain, without setting
// halted (trading itself is not halted).
func (s *QuerierSuite) TestQueryInboundAddressesNewSwapsPaused(c *C) {
	ctx, mgr := setupManagerForTest(c)
	vault := NewVault(ctx.BlockHeight()-1, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain, common.BTCChain}.Strings(), nil)
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)

	txConfig, err := params.TxConfig(s.mgr.cdc, nil)
	c.Assert(err, IsNil)
	queryServer := NewQueryServerImpl(mgr, txConfig, s.kb)
	paused := func() map[string]bool {
		resp, err := queryServer.InboundAddresses(ctx, &types.QueryInboundAddressesRequest{})
		c.Assert(err, IsNil)
		out := map[string]bool{}
		for _, inbound := range resp.InboundAddresses {
			c.Check(inbound.Halted, Equals, false, Commentf(inbound.Chain))
			out[inbound.Chain] = inbound.NewSwapsPaused
		}
		return out
	}

	c.Check(paused(), DeepEquals, map[string]bool{"ETH": false, "BTC": false})
	mgr.Keeper().SetMimir(ctx, "HaltETHNewSwaps", 1)
	c.Check(paused(), DeepEquals, map[string]bool{"ETH": true, "BTC": false})
	mgr.Keeper().SetMimir(ctx, "HaltNewSwaps", 1)
	c.Check(paused(), DeepEquals, map[string]bool{"ETH": true, "BTC": true})
}

// Swap and limit quotes are refused when the swap would be refused, from an L1
// or a native asset. A pair whose chains aren't paused is still quoted. The
// fixture has no vaults or nodes, so a quote that gets past the check fails at
// the next step; the negative cases assert that later error, proving they got
// past the check rather than failing before it.
func (s *HaltNewSwapsSuite) TestQuoteRefused(c *C) {
	ctx, mgr := setupManagerForTest(c)
	qs := queryServer{mgr: mgr}
	// /quote/limit needs the advanced queue, which is off by default outside mocknet
	mgr.Keeper().SetMimir(ctx, constants.EnableAdvSwapQueue.String(), int64(types.AdvSwapQueueModeEnabled))
	for _, asset := range []common.Asset{common.BTCAsset, common.ETHAsset} {
		pool := NewPool()
		pool.Asset = asset
		pool.BalanceRune = cosmos.NewUint(10000 * common.One)
		pool.BalanceAsset = cosmos.NewUint(100 * common.One)
		pool.Status = PoolAvailable
		c.Assert(mgr.Keeper().SetPool(ctx, pool), IsNil)
	}
	quote := func(from, to common.Asset, dest common.Address) string {
		_, err := qs.queryQuoteSwap(ctx, &types.QueryQuoteSwapRequest{
			FromAsset:   from.String(),
			ToAsset:     to.String(),
			Amount:      cosmos.NewUint(common.One).String(),
			Destination: dest.String(),
		})
		c.Assert(err, NotNil)
		return err.Error()
	}
	quoteLimit := func(from, to common.Asset, dest common.Address) string {
		_, err := qs.queryQuoteLimit(ctx, &types.QueryQuoteLimitRequest{
			FromAsset:   from.String(),
			ToAsset:     to.String(),
			Amount:      cosmos.NewUint(common.One).String(),
			TargetOut:   cosmos.NewUint(common.One).String(),
			Destination: dest.String(),
		})
		c.Assert(err, NotNil)
		return err.Error()
	}
	const halted = "new swaps are halted"
	ethDest, btcDest := GetRandomETHAddress(), GetRandomBTCAddress()

	c.Check(quote(common.BTCAsset, common.ETHAsset, ethDest), Equals, "no active vault for chain BTC")
	c.Check(quoteLimit(common.BTCAsset, common.ETHAsset, ethDest), Equals, "failed to get inbound address: no active vault for chain BTC")

	mgr.Keeper().SetMimir(ctx, "HaltETHNewSwaps", 1)
	c.Check(quote(common.BTCAsset, common.ETHAsset, ethDest), Equals, halted)      // target chain
	c.Check(quote(common.ETHAsset, common.BTCAsset, btcDest), Equals, halted)      // source chain
	c.Check(quoteLimit(common.BTCAsset, common.ETHAsset, ethDest), Equals, halted) // target chain
	c.Check(quoteLimit(common.ETHAsset, common.BTCAsset, btcDest), Equals, halted) // source chain
	// native source: MsgDeposit swaps are refused too, so the quote is
	c.Check(quote(common.RuneAsset(), common.ETHAsset, ethDest), Equals, halted)
	// a pair that doesn't touch the paused chain gets past the check
	c.Check(quote(common.RuneAsset(), common.BTCAsset, btcDest), Equals, "failed to simulate swap: no active node accounts")
	// trade, secured and synthetic assets count as their layer1 chain
	thorDest := GetRandomRUNEAddress()
	c.Check(quote(common.ETHAsset.GetTradeAsset(), common.BTCAsset, btcDest), Equals, halted)
	c.Check(quote(common.ETHAsset.GetSecuredAsset(), common.BTCAsset, btcDest), Equals, halted)
	c.Check(quote(common.RuneAsset(), common.ETHAsset.GetTradeAsset(), thorDest), Equals, halted)
	c.Check(quote(common.RuneAsset(), common.ETHAsset.GetSyntheticAsset(), thorDest), Equals, halted)
	c.Check(quoteLimit(common.ETHAsset.GetTradeAsset(), common.BTCAsset, btcDest), Equals, halted)

	// voted back to 0, the quote goes through again
	mgr.Keeper().SetMimir(ctx, "HaltETHNewSwaps", 0)
	c.Check(quote(common.BTCAsset, common.ETHAsset, ethDest), Equals, "no active vault for chain BTC")
	c.Check(quote(common.RuneAsset(), common.ETHAsset, ethDest), Equals, "failed to simulate swap: no active node accounts")

	// the global key refuses every pair from the height it is set to, not before
	mgr.Keeper().SetMimir(ctx, "HaltNewSwaps", ctx.BlockHeight()+1)
	c.Check(quote(common.RuneAsset(), common.BTCAsset, btcDest), Equals, "failed to simulate swap: no active node accounts")
	mgr.Keeper().SetMimir(ctx, "HaltNewSwaps", ctx.BlockHeight())
	c.Check(quote(common.RuneAsset(), common.BTCAsset, btcDest), Equals, halted)
	c.Check(quote(common.BTCAsset, common.ETHAsset, ethDest), Equals, halted)
	c.Check(quote(common.ETHAsset.GetTradeAsset(), common.RuneAsset(), thorDest), Equals, halted)
	c.Check(quoteLimit(common.BTCAsset, common.ETHAsset, ethDest), Equals, halted)
	c.Check(quoteLimit(common.RuneAsset(), common.BTCAsset, btcDest), Equals, halted)
	mgr.Keeper().SetMimir(ctx, "HaltNewSwaps", 0)
	c.Check(quote(common.RuneAsset(), common.BTCAsset, btcDest), Equals, "failed to simulate swap: no active node accounts")
}

// A native swap sent with MsgDeposit fails under the keys for its source or
// target chain, or the global key. Other chains and THORChain don't refuse it.
func (s *HaltNewSwapsSuite) TestDepositSwapRefused(c *C) {
	testCases := []struct {
		name   string
		mimirs map[string]int64
		halted bool
	}{
		{"no halt", nil, false},
		{"target chain halted", map[string]int64{"HaltDOGENewSwaps": 1}, true},
		{"global halt", map[string]int64{"HaltNewSwaps": 1}, true},
		{"other chain halted", map[string]int64{"HaltBTCNewSwaps": 1}, false},
		{"THORChain has no per-chain key", map[string]int64{"HaltTHORNewSwaps": 1}, false},
		{"halt at a future height", map[string]int64{"HaltNewSwaps": 1_000_000_000}, false},
	}
	for _, tc := range testCases {
		ctx, k := setupKeeperForTest(c)
		c.Assert(k.SetNodeAccount(ctx, GetRandomValidatorNode(NodeActive)), IsNil)
		pool := NewPool()
		pool.Asset = common.DOGEAsset
		pool.BalanceAsset = cosmos.NewUint(100 * common.One)
		pool.BalanceRune = cosmos.NewUint(100 * common.One)
		pool.Status = PoolAvailable
		c.Assert(k.SetPool(ctx, pool), IsNil)
		// analyze-ignore(map-iteration): test setup, order doesn't matter
		for key, value := range tc.mimirs {
			k.SetMimir(ctx, key, value)
		}
		addr := GetRandomBech32Addr()
		FundAccount(c, ctx, k, addr, 300*common.One)
		coins := common.Coins{common.NewCoin(common.RuneNative, cosmos.NewUint(200*common.One))}
		msg := NewMsgDeposit(coins, "=:DOGE.DOGE:"+GetRandomDOGEAddress().String(), addr)

		_, err := NewDepositHandler(NewDummyMgrWithKeeper(k)).handle(ctx, *msg, 0)
		if tc.halted {
			c.Check(err, ErrorMatches, "new swaps are halted", Commentf(tc.name))
		} else {
			c.Check(err, IsNil, Commentf(tc.name))
		}
	}
}
