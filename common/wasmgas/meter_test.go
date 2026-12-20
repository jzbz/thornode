package wasmgas

import (
	"context"
	"math"
	"testing"

	storetypes "cosmossdk.io/store/types"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

func testContext() sdk.Context {
	return sdk.Context{}.
		WithGasMeter(NewMeter(storetypes.NewInfiniteGasMeter())).
		WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
}

func TestMeterInactiveIsUnbounded(t *testing.T) {
	ctx, done := EnterScope(testContext(), 0, 0)
	defer done()
	require.NotPanics(t, func() {
		ctx.GasMeter().ConsumeGas(1_000_000, "inactive")
	})
	require.Equal(t, uint64(1_000_000), ctx.GasMeter().GasConsumed())
}

// A nested Wasm call must not reset the shared transaction budget.
func TestScopeCapsWholeTransactionOnce(t *testing.T) {
	ctx, done := EnterScope(testContext(), 100, 0)
	defer done()

	ctx.GasMeter().ConsumeGas(60, "first wasm call")
	_, nestedDone := EnterScope(ctx, 100, 0) // nested call shares the budget
	defer nestedDone()
	ctx.GasMeter().ConsumeGas(40, "nested wasm call")

	require.Equal(t, uint64(100), ctx.GasMeter().GasConsumed())
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "over cap"}, func() {
		ctx.GasMeter().ConsumeGas(1, "over cap")
	})
}

func TestScopeUsesSharedBlockBudget(t *testing.T) {
	ctx := testContext()
	ctx.BlockGasMeter().ConsumeGas(120, "previous transactions")
	ctx, done := EnterScope(ctx, 100, 150)
	defer done()

	require.Equal(t, uint64(30), ctx.GasMeter().Limit())
	ctx.GasMeter().ConsumeGas(30, "remaining block budget")
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "block cap"}, func() {
		ctx.GasMeter().ConsumeGas(1, "block cap")
	})
}

// F3: an exhausted block budget must give Wasm zero remaining allowance without
// erasing gas already consumed before activation. Once the scope closes, the
// amount BaseApp charges to the SDK block meter reflects the real spend.
func TestExhaustedBlockBudgetPreservesPreActivationCharge(t *testing.T) {
	ctx := testContext()
	ctx.GasMeter().ConsumeGas(25, "ante and earlier messages")
	ctx.BlockGasMeter().ConsumeGas(200, "block already full for wasm")

	func() {
		scopeCtx, done := EnterScope(ctx, 100, 150) // block budget 150 already exceeded
		defer done()
		// Wasm gets zero remaining allowance.
		require.Equal(t, uint64(0), scopeCtx.GasMeter().GasRemaining())
		require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "wasm start"}, func() {
			scopeCtx.GasMeter().ConsumeGas(1, "wasm start")
		})
	}()

	// After the scope closes, the charge BaseApp commits is the true spend
	// (at least the pre-activation work), not a clamped-to-zero value.
	require.GreaterOrEqual(t, ctx.GasMeter().GasConsumedToLimit(), uint64(25))
}

// F4: once a Wasm scope closes, a later native message runs against the parent
// meter and is not bounded by WasmMaxGasPerTx. The outcome must not depend on
// message order.
func TestNativeMessageAfterWasmNotCapped(t *testing.T) {
	ctx := testContext()

	func() {
		scopeCtx, done := EnterScope(ctx, 100, 0)
		defer done()
		scopeCtx.GasMeter().ConsumeGas(100, "wasm call to the cap")
	}()

	// A native message after the Wasm call keeps spending past the Wasm per-tx
	// cap without going out of gas.
	require.NotPanics(t, func() {
		ctx.GasMeter().ConsumeGas(1_000, "native MsgSend store reads")
	})
	require.Equal(t, uint64(1_100), ctx.GasMeter().GasConsumed())

	// Putting the native message first must produce the same result: it is never
	// counted against the Wasm allowance.
	other := testContext()
	other.GasMeter().ConsumeGas(1_000, "native MsgSend first")
	func() {
		scopeCtx, done := EnterScope(other, 100, 0)
		defer done()
		require.NotPanics(t, func() {
			scopeCtx.GasMeter().ConsumeGas(100, "wasm call to the cap")
		})
	}()
	require.Equal(t, uint64(1_100), other.GasMeter().GasConsumed())
}

