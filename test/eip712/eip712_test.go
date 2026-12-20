package eip712_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"cosmossdk.io/math"
	txsigning "cosmossdk.io/x/tx/signing"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	evmcodec "github.com/cosmos/evm/encoding/codec"
	"github.com/cosmos/evm/ethereum/eip712"
	"github.com/cosmos/gogoproto/proto"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise the same codec registration, typed-data conversion and public-key
// verification used by the app and EIP-712 query. In particular, verification
// must reconstruct the typed data from the original sign document.
func TestEIP712Signing(t *testing.T) {
	amino := codec.NewLegacyAmino()
	registry, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
		ProtoFiles: proto.HybridResolver,
		SigningOptions: txsigning.Options{
			AddressCodec:          address.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
			ValidatorAddressCodec: address.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		},
	})
	require.NoError(t, err)
	evmcodec.RegisterLegacyAminoCodec(amino)
	evmcodec.RegisterInterfaces(registry)
	wasmtypes.RegisterLegacyAminoCodec(amino)
	wasmtypes.RegisterInterfaces(registry)
	banktypes.RegisterLegacyAminoCodec(amino)
	banktypes.RegisterInterfaces(registry)
	authz.RegisterLegacyAminoCodec(amino)
	authz.RegisterInterfaces(registry)
	eip712.SetEncodingConfig(amino, registry, 1)

	key, err := ethsecp256k1.GenerateKey()
	require.NoError(t, err)
	privateKey, err := key.ToECDSA()
	require.NoError(t, err)
	sender := sdk.AccAddress(key.PubKey().Address())
	contract := sdk.AccAddress(bytes.Repeat([]byte{1}, 20)).String()
	execute := &wasmtypes.MsgExecuteContract{
		Sender: sender.String(), Contract: contract,
		Msg:   wasmtypes.RawContractMessage(`{"transfer":{"amount":"10","recipient":"recipient"}}`),
		Funds: sdk.NewCoins(),
	}
	nested := authz.NewMsgExec(sender, []sdk.Msg{execute})

	for _, tc := range []struct {
		name       string
		msg        sdk.Msg
		opaquePath string
	}{
		{"bank send", banktypes.NewMsgSend(sender, sender, sdk.NewCoins(sdk.NewCoin("rune", math.NewInt(10)))), ""},
		{"wasm execute", execute, "msg0.value.msg"},
		{"nested wasm execute", &nested, "msg0.value.msgs.0.value.msg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := tx.NewAuxTxBuilder()
			builder.SetAddress(sender.String())
			require.NoError(t, builder.SetPubKey(key.PubKey()))
			builder.SetAccountNumber(123)
			builder.SetSequence(456)
			builder.SetChainID("thorchain")
			require.NoError(t, builder.SetSignMode(signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON))
			require.NoError(t, builder.SetMsgs(tc.msg))
			signBytes, err := builder.GetSignBytes()
			require.NoError(t, err)
			typedData, err := eip712.GetEIP712TypedDataForMsg(signBytes)
			require.NoError(t, err)
			if tc.opaquePath != "" {
				message, marshalErr := json.Marshal(typedData.Message)
				require.NoError(t, marshalErr)
				opaque := gjson.GetBytes(message, tc.opaquePath)
				require.Equal(t, gjson.String, opaque.Type)
				require.JSONEq(t, string(execute.Msg), opaque.Str)
			}
			digest, rawData, err := apitypes.TypedDataAndHash(typedData)
			require.NoError(t, err)
			encoded, err := eip712.GetEIP712BytesForMsg(signBytes)
			require.NoError(t, err)
			require.Equal(t, []byte(rawData), encoded)
			signature, err := crypto.Sign(digest, privateKey)
			require.NoError(t, err)
			require.True(t, key.PubKey().VerifySignature(signBytes, signature))

			tampered := bytes.Replace(signBytes, []byte(`"amount":"10"`), []byte(`"amount":"11"`), 1)
			require.NotEqual(t, signBytes, tampered)
			require.False(t, key.PubKey().VerifySignature(tampered, signature))
		})
	}
}
