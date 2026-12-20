package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	corestoretypes "cosmossdk.io/core/store"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"

	storetypes "cosmossdk.io/store/types"

	"gitlab.com/thorchain/thornode/v3/common/wasmgas"
	thorlog "gitlab.com/thorchain/thornode/v3/log"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

// HandlerOptions extend the SDK's AnteHandler options
type HandlerOptions struct {
	ante.HandlerOptions

	NodeConfig *wasmtypes.NodeConfig
	WasmKeeper *wasmkeeper.Keeper

	TXCounterStoreService corestoretypes.KVStoreService

	BypassMinFeeMsgTypes []string

	THORChainKeeper keeper.Keeper
}

// NewAnteHandler constructor
func NewAnteHandler(options HandlerOptions) (sdk.AnteHandler, error) {
	if options.AccountKeeper == nil {
		return nil, errors.New("account keeper is required for ante builder")
	}
	if options.BankKeeper == nil {
		return nil, errors.New("bank keeper is required for ante builder")
	}
	if options.SignModeHandler == nil {
		return nil, errors.New("sign mode handler is required for ante builder")
	}
	if options.NodeConfig == nil {
		return nil, errors.New("wasm config is required for ante builder")
	}
	if options.WasmKeeper == nil {
		return nil, errors.New("wasm keeper is required for ante builder")
	}
	if options.THORChainKeeper == nil {
		return nil, errors.New("thorchain keeper is required for ante builder")
	}
	if options.TXCounterStoreService == nil {
		return nil, errors.New("wasm store service is required for ante builder")
	}

	return sdk.ChainAnteDecorators(anteDecorators(options)...), nil
}

// anteDecorators builds the ordered ante chain. The order is load-bearing: in
// particular wasmgas.MeterDecorator MUST sit immediately after
// wasmkeeper.NewLimitSimulationGasDecorator, so it wraps the gas meter the
// simulation decorator finally selected and every Wasm call in the tx shares
// one budget in both simulation and delivery. app/ante_test.go pins this.
func anteDecorators(options HandlerOptions) []sdk.AnteDecorator {
	return []sdk.AnteDecorator{
		// before the injected tx bypass so those txs are captured too; the
		// returned ctx is what baseapp runs the messages with
		blockLogDecorator{},

		// must precede everything below to ensure that injected txs bypass the remaining ante handlers, as they do not have gas.
		ebifrost.NewInjectedTxDecorator(),

		ante.NewSetUpContextDecorator(), // outermost AnteDecorator. SetUpContext must be called first

		// replace gas meter immediately after setting up ctx
		thorchain.NewGasDecorator(options.THORChainKeeper),

		wasmkeeper.NewLimitSimulationGasDecorator(options.NodeConfig.SimulationGasLimit), // after setup context to enforce limits early
		// after simulation meter selection, so every Wasm call in the tx, simulated
		// or delivered, activates one shared WasmMaxGasPerTx/WasmMaxGasPerBlock cap
		wasmgas.MeterDecorator{},
		wasmkeeper.NewCountTXDecorator(options.TXCounterStoreService),
		wasmkeeper.NewGasRegisterDecorator(options.WasmKeeper.GetGasRegister()),

		ante.NewExtensionOptionsDecorator(options.ExtensionOptionChecker),
		ante.NewValidateBasicDecorator(),
		ante.NewTxTimeoutHeightDecorator(),
		ante.NewValidateMemoDecorator(options.AccountKeeper),
		ante.NewConsumeGasForTxSizeDecorator(options.AccountKeeper),
		thorchain.NewWasmExecuteAnteDecorator(options.THORChainKeeper, options.AccountKeeper, options.BankKeeper),

		// run thorchain-specific msg antes
		thorchain.NewAnteDecorator(options.THORChainKeeper),

		ante.NewSetPubKeyDecorator(options.AccountKeeper), // SetPubKeyDecorator must be called before all signature verification decorators
		ethJSONNumberDecorator{accountKeeper: options.AccountKeeper},
		ante.NewValidateSigCountDecorator(options.AccountKeeper),
		ante.NewSigGasConsumeDecorator(options.AccountKeeper, options.SigGasConsumer),
		ante.NewSigVerificationDecorator(options.AccountKeeper, options.SignModeHandler),
		ante.NewIncrementSequenceDecorator(options.AccountKeeper),
	}
}

