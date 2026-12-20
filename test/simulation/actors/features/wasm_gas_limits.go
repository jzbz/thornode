package features

import (
	"errors"
	"fmt"
	"maps"
	rand "math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/constants"
	wasmfixtures "gitlab.com/thorchain/thornode/v3/test/fixtures/wasm"
	"gitlab.com/thorchain/thornode/v3/test/simulation/pkg/thornode"
	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

const (
	wasmGasPerTx    = int64(1_000)
	wasmGasPerBlock = int64(50_000)

	// pollBudget bounds each wait step. It is well under the actor Timeout so a
	// stuck condition still falls through to the Mimir-restore cleanup instead of
	// tripping the hard timeout, which would skip the restore and pollute the
	// network for later actors.
	pollBudget = 90 * time.Second

	// cleanupReserve is the slice of the actor Timeout held back for the cleanup
	// ops. Non-cleanup polls stop waiting once the elapsed time since the actor
	// started crosses Timeout-cleanupReserve and record a failure, so the
	// Mimir-restore cleanup still gets a window to run before the Actor's own
	// hard Timeout fires (actor.go returns directly on timeout with no cleanup
	// hook).
	//
	// NOTE: This is a best-effort mitigation, not a guarantee. The Actor
	// framework has no post-timeout cleanup hook, so if the cleanup ops
	// themselves run long (e.g. a slow Mimir-restore broadcast plus the
	// restored-Mimir wait together exceed cleanupReserve) the hard Timeout can
	// still fire mid-cleanup and skip the remaining restore. A full guarantee
	// needs a framework-level cleanup hook, which is intentionally out of scope.
	cleanupReserve = 2 * time.Minute
)

// WasmGasLimits exercises the gas caps against a real VM. The actor is
// optional because it temporarily changes economic Mimirs and intentionally
// submits a failing contract execution.
func WasmGasLimits(rng *rand.Rand) *Actor {
	a := &wasmGasLimitsActor{
		Actor: *NewActor("Feature-WasmGasLimits", rng),
		rng:   rng,
	}
	a.Timeout = 5 * time.Minute
	// The restore/release ops run unconditionally at the end: every risky op
	// routes its failure through a.fail (which records the error and advances to
	// cleanup) rather than returning Finish directly, so the temporarily mutated
	// Mimirs are always restored even on an early failure or a stuck wait.
	a.Ops = append(a.Ops,
		a.acquireUser,
		a.captureMimirs,
		a.enablePermissionless,
		a.waitPermissionless,
		a.storeCode,
		a.waitStoreCode,
		a.instantiate,
		a.waitInstantiate,
		a.enableGasLimits,
		a.waitGasLimits,
		a.executeCapped,
		a.waitCappedExecution,
		a.restoreMimirs,      // cleanup: always runs
		a.waitRestoredMimirs, // cleanup: always runs
		a.releaseUser,        // cleanup: always runs, reports a.failErr
	)
	return &a.Actor
}

type wasmGasLimitsActor struct {
	Actor

	rng       *rand.Rand
	user      *User
	original  map[string]int64
	deadlines map[string]time.Time
	started   time.Time
	failErr   error
	codeID    uint64
	contract  string
	storeTx   common.TxID
	instTx    common.TxID
	executeTx common.TxID
}

type cosmosTxResponse struct {
	TxResponse struct {
		Code   uint32     `json:"code"`
		RawLog string     `json:"raw_log"`
		Events sdk.Events `json:"events"`
	} `json:"tx_response"`
}

// fail records a failure and advances execution toward the cleanup ops (restore
// Mimirs, release user) by returning Continue instead of Finish. Errors are
// joined rather than kept first-only, so a later cleanup failure (e.g. a
// restoration timeout that leaves Mimirs mutated) is still surfaced by the
// terminal releaseUser op even when an earlier op already failed.
func (a *wasmGasLimitsActor) fail(err error) OpResult {
	if err != nil {
		if a.failErr == nil {
			a.Log().Err(err).Msg("wasm gas-limit actor failed; restoring Mimirs before finishing")
		}
		a.failErr = errors.Join(a.failErr, err)
	}
	return OpResult{Continue: true}
}

// skip reports whether a non-cleanup op should no-op because a failure is
// already being unwound toward cleanup.
func (a *wasmGasLimitsActor) skip() bool {
	return a.failErr != nil
}

// poll bounds a polling predicate with pollBudget. check returns Continue when
// ready; an empty/Error result means "retry". A persistent failure is always
// converted into a recorded failure (a.fail) so the cleanup ops still run; it is
// never left to retry until the Actor's hard Timeout.
//
// For ordinary work (cleanup == false) a failure that is already unwinding
// short-circuits the op to cleanup, and the op also yields early once the
// elapsed time crosses Timeout-cleanupReserve so cleanup keeps a window. For
// cleanup waits (cleanup == true) neither of those apply — cleanup must run
// regardless of a prior failure — but a timeout is still recorded as a failure
// so releaseUser surfaces an unconfirmed restoration, while execution proceeds
// to the remaining cleanup ops.
func (a *wasmGasLimitsActor) poll(name string, cleanup bool, check func() OpResult) OpResult {
	if !cleanup {
		if a.skip() {
			return OpResult{Continue: true}
		}
		// Reserve time for cleanup: if setup/verification has run long, stop
		// waiting and record a failure so the Mimir-restore cleanup still runs
		// before the Actor's hard Timeout fires.
		if !a.started.IsZero() && time.Since(a.started) > a.Timeout-cleanupReserve {
			return a.fail(fmt.Errorf("aborting %s to reserve time for cleanup after %s of the %s actor budget", name, time.Since(a.started).Round(time.Second), a.Timeout))
		}
	}
	if a.deadlines == nil {
		a.deadlines = map[string]time.Time{}
	}
	if _, ok := a.deadlines[name]; !ok {
		a.deadlines[name] = time.Now().Add(pollBudget)
	}
	res := check()
	if res.Continue || res.Finish {
		return res
	}
	if time.Now().After(a.deadlines[name]) {
		err := res.Error
		if err == nil {
			err = fmt.Errorf("timed out waiting for %s", name)
		}
		// a.fail records the error and returns Continue; for cleanup waits this
		// surfaces the unconfirmed restoration without skipping later cleanup ops.
		return a.fail(err)
	}
	return OpResult{} // retry
}

func (a *wasmGasLimitsActor) acquireUser(config *OpConfig) OpResult {
	// Record the earliest actor timestamp available to this actor so the poll
	// guard can reserve cleanupReserve from the Actor Timeout (which is measured
	// from the actor's own start).
	if a.started.IsZero() {
		a.started = time.Now()
	}
	for _, user := range config.Users {
		if user.Acquire() {
			a.user = user
			a.SetLogger(a.Log().With().Str("user", user.Name()).Logger())
			a.Log().Info().Msg("starting WASM gas-limit checks with a real contract")
			return OpResult{Continue: true}
		}
	}
	return OpResult{}
}

func (a *wasmGasLimitsActor) captureMimirs(_ *OpConfig) OpResult {
	mimirs, err := thornode.GetMimirs()
	if err != nil {
		return OpResult{Error: err}
	}
	a.original = map[string]int64{}
	for _, key := range []string{"WASMPERMISSIONLESS", constants.WasmMaxGasPerTx.String(), constants.WasmMaxGasPerBlock.String()} {
		// The /thorchain/mimir endpoint only lists keys with a set admin value,
		// so a missing key reads as 0 (the default). restoreMimirs votes that 0
		// back deliberately: a negative unvote would leave an accepted cap active.
		a.original[key] = mimirs[strings.ToUpper(key)]
	}
	a.Log().Info().Interface("mimirs", a.original).Msg("captured WASM Mimirs for restoration after the test")
	return OpResult{Continue: true}
}

func (a *wasmGasLimitsActor) enablePermissionless(config *OpConfig) OpResult {
	// Bounded like the wait steps: a persistent broadcast error is retried for
	// pollBudget and then routed through a.fail, so a failed vote submission can
	// never retry until the Actor's hard Timeout and skip the Mimir-restore
	// cleanup.
	return a.poll("enable-permissionless", false, func() OpResult {
		return a.broadcastMimirs(config, map[string]int64{"WASMPERMISSIONLESS": 1})
	})
}

func (a *wasmGasLimitsActor) waitPermissionless(_ *OpConfig) OpResult {
	return a.poll("permissionless-mimir", false, func() OpResult {
		result := waitForMimirs(map[string]int64{"WASMPERMISSIONLESS": 1})
		if result.Continue {
			a.Log().Info().Msg("permissionless WASM enabled; deploying the counter contract")
		}
		return result
	})
}

func (a *wasmGasLimitsActor) storeCode(_ *OpConfig) OpResult {
	if a.skip() {
		return OpResult{Continue: true}
	}
	sender := a.user.Address(common.THORChain).String()
	var err error
	a.storeTx, err = a.user.Thorchain.Broadcast(&wasmtypes.MsgStoreCode{Sender: sender, WASMByteCode: wasmfixtures.CounterWASM})
	if err != nil {
		return a.fail(err)
	}
	return OpResult{Continue: true}
}

func (a *wasmGasLimitsActor) waitStoreCode(_ *OpConfig) OpResult {
	return a.poll("store-code", false, func() OpResult {
		tx, err := getCosmosTx(a.storeTx)
		if err != nil {
			return OpResult{Error: err}
		}
		if tx.TxResponse.Code != 0 {
			return a.fail(fmt.Errorf("store code failed: %s", tx.TxResponse.RawLog))
		}
		value := txEventAttribute(tx, "store_code", "code_id")
		a.codeID, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return a.fail(err)
		}
		a.Log().Info().Uint64("code_id", a.codeID).Stringer("txid", a.storeTx).Msg("stored WASM counter code")
		return OpResult{Continue: true}
	})
}

