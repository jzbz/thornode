package keeperv1

import (
	"fmt"
	"strings"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/common/tcysmartcontract"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type InvariantsSuite struct{}

var _ = Suite(&InvariantsSuite{})

func (s *InvariantsSuite) TestAffiliateCollectorInvariantRejectsEmptyTHORName(c *C) {
	for _, amount := range []uint64{0, 100} {
		ctx, k := setupKeeperForTest(c)
		if amount > 0 {
			FundModule(c, ctx, k, AffiliateCollectorName, amount)
		}
		// Bypass the public setter to simulate invalid persisted state. Even a
		// fully funded unnamed collector must fail the invariant.
		k.setAffiliateCollector(ctx, k.GetKey(prefixAffiliateCollector, ""), AffiliateFeeCollector{RuneAmount: cosmos.NewUint(amount)})
		messages, broken := AffilliateCollectorInvariant(k)(ctx)
		c.Assert(broken, Equals, true)
		c.Assert(messages, DeepEquals, []string{"affiliate collector THORName cannot be empty"})
	}
}

func (s *InvariantsSuite) TestAsgardInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	// empty the starting balance of asgard
	runeBal := k.GetRuneBalanceOfModule(ctx, AsgardName)
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), runeBal))
	c.Assert(k.SendFromModuleToModule(ctx, AsgardName, ReserveName, coins), IsNil)

	pool := NewPool()
	pool.Asset = common.BTCAsset
	pool.BalanceRune = cosmos.NewUint(1000)
	pool.PendingInboundRune = cosmos.NewUint(100)
	c.Assert(k.SetPool(ctx, pool), IsNil)

	// derived asset pools are not included in expectations
	pool = NewPool()
	pool.Asset = common.BTCAsset.GetDerivedAsset()
	pool.BalanceRune = cosmos.NewUint(666)
	pool.PendingInboundRune = cosmos.NewUint(777)
	c.Assert(k.SetPool(ctx, pool), IsNil)

	// savers pools are not included in expectations
	pool = NewPool()
	pool.Asset = common.BTCAsset.GetSyntheticAsset()
	pool.BalanceRune = cosmos.NewUint(666)
	pool.PendingInboundRune = cosmos.NewUint(777)
	c.Assert(k.SetPool(ctx, pool), IsNil)

	swapMsg := MsgSwap{
		Tx: GetRandomTx(),
	}
	swapMsg.Tx.Coins = common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(2000)))
	c.Assert(k.SetSwapQueueItem(ctx, swapMsg, 0), IsNil)

	// synth swaps are ignored
	swapMsg.Tx.Coins = common.NewCoins(common.NewCoin(common.BTCAsset.GetSyntheticAsset(), cosmos.NewUint(666)))
	c.Assert(k.SetSwapQueueItem(ctx, swapMsg, 1), IsNil)

	// layer1 swaps are ignored
	swapMsg.Tx.Coins = common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(777)))
	c.Assert(k.SetSwapQueueItem(ctx, swapMsg, 2), IsNil)

	invariant := AsgardInvariant(k)

	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 2)
	c.Assert(msg[0], Equals, "insolvent: 666btc/btc")
	c.Assert(msg[1], Equals, "insolvent: 3100rune")

	// send the expected amount to asgard
	expCoins := common.NewCoins(
		common.NewCoin(common.BTCAsset.GetSyntheticAsset(), cosmos.NewUint(666)),
		common.NewCoin(common.RuneAsset(), cosmos.NewUint(3100)),
	)
	for _, coin := range expCoins {
		c.Assert(k.MintToModule(ctx, ModuleName, coin), IsNil)
	}
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, AsgardName, expCoins), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// send a little more to make asgard oversolvent
	extraCoins := common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(1)))
	c.Assert(k.SendFromModuleToModule(ctx, ReserveName, AsgardName, extraCoins), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "oversolvent: 1rune")
}

// TestVaultDeficitInvariant verifies same-asset coins and deficit break the invariant.
func (s *InvariantsSuite) TestVaultDeficitInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	vault := NewVault(ctx.BlockHeight(), ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), []ChainContract{})
	vault.Coins = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(10)))
	vault.Deficit = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1)))
	c.Assert(k.SetVault(ctx, vault), IsNil)

	msg, broken := VaultDeficitInvariant(k)(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, HasLen, 1)
	c.Assert(msg[0], Equals, fmt.Sprintf("vault_deficit: vault %s has both coins and deficit for ETH.ETH: coins=10 deficit=1", vault.PubKey))
}

// TestVaultDeficitInvariantAllowsDifferentAssets verifies different assets do not break the invariant.
func (s *InvariantsSuite) TestVaultDeficitInvariantAllowsDifferentAssets(c *C) {
	ctx, k := setupKeeperForTest(c)

	vault := NewVault(ctx.BlockHeight(), ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain, common.BTCChain}.Strings(), []ChainContract{})
	vault.Coins = common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(10)))
	vault.Deficit = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1)))
	c.Assert(k.SetVault(ctx, vault), IsNil)

	msg, broken := VaultDeficitInvariant(k)(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)
}

// TestVaultDeficitInvariantAggregatesDuplicates verifies duplicate entries are summed by asset.
func (s *InvariantsSuite) TestVaultDeficitInvariantAggregatesDuplicates(c *C) {
	ctx, k := setupKeeperForTest(c)

	vault := NewVault(ctx.BlockHeight(), ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), []ChainContract{})
	vault.Coins = common.Coins{
		common.NewCoin(common.ETHAsset, cosmos.NewUint(4)),
		common.NewCoin(common.ETHAsset, cosmos.NewUint(6)),
	}
	vault.Deficit = common.Coins{
		common.NewCoin(common.ETHAsset, cosmos.ZeroUint()),
		common.NewCoin(common.ETHAsset, cosmos.NewUint(1)),
	}
	c.Assert(k.SetVault(ctx, vault), IsNil)

	msg, broken := VaultDeficitInvariant(k)(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, HasLen, 1)
	c.Assert(msg[0], Equals, fmt.Sprintf("vault_deficit: vault %s has both coins and deficit for ETH.ETH: coins=10 deficit=1", vault.PubKey))
}

func (s *InvariantsSuite) TestBondInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	node := GetRandomValidatorNode(NodeActive)
	node.Bond = cosmos.NewUint(1000)
	c.Assert(k.SetNodeAccount(ctx, node), IsNil)

	node = GetRandomValidatorNode(NodeActive)
	node.Bond = cosmos.NewUint(100)
	c.Assert(k.SetNodeAccount(ctx, node), IsNil)

	network := NewNetwork()
	network.BondRewardRune = cosmos.NewUint(2000)
	c.Assert(k.SetNetwork(ctx, network), IsNil)

	invariant := BondInvariant(k)

	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "insolvent: 3100rune")

	expRune := common.NewCoin(common.RuneAsset(), cosmos.NewUint(3100))
	c.Assert(k.MintToModule(ctx, ModuleName, expRune), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, BondName, common.NewCoins(expRune)), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// send more to make bond oversolvent
	c.Assert(k.MintToModule(ctx, ModuleName, expRune), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, BondName, common.NewCoins(expRune)), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "oversolvent: 3100rune")
}

func (s *InvariantsSuite) TestTHORChainInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	invariant := THORChainInvariant(k)

	// should pass since it has no coins
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// send some coins to make it oversolvent
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(1)))
	c.Assert(k.SendFromModuleToModule(ctx, AsgardName, ModuleName, coins), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "oversolvent: 1rune")
}

func (s *InvariantsSuite) TestTCYClaimInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	invariant := TCYClaimInvariant(k)

	// empty state: no module balance, no claimers -> not broken
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// fund the claim module with TCY but no claimer records ->
	// fully protocol-owned, not broken (surplus is expected, not flagged)
	balance := cosmos.NewUint(1000)
	tcyCoin := common.NewCoin(common.TCY, balance)
	c.Assert(k.MintToModule(ctx, ModuleName, tcyCoin), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, TCYClaimingName, common.NewCoins(tcyCoin)), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// add claimer records summing to less than the module balance ->
	// the difference is protocol-owned, still not broken
	c.Assert(k.SetTCYClaimer(ctx, types.NewTCYClaimer(GetRandomETHAddress(), common.ETHAsset, cosmos.NewUint(400))), IsNil)
	c.Assert(k.SetTCYClaimer(ctx, types.NewTCYClaimer(GetRandomETHAddress(), common.ETHAsset, cosmos.NewUint(500))), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// equality (sum == balance) -> still not broken
	c.Assert(k.SetTCYClaimer(ctx, types.NewTCYClaimer(GetRandomETHAddress(), common.ETHAsset, cosmos.NewUint(100))), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// claimer sum exceeds module balance by 50 -> insolvent
	c.Assert(k.SetTCYClaimer(ctx, types.NewTCYClaimer(GetRandomBTCAddress(), common.BTCAsset, cosmos.NewUint(50))), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "insolvent: 50tcy")
}

func (s *InvariantsSuite) TestTCYStakeInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	invariant := TCYStakeInvariant(k)

	// empty state: no module balance, no stakers -> not broken
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// stake module TCY exactly backing the staker records -> not broken
	balance := cosmos.NewUint(1000)
	tcyCoin := common.NewCoin(common.TCY, balance)
	c.Assert(k.MintToModule(ctx, ModuleName, tcyCoin), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, TCYStakeName, common.NewCoins(tcyCoin)), IsNil)
	c.Assert(k.SetTCYStaker(ctx, types.NewTCYStaker(GetRandomRUNEAddress(), cosmos.NewUint(600))), IsNil)
	c.Assert(k.SetTCYStaker(ctx, types.NewTCYStaker(GetRandomRUNEAddress(), cosmos.NewUint(400))), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// TCY in the module with no record to redeem it - the #2870 fingerprint,
	// where the funds moved but the credit was dropped
	stranded := common.NewCoin(common.TCY, cosmos.NewUint(250))
	c.Assert(k.MintToModule(ctx, ModuleName, stranded), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, TCYStakeName, common.NewCoins(stranded)), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "oversolvent: 250tcy")

	// records the module cannot pay out
	c.Assert(k.SetTCYStaker(ctx, types.NewTCYStaker(GetRandomRUNEAddress(), cosmos.NewUint(500))), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, "insolvent: 250tcy")
}

// A TCY smart contract address holds its TCY in its own account, never in the stake
// module, so it must not count towards the backing the module has to provide.
func (s *InvariantsSuite) TestTCYStakeInvariantIgnoresSmartContractStakers(c *C) {
	ctx, k := setupKeeperForTest(c)

	addresses, err := tcysmartcontract.GetTCYSmartContractAddresses()
	c.Assert(err, IsNil)
	c.Assert(len(addresses) > 0, Equals, true)
	scAcc, err := addresses[0].AccAddress()
	c.Assert(err, IsNil)

	coin := common.NewCoin(common.TCY, cosmos.NewUint(777))
	c.Assert(k.MintToModule(ctx, ModuleName, coin), IsNil)
	c.Assert(k.SendFromModuleToAccount(ctx, ModuleName, scAcc, common.NewCoins(coin)), IsNil)

	// ListTCYStakers surfaces it as a staker...
	stakers, err := k.ListTCYStakers(ctx)
	c.Assert(err, IsNil)
	c.Assert(len(stakers) > 0, Equals, true)

	// ...but the empty stake module is still consistent
	msg, broken := TCYStakeInvariant(k)(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)
}

