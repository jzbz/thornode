package thorchain

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	storetypes "cosmossdk.io/store/types"
	"github.com/CosmWasm/wasmd/x/wasm/ioutils"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/cosmos/cosmos-sdk/types"
	"gitlab.com/thorchain/thornode/v3/common/wasmgas"
	"gitlab.com/thorchain/thornode/v3/constants"
	. "gopkg.in/check.v1"
)

type WasmManagerSuite struct{}

var _ = Suite(&WasmManagerSuite{})

func (s WasmManagerSuite) TestAllExecutionBoundariesActivateTxAndBlockCaps(c *C) {
	ctx, mgr := setupManagerForTest(c)
	mgr.K.SetMimir(ctx, constants.WasmMaxGasPerTx.String(), 5_000_000_000)
	mgr.K.SetMimir(ctx, constants.WasmMaxGasPerBlock.String(), 5_000_000_000)

	addr := GetRandomBech32Addr()
	calls := []struct {
		name string
		call func(types.Context)
	}{
		{"store code", func(callCtx types.Context) { _, _, _ = mgr.WasmManager().StoreCode(callCtx, addr, nil) }},
		{"instantiate", func(callCtx types.Context) {
			_, _, _ = mgr.WasmManager().InstantiateContract(callCtx, 0, addr, nil, nil, "", nil)
		}},
		{"instantiate2", func(callCtx types.Context) {
			_, _, _ = mgr.WasmManager().InstantiateContract2(callCtx, 0, addr, nil, nil, "", nil, nil, false)
		}},
		{"execute", func(callCtx types.Context) {
			_, _ = mgr.WasmManager().ExecuteContract(callCtx, addr, addr, nil, nil)
		}},
		{"migrate", func(callCtx types.Context) {
			_, _ = mgr.WasmManager().MigrateContract(callCtx, addr, addr, 0, nil)
		}},
		{"sudo", func(callCtx types.Context) {
			_, _ = mgr.WasmManager().SudoContract(callCtx, addr, addr, nil)
		}},
	}

	for _, tc := range calls {
		callCtx := ctx.
			WithGasMeter(wasmgas.NewMeter(storetypes.NewInfiniteGasMeter())).
			WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
		callCtx.BlockGasMeter().ConsumeGas(4_000_000_000, "previous block transactions")

		// Invalid arguments stop each method before VM work, but every execution
		// boundary must still open the shared Wasm gas scope. The scope closes
		// when the method returns, so the lasting evidence is that the meter was
		// configured with the caps.
		tc.call(callCtx)
		meter, ok := callCtx.GasMeter().(*wasmgas.Meter)
		c.Assert(ok, Equals, true, Commentf(tc.name))
		c.Assert(meter.Entered(), Equals, true, Commentf(tc.name))
	}
}

