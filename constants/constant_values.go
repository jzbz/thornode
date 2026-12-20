package constants

import (
	"fmt"

	"github.com/blang/semver"
)

// ConstantName the name we used to get constant values.
//
//go:generate stringer -type=ConstantName
type ConstantName int

const (
	EmissionCurve ConstantName = iota
	MaxRuneSupply
	BlocksPerYear
	OutboundTransactionFee
	NativeTransactionFee
	PoolCycle
	MinRunePoolDepth
	MaxAvailablePools
	StagedPoolCost
	PendingLiquidityAgeLimit
	MinimumNodesForBFT
	DesiredValidatorSet
	AsgardSize
	DerivedDepthBasisPts
	DerivedMinDepth
	MaxAnchorSlip
	MaxAnchorBlocks
	DynamicMaxAnchorSlipBlocks
	DynamicMaxAnchorTarget
	DynamicMaxAnchorCalcInterval
	ChurnInterval
	ChurnRetryInterval
	MissingBlockChurnOut
	MaxMissingBlockChurnOut
	MaxTrackMissingBlock
	BadValidatorRedline
	LackOfObservationPenalty
	SigningTransactionPeriod
	DoubleSignMaxAge
	PauseBond
	PauseUnbond
	MinimumBondInRune
	FundMigrationInterval
	MaxOutboundAttempts
	SlashPenalty
	PauseOnSlashThreshold
	FailKeygenSlashPoints
	FailKeysignSlashPoints
	LiquidityLockUpBlocks
	ObserveSlashPoints
	DoubleBlockSignSlashPoints
	MissBlockSignSlashPoints
	ObservationDelayFlexibility
	JailTimeKeygen
	JailTimeKeygenBase
	JailTimeKeysign
	MaxKeygenBlameMultiplier
	NodePauseChainBlocks
	EnableDerivedAssets
	MinSwapsPerBlock
	MaxSwapsPerBlock
	EnableOrderBooks
	EnableAdvSwapQueue
	AdvSwapQueueRapidSwapMax
	MaxSynthPerPoolDepth
	MaxSynthsForSaversYield
	VirtualMultSynths
	VirtualMultSynthsBasisPoints
	MinSlashPointsForBadValidator
	MaxBondProviders
	MinTxOutVolumeThreshold
	TxOutDelayRate
	TxOutDelayMax
	MaxTxOutOffset
	TNSRegisterFee
	TNSFeeOnSale
	TNSFeePerBlock
	StreamingSwapPause
	StreamingSwapMinBPFee // TODO: remove on hard fork
	StreamingSwapMaxLength
	StreamingSwapMaxLengthNative
	StreamingLimitSwapMaxAge
	MinCR
	MaxCR
	LendingLever
	PermittedSolvencyGap
	PermittedSolvencyGapUSD
	NodeOperatorFee
	ValidatorMaxRewardRatio
	MaxNodeToChurnOutForLowVersion
	ChurnOutForLowVersionBlocks
	POLMaxNetworkDeposit
	POLMaxPoolMovement
	POLTargetSynthPerPoolDepth
	POLBuffer
	RagnarokProcessNumOfLPPerIteration
	SynthYieldBasisPoints
	SynthYieldCycle
	MinimumL1OutboundFeeUSD
	MinimumPoolLiquidityFee
	ChurnMigrateRounds
	AllowWideBlame
	MaxAffiliateFeeBasisPoints
	TargetOutboundFeeSurplusRune
	MaxOutboundFeeMultiplierBasisPoints
	MinOutboundFeeMultiplierBasisPoints
	NativeOutboundFeeUSD
	NativeTransactionFeeUSD
	TNSRegisterFeeUSD
	TNSFeePerBlockUSD
	EnableUSDFees
	PreferredAssetOutboundFeeMultiplier
	FeeUSDRoundSignificantDigits
	MigrationVaultSecurityBps
	CloutReset
	CloutLimit
	KeygenRetryInterval
	SaversStreamingSwapsInterval
	RescheduleCoalesceBlocks
	L1SlipMinBps
	SynthSlipMinBps
	TradeAccountsSlipMinBps
	DerivedSlipMinBps
	SlipMinBpsMax
	TradeAccountsEnabled
	TradeAccountsDepositEnabled
	SecuredAssetSlipMinBps
	StableSlipMinBps
	WasmArbSlipMinBps
	EVMDisableContractWhitelist
	OperationalVotesMin
	RUNEPoolEnabled
	RUNEPoolDepositMaturityBlocks
	RUNEPoolMaxReserveBackstop
	SaversEjectInterval
	SystemIncomeBurnRateBps
	DevFundSystemIncomeBps
	DevFundAddress
	PendulumAssetsBasisPoints
	PendulumUseEffectiveSecurity
	PendulumUseVaultAssets
	TVLCapBasisPoints
	MultipleAffiliatesMaxCount
	BondSlashBan
	BankSendEnabled
	RUNEPoolHaltDeposit
	RUNEPoolHaltWithdraw
	MinRuneForTCYStakeDistribution
	MinTCYForTCYStakeDistribution
	TCYStakeSystemIncomeBps
	TCYClaimingSwapHalt
	TCYStakeDistributionHalt
	TCYStakingHalt
	TCYUnstakingHalt
	TCYClaimingHalt
	HaltRebond
	HaltOperatorRotate
	HaltMemoless
	RequiredPriceFeeds
	HaltOracle
	OracleUpdateInterval
	ReserveMaxCap
	MarketingFundSystemIncomeBps
	MarketingFundAddress
	OverSolvencyToTreasuryBps
	OverSolvencyCheckInterval
	OverSolvencyAddress
	MaxDepositTxIDRetries
	MaxRetiredVaultRecoveryAttempts
	ModifyLimitSwapMaxIterations
	POLReserveSystemIncomeBps
	POLReserveMaxDeployment
	StableReserveEnabled
	StableReserveDepegToleranceBps
	StableReservePOLShareBps
	StableReserveWithdrawalRequestMax
	StableReserveOraclePricing
	WasmArbContract
	MaxAbsentKeygenReporters
	PauseChurnOnSigningHalt

	// These are the implicitly-0 Constants undisplayed in the API endpoint (no explicit value set).
	ArtificialRagnarokBlockHeight
	BondLockupPeriod
	BurnSynths
	DefaultPoolStatus
	EnableMemolessOutbound
	ManualSwapsToSynthDisabled
	MaximumLiquidityRune
	MintSynths
	NumberOfNewNodesPerChurn
	SignerConcurrency
	MemolessTxnTTL
	MemolessTxnRefCount
	MemolessTxnCost
	MemolessTxnMaxUse
	MemolessTxnCostSlopeBPS
	StrictBondLiquidityRatio
	SwapOutDexAggregationDisabled
	P2PGateDisabled
	L1DynamicFeeEnabled
	L1DynamicFeeEpochBlocks
	L1DynamicFeeFloorBPS
	L1DynamicFeeCeilingBPS
	L1DynamicFeeStepBPS
	L1DynamicFeeDeadbandBPS
	L1DynamicFeeWindowEpochs
	L1DynamicFeeMinSwaps
	L1DynamicFeeMinVolumeUSD
	L1DynamicFeeProbeEpochs
	L1DynamicFeeMinOtherFlowBPS
	L1DynamicFeeMaxEpochBlocks
	VaultDeficitGasHaltMaxGasMultiplier

	BondYieldEnabled

	MaxMissingObservationChurnOut
	MissingObservationChurnOutBps
	MissingObservationGuardBps
	MissingObservationHalfLife
	MissingObservationMinSamples
	MissingObservationGuardMaxBlocks

	LUVIOverhangGuard
	LUVIGuard
	BlockTimeMs

	SolvencyHaltSigningLagBlocks
	VaultTokenGasReserve
	POLCycle
	DrainPOLOn
	DrainRunePerBlock
	WasmMaxGasPerTx
	WasmMaxGasPerBlock

	// MigrateSigningWindow is advertised in /thorchain/constants by builds
	// whose consensus code covers a MIGRATE signed late in bifrost's MIGRATE
	// window: solvency nets a retiring vault's pending migrates for the
	// migrate lifetime, and MigrateHandler matches a migrate observed after its
	// stale mark. Bifrost opens the window only while its THORNode lists it.
	// It is a capability marker, not a setting: no consensus code reads it,
	// and a Mimir override of it changes nothing.
	MigrateSigningWindow
)

// ConstantValues define methods used to get constant values
type ConstantValues interface {
	fmt.Stringer
	GetInt64Value(name ConstantName) int64
	GetBoolValue(name ConstantName) bool
	GetStringValue(name ConstantName) string
	GetConstantValsByKeyname() ConstantValsByKeyname
}

// GetConstantValues will return an  implementation of ConstantValues which provide ways to get constant values
// TODO hard fork remove unused version parameter
func GetConstantValues(_ semver.Version) ConstantValues {
	return NewConstantValue()
}