func (s *InvariantsSuite) TestStreamingSwapsInvariant(c *C) {
	ctx, k := setupKeeperForTest(c)

	// Happy path: V1 streaming swap exists and matches stream record
	tx := GetRandomTx()
	tx.Coins = common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(1000)))
	swap := MsgSwap{
		Tx:             tx,
		TargetAsset:    common.BTCAsset,
		StreamInterval: 1,                    // makes it a legacy streaming swap
		Version:        types.SwapVersion_v1, // V1 required for IsLegacyStreaming()
	}
	c.Assert(k.SetSwapQueueItem(ctx, swap, 0), IsNil)

	stream := StreamingSwap{
		TxID:     tx.ID,
		Deposit:  cosmos.NewUint(1000),
		Count:    0,
		Quantity: 10,
		Interval: 10, // Required: must be >= 1 for Valid() to pass
		In:       cosmos.ZeroUint(),
	}
	k.SetStreamingSwap(ctx, stream)

	invariant := StreamingSwapsInvariant(k)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// Broken path: Stream exists but swap missing
	k.RemoveSwapQueueItem(ctx, tx.ID, 0)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, fmt.Sprintf("swap not found for stream: %s", tx.ID))

	// Broken path: Swap mismatch deposit
	c.Assert(k.SetSwapQueueItem(ctx, swap, 0), IsNil)
	stream.Deposit = cosmos.NewUint(999)
	k.SetStreamingSwap(ctx, stream)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, fmt.Sprintf("%s: swap.coin 1000 != stream.deposit 999", tx.ID))

	// Fix the state to be valid again.
	c.Assert(k.SetSwapQueueItem(ctx, swap, 0), IsNil) // Ensure swap exists
	stream.Deposit = cosmos.NewUint(1000)             // Fix deposit
	k.SetStreamingSwap(ctx, stream)                   // Save fixed stream
	// Verify it's fixed
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// V2 Market Streaming Swap (Happy Path)
	v2Tx := GetRandomTx()
	v2Tx.Coins = common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(1000)))
	v2Swap := MsgSwap{
		Tx:          v2Tx,
		TargetAsset: common.BTCAsset,
		TradeTarget: cosmos.ZeroUint(),
		SwapType:    types.SwapType_market,
		State: &types.SwapState{
			Quantity: 5,
			Count:    2,
			Deposit:  cosmos.NewUint(1000),
			In:       cosmos.ZeroUint(),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, v2Swap), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// Limit Swap test
	limitTx := GetRandomTx()
	limitTx.Coins = common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(1000)))
	limitSwap := MsgSwap{
		Tx:          limitTx,
		TargetAsset: common.BTCAsset,
		TradeTarget: cosmos.ZeroUint(), // required for getRatio
		SwapType:    types.SwapType_limit,
		State: &types.SwapState{
			Quantity:    2,
			Count:       4, // 4 attempts total
			Deposit:     cosmos.NewUint(1000),
			In:          cosmos.ZeroUint(),
			FailedSwaps: []uint64{1, 2}, // 2 failed attempts
		},
	}
	// SuccessCount = 4 - 2 = 2. Quantity = 2. 2 <= 2. Valid.

	// Add to advanced swap queue (V2)
	c.Assert(k.SetAdvSwapQueueItem(ctx, limitSwap), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// Broken path: Limit swap success count exceeds quantity
	limitSwap.State.Count = 5                    // 5 attempts total
	limitSwap.State.FailedSwaps = []uint64{1, 2} // 2 failed -> 3 successes > 2 Quantity
	c.Assert(k.SetAdvSwapQueueItem(ctx, limitSwap), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(len(msg), Equals, 1)
	c.Assert(msg[0], Equals, fmt.Sprintf("%s: state.success_count 3 > state.quantity 2", limitTx.ID))
}

// ------------------------- asset_backing / vault_commitments -------------------------

func invariantTestVault(c *C, ctx cosmos.Context, k KVStore, status VaultStatus, coins ...common.Coin) Vault {
	vault := NewVault(1, status, AsgardVault, GetRandomPubKey(), common.Chains{common.BTCChain, common.ETHChain}.Strings(), []ChainContract{})
	vault.Coins = common.NewCoins(coins...)
	c.Assert(k.SetVault(ctx, vault), IsNil)
	return vault
}

func invariantTestPool(c *C, ctx cosmos.Context, k KVStore, asset common.Asset, balance uint64) {
	pool := NewPool()
	pool.Asset = asset
	pool.Status = types.PoolStatus_Available
	pool.BalanceRune = cosmos.NewUint(balance)
	pool.BalanceAsset = cosmos.NewUint(balance)
	pool.LPUnits = cosmos.NewUint(balance)
	c.Assert(k.SetPool(ctx, pool), IsNil)
}

// invariantTestOutbound appends an unsigned outbound at height, to an address
// valid on the coin's chain where a test key can derive one. A migration carries a
// blank InHash, as migrateFunds schedules it and MigrateHandler requires.
func invariantTestOutbound(c *C, ctx cosmos.Context, k KVStore, height int64, vault common.PubKey, coin common.Coin, memo string) {
	txOut, err := k.GetTxOut(ctx, height)
	c.Assert(err, IsNil)
	inHash := GetRandomTxHash()
	if strings.HasPrefix(memo, "MIGRATE:") {
		inHash = common.BlankTxID
	}
	// a secp256k1 test key has no monero address; the routes never read it
	toAddr, err := GetRandomPubKey().GetAddress(coin.Asset.GetChain())
	if err != nil {
		toAddr = GetRandomETHAddress()
	}
	txOut.TxArray = append(txOut.TxArray, TxOutItem{
		Chain:       coin.Asset.GetChain(),
		ToAddress:   toAddr,
		VaultPubKey: vault,
		Coin:        coin,
		Memo:        memo,
		InHash:      inHash,
		MaxGas:      common.Gas{common.NewCoin(coin.Asset.GetChain().GetGasAsset(), cosmos.NewUint(7))},
	})
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
}

// invariantTestOutConsensus stores the out voter of a signed outbound as its
// observation's consensus leaves it: with the consensus tx sending coin.
func invariantTestOutConsensus(ctx cosmos.Context, k KVStore, hash common.TxID, vault common.PubKey, coin common.Coin) ObservedTxVoter {
	voter := NewObservedTxVoter(hash, nil)
	voter.Tx = common.NewObservedTx(common.Tx{
		ID:    hash,
		Chain: coin.Asset.GetChain(),
		Coins: common.NewCoins(coin),
	}, ctx.BlockHeight(), vault, ctx.BlockHeight())
	k.SetObservedTxOutVoter(ctx, voter)
	return voter
}

func invariantTestETH(amount uint64) common.Coin {
	return common.NewCoin(common.ETHAsset, cosmos.NewUint(amount))
}

func invariantTestBTC(amount uint64) common.Coin {
	return common.NewCoin(common.BTCAsset, cosmos.NewUint(amount))
}

func (s *InvariantsSuite) TestAssetBackingInvariantBalanced(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	// no pools, nothing owed
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	// the pool (1000) plus a pending outbound (100) are exactly backed; the
	// reserved MaxGas of the outbound is not owed
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1100))
	invariantTestOutbound(c, ctx, k, 990, vault.PubKey, invariantTestETH(100), "OUT:"+GetRandomTxHash().String())
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// one unit short
	vault.Coins = common.NewCoins(invariantTestETH(1099))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 1 ETH.ETH vaults hold 1099 deficit 0, owe 1100 (pool 1000 trade 0 secured 0 swaps 0 outbounds 100)",
	})

	// surplus on the vault ledger is never flagged
	vault.Coins = common.NewCoins(invariantTestETH(5000))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a signed outbound (OutHash set) is already off the vault ledger
	txOut, err := k.GetTxOut(ctx, 990)
	c.Assert(err, IsNil)
	txOut.TxArray[0].OutHash = GetRandomTxHash()
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	vault.Coins = common.NewCoins(invariantTestETH(1000))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a retiring vault on the chain means migrations may be in flight: the
	// asset is skipped, and says so
	invariantTestVault(c, ctx, k, RetiringVault)
	vault.Coins = common.NewCoins(invariantTestETH(1))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{
		"skipped: ETH.ETH (Asgard vault retiring, migration in flight)",
	})
}

