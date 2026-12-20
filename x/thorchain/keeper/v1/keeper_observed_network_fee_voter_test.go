package keeperv1

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

type KeeperObservedNetworkFeeVoterSuite struct{}

var _ = Suite(&KeeperObservedNetworkFeeVoterSuite{})

func (*KeeperObservedNetworkFeeVoterSuite) TestObservedNetworkFeeVoter(c *C) {
	ctx, k := setupKeeperForTest(c)
	voter := NewObservedNetworkFeeVoter(1024, common.ETHChain)
	k.SetObservedNetworkFeeVoter(ctx, voter)
	voter, err := k.GetObservedNetworkFeeVoter(ctx, 1024, voter.Chain, 1, 1)
	c.Assert(err, IsNil)
	c.Check(voter.ReportBlockHeight, Equals, int64(1024))
	c.Check(voter.Chain.Equals(common.ETHChain), Equals, true)
	c.Check(k.GetObservedNetworkFeeVoterIterator(ctx), NotNil)

	voter1, err1 := k.GetObservedNetworkFeeVoter(ctx, 1028, common.BTCChain, 1, 1)
	c.Check(err1, IsNil)
	c.Check(voter1.IsEmpty(), Equals, false)
}

func (*KeeperObservedNetworkFeeVoterSuite) TestLatestObservedNetworkFeeVoterPointer(c *C) {
	ctx, k := setupKeeperForTest(c)

	// absent: no record, no error
	_, found, err := k.GetLatestObservedNetworkFeeVoter(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, false)

	older := NewObservedNetworkFeeVoter(1024, common.BTCChain)
	older.FeeRate, older.TransactionSize = 10, 250
	signer := GetRandomBech32Addr()
	older.Sign(signer)
	newer := NewObservedNetworkFeeVoter(1030, common.BTCChain)
	newer.FeeRate, newer.TransactionSize = 12, 250
	k.SetObservedNetworkFeeVoter(ctx, older)
	k.SetObservedNetworkFeeVoter(ctx, newer)

	k.SetLatestObservedNetworkFeeVoterID(ctx, common.BTCChain, older.ID())
	got, found, err := k.GetLatestObservedNetworkFeeVoter(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, true)
	c.Assert(got.ReportBlockHeight, Equals, int64(1024))
	c.Assert(got.GetSigners(), DeepEquals, []cosmos.AccAddress{signer})

	// overwrite moves the pointer; it is per chain
	k.SetLatestObservedNetworkFeeVoterID(ctx, common.BTCChain, newer.ID())
	got, found, err = k.GetLatestObservedNetworkFeeVoter(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, true)
	c.Assert(got.ReportBlockHeight, Equals, int64(1030))
	_, found, err = k.GetLatestObservedNetworkFeeVoter(ctx, common.LTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, false)

	// a pointer to a voter that was never stored is not found
	k.SetLatestObservedNetworkFeeVoterID(ctx, common.LTCChain, "missing")
	_, found, err = k.GetLatestObservedNetworkFeeVoter(ctx, common.LTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, false)

	// an empty id removes the record
	k.SetLatestObservedNetworkFeeVoterID(ctx, common.BTCChain, "")
	_, found, err = k.GetLatestObservedNetworkFeeVoter(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, false)
}

func (*KeeperObservedNetworkFeeVoterSuite) TestChainDroppedHeight(c *C) {
	ctx, k := setupKeeperForTest(c)

	height, err := k.GetChainDroppedHeight(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(height, Equals, int64(0))

	k.SetChainDroppedHeight(ctx, common.BTCChain, 200)
	height, err = k.GetChainDroppedHeight(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(height, Equals, int64(200))

	// overwrite, and other chains are untouched
	k.SetChainDroppedHeight(ctx, common.BTCChain, 300)
	height, err = k.GetChainDroppedHeight(ctx, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(height, Equals, int64(300))
	height, err = k.GetChainDroppedHeight(ctx, common.LTCChain)
	c.Assert(err, IsNil)
	c.Assert(height, Equals, int64(0))
}

func (*KeeperObservedNetworkFeeVoterSuite) TestListActivationRecords(c *C) {
	ctx, k := setupKeeperForTest(c)

	heights, err := k.GetChainDroppedHeights(ctx)
	c.Assert(err, IsNil)
	c.Assert(heights, HasLen, 0)
	k.SetChainDroppedHeight(ctx, common.LTCChain, 300)
	k.SetChainDroppedHeight(ctx, common.BCHChain, 200)
	heights, err = k.GetChainDroppedHeights(ctx)
	c.Assert(err, IsNil)
	c.Assert(heights, HasLen, 2)
	c.Check(heights[0].Chain.Equals(common.BCHChain), Equals, true) // key order
	c.Check(heights[0].Height, Equals, int64(200))
	c.Check(heights[1].Chain.Equals(common.LTCChain), Equals, true)
	c.Check(heights[1].Height, Equals, int64(300))

	voters, err := k.GetLatestObservedNetworkFeeVoters(ctx)
	c.Assert(err, IsNil)
	c.Assert(voters, HasLen, 0)
	btc := NewObservedNetworkFeeVoter(1024, common.BTCChain)
	btc.FeeRate, btc.TransactionSize = 10, 250
	k.SetObservedNetworkFeeVoter(ctx, btc)
	k.SetLatestObservedNetworkFeeVoterID(ctx, common.BTCChain, btc.ID())
	k.SetLatestObservedNetworkFeeVoterID(ctx, common.LTCChain, "missing") // skipped
	voters, err = k.GetLatestObservedNetworkFeeVoters(ctx)
	c.Assert(err, IsNil)
	c.Assert(voters, HasLen, 1)
	c.Check(voters[0].ID(), Equals, btc.ID())
}
