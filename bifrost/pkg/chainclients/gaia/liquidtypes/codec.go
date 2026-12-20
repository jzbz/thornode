// Package liquidtypes vendors the Cosmos Hub x/liquid message types
// (gaia.liquid.v1beta1) so bifrost can DECODE Hub transactions that carry
// them. Bifrost never acts on these messages.
//
// liquid.pb.go and tx.pb.go are generated code copied unmodified from
// github.com/cosmos/gaia v29.1.0, x/liquid/types, except for the package
// clause. They are Apache-2.0 licensed; LICENSE in this directory is Gaia's
// license file from the same tag. The gaia module itself cannot be imported:
// it requires ibc-go v10 and a newer wasmd than this repository builds with.
// tx.pb.go is byte-identical from v24.0.0, where the module was introduced, to
// v29.1.0. The sha256 of the upstream files at v29.1.0, before the package
// clause is changed from types to liquidtypes:
//
//	bdea6275dfc3094ee56181a792fbcba4390ec2461172c667f745670b4c3c08a3  x/liquid/types/tx.pb.go
//	01efd9ba8932c2854b38cc4f3efd6c4e9075db55a68e7899175697bf0ca55171  x/liquid/types/liquid.pb.go
//
// To refresh after a Gaia release that changes proto/gaia/liquid/v1beta1,
// copy the two files and LICENSE again, update the tag and hashes here, and
// re-run this package's and the gaia chain client's tests.
package liquidtypes

import (
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterInterfaces registers the x/liquid messages with the interface
// registry. It mirrors gaia's x/liquid/types/codec.go without the legacy amino
// half, which a decode-only registry does not need.
func RegisterInterfaces(registry codectypes.InterfaceRegistry) {
	registry.RegisterImplementations(
		(*sdk.Msg)(nil),
		&MsgUpdateParams{},
		&MsgTokenizeShares{},
		&MsgRedeemTokensForShares{},
		&MsgTransferTokenizeShareRecord{},
		&MsgDisableTokenizeShares{},
		&MsgEnableTokenizeShares{},
		&MsgWithdrawTokenizeShareRecordReward{},
		&MsgWithdrawAllTokenizeShareRecordReward{},
	)

	msgservice.RegisterMsgServiceDesc(registry, &_Msg_serviceDesc)
}