// Successive top-level Wasm calls share one allowance even across the native
// messages between them.
func TestSuccessiveWasmCallsShareBudgetAcrossNativeMessages(t *testing.T) {
	ctx := testContext()

	func() {
		scopeCtx, done := EnterScope(ctx, 100, 0)
		defer done()
		scopeCtx.GasMeter().ConsumeGas(60, "first wasm call")
	}()

	ctx.GasMeter().ConsumeGas(500, "native message between wasm calls")

	scopeCtx, done := EnterScope(ctx, 100, 0)
	defer done()
	scopeCtx.GasMeter().ConsumeGas(40, "second wasm call reaches shared cap")
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "over shared cap"}, func() {
		scopeCtx.GasMeter().ConsumeGas(1, "over shared cap")
	})
}

// Disabling the limit Mimir mid-transaction must not uncap the transaction's
// remaining Wasm work: once a scope froze the budget, later Wasm calls keep
// enforcing it even though EnterScope is now called with disabled (0) limits.
func TestDisablingLimitMidTransactionKeepsCapFrozen(t *testing.T) {
	ctx := testContext()

	func() {
		scopeCtx, done := EnterScope(ctx, 100, 0) // first Wasm call freezes cap at 100
		defer done()
		scopeCtx.GasMeter().ConsumeGas(100, "first wasm call")
	}()

	// A later Wasm call after an intervening MsgMimir that set the cap to 0.
	scopeCtx, done := EnterScope(ctx, 0, 0)
	defer done()
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "after disable"}, func() {
		scopeCtx.GasMeter().ConsumeGas(1, "after disable")
	})
}

// Enabling the limit Mimir mid-transaction takes effect for subsequent Wasm
// calls: a first uncapped Wasm call must not freeze a "no limit" budget.
func TestEnablingLimitMidTransactionTakesEffect(t *testing.T) {
	ctx := testContext()

	func() {
		scopeCtx, done := EnterScope(ctx, 0, 0) // first Wasm call, limits disabled
		defer done()
		require.NotPanics(t, func() {
			scopeCtx.GasMeter().ConsumeGas(1_000, "uncapped wasm call")
		})
	}()

	// A later Wasm call after an intervening MsgMimir enabled the cap at 100.
	scopeCtx, done := EnterScope(ctx, 100, 0)
	defer done()
	scopeCtx.GasMeter().ConsumeGas(100, "capped wasm call")
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "over newly-enabled cap"}, func() {
		scopeCtx.GasMeter().ConsumeGas(1, "over newly-enabled cap")
	})
}

func TestScopeCountsGasConsumedBeforeWasm(t *testing.T) {
	ctx := testContext()
	ctx.GasMeter().ConsumeGas(25, "ante")
	ctx, done := EnterScope(ctx, 100, 200)
	defer done()

	// The per-transaction Wasm allowance starts at activation, while the block
	// ceiling includes all gas already consumed by this transaction.
	require.Equal(t, uint64(125), ctx.GasMeter().Limit())
	ctx.GasMeter().ConsumeGas(100, "wasm")
	require.Panics(t, func() {
		ctx.GasMeter().ConsumeGas(1, "over tx cap")
	})
}

func TestScopeClampsLimitsToWasmVMConversionRange(t *testing.T) {
	require.Less(t, maxWasmSDKGas, uint64(math.MaxInt64))

	for _, limits := range [][2]int64{
		{math.MaxInt64, 0},
		{0, math.MaxInt64},
		{int64(maxWasmSDKGas + 1), int64(maxWasmSDKGas + 1)},
	} {
		ctx, done := EnterScope(testContext(), limits[0], limits[1])
		require.Equal(t, maxWasmSDKGas, ctx.GasMeter().Limit())
		require.NotPanics(t, func() {
			wasmtypes.NewDefaultWasmGasRegister().ToWasmVMGas(ctx.GasMeter().GasRemaining())
		})
		done()
	}
}