// Mirrors the app/ante.go meter decorators and BaseApp.runMsgs, which hands
// the ante context to every message: two top-level executions that each fit
// WasmMaxGasPerTx but exceed it together must run out of gas when delivered and
// when simulated under a finite simulation limit.
func (s WasmManagerSuite) TestTopLevelWasmCallsShareTxCapInSimulationAndDelivery(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)

	sender := GetRandomBech32Addr()
	_, _, err := mgr.WasmManager().StoreCode(ctx, sender, s.loadWasm(c, "counter.wasm"))
	c.Assert(err, IsNil)
	contract, _, err := mgr.WasmManager().InstantiateContract(ctx, 1, sender, nil, []byte(`{}`), "counter", nil)
	c.Assert(err, IsNil)

	increment := func(ctx types.Context) error {
		_, execErr := mgr.WasmManager().ExecuteContract(ctx, contract, sender, []byte(`{"increment":{}}`), nil)
		return execErr
	}
	measureCtx, _ := ctx.CacheContext()
	measureCtx = measureCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	c.Assert(increment(measureCtx), IsNil)
	callGas := measureCtx.GasMeter().GasConsumed()

	mgr.K.SetMimir(ctx, constants.WasmMaxGasPerTx.String(), int64(callGas*3/2))
	simulationGasLimit := callGas * 10

	// runMsgs reports how many executions completed before the first failure,
	// converting out-of-gas panics into errors as BaseApp does.
	runMsgs := func(ctx types.Context) (completed int, err error) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(storetypes.ErrorOutOfGas); !ok {
					panic(r)
				}
				err = fmt.Errorf("out of gas")
			}
		}()
		for ; completed < 2; completed++ {
			if err = increment(ctx); err != nil {
				return completed, err
			}
		}
		return completed, nil
	}
	// This package cannot import app (that would be an import cycle), so it
	// rebuilds the minimal decorator prefix needed to exercise the shared budget
	// through the manager. The production decorator ORDER (MeterDecorator right
	// after LimitSimulationGasDecorator) is pinned separately against the real
	// app.NewAnteHandler by app.TestAnteOrderWasmMeterFollowsSimulationLimit, so
	// a reorder there is caught even though this chain is hand-built.
	anteHandler := types.ChainAnteDecorators(
		NewGasDecorator(mgr.K),
		wasmkeeper.NewLimitSimulationGasDecorator(&simulationGasLimit),
		wasmgas.MeterDecorator{},
	)

	for _, simulate := range []bool{true, false} {
		txCtx, _ := ctx.CacheContext()
		txCtx, err = anteHandler(txCtx, nil, simulate)
		c.Assert(err, IsNil)
		if simulate {
			c.Assert(txCtx.GasMeter().Limit(), Equals, simulationGasLimit)
		}
		completed, err := runMsgs(txCtx)
		c.Assert(err, ErrorMatches, ".*out of gas.*", Commentf("simulate=%t", simulate))
		c.Assert(completed, Equals, 1, Commentf("simulate=%t", simulate))
	}
}

// A scheduled callback's whole call tree is exempt from WasmMaxGasPerBlock:
// marking the context makes capWasmExecutionGas skip the per-block cap, so a Wasm
// execution dispatched from a callback (e.g. a nested WasmMsg::Execute, which
// reaches the same per-boundary cap check under its own fresh meter) runs even
// when the block budget is spent, while the same execution on an unmarked context
// is capped. The per-transaction cap still applies.
func (s WasmManagerSuite) TestScheduledCallbackExemptFromBlockCap(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)

	sender := GetRandomBech32Addr()
	_, _, err := mgr.WasmManager().StoreCode(ctx, sender, s.loadWasm(c, "counter.wasm"))
	c.Assert(err, IsNil)
	contract, _, err := mgr.WasmManager().InstantiateContract(ctx, 1, sender, nil, []byte(`{}`), "counter", nil)
	c.Assert(err, IsNil)

	increment := func(ctx types.Context) (err error) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(storetypes.ErrorOutOfGas); !ok {
					panic(r)
				}
				err = fmt.Errorf("out of gas")
			}
		}()
		_, execErr := mgr.WasmManager().ExecuteContract(ctx, contract, sender, []byte(`{"increment":{}}`), nil)
		return execErr
	}

	// A block cap of 1 is below any real execution; the per-tx cap is generous.
	mgr.K.SetMimir(ctx, constants.WasmMaxGasPerTx.String(), 1_000_000_000)
	mgr.K.SetMimir(ctx, constants.WasmMaxGasPerBlock.String(), 1)

	// Unmarked: the per-block cap applies and the execution runs out of gas.
	capped, _ := ctx.CacheContext()
	c.Assert(increment(capped), ErrorMatches, ".*out of gas.*")

	// Marked as a scheduled callback: exempt from the per-block cap, so it runs.
	exempt, _ := ctx.CacheContext()
	exempt = wasmgas.WithScheduledCallback(exempt)
	c.Assert(increment(exempt), IsNil)

	// The exemption must reach a nested WasmMsg::Execute. wasmd dispatches a
	// submessage by handing the context to the SDK router as a context.Context
	// under a FRESH gas meter; thornode's handler unwraps it and re-enters
	// capWasmExecutionGas. Prove the mark survives exactly that round-trip
	// (context.Context / unwrap) and the meter swap, so the nested boundary stays
	// exempt too.
	var goCtx context.Context = exempt.WithGasMeter(storetypes.NewGasMeter(1_000_000_000))
	nested := types.UnwrapSDKContext(goCtx)
	c.Assert(wasmgas.IsScheduledCallback(nested), Equals, true)
	c.Assert(increment(nested), IsNil)
}

