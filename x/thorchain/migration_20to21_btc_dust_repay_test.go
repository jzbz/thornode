//go:build mainnet

package thorchain

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

type Migrate20to21BtcDustRepaySuite struct{}

var _ = Suite(&Migrate20to21BtcDustRepaySuite{})

// activeBtcVault builds an active Asgard holding the given BTC sats.
func activeBtcVault(c *C, ctx cosmos.Context, mgr *Mgrs, sats uint64) Vault {
	v := GetRandomVault()
	v.Status = ActiveVault
	v.Type = AsgardVault
	v.PubKeyFrost = GetRandomEd25519PubKey()
	v.Coins = common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(sats))}
	c.Assert(mgr.Keeper().SetVault(ctx, v), IsNil)
	return v
}

// The step pins the outbound to the configured vault even when another funded
// Asgard could serve it, pays the recipient the full sats owed, and tags the
// outbound with the original inbound hash.
func (s *Migrate20to21BtcDustRepaySuite) TestBtcDustRepay322PinsConfiguredVault(c *C) {
	ctx, mgr := setupManagerForTest(c)

	// Create the fallback-eligible vault FIRST so it sorts ahead in the Asgard
	// index; pinning must still pick the SECOND, which the plain fallback-first
	// loop would not — so this fails if the pin block is removed.
	_ = activeBtcVault(c, ctx, mgr, common.One)
	pinned := activeBtcVault(c, ctx, mgr, common.One)

	orig := btcDustRepay322Vault
	btcDustRepay322Vault = pinned.PubKey.String()
	defer func() { btcDustRepay322Vault = orig }()

	NewMigrator(mgr).runBtcDustRepay322(ctx)

	items, err := mgr.TxOutStore().GetOutboundItems(ctx)
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)
	c.Check(items[0].Chain.Equals(common.BTCChain), Equals, true)
	c.Check(items[0].VaultPubKey.Equals(pinned.PubKey), Equals, true)
	c.Check(items[0].ToAddress.String(), Equals, btcDustRepay322Dest)
	c.Check(items[0].Coin.Asset.Equals(common.BTCAsset), Equals, true)
	c.Check(items[0].Coin.Amount.Equal(cosmos.NewUint(btcDustRepay322Sats)), Equals, true)
	inTxID, err := common.NewTxID(btcDustRepay322InHash)
	c.Assert(err, IsNil)
	c.Check(items[0].InHash.Equals(inTxID), Equals, true)
}

// When the configured vault is no longer an active Asgard at the cut, the step
// falls back to any funded active Asgard rather than skipping the re-pay.
func (s *Migrate20to21BtcDustRepaySuite) TestBtcDustRepay322FallsBackWhenPinnedVaultAbsent(c *C) {
	ctx, mgr := setupManagerForTest(c)

	fallback := activeBtcVault(c, ctx, mgr, common.One)

	orig := btcDustRepay322Vault
	// A pubkey that is not among the active vaults.
	btcDustRepay322Vault = GetRandomPubKey().String()
	defer func() { btcDustRepay322Vault = orig }()

	NewMigrator(mgr).runBtcDustRepay322(ctx)

	items, err := mgr.TxOutStore().GetOutboundItems(ctx)
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)
	c.Check(items[0].VaultPubKey.Equals(fallback.PubKey), Equals, true)
	c.Check(items[0].Coin.Amount.Equal(cosmos.NewUint(btcDustRepay322Sats)), Equals, true)
}

