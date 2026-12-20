package thorchain

import (
	"fmt"

	"github.com/cometbft/cometbft/crypto/secp256k1"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type InvariantsBackingSuite struct{}

var _ = Suite(&InvariantsBackingSuite{})

func queryAssetBackingInvariant(c *C, ctx cosmos.Context, k keeper.Keeper) ([]string, bool) {
	for _, route := range k.InvariantRoutes() {
		if route.Route == "asset_backing" {
			return route.Invariant(ctx)
		}
	}
	c.Fatal("asset_backing invariant route not registered")
	return nil, false
}

func deliverObservedTxQuorum(c *C, ctx cosmos.Context, mgr Manager, tx common.ObservedTx, inbound bool, signer cosmos.AccAddress, keys ...secp256k1.PrivKey) {
	q := &common.QuorumTx{
		ObsTx:   tx,
		Inbound: inbound,
	}
	for _, key := range keys {
		q.Attestations = append(q.Attestations, attestObservedTx(c, key, tx, inbound))
	}
	attempt, commit := ctx.CacheContext()
	_, err := NewObservedTxQuorumHandler(mgr).Run(attempt, types.NewMsgObservedTxQuorum(q, signer))
	c.Assert(err, IsNil)
	commit()
}

// TestAssetBackingInvariantXMRErrataWithPartialInbound drives real handlers
// across blocks for an XMR migration:
//   - Block H1: final migrate outbound reaches quorum; retiring vault drains to
//     0 and becomes InactiveVault; destination still holds 900 -> funds in
//     transit, asset_backing skips.
//   - Block H1+1: a single node submits a partial inbound observation (< quorum)
//     -> still in transit, asset_backing skips.
//   - Block H1+2: XMR errata reaches quorum while only the partial inbound vote
//     exists -> processErrataTx leaves both inVoter.Reverted and
//     outVoter.Reverted false, commits errataVoter.BlockHeight = H1+2, and
//     permanently blocks destination credit on XMR -> asset_backing must break
//     and report the 100 XMR shortfall immediately.
//   - Block H1+3: even if the inbound reaches quorum later, the XMR errata
//     backstop marks it reverted without crediting the destination, and
//     asset_backing continues to report the 100 XMR shortfall.
func (s *InvariantsBackingSuite) TestAssetBackingInvariantXMRErrataWithPartialInbound(c *C) {
	ctx, mgr := setupManagerForTest(c)
	hSched := int64(100)
	ctx = ctx.WithBlockHeight(hSched)
	k := mgr.Keeper()

	nodes := make(NodeAccounts, 3)
	keys := make([]secp256k1.PrivKey, len(nodes))
	for i := range nodes {
		nodes[i], keys[i] = nodeWithPrivKey(c, k, ctx)
	}

	pool := NewPool()
	pool.Asset = common.XMRAsset
	pool.Status = PoolAvailable
	pool.BalanceRune = cosmos.NewUint(1000)
	pool.BalanceAsset = cosmos.NewUint(1001) // 1000 + 1 outbound gas
	pool.LPUnits = cosmos.NewUint(1000)
	c.Assert(k.SetPool(ctx, pool), IsNil)

	srcPK := GetRandomEd25519PubKey()
	dstPK := GetRandomEd25519PubKey()
	srcAddr, err := srcPK.GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	dstAddr, err := dstPK.GetAddress(common.XMRChain)
	c.Assert(err, IsNil)

	srcVault := NewVault(1, RetiringVault, AsgardVault, srcPK, []string{common.XMRChain.String()}, nil)
	srcVault.PubKeyFrost = srcPK
	srcVault.Coins = common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(101)))
	srcVault.PendingTxBlockHeights = []int64{hSched}
	c.Assert(k.SetVault(ctx, srcVault), IsNil)

	dstVault := NewVault(1, ActiveVault, AsgardVault, dstPK, []string{common.XMRChain.String()}, nil)
	dstVault.PubKeyFrost = dstPK
	dstVault.Coins = common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(900)))
	c.Assert(k.SetVault(ctx, dstVault), IsNil)

	memo := fmt.Sprintf("MIGRATE:%d", hSched)
	txOut, err := k.GetTxOut(ctx, hSched)
	c.Assert(err, IsNil)
	txOut.TxArray = append(txOut.TxArray, TxOutItem{
		Chain:            common.XMRChain,
		ToAddress:        dstAddr,
		VaultPubKey:      srcPK,
		VaultPubKeyFrost: srcPK,
		Coin:             common.NewCoin(common.XMRAsset, cosmos.NewUint(100)),
		Memo:             memo,
		MaxGas:           common.Gas{common.NewCoin(common.XMRAsset, cosmos.OneUint())},
		InHash:           common.BlankTxID,
	})
	c.Assert(k.SetTxOut(ctx, txOut), IsNil)

	migID := GetRandomTxHash()
	outTx := common.NewObservedTx(common.Tx{
		ID:          migID,
		Chain:       common.XMRChain,
		FromAddress: srcAddr,
		ToAddress:   dstAddr,
		Coins:       common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(100))),
		Gas:         common.Gas{common.NewCoin(common.XMRAsset, cosmos.OneUint())},
		Memo:        memo,
	}, 200, srcPK, 200)
	outTx.XmrMinedHeight = 190
	outTx.XmrTxKey = "0100000000000000000000000000000000000000000000000000000000000000"

	// Block H1: migrate outbound reaches quorum; source drains and turns inactive.
	h1 := hSched + 10
	ctx = ctx.WithBlockHeight(h1)
	deliverObservedTxQuorum(c, ctx, mgr, outTx, false, nodes[0].NodeAddress, keys[0], keys[1])
	mgr.GasMgr().EndBlock(ctx, k, mgr.EventMgr())

	srcAfterOut, err := k.GetVault(ctx, srcPK)
	c.Assert(err, IsNil)
	c.Assert(srcAfterOut.Status, Equals, InactiveVault)
	c.Assert(srcAfterOut.StatusSince, Equals, h1)
	c.Assert(srcAfterOut.GetCoin(common.XMRAsset).Amount.IsZero(), Equals, true)
	dstAfterOut, err := k.GetVault(ctx, dstPK)
	c.Assert(err, IsNil)
	c.Assert(dstAfterOut.GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(900)), Equals, true)

	msg, broken := queryAssetBackingInvariant(c, ctx, k)
	c.Assert(broken, Equals, false, Commentf("funds still in transit at H1: %v", msg))

	// Block H1+1: partial inbound vote (1 of 3 validators, below quorum).
	ctx = ctx.WithBlockHeight(h1 + 1)
	inTx := outTx
	inTx.ObservedPubKey = dstPK
	inTx.XmrTxKey = ""
	deliverObservedTxQuorum(c, ctx, mgr, inTx, true, nodes[0].NodeAddress, keys[0])

	inVoter, err := k.GetObservedTxInVoter(ctx, migID)
	c.Assert(err, IsNil)
	c.Assert(len(inVoter.Txs), Equals, 1)
	c.Assert(inVoter.Tx.IsEmpty(), Equals, true)
	c.Assert(inVoter.UpdatedVault, Equals, false)

	msg, broken = queryAssetBackingInvariant(c, ctx, k)
	c.Assert(broken, Equals, false, Commentf("partial inbound before errata: %v", msg))

	// Block H1+2: XMR errata reaches quorum while only the partial inbound exists.
	ctx = ctx.WithBlockHeight(h1 + 2)
	errataMsg := newSignedErrataQuorumMessage(c, makeErrataTx(migID, common.XMRChain), nodes, keys[0], keys[1])
	c.Assert(runErrataQuorum(ctx, mgr, errataMsg), IsNil)
	c.Assert(errataMsg.QuoErrata.Outcome, Equals, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_UNSPECIFIED)

	inVoter, err = k.GetObservedTxInVoter(ctx, migID)
	c.Assert(err, IsNil)
	c.Assert(inVoter.Reverted, Equals, false)
	outVoter, err := k.GetObservedTxOutVoter(ctx, migID)
	c.Assert(err, IsNil)
	c.Assert(outVoter.Reverted, Equals, false)
	errataVoter, err := k.GetErrataTxVoter(ctx, migID, common.XMRChain)
	c.Assert(err, IsNil)
	c.Assert(errataVoter.BlockHeight, Equals, h1+2)

	srcAfterErrata, err := k.GetVault(ctx, srcPK)
	c.Assert(err, IsNil)
	c.Assert(srcAfterErrata.Status, Equals, InactiveVault)
	c.Assert(srcAfterErrata.GetCoin(common.XMRAsset).Amount.IsZero(), Equals, true)
	dstAfterErrata, err := k.GetVault(ctx, dstPK)
	c.Assert(err, IsNil)
	c.Assert(dstAfterErrata.GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(900)), Equals, true)

	msg, broken = queryAssetBackingInvariant(c, ctx, k)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 XMR.XMR vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})

	// Block H1+3: even if inbound later reaches quorum, XMR backstop blocks credit.
	ctx = ctx.WithBlockHeight(h1 + 3)
	deliverObservedTxQuorum(c, ctx, mgr, inTx, true, nodes[0].NodeAddress, keys[0], keys[1])
	inVoter, err = k.GetObservedTxInVoter(ctx, migID)
	c.Assert(err, IsNil)
	c.Assert(inVoter.Reverted, Equals, true)
	c.Assert(inVoter.UpdatedVault, Equals, false)
	dstFinal, err := k.GetVault(ctx, dstPK)
	c.Assert(err, IsNil)
	c.Assert(dstFinal.GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(900)), Equals, true)

	msg, broken = queryAssetBackingInvariant(c, ctx, k)
	c.Assert(broken, Equals, true)
	c.Assert(msg, DeepEquals, []string{
		"insolvent: 100 XMR.XMR vaults hold 900 deficit 0, owe 1000 (pool 1000 trade 0 secured 0 swaps 0 outbounds 0)",
	})
}