func (s WasmManagerSuite) TestStoreCode(c *C) {
	ctx, mgr := setupManagerForTest(c)
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)

	_, _, err := mgr.WasmManager().StoreCode(
		ctx,
		GetRandomBech32Addr(),
		s.loadWasm(c, "simple.wasm"),
	)
	c.Assert(err, IsNil)
}

func (s WasmManagerSuite) TestInstantiateContract(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)

	_, _, err := mgr.WasmManager().StoreCode(
		ctx,
		GetRandomBech32Addr(),
		s.loadWasm(c, "counter.wasm"),
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().StoreCode(
		ctx,
		GetRandomBech32Addr(),
		s.loadWasm(c, "extended.wasm"),
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().InstantiateContract(
		ctx,
		1,
		GetRandomBech32Addr(),
		nil,
		[]byte(`{}`),
		"label",
		[]types.Coin{},
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().InstantiateContract(
		ctx,
		1,
		GetRandomBech32Addr(),
		nil,
		[]byte(`{}`),
		"label 2",
		[]types.Coin{},
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().InstantiateContract(
		ctx,
		2,
		GetRandomBech32Addr(),
		nil,
		[]byte(`{}`),
		"label",
		[]types.Coin{},
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().InstantiateContract(
		ctx,
		2,
		GetRandomBech32Addr(),
		nil,
		[]byte(`{}`),
		"label",
		[]types.Coin{},
	)
	c.Assert(err, IsNil)
}

func (s WasmManagerSuite) TestMigrateCode(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)

	_, _, err := mgr.WasmManager().StoreCode(
		ctx,
		GetRandomBech32Addr(),
		s.loadWasm(c, "simple.wasm"),
	)
	c.Assert(err, IsNil)

	_, _, err = mgr.WasmManager().StoreCode(
		ctx,
		GetRandomBech32Addr(),
		s.loadWasm(c, "extended.wasm"),
	)
	c.Assert(err, IsNil)

	admin := GetRandomBech32Addr()
	contractAddr, _, err := mgr.WasmManager().InstantiateContract(
		ctx,
		1,
		admin,
		admin,
		[]byte(`{}`),
		"label",
		[]types.Coin{},
	)
	c.Assert(err, IsNil)

	_, err = mgr.WasmManager().MigrateContract(
		ctx,
		contractAddr,
		admin,
		2,
		[]byte(`{}`),
	)

	c.Assert(err, IsNil)
}

func (s WasmManagerSuite) loadWasm(c *C, file string) []byte {
	wasmPath := filepath.Join("../../test/fixtures/wasm", file)
	wasm, err := os.ReadFile(wasmPath)
	c.Assert(err, IsNil)
	wasm, err = ioutils.GzipIt(wasm)
	c.Assert(err, IsNil)
	return wasm
}

func (s WasmManagerSuite) TestSharedVMKeepsCodePerTest(c *C) {
	// Two setups run on the same VM, but each keeper's store holds only the
	// code stored through it, and the VM outlives each setup's temp dirs.
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)
	_, _, err := mgr.WasmManager().StoreCode(ctx, GetRandomBech32Addr(), s.loadWasm(c, "counter.wasm"))
	c.Assert(err, IsNil)
	vm := sharedWasmVM.vm
	c.Assert(vm, NotNil)

	ctx, mgr = setupManagerForTest(c)
	ctx = ctx.WithBlockTime(time.Unix(1, 0))
	mgr.K.SetMimir(ctx, constants.MimirKeyWasmPermissionless, 1)
	c.Assert(sharedWasmVM.vm, Equals, vm)
	_, _, err = mgr.WasmManager().InstantiateContract(ctx, 1, GetRandomBech32Addr(), nil, []byte(`{}`), "label", []types.Coin{})
	c.Assert(err, NotNil)
	_, _, err = mgr.WasmManager().StoreCode(ctx, GetRandomBech32Addr(), s.loadWasm(c, "counter.wasm"))
	c.Assert(err, IsNil)
	_, _, err = mgr.WasmManager().InstantiateContract(ctx, 1, GetRandomBech32Addr(), nil, []byte(`{}`), "label", []types.Coin{})
	c.Assert(err, IsNil)
}