// TestAssetBackingInvariantChurnSkipsOnlyRetiringChains checks that a retiring
// vault only suspends the check for the chains it lists or holds coins of: a
// shortfall on another chain is still reported, next to the skipped assets.
func (s *InvariantsSuite) TestAssetBackingInvariantChurnSkipsOnlyRetiringChains(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(900), invariantTestETH(500))

	// an ETH-only vault is migrating: ETH is unmeasured, BTC is still short
	retiring := NewVault(1, RetiringVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), []ChainContract{})
	retiring.Coins = common.NewCoins(invariantTestETH(400))
	c.Assert(k.SetVault(ctx, retiring), IsNil)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 BTC.BTC vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
		"skipped: ETH.ETH (Asgard vault retiring, migration in flight)",
	})

	// a chain the retiring vault does not list but still holds coins of is
	// skipped too
	retiring.Coins = common.NewCoins(invariantTestETH(400), invariantTestBTC(100))
	c.Assert(k.SetVault(ctx, retiring), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{
		"skipped: BTC.BTC, ETH.ETH (Asgard vault retiring, migration in flight)",
	})

	// once the churn ends, the check is back for every asset
	retiring.UpdateStatus(InactiveVault, 1)
	c.Assert(k.SetVault(ctx, retiring), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 BTC.BTC vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
		"insolvent: 500 ETH.ETH vaults hold 500 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantInactiveVaultRefundFee reproduces !3408: a refund
// from an inactive vault charged the normal outbound fee and credited it to the
// pool, but the fee coins stayed on the inactive vault, so the active vaults no
// longer backed the pool (the ETH.RAZE insolvency).
func (s *InvariantsSuite) TestAssetBackingInvariantInactiveVaultRefundFee(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1000))
	// an inbound of 50 reached the inactive vault and is refunded from it; the
	// refund is not owed against the active vaults
	inactive := invariantTestVault(c, ctx, k, InactiveVault, invariantTestETH(50))
	invariantTestOutbound(c, ctx, k, 1000, inactive.PubKey, invariantTestETH(45), "REFUND:"+GetRandomTxHash().String())
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the bug: the 5 ETH fee was added to the pool
	pool, err := k.GetPool(ctx, common.ETHAsset)
	c.Assert(err, IsNil)
	pool.BalanceAsset = pool.BalanceAsset.Add(cosmos.NewUint(5))
	c.Assert(k.SetPool(ctx, pool), IsNil)

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 5 ETH.ETH vaults hold 1000 deficit 0, owe 1005 (pool 1005 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantOverSolvencyOverstated reproduces the over-solvency
// clearing bugs (805020bf57, fixed in !4454, !4640 and !4951): the network
// solvency calculation ignored liabilities (a streaming swap's accumulated
// output, unsigned outbounds at past heights, trade depth), took the coins
// backing them for surplus, and the clearing swap credited them to the pool a
// second time.
func (s *InvariantsSuite) TestAssetBackingInvariantOverSolvencyOverstated(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1000+30+20+40), invariantTestBTC(1000+10))

	// a BTC->ETH streaming swap: 15 of its 25 BTC are in the BTC pool, 10 are
	// still owed to the swapper, and 30 ETH of output has left the ETH pool but
	// is unsettled (!4454, !4640)
	stream := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.NewCoins(invariantTestBTC(25)),
		},
		TargetAsset: common.ETHAsset,
		TradeTarget: cosmos.ZeroUint(),
		State: &types.SwapState{
			Quantity: 5, Count: 3, Interval: 1,
			Deposit: cosmos.NewUint(25),
			In:      cosmos.NewUint(15),
			Out:     cosmos.NewUint(30),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, stream), IsNil)
	// a past-height outbound still waiting to be signed (!4640)
	invariantTestOutbound(c, ctx, k, 900, vault.PubKey, invariantTestETH(20), "OUT:"+GetRandomTxHash().String())
	// trade account depth (!4640 subtracted units instead of depth)
	k.SetTradeUnit(ctx, TradeUnit{Asset: common.ETHAsset.GetTradeAsset(), Units: cosmos.NewUint(1), Depth: cosmos.NewUint(40)})

	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// The buggy calculation saw 90 ETH of surplus and queued a clearing swap of
	// it. Its deposit is owed too, so the vault is 90 ETH short.
	clearing := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.ETHChain,
			Coins: common.NewCoins(invariantTestETH(90)),
		},
		TargetAsset: common.RuneAsset(),
		TradeTarget: cosmos.ZeroUint(),
		State: &types.SwapState{
			Quantity: 1, Interval: 1,
			Deposit: cosmos.NewUint(90),
			In:      cosmos.ZeroUint(),
			Out:     cosmos.ZeroUint(),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, clearing), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 90 ETH.ETH vaults hold 1090 deficit 0, owe 1180 (pool 1000 trade 40 secured 0 swaps 120 outbounds 20)",
	})

	// the 10 BTC the streaming swap has not swapped yet are owed too
	vault.SubFundsWithClamping(common.NewCoins(invariantTestBTC(10)))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 10 BTC.BTC vaults hold 1000 deficit 0, owe 1010 (pool 1000 trade 0 secured 0 swaps 10 outbounds 0)",
		"insolvent: 90 ETH.ETH vaults hold 1090 deficit 0, owe 1180 (pool 1000 trade 40 secured 0 swaps 120 outbounds 20)",
	})
	vault.AddFunds(common.NewCoins(invariantTestBTC(10)))
	c.Assert(k.SetVault(ctx, vault), IsNil)

	// once the clearing swap executes, its deposit is in the pool instead
	c.Assert(k.RemoveAdvSwapQueueItem(ctx, clearing.Tx.ID, int(clearing.Index)), IsNil)
	pool, err := k.GetPool(ctx, common.ETHAsset)
	c.Assert(err, IsNil)
	pool.BalanceAsset = pool.BalanceAsset.Add(cosmos.NewUint(90))
	c.Assert(k.SetPool(ctx, pool), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 90 ETH.ETH vaults hold 1090 deficit 0, owe 1180 (pool 1090 trade 40 secured 0 swaps 30 outbounds 20)",
	})
}

// TestAssetBackingInvariantDeficit checks that a persisted vault deficit (the
// shortfall !4802 now books, already halted on) is reported but not compared,
// and that settling it out of a later inbound shows up as unbacked pool.
func (s *InvariantsSuite) TestAssetBackingInvariantDeficit(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	// the vault overspent: the pool absorbed what it could and the rest is a deficit
	invariantTestPool(c, ctx, k, common.ETHAsset, 0)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(0))
	vault.Deficit = common.NewCoins(invariantTestETH(10))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a 100 ETH add credits the pool in full, but the vault ledger settles the
	// deficit first and only gains 90
	pool, err := k.GetPool(ctx, common.ETHAsset)
	c.Assert(err, IsNil)
	pool.BalanceAsset = cosmos.NewUint(100)
	pool.LPUnits = cosmos.NewUint(100)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	vault.Coins = common.NewCoins(invariantTestETH(90))
	vault.Deficit = nil
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 10 ETH.ETH vaults hold 90 deficit 0, owe 100 (pool 100 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantUnownedPoolResidual covers the gas reserve a
// gas-asset pool keeps after its last provider leaves (ragnarok, say): with no
// pool units and no synths, BalanceAsset is owed to no one. The gas manager
// cannot debit the fee the vault pays from it, because the pool has no RUNE.
// The pending outbound is still owed in full.
func (s *InvariantsSuite) TestAssetBackingInvariantUnownedPoolResidual(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	// the last LP's ragnarok payout is queued, MaxGas stays in the pool, and the
	// vault has already paid part of it as gas
	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.Status = types.PoolStatus_Staged
	pool.BalanceRune = cosmos.ZeroUint()
	pool.BalanceAsset = cosmos.NewUint(1200)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(5000+929))
	invariantTestOutbound(c, ctx, k, 1000, vault.PubKey, invariantTestETH(5000), "RAGNAROK:1000")
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the outbound itself is still owed
	vault.Coins = common.NewCoins(invariantTestETH(4999))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 1 ETH.ETH vaults hold 4999 deficit 0, owe 5000 (pool 0 trade 0 secured 0 swaps 0 outbounds 5000)",
	})

	// a pending inbound is still owed to its depositor
	vault.Coins = common.NewCoins(invariantTestETH(5000 + 929))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	pool.PendingInboundAsset = cosmos.NewUint(1000)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 71 ETH.ETH vaults hold 5929 deficit 0, owe 6000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 5000)",
	})
	pool.PendingInboundAsset = cosmos.ZeroUint()
	c.Assert(k.SetPool(ctx, pool), IsNil)

	// synths in supply still have a claim on the pool's balance
	c.Assert(k.MintToModule(ctx, ModuleName, common.NewCoin(common.ETHAsset.GetSyntheticAsset(), cosmos.NewUint(1))), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 271 ETH.ETH vaults hold 5929 deficit 0, owe 6200 (pool 1200 trade 0 secured 0 swaps 0 outbounds 5000)",
	})
	c.Assert(k.BurnFromModule(ctx, ModuleName, common.NewCoin(common.ETHAsset.GetSyntheticAsset(), cosmos.NewUint(1))), IsNil)

	// and so do liquidity provider units
	pool.LPUnits = cosmos.NewUint(1)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 271 ETH.ETH vaults hold 5929 deficit 0, owe 6200 (pool 1200 trade 0 secured 0 swaps 0 outbounds 5000)",
	})
}

// TestAssetBackingInvariantDepthWithoutPool covers trade and secured deposits,
// which need no pool: their depth is owed even for an asset without one.
func (s *InvariantsSuite) TestAssetBackingInvariantDepthWithoutPool(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(100))
	k.SetTradeUnit(ctx, TradeUnit{Asset: common.BTCAsset.GetTradeAsset(), Units: cosmos.NewUint(1), Depth: cosmos.NewUint(70)})
	k.SetSecuredAsset(ctx, SecuredAsset{Asset: common.ETHAsset.GetSecuredAsset(), Depth: cosmos.NewUint(30)})
	// zero depth is not owed
	k.SetTradeUnit(ctx, TradeUnit{Asset: common.ETHAsset.GetTradeAsset(), Units: cosmos.ZeroUint(), Depth: cosmos.ZeroUint()})

	// no pools, 70 BTC trade backed; 30 ETH secured unbacked
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 30 ETH.ETH vaults hold 0 deficit 0, owe 30 (pool 0 trade 0 secured 30 swaps 0 outbounds 0)",
	})

	vault.Coins = common.NewCoins(invariantTestBTC(60), invariantTestETH(30))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 10 BTC.BTC vaults hold 60 deficit 0, owe 70 (pool 0 trade 70 secured 0 swaps 0 outbounds 0)",
	})
}

// TestBackingInvariantsMixedCaseAsset covers stored records that spell the
// same asset differently: asset_backing matches them by Asset.String(), and
// vault_commitments by Asset.Equals (case-insensitive) as the vault debit does.
func (s *InvariantsSuite) TestBackingInvariantsMixedCaseAsset(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	backingInv := AssetBackingInvariant(k)
	commitInv := VaultCommitmentsInvariant(k)

	pool := NewPool()
	pool.Asset = common.Asset{Chain: "Btc", Symbol: "Btc", Ticker: "OLD"}
	pool.Status = types.PoolStatus_Available
	pool.BalanceRune = cosmos.NewUint(50)
	pool.BalanceAsset = cosmos.NewUint(50)
	pool.LPUnits = cosmos.NewUint(50)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	raw := common.BTCAsset
	raw.Symbol, raw.Ticker = "Btc", "btc"
	vault := invariantTestVault(c, ctx, k, ActiveVault)
	vault.Coins = common.Coins{common.NewCoin(raw, cosmos.NewUint(100))}
	c.Assert(k.SetVault(ctx, vault), IsNil)
	invariantTestOutbound(c, ctx, k, 999, vault.PubKey, common.NewCoin(raw, cosmos.NewUint(30)), "")
	invariantTestOutbound(c, ctx, k, 999, vault.PubKey, invariantTestBTC(20), "")

	// 100 held covers pool 50 + outbounds 50 (64 with their gas), whatever the
	// spelling
	msg, broken := backingInv(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	msg, broken = commitInv(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a liability with the other spelling is still owed against the same asset
	invariantTestOutbound(c, ctx, k, 999, vault.PubKey, common.NewCoin(raw, cosmos.NewUint(60)), "")
	msg, broken = backingInv(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 60 BTC.BTC vaults hold 100 deficit 0, owe 160 (pool 50 trade 0 secured 0 swaps 0 outbounds 110)",
	})
	msg, broken = commitInv(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, HasLen, 1)
	c.Assert(strings.HasPrefix(msg[0], "overcommitted: 31 BTC.BTC ActiveVault vault "), Equals, true, Commentf("%v", msg))
}

// TestAssetBackingInvariantPendingPaymentOnly covers an asset whose last
// liability is an unsigned payment, such as a full trade withdrawal of an
// asset with no pool: the payment is still owed.
func (s *InvariantsSuite) TestAssetBackingInvariantPendingPaymentOnly(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(40))
	invariantTestOutbound(c, ctx, k, 999, vault.PubKey, invariantTestBTC(70), "")

	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 30 BTC.BTC vaults hold 40 deficit 0, owe 70 (pool 0 trade 0 secured 0 swaps 0 outbounds 70)",
	})

	vault.Coins = common.NewCoins(invariantTestBTC(70))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
}

