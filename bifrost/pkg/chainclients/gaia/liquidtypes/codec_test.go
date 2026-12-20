package liquidtypes

import (
	"reflect"
	"testing"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// TestRegisterInterfacesResolvesEveryMsg checks the registration the gaia
// scanner's decode registry relies on: after RegisterInterfaces, each x/liquid
// message resolves from the type URL Gaia puts on the wire to the concrete type
// vendored here, a packed message unpacks through the registry as an sdk.Msg,
// and the registry holds no other message.
func TestRegisterInterfacesResolvesEveryMsg(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	sdk.RegisterInterfaces(registry) // names sdk.Msg, so ListImplementations can find it
	RegisterInterfaces(registry)

	want := map[string]sdk.Msg{
		"/gaia.liquid.v1beta1.MsgUpdateParams":                         &MsgUpdateParams{},
		"/gaia.liquid.v1beta1.MsgTokenizeShares":                       &MsgTokenizeShares{},
		"/gaia.liquid.v1beta1.MsgRedeemTokensForShares":                &MsgRedeemTokensForShares{},
		"/gaia.liquid.v1beta1.MsgTransferTokenizeShareRecord":          &MsgTransferTokenizeShareRecord{},
		"/gaia.liquid.v1beta1.MsgDisableTokenizeShares":                &MsgDisableTokenizeShares{},
		"/gaia.liquid.v1beta1.MsgEnableTokenizeShares":                 &MsgEnableTokenizeShares{},
		"/gaia.liquid.v1beta1.MsgWithdrawTokenizeShareRecordReward":    &MsgWithdrawTokenizeShareRecordReward{},
		"/gaia.liquid.v1beta1.MsgWithdrawAllTokenizeShareRecordReward": &MsgWithdrawAllTokenizeShareRecordReward{},
	}

	impls := registry.ListImplementations(sdk.MsgInterfaceProtoName)
	if len(impls) != len(want) {
		t.Fatalf("registered %d sdk.Msg implementations, want %d: %v", len(impls), len(want), impls)
	}
	for _, url := range impls {
		if _, ok := want[url]; !ok {
			t.Errorf("unexpected sdk.Msg implementation %s", url)
		}
	}

	for url, msg := range want {
		if got := sdk.MsgTypeURL(msg); got != url {
			t.Errorf("%T has type URL %s, want %s", msg, got, url)
		}

		resolved, err := registry.Resolve(url)
		if err != nil {
			t.Errorf("resolve %s: %v", url, err)
			continue
		}
		if reflect.TypeOf(resolved) != reflect.TypeOf(msg) {
			t.Errorf("%s resolved to %T, want %T", url, resolved, msg)
		}

		packed, err := codectypes.NewAnyWithValue(msg)
		if err != nil {
			t.Errorf("pack %T: %v", msg, err)
			continue
		}
		// NewAnyWithValue caches msg in the Any, and UnpackAny would return that
		// cached value without consulting the registry. Unpack the wire form only.
		wire := &codectypes.Any{TypeUrl: packed.TypeUrl, Value: packed.Value}
		var unpacked sdk.Msg
		err = registry.UnpackAny(wire, &unpacked)
		if err != nil {
			t.Errorf("unpack %s: %v", url, err)
			continue
		}
		if reflect.TypeOf(unpacked) != reflect.TypeOf(msg) {
			t.Errorf("%s unpacked to %T, want %T", url, unpacked, msg)
		}
	}
}