// declaredGasTx is a FeeTx that only reports the gas it declared.
type declaredGasTx struct {
	sdk.FeeTx
	gas uint64
}

func (tx declaredGasTx) GetGas() uint64 { return tx.gas }

func meterFromDecorator(t *testing.T, gas uint64, simulate bool) *Meter {
	t.Helper()
	var meter *Meter
	_, err := MeterDecorator{}.AnteHandle(testContext(), declaredGasTx{gas: gas}, simulate,
		func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
			var ok bool
			meter, ok = ctx.GasMeter().(*Meter)
			require.True(t, ok, "decorator must install a *Meter")
			return ctx, nil
		})
	require.NoError(t, err)
	return meter
}

// A delivered tx's Wasm execution against the shared block budget is capped at
// the gas it declared, so one tx cannot run unbounded Wasm (its non-Wasm gas
// still counts against the budget separately). Simulation is left to wasmd's
// SimulationGasLimit.
func TestBlockBudgetBoundedByDeclaredGas(t *testing.T) {
	meter := meterFromDecorator(t, 40, false)
	ctx := sdk.Context{}.WithGasMeter(meter).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	ctx, done := EnterScope(ctx, 0, 1_000)
	ctx.GasMeter().ConsumeGas(40, "declared gas")
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "past declared gas"}, func() {
		ctx.GasMeter().ConsumeGas(1, "past declared gas")
	})
	done()

	// The declared bound only narrows the block cap; with no block cap it does
	// not cap Wasm gas on its own.
	meter = meterFromDecorator(t, 40, false)
	ctx = sdk.Context{}.WithGasMeter(meter).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	ctx, done = EnterScope(ctx, 1_000, 0)
	require.NotPanics(t, func() { ctx.GasMeter().ConsumeGas(500, "under tx cap") })
	done()

	// Simulation does not apply the declared bound.
	meter = meterFromDecorator(t, 0, true)
	ctx = sdk.Context{}.WithGasMeter(meter).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	ctx, done = EnterScope(ctx, 0, 1_000)
	defer done()
	require.NotPanics(t, func() { ctx.GasMeter().ConsumeGas(1_000, "simulated") })
}

// A single host charge larger than the remaining allowance (a big KV write,
// event attributes, code uncompress) must not leave more than the allowance on
// the parent: once the scope closes BaseApp charges the parent's total to the
// block meter, so an unclamped overshoot would spend the next tx's block budget.
func TestOverLimitChargeClampedToAllowance(t *testing.T) {
	// Declared gas bounds the block draw.
	meter := meterFromDecorator(t, 40, false)
	ctx := sdk.Context{}.WithGasMeter(meter).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	func() {
		scopeCtx, done := EnterScope(ctx, 0, 1_000)
		defer done()
		require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "big write"}, func() {
			scopeCtx.GasMeter().ConsumeGas(10_000, "big write")
		})
	}()
	require.Equal(t, uint64(40), ctx.GasMeter().GasConsumed())
	require.Equal(t, uint64(40), ctx.GasMeter().GasConsumedToLimit())

	// The per-tx cap counts from the scope baseline; pre-Wasm gas is kept.
	ctx = testContext()
	ctx.GasMeter().ConsumeGas(25, "ante")
	func() {
		scopeCtx, done := EnterScope(ctx, 100, 0)
		defer done()
		scopeCtx.GasMeter().ConsumeGas(60, "wasm")
		require.Panics(t, func() { scopeCtx.GasMeter().ConsumeGas(10_000, "big write") })
	}()
	require.Equal(t, uint64(125), ctx.GasMeter().GasConsumedToLimit())

	// An exhausted block budget forwards nothing past the pre-Wasm charge.
	ctx = testContext()
	ctx.GasMeter().ConsumeGas(25, "ante")
	ctx.BlockGasMeter().ConsumeGas(200, "block full")
	func() {
		scopeCtx, done := EnterScope(ctx, 100, 150)
		defer done()
		require.Panics(t, func() { scopeCtx.GasMeter().ConsumeGas(10_000, "big write") })
	}()
	require.Equal(t, uint64(25), ctx.GasMeter().GasConsumedToLimit())

	// A charge that would overflow the parent is clamped rather than overflowing.
	ctx = testContext()
	func() {
		scopeCtx, done := EnterScope(ctx, 100, 0)
		defer done()
		require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "huge"}, func() {
			scopeCtx.GasMeter().ConsumeGas(math.MaxUint64, "huge")
		})
	}()
	require.Equal(t, uint64(100), ctx.GasMeter().GasConsumed())
}

