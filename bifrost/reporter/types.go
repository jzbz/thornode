package reporter

import (
	"context"
	"math/big"

	"github.com/rs/zerolog"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// alias
type (
	ThorchainBridge = thorclient.ThorchainBridge
)

// ChainClient is the minimal client interface needed by the reporter package.
type ChainClient interface {
	GetHeight() (int64, error)
	GetBlockScannerHeight() (int64, error)
	GetGasEstimateForSolvency() cosmos.Uint
	GetAccount(poolPubKey common.PubKey, height *big.Int) (common.Account, error)
	// GetVaultAccount must be safe for concurrent calls: Collect reads several
	// vaults at once (see SolvencyReadLimiter and VaultAccountsReader).
	GetVaultAccount(vault ttypes.Vault, height *big.Int) (common.Account, error)
	GetChain() common.Chain
	GetConfig() config.BifrostChainConfiguration
	IsBlockScannerHealthy() bool
}

// VaultAccountsReader is implemented by a chain client that can read several
// vaults' accounts together, in one JSON-RPC batch say. Collect then reads all
// of a report's vaults with one GetVaultAccounts call instead of one
// GetVaultAccount call per vault.
type VaultAccountsReader interface {
	// GetVaultAccounts returns each vault's account at height and the error
	// for each vault it could not read, both aligned with vaults.
	GetVaultAccounts(vaults ttypes.Vaults, height *big.Int) ([]common.Account, []error)
}

// SolvencyReadLimiter is implemented by a chain client whose vault reads
// should overlap less than Collect's default of solvencyReadConcurrency, for
// example because they go to a node-local service with no round trip to
// overlap. Collect then reads at most SolvencyReadConcurrency() vaults at once
// (at least 1, at most the default).
type SolvencyReadLimiter interface {
	SolvencyReadConcurrency() int
}

type Dispatcher interface {
	// Process blocks until every report collected for height has been
	// attested or has failed, or until shutdown. Call it before scanning the
	// next block.
	Process(chain common.Chain, height int64)
}

// SolvencyAttester submits solvency reports through the observer attestation path.
// The unified reporter uses it to preserve the previous supermajority-gated
// observer behavior before a solvency report reaches THORChain.
type SolvencyAttester interface {
	AttestSolvency(ctx context.Context, solvency common.Solvency) error
}

type ReportBatch []common.Solvency

type triggeredFrom uint8

const (
	_ triggeredFrom = iota
	fromBlockScanner
	fromRunner
)

func (from triggeredFrom) String() string {
	switch from {
	case fromBlockScanner:
		return "block_scanner"
	case fromRunner:
		return "runner"
	default:
		return "unknown"
	}
}

type Reporter interface {
	String() string
	Collect(from triggeredFrom, height int64) (collectedMsgs ReportBatch, err error)
	// ShouldResolveHeight performs any trigger-only checks that can reject a
	// task before the dispatcher pays the cost of resolving a missing height.
	ShouldResolveHeight(from triggeredFrom) bool
	ShouldReport(from triggeredFrom, height int64) bool
}

type Reporters []Reporter

type baseReporter struct {
	logger          zerolog.Logger
	client          ChainClient
	thorchainBridge ThorchainBridge
}
