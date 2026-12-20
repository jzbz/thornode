package thorchain

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
)

// memolessRetryEthGasManager reports a fixed ETH max gas and gas rate, so LackSigning
// can reschedule an ETH outbound.
type memolessRetryEthGasManager struct {
	*DummyGasManager
}

func (m *memolessRetryEthGasManager) GetMaxGas(cosmos.Context, common.Chain) (common.Coin, error) {
	return common.NewCoin(common.ETHAsset, cosmos.NewUint(960000)), nil
}

func (m *memolessRetryEthGasManager) GetGasRate(cosmos.Context, common.Chain) cosmos.Uint {
	return cosmos.NewUint(80)
}

type memolessDustRetrySuite struct{}

var _ = Suite(&memolessDustRetrySuite{})

// A memoless refund of exactly DustThreshold is scheduled while EnableMemolessOutbound
// is on. The Mimir is then turned off, and LackSigning reschedules the item to the
// same (only) vault. That restores the memo on the replacement and writes BlankTxID
// on the original. A late observation of the real memoless dust payment must still
// be recognised as a payment of the scheduled refund. Otherwise
// handleObservedTxOutQuorum books it as a gas-only cancel and leaves the retry
// queued for signing, so the refund can be paid twice.
func (s *memolessDustRetrySuite) TestDustPaymentAfterMemolessRetry(c *C) {
	ctx, k := setupKeeperForTest(c)
	ctx = ctx.WithBlockHeight(1)
	mgr := NewDummyMgrWithKeeper(k)
	gas := &memolessRetryEthGasManager{DummyGasManager: NewDummyGasManager()}
	mgr.gasMgr = gas
	mgr.txOutStore = newTxOutStorage(k, mgr.GetConstants(), mgr.EventMgr(), gas)
	k.SetMimir(ctx, constants.SigningTransactionPeriod.String(), 10)
	k.SetMimir(ctx, constants.RescheduleCoalesceBlocks.String(), 1)
	k.SetMimir(ctx, constants.MaxOutboundAttempts.String(), 0)
	k.SetMimir(ctx, constants.EnableMemolessOutbound.String(), 1)

	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	c.Assert(k.SetPool(ctx, pool), IsNil)

	// a single active vault, so the retry stays on the same vault
	vault := NewVault(1, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))))
	c.Assert(k.SetVault(ctx, vault), IsNil)
	vaultAddr, err := vault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)

	user := GetRandomETHAddress()
	inHash := GetRandomTxHash()
	dust := common.NewCoin(common.ETHAsset, common.ETHChain.DustThreshold())
	maxGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(960000))}

	// the memoless refund as scheduled with EnableMemolessOutbound on
	item := TxOutItem{
		Chain:        common.ETHChain,
		InHash:       inHash,
		ToAddress:    user,
		VaultPubKey:  vault.PubKey,
		Coin:         dust,
		MaxGas:       maxGas,
		GasRate:      80,
		Memo:         "",
		OriginalMemo: NewRefundMemo(inHash).String(),
	}
	queued := NewTxOut(ctx.BlockHeight())
	queued.TxArray = []TxOutItem{item}
	c.Assert(k.SetTxOut(ctx, queued), IsNil)

	voter := NewObservedTxVoter(inHash, nil)
	voter.Height, voter.FinalisedHeight = ctx.BlockHeight(), ctx.BlockHeight()
	voter.Tx = NewObservedTx(common.NewTx(inHash, user, vaultAddr,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One))), maxGas,
		"=:INVALID.ASSET:"+user.String()), ctx.BlockHeight(), vault.PubKey, ctx.BlockHeight())
	voter.Actions = []TxOutItem{item}
	k.SetObservedTxInVoter(ctx, voter)

	// the memoless payment is in flight (broadcast, not yet observed) when the
	// Mimir is turned off and the signing window lapses
	k.SetMimir(ctx, constants.EnableMemolessOutbound.String(), 0)
	ctx = ctx.WithBlockHeight(11)
	slasher := newSlasher(k, mgr.EventMgr())
	c.Assert(slasher.LackSigning(ctx, mgr), IsNil)

	// preconditions: the original is marked BlankTxID and the retry is queued on the
	// same vault
	original, err := k.GetTxOut(ctx, 1)
	c.Assert(err, IsNil)
	c.Assert(original.TxArray, HasLen, 1)
	c.Assert(original.TxArray[0].OutHash, Equals, common.BlankTxID)
	retry, err := k.GetTxOut(ctx, 11)
	c.Assert(err, IsNil)
	c.Assert(retry.TxArray, HasLen, 1)
	c.Assert(retry.TxArray[0].VaultPubKey.Equals(vault.PubKey), Equals, true)
	c.Assert(retry.TxArray[0].OutHash.IsEmpty(), Equals, true)
	c.Assert(retry.TxArray[0].Coin.Equals(dust), Equals, true)
	// the retry keeps the empty on-chain memo of the payment that may still land
	c.Assert(retry.TxArray[0].Memo, Equals, "")
	c.Assert(retry.TxArray[0].OriginalMemo, Equals, item.OriginalMemo)

	// the late observation of the original memoless dust payment settles the retry
	obs := NewObservedTx(common.NewTx(GetRandomTxHash(), vaultAddr, user, common.NewCoins(dust), maxGas, ""),
		ctx.BlockHeight(), vault.PubKey, ctx.BlockHeight())
	c.Assert(isCancelOrApprovalTx(obs), Equals, true)
	paid, ok := scheduledDustPayment(ctx, mgr, obs)
	c.Assert(ok, Equals, true)
	c.Check(paid.InHash.Equals(inHash), Equals, true)
	c.Check(paid.OriginalMemo, Equals, item.OriginalMemo)
}