// TestAssetBackingInvariantUnservedPool checks that a pool on a chain no Asgard
// vault serves (hand-written genesis only) is skipped, while a served chain
// with no coins is not.
func (s *InvariantsSuite) TestAssetBackingInvariantUnservedPool(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	vault := NewVault(1, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XMRChain}.Strings(), []ChainContract{})
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	vault.Chains = common.Chains{common.XMRChain, common.BTCChain}.Strings()
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 1000 BTC.BTC vaults hold 0 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestVaultCommitmentsInvariantRefundFromCommittedVault reproduces !4803:
// refundTx forced the refund from the vault that observed the inbound without
// deducting that vault's pending outbounds, so the vault was committed for more
// than its ledger held. Once both outbounds are observed the ledger is debited
// past zero, which SubFunds silently clamped (!4802).
func (s *InvariantsSuite) TestVaultCommitmentsInvariantRefundFromCommittedVault(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := VaultCommitmentsInvariant(k)

	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false)
	c.Assert(msg, IsNil)

	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(100))
	other := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1000))
	invariantTestOutbound(c, ctx, k, 995, vault.PubKey, invariantTestETH(80), "OUT:"+GetRandomTxHash().String())
	invariantTestOutbound(c, ctx, k, 1000, other.PubKey, invariantTestETH(900), "OUT:"+GetRandomTxHash().String())
	// a signed outbound and an expired one no longer reserve funds
	invariantTestOutbound(c, ctx, k, 995, vault.PubKey, invariantTestETH(500), "OUT:"+GetRandomTxHash().String())
	txOut, err := k.GetTxOut(ctx, 995)
	c.Assert(err, IsNil)
	txOut.TxArray[1].OutHash = GetRandomTxHash()
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	invariantTestOutbound(c, ctx, k, 600, vault.PubKey, invariantTestBTC(500), "OUT:"+GetRandomTxHash().String())

	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the bug: a 50 ETH refund is forced onto the vault that saw the inbound
	// (each payment also reserves its 7 ETH of gas)
	invariantTestOutbound(c, ctx, k, 1001, vault.PubKey, invariantTestETH(50), "REFUND:"+GetRandomTxHash().String())
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 44 ETH.ETH ActiveVault vault %s holds 100, pending outbounds 144", vault.PubKey),
	})
}

// TestVaultCommitmentsInvariantGas checks that every outbound commits its
// MaxGas in the chain's gas asset on top of its coin. A token payment's gas
// breaks the invariant when uncovered; a gas-asset payment's own fee cap is
// reported only (MaxGas is a cap, and ragnarok and repricing exceed it on
// payable payments). A booked gas deficit excuses a token's gas only while
// signing is halted.
func (s *InvariantsSuite) TestVaultCommitmentsInvariantGas(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := VaultCommitmentsInvariant(k)
	usdt, err := common.NewAsset("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	c.Assert(err, IsNil)

	// two token payments, each reserving 7 ETH of gas, with gas for one
	vault := invariantTestVault(c, ctx, k, ActiveVault,
		common.NewCoin(usdt, cosmos.NewUint(200)), invariantTestETH(10))
	invariantTestOutbound(c, ctx, k, 990, vault.PubKey, common.NewCoin(usdt, cosmos.NewUint(100)), "OUT:"+GetRandomTxHash().String())
	invariantTestOutbound(c, ctx, k, 991, vault.PubKey, common.NewCoin(usdt, cosmos.NewUint(100)), "OUT:"+GetRandomTxHash().String())
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 4 ETH.ETH ActiveVault vault %s holds 10, pending outbounds 14", vault.PubKey),
	})

	// with gas for both, the vault covers its commitments
	vault.Coins = common.NewCoins(common.NewCoin(usdt, cosmos.NewUint(200)), invariantTestETH(14))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a booked ETH deficit alone (below the gas halt threshold, say) leaves
	// signing enabled: the payments cannot pay their fees, so it breaks
	vault.Coins = common.NewCoins(common.NewCoin(usdt, cosmos.NewUint(200)))
	vault.Deficit = common.NewCoins(invariantTestETH(3))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 14 ETH.ETH ActiveVault vault %s holds 0, pending outbounds 14", vault.PubKey),
	})
	// a signing halt scheduled for a later height is not in effect yet
	k.SetMimir(ctx, "HaltSigningETH", 1001)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true, Commentf("%v", msg))

	// once signing on ETH is halted, a shortfall made only of gas is reported,
	// not compared (an ETH payment short of its own coin still breaks, see
	// TestVaultCommitmentsInvariantClampedVault)
	k.SetMimir(ctx, "HaltSigningETH", 1000)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 14 ETH.ETH ActiveVault vault %s holds 0, pending outbounds 14 (deficit 3 booked, not compared)", vault.PubKey),
	})
	// the global signing halt counts too
	k.SetMimir(ctx, "HaltSigningETH", 0)
	k.SetMimir(ctx, "HALTSIGNING", 1)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	// the token itself has no deficit and is still compared
	vault.Coins = common.NewCoins(common.NewCoin(usdt, cosmos.NewUint(150)))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 14 ETH.ETH ActiveVault vault %s holds 0, pending outbounds 14 (deficit 3 booked, not compared)", vault.PubKey),
		fmt.Sprintf("overcommitted: 50 ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7 ActiveVault vault %s holds 150, pending outbounds 200", vault.PubKey),
	})
	k.SetMimir(ctx, "HALTSIGNING", 0)
	vault.Coins = common.NewCoins(common.NewCoin(usdt, cosmos.NewUint(200)), invariantTestETH(14))
	vault.Deficit = nil
	c.Assert(k.SetVault(ctx, vault), IsNil)

	// a gas-asset payment commits its own MaxGas too: migrateFunds sizes the
	// final sweep net of its gas, which the vault covers exactly
	gasOnly := invariantTestVault(c, ctx, k, RetiringVault, invariantTestETH(50))
	invariantTestOutbound(c, ctx, k, 992, gasOnly.PubKey, invariantTestETH(43), "MIGRATE:992")
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, IsNil)

	// a payment of the whole balance (a ragnarok payment, which reserves no
	// gas) leaves only its own fee cap uncovered: reported, not compared
	txOut, err := k.GetTxOut(ctx, 992)
	c.Assert(err, IsNil)
	txOut.TxArray[0].Coin = invariantTestETH(50)
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 7 ETH.ETH RetiringVault vault %s holds 50, pending outbounds 57 (own gas cap, not compared)", gasOnly.PubKey),
	})
	// one unit of principal more than the vault holds breaks
	txOut.TxArray[0].Coin = invariantTestETH(51)
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 8 ETH.ETH RetiringVault vault %s holds 50, pending outbounds 58", gasOnly.PubKey),
	})
	gasOnly.Status = InactiveVault
	c.Assert(k.SetVault(ctx, gasOnly), IsNil)
	txOut.TxArray[0].OutHash = GetRandomTxHash()
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)

	// a delayed BTC refund whose MaxGas EndBlock repriced above what vault
	// selection reserved (bifrost's TestBuildTxRefundShortOfMaxGasPaysActualFee:
	// the signer pays the actual fee and returns change): reported, not broken
	refunder := invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(2_581_478))
	refundOut, err := k.GetTxOut(ctx, 994)
	c.Assert(err, IsNil)
	refundOut.TxArray = append(refundOut.TxArray, TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   GetRandomBTCAddress(),
		VaultPubKey: refunder.PubKey,
		Coin:        invariantTestBTC(2_532_478),
		Memo:        "REFUND:" + GetRandomTxHash().String(),
		InHash:      GetRandomTxHash(),
		MaxGas:      common.Gas{common.NewCoin(common.BTCAsset, cosmos.NewUint(84_000))},
	})
	c.Assert(k.SetTxOut(ctx, refundOut), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 35000 BTC.BTC ActiveVault vault %s holds 2581478, pending outbounds 2616478 (own gas cap, not compared)", refunder.PubKey),
	})
}

// TestVaultCommitmentsInvariantStaleMigrate reproduces !4876 on a retiring
// vault: a migrate outbound left unobserved past SigningTransactionPeriod still
// reserves funds through the vault's PendingTxBlockHeights marker, and the next
// migration round, sized from the full ledger balance, overcommitted the vault.
func (s *InvariantsSuite) TestVaultCommitmentsInvariantStaleMigrate(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(2000)
	invariant := VaultCommitmentsInvariant(k)

	vault := invariantTestVault(c, ctx, k, RetiringVault, invariantTestBTC(100))
	vault.PendingTxBlockHeights = []int64{1200}
	c.Assert(k.SetVault(ctx, vault), IsNil)
	invariantTestOutbound(c, ctx, k, 1200, vault.PubKey, invariantTestBTC(60), "MIGRATE:1200")
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the next round migrates the whole ledger balance again, net of its gas
	invariantTestOutbound(c, ctx, k, 2000, vault.PubKey, invariantTestBTC(93), "MIGRATE:2000")
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 67 BTC.BTC RetiringVault vault %s holds 100, pending outbounds 167", vault.PubKey),
	})

	// the marker's lifetime is the constant's, as in GetPendingOutbounds: a
	// SigningTransactionPeriod mimir of 0 empties the rolling window but the
	// marker still reserves the funds
	k.SetMimir(ctx, constants.SigningTransactionPeriod.String(), 0)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 67 BTC.BTC RetiringVault vault %s holds 100, pending outbounds 167", vault.PubKey),
	})
	k.SetMimir(ctx, constants.SigningTransactionPeriod.String(), -1)

	// without the durable marker the stale migrate no longer reserves funds
	vault.PendingTxBlockHeights = nil
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
}

// TestVaultCommitmentsInvariantStaleMigrateConstantLifetime checks that a
// SigningTransactionPeriod mimir above the constant does not keep a durable
// migrate marker past the constant's lifetime when no migration rounds run to
// clear it. (While rounds run, migrateFunds clears the marker in the block that
// schedules the reissue, so a reissue never coexists with a counted marker.)
func (s *InvariantsSuite) TestVaultCommitmentsInvariantStaleMigrateConstantLifetime(c *C) {
	ctx, k := setupKeeperForTest(c)
	constPeriod := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	lifetime := constPeriod * constants.StaleMigratePendingSigningPeriodMultiplier
	hMarker := int64(1200)
	ctx = ctx.WithBlockHeight(hMarker + lifetime + 1)
	invariant := VaultCommitmentsInvariant(k)
	k.SetMimir(ctx, constants.FundMigrationInterval.String(), 0)

	vault := invariantTestVault(c, ctx, k, RetiringVault, invariantTestBTC(100))
	vault.PendingTxBlockHeights = []int64{hMarker}
	c.Assert(k.SetVault(ctx, vault), IsNil)
	invariantTestOutbound(c, ctx, k, hMarker, vault.PubKey, invariantTestBTC(60), fmt.Sprintf("MIGRATE:%d", hMarker))
	invariantTestOutbound(c, ctx, k, ctx.BlockHeight(), vault.PubKey, invariantTestBTC(93), fmt.Sprintf("MIGRATE:%d", ctx.BlockHeight()))

	// past the constant's lifetime the marker is expired, under a larger mimir too
	for _, mimir := range []int64{-1, 2 * constPeriod} {
		if mimir >= 0 {
			k.SetMimir(ctx, constants.SigningTransactionPeriod.String(), mimir)
		}
		msg, broken := invariant(ctx)
		c.Assert(broken, Equals, false, Commentf("mimir %d: %v", mimir, msg))
	}
}

