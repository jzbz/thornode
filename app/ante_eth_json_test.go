package app

import (
	"bytes"
	"testing"

	"cosmossdk.io/log"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/cosmos/evm/ethereum/eip712"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestCheckSignedJSONNumbers(t *testing.T) {
	for _, ok := range []string{
		`{}`, `{"n":0}`, `{"n":-1}`, `{"n":1.5}`, `{"n":9007199254740992}`,
		`{"n":"18446744073709551615"}`, `{"a":[1,{"b":2}],"c":null}`, ` { "n" : 10 } `,
	} {
		require.NoError(t, checkSignedJSONNumbers([]byte(ok)), ok)
	}
	for _, bad := range []string{
		`{"n":18446744073709551615}`, `{"n":9007199254740993}`, `{"n":1.0000000000000000001}`,
		`{"n":1.0}`, `{"n":1e3}`, `{"n":1e400}`, `{"a":[{"b":18446744073709551614}]}`, `{"n":`,
	} {
		require.Error(t, checkSignedJSONNumbers([]byte(bad)), bad)
	}
}

// TestEthJSONNumberDecoratorAppVerifier signs Wasm messages with the app's own
// sign mode handler and verifies them with the SDK signature decorator, in
// both Amino JSON and DIRECT modes. An EIP-712 signature over a msg whose
// number the sign doc rounds is valid, so the decorator must reject it.
func TestEthJSONNumberDecoratorAppVerifier(t *testing.T) {
	app := NewChainApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, simtestutil.EmptyAppOptions{}, []wasmkeeper.Option{})
	ctx := app.NewUncachedContext(false, cmtproto.Header{ChainID: "thorchain", Height: 1})
	handler := app.TxConfig().SignModeHandler()
	ak := app.AccountKeeper

	verify := func(check bool) sdk.AnteHandler {
		decorators := []sdk.AnteDecorator{ante.NewSetPubKeyDecorator(ak)}
		if check {
			decorators = append(decorators, ethJSONNumberDecorator{accountKeeper: ak})
		}
		decorators = append(decorators, ante.NewSigVerificationDecorator(ak, handler))
		return sdk.ChainAnteDecorators(decorators...)
	}

	ethPriv, err := ethsecp256k1.GenerateKey()
	require.NoError(t, err)
	ethECDSA, err := ethPriv.ToECDSA()
	require.NoError(t, err)
	ethSign := func(signBytes []byte) []byte {
		typed, err := eip712.GetEIP712BytesForMsg(signBytes)
		require.NoError(t, err)
		sig, err := crypto.Sign(crypto.Keccak256(typed), ethECDSA)
		require.NoError(t, err)
		return sig
	}
	cosmosPriv := secp256k1.GenPrivKey()
	cosmosSign := func(signBytes []byte) []byte {
		sig, err := cosmosPriv.Sign(signBytes)
		require.NoError(t, err)
		return sig
	}

	contract := sdk.AccAddress(bytes.Repeat([]byte{1}, 20)).String()
	buildTx := func(pub cryptotypes.PubKey, sign func([]byte) []byte, mode signing.SignMode, msg string) sdk.Tx {
		addr := sdk.AccAddress(pub.Address())
		acc := ak.GetAccount(ctx, addr)
		if acc == nil {
			acc = ak.NewAccountWithAddress(ctx, addr)
			ak.SetAccount(ctx, acc)
		}
		builder := app.TxConfig().NewTxBuilder()
		require.NoError(t, builder.SetMsgs(&wasmtypes.MsgExecuteContract{
			Sender: addr.String(), Contract: contract, Msg: wasmtypes.RawContractMessage(msg),
		}))
		builder.SetGasLimit(200000)
		sigData := &signing.SingleSignatureData{SignMode: mode}
		sig := signing.SignatureV2{PubKey: pub, Data: sigData, Sequence: acc.GetSequence()}
		require.NoError(t, builder.SetSignatures(sig))
		signBytes, err := authsigning.GetSignBytesAdapter(ctx, handler, mode, authsigning.SignerData{
			Address: addr.String(), ChainID: ctx.ChainID(), AccountNumber: acc.GetAccountNumber(),
			Sequence: acc.GetSequence(), PubKey: pub,
		}, builder.GetTx())
		require.NoError(t, err)
		sigData.Signature = sign(signBytes)
		require.NoError(t, builder.SetSignatures(sig))
		return builder.GetTx()
	}

	const lossy = `{"n":18446744073709551615}`
	const wantErr = "18446744073709551615 is signed as 18446744073709552000"
	ctx = ctx.WithIsCheckTx(true)
	for _, mode := range []signing.SignMode{signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON, signing.SignMode_SIGN_MODE_DIRECT} {
		t.Run(mode.String(), func(t *testing.T) {
			eth := ethPriv.PubKey()

			_, err := verify(true)(ctx, buildTx(eth, ethSign, mode, `{"n":10}`), false)
			require.NoError(t, err)

			// The EIP-712 signature over the rounded sign doc verifies...
			_, err = verify(false)(ctx, buildTx(eth, ethSign, mode, lossy), false)
			require.NoError(t, err)

			// ...so the app rejects it before signature verification.
			_, err = verify(true)(ctx, buildTx(eth, ethSign, mode, lossy), false)
			require.ErrorContains(t, err, wantErr)

			// The decorator is wired into the app's ante handler.
			_, err = app.AnteHandler()(ctx, buildTx(eth, ethSign, mode, lossy), false)
			require.ErrorContains(t, err, wantErr)

			// Cosmos keys are left to the separate Amino JSON fix.
			_, err = verify(true)(ctx, buildTx(cosmosPriv.PubKey(), cosmosSign, mode, lossy), false)
			require.NoError(t, err)
		})
	}
}
