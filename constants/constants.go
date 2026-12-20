// Package constants  contains all the constants used by thorchain
// by default all the settings in this is for mainnet
package constants

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/blang/semver"
)

var (
	GitCommit       = "null"  // sha1 revision used to build the program
	BuildTime       = "null"  // when the executable was built
	Version         = "0.1.0" // software version
	WasmvmVersion   = ""      // wasmvm module version, for builds without module build info
	int64Overrides  = map[ConstantName]int64{}
	boolOverrides   = map[ConstantName]bool{}
	stringOverrides = map[ConstantName]string{}
)

var SWVersion, _ = semver.Make(Version)

// max basis points
const MaxBasisPts = uint64(10_000)

// RevShareMaxBps is the maximum basis points a single REVSHARE-<thorname>
// operational mimir may be set to (50% of any attributed liquidity fee).
const RevShareMaxBps = 5000

// BlockTimeMsMax is the largest BLOCKTIMEMS mimir value accepted; the
// smallest is BlockTimeMsMin (lower on mocknet).
const BlockTimeMsMax = 10_000

// MaxMemoSize Maximum Memo Size
const MaxMemoSize = 250

// MaxDepositSaltSize limits MsgDeposit salt length in bytes.
const MaxDepositSaltSize = 64

// TODO: remove on hard fork.
// StreamingSwapMinBPFee multiplier. This is used to allow decimal points for
// streaming swap math
const StreamingSwapMinBPFeeMulti = int64(100)

// StaleMigratePendingSigningPeriodMultiplier is how many signing periods a
// migrate stays pending before migrateFunds may mark it stale and retry it; it
// does so at the vault's next migration round that schedules the retry, and
// not while the chain is solvency-halted. It is larger than the 3x XMR signing
// window. Bifrost signs a MIGRATE for one period less than this (less its
// reschedule buffer), so a late-signed migrate has at least that long to be
// observed before the stale mark.
const StaleMigratePendingSigningPeriodMultiplier = int64(10)

// TxOutQueueScanBlocks is the least span, in reference blocks, that a scan of
// the scheduled outbound queue covers: the fixed span it covered before the
// span followed the delay settings.
const TxOutQueueScanBlocks = int64(17280)

// "width" of a volume bucket (15min)
const VolumeBucketSeconds = int64(900)

// used to preserve precision when determining the dollar price of rune.
const DollarMulti = 1e9

// Per-chain maximum gas for a single transaction on EVM chains.
const (
	MaxETHGas  = 50000000
	MaxAVAXGas = 100e8
	MaxBSCGas  = 50000000
	MaxBASEGas = 50000000
	MaxPOLGas  = 50000000

	// DefaultMaxEVMGas is a conservative default for EVM chains not explicitly listed above.
	DefaultMaxEVMGas = 50000000

	// EVM gas multipliers are part of the signer/consensus contract. Bifrost
	// must not sign with different values from those accepted by Thornode.
	EVMTokenMaxGasMultiplier      = int64(3)
	EVMAggregatorMaxGasMultiplier = int64(10)
)

// max amount of data that can be provided with OP_RETURN (bytes)
const MaxOpReturnDataSize = 80

// when using fake transactions to encode further memo information, support up
// to eight fake addresses (20 bytes each):
// 80 (op_return) + 8 * 20 (addresses) - 1 ('^' marker)
const MaxMemoSizeUtxoExtended = MaxOpReturnDataSize - 1 + 8*20

// The provided key must be comparable and should not be of type string or any other built-in type to avoid collisions between packages using context. Users of WithValue should define their own types for keys. To avoid allocating when assigning to an interface{}, context keys often have concrete type struct{}. Alternatively, exported context key variables' static type should be a pointer or interface.
type contextKey string

const (
	CtxMetricLabels   contextKey = "metricLabels"
	CtxObservedTx     contextKey = "observed-tx"
	CtxSimulationMode contextKey = "simulation-mode"
	CtxWASMQuery      contextKey = "wasm-query"
)