func (a *wasmGasLimitsActor) instantiate(_ *OpConfig) OpResult {
	if a.skip() {
		return OpResult{Continue: true}
	}
	sender := a.user.Address(common.THORChain).String()
	var err error
	a.instTx, err = a.user.Thorchain.Broadcast(&wasmtypes.MsgInstantiateContract{
		Sender: sender,
		CodeID: a.codeID,
		Label:  "simulation-wasm-gas-counter",
		Msg:    wasmtypes.RawContractMessage(`{}`),
		Funds:  sdk.Coins{},
	})
	if err != nil {
		return a.fail(err)
	}
	return OpResult{Continue: true}
}

func (a *wasmGasLimitsActor) waitInstantiate(_ *OpConfig) OpResult {
	return a.poll("instantiate", false, func() OpResult {
		tx, err := getCosmosTx(a.instTx)
		if err != nil {
			return OpResult{Error: err}
		}
		if tx.TxResponse.Code != 0 {
			return a.fail(fmt.Errorf("instantiate failed: %s", tx.TxResponse.RawLog))
		}
		a.contract = txEventAttribute(tx, "instantiate", "_contract_address")
		if a.contract == "" {
			return a.fail(fmt.Errorf("instantiate response has no contract address"))
		}
		a.Log().Info().Str("contract", a.contract).Stringer("txid", a.instTx).Msg("instantiated WASM counter contract")
		return OpResult{Continue: true}
	})
}