// The original outbound under this InHash was recorded done, so its voter is
// complete (one action, one OutTx, Tx done). The re-pay must re-open that voter
// as a NEW pending action and reset FinalisedHeight, so LackSigning reschedules
// it like any normal outbound instead of copying the old (conflicted) outbound
// hash onto it and abandoning it after a single signing delay.
func (s *Migrate20to21BtcDustRepaySuite) TestBtcDustRepay322ReopensCompletedVoter(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(1_000_000)
	k := mgr.Keeper()

	funded := activeBtcVault(c, ctx, mgr, common.One)
	orig := btcDustRepay322Vault
	btcDustRepay322Vault = funded.PubKey.String()
	defer func() { btcDustRepay322Vault = orig }()

	inTxID, err := common.NewTxID(btcDustRepay322InHash)
	c.Assert(err, IsNil)
	dest, err := common.NewAddress(btcDustRepay322Dest)
	c.Assert(err, IsNil)
	coin := common.NewCoin(common.BTCAsset, cosmos.NewUint(btcDustRepay322Sats))
	memo := "REFUND:" + inTxID.String()

	// Seed the completed voter the original (conflicted-but-recorded-done) outbound
	// left behind: one action, one OutTx, and a done Tx, finalised long ago.
	origVault := GetRandomVault()
	origAction := TxOutItem{
		Chain: common.BTCChain, InHash: inTxID, ToAddress: dest,
		VaultPubKey: origVault.PubKey, Coin: coin, Memo: memo,
	}
	origOut := common.NewTx(GetRandomTxHash(), GetRandomBTCAddress(), dest, common.NewCoins(coin), nil, memo)
	voter := NewObservedTxVoter(inTxID, nil)
	voter.Height = 42
	voter.FinalisedHeight = 42
	voter.OutboundHeight = 42
	voter.Tx = NewObservedTx(
		common.NewTx(inTxID, GetRandomBTCAddress(), dest, common.NewCoins(coin), nil, memo),
		42, origVault.PubKey, 42)
	voter.Tx.SetDone(origOut.ID, 1)
	voter.Txs = []common.ObservedTx{voter.Tx}
	voter.Actions = []TxOutItem{origAction}
	voter.OutTxs = []common.Tx{origOut}
	k.SetObservedTxInVoter(ctx, voter)
	c.Assert(voter.IsDone(), Equals, true) // precondition: the seeded voter is complete

	NewMigrator(mgr).runBtcDustRepay322(ctx)

	// The outbound was scheduled.
	items, err := mgr.TxOutStore().GetOutboundItems(ctx)
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)

	got, err := k.GetObservedTxInVoter(ctx, inTxID)
	c.Assert(err, IsNil)
	// The re-pay was appended as a new pending action; the historical OutTx is kept.
	c.Assert(got.Actions, HasLen, 2)
	c.Check(got.Actions[1].InHash.Equals(inTxID), Equals, true)
	c.Check(got.Actions[1].ToAddress.String(), Equals, btcDustRepay322Dest)
	c.Check(got.Actions[1].Coin.Amount.Equal(cosmos.NewUint(btcDustRepay322Sats)), Equals, true)
	c.Assert(got.OutTxs, HasLen, 1)
	c.Check(got.OutTxs[0].ID.Equals(origOut.ID), Equals, true)
	// FinalisedHeight was reset so the attempt accounting restarts from the cut.
	c.Check(got.FinalisedHeight, Equals, ctx.BlockHeight())
	// Actions (2) now exceed OutTxs (1): the voter is no longer done, so the
	// reschedule path cannot short-circuit on the original completion.
	c.Check(got.IsDone(), Equals, false)
	c.Check(got.Tx.IsDone(len(got.Actions)), Equals, false)
}

// The toggle gates the whole step: disabled schedules nothing.
func (s *Migrate20to21BtcDustRepaySuite) TestBtcDustRepay322Disabled(c *C) {
	ctx, mgr := setupManagerForTest(c)
	_ = activeBtcVault(c, ctx, mgr, common.One)

	orig := btcDustRepay322Enabled
	btcDustRepay322Enabled = false
	defer func() { btcDustRepay322Enabled = orig }()

	NewMigrator(mgr).runBtcDustRepay322(ctx)

	items, err := mgr.TxOutStore().GetOutboundItems(ctx)
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 0)
}

// No active Asgard holds enough BTC: the step soft-skips (no outbound, no panic).
func (s *Migrate20to21BtcDustRepaySuite) TestBtcDustRepay322SoftSkipsWhenUnfunded(c *C) {
	ctx, mgr := setupManagerForTest(c)
	_ = activeBtcVault(c, ctx, mgr, btcDustRepay322Sats-1) // short

	NewMigrator(mgr).runBtcDustRepay322(ctx)

	items, err := mgr.TxOutStore().GetOutboundItems(ctx)
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 0)
}
