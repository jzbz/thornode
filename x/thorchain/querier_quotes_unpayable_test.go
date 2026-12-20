package thorchain

import (
	"strings"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

// The swap and limit quotes reject a BTC destination, and the swap quote a BTC
// refund address, that passes IsChain but that the UTXO signer cannot pay, as
// swap intake and refundTx do.
func (s *QuotesSuite) TestQuoteUnpayableBTCAddresses(c *C) {
	ctx, mgr := setupManagerForTest(c)
	qs := queryServer{mgr: mgr}
	mgr.Keeper().SetMimir(ctx, constants.EnableAdvSwapQueue.String(), 1)
	mgr.Keeper().SetMimir(ctx, constants.L1SlipMinBps.String(), 1)
	c.Assert(mgr.Keeper().SetNodeAccount(ctx, GetRandomValidatorNode(NodeActive)), IsNil)
	vault := NewVaultV2(ctx.BlockHeight(), ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.THORChain, common.BTCChain}.Strings(), nil, GetRandomEd25519PubKey())
	vault.AddFunds(common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(100*common.One))))
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)
	pool := NewPool()
	pool.Asset = common.BTCAsset
	pool.BalanceAsset = cosmos.NewUint(1000 * common.One)
	pool.BalanceRune = cosmos.NewUint(10_000 * common.One)
	pool.LPUnits = cosmos.NewUint(100)
	c.Assert(mgr.Keeper().SetPool(ctx, pool), IsNil)
	c.Assert(mgr.Keeper().SaveNetworkFee(ctx, common.BTCChain, NewNetworkFee(common.BTCChain, 250, 10)), IsNil)

	payable, unpayable, _ := btcPayabilityTestAddresses()
	for _, tc := range []struct {
		addr    common.Address
		payable bool
	}{
		{payable, true},
		{unpayable, false},
	} {
		comment := Commentf("address %s", tc.addr)

		// RUNE -> BTC with addr as the destination.
		swap, err := qs.queryQuoteSwap(ctx, &types.QueryQuoteSwapRequest{FromAsset: common.RuneNative.String(), ToAsset: common.BTCAsset.String(), Amount: "100000000", Destination: tc.addr.String()})
		limit, limitErr := qs.queryQuoteLimit(ctx, &types.QueryQuoteLimitRequest{FromAsset: common.RuneNative.String(), ToAsset: common.BTCAsset.String(), Amount: "100000000", Destination: tc.addr.String(), TargetOut: "1000"})
		if tc.payable {
			c.Assert(err, IsNil, comment)
			c.Check(strings.Contains(swap.Memo, tc.addr.String()), Equals, true, comment)
			c.Assert(limitErr, IsNil, comment)
			c.Check(strings.Contains(limit.Memo, tc.addr.String()), Equals, true, comment)
		} else {
			c.Check(err, ErrorMatches, ".*bad destination address.*cannot be paid.*", comment)
			c.Check(limitErr, ErrorMatches, ".*bad destination.*", comment)
		}

		// BTC -> RUNE with addr as the refund address. Extended allows the memo
		// past BTC's 80 bytes, so a payable refund address must make it into the
		// memo.
		refund, err := qs.queryQuoteSwap(ctx, &types.QueryQuoteSwapRequest{FromAsset: common.BTCAsset.String(), ToAsset: common.RuneNative.String(), Amount: "100000000", Destination: GetRandomTHORAddress().String(), RefundAddress: tc.addr.String(), Extended: true})
		if tc.payable {
			c.Assert(err, IsNil, comment)
			c.Check(strings.Contains(refund.Memo, "/"+tc.addr.String()), Equals, true, comment)
		} else {
			c.Check(err, ErrorMatches, ".*refund address.*cannot be paid on BTC.*", comment)
		}
	}
}
