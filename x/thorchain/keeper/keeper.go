package keeper

import (
	"cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/blang/semver"
	"github.com/cosmos/cosmos-sdk/codec"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	kvTypes "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper/types"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type Keeper interface {
	Cdc() codec.BinaryCodec
	DeleteKey(ctx cosmos.Context, key []byte)
	GetVersion() semver.Version
	GetVersionWithCtx(ctx cosmos.Context) (semver.Version, bool)
	SetVersionWithCtx(ctx cosmos.Context, v semver.Version)
	GetMinJoinLast(ctx cosmos.Context) (semver.Version, int64)
	SetMinJoinLast(ctx cosmos.Context)
	GetKey(prefix kvTypes.DbPrefix, key string, other ...string) []byte
	GetRuneBalanceOfModule(ctx cosmos.Context, moduleName string) cosmos.Uint
	GetBalanceOfModule(ctx cosmos.Context, moduleName, denom string) cosmos.Uint
	SendFromModuleToModule(ctx cosmos.Context, from, to string, coin common.Coins) error
	SendFromAccountToModule(ctx cosmos.Context, from cosmos.AccAddress, to string, coin common.Coins) error
	SendFromModuleToAccount(ctx cosmos.Context, from string, to cosmos.AccAddress, coin common.Coins) error
	MintToModule(ctx cosmos.Context, module string, coin common.Coin) error
	BurnFromModule(ctx cosmos.Context, module string, coin common.Coin) error
	BurnEntireSynthSupply(ctx cosmos.Context, synthAsset common.Asset) (cosmos.Uint, error)
	MintAndSendToAccount(ctx cosmos.Context, to cosmos.AccAddress, coin common.Coin) error
	GetModuleAddress(module string) (common.Address, error)
	GetModuleAccAddress(module string) cosmos.AccAddress
	IsModuleAccount(ctx cosmos.Context, addr cosmos.AccAddress) bool
	GetBalance(ctx cosmos.Context, addr cosmos.AccAddress) cosmos.Coins
	GetBalanceOf(ctx cosmos.Context, addr cosmos.AccAddress, asset common.Asset) cosmos.Coin
	HasCoins(ctx cosmos.Context, addr cosmos.AccAddress, coins cosmos.Coins) bool
	GetAccount(ctx cosmos.Context, addr cosmos.AccAddress) cosmos.Account
	RagnarokAccount(ctx cosmos.Context, addr cosmos.AccAddress)

	// passthrough funcs
	SendCoins(ctx cosmos.Context, from, to cosmos.AccAddress, coins cosmos.Coins) error

	InvariantRoutes() []common.InvariantRoute

	GetConstants() constants.ConstantValues
	GetConfigInt64(ctx cosmos.Context, key constants.ConstantName) int64
	DollarConfigInRune(ctx cosmos.Context, key constants.ConstantName) cosmos.Uint

	GetNativeTxFee(ctx cosmos.Context) cosmos.Uint
	GetTHORNameRegisterFee(ctx cosmos.Context) cosmos.Uint
	GetTHORNamePerBlockFee(ctx cosmos.Context) cosmos.Uint
	GetTHORNameRefBlockFee(ctx cosmos.Context) cosmos.Uint

	DeductNativeTxFeeFromAccount(ctx cosmos.Context, acctAddr cosmos.AccAddress) error

	// Keeper Interfaces
	KeeperConfig
	KeeperPool
	KeeperLastHeight
	KeeperLiquidityProvider
	KeeperNodeAccount
	KeeperNodeBlame
	KeeperUpgrade
	KeeperObserver
	KeeperObservedTx
	KeeperTxOut
	KeeperLiquidityFees
	KeeperAffiliateLiquidityFees
	KeeperOutboundFees
	KeeperSwapSlip
	KeeperVault
	KeeperReserveContributors
	KeeperNetwork
	KeeperTss
	KeeperTssKeysignFail
	KeeperKeygen
	KeeperRagnarok
	KeeperErrataTx
	KeeperBanVoter
	KeeperSwapQueue
	KeeperAdvSwapQueues
	KeeperMimir
	KeeperNetworkFee
	KeeperObservedNetworkFeeVoter
	KeeperOracle
	KeeperChainContract
	KeeperSolvencyVoter
	KeeperTHORName
	KeeperReferenceMemo
	KeeperHalt
	KeeperAnchors
	KeeperStreamingSwap
	KeeperSwapperClout
	KeeperTradeAccount
	KeeperSecuredAsset
	KeeperRUNEPool
	KeeperAddrPubKey
	KeeperTCYClaimer
	KeeperTCYStaker
	KeeperVolume
	KeeperPOLReserve
	KeeperStableReserve
	KeeperXMRSpentOutputRefs
	KeeperSolVaultNonce
	KeeperDynamicFee
	KeeperObservationTally
}

type KeeperConfig interface {
	GetConstants() constants.ConstantValues
	GetConfigInt64(ctx cosmos.Context, key constants.ConstantName) int64
	GetConfigInt64Ref(ctx cosmos.Context, key constants.ConstantName) int64
	GetBlockTimeMs(ctx cosmos.Context) int64
	GetBlockTimeChange(ctx cosmos.Context) (height, prevMs int64)
	GetBlockTimeHistory(ctx cosmos.Context) constants.BlockTimeHistory
	SetBlockTimeHistory(ctx cosmos.Context, ms int64, history constants.BlockTimeHistory)
	RefWindowStart(ctx cosmos.Context, refBlocks int64) int64
	RefWindowEnd(ctx cosmos.Context, refBlocks int64) int64
	RefBlocksSince(ctx cosmos.Context, height int64) int64
	RefHeightAfter(ctx cosmos.Context, from, refBlocks int64) int64
	UpdateBlockTime(ctx cosmos.Context)
	ScaleConfigInt64(ctx cosmos.Context, key constants.ConstantName, v int64) int64
	RefBlocks(ctx cosmos.Context, refBlocks int64) int64
}

type KeeperPool interface {
	GetPoolIterator(ctx cosmos.Context) cosmos.Iterator
	GetPool(ctx cosmos.Context, asset common.Asset) (Pool, error)
	GetPools(ctx cosmos.Context) (Pools, error)
	SetPool(ctx cosmos.Context, pool Pool) error
	PoolExist(ctx cosmos.Context, asset common.Asset) bool
	RemovePool(ctx cosmos.Context, asset common.Asset)
	SetPoolLUVI(ctx cosmos.Context, asset common.Asset, luvi cosmos.Uint)
	GetPoolLUVI(ctx cosmos.Context, asset common.Asset) (cosmos.Uint, error)
	GetPoolLuviAccumulator(ctx cosmos.Context, asset common.Asset) (types.PoolLuvi, bool, error)
	SetPoolLuviAccumulator(ctx cosmos.Context, record types.PoolLuvi)
	RemovePoolLuviAccumulator(ctx cosmos.Context, asset common.Asset)
}

type KeeperLastHeight interface {
	SetLastSignedHeight(ctx cosmos.Context, height int64) error
	GetLastSignedHeight(ctx cosmos.Context) (int64, error)
	SetLastChainHeight(ctx cosmos.Context, chain common.Chain, height int64) error
	ForceSetLastChainHeight(ctx cosmos.Context, chain common.Chain, height int64)
	GetLastChainHeight(ctx cosmos.Context, chain common.Chain) (int64, error)
	GetLastChainHeights(ctx cosmos.Context) (map[common.Chain]int64, error)
	SetLastObserveHeight(ctx cosmos.Context, chain common.Chain, address cosmos.AccAddress, height int64) error
	ForceSetLastObserveHeight(ctx cosmos.Context, chain common.Chain, address cosmos.AccAddress, height int64)
	GetLastObserveHeight(ctx cosmos.Context, address cosmos.AccAddress) ([]kvTypes.ChainHeight, error)
	SetChainDroppedHeight(ctx cosmos.Context, chain common.Chain, height int64)
	GetChainDroppedHeight(ctx cosmos.Context, chain common.Chain) (int64, error)
	GetChainDroppedHeights(ctx cosmos.Context) ([]kvTypes.ChainHeight, error)
}

type KeeperObservationTally interface {
	QueueObservationTally(ctx cosmos.Context, entry kvTypes.ObservationTallyEntry)
	PopObservationTallies(ctx cosmos.Context, height int64) ([]kvTypes.ObservationTallyEntry, error)
	AddObservationTally(ctx cosmos.Context, chain common.Chain, units int64, missed, unscored []cosmos.AccAddress)
	GetObservationTally(ctx cosmos.Context, addr cosmos.AccAddress, chain common.Chain) (int64, int64, error)
	GetObservationTallies(ctx cosmos.Context, addr cosmos.AccAddress) ([]kvTypes.ObservationTally, error)
	ResetObservationTally(ctx cosmos.Context, addr cosmos.AccAddress) error
	ClearObservationTally(ctx cosmos.Context, addr cosmos.AccAddress)
	HalveObservationTallies(ctx cosmos.Context) error
	GetObservationGuardSince(ctx cosmos.Context, chain common.Chain) (int64, error)
	SetObservationGuardSince(ctx cosmos.Context, chain common.Chain, height int64)
	GetObservationGuardChains(ctx cosmos.Context) (common.Chains, error)
	GetObservationGuardFullAt(ctx cosmos.Context, chain common.Chain) (int64, error)
	SetObservationGuardFullAt(ctx cosmos.Context, chain common.Chain, height int64)
}

type KeeperSwapperClout interface {
	GetSwapperClout(ctx cosmos.Context, addr common.Address) (SwapperClout, error)
	SetSwapperClout(ctx cosmos.Context, record SwapperClout) error
	GetSwapperCloutIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperStreamingSwap interface {
	GetStreamingSwapIterator(ctx cosmos.Context) cosmos.Iterator
	SetStreamingSwap(ctx cosmos.Context, _ StreamingSwap)
	GetStreamingSwap(ctx cosmos.Context, _ common.TxID) (StreamingSwap, error)
	StreamingSwapExists(ctx cosmos.Context, _ common.TxID) bool
	RemoveStreamingSwap(ctx cosmos.Context, _ common.TxID)
}

type KeeperLiquidityProvider interface {
	GetLiquidityProviderIterator(ctx cosmos.Context, _ common.Asset) cosmos.Iterator
	GetLiquidityProvider(ctx cosmos.Context, asset common.Asset, addr common.Address) (LiquidityProvider, error)
	SetLiquidityProvider(ctx cosmos.Context, lp LiquidityProvider)
	RemoveLiquidityProvider(ctx cosmos.Context, lp LiquidityProvider)
	GetTotalSupply(ctx cosmos.Context, asset common.Asset) cosmos.Uint
}

type KeeperNodeAccount interface {
	TotalActiveValidators(ctx cosmos.Context) (int, error)
	ListValidatorsWithBond(ctx cosmos.Context) (NodeAccounts, error)
	ListValidatorsByStatus(ctx cosmos.Context, status NodeStatus) (NodeAccounts, error)
	ListActiveValidators(ctx cosmos.Context) (NodeAccounts, error)
	CountActiveValidators(ctx cosmos.Context) (int, error)
	ListActiveValidatorsUpTo(ctx cosmos.Context, n int) (NodeAccounts, error)
	GetLowestActiveVersion(ctx cosmos.Context) semver.Version
	GetMinJoinVersion(ctx cosmos.Context) semver.Version
	GetNodeAccount(ctx cosmos.Context, addr cosmos.AccAddress) (NodeAccount, error)
	GetNodeAccountByPubKey(ctx cosmos.Context, pk common.PubKey) (NodeAccount, error)
	SetNodeAccount(ctx cosmos.Context, na NodeAccount) error
	EnsureNodeKeysUnique(ctx cosmos.Context, consensusPubKey string, pubKeys common.PubKeySet) error
	GetNodeAccountIterator(ctx cosmos.Context) cosmos.Iterator
	GetNodeAccountSlashPoints(_ cosmos.Context, _ cosmos.AccAddress) (int64, error)
	SetNodeAccountSlashPoints(_ cosmos.Context, _ cosmos.AccAddress, _ int64)
	IncNodeAccountSlashPoints(_ cosmos.Context, _ cosmos.AccAddress, _ int64) error
	DecNodeAccountSlashPoints(_ cosmos.Context, _ cosmos.AccAddress, _ int64) error
	ResetNodeAccountSlashPoints(_ cosmos.Context, _ cosmos.AccAddress)
	GetNodeAccountJail(ctx cosmos.Context, addr cosmos.AccAddress) (Jail, error)
	SetNodeAccountJail(ctx cosmos.Context, addr cosmos.AccAddress, height int64, reason string) error
	ReleaseNodeAccountFromJail(ctx cosmos.Context, addr cosmos.AccAddress) error
	SetBondProviders(ctx cosmos.Context, _ BondProviders) error
	GetBondProviders(ctx cosmos.Context, add cosmos.AccAddress) (BondProviders, error)
	DeductNativeTxFeeFromBond(ctx cosmos.Context, nodeAddr cosmos.AccAddress) error
	RemoveLowBondValidatorAccounts(ctx cosmos.Context) error
}

type KeeperNodeBlame interface {
	GetNodeBlameRecord(ctx cosmos.Context, addr cosmos.AccAddress) (types.NodeBlameRecord, error)
	SetNodeBlameRecord(ctx cosmos.Context, record types.NodeBlameRecord) error
	IncrementKeygenBlame(ctx cosmos.Context, addr cosmos.AccAddress) error
	IncrementKeysignBlame(ctx cosmos.Context, addr cosmos.AccAddress) error
	CalculateKeygenPenaltyMultiplier(ctx cosmos.Context, addr cosmos.AccAddress) (int64, error)
	GetNodeBlameIterator(ctx cosmos.Context) cosmos.Iterator
	ResetSinceChurnCountersForMembers(ctx cosmos.Context, members []cosmos.AccAddress) error
	ResetAllSinceChurnCounters(ctx cosmos.Context) error
}

type KeeperUpgrade interface {
	// mutative methods
	ProposeUpgrade(ctx cosmos.Context, name string, upgrade types.UpgradeProposal) error
	ApproveUpgrade(ctx cosmos.Context, addr cosmos.AccAddress, name string)
	RejectUpgrade(ctx cosmos.Context, addr cosmos.AccAddress, name string)
	RemoveExpiredUpgradeProposals(ctx cosmos.Context) error

	// query methods
	GetProposedUpgrade(ctx cosmos.Context, name string) (*types.UpgradeProposal, error)
	GetUpgradeVote(ctx cosmos.Context, addr cosmos.AccAddress, name string) (bool, error)
	GetUpgradeProposalIterator(ctx cosmos.Context) cosmos.Iterator
	GetUpgradeVoteIterator(ctx cosmos.Context, name string) cosmos.Iterator

	// x/upgrade module methods
	GetUpgradePlan(ctx cosmos.Context) (upgradetypes.Plan, error)
	ScheduleUpgrade(ctx cosmos.Context, plan upgradetypes.Plan) error
	ClearUpgradePlan(ctx cosmos.Context) error
	GetModuleConsensusVersion(ctx cosmos.Context, module string) (uint64, error)
}

type KeeperObserver interface {
	GetObservingAddresses(ctx cosmos.Context) ([]cosmos.AccAddress, error)
	AddObservingAddresses(ctx cosmos.Context, inAddresses []cosmos.AccAddress) error
	ClearObservingAddresses(ctx cosmos.Context)
}

type KeeperObservedTx interface {
	SetObservedTxInVoter(ctx cosmos.Context, tx ObservedTxVoter)
	GetObservedTxInVoterIterator(ctx cosmos.Context) cosmos.Iterator
	GetObservedTxInVoter(ctx cosmos.Context, hash common.TxID) (ObservedTxVoter, error)
	SetObservedTxOutVoter(ctx cosmos.Context, tx ObservedTxVoter)
	GetObservedTxOutVoterIterator(ctx cosmos.Context) cosmos.Iterator
	GetObservedTxOutVoter(ctx cosmos.Context, hash common.TxID) (ObservedTxVoter, error)
	SetObservedLink(ctx cosmos.Context, _, _ common.TxID)
	GetObservedLink(ctx cosmos.Context, inhash common.TxID) []common.TxID
	SetDepositNotPooled(ctx cosmos.Context, txID common.TxID, coin common.Coin)
	GetDepositNotPooled(ctx cosmos.Context, txID common.TxID, asset common.Asset) cosmos.Uint
	SetRefundCleanup(ctx cosmos.Context, key string)
	HasRefundCleanup(ctx cosmos.Context, key string) bool
	PruneRefundCleanups(ctx cosmos.Context)
}

type KeeperTxOut interface {
	SetTxOut(ctx cosmos.Context, blockOut *TxOut) error
	AppendTxOut(ctx cosmos.Context, height int64, item TxOutItem) error
	ClearTxOut(ctx cosmos.Context, height int64) error
	GetTxOutIterator(ctx cosmos.Context) cosmos.Iterator
	GetTxOut(ctx cosmos.Context, height int64) (*TxOut, error)
	GetTxOutValue(ctx cosmos.Context, height int64) (cosmos.Uint, cosmos.Uint, error)
	GetTOIsValue(ctx cosmos.Context, tois ...TxOutItem) (cosmos.Uint, cosmos.Uint)
}

type KeeperLiquidityFees interface {
	AddToLiquidityFees(ctx cosmos.Context, asset common.Asset, fee cosmos.Uint) error
	GetTotalLiquidityFees(ctx cosmos.Context, height uint64) (cosmos.Uint, error)
	GetPoolLiquidityFees(ctx cosmos.Context, height uint64, asset common.Asset) (cosmos.Uint, error)
	GetRollingPoolLiquidityFee(ctx cosmos.Context, asset common.Asset) (uint64, error)
	ResetRollingPoolLiquidityFee(ctx cosmos.Context, asset common.Asset)
	SavePrevCyclePoolLiquidityFee(ctx cosmos.Context, asset common.Asset, fee uint64)
	GetPrevCyclePoolLiquidityFee(ctx cosmos.Context, asset common.Asset) (uint64, error)
	GetEffectivePoolLiquidityFee(ctx cosmos.Context, asset common.Asset) (uint64, error)
	GetPOLCycleLiquidityFee(ctx cosmos.Context, asset common.Asset) (uint64, error)
	ResetPOLCycleLiquidityFees(ctx cosmos.Context)
}

// AffiliateLiquidityFee is a single accumulator entry returned by
// GetAffiliateLiquidityFees, sorted by Thorname.
type AffiliateLiquidityFee struct {
	Thorname string
	Fee      cosmos.Uint
}

// KeeperAffiliateLiquidityFees is the per-block REVSHARE accumulator surface.
//
// CONSENSUS-CRITICAL: GetAffiliateLiquidityFees MUST return a slice (not a map)
// sorted by Thorname. The end-of-block payout loop in NetworkMgr.processRevShare
// iterates the result in slice order and emits rev_share events in that order;
// any non-deterministic ordering would diverge state across nodes. Returning
// `map[string]cosmos.Uint` would silently break consensus because Go map
// iteration is randomized — do not change the return type.
type KeeperAffiliateLiquidityFees interface {
	AddAffiliateLiquidityFee(ctx cosmos.Context, thorname string, fee cosmos.Uint) error
	GetAffiliateLiquidityFees(ctx cosmos.Context) []AffiliateLiquidityFee
	DeleteAffiliateLiquidityFees(ctx cosmos.Context)
}

type KeeperOutboundFees interface {
	AddToOutboundFeeWithheldRune(ctx cosmos.Context, outAsset common.Asset, withheld cosmos.Uint) error
	AddToOutboundFeeSpentRune(ctx cosmos.Context, outAsset common.Asset, spent cosmos.Uint) error
	GetOutboundFeeWithheldRune(ctx cosmos.Context, outAsset common.Asset) (cosmos.Uint, error)
	GetOutboundFeeWithheldRuneIterator(ctx cosmos.Context) cosmos.Iterator
	GetOutboundFeeSpentRune(ctx cosmos.Context, outAsset common.Asset) (cosmos.Uint, error)
	GetOutboundFeeSpentRuneIterator(ctx cosmos.Context) cosmos.Iterator
	GetOutboundTxFee(ctx cosmos.Context) cosmos.Uint
	GetSurplusForTargetMultiplier(ctx cosmos.Context, targetMultiplierBps cosmos.Uint) cosmos.Uint
}

type KeeperSwapSlip interface {
	AddToSwapSlip(ctx cosmos.Context, asset common.Asset, amt cosmos.Int) error
	GetRollupCount(ctx cosmos.Context, asset common.Asset) (int64, error)
	RollupSwapSlip(ctx cosmos.Context, blockCount int64, _ common.Asset) (cosmos.Int, error)
	GetCurrentRollup(ctx cosmos.Context, asset common.Asset) (int64, error)
	SetCurrentRollup(ctx cosmos.Context, asset common.Asset, val int64)
	GetLongRollup(ctx cosmos.Context, asset common.Asset) (int64, error)
	SetLongRollup(ctx cosmos.Context, asset common.Asset, slip int64)
	GetPoolSwapSlip(ctx cosmos.Context, height int64, asset common.Asset) (cosmos.Int, error)
	DeletePoolSwapSlip(ctx cosmos.Context, height int64, asset common.Asset)
	GetSwapSlipSnapShot(ctx cosmos.Context, asset common.Asset, height int64) (int64, error)
	SetSwapSlipSnapShot(ctx cosmos.Context, asset common.Asset, height, currRollup int64)
	GetSwapSlipSnapShotIterator(ctx cosmos.Context, asset common.Asset) cosmos.Iterator
}

type KeeperTradeAccount interface {
	GetTradeAccount(ctx cosmos.Context, addr cosmos.AccAddress, asset common.Asset) (TradeAccount, error)
	SetTradeAccount(ctx cosmos.Context, record TradeAccount)
	RemoveTradeAccount(ctx cosmos.Context, record TradeAccount)
	GetTradeAccountIterator(ctx cosmos.Context) cosmos.Iterator
	GetTradeAccountIteratorWithAddress(ctx cosmos.Context, addr cosmos.AccAddress) cosmos.Iterator
	GetTradeUnit(ctx cosmos.Context, asset common.Asset) (TradeUnit, error)
	SetTradeUnit(ctx cosmos.Context, unit TradeUnit)
	GetTradeUnitIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperSecuredAsset interface {
	GetSecuredAsset(ctx cosmos.Context, asset common.Asset) (SecuredAsset, error)
	SetSecuredAsset(ctx cosmos.Context, unit SecuredAsset)
	GetSecuredAssetIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperRUNEPool interface {
	GetRUNEPool(ctx cosmos.Context) (RUNEPool, error)
	SetRUNEPool(ctx cosmos.Context, pool RUNEPool)
	GetRUNEProviderIterator(ctx cosmos.Context) cosmos.Iterator
	GetRUNEProvider(ctx cosmos.Context, addr cosmos.AccAddress) (RUNEProvider, error)
	SetRUNEProvider(ctx cosmos.Context, rp RUNEProvider)
	RemoveRUNEProvider(ctx cosmos.Context, rp RUNEProvider)
}

type KeeperVault interface {
	GetVaultIterator(ctx cosmos.Context) cosmos.Iterator
	VaultExists(ctx cosmos.Context, pk common.PubKey) bool
	SetVault(ctx cosmos.Context, vault Vault) error
	GetVault(ctx cosmos.Context, pk common.PubKey) (Vault, error)
	HasValidVaultPools(ctx cosmos.Context) (bool, error)
	GetAsgardVaults(ctx cosmos.Context) (Vaults, error)
	GetAsgardVaultsByStatus(_ cosmos.Context, _ VaultStatus) (Vaults, error)
	GetLeastSecure(_ cosmos.Context, _ Vaults, _ int64) Vault
	GetMostSecure(_ cosmos.Context, _ Vaults, _ int64) Vault
	GetMostSecureStrict(_ cosmos.Context, _ Vaults, _ int64) Vault
	SortBySecurity(_ cosmos.Context, _ Vaults, _ int64) Vaults
	GetPendingOutbounds(_ cosmos.Context, _ common.Asset) []TxOutItem
	GetPendingOutboundsByChain(_ cosmos.Context, _ common.Chain) []TxOutItem
	DeleteVault(ctx cosmos.Context, pk common.PubKey) error
	RemoveFromAsgardIndex(ctx cosmos.Context, pubkey common.PubKey) error
}

type KeeperXMRSpentOutputRefs interface {
	SetXMRSpentOutputRefs(ctx cosmos.Context, vaultPubKey common.PubKey, spendTxHash common.TxID, refs []common.OutputRef, observedHeight, finalisedHeight int64) error
	GetXMRSpentOutputRefs(ctx cosmos.Context, vaultPubKey common.PubKey) ([]common.OutputRef, error)
}

type KeeperSolVaultNonce interface {
	SetSolVaultNonce(ctx cosmos.Context, record SolVaultNonce)
	GetSolVaultNonce(ctx cosmos.Context, vaultPubKey common.PubKey) (SolVaultNonce, bool, error)
	GetSolVaultNonceIterator(ctx cosmos.Context) cosmos.Iterator
	SetSolNonceAttestVoter(ctx cosmos.Context, voter SolNonceAttestVoter)
	GetSolNonceAttestVoter(ctx cosmos.Context, vaultPubKey common.PubKey, nonceAccount, nonce string, lastTx common.TxID, slot int64) (SolNonceAttestVoter, error)
}

type KeeperReserveContributors interface {
	AddPoolFeeToReserve(ctx cosmos.Context, fee cosmos.Uint) error
	AddBondFeeToReserve(ctx cosmos.Context, fee cosmos.Uint) error
}

// KeeperNetwork func to access network data in key value store
type KeeperNetwork interface {
	GetNetwork(ctx cosmos.Context) (Network, error)
	SetNetwork(ctx cosmos.Context, data Network) error
	GetPOL(ctx cosmos.Context) (ProtocolOwnedLiquidity, error)
	SetPOL(ctx cosmos.Context, data ProtocolOwnedLiquidity) error
}

// KeeperPOLReserve func to access POL reserve deposit data in key value store
type KeeperPOLReserve interface {
	GetPOLReserveDeposit(ctx cosmos.Context, asset common.Asset) (POLReserveDeposit, error)
	SetPOLReserveDeposit(ctx cosmos.Context, data POLReserveDeposit) error
	GetPOLReserveDepositIterator(ctx cosmos.Context) cosmos.Iterator
	IsPOLReserveEligiblePool(ctx cosmos.Context, asset common.Asset) bool
	GetPOLReserveTarget(ctx cosmos.Context) (common.Asset, bool, error)
	SetPOLReserveTarget(ctx cosmos.Context, asset common.Asset)
	ClearPOLReserveTarget(ctx cosmos.Context)
	GetPOLReserveDrainState(ctx cosmos.Context) (common.Asset, cosmos.Uint, bool, error)
	SetPOLReserveDrainState(ctx cosmos.Context, asset common.Asset, owed cosmos.Uint)
	ClearPOLReserveDrainState(ctx cosmos.Context)
}

type KeeperStableReserve interface {
	GetStableReserveCredit(ctx cosmos.Context, asset common.Asset, addr common.Address) (cosmos.Uint, error)
	SetStableReserveCredit(ctx cosmos.Context, asset common.Asset, addr common.Address, amount cosmos.Uint) error
	GetStableReserveCreditIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperTss interface {
	SetTssVoter(_ cosmos.Context, tss TssVoter)
	GetTssVoterIterator(_ cosmos.Context) cosmos.Iterator
	GetTssVoter(_ cosmos.Context, _ string) (TssVoter, error)
	SetTssKeygenMetric(_ cosmos.Context, metric *TssKeygenMetric)
	GetTssKeygenMetric(_ cosmos.Context, key common.PubKey) (*TssKeygenMetric, error)
	SetTssKeysignMetric(_ cosmos.Context, metric *TssKeysignMetric)
	GetTssKeysignMetric(_ cosmos.Context, txID common.TxID) (*TssKeysignMetric, error)
	GetLatestTssKeysignMetric(_ cosmos.Context) (*TssKeysignMetric, error)
	SetLastKeygenChains(_ cosmos.Context, _ cosmos.AccAddress, _ common.Chains, _ int64)
	GetLastKeygenChains(_ cosmos.Context, _ cosmos.AccAddress) (int64, common.Chains, error)
	SetChainSetStall(_ cosmos.Context, _ common.Chain, _ int64)
	GetChainSetStalls(_ cosmos.Context, _ int64) (common.Chains, error)
}

type KeeperTssKeysignFail interface {
	SetTssKeysignFailVoter(_ cosmos.Context, tss TssKeysignFailVoter) error
	GetTssKeysignFailVoter(_ cosmos.Context, _ string) (TssKeysignFailVoter, error)
}

type KeeperKeygen interface {
	SetKeygenBlock(ctx cosmos.Context, keygenBlock KeygenBlock)
	GetKeygenBlockIterator(ctx cosmos.Context) cosmos.Iterator
	GetKeygenBlock(ctx cosmos.Context, height int64) (KeygenBlock, error)
}

type KeeperBanVoter interface {
	SetBanVoter(_ cosmos.Context, _ BanVoter)
	GetBanVoter(_ cosmos.Context, _ cosmos.AccAddress) (BanVoter, error)
	GetBanVoterIterator(_ cosmos.Context) cosmos.Iterator
}

type KeeperRagnarok interface {
	RagnarokInProgress(_ cosmos.Context) bool
	GetRagnarokBlockHeight(_ cosmos.Context) (int64, error)
	SetRagnarokBlockHeight(_ cosmos.Context, _ int64)
	GetRagnarokNth(_ cosmos.Context) (int64, error)
	SetRagnarokNth(_ cosmos.Context, _ int64)
	GetRagnarokPending(_ cosmos.Context) (int64, error)
	SetRagnarokPending(_ cosmos.Context, _ int64)
	GetRagnarokWithdrawPosition(ctx cosmos.Context) (RagnarokWithdrawPosition, error)
	SetRagnarokWithdrawPosition(ctx cosmos.Context, position RagnarokWithdrawPosition)
	SetPoolRagnarokStart(ctx cosmos.Context, asset common.Asset)
	GetPoolRagnarokStart(ctx cosmos.Context, asset common.Asset) (int64, error)
	DeletePoolRagnarokStart(ctx cosmos.Context, asset common.Asset)
	IsRagnarok(ctx cosmos.Context, assets []common.Asset) bool
}

type KeeperErrataTx interface {
	SetErrataTxVoter(_ cosmos.Context, _ ErrataTxVoter)
	GetErrataTxVoterIterator(_ cosmos.Context) cosmos.Iterator
	GetErrataTxVoter(_ cosmos.Context, _ common.TxID, _ common.Chain) (ErrataTxVoter, error)
}

type KeeperSwapQueue interface {
	SetSwapQueueItem(ctx cosmos.Context, msg MsgSwap, i int) error
	GetSwapQueueIterator(ctx cosmos.Context) cosmos.Iterator
	GetSwapQueueItem(ctx cosmos.Context, txID common.TxID, i int) (MsgSwap, error)
	HasSwapQueueItem(ctx cosmos.Context, txID common.TxID, i int) bool
	RemoveSwapQueueItem(ctx cosmos.Context, txID common.TxID, i int)
}

type KeeperAdvSwapQueues interface {
	AdvSwapQueueEnabled(ctx cosmos.Context) bool
	SetAdvSwapQueueItem(ctx cosmos.Context, msg MsgSwap) error
	SetAdvSwapQueueItemState(ctx cosmos.Context, msg MsgSwap) error
	GetAdvSwapQueueItemIterator(ctx cosmos.Context) cosmos.Iterator
	GetAdvSwapQueueItem(ctx cosmos.Context, txID common.TxID, index int) (MsgSwap, error)
	HasAdvSwapQueueItem(ctx cosmos.Context, txID common.TxID, index int) bool
	RemoveAdvSwapQueueItem(ctx cosmos.Context, txID common.TxID, index int) error
	RemoveAdvSwapQueueItemMsg(ctx cosmos.Context, msg MsgSwap) error
	GetAdvSwapQueueIndexIterator(_ cosmos.Context, _ types.SwapType, _, _ common.Asset) cosmos.Iterator
	GetAdvSwapQueueLimitIndexIterator(ctx cosmos.Context) cosmos.Iterator
	ClearAdvSwapQueueIndexes(ctx cosmos.Context)
	AdvSwapQueueIndexesEmpty(ctx cosmos.Context) bool
	SetAdvSwapQueueIndex(_ cosmos.Context, _ MsgSwap) error
	GetAdvSwapQueueIndex(_ cosmos.Context, _ MsgSwap) ([]types.AdvSwapQueueIndexItem, error)
	HasAdvSwapQueueIndex(_ cosmos.Context, _ MsgSwap) (bool, error)
	RemoveAdvSwapQueueIndex(_ cosmos.Context, _ MsgSwap) error
	RemoveMarketAdvSwapQueueIndexEntry(_ cosmos.Context, _ common.TxID, _ int) error
	RemoveLimitAdvSwapQueueIndexEntry(_ cosmos.Context, _ []byte, _ common.TxID, _ int) error
	SetLimitSwapTTL(ctx cosmos.Context, blockHeight int64, txHashes []common.TxID) error
	GetLimitSwapTTL(ctx cosmos.Context, blockHeight int64) ([]common.TxID, error)
	RemoveLimitSwapTTL(ctx cosmos.Context, blockHeight int64)
	AddToLimitSwapTTL(ctx cosmos.Context, blockHeight int64, txHash common.TxID) error
}

type KeeperMimir interface {
	GetMimir(_ cosmos.Context, key string) (int64, error)
	GetMimirWithRef(_ cosmos.Context, template string, ref ...any) (int64, error)
	SetMimir(_ cosmos.Context, key string, value int64)
	GetNodeMimirs(ctx cosmos.Context, key string) (NodeMimirs, error)
	SetNodeMimir(_ cosmos.Context, key string, value int64, acc cosmos.AccAddress) error
	DeleteNodeMimirs(ctx cosmos.Context, key string)
	PurgeOperationalNodeMimirs(ctx cosmos.Context)
	GetMimirIterator(ctx cosmos.Context) cosmos.Iterator
	ListMimirsWithPrefix(ctx cosmos.Context, prefix string) ([]Mimir, error)
	GetNodeMimirIterator(ctx cosmos.Context) cosmos.Iterator
	DeleteMimir(_ cosmos.Context, key string) error
	GetNodePauseChain(ctx cosmos.Context, acc cosmos.AccAddress) int64
	SetNodePauseChain(ctx cosmos.Context, acc cosmos.AccAddress)
}

type KeeperNetworkFee interface {
	GetNetworkFee(ctx cosmos.Context, chain common.Chain) (NetworkFee, error)
	SaveNetworkFee(ctx cosmos.Context, chain common.Chain, networkFee NetworkFee) error
	GetNetworkFeeIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperObservedNetworkFeeVoter interface {
	SetObservedNetworkFeeVoter(ctx cosmos.Context, networkFeeVoter ObservedNetworkFeeVoter)
	GetObservedNetworkFeeVoterIterator(ctx cosmos.Context) cosmos.Iterator
	SetLatestObservedNetworkFeeVoterID(ctx cosmos.Context, chain common.Chain, id string)
	GetLatestObservedNetworkFeeVoter(ctx cosmos.Context, chain common.Chain) (ObservedNetworkFeeVoter, bool, error)
	GetLatestObservedNetworkFeeVoters(ctx cosmos.Context) ([]ObservedNetworkFeeVoter, error)
	GetObservedNetworkFeeVoter(ctx cosmos.Context, height int64, chain common.Chain, rate, size int64) (ObservedNetworkFeeVoter, error)
}

type KeeperChainContract interface {
	SetChainContract(ctx cosmos.Context, cc ChainContract)
	GetChainContract(ctx cosmos.Context, chain common.Chain) (ChainContract, error)
	GetChainContracts(ctx cosmos.Context, chains common.Chains) []ChainContract
	GetChainContractIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperSolvencyVoter interface {
	SetSolvencyVoter(_ cosmos.Context, _ SolvencyVoter)
	GetSolvencyVoter(_ cosmos.Context, _ common.TxID, _ common.Chain) (SolvencyVoter, error)
	GetSolvencyVoterQuota(ctx cosmos.Context, chain common.Chain, signer cosmos.AccAddress) (window, used uint64, err error)
	SetSolvencyVoterQuota(ctx cosmos.Context, chain common.Chain, signer cosmos.AccAddress, window, used uint64)
}

type KeeperOracle interface {
	SetPrice(ctx cosmos.Context, oraclePrice OraclePrice) error
	GetPrice(ctx cosmos.Context, symbol string) (OraclePrice, error)
	DelPrice(ctx cosmos.Context, symbol string)
	GetPriceIterator(ctx cosmos.Context) cosmos.Iterator
}

type KeeperVolume interface {
	GetVolumeBucket(ctx cosmos.Context, pool common.Asset, index int64) (VolumeBucket, error)
	SetVolumeBucket(ctx cosmos.Context, bucket VolumeBucket) error
	GetVolumeBucketIterator(ctx cosmos.Context, pool common.Asset) cosmos.Iterator
	GetVolume(ctx cosmos.Context, pool common.Asset) (Volume, error)
	SetVolume(ctx cosmos.Context, volume Volume) error
}

type KeeperDynamicFee interface {
	GetDynamicFeeRecord(ctx cosmos.Context, thorname, pairAssetA, pairAssetB string) (DynamicFeeRecord, error)
	SetDynamicFeeRecord(ctx cosmos.Context, record DynamicFeeRecord) error
	DeleteDynamicFeeRecord(ctx cosmos.Context, thorname, pairAssetA, pairAssetB string) error
	GetDynamicFeeRecordIterator(ctx cosmos.Context) cosmos.Iterator
	GetDynamicFeeRecordIteratorForThorname(ctx cosmos.Context, thorname string) cosmos.Iterator
	GetDynamicFeeAccumulator(ctx cosmos.Context, thorname, pairAssetA, pairAssetB string) (DynamicFeeAccumulator, error)
	SetDynamicFeeAccumulator(ctx cosmos.Context, acc DynamicFeeAccumulator) error
	DeleteDynamicFeeAccumulator(ctx cosmos.Context, thorname, pairAssetA, pairAssetB string) error
	GetDynamicFeeAccumulatorIterator(ctx cosmos.Context) cosmos.Iterator
	GetDynamicFeePoolAccumulator(ctx cosmos.Context, pairAssetA, pairAssetB string) (DynamicFeePoolAccumulator, error)
	SetDynamicFeePoolAccumulator(ctx cosmos.Context, acc DynamicFeePoolAccumulator) error
	DeleteDynamicFeePoolAccumulator(ctx cosmos.Context, pairAssetA, pairAssetB string) error
	GetDynamicFeePoolAccumulatorIterator(ctx cosmos.Context) cosmos.Iterator
	DeleteAllDynamicFeeStateForThorname(ctx cosmos.Context, thorname string) error
	GetRemovedDynamicFeeWhitelistThornames(ctx cosmos.Context) []string
	GetLastObservedDynamicFeeEpochBlocks(ctx cosmos.Context) (int64, error)
	SetLastObservedDynamicFeeEpochBlocks(ctx cosmos.Context, value int64)
}

type KeeperReferenceMemo interface {
	ReferenceMemoExists(ctx cosmos.Context, _ common.Asset, _ string) bool
	GetReferenceMemo(ctx cosmos.Context, _ common.Asset, _ string) (ReferenceMemo, error)
	GetReferenceMemoByTxnHash(ctx cosmos.Context, _ common.TxID) (ReferenceMemo, error)
	SetReferenceMemo(ctx cosmos.Context, _ ReferenceMemo)
	GetReferenceMemoIterator(ctx cosmos.Context) cosmos.Iterator
	DeleteReferenceMemo(ctx cosmos.Context, _ common.Asset, _ string) error
	GetLastReferenceNumber(ctx cosmos.Context, _ common.Asset) string
	SetLastReferenceNumber(ctx cosmos.Context, _ common.Asset, _ string)
	GetReferenceMemoWindow(ctx cosmos.Context, _ common.Asset) (start, cur, prev, width int64)
	SetReferenceMemoWindow(ctx cosmos.Context, _ common.Asset, start, cur, prev, width int64)
}

// NewKeeper creates new instances of the thorchain Keeper
type KeeperTHORName interface {
	THORNameExists(ctx cosmos.Context, _ string) bool
	GetTHORName(ctx cosmos.Context, _ string) (THORName, error)
	GetTHORNameRecord(ctx cosmos.Context, _ string) (THORName, error)
	SetTHORName(ctx cosmos.Context, name THORName)
	GetTHORNameIterator(ctx cosmos.Context) cosmos.Iterator
	DeleteTHORName(ctx cosmos.Context, _ string) error
	SetAffiliateCollector(_ cosmos.Context, _ AffiliateFeeCollector) error
	GetAffiliateCollector(_ cosmos.Context, _ string) (AffiliateFeeCollector, error)
	GetAffiliateCollectorIterator(_ cosmos.Context) cosmos.Iterator
	GetAffiliateCollectors(_ cosmos.Context) ([]AffiliateFeeCollector, error)
}

type KeeperHalt interface {
	IsTradingHalt(ctx cosmos.Context, msg cosmos.Msg) bool
	IsNewSwapHalted(ctx cosmos.Context, source, target common.Asset) bool
	IsChainNewSwapHalted(ctx cosmos.Context, chain common.Chain) bool
	IsGlobalTradingHalted(ctx cosmos.Context) bool
	IsChainTradingHalted(ctx cosmos.Context, chain common.Chain) bool
	IsChainHalted(ctx cosmos.Context, chain common.Chain) bool
	IsLPPaused(ctx cosmos.Context, chain common.Chain) bool
	IsPoolDepositPaused(ctx cosmos.Context, asset common.Asset) bool
}

type KeeperAnchors interface {
	GetAnchors(ctx cosmos.Context, asset common.Asset) []common.Asset
	AnchorMedian(ctx cosmos.Context, assets []common.Asset) cosmos.Uint
	DollarsPerRune(ctx cosmos.Context) cosmos.Uint
	RunePerDollar(ctx cosmos.Context) cosmos.Uint
}

type KeeperTCYClaimer interface {
	SetTCYClaimer(ctx cosmos.Context, record TCYClaimer) error
	GetTCYClaimer(ctx cosmos.Context, l1Address common.Address, asset common.Asset) (TCYClaimer, error)
	GetTCYClaimerIteratorFromL1Address(ctx cosmos.Context, l1Address common.Address) cosmos.Iterator
	DeleteTCYClaimer(ctx cosmos.Context, l1Address common.Address, asset common.Asset)
	ListTCYClaimersFromL1Address(ctx cosmos.Context, l1Address common.Address) ([]TCYClaimer, error)
	GetTCYClaimerIterator(ctx cosmos.Context) cosmos.Iterator
	TCYClaimerExists(ctx cosmos.Context, l1Address common.Address, asset common.Asset) bool
	UpdateTCYClaimer(ctx cosmos.Context, l1Address common.Address, asset common.Asset, amount math.Uint) error
}

type KeeperTCYStaker interface {
	SetTCYStaker(ctx cosmos.Context, record TCYStaker) error
	GetTCYStaker(ctx cosmos.Context, address common.Address) (TCYStaker, error)
	DeleteTCYStaker(ctx cosmos.Context, address common.Address)
	ListTCYStakers(ctx cosmos.Context) ([]TCYStaker, error)
	TCYStakerExists(ctx cosmos.Context, address common.Address) bool
	UpdateTCYStaker(ctx cosmos.Context, address common.Address, amount math.Uint) error
}

type KeeperAddrPubKey interface {
	SetAddrPubKey(ctx cosmos.Context, addr common.Address, pubKey common.PubKey)
	GetAddrPubKey(ctx cosmos.Context, addr common.Address) (common.PubKey, error)
	HasAddrPubKey(ctx cosmos.Context, addr common.Address) bool
	DeleteAddrPubKey(ctx cosmos.Context, addr common.Address)
	GetAddrPubKeyIterator(ctx cosmos.Context) cosmos.Iterator
}