func (a *wasmGasLimitsActor) enableGasLimits(config *OpConfig) OpResult {
	// Bounded like the wait steps (see enablePermissionless): a persistent
	// broadcast error is retried for pollBudget then routed through a.fail so
	// cleanup still runs.
	return a.poll("enable-gas-limits", false, func() OpResult {
		return a.broadcastMimirs(config, map[string]int64{
			constants.WasmMaxGasPerTx.String():    wasmGasPerTx,
			constants.WasmMaxGasPerBlock.String(): wasmGasPerBlock,
		})
	})
}

func (a *wasmGasLimitsActor) waitGasLimits(_ *OpConfig) OpResult {
	return a.poll("gas-limit-mimirs", false, func() OpResult {
		result := waitForMimirs(map[string]int64{
			constants.WasmMaxGasPerTx.String():    wasmGasPerTx,
			constants.WasmMaxGasPerBlock.String(): wasmGasPerBlock,
		})
		if result.Continue {
			a.Log().Info().
				Int64("per_tx", wasmGasPerTx).
				Int64("per_block", wasmGasPerBlock).
				Msg("WASM gas caps active; checking that direct execution fails with out of gas")
		}
		return result
	})
}

func (a *wasmGasLimitsActor) executeCapped(_ *OpConfig) OpResult {
	if a.skip() {
		return OpResult{Continue: true}
	}
	sender := a.user.Address(common.THORChain).String()
	var err error
	a.executeTx, err = a.user.Thorchain.Broadcast(&wasmtypes.MsgExecuteContract{
		Sender:   sender,
		Contract: a.contract,
		Msg:      wasmtypes.RawContractMessage(`{"increment":{}}`),
		Funds:    sdk.Coins{},
	})
	if err != nil {
		return a.fail(err)
	}
	return OpResult{Continue: true}
}