// TestAssetBackingInvariantLateMigrationOutbound drives real handlers across
// blocks when the final migration outbound reaches quorum at the last height of
// its stale scheduling window (and one block later in DeliverTx before EndBlock
// prunes it), while the inbound arrives in a subsequent block.
func (s *InvariantsBackingSuite) TestAssetBackingInvariantLateMigrationOutbound(c *C) {
	constPeriod := constants.GetConstantValues(GetCurrentVersion()).GetInt64Value(constants.SigningTransactionPeriod)
	staleWindow := constPeriod * constants.StaleMigratePendingSigningPeriodMultiplier

	for _, offset := range []int64{staleWindow, staleWindow + 1} {
		ctx, mgr := setupManagerForTest(c)
		hSched := int64(1000)
		ctx = ctx.WithBlockHeight(hSched)
		k := mgr.Keeper()

		nodes := make(NodeAccounts, 3)
		keys := make([]secp256k1.PrivKey, len(nodes))
		for i := range nodes {
			nodes[i], keys[i] = nodeWithPrivKey(c, k, ctx)
		}

		pool := NewPool()
		pool.Asset = common.ETHAsset
		pool.Status = PoolAvailable
		pool.BalanceRune = cosmos.NewUint(1000)
		pool.BalanceAsset = cosmos.NewUint(1001) // 1000 + 1 outbound gas
		pool.LPUnits = cosmos.NewUint(1000)
		c.Assert(k.SetPool(ctx, pool), IsNil)

		srcPK := GetRandomPubKey()
		dstPK := GetRandomPubKey()
		srcAddr, err := srcPK.GetAddress(common.ETHChain)
		c.Assert(err, IsNil)
		dstAddr, err := dstPK.GetAddress(common.ETHChain)
		c.Assert(err, IsNil)

		srcVault := NewVault(1, RetiringVault, AsgardVault, srcPK, []string{common.ETHChain.String()}, nil)
		srcVault.Coins = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(101)))
		srcVault.PendingTxBlockHeights = []int64{hSched}
		c.Assert(k.SetVault(ctx, srcVault), IsNil)

		dstVault := NewVault(1, ActiveVault, AsgardVault, dstPK, []string{common.ETHChain.String()}, nil)
		dstVault.Coins = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(900)))
		c.Assert(k.SetVault(ctx, dstVault), IsNil)

		memo := fmt.Sprintf("MIGRATE:%d", hSched)
		txOut, err := k.GetTxOut(ctx, hSched)
		c.Assert(err, IsNil)
		txOut.TxArray = append(txOut.TxArray, TxOutItem{
			Chain:       common.ETHChain,
			ToAddress:   dstAddr,
			VaultPubKey: srcPK,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(100)),
			Memo:        memo,
			MaxGas:      common.Gas{common.NewCoin(common.ETHAsset, cosmos.OneUint())},
			InHash:      common.BlankTxID,
		})
		c.Assert(k.SetTxOut(ctx, txOut), IsNil)

		migID := GetRandomTxHash()
		outTx := common.NewObservedTx(common.Tx{
			ID:          migID,
			Chain:       common.ETHChain,
			FromAddress: srcAddr,
			ToAddress:   dstAddr,
			Coins:       common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100))),
			Gas:         common.Gas{common.NewCoin(common.ETHAsset, cosmos.OneUint())},
			Memo:        memo,
		}, 200, srcPK, 200)

		// Block hObs: final migrate outbound reaches quorum at end of scheduling window.
		hObs := hSched + offset
		ctx = ctx.WithBlockHeight(hObs)
		deliverObservedTxQuorum(c, ctx, mgr, outTx, false, nodes[0].NodeAddress, keys[0], keys[1])
		mgr.GasMgr().EndBlock(ctx, k, mgr.EventMgr())

		srcAfterOut, err := k.GetVault(ctx, srcPK)
		c.Assert(err, IsNil)
		c.Assert(srcAfterOut.Status, Equals, InactiveVault)
		c.Assert(srcAfterOut.StatusSince, Equals, hObs)
		c.Assert(srcAfterOut.GetCoin(common.ETHAsset).Amount.IsZero(), Equals, true)
		dstAfterOut, err := k.GetVault(ctx, dstPK)
		c.Assert(err, IsNil)
		c.Assert(dstAfterOut.GetCoin(common.ETHAsset).Amount.Equal(cosmos.NewUint(900)), Equals, true)

		msg, broken := queryAssetBackingInvariant(c, ctx, k)
		c.Assert(broken, Equals, false, Commentf("offset=%d at hObs: %v", offset, msg))

		// Block hObs+1: inbound still pending; must NOT report a false shortfall.
		ctx = ctx.WithBlockHeight(hObs + 1)
		msg, broken = queryAssetBackingInvariant(c, ctx, k)
		c.Assert(broken, Equals, false, Commentf("offset=%d at hObs+1: %v", offset, msg))

		// Block hObs+2: inbound reaches quorum; destination is credited and balanced.
		ctx = ctx.WithBlockHeight(hObs + 2)
		inTx := outTx
		inTx.ObservedPubKey = dstPK
		deliverObservedTxQuorum(c, ctx, mgr, inTx, true, nodes[0].NodeAddress, keys[0], keys[1])

		inVoter, err := k.GetObservedTxInVoter(ctx, migID)
		c.Assert(err, IsNil)
		c.Assert(inVoter.UpdatedVault, Equals, true)
		dstAfterIn, err := k.GetVault(ctx, dstPK)
		c.Assert(err, IsNil)
		c.Assert(dstAfterIn.GetCoin(common.ETHAsset).Amount.Equal(cosmos.NewUint(1000)), Equals, true)

		msg, broken = queryAssetBackingInvariant(c, ctx, k)
		c.Assert(broken, Equals, false, Commentf("offset=%d after inbound credit: %v", offset, msg))
	}
}