// TestVaultCommitmentsInvariantStaleMigrateCountsUntilReissued checks that,
// while migration rounds run, a migrate past its lifetime that migrateFunds has
// not yet reissued (and so not marked) is still committed against its vault.
func (s *InvariantsSuite) TestVaultCommitmentsInvariantStaleMigrateCountsUntilReissued(c *C) {
	ctx, k := setupKeeperForTest(c)
	constPeriod := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	lifetime := constPeriod * constants.StaleMigratePendingSigningPeriodMultiplier
	hMarker := int64(1200)
	ctx = ctx.WithBlockHeight(hMarker + lifetime + 1)
	invariant := VaultCommitmentsInvariant(k)

	// the migrate commits more than the vault holds, so the invariant breaks
	// exactly when the marker counts
	vault := invariantTestVault(c, ctx, k, RetiringVault, invariantTestBTC(100))
	vault.PendingTxBlockHeights = []int64{hMarker}
	c.Assert(k.SetVault(ctx, vault), IsNil)
	invariantTestOutbound(c, ctx, k, hMarker, vault.PubKey, invariantTestBTC(120), fmt.Sprintf("MIGRATE:%d", hMarker))

	_, broken := invariant(ctx)
	c.Check(broken, Equals, true, Commentf("migration rounds run: the unmarked migrate still counts"))
	k.SetMimir(ctx, constants.FundMigrationInterval.String(), 0)
	msg, broken := invariant(ctx)
	c.Check(broken, Equals, false, Commentf("no migration rounds: it lapses at the lifetime: %v", msg))
}

// TestVaultCommitmentsInvariantClampedVault covers the state !4802 left behind:
// an outbound still committed to a vault whose ledger is already at zero, with
// the shortfall recorded as a deficit. The outbound's own coin is short, so
// neither the deficit nor a signing halt excuses it, and its gas is committed
// too.
func (s *InvariantsSuite) TestVaultCommitmentsInvariantClampedVault(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)

	vault := invariantTestVault(c, ctx, k, RetiringVault)
	vault.Deficit = common.NewCoins(invariantTestETH(2))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	invariantTestOutbound(c, ctx, k, 999, vault.PubKey, invariantTestETH(12), "OUT:"+GetRandomTxHash().String())
	// even with ETH signing halted: the unpaid principal is not excused
	k.SetMimir(ctx, "HaltSigningETH", 1)

	msg, broken := VaultCommitmentsInvariant(k)(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 19 ETH.ETH RetiringVault vault %s holds 0, pending outbounds 19", vault.PubKey),
	})
}

// TestBondInvariantMimirFeeBelowBond reproduces !4574 (fix 196): the MsgMimir
// fee floored the node's bond at zero but still sent the whole fee out of the
// bond module, so the module held less than the bonds it backs. The existing
// bond route already catches this state; no test drove a bond below the fee.
func (s *InvariantsSuite) TestBondInvariantMimirFeeBelowBond(c *C) {
	ctx, k := setupKeeperForTest(c)

	poor := GetRandomValidatorNode(NodeActive)
	poor.Bond = cosmos.NewUint(50)
	c.Assert(k.SetNodeAccount(ctx, poor), IsNil)
	rich := GetRandomValidatorNode(NodeActive)
	rich.Bond = cosmos.NewUint(1000)
	c.Assert(k.SetNodeAccount(ctx, rich), IsNil)
	c.Assert(k.SetNetwork(ctx, NewNetwork()), IsNil)
	bonded := common.NewCoin(common.RuneAsset(), cosmos.NewUint(1050))
	c.Assert(k.MintToModule(ctx, ModuleName, bonded), IsNil)
	c.Assert(k.SendFromModuleToModule(ctx, ModuleName, BondName, common.NewCoins(bonded)), IsNil)

	msg, broken := BondInvariant(k)(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the bug: a 100 RUNE mimir fee floors the poor node's bond at zero and
	// sends all 100 RUNE out of the bond module
	poor.Bond = common.SafeSub(poor.Bond, cosmos.NewUint(100))
	c.Assert(k.SetNodeAccount(ctx, poor), IsNil)
	fee := common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(100)))
	c.Assert(k.SendFromModuleToModule(ctx, BondName, ReserveName, fee), IsNil)

	msg, broken = BondInvariant(k)(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{"insolvent: 50rune"})
}

// TestAssetBackingInvariantStableReserveSwap covers a streaming Stable Reserve
// rescue into an L1 stable: the swap handler deposits each sub-swap's output into
// the reserve's secured balance, so the output accumulated in the queue item is
// already in the secured depth and must not be owed again.
func (s *InvariantsSuite) TestAssetBackingInvariantStableReserveSwap(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	// 30 ETH has left the pool into the reserve's secured ETH
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	k.SetSecuredAsset(ctx, SecuredAsset{Asset: common.ETHAsset.GetSecuredAsset(), Depth: cosmos.NewUint(30)})
	invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1030), invariantTestBTC(1000))
	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)

	reserve, err := k.GetModuleAddress(StableReserveName)
	c.Assert(err, IsNil)
	rescue := MsgSwap{
		Tx: common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.THORChain,
			FromAddress: reserve,
			Coins:       common.NewCoins(common.NewCoin(common.BTCAsset.GetSecuredAsset(), cosmos.NewUint(100))),
			Memo:        types.StableReserveRescueMemoPrefix + common.BTCAsset.String(),
		},
		TargetAsset: common.ETHAsset,
		TradeTarget: cosmos.ZeroUint(),
		State: &types.SwapState{
			Quantity: 5, Count: 1, Interval: 1,
			Deposit: cosmos.NewUint(100),
			In:      cosmos.NewUint(20),
			Out:     cosmos.NewUint(30),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, rescue), IsNil)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// the same memo from any other sender is an ordinary swap whose output is owed
	c.Assert(k.RemoveAdvSwapQueueItem(ctx, rescue.Tx.ID, int(rescue.Index)), IsNil)
	rescue.Tx.FromAddress = GetRandomTHORAddress()
	c.Assert(k.SetAdvSwapQueueItem(ctx, rescue), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 30 ETH.ETH vaults hold 1030 deficit 0, owe 1060 (pool 1000 trade 0 secured 30 swaps 30 outbounds 0)",
	})
}

