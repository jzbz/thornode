package wasmgas

import sdk "github.com/cosmos/cosmos-sdk/types"

type scheduledCallbackKey struct{}

// WithScheduledCallback marks ctx as executing a scheduled EndBlock callback.
// Scheduled callbacks are exempt from the aggregate WasmMaxGasPerBlock cap, and
// because the mark rides on the context it covers the callback's whole call
// tree — including a nested WasmMsg::Execute, which wasmd runs under a fresh gas
// meter and which therefore re-enters the per-boundary cap check. Callers at
// that check consult IsScheduledCallback to keep the exemption.
func WithScheduledCallback(ctx sdk.Context) sdk.Context {
	return ctx.WithValue(scheduledCallbackKey{}, true)
}

// IsScheduledCallback reports whether ctx is executing a scheduled callback (or
// any nested Wasm execution dispatched from one).
func IsScheduledCallback(ctx sdk.Context) bool {
	marked, _ := ctx.Value(scheduledCallbackKey{}).(bool)
	return marked
}