// The meter reports the Wasm limit only while a scope is open and the parent's
// view outside it.
func TestMeterAccessorsInAndOutOfScope(t *testing.T) {
	parent := storetypes.NewGasMeter(1_000)
	meter := NewMeter(parent)
	ctx := sdk.Context{}.WithGasMeter(meter).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())

	require.False(t, meter.Entered())
	meter.ConsumeGas(10, "ante")
	require.Equal(t, uint64(1_000), meter.Limit())
	require.Equal(t, uint64(990), meter.GasRemaining())
	require.False(t, meter.IsPastLimit())
	require.False(t, meter.IsOutOfGas())

	scopeCtx, done := EnterScope(ctx, 100, 0)
	require.True(t, meter.Entered())
	require.Same(t, meter, scopeCtx.GasMeter())
	require.Equal(t, uint64(110), meter.Limit())
	require.Equal(t, uint64(100), meter.GasRemaining())
	require.Equal(t, "WasmGasMeter{depth: 1, consumed: 10, limit: 110}", meter.String())

	meter.ConsumeGas(100, "wasm to the cap")
	require.Equal(t, uint64(0), meter.GasRemaining())
	require.True(t, meter.IsOutOfGas())
	require.False(t, meter.IsPastLimit())

	// Gas charged to the parent directly (bypassing the meter) past the Wasm
	// limit is reported past the limit and clamped in GasConsumedToLimit while
	// the scope is open.
	parent.ConsumeGas(5, "direct parent charge")
	require.True(t, meter.IsPastLimit())
	require.Equal(t, uint64(110), meter.GasConsumedToLimit())

	meter.RefundGas(15, "refund")
	require.Equal(t, uint64(100), meter.GasConsumed())
	require.Equal(t, uint64(10), meter.GasRemaining())
	require.False(t, meter.IsOutOfGas())

	done()
	done() // a second close is a no-op
	require.True(t, meter.Entered(), "Entered stays true after the scope closes")
	require.Equal(t, uint64(1_000), meter.Limit())
	require.Equal(t, uint64(900), meter.GasRemaining())
	require.Equal(t, uint64(100), meter.GasConsumedToLimit())
	require.Equal(t, "WasmGasMeter{depth: 0, consumed: 100, limit: 1000}", meter.String())

	// Outside a scope the parent's own limit governs.
	meter.ConsumeGas(900, "native to the parent limit")
	require.True(t, meter.IsOutOfGas())
	require.False(t, meter.IsPastLimit())
}

func TestSaturatingAdd(t *testing.T) {
	require.Equal(t, uint64(3), saturatingAdd(1, 2))
	require.Equal(t, uint64(math.MaxUint64), saturatingAdd(math.MaxUint64, 0))
	require.Equal(t, uint64(math.MaxUint64), saturatingAdd(math.MaxUint64-1, 2))
	require.Equal(t, uint64(math.MaxUint64), saturatingAdd(math.MaxUint64, math.MaxUint64))
}

func TestScheduledCallbackMark(t *testing.T) {
	ctx := sdk.Context{}.WithContext(context.Background())
	require.False(t, IsScheduledCallback(ctx))
	marked := WithScheduledCallback(ctx)
	require.True(t, IsScheduledCallback(marked))
	// The mark survives derived contexts (e.g. a fresh gas meter for a nested call).
	require.True(t, IsScheduledCallback(marked.WithGasMeter(storetypes.NewGasMeter(1))))
	require.False(t, IsScheduledCallback(ctx), "marking returns a new context")
}