// TestAssetBackingInvariantMigrationAwaitingCredit covers the gap after the last
// retiring vault's final migrate outbound is observed: the vault turns inactive
// at once, but the destination is only credited when the inbound is observed,
// possibly in a later block.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationAwaitingCredit(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	active := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(900))
	retired := invariantTestVault(c, ctx, k, InactiveVault)
	retired.UpdateStatus(InactiveVault, 998)
	c.Assert(k.SetVault(ctx, retired), IsNil)

	// the final 100 ETH migration was signed and observed out
	invariantTestOutbound(c, ctx, k, 990, retired.PubKey, invariantTestETH(100), "MIGRATE:990")
	txOut, err := k.GetTxOut(ctx, 990)
	c.Assert(err, IsNil)
	migrateHash := GetRandomTxHash()
	txOut.TxArray[0].OutHash = migrateHash
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	invariantTestOutConsensus(ctx, k, migrateHash, retired.PubKey, invariantTestETH(100))

	// inbound not yet observed: skipped
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// inbound observed but not credited (pending quorum): still skipped
	voter := NewObservedTxVoter(migrateHash, nil)
	k.SetObservedTxInVoter(ctx, voter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// once the destination is marked credited the check runs again, and a
	// ledger that was never credited is short
	voter.UpdatedVault = true
	k.SetObservedTxInVoter(ctx, voter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})

	active.Coins = common.NewCoins(invariantTestETH(1000))
	c.Assert(k.SetVault(ctx, active), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// an inbound that reached consensus but was refused credit will never
	// credit the destination: not in flight
	voter.UpdatedVault = false
	voter.Height = 999
	k.SetObservedTxInVoter(ctx, voter)
	active.Coins = common.NewCoins(invariantTestETH(900))
	c.Assert(k.SetVault(ctx, active), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true, Commentf("%v", msg))

	// an inbound reverted by errata: not in flight
	voter.Height = 0
	voter.Reverted = true
	k.SetObservedTxInVoter(ctx, voter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true, Commentf("%v", msg))

	// the migrate outbound reorged out before its inbound was seen: errata
	// re-credits the still-inactive source and reverts the out voter, leaving
	// the item's OutHash in place, so the active vaults are really short
	k.SetObservedTxInVoter(ctx, NewObservedTxVoter(migrateHash, nil))
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	retired.AddFunds(common.NewCoins(invariantTestETH(100)))
	c.Assert(k.SetVault(ctx, retired), IsNil)
	outVoter := invariantTestOutConsensus(ctx, k, migrateHash, retired.PubKey, invariantTestETH(100))
	outVoter.SetReverted()
	k.SetObservedTxOutVoter(ctx, outVoter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
	invariantTestOutConsensus(ctx, k, migrateHash, retired.PubKey, invariantTestETH(100))
	voter = NewObservedTxVoter(migrateHash, nil)

	// a migrate from a vault that retired long ago no longer suppresses the check
	voter.UpdatedVault = false
	k.SetObservedTxInVoter(ctx, voter)
	active.Coins = common.NewCoins(invariantTestETH(900))
	c.Assert(k.SetVault(ctx, active), IsNil)
	longAgo := ctx.WithBlockHeight(990 + 20*types.MaxTxOutSigningTransactionPeriod(k.GetConfigInt64(ctx, constants.SigningTransactionPeriod)))
	msg, broken = invariant(longAgo)
	c.Assert(broken, Equals, true, Commentf("%v", msg))
}

// TestAssetBackingInvariantMigrationInFlightPerAsset checks that a migration
// awaiting destination credit counts as held for its own asset only: it does not
// hide a shortfall in another asset, nor one larger than the transfer, and the
// amount is the coins the outbound observation debited once it has consensus.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationInFlightPerAsset(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	active := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(900), invariantTestBTC(1000))
	retired := invariantTestVault(c, ctx, k, InactiveVault)
	retired.UpdateStatus(InactiveVault, 998)
	c.Assert(k.SetVault(ctx, retired), IsNil)

	invariantTestOutbound(c, ctx, k, 990, retired.PubKey, invariantTestETH(100), "MIGRATE:990")
	txOut, err := k.GetTxOut(ctx, 990)
	c.Assert(err, IsNil)
	migrateHash := GetRandomTxHash()
	txOut.TxArray[0].OutHash = migrateHash
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	invariantTestOutConsensus(ctx, k, migrateHash, retired.PubKey, invariantTestETH(100))

	// the in-flight 100 ETH covers the ETH gap
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// a BTC shortfall is still reported while the ETH migration is in flight
	active.Coins = common.NewCoins(invariantTestETH(900), invariantTestBTC(950))
	c.Assert(k.SetVault(ctx, active), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 50 BTC.BTC vaults hold 950 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})

	// an ETH shortfall larger than the transfer is reported too
	active.Coins = common.NewCoins(invariantTestETH(850), invariantTestBTC(1000))
	c.Assert(k.SetVault(ctx, active), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 50 ETH.ETH vaults hold 850 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0) migrating 100",
	})

	// the consensus tx's coins (what the source was debited and the
	// destination will be credited) count, not the scheduled coin: a migration
	// of 100 reserving 7 of gas that sends 102 and spends 5 (equal totals, as
	// the migrate handler requires) is in flight at 102
	active.Coins = common.NewCoins(invariantTestETH(897), invariantTestBTC(1000))
	c.Assert(k.SetVault(ctx, active), IsNil)
	outVoter := NewObservedTxVoter(migrateHash, nil)
	outVoter.Tx = common.NewObservedTx(common.Tx{
		ID:    migrateHash,
		Chain: common.ETHChain,
		Coins: common.NewCoins(invariantTestETH(102)),
		Gas:   common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(5))},
	}, 999, retired.PubKey, 999)
	k.SetObservedTxOutVoter(ctx, outVoter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 1 ETH.ETH vaults hold 897 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0) migrating 102",
	})
	active.Coins = common.NewCoins(invariantTestETH(900), invariantTestBTC(1000))
	c.Assert(k.SetVault(ctx, active), IsNil)

	// without the out voter's consensus tx (a genesis round trip drops
	// completed voters) nothing shows the transfer is outstanding: not counted
	k.SetObservedTxOutVoter(ctx, NewObservedTxVoter(migrateHash, nil))
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantMigrationEdgeCases covers:
//  1. Committed errata (BlockHeight > 0) with a partial inbound vote (neither
//     inVoter nor outVoter Reverted) is not in flight on XMR; an uncommitted
//     errata (BlockHeight == 0), or a committed one on another chain, still
//     leaves the migration in flight.
//  2. A pruned stale migrate (OutHash == BlankTxID) is not in flight.
//  3. A final migrate outbound observed at the last height of its stale
//     scheduling window (or one block later in DeliverTx before EndBlock prunes
//     it, including when mimir lowers SigningTransactionPeriod below the
//     constant) remains in flight on subsequent blocks until inbound credit or
//     retirement window expiry.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationEdgeCases(c *C) {
	ctx, k := setupKeeperForTest(c)
	invariant := AssetBackingInvariant(k)

	// Case 1: committed errata with partial inbound vote (XMR)
	ctx1 := ctx.WithBlockHeight(1000)
	invariantTestPool(c, ctx1, k, common.XMRAsset, 1000)
	activeXMR := NewVault(1, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XMRChain}.Strings(), []ChainContract{})
	activeXMR.Coins = common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(900)))
	c.Assert(k.SetVault(ctx1, activeXMR), IsNil)
	retiredXMR := NewVault(1, InactiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XMRChain}.Strings(), []ChainContract{})
	retiredXMR.UpdateStatus(InactiveVault, 998)
	c.Assert(k.SetVault(ctx1, retiredXMR), IsNil)

	xmrHash := GetRandomTxHash()
	invariantTestOutbound(c, ctx1, k, 990, retiredXMR.PubKey, common.NewCoin(common.XMRAsset, cosmos.NewUint(100)), "MIGRATE:990")
	txOut, err := k.GetTxOut(ctx1, 990)
	c.Assert(err, IsNil)
	txOut.TxArray[0].OutHash = xmrHash
	c.Assert(k.SetTxOut(ctx1, txOut), IsNil)
	invariantTestOutConsensus(ctx1, k, xmrHash, retiredXMR.PubKey, common.NewCoin(common.XMRAsset, cosmos.NewUint(100)))

	// partial inbound vote + uncommitted errata (BlockHeight == 0): still in flight
	partialIn := NewObservedTxVoter(xmrHash, common.ObservedTxs{common.NewObservedTx(common.Tx{ID: xmrHash, Chain: common.XMRChain}, 998, activeXMR.PubKey, 998)})
	k.SetObservedTxInVoter(ctx1, partialIn)
	errataVoter := NewErrataTxVoter(xmrHash, common.XMRChain)
	errataVoter.Sign(GetRandomBech32Addr())
	k.SetErrataTxVoter(ctx1, errataVoter)
	msg, broken := invariant(ctx1)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// errata reaches consensus (BlockHeight > 0), neither observed voter reverted: breaks
	errataVoter.BlockHeight = 999
	k.SetErrataTxVoter(ctx1, errataVoter)
	msg, broken = invariant(ctx1)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 XMR.XMR vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})

	// Case 1b: the same committed errata on ETH does not block the later
	// inbound credit, so the migration stays in flight
	ctx1b, k1b := setupKeeperForTest(c)
	ctx1b = ctx1b.WithBlockHeight(1000)
	inv1b := AssetBackingInvariant(k1b)
	invariantTestPool(c, ctx1b, k1b, common.ETHAsset, 1000)
	activeETH := invariantTestVault(c, ctx1b, k1b, ActiveVault, invariantTestETH(900))
	retiredETH := invariantTestVault(c, ctx1b, k1b, InactiveVault)
	retiredETH.UpdateStatus(InactiveVault, 998)
	c.Assert(k1b.SetVault(ctx1b, retiredETH), IsNil)
	ethHash := GetRandomTxHash()
	invariantTestOutbound(c, ctx1b, k1b, 990, retiredETH.PubKey, invariantTestETH(100), "MIGRATE:990")
	txOut1b, err := k1b.GetTxOut(ctx1b, 990)
	c.Assert(err, IsNil)
	txOut1b.TxArray[0].OutHash = ethHash
	c.Assert(k1b.SetTxOut(ctx1b, txOut1b), IsNil)
	invariantTestOutConsensus(ctx1b, k1b, ethHash, retiredETH.PubKey, invariantTestETH(100))
	k1b.SetObservedTxInVoter(ctx1b, NewObservedTxVoter(ethHash, common.ObservedTxs{common.NewObservedTx(common.Tx{ID: ethHash, Chain: common.ETHChain}, 998, activeETH.PubKey, 998)}))
	ethErrata := NewErrataTxVoter(ethHash, common.ETHChain)
	ethErrata.Sign(GetRandomBech32Addr())
	ethErrata.BlockHeight = 999
	k1b.SetErrataTxVoter(ctx1b, ethErrata)
	msg, broken = inv1b(ctx1b)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// Case 2: pruned stale migrate (OutHash == BlankTxID) must not suppress check
	ctx2, k2 := setupKeeperForTest(c)
	ctx2 = ctx2.WithBlockHeight(1000)
	inv2 := AssetBackingInvariant(k2)
	invariantTestPool(c, ctx2, k2, common.ETHAsset, 1000)
	invariantTestVault(c, ctx2, k2, ActiveVault, invariantTestETH(900))
	retiredPruned := invariantTestVault(c, ctx2, k2, InactiveVault)
	retiredPruned.UpdateStatus(InactiveVault, 998)
	c.Assert(k2.SetVault(ctx2, retiredPruned), IsNil)
	invariantTestOutbound(c, ctx2, k2, 990, retiredPruned.PubKey, invariantTestETH(100), "MIGRATE:990")
	txOut2, err := k2.GetTxOut(ctx2, 990)
	c.Assert(err, IsNil)
	txOut2.TxArray[0].OutHash = common.BlankTxID
	c.Assert(k2.SetTxOut(ctx2, txOut2), IsNil)
	msg, broken = inv2(ctx2)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})

	// Case 3: late outbound observation at end of stale migrate scheduling window
	// migrateFunds prunes stale migrates by the constant, so a mimir below the
	// constant must not shrink the scan window
	constPeriod := k2.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	staleWindow := constPeriod * constants.StaleMigratePendingSigningPeriodMultiplier
	for _, tc := range []struct {
		offset       int64
		mimirLowered bool
	}{
		{staleWindow, false},
		{staleWindow + 1, false},
		{staleWindow, true},
		{staleWindow + 1, true},
	} {
		offset := tc.offset
		ctx3, k3 := setupKeeperForTest(c)
		inv3 := AssetBackingInvariant(k3)
		if tc.mimirLowered {
			k3.SetMimir(ctx3, constants.SigningTransactionPeriod.String(), constPeriod/2)
		}
		hSched := int64(1000)
		hObs := hSched + offset
		ctxObs := ctx3.WithBlockHeight(hObs)

		invariantTestPool(c, ctxObs, k3, common.ETHAsset, 1000)
		invariantTestVault(c, ctxObs, k3, ActiveVault, invariantTestETH(900))
		retiredLate := invariantTestVault(c, ctxObs, k3, InactiveVault)
		retiredLate.UpdateStatus(InactiveVault, hObs)
		c.Assert(k3.SetVault(ctxObs, retiredLate), IsNil)

		lateHash := GetRandomTxHash()
		invariantTestOutbound(c, ctxObs, k3, hSched, retiredLate.PubKey, invariantTestETH(100), fmt.Sprintf("MIGRATE:%d", hSched))
		txOut3, getErr := k3.GetTxOut(ctxObs, hSched)
		c.Assert(getErr, IsNil)
		txOut3.TxArray[0].OutHash = lateHash
		c.Assert(k3.SetTxOut(ctxObs, txOut3), IsNil)
		invariantTestOutConsensus(ctxObs, k3, lateHash, retiredLate.PubKey, invariantTestETH(100))

		// skipped on hObs and hObs+1 while inbound is still pending
		msg, broken = inv3(ctxObs)
		c.Assert(broken, Equals, false, Commentf("offset=%d mimirLowered=%v hObs: %v", offset, tc.mimirLowered, msg))
		msg, broken = inv3(ctx3.WithBlockHeight(hObs + 1))
		c.Assert(broken, Equals, false, Commentf("offset=%d mimirLowered=%v hObs+1: %v", offset, tc.mimirLowered, msg))

		// once the vault leaves the retired window without credit, shortfall is
		// reported; the window takes the larger of the mimir and the constant,
		// as migrateFunds keeps the migrate for the constant
		retiredWindow := types.MaxTxOutSigningTransactionPeriod(max(k3.GetConfigInt64(ctxObs, constants.SigningTransactionPeriod), constPeriod))
		if tc.mimirLowered {
			// still in flight past the window the lowered mimir alone gives
			lowered := types.MaxTxOutSigningTransactionPeriod(k3.GetConfigInt64(ctxObs, constants.SigningTransactionPeriod))
			msg, broken = inv3(ctx3.WithBlockHeight(hObs + lowered + 1))
			c.Assert(broken, Equals, false, Commentf("offset=%d mimir window: %v", offset, msg))
		}
		msg, broken = inv3(ctx3.WithBlockHeight(hObs + retiredWindow + 1))
		c.Assert(broken, Equals, true, Commentf("offset=%d mimirLowered=%v past retiredWindow", offset, tc.mimirLowered))
		c.Assert(msg, DeepEquals, []string{
			"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
		})
	}
}

