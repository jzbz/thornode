package keeper

import (
	"fmt"

	storetypes "cosmossdk.io/core/store"
	"cosmossdk.io/log"
	sdkstore "cosmossdk.io/store/types"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"gitlab.com/thorchain/thornode/v3/common/wasmgas"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/scheduler/types"
)

type (
	Keeper struct {
		cdc          codec.Codec
		storeService storetypes.KVStoreService
		wasmKeeper   types.WasmKeeper
		gasConfig    types.WasmGasConfigKeeper

		authority string
	}
)

func NewKeeper(
	cdc codec.Codec,
	storeService storetypes.KVStoreService,
	wasmKeeper types.WasmKeeper,
	gasConfig types.WasmGasConfigKeeper,
	authority string,
) Keeper {
	return Keeper{
		cdc:          cdc,
		storeService: storeService,
		wasmKeeper:   wasmKeeper,
		gasConfig:    gasConfig,
		authority:    authority,
	}
}

func (k Keeper) Logger(ctx sdk.Context) log.Logger {
	return ctx.Logger().With("module", "x/"+types.ModuleName)
}

func (k Keeper) ExecuteSchedule(ctx sdk.Context) error {
	schedule, err := k.GetSchedule(ctx, uint64(ctx.BlockHeight()))
	if err != nil {
		// Data-dependent store/decode failure must not halt the chain. Skip this
		// height; block height only increases, so it will not be revisited.
		k.Logger(ctx).Error(
			"failed to read schedule, skipping height",
			"height", ctx.BlockHeight(),
			"error", err,
		)
		return nil
	}
	for _, msg := range schedule.Msgs {
		// Already validated in msg server
		sender, _ := sdk.AccAddressFromBech32(msg.Sender)
		execCtx, commit := ctx.CacheContext()
		// EndBlock runs under an infinite gas meter; bound each scheduled
		// execution with a finite SDK meter so a single contract cannot exhaust
		// the block-time budget. When WasmMaxGasPerTx is active, EnterScope below
		// wraps this meter in a *wasmgas.Meter that applies the per-transaction
		// cap on top of the MaxScheduleExecGas hard bound; when it is not active
		// the raw meter still enforces MaxScheduleExecGas.
		execCtx = execCtx.WithGasMeter(sdkstore.NewGasMeter(types.MaxScheduleExecGas))
		// Scheduled callbacks are exempt from the aggregate WasmMaxGasPerBlock
		// cap: the scheduler already bounds a height to MaxMsgsPerHeight callbacks,
		// each capped at MaxScheduleExecGas, so callbacks are not counted against
		// the block budget at all (they do not charge the block meter). Marking the
		// context carries the exemption through the callback's whole call tree,
		// including a nested WasmMsg::Execute that re-enters the per-boundary cap
		// check under a fresh meter. Only WasmMaxGasPerTx applies, per callback.
		execCtx = wasmgas.WithScheduledCallback(execCtx)
		if k.gasConfig != nil {
			// Each callback runs in its own cache context with a single-use meter,
			// so the whole execution stays inside the scope; the closer is unneeded
			// because the meter is discarded after the callback. Pass 0 for the
			// block cap (exempt) at this top-level boundary.
			execCtx, _ = wasmgas.EnterScope(
				execCtx,
				k.gasConfig.GetConfigInt64(ctx, constants.WasmMaxGasPerTx),
				0,
			)
		}
		execCtx.EventManager().EmitEvent(sdk.NewEvent(
			types.EventExecuteStart,
			sdk.NewAttribute(types.AttributeSender, msg.Sender),
			sdk.NewAttribute(types.AttributeMsg, string(msg.Msg)),
		))
		func() {
			defer func() {
				if r := recover(); r != nil {
					k.Logger(ctx).Error(
						"panic in scheduled contract execution",
						"sender", msg.Sender,
						"error", fmt.Sprintf("%v", r),
					)
				}
			}()
			_, execErr := k.wasmKeeper.Execute(
				execCtx,
				sender,
				authtypes.NewModuleAddress(types.ModuleName),
				msg.Msg,
				sdk.Coins{},
			)
			if execErr != nil {
				k.Logger(ctx).Error(
					"failed to execute scheduled contract",
					"sender", msg.Sender,
					"msg", string(msg.Msg),
					"error", execErr,
				)
				return
			}
			execCtx.EventManager().EmitEvent(sdk.NewEvent(
				types.EventExecuteEnd,
			))

			commit()
		}()
	}
	err = k.RemoveSchedule(ctx, schedule.Height)
	if err != nil {
		// Non-fatal: a data-dependent removal failure leaves a stale entry at a
		// past height (never revisited) but must not halt the chain.
		k.Logger(ctx).Error(
			"failed to remove schedule",
			"height", schedule.Height,
			"error", err,
		)
		return nil
	}
	return nil
}
