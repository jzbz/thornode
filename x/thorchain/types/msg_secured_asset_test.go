package types

import (
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	. "gopkg.in/check.v1"
)

type MsgSecuredAssetSuite struct{}

var _ = Suite(&MsgSecuredAssetSuite{})

func (MsgSecuredAssetSuite) TestDeposit(c *C) {
	asset := common.ETHAsset
	amt := cosmos.NewUint(100)
	signer := GetRandomBech32Addr()
	dummyTx := common.Tx{ID: "test"}

	m := NewMsgSecuredAssetDeposit(asset, amt, signer, signer, dummyTx)
	EnsureMsgBasicCorrect(m, c)

	m = NewMsgSecuredAssetDeposit(common.EmptyAsset, amt, signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgSecuredAssetDeposit(common.RuneAsset(), amt, signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgSecuredAssetDeposit(asset, cosmos.ZeroUint(), signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)
}

func (MsgSecuredAssetSuite) TestWithdraw(c *C) {
	asset := common.ETHAsset.GetSecuredAsset()
	amt := cosmos.NewUint(100)
	ethAddr := GetRandomETHAddress()
	signer := GetRandomBech32Addr()
	dummyTx := common.Tx{ID: "test"}

	m := NewMsgSecuredAssetWithdraw(asset, amt, ethAddr, signer, dummyTx)
	EnsureMsgBasicCorrect(m, c)

	m = NewMsgSecuredAssetWithdraw(common.EmptyAsset, amt, ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgSecuredAssetWithdraw(common.RuneAsset(), amt, ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgSecuredAssetWithdraw(asset, cosmos.ZeroUint(), ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgSecuredAssetWithdraw(asset, cosmos.ZeroUint(), GetRandomTHORAddress(), signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	// A BTC or LTC address that passes IsChain but that the UTXO signer cannot
	// pay is rejected.
	for _, tc := range []struct {
		asset   common.Asset
		addr    common.Address
		payable bool
	}{
		{common.BTCAsset.GetSecuredAsset(), "bc1qrsqsdv43tvudk96d84prp78qlpdfu5w7ung3jx", true},
		{common.BTCAsset.GetSecuredAsset(), "bc1rsqsdv43tvudk96d84prp78qlpdfu5w7z2fz83", false},
		{common.LTCAsset.GetSecuredAsset(), "ltc1zqyyq79says4nyw2qga892hrrdfchslux3k2fhg4fkzmma3wv60dqhu8g00", false},
	} {
		c.Assert(tc.addr.IsChain(tc.asset.GetLayer1Asset().GetChain()), Equals, true, Commentf("%s", tc.addr))
		err := NewMsgSecuredAssetWithdraw(tc.asset, amt, tc.addr, signer, dummyTx).ValidateBasic()
		if tc.payable {
			c.Check(err, IsNil, Commentf("%s", tc.addr))
		} else {
			c.Check(err, ErrorMatches, ".*cannot be paid.*", Commentf("%s", tc.addr))
		}
	}
}