// TestAssetBackingInvariantMigrationBlockTimeChange checks that the in-flight
// migration window is measured in reference blocks of wall-clock time, as
// migrateFunds prunes stale migrates: when BLOCKTIMEMS is raised between
// scheduling a final MIGRATE and its observation, a window of the same number
// of blocks at the new block time would start after the item and miss it.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationBlockTimeChange(c *C) {
	ctx, k := setupKeeperForTest(c)
	invariant := AssetBackingInvariant(k)
	refMs := constants.ThorchainBlockTime.Milliseconds()
	refSigningPeriod := max(k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod),
		k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod))
	refWindow := max(types.MaxTxOutSigningTransactionPeriod(refSigningPeriod),
		refSigningPeriod*constants.StaleMigratePendingSigningPeriodMultiplier)

	// the final 100 ETH migration is scheduled at h0
	h0 := int64(1000)
	ctx = ctx.WithBlockHeight(h0)
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(900))
	retired := invariantTestVault(c, ctx, k, InactiveVault)
	invariantTestOutbound(c, ctx, k, h0, retired.PubKey, invariantTestETH(100), fmt.Sprintf("MIGRATE:%d", h0))

	// half a window later the block time rises (doubles, within the
	// BLOCKTIMEMS bounds of the network the test is built for)
	changeHeight := h0 + refWindow/2
	slowMs := min(2*refMs, constants.BlockTimeMsMax)
	k.SetMimir(ctx, constants.BlockTimeMs.String(), slowMs)
	k.UpdateBlockTime(ctx.WithBlockHeight(changeHeight))
	c.Assert(k.GetBlockTimeMs(ctx.WithBlockHeight(changeHeight)), Equals, slowMs)

	// an eighth of a window of blocks later (a quarter of reference time) the
	// outbound is observed and the source retires: three quarters of the window
	// of wall-clock time after scheduling
	retiredAt := changeHeight + refWindow/8
	ctx = ctx.WithBlockHeight(retiredAt + 1)
	retired.UpdateStatus(InactiveVault, retiredAt)
	c.Assert(k.SetVault(ctx, retired), IsNil)
	txOut, err := k.GetTxOut(ctx, h0)
	c.Assert(err, IsNil)
	migrateHash := GetRandomTxHash()
	txOut.TxArray[0].OutHash = migrateHash
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	invariantTestOutConsensus(ctx, k, migrateHash, retired.PubKey, invariantTestETH(100))

	// the same window counted in blocks at the new block time starts past h0
	scaledWindow := k.ScaleConfigInt64(ctx, constants.SigningTransactionPeriod, refWindow)
	c.Assert(retiredAt-scaledWindow-1 > h0, Equals, true, Commentf("scaled window %d", scaledWindow))

	inFlight, err := testMigrationsAwaitingCredit(c, ctx, k, map[string]struct{}{retired.PubKey.String(): {}})
	c.Assert(err, IsNil)
	c.Assert(inFlight, DeepEquals, common.NewCoins(invariantTestETH(100)))
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, IsNil)

	// once the inbound credits the destination, nothing is in flight
	voter := NewObservedTxVoter(migrateHash, nil)
	voter.UpdatedVault = true
	k.SetObservedTxInVoter(ctx, voter)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantMigrationStaleMatch checks the in-flight migration
// scan for a migrate that MigrateHandler matches to its stale-marked item: the
// migrate is observed after the item's stale window, drains the source, and
// its inbound is still pending, so its coins are in flight however long after
// the item's own lifetime it was observed.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationStaleMatch(c *C) {
	// observed half a stale window, then three stale windows, after the mark
	for _, afterStale := range []float64{0.5, 3} {
		ctx, k := setupKeeperForTest(c)
		invariant := AssetBackingInvariant(k)
		stale := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) * constants.StaleMigratePendingSigningPeriodMultiplier
		after := int64(afterStale * float64(stale))

		hSched := int64(1000)
		ctx = ctx.WithBlockHeight(hSched)
		invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
		// the source was created long before its successor, which was
		// created at keygen shortly before the churn that retires the source
		active := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(900))
		active.BlockHeight = hSched - 10
		c.Assert(k.SetVault(ctx, active), IsNil)
		retired := invariantTestVault(c, ctx, k, InactiveVault)
		invariantTestOutbound(c, ctx, k, hSched, retired.PubKey, invariantTestETH(100), fmt.Sprintf("MIGRATE:%d", hSched))

		// observed after the stale mark, matching the marked item, and the
		// source retires
		hObs := hSched + stale + 1 + after
		ctxObs := ctx.WithBlockHeight(hObs)
		retired.UpdateStatus(InactiveVault, hObs)
		c.Assert(k.SetVault(ctxObs, retired), IsNil)
		txOut, err := k.GetTxOut(ctxObs, hSched)
		c.Assert(err, IsNil)
		migrateHash := GetRandomTxHash()
		txOut.TxArray[0].OutHash = migrateHash
		c.Assert(k.SetTxOut(ctxObs, txOut), IsNil)
		invariantTestOutConsensus(ctxObs, k, migrateHash, retired.PubKey, invariantTestETH(100))

		inFlight, err := testMigrationsAwaitingCredit(c, ctxObs, k, map[string]struct{}{retired.PubKey.String(): {}})
		c.Assert(err, IsNil)
		c.Assert(inFlight, DeepEquals, common.NewCoins(invariantTestETH(100)), Commentf("observed %d after the mark", after))
		msg, broken := invariant(ctxObs)
		c.Assert(broken, Equals, false, Commentf("observed %d after the mark: %v", after, msg))
		c.Assert(msg, IsNil)
	}
}

// testMigrationsAwaitingCredit runs migrationsAwaitingCredit from the start
// AssetBackingInvariant passes it, collected from the vaults in the store.
func testMigrationsAwaitingCredit(c *C, ctx cosmos.Context, k KVStore, retired map[string]struct{}) (common.Coins, error) {
	var created []int64
	earliestRetired := ctx.BlockHeight()
	iter := k.GetVaultIterator(ctx)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		var vault Vault
		c.Assert(k.Cdc().Unmarshal(iter.Value(), &vault), IsNil)
		if !vault.IsAsgard() {
			continue
		}
		created = append(created, vault.BlockHeight)
		if _, ok := retired[vault.PubKey.String()]; ok {
			earliestRetired = min(earliestRetired, vault.BlockHeight)
		}
	}
	return migrationsAwaitingCredit(ctx, k, retired, migrationScanStart(ctx.BlockHeight(), earliestRetired, created))
}

// TestMigrationScanStart checks the in-flight migration scan's start: the
// first Asgard vault created after the earliest retired vault, or that vault's
// own creation height when none was, and the current block with no retired
// vault. The caller passes the earliest retired creation height; the helper
// below takes the minimum as it does.
func (s *InvariantsSuite) TestMigrationScanStart(c *C) {
	// Asgard vaults created at 50 (older than r1), 100 (r1, and one created
	// with it), 300 (the first after r1), 700 (r2), 900 (the first after r2)
	// and 1200 (r3)
	created := []int64{50, 100, 100, 300, 700, 900, 1200}
	const r1, r2, r3 = 100, 700, 1200
	start := func(retired ...int64) int64 {
		earliest := int64(5000)
		for _, r := range retired {
			earliest = min(earliest, r)
		}
		return migrationScanStart(5000, earliest, created)
	}
	c.Check(start(r1), Equals, int64(300))
	c.Check(start(r2), Equals, int64(900))
	c.Check(start(r1, r2), Equals, int64(300))
	// with no Asgard vault created after it, the vault's own creation height
	c.Check(start(r3), Equals, int64(1200))
	c.Check(start(r2, r3), Equals, int64(900))
	// no retired vault: the current block
	c.Check(start(), Equals, int64(5000))
}

// TestAssetBackingInvariantMigrationScanOnlyWhenShort checks that the
// invariant reads the txout history for in-flight migrations only when a
// checked asset is short without them: an unreadable txout in the scan range
// is not read while every asset is backed, nor for a short asset on a chain
// with a retiring vault, and is reported once a checked asset is short.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationScanOnlyWhenShort(c *C) {
	ctx, k := setupKeeperForTest(c)
	invariant := AssetBackingInvariant(k)
	// the pending-outbound scan reads only the last few signing periods, so
	// the unreadable txout below is read only by the migration scan
	ctx = ctx.WithBlockHeight(10000)
	btc := func(amount uint64) common.Coin { return common.NewCoin(common.BTCAsset, cosmos.NewUint(amount)) }
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestPool(c, ctx, k, common.BTCAsset, 10)
	active := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1000), btc(10))
	active.BlockHeight = 500
	c.Assert(k.SetVault(ctx, active), IsNil)
	retired := invariantTestVault(c, ctx, k, InactiveVault)
	retired.BlockHeight = 100
	retired.UpdateStatus(InactiveVault, 9990)
	c.Assert(k.SetVault(ctx, retired), IsNil)
	// inside the migration scan range (500 to 10000); does not decode
	k.kvStore(ctx).Set(k.getKeyInt64(prefixTxOut, 700), []byte{0x0a})

	// every asset backed: no scan
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, IsNil)

	// ETH short, but a vault on ETH is retiring: ETH is skipped, no scan
	active.Coins = common.NewCoins(invariantTestETH(900), btc(10))
	c.Assert(k.SetVault(ctx, active), IsNil)
	retiring := invariantTestVault(c, ctx, k, RetiringVault)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, DeepEquals, []string{"skipped: BTC.BTC, ETH.ETH (Asgard vault retiring, migration in flight)"})

	// ETH short and checked: the scan runs and reaches the unreadable txout
	c.Assert(k.DeleteVault(ctx, retiring.PubKey), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, HasLen, 1)
	c.Assert(strings.HasPrefix(msg[0], "fail to get txout for height 700:"), Equals, true, Commentf("%v", msg))
}

// TestAssetBackingInvariantMigrationFastBlockTime checks the in-flight
// migration window at half the reference block time: the final MIGRATE
// outbound reaches quorum in the last block that can still match it (EndBlock
// prunes it in that block, once more than the stale window of reference time
// has passed), and its inbound arrives one block later. RefBlocksSince rounds
// down, so at a faster block time the item stays matchable for more blocks of
// that last reference block, and the scan must start far enough back.
func (s *InvariantsSuite) TestAssetBackingInvariantMigrationFastBlockTime(c *C) {
	ctx, k := setupKeeperForTest(c)
	invariant := AssetBackingInvariant(k)
	refMs := constants.ThorchainBlockTime.Milliseconds()
	fastMs := max(refMs/2, constants.BlockTimeMsMin)
	c.Assert(fastMs < refMs, Equals, true)
	k.SetBlockTimeHistory(ctx, fastMs, constants.BlockTimeHistory{{Height: 10, Ms: fastMs}})

	hSched := int64(1000)
	ctx = ctx.WithBlockHeight(hSched)
	c.Assert(k.GetBlockTimeMs(ctx), Equals, fastMs)
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	active := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(900))
	retired := invariantTestVault(c, ctx, k, InactiveVault)
	invariantTestOutbound(c, ctx, k, hSched, retired.PubKey, invariantTestETH(100), fmt.Sprintf("MIGRATE:%d", hSched))

	// the first height whose EndBlock prunes the item; its DeliverTx still
	// matches it
	stale := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) * constants.StaleMigratePendingSigningPeriodMultiplier
	hObs := hSched + 1
	for k.RefBlocksSince(ctx.WithBlockHeight(hObs), hSched) <= stale {
		hObs++
	}
	c.Assert(hObs-hSched > stale+1, Equals, true, Commentf("matchable for %d blocks", hObs-hSched))

	// the outbound is observed at hObs and the source retires
	ctxObs := ctx.WithBlockHeight(hObs)
	retired.UpdateStatus(InactiveVault, hObs)
	c.Assert(k.SetVault(ctxObs, retired), IsNil)
	txOut, err := k.GetTxOut(ctxObs, hSched)
	c.Assert(err, IsNil)
	migrateHash := GetRandomTxHash()
	txOut.TxArray[0].OutHash = migrateHash
	c.Assert(k.SetTxOut(ctxObs, txOut), IsNil)
	invariantTestOutConsensus(ctxObs, k, migrateHash, retired.PubKey, invariantTestETH(100))

	// in flight at hObs and at hObs+1 while the inbound is pending
	for _, h := range []int64{hObs, hObs + 1} {
		inFlight, err := testMigrationsAwaitingCredit(c, ctx.WithBlockHeight(h), k, map[string]struct{}{retired.PubKey.String(): {}})
		c.Assert(err, IsNil)
		c.Assert(inFlight, DeepEquals, common.NewCoins(invariantTestETH(100)), Commentf("height %d", h))
		msg, broken := invariant(ctx.WithBlockHeight(h))
		c.Assert(broken, Equals, false, Commentf("height %d: %v", h, msg))
		c.Assert(msg, IsNil)
	}

	// the inbound credits the destination at hObs+1: both ledgers settle
	ctxIn := ctx.WithBlockHeight(hObs + 1)
	voter := NewObservedTxVoter(migrateHash, nil)
	voter.UpdatedVault = true
	voter.Height = hObs + 1
	k.SetObservedTxInVoter(ctxIn, voter)
	msg, broken := invariant(ctxIn)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 ETH.ETH vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
	active.Coins = common.NewCoins(invariantTestETH(1000))
	c.Assert(k.SetVault(ctxIn, active), IsNil)
	msg, broken = invariant(ctxIn)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	c.Assert(msg, IsNil)
}