// Permitted characters in Mimirs
const MimirKeyRegex = `^[a-zA-Z0-9-]+$`

// Maximum length of a mimir (in bytes)
// If increasing this value, be sure to adjust test/regression/suites/mimir/mimir.yaml
const MaxMimirLength = 128

// ConstantVals implement ConstantValues interface
type ConstantVals struct {
	int64values  map[ConstantName]int64
	boolValues   map[ConstantName]bool
	stringValues map[ConstantName]string
}

// GetInt64Value get value in int64 type, if it doesn't exist then it will return the default value of int64, which is 0
func (cv *ConstantVals) GetInt64Value(name ConstantName) int64 {
	// check overrides first
	v, ok := int64Overrides[name]
	if ok {
		return v
	}

	v, ok = cv.int64values[name]
	if !ok {
		return 0
	}
	return v
}

// GetBoolValue retrieve a bool constant value from the map
func (cv *ConstantVals) GetBoolValue(name ConstantName) bool {
	v, ok := boolOverrides[name]
	if ok {
		return v
	}
	v, ok = cv.boolValues[name]
	if !ok {
		return false
	}
	return v
}

// GetStringValue retrieve a string const value from the map
func (cv *ConstantVals) GetStringValue(name ConstantName) string {
	v, ok := stringOverrides[name]
	if ok {
		return v
	}
	v, ok = cv.stringValues[name]
	if ok {
		return v
	}
	return ""
}

func sortedConstantNames[T any](values map[ConstantName]T) []ConstantName {
	return slices.SortedFunc(maps.Keys(values), func(a, b ConstantName) int {
		return strings.Compare(a.String(), b.String())
	})
}

func (cv *ConstantVals) String() string {
	sb := strings.Builder{}
	for _, k := range sortedConstantNames(cv.int64values) {
		if overrideValue, ok := int64Overrides[k]; ok {
			fmt.Fprintf(&sb, "%s:%d\n", k, overrideValue)
			continue
		}
		fmt.Fprintf(&sb, "%s:%d\n", k, cv.int64values[k])
	}
	for _, k := range sortedConstantNames(cv.boolValues) {
		if overrideValue, ok := boolOverrides[k]; ok {
			sb.WriteString(fmt.Sprintf("%s:%v\n", k, overrideValue))
			continue
		}
		fmt.Fprintf(&sb, "%s:%v\n", k, cv.boolValues[k])
	}
	return sb.String()
}

type ConstantValsByKeyname struct {
	Int64Values  map[string]int64  `json:"int_64_values"`
	BoolValues   map[string]bool   `json:"bool_values"`
	StringValues map[string]string `json:"string_values"`
}

func (cv ConstantVals) GetConstantValsByKeyname() ConstantValsByKeyname {
	result := ConstantValsByKeyname{}
	result.Int64Values = make(map[string]int64)
	result.BoolValues = make(map[string]bool)
	result.StringValues = make(map[string]string)

	// analyze-ignore(map-iteration)
	for k, v := range cv.int64values {
		result.Int64Values[k.String()] = v
	}
	// analyze-ignore(map-iteration)
	for k, v := range int64Overrides {
		result.Int64Values[k.String()] = v
	}
	// analyze-ignore(map-iteration)
	for k, v := range cv.boolValues {
		result.BoolValues[k.String()] = v
	}
	// analyze-ignore(map-iteration)
	for k, v := range boolOverrides {
		result.BoolValues[k.String()] = v
	}
	// analyze-ignore(map-iteration)
	for k, v := range cv.stringValues {
		result.StringValues[k.String()] = v
	}
	// analyze-ignore(map-iteration)
	for k, v := range stringOverrides {
		result.StringValues[k.String()] = v
	}

	return result
}

// MarshalJSON marshal result to json format
func (cv ConstantVals) MarshalJSON() ([]byte, error) {
	result := cv.GetConstantValsByKeyname()
	return json.MarshalIndent(result, "", "	")
}
