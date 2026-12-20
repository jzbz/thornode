package app

import (
	"reflect"
	"testing"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/common/wasmgas"
)

// indexOf returns the position of the first decorator of type T in decs, or -1.
func indexOf[T sdk.AnteDecorator](decs []sdk.AnteDecorator) int {
	target := reflect.TypeOf(*new(T))
	for i, d := range decs {
		if reflect.TypeOf(d) == target {
			return i
		}
	}
	return -1
}

// TestAnteOrderWasmMeterFollowsSimulationLimit pins the load-bearing ordering
// the shared-budget fix depends on: wasmgas.MeterDecorator must sit immediately
// after wasmkeeper.LimitSimulationGasDecorator in the production ante chain, so
// it wraps the gas meter the simulation decorator selected. The manager-level
// test hand-builds its own chain and would not catch a reordering here.
func TestAnteOrderWasmMeterFollowsSimulationLimit(t *testing.T) {
	// Only the fields the decorator constructors dereference are needed to build
	// the slice; the chain is never executed here, only inspected for order.
	simLimit := uint64(1)
	decs := anteDecorators(HandlerOptions{
		NodeConfig: &wasmtypes.NodeConfig{SimulationGasLimit: &simLimit},
		WasmKeeper: &wasmkeeper.Keeper{},
	})

	simIdx := indexOf[*wasmkeeper.LimitSimulationGasDecorator](decs)
	meterIdx := indexOf[wasmgas.MeterDecorator](decs)

	require.NotEqual(t, -1, simIdx, "LimitSimulationGasDecorator missing from ante chain")
	require.NotEqual(t, -1, meterIdx, "wasmgas.MeterDecorator missing from ante chain")
	require.Equal(t, simIdx+1, meterIdx,
		"wasmgas.MeterDecorator must immediately follow LimitSimulationGasDecorator")
}