// TestBackingInvariantsExtendedSigningWindow checks that an EVM token payment,
// which stays live for the extended signing period, is owed by both routes
// past the standard window up to its own boundary and released right after,
// while an ETH payment of the same age has already expired.
func (s *InvariantsSuite) TestBackingInvariantsExtendedSigningWindow(c *C) {
	ctx, k := setupKeeperForTest(c)
	period := k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	extended := types.MaxTxOutSigningTransactionPeriod(period)
	c.Assert(extended > period, Equals, true)
	now := 10 * extended
	ctx = ctx.WithBlockHeight(now)
	backingInv := AssetBackingInvariant(k)
	commitInv := VaultCommitmentsInvariant(k)
	usdt, err := common.NewAsset("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	c.Assert(err, IsNil)

	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	invariantTestPool(c, ctx, k, usdt, 50)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestETH(1000), common.NewCoin(usdt, cosmos.NewUint(50)))

	// both are past the standard window; only the token's is extended
	hItem := now - period - 1
	invariantTestOutbound(c, ctx, k, hItem, vault.PubKey, common.NewCoin(usdt, cosmos.NewUint(100)), "OUT:"+GetRandomTxHash().String())
	invariantTestOutbound(c, ctx, k, hItem, vault.PubKey, invariantTestETH(5000), "OUT:"+GetRandomTxHash().String())

	// the last height at which the token payment is still live
	hLast := now
	for k.RefWindowStart(ctx.WithBlockHeight(hLast+1), extended) <= hItem {
		hLast++
	}
	c.Assert(hLast-hItem >= extended-1, Equals, true, Commentf("live for %d blocks", hLast-hItem))

	for _, h := range []int64{now, hLast} {
		hctx := ctx.WithBlockHeight(h)
		msg, broken := backingInv(hctx)
		c.Assert(broken, Equals, true, Commentf("height %d", h))
		c.Assert(msg, DeepEquals, []string{
			"insolvent: 100 ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7 vaults hold 50 deficit 0, owe 150 (pool 50 trade 0 secured 0 swaps 0 outbounds 100)",
		}, Commentf("height %d", h))
		msg, broken = commitInv(hctx)
		c.Assert(broken, Equals, true, Commentf("height %d", h))
		c.Assert(msg, DeepEquals, []string{
			fmt.Sprintf("overcommitted: 50 ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7 ActiveVault vault %s holds 50, pending outbounds 100", vault.PubKey),
		}, Commentf("height %d", h))
	}

	// one block later the token payment has expired too
	hctx := ctx.WithBlockHeight(hLast + 1)
	msg, broken := backingInv(hctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	msg, broken = commitInv(hctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
}

// TestBackingInvariantsQueuePastEmptyHeight checks that a payment queued past
// empty heights is still owed by both routes, including one queued under the
// constant MaxTxOutOffset and TxOutDelayMax (18,000 reference blocks ahead)
// after mimir lowered both, so the current settings alone reach far less.
func (s *InvariantsSuite) TestBackingInvariantsQueuePastEmptyHeight(c *C) {
	ctx, k := setupKeeperForTest(c)
	now := int64(1000)
	ctx = ctx.WithBlockHeight(now)
	backingInv := AssetBackingInvariant(k)
	commitInv := VaultCommitmentsInvariant(k)
	ca := k.GetConstants()
	reach := ca.GetInt64Value(constants.MaxTxOutOffset) + ca.GetInt64Value(constants.TxOutDelayMax)
	c.Assert(reach > constants.TxOutQueueScanBlocks, Equals, true, Commentf("constant reach %d", reach))

	invariantTestPool(c, ctx, k, common.BTCAsset, 50)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(50), invariantTestETH(1000))
	msg, broken := backingInv(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	k.SetMimir(ctx, constants.MaxTxOutOffset.String(), 10)
	k.SetMimir(ctx, constants.TxOutDelayMax.String(), 0)
	invariantTestOutbound(c, ctx, k, now+reach-10, vault.PubKey, invariantTestBTC(100), "OUT:"+GetRandomTxHash().String())
	msg, broken = backingInv(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 BTC.BTC vaults hold 50 deficit 0, owe 150 (pool 50 trade 0 secured 0 swaps 0 outbounds 100)",
	})
	msg, broken = commitInv(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		fmt.Sprintf("overcommitted: 57 BTC.BTC ActiveVault vault %s holds 50, pending outbounds 107", vault.PubKey),
	})
}

// TestAssetBackingInvariantSwapQueueSources covers where asset_backing reads a
// queued swap's progress: the legacy swap queue (with a v1 streaming swap's
// separate record), an advanced-queue swap whose State has no deposit, a
// Stable Reserve deploy swap, and a pool's pending inbound.
func (s *InvariantsSuite) TestAssetBackingInvariantSwapQueueSources(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)

	// the BTC pool owes its pending inbound as well as its balance
	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	pool, err := k.GetPool(ctx, common.BTCAsset)
	c.Assert(err, IsNil)
	pool.PendingInboundAsset = cosmos.NewUint(5)
	c.Assert(k.SetPool(ctx, pool), IsNil)
	invariantTestPool(c, ctx, k, common.ETHAsset, 1000)
	vault := invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(1005), invariantTestETH(1000))
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
	vault.SubFundsWithClamping(common.NewCoins(invariantTestBTC(5)))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 5 BTC.BTC vaults hold 1000 deficit 0, owe 1005 (pool 1005 trade 0 secured 0 swaps 0 outbounds 0)",
	})
	vault.AddFunds(common.NewCoins(invariantTestBTC(5)))
	c.Assert(k.SetVault(ctx, vault), IsNil)

	// a legacy (v1) streaming swap keeps its progress in a StreamingSwap record:
	// 40 BTC deposited, 15 swapped in, 20 ETH out and unsettled
	legacy := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.NewCoins(invariantTestBTC(40)),
		},
		TargetAsset:    common.ETHAsset,
		TradeTarget:    cosmos.ZeroUint(),
		StreamInterval: 1,
		StreamQuantity: 4,
	}
	c.Assert(legacy.IsLegacyStreaming(), Equals, true)
	c.Assert(k.SetSwapQueueItem(ctx, legacy, 0), IsNil)
	k.SetStreamingSwap(ctx, StreamingSwap{
		TxID: legacy.Tx.ID, Quantity: 4, Count: 2, Interval: 1,
		Deposit: cosmos.NewUint(40), In: cosmos.NewUint(15), Out: cosmos.NewUint(20),
	})
	// a legacy swap without a record owes its whole deposit
	plain := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.ETHChain,
			Coins: common.NewCoins(invariantTestETH(7)),
		},
		TargetAsset: common.RuneAsset(),
		TradeTarget: cosmos.ZeroUint(),
	}
	c.Assert(k.SetSwapQueueItem(ctx, plain, 1), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 25 BTC.BTC vaults hold 1005 deficit 0, owe 1030 (pool 1005 trade 0 secured 0 swaps 25 outbounds 0)",
		"insolvent: 27 ETH.ETH vaults hold 1000 deficit 0, owe 1027 (pool 1000 trade 0 secured 0 swaps 27 outbounds 0)",
	})
	vault.AddFunds(common.NewCoins(invariantTestBTC(25), invariantTestETH(27)))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	// an advanced-queue streaming swap with no deposit in its State falls back to
	// the StreamingSwap record: 30 BTC deposited, 10 in, 12 ETH out
	adv := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.NewCoins(invariantTestBTC(30)),
		},
		TargetAsset: common.ETHAsset,
		TradeTarget: cosmos.ZeroUint(),
		State: &types.SwapState{
			Quantity: 3, Count: 1, Interval: 1,
			Deposit: cosmos.ZeroUint(), In: cosmos.ZeroUint(), Out: cosmos.ZeroUint(),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, adv), IsNil)
	k.SetStreamingSwap(ctx, StreamingSwap{
		TxID: adv.Tx.ID, Quantity: 3, Count: 1, Interval: 1,
		Deposit: cosmos.NewUint(30), In: cosmos.NewUint(10), Out: cosmos.NewUint(12),
	})
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 20 BTC.BTC vaults hold 1030 deficit 0, owe 1050 (pool 1005 trade 0 secured 0 swaps 45 outbounds 0)",
		"insolvent: 12 ETH.ETH vaults hold 1027 deficit 0, owe 1039 (pool 1000 trade 0 secured 0 swaps 39 outbounds 0)",
	})
	c.Assert(k.RemoveAdvSwapQueueItem(ctx, adv.Tx.ID, int(adv.Index)), IsNil)

	// a Stable Reserve deploy swap's output is already in the secured depth
	reserve, err := k.GetModuleAddress(StableReserveName)
	c.Assert(err, IsNil)
	deploy := MsgSwap{
		Tx: common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.THORChain,
			FromAddress: reserve,
			Coins:       common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.NewUint(100))),
			Memo:        types.StableReserveDeployMemoPrefix + common.ETHAsset.String(),
		},
		TargetAsset: common.ETHAsset,
		TradeTarget: cosmos.ZeroUint(),
		State: &types.SwapState{
			Quantity: 5, Count: 1, Interval: 1,
			Deposit: cosmos.NewUint(100), In: cosmos.NewUint(20), Out: cosmos.NewUint(9),
		},
	}
	c.Assert(k.SetAdvSwapQueueItem(ctx, deploy), IsNil)
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))
}

// TestAssetBackingInvariantReadErrors checks that a record the route cannot
// read is reported and breaks it, rather than being counted as nothing.
func (s *InvariantsSuite) TestAssetBackingInvariantReadErrors(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1000)
	invariant := AssetBackingInvariant(k)
	invariantTestPool(c, ctx, k, common.BTCAsset, 1000)
	invariantTestVault(c, ctx, k, ActiveVault, invariantTestBTC(1100))

	legacy := MsgSwap{
		Tx: common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.NewCoins(invariantTestBTC(40)),
		},
		TargetAsset:    common.ETHAsset,
		TradeTarget:    cosmos.ZeroUint(),
		StreamInterval: 1,
		StreamQuantity: 4,
	}
	c.Assert(k.SetSwapQueueItem(ctx, legacy, 0), IsNil)
	msg, broken := invariant(ctx)
	c.Assert(broken, Equals, false, Commentf("%v", msg))

	k.kvStore(ctx).Set(k.GetKey(prefixStreamingSwap, legacy.Tx.ID.String()), []byte{0xff, 0xff})
	msg, broken = invariant(ctx)
	c.Assert(broken, Equals, true)
	c.Assert(msg, HasLen, 1)
	c.Assert(strings.HasPrefix(msg[0], "fail to get streaming swap "+legacy.Tx.ID.String()+": "), Equals, true, Commentf("%v", msg))
}