func (a *wasmGasLimitsActor) waitCappedExecution(_ *OpConfig) OpResult {
	return a.poll("capped-execution", false, func() OpResult {
		tx, err := getCosmosTx(a.executeTx)
		if err != nil {
			return OpResult{Error: err}
		}
		if tx.TxResponse.Code == 0 || !strings.Contains(strings.ToLower(tx.TxResponse.RawLog), "out of gas") {
			return a.fail(fmt.Errorf("expected wasm out of gas, got code %d: %s", tx.TxResponse.Code, tx.TxResponse.RawLog))
		}
		a.Log().Info().Uint32("code", tx.TxResponse.Code).Stringer("txid", a.executeTx).
			Msg("direct WASM execution was capped with the expected out-of-gas error")
		return OpResult{Continue: true}
	})
}

// restoreMimirs always runs (it is a cleanup op and is never skipped on
// failure). Keys that were set originally are restored to their value; keys that
// were originally absent are voted back to 0 — the default for both gas caps and
// the restricted/default for WASMPERMISSIONLESS — so the test does not leave the
// caps active (a negative unvote would only withdraw this node's vote and leave
// the accepted value in place, failing the next run at store-code). Nothing runs
// before captureMimirs populated a.original, so a very early failure leaves
// nothing to restore.
func (a *wasmGasLimitsActor) restoreMimirs(config *OpConfig) OpResult {
	if len(a.original) == 0 {
		return OpResult{Continue: true}
	}
	// a.original already holds the restoration target for every captured key:
	// an absent key was recorded as 0 (the default), a present key as its value.
	values := a.original
	// Attempt each key independently: a single failed restore broadcast must not
	// prevent the others from being attempted (broadcastMimirs returns on the
	// first failed key, which could skip an unrelated gas-cap restore). Errors
	// are accumulated into a.failErr (best-effort during cleanup) so the user is
	// still released and releaseUser surfaces the failure.
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if err := a.broadcastMimir(config, key, values[key]); err != nil {
			a.fail(err)
		}
	}
	return OpResult{Continue: true}
}

func (a *wasmGasLimitsActor) waitRestoredMimirs(_ *OpConfig) OpResult {
	expected := a.original
	if len(expected) == 0 {
		return OpResult{Continue: true}
	}
	return a.poll("restored-mimirs", true, func() OpResult {
		result := waitForMimirs(expected)
		if result.Continue {
			a.Log().Info().Msg("restored the original WASM Mimirs")
		}
		return result
	})
}

func (a *wasmGasLimitsActor) releaseUser(_ *OpConfig) OpResult {
	if a.user != nil {
		a.user.Release()
	}
	if a.failErr != nil {
		return OpResult{Finish: true, Error: a.failErr}
	}
	a.Log().Info().
		Uint64("code_id", a.codeID).
		Str("contract", a.contract).
		Msg("WASM gas-limit simulation checks succeeded")
	return OpResult{Finish: true}
}

func (a *wasmGasLimitsActor) broadcastMimirs(config *OpConfig, values map[string]int64) OpResult {
	// Deterministic broadcast order: the actor may be replayed, and emitting the
	// node-vote txs in a stable order keeps the run reproducible. Aborts on the
	// first failed key; callers that must attempt every key independently
	// (restoreMimirs) iterate broadcastMimir themselves.
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if err := a.broadcastMimir(config, key, values[key]); err != nil {
			return OpResult{Error: err}
		}
	}
	return OpResult{Continue: true}
}

// broadcastMimir submits a single Mimir node-vote across the node set.
func (a *wasmGasLimitsActor) broadcastMimir(config *OpConfig, key string, value int64) error {
	actor := NewMultiNodeMimirActor(key, value, a.rng)
	actor.InitRoot()
	return actor.Execute(config)
}

func waitForMimirs(expected map[string]int64) OpResult {
	mimirs, err := thornode.GetMimirs()
	if err != nil {
		return OpResult{Error: err}
	}
	for key, value := range expected {
		if mimirs[strings.ToUpper(key)] != value {
			return OpResult{}
		}
	}
	return OpResult{Continue: true}
}

func getCosmosTx(txID common.TxID) (cosmosTxResponse, error) {
	var response cosmosTxResponse
	err := thornode.Get(fmt.Sprintf("%s/cosmos/tx/v1beta1/txs/%s", thornode.BaseURL(), txID), &response)
	return response, err
}

func txEventAttribute(tx cosmosTxResponse, eventType, key string) string {
	for _, event := range tx.TxResponse.Events {
		if event.Type != eventType {
			continue
		}
		if attribute, ok := event.GetAttribute(key); ok {
			return attribute.Value
		}
	}
	return ""
}
