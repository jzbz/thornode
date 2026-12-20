package wasmgas

import (
	"fmt"
	"math"

	storetypes "cosmossdk.io/store/types"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// maxWasmSDKGas is the largest SDK gas value that wasmd can convert to
// CosmWasm VM gas without overflowing uint64.
const maxWasmSDKGas = math.MaxUint64 / wasmtypes.DefaultGasMultiplier

// Meter delegates gas accounting to its parent and enforces Wasm transaction
// and block limits only while execution is inside a Wasm scope. Keeping one
// meter for the whole transaction lets nested and successive Wasm calls share a
// single budget (via cumulativeWasm) instead of resetting the allowance for
// every call, while native messages run against the parent limit untouched.
type Meter struct {
	parent storetypes.GasMeter

	// txLimit is the per-transaction Wasm SDK-gas allowance; hasTxLimit reports
	// whether it applies.
	txLimit    storetypes.Gas
	hasTxLimit bool

	// blockRemaining is the SDK gas still available to Wasm this block, measured
	// against the shared block meter when the first scope opened (so it also
	// conservatively includes gas consumed by non-Wasm transactions and by this
	// transaction's own earlier work); hasBlockLimit reports whether it applies.
	blockRemaining storetypes.Gas
	hasBlockLimit  bool

	// declaredGas is the gas limit the delivered transaction declared (and that
	// its Wasm fee is priced on); hasDeclaredGas reports whether it is known. It
	// bounds the share of the block budget one transaction can draw, since the
	// infinite ante meter otherwise lets a cheap tx record unbounded gas.
	declaredGas    storetypes.Gas
	hasDeclaredGas bool

	configured bool // whether the limits above have been frozen from Mimir

	// cumulativeWasm is the Wasm gas charged by already-closed scopes in this
	// transaction. depth is the current Wasm execution nesting depth, and
	// baseline is parent.GasConsumed() captured when depth went 0 -> 1.
	cumulativeWasm storetypes.Gas
	depth          int
	baseline       storetypes.Gas
}

// NewMeter returns a Wasm meter backed by parent that enforces no limit until a
// scope is opened.
func NewMeter(parent storetypes.GasMeter) *Meter {
	return &Meter{parent: parent}
}

// MeterDecorator wraps the transaction's gas meter, as finally selected by the
// preceding decorators (including wasmd's simulation limit), in one Meter.
// BaseApp hands that context to every message, so all top-level Wasm calls of
// a transaction share one allowance in both simulation and delivery. Outside
// simulation (which wasmd's SimulationGasLimit already bounds) it records the
// tx's declared gas, which caps the Wasm the tx may execute against the block
// budget - not the tx's whole block-budget footprint, since it runs on an
// infinite meter and its non-Wasm gas (e.g. tx size) still counts against it.
type MeterDecorator struct{}

func (MeterDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	meter := NewMeter(ctx.GasMeter())
	if feeTx, ok := tx.(sdk.FeeTx); ok && !simulate {
		meter.declaredGas, meter.hasDeclaredGas = feeTx.GetGas(), true
	}
	return next(ctx.WithGasMeter(meter), tx, simulate)
}

// EnterScope opens a Wasm execution scope on the context's meter and returns the
// context plus a closer that must be deferred by the caller. The limits are
// frozen from Mimir on the first scope of the transaction, so nested and
// successive Wasm calls share one budget. Contexts that did not pass through
// MeterDecorator get a call-local wrapper. When no limit is configured the
// context is returned unchanged with a no-op closer.
func EnterScope(ctx sdk.Context, maxGasPerTx, maxGasPerBlock int64) (sdk.Context, func()) {
	meter, ok := ctx.GasMeter().(*Meter)

	// Once a scope with an active limit has frozen the budget for this
	// transaction, every later Wasm call must keep enforcing it, even if an
	// intervening message (e.g. an authorized MsgMimir) has since changed the
	// limit Mimirs to 0. Only skip the scope when no limit is active now AND
	// none was frozen earlier, otherwise disabling the Mimir mid-transaction
	// would uncap the transaction's remaining Wasm work.
	if !(ok && meter.configured) && maxGasPerTx <= 0 && maxGasPerBlock <= 0 {
		return ctx, func() {}
	}

	if !ok {
		meter = NewMeter(ctx.GasMeter())
		ctx = ctx.WithGasMeter(meter)
	}

	var blockGasConsumed storetypes.Gas
	if blockMeter := ctx.BlockGasMeter(); blockMeter != nil {
		blockGasConsumed = blockMeter.GasConsumed()
	}
	meter.enter(maxGasPerTx, maxGasPerBlock, blockGasConsumed)
	return ctx, meter.exit
}

// enter freezes the configured limits on the first scope and increments the Wasm
// nesting depth, capturing the parent's consumed gas as the scope baseline when
// the outermost scope opens.
func (m *Meter) enter(maxGasPerTx, maxGasPerBlock int64, blockGasConsumed storetypes.Gas) {
	// Freeze on the first scope that actually has a limit active. A no-limit
	// scope must not freeze, so that a limit enabled later in the transaction
	// still takes effect for subsequent Wasm calls.
	if !m.configured && (maxGasPerTx > 0 || maxGasPerBlock > 0) {
		m.configured = true
		if maxGasPerTx > 0 {
			m.txLimit = safeWasmGas(maxGasPerTx)
			m.hasTxLimit = true
		}
		if maxGasPerBlock > 0 {
			blockMax := safeWasmGas(maxGasPerBlock)
			if blockGasConsumed < blockMax {
				m.blockRemaining = blockMax - blockGasConsumed
			}
			if m.hasDeclaredGas {
				// Cap the Wasm a tx may execute against the shared block budget at
				// the gas it declared, so one tx cannot run unbounded Wasm. This
				// does not bound the tx's whole footprint: it runs on an infinite
				// meter and its non-Wasm gas (tx size, other ante) still counts
				// against the block budget. (WasmMinGasPrice prices the declared
				// gas, but only as CheckTx mempool policy.)
				m.blockRemaining = min(m.blockRemaining, m.declaredGas)
			}
			m.hasBlockLimit = true
		}
	}
	if m.depth == 0 {
		m.baseline = m.parent.GasConsumed()
	}
	m.depth++
}

// exit closes the innermost Wasm scope, folding the scope's Wasm gas into the
// transaction's cumulative Wasm spend once the outermost scope closes.
func (m *Meter) exit() {
	if m.depth == 0 {
		return
	}
	m.depth--
	if m.depth == 0 {
		consumed := m.parent.GasConsumed()
		if consumed > m.baseline {
			m.cumulativeWasm = saturatingAdd(m.cumulativeWasm, consumed-m.baseline)
		}
	}
}

// inScope reports whether execution is currently inside a Wasm scope with at
// least one limit configured.
func (m *Meter) inScope() bool {
	return m.depth > 0 && (m.hasTxLimit || m.hasBlockLimit)
}

// effectiveConsumedLimit returns the parent-consumed level at which the active
// Wasm limits trip. It is only meaningful while inScope() is true.
func (m *Meter) effectiveConsumedLimit() storetypes.Gas {
	limit := m.parent.Limit()
	if m.hasTxLimit {
		// Wasm gas still allowed before the per-tx budget is spent, added to the
		// scope baseline to express it as a parent-consumed level.
		allowance := storetypes.Gas(0)
		if m.cumulativeWasm < m.txLimit {
			allowance = m.txLimit - m.cumulativeWasm
		}
		limit = min(limit, saturatingAdd(m.baseline, allowance))
	}
	if m.hasBlockLimit {
		// The block ceiling is an absolute consumed level. Never let it fall
		// below the gas already spent before Wasm began, so an exhausted block
		// budget gives Wasm zero remaining allowance without retroactively
		// clamping (and thus erasing) the pre-activation charge.
		blockCeil := m.blockRemaining
		if blockCeil < m.baseline {
			blockCeil = m.baseline
		}
		limit = min(limit, blockCeil)
	}
	return limit
}

// Entered reports whether a Wasm scope with at least one configured limit was
// opened on this meter during the transaction. It stays true after the scope
// closes, so callers can confirm an execution boundary activated the budget.
func (m *Meter) Entered() bool {
	return m.configured
}

// safeWasmGas clamps a positive Mimir value before wasmd multiplies the SDK
// allowance by DefaultGasMultiplier. Without this bound an oversized runtime
// configuration deterministically panics every attempted Wasm execution.
func safeWasmGas(configured int64) storetypes.Gas {
	return min(storetypes.Gas(configured), maxWasmSDKGas) // #nosec G115 -- callers guard configured > 0
}

func saturatingAdd(a, b storetypes.Gas) storetypes.Gas {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}

func (m *Meter) GasConsumed() storetypes.Gas {
	return m.parent.GasConsumed()
}

// GasConsumedToLimit clamps to the active Wasm limit only while inside a Wasm
// scope. At the transaction boundary (depth 0) it delegates to the parent, so
// the gas BaseApp charges to the SDK block meter reflects everything actually
// consumed, including work done before Wasm execution.
func (m *Meter) GasConsumedToLimit() storetypes.Gas {
	if m.inScope() {
		if limit := m.effectiveConsumedLimit(); m.parent.GasConsumed() > limit {
			return limit
		}
	}
	return m.parent.GasConsumedToLimit()
}

func (m *Meter) GasRemaining() storetypes.Gas {
	if !m.inScope() {
		return m.parent.GasRemaining()
	}
	limit := m.effectiveConsumedLimit()
	consumed := m.parent.GasConsumed()
	if consumed >= limit {
		return 0
	}
	return min(m.parent.GasRemaining(), limit-consumed)
}

func (m *Meter) Limit() storetypes.Gas {
	if !m.inScope() {
		return m.parent.Limit()
	}
	return min(m.parent.Limit(), m.effectiveConsumedLimit())
}

// ConsumeGas charges the parent. Inside a Wasm scope a charge that would cross
// the active limit forwards only the gas left up to it before panicking, so a
// single large Go-side charge (KV write, event attributes, code uncompress)
// cannot leave more than the allowance on the parent, which BaseApp charges to
// the block meter once the scope has closed.
func (m *Meter) ConsumeGas(amount storetypes.Gas, descriptor string) {
	if m.inScope() {
		limit, consumed := m.effectiveConsumedLimit(), m.parent.GasConsumed()
		if consumed > limit || amount > limit-consumed {
			if consumed < limit {
				m.parent.ConsumeGas(limit-consumed, descriptor)
			}
			panic(storetypes.ErrorOutOfGas{Descriptor: descriptor})
		}
	}
	m.parent.ConsumeGas(amount, descriptor)
}

func (m *Meter) RefundGas(amount storetypes.Gas, descriptor string) {
	m.parent.RefundGas(amount, descriptor)
}

func (m *Meter) IsPastLimit() bool {
	if m.inScope() && m.parent.GasConsumed() > m.effectiveConsumedLimit() {
		return true
	}
	return m.parent.IsPastLimit()
}

func (m *Meter) IsOutOfGas() bool {
	if m.inScope() && m.parent.GasConsumed() >= m.effectiveConsumedLimit() {
		return true
	}
	return m.parent.IsOutOfGas()
}

func (m *Meter) String() string {
	return fmt.Sprintf("WasmGasMeter{depth: %d, consumed: %d, limit: %d}", m.depth, m.GasConsumed(), m.Limit())
}
