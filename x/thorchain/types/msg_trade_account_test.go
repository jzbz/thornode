package types

import (
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	. "gopkg.in/check.v1"
)

type MsgTradeAccountSuite struct{}

var _ = Suite(&MsgTradeAccountSuite{})

func (MsgTradeAccountSuite) TestDeposit(c *C) {
	asset := common.ETHAsset
	amt := cosmos.NewUint(100)
	signer := GetRandomBech32Addr()
	dummyTx := common.Tx{ID: "test"}

	m := NewMsgTradeAccountDeposit(asset, amt, signer, signer, dummyTx)
	EnsureMsgBasicCorrect(m, c)

	m = NewMsgTradeAccountDeposit(common.EmptyAsset, amt, signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgTradeAccountDeposit(common.RuneAsset(), amt, signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgTradeAccountDeposit(asset, cosmos.ZeroUint(), signer, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)
}

func (MsgTradeAccountSuite) TestWithdrawal(c *C) {
	asset := common.ETHAsset.GetTradeAsset()
	amt := cosmos.NewUint(100)
	ethAddr := GetRandomETHAddress()
	signer := GetRandomBech32Addr()
	dummyTx := common.Tx{ID: "test"}

	m := NewMsgTradeAccountWithdrawal(asset, amt, ethAddr, signer, dummyTx)
	EnsureMsgBasicCorrect(m, c)

	m = NewMsgTradeAccountWithdrawal(common.EmptyAsset, amt, ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgTradeAccountWithdrawal(common.RuneAsset(), amt, ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgTradeAccountWithdrawal(asset, cosmos.ZeroUint(), ethAddr, signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	m = NewMsgTradeAccountWithdrawal(asset, cosmos.ZeroUint(), GetRandomTHORAddress(), signer, dummyTx)
	c.Check(m.ValidateBasic(), NotNil)

	// A BTC or LTC address that passes IsChain but that the UTXO signer cannot
	// pay is rejected.
	for _, tc := range []struct {
		asset   common.Asset
		addr    common.Address
		payable bool
	}{
		{common.BTCAsset.GetTradeAsset(), "bc1qrsqsdv43tvudk96d84prp78qlpdfu5w7ung3jx", true},
		{common.BTCAsset.GetTradeAsset(), "bc1rsqsdv43tvudk96d84prp78qlpdfu5w7z2fz83", false},
		{common.LTCAsset.GetTradeAsset(), "ltc1zqyyq79says4nyw2qga892hrrdfchslux3k2fhg4fkzmma3wv60dqhu8g00", false},
	} {
		c.Assert(tc.addr.IsChain(tc.asset.GetLayer1Asset().GetChain()), Equals, true, Commentf("%s", tc.addr))
		err := NewMsgTradeAccountWithdrawal(tc.asset, amt, tc.addr, signer, dummyTx).ValidateBasic()
		if tc.payable {
			c.Check(err, IsNil, Commentf("%s", tc.addr))
		} else {
			c.Check(err, ErrorMatches, ".*cannot be paid.*", Commentf("%s", tc.addr))
		}
	}
}