func SigGasConsumer(
	meter storetypes.GasMeter, sig signing.SignatureV2, params authtypes.Params,
) error {
	pubkey := sig.PubKey
	switch pubkey.(type) {
	case *ethsecp256k1.PubKey:
		// Ethereum keys
		meter.ConsumeGas(params.SigVerifyCostSecp256k1, "ante verify: eth_secp256k1")
		return nil
	default:
		return ante.DefaultSigVerificationGasConsumer(meter, sig, params)
	}
}

// ethJSONNumberDecorator rejects transactions signed by an Ethereum key when a
// contract message holds a number whose text the signed form would rewrite.
// Amino JSON and EIP-712 sign the msg after a float64 round trip, so
// 18446744073709551615 is signed as 18446744073709552000 while the contract
// receives the original bytes. Must run after SetPubKeyDecorator.
type ethJSONNumberDecorator struct {
	accountKeeper ante.AccountKeeper
}

func (d ethJSONNumberDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	var contractMsgs [][]byte
	for _, msg := range tx.GetMsgs() {
		switch m := msg.(type) {
		case *wasmtypes.MsgExecuteContract:
			contractMsgs = append(contractMsgs, m.Msg)
		case *wasmtypes.MsgInstantiateContract:
			contractMsgs = append(contractMsgs, m.Msg)
		case *wasmtypes.MsgInstantiateContract2:
			contractMsgs = append(contractMsgs, m.Msg)
		case *wasmtypes.MsgMigrateContract:
			contractMsgs = append(contractMsgs, m.Msg)
		case *wasmtypes.MsgSudoContract:
			contractMsgs = append(contractMsgs, m.Msg)
		}
	}
	if len(contractMsgs) == 0 {
		return next(ctx, tx, simulate)
	}
	ethSigner, err := d.hasEthSigner(ctx, tx)
	if err != nil {
		return ctx, err
	}
	if !ethSigner {
		return next(ctx, tx, simulate)
	}
	for _, raw := range contractMsgs {
		if err := checkSignedJSONNumbers(raw); err != nil {
			return ctx, sdkerrors.ErrInvalidRequest.Wrap(err.Error())
		}
	}
	return next(ctx, tx, simulate)
}

func (d ethJSONNumberDecorator) hasEthSigner(ctx sdk.Context, tx sdk.Tx) (bool, error) {
	sigTx, ok := tx.(authsigning.SigVerifiableTx)
	if !ok {
		return false, sdkerrors.ErrTxDecode.Wrap("invalid transaction type")
	}
	signers, err := sigTx.GetSigners()
	if err != nil {
		return false, err
	}
	for _, signer := range signers {
		if acc := d.accountKeeper.GetAccount(ctx, signer); acc != nil {
			if _, ok := acc.GetPubKey().(*ethsecp256k1.PubKey); ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// checkSignedJSONNumbers returns an error if any number in raw changes text
// when decoded to float64 and re-encoded, as the sign-doc normalization does.
func checkSignedJSONNumbers(raw []byte) error {
	if !json.Valid(raw) {
		return errors.New("invalid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil // raw is valid, so only EOF is left
		}
		n, ok := tok.(json.Number)
		if !ok {
			continue
		}
		f, err := n.Float64()
		if err != nil {
			return fmt.Errorf("number %s is not representable when signed with an Ethereum key", n)
		}
		normalized, _ := json.Marshal(f) // f is finite, so Marshal cannot fail
		if string(normalized) != n.String() {
			return fmt.Errorf("number %s is signed as %s with an Ethereum key; use a string or the normalized form", n, normalized)
		}
	}
}

// blockLogDecorator installs node-local block log capture on the tx context
// logger in finalize mode. See log.CaptureContext.
type blockLogDecorator struct{}

func (blockLogDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	return next(thorlog.CaptureContext(ctx), tx, simulate)
}
