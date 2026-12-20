package thorchain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	math "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/telemetry"
	"github.com/hashicorp/go-metrics"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/common/tcysmartcontract"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// NetworkMgr is going to manage the vaults
type NetworkMgr struct {
	k          keeper.Keeper
	txOutStore TxOutStore
	eventMgr   EventManager
}

// assetAmount represents an asset with a signed amount (can be positive or negative)
type assetAmount struct {
	Asset  common.Asset
	Amount math.Int
}

type overSolvencyEventGroup struct {
	bps    int64
	assets []types.AssetOverSolvency
}

func xmrMonovaultGenesisKeygenHeight(ctx cosmos.Context, k keeper.Keeper) int64 {
	currentHeight := ctx.BlockHeight()
	if currentHeight < 1 {
		currentHeight = 1
	}
	return currentHeight + k.RefBlocks(ctx, xmrMonovaultGenesisBootstrapDelayBlocks)
}

// newNetworkMgr create a new vault manager
func newNetworkMgr(k keeper.Keeper, txOutStore TxOutStore, eventMgr EventManager) *NetworkMgr {
	return &NetworkMgr{
		k:          k,
		txOutStore: txOutStore,
		eventMgr:   eventMgr,
	}
}

func (vm *NetworkMgr) processGenesisSetup(ctx cosmos.Context) error {
	if ctx.BlockHeight() != genesisBlockHeight {
		return nil
	}
	vaults, err := vm.k.GetAsgardVaults(ctx)
	if err != nil {
		return fmt.Errorf("fail to get vaults: %w", err)
	}
	if len(vaults) > 0 {
		ctx.Logger().Info("already have vault, no need to generate at genesis")

		// Store address-to-pubkey mappings for the genesis vaults
		for i := range vaults {
			storeVaultAddressMappings(ctx, vm.k, vaults[i])
		}
		return nil
	}
	active, err := vm.k.ListActiveValidators(ctx)
	if err != nil {
		return fmt.Errorf("fail to get all active node accounts")
	}
	if len(active) == 0 {
		return errors.New("no active accounts,cannot proceed")
	}
	if len(active) == 1 {
		// Single-node genesis still bootstraps the regular shared Asgard directly.
		// XMR stays hard-cut over to its own dedicated vault family, but fresh
		// bifrost instances start the THOR scanner from tip. Schedule the first
		// dedicated XMR keygen a few blocks later so bifrost can actually observe
		// it instead of seeding a hybrid/shared vault.
		supportChains := common.Chains{
			common.THORChain,
			common.BTCChain,
			common.LTCChain,
			common.BCHChain,
			common.ETHChain,
			common.DOGEChain,
			common.AVAXChain,
			common.GAIAChain,
			common.NOBLEChain,
			common.BSCChain,
			common.BASEChain,
			common.TRONChain,
			common.XRPChain,
			common.SOLChain,
			common.POLChain,
			common.ZECChain,
			common.DCRChain,
		}
		pubSet := active[0].PubKeySet
		vault := NewVaultV2(0, ActiveVault, AsgardVault, pubSet.Secp256k1, supportChains.Strings(), vm.k.GetChainContracts(ctx, supportChains), pubSet.Ed25519)
		vault.Membership = common.PubKeys{pubSet.Secp256k1}.Strings()
		if err := vm.k.SetVault(ctx, vault); err != nil {
			return fmt.Errorf("fail to save vault: %w", err)
		}
		storeVaultAddressMappings(ctx, vm.k, vault)
		if err := vm.scheduleKeygen(ctx, active, XMRMonovaultKeygen, xmrMonovaultGenesisKeygenHeight(ctx, vm.k)); err != nil {
			return fmt.Errorf("fail to trigger xmr monovault keygen: %w", err)
		}
	} else {
		// Multi-node genesis should schedule both the regular split-Asgard churn
		// family and the dedicated XMR monovault family. The XMR keygen needs a
		// small bootstrap delay so fresh bifrost instances do not miss a height-1
		// THOR keygen before their scanner is live.
		err := vm.TriggerKeygen(ctx, active)
		if err != nil {
			return fmt.Errorf("fail to trigger a keygen: %w", err)
		}
		if err := vm.scheduleKeygen(ctx, active, XMRMonovaultKeygen, xmrMonovaultGenesisKeygenHeight(ctx, vm.k)); err != nil {
			return fmt.Errorf("fail to trigger xmr monovault keygen: %w", err)
		}
	}
	return nil
}

func (vm *NetworkMgr) BeginBlock(ctx cosmos.Context, mgr Manager) error {
	return vm.spawnDerivedAssets(ctx, mgr)
}

func (vm *NetworkMgr) suspendVirtualPool(ctx cosmos.Context, mgr Manager, derivedAsset common.Asset, suspendReasonErr error) {
	// Ensure that derivedAsset is indeed a derived asset.
	derivedAsset = derivedAsset.GetDerivedAsset()

	if !mgr.Keeper().PoolExist(ctx, derivedAsset) {
		// pool doesn't exist, no need to suspend it
		return
	}

	derivedPool, err := mgr.Keeper().GetPool(ctx, derivedAsset)
	if err != nil {
		ctx.Logger().Error("failed to fetch derived pool", "asset", derivedAsset, "err", err)
		return
	}
	if derivedPool.Status != PoolSuspended {
		derivedPool.Status = PoolSuspended
		derivedPool.StatusSince = ctx.BlockHeight()

		poolEvt := NewEventPool(derivedPool.Asset, PoolSuspended)
		if err := mgr.EventMgr().EmitEvent(ctx, poolEvt); err != nil {
			ctx.Logger().Error("fail to emit pool event", "asset", derivedPool.Asset, "error", err)
		}
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "derived_asset", "suspended"},
			float32(1),
			[]metrics.Label{telemetry.NewLabel("pool", derivedPool.Asset.String())},
		)
		ctx.Logger().Error("derived virtual pool suspended", "asset", derivedPool.Asset, "error", suspendReasonErr)
	}
	if err := mgr.Keeper().SetPool(ctx, derivedPool); err != nil {
		ctx.Logger().Error("failed to set pool", "asset", derivedPool.Asset, "error", err)
	}
}

// GetAvailableAnchorsAndDepths returns anchor assets for available pools and a slice of
// equivalent length with their pool depths in RUNE.
func (vm *NetworkMgr) GetAvailableAnchorsAndDepths(
	ctx cosmos.Context, mgr Manager, asset common.Asset,
) ([]common.Asset, []cosmos.Uint) {
	// gather anchor assets with available pools and their rune depths
	availableAnchors := make([]common.Asset, 0)
	runeDepths := make([]cosmos.Uint, 0)
	for _, anchorAsset := range mgr.Keeper().GetAnchors(ctx, asset) {
		// skip assets where trading isn't occurring (hence price is likely not correct)
		if mgr.Keeper().IsGlobalTradingHalted(ctx) || mgr.Keeper().IsChainTradingHalted(ctx, anchorAsset.Chain) {
			continue
		}
		if !mgr.Keeper().PoolExist(ctx, anchorAsset) {
			continue
		}
		p, err := mgr.Keeper().GetPool(ctx, anchorAsset)
		if err != nil {
			ctx.Logger().Error("failed to get anchor pool", "asset", anchorAsset, "error", err)
			continue
		}
		// skip assets that aren't available (hence price isn't likely to be correct)
		if p.Status != PoolAvailable {
			continue
		}
		if p.BalanceRune.IsZero() || p.BalanceAsset.IsZero() {
			continue
		}

		availableAnchors = append(availableAnchors, anchorAsset)
		runeDepths = append(runeDepths, p.BalanceRune)
	}

	return availableAnchors, runeDepths
}

func (vm *NetworkMgr) CalcAnchor(ctx cosmos.Context, mgr Manager, asset common.Asset) (cosmos.Uint, cosmos.Uint, cosmos.Uint) {
	availableAnchors, depths := vm.GetAvailableAnchorsAndDepths(ctx, mgr, asset)

	// track slips used and their corresponding depths for weighted mean
	slips := make([]cosmos.Uint, 0)
	slipsDepths := make([]cosmos.Uint, 0)

	for i, anchorAsset := range availableAnchors {
		slip, err := mgr.Keeper().GetCurrentRollup(ctx, anchorAsset)
		if err != nil {
			ctx.Logger().Error("failed to get current rollup", "asset", anchorAsset, "err", err)
			continue
		}

		// if slip is negative, default to 0
		if slip < 0 {
			slip = 0
		}

		slips = append(slips, cosmos.NewUint(uint64(slip)))
		slipsDepths = append(slipsDepths, depths[i])
	}

	price := mgr.Keeper().AnchorMedian(ctx, availableAnchors)

	// calculate the weighted mean slip
	totalRuneDepth := cosmos.Sum(slipsDepths)
	weightedMeanSlip, err := common.WeightedMean(slips, slipsDepths)
	if err != nil {
		ctx.Logger().Debug("failed to calculate weighted mean slip", "asset", asset, "error", err)
	}

	return totalRuneDepth, price, weightedMeanSlip
}

func (vm *NetworkMgr) spawnDerivedAssets(ctx cosmos.Context, mgr Manager) error {
	active, err := mgr.Keeper().GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return err
	}

	if len(active) == 0 {
		return fmt.Errorf("dev error: no active asgard vaults")
	}

	// TODO: if a gas asset is removed from the network, this pool needs to be
	// removed

	// get assets to create derived pools
	layer1Assets := []common.Asset{common.TOR}
	activeChains := make(common.Chains, 0)
	for _, vault := range active {
		activeChains = append(activeChains, vault.GetChains()...)
	}
	for _, chain := range activeChains.Distinct() {
		// no derived asset for thorchain
		if chain.IsTHORChain() {
			continue
		}

		// skip any ethereum L2s with ETH as the gas asset
		if !chain.Equals(common.ETHChain) && chain.GetGasAsset().Symbol.Equals("ETH") {
			continue
		}

		layer1Assets = append(layer1Assets, chain.GetGasAsset())
	}

	// Update anchor swap slip rollups and spawn assets.
	anchorMap := map[common.Asset]bool{}
	maxAnchorBlocks := vm.k.GetConfigInt64(ctx, constants.MaxAnchorBlocks)
	for _, asset := range layer1Assets {
		anchors := vm.k.GetAnchors(ctx, asset)
		for _, anchorAsset := range anchors {
			// Ensure RollupSwapSlip called only once per anchor.
			if anchorMap[anchorAsset] {
				continue
			}
			anchorMap[anchorAsset] = true

			_, err := vm.k.RollupSwapSlip(ctx, maxAnchorBlocks, anchorAsset)
			if err != nil {
				ctx.Logger().Error("failed to rollup swap slip", "asset", anchorAsset, "err", err)
			}
		}
		vm.SpawnDerivedAsset(ctx, asset, mgr)
	}

	return nil
}

func (vm *NetworkMgr) SpawnDerivedAsset(ctx cosmos.Context, asset common.Asset, mgr Manager) {
	var err error
	layer1Asset := asset
	if layer1Asset.IsDerivedAsset() && !asset.Equals(common.TOR) {
		// NOTE: if the symbol of a derived asset isn't the chain, this won't work
		// (ie GAIA.ATOM)
		layer1Asset.Chain, err = common.NewChain(layer1Asset.Symbol.String())
		if err != nil {
			return
		}
	}
	if !asset.Equals(common.TOR) && !layer1Asset.IsGasAsset() {
		return
	}

	maxAnchorSlip := mgr.Keeper().GetConfigInt64(ctx, constants.MaxAnchorSlip)
	depthBasisPts := mgr.Keeper().GetConfigInt64(ctx, constants.DerivedDepthBasisPts)
	minDepthPts := mgr.Keeper().GetConfigInt64(ctx, constants.DerivedMinDepth)
	dynamicMaxAnchorTarget := mgr.Keeper().GetConfigInt64(ctx, constants.DynamicMaxAnchorTarget)

	// dynamically calculate the maxAnchorSlip
	weightedMeanSlip := vm.fetchWeightedMeanSlip(ctx, layer1Asset, mgr)
	maxBps := int64(10_000)
	if weightedMeanSlip > 0 && dynamicMaxAnchorTarget > 0 && dynamicMaxAnchorTarget < maxBps {
		maxAnchorSlip = (weightedMeanSlip * maxBps) / (maxBps - dynamicMaxAnchorTarget)
	}

	derivedAsset := asset.GetDerivedAsset()
	layer1Pool, err := mgr.Keeper().GetPool(ctx, layer1Asset)
	if err != nil {
		vm.suspendVirtualPool(ctx, mgr, derivedAsset, err)
		ctx.Logger().Error("failed to fetch pool", "asset", asset, "err", err)
		return
	}
	// when gas pool is not ready yet
	if layer1Pool.IsEmpty() && !asset.Equals(common.TOR) {
		return
	}

	if depthBasisPts == 0 {
		vm.suspendVirtualPool(ctx, mgr, derivedAsset, fmt.Errorf("derived pools have been disabled"))
		return
	}

	totalRuneDepth, price, slippage := vm.CalcAnchor(ctx, mgr, layer1Asset)
	if totalRuneDepth.IsZero() {
		vm.suspendVirtualPool(ctx, mgr, derivedAsset, fmt.Errorf("no anchor pools available"))
		return
	}
	if price.IsZero() {
		vm.suspendVirtualPool(ctx, mgr, derivedAsset, fmt.Errorf("fail to get asset price (%s)", asset))
		return
	}

	// Get the derivedPool for Status-checking.
	derivedPool, err := mgr.Keeper().GetPool(ctx, derivedAsset)
	if err != nil {
		// Since unable to get the derivedAsset pool, unable to check its Status for suspension.
		ctx.Logger().Error("failed to fetch pool", "asset", derivedAsset, "err", err)
		return
	}

	// If the pool is newly created, it will start with status PoolAvailable and StatusSince 0,
	// and still warrants a status change event and StatusSince update (and Asset field filling).
	if derivedPool.Status != PoolAvailable || derivedPool.StatusSince == 0 {
		derivedPool.Status = PoolAvailable
		derivedPool.StatusSince = ctx.BlockHeight()
		derivedPool.Asset = derivedAsset

		poolEvt := NewEventPool(derivedPool.Asset, PoolAvailable)
		if err := mgr.EventMgr().EmitEvent(ctx, poolEvt); err != nil {
			ctx.Logger().Error("fail to emit pool event", "asset", asset, "err", err)
			return
		}
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "derived_asset", "available"},
			float32(1),
			[]metrics.Label{telemetry.NewLabel("pool", derivedPool.Asset.String())},
		)
	}

	minRuneDepth := common.GetSafeShare(cosmos.NewUint(uint64(minDepthPts)), cosmos.NewUint(10000), totalRuneDepth)
	runeDepth := common.GetUncappedShare(cosmos.NewUint(uint64(depthBasisPts)), cosmos.NewUint(10000), totalRuneDepth)
	// adjust rune depth by median slippage. This is so high volume trading
	// causes the derived virtual pool to become more shallow making price
	// manipulation profitability significantly harder
	reverseSlip := common.SafeSub(cosmos.NewUint(uint64(maxAnchorSlip)), slippage)
	runeDepth = common.GetSafeShare(reverseSlip, cosmos.NewUint(uint64(maxAnchorSlip)), runeDepth)
	if runeDepth.LT(minRuneDepth) {
		runeDepth = minRuneDepth
	}
	assetDepth := runeDepth.Mul(price).QuoUint64(uint64(constants.DollarMulti * common.One))

	// emit an event for midgard
	runeAmt := common.SafeSub(runeDepth, derivedPool.BalanceRune)
	assetAmt := common.SafeSub(assetDepth, derivedPool.BalanceAsset)
	assetAdd, runeAdd := true, true
	if derivedPool.BalanceAsset.GT(assetDepth) {
		assetAdd = false
		assetAmt = common.SafeSub(derivedPool.BalanceAsset, assetDepth)
	}
	if derivedPool.BalanceRune.GT(runeDepth) {
		runeAdd = false
		runeAmt = common.SafeSub(derivedPool.BalanceRune, runeDepth)
	}

	// Only emit an EventPoolBalanceChanged if there's a balance change.
	if !assetAmt.IsZero() || !runeAmt.IsZero() {
		mod := NewPoolMod(derivedPool.Asset, runeAmt, runeAdd, assetAmt, assetAdd)
		emitPoolBalanceChangedEvent(ctx, mod, "derived pool adjustment", mgr)

		derivedPool.BalanceAsset = assetDepth
		derivedPool.BalanceRune = runeDepth
	}

	ctx.Logger().Debug("SpawnDerivedAsset",
		"weightedMeanSlip", weightedMeanSlip,
		"runeAmt", runeAmt,
		"assetAmt", assetAmt,
		"asset", derivedPool.Asset,
		"anchorPrice", price,
		"slippage", slippage)

	if err := mgr.Keeper().SetPool(ctx, derivedPool); err != nil {
		// Since unable to SetPool here, presumably unable to SetPool in suspendVirtualPool either.
		ctx.Logger().Error("failed to set pool", "asset", derivedPool.Asset, "err", err)
		return
	}
}

func (vm *NetworkMgr) fetchWeightedMeanSlip(ctx cosmos.Context, asset common.Asset, mgr Manager) (slip int64) {
	slip, err := mgr.Keeper().GetLongRollup(ctx, asset)
	if err != nil {
		ctx.Logger().Error("fail to get long rollup", "error", err)
	}

	dynamicMaxAnchorCalcInterval := mgr.Keeper().GetConfigInt64(ctx, constants.DynamicMaxAnchorCalcInterval)
	if (dynamicMaxAnchorCalcInterval > 0 && ctx.BlockHeight()%dynamicMaxAnchorCalcInterval == 0) || slip <= 0 {
		slip = vm.calculateWeightedMeanSlip(ctx, asset, mgr)
		mgr.Keeper().SetLongRollup(ctx, asset, slip)
	}

	return slip
}

func (vm *NetworkMgr) calculateWeightedMeanSlip(ctx cosmos.Context, asset common.Asset, mgr Manager) int64 {
	// snapshots older than DynamicMaxAnchorSlipBlocks of wall-clock time are dropped
	dynamicMaxAnchorSlipBlocks := mgr.Keeper().GetConfigInt64Ref(ctx, constants.DynamicMaxAnchorSlipBlocks)
	refMs := constants.ThorchainBlockTime.Milliseconds()
	oldestSnapshot := mgr.Keeper().GetBlockTimeHistory(ctx).HeightAgo(ctx.BlockHeight(), dynamicMaxAnchorSlipBlocks*refMs, refMs)
	availableAnchors, depths := vm.GetAvailableAnchorsAndDepths(ctx, mgr, asset)

	// track median slips used and their corresponding depths for weighted mean
	medianSlips := make([]cosmos.Uint, 0)
	medianSlipsDepths := make([]cosmos.Uint, 0)

	for i, anchorAsset := range availableAnchors {
		slips := vm.collectAnchorSlips(ctx, mgr, anchorAsset, oldestSnapshot)

		// if there are no slips, skip this anchor
		if len(slips) == 0 {
			continue
		}

		medianSlip := cosmos.NewUint(uint64(common.GetMedianInt64(slips)))
		medianSlips = append(medianSlips, medianSlip)
		medianSlipsDepths = append(medianSlipsDepths, depths[i])
	}

	// calculate the weighted mean slip
	weightedMeanSlip, err := common.WeightedMean(medianSlips, medianSlipsDepths)
	if err != nil {
		ctx.Logger().Debug("failed to calculate weighted mean slip", "asset", asset, "error", err)
		return 0
	}

	return int64(weightedMeanSlip.Uint64())
}

// collectAnchorSlips iterates swap slip snapshots for an anchor asset and
// returns the slips. The iterator is closed before this function returns so
// resources are released per-anchor rather than accumulating until the
// enclosing function returns.
func (vm *NetworkMgr) collectAnchorSlips(ctx cosmos.Context, mgr Manager, anchorAsset common.Asset, oldestSnapshot int64) []int64 {
	slips := make([]int64, 0)
	iter := mgr.Keeper().GetSwapSlipSnapShotIterator(ctx, anchorAsset)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		key := iter.Key()
		parts := strings.Split(string(key), "/")
		i, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		if err != nil || i < oldestSnapshot {
			mgr.Keeper().DeleteKey(ctx, key)
			continue
		}

		value := ProtoInt64{}
		if err := mgr.Keeper().Cdc().Unmarshal(iter.Value(), &value); err != nil {
			ctx.Logger().Error("fail to unmarshal swap slip snapshot", "key", string(key), "error", err)
			continue
		}
		slip := value.GetValue()
		if slip <= 0 {
			mgr.Keeper().DeleteKey(ctx, key)
			continue
		}

		slips = append(slips, slip)
	}
	return slips
}

// EndBlock move funds from retiring asgard vaults
func (vm *NetworkMgr) EndBlock(ctx cosmos.Context, mgr Manager) error {
	if ctx.BlockHeight() == genesisBlockHeight {
		return vm.processGenesisSetup(ctx)
	}
	controller := NewRouterUpgradeController(mgr)
	controller.Process(ctx)

	// After the router controller, so any newly installed ChainContract is visible,
	// and before migrateFunds, so chain membership and routers are settled before
	// migration scheduling reads them in this same block.
	if err := vm.activateEnabledChains(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to activate enabled chains", "error", err)
	}

	if err := vm.POLCycle(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to process POL liquidity", "error", err)
	}

	if err := vm.POLReserveSnapshot(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to snapshot POL Reserve pools", "error", err)
	}

	if err := vm.POLReserveDrain(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to drain POL Reserve liquidity", "error", err)
	}

	if err := vm.POLReserveCycle(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to process POL Reserve liquidity", "error", err)
	}

	if err := vm.migrateFunds(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to migrate funds", "error", err)
	}

	if err := vm.processOverSolvency(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to process post-churn solvency", "error", err)
	}

	if err := vm.checkPoolRagnarok(ctx, mgr); err != nil {
		ctx.Logger().Error("fail to process pool ragnarok", "error", err)
	}

	blocksPerYear := vm.k.GetConfigInt64(ctx, constants.BlocksPerYear)
	blocksPerDay := blocksPerYear / 365
	if blocksPerDay > 0 && IsPeriodLastBlock(ctx, blocksPerDay) {
		vm.distributeTCYStake(ctx, mgr)
	}
	return nil
}

func (vm *NetworkMgr) migrateFunds(ctx cosmos.Context, mgr Manager) error {
	// in reference blocks: migration rounds follow wall-clock time since the
	// vault started retiring
	migrateInterval := vm.k.GetConfigInt64Ref(ctx, constants.FundMigrationInterval)
	if migrateInterval <= 0 {
		return nil
	}

	retiring, err := vm.k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		return err
	}

	active, err := vm.k.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return err
	}

	// if we have no active asgards to move funds to, don't move funds
	if len(active) == 0 {
		return nil
	}
	for _, av := range active {
		if av.Routers != nil {
			continue
		}
		av.Routers = vm.k.GetChainContracts(ctx, av.GetChains())
		if err = vm.k.SetVault(ctx, av); err != nil {
			ctx.Logger().Error("fail to update chain contract", "error", err)
		}
	}

	// if we have no retiring asgards to move funds from, don't do anything further
	if len(retiring) == 0 {
		return nil
	}

	vaultsAvailableCoins := map[common.PubKey]common.Coins{}
	// Chains with a migrate still pending from each RetiringVault. Only those
	// chains wait for the pending migrate; the vault's other chains keep
	// migrating on schedule.
	vaultsPendingMigrateChains := map[common.PubKey]common.Chains{}
	for _, vault := range retiring {
		// Copy the RetiringVault Coins for deduction.
		vaultsAvailableCoins[vault.PubKey] = common.NewCoins(vault.Coins...)
	}

	migrationRounds := mgr.Keeper().GetConfigInt64(ctx, constants.ChurnMigrateRounds)
	// If vault number increases then a single migration round would not provide each gas asset to all vaults,
	// and during vault migrations all user outbounds would fail and be swallowed from insufficient funds.
	if migrationRounds < 2 {
		migrationRounds = 2
	}

	signingTransactionPeriod := mgr.Keeper().ScaleConfigInt64(ctx, constants.SigningTransactionPeriod, mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod))
	if signingTransactionPeriod <= 0 {
		return fmt.Errorf("invalid signing transaction period: %d", signingTransactionPeriod)
	}
	// measured in wall-clock time across a block time change, so outbounds
	// scheduled under a faster block time stay deducted
	startHeight := mgr.Keeper().RefWindowStart(ctx, mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod))
	if startHeight < 1 {
		startHeight = 1
	}
	scanEnd := mgr.Keeper().RefWindowEnd(ctx, mgr.Keeper().GetConfigInt64Ref(ctx, constants.TxOutDelayMax))
	offsetEnd := mgr.Keeper().RefWindowEnd(ctx, mgr.Keeper().GetConfigInt64Ref(ctx, constants.MaxTxOutOffset))
	// in reference blocks of wall-clock time
	staleMigratePendingBlocks := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) * constants.StaleMigratePendingSigningPeriodMultiplier
	// migrationTick reports whether vault schedules a migration round in this
	// block: in the block it started retiring, then each time its retiring age
	// passes another migrateInterval of wall-clock time.
	migrationTick := func(vault Vault) bool {
		retiringAge := vm.k.RefBlocksSince(ctx, vault.StatusSince)
		prevRetiringAge := vm.k.RefBlocksSince(ctx.WithBlockHeight(ctx.BlockHeight()-1), vault.StatusSince)
		return ctx.BlockHeight() == vault.StatusSince || (retiringAge > 0 && retiringAge/migrateInterval > prevRetiringAge/migrateInterval)
	}
	// chainSolvencyHalted reports whether chain is solvency-halted at this
	// block. An unreadable halt counts as halted: it only delays a stale mark.
	solvencyHalted := make(map[string]bool)
	chainSolvencyHalted := func(chain common.Chain) bool {
		key := fmt.Sprintf("SolvencyHalt%sChain", chain)
		if halted, ok := solvencyHalted[key]; ok {
			return halted
		}
		haltHeight, haltErr := vm.k.GetMimir(ctx, key)
		halted := haltErr != nil || (haltHeight > 0 && haltHeight <= ctx.BlockHeight())
		solvencyHalted[key] = halted
		return halted
	}
	// staleMigrateRef is a stale pending migrate: its txout height and its index
	// in that block's TxArray.
	type staleMigrateRef struct {
		height int64
		idx    int
	}
	// Stale migrates that may be reissued this block, by vault and asset, and
	// the same items by txout height and index.
	reissueCandidates := make(map[common.PubKey]map[string][]staleMigrateRef)
	// each vault's candidate assets in the order first collected
	reissueCandidateAssets := make(map[common.PubKey][]string)
	reissueCandidateItems := make(map[int64]map[int]struct{})
	// Keep pending outbound accounting in one place because migrateFunds scans both
	// the normal signing window and explicit stale migrate heights below.
	processBlockOut := func(blockOut *TxOut) {
		for itemIdx, toi := range blockOut.TxArray {
			// only still outstanding txout will be considered
			if !toi.OutHash.IsEmpty() {
				continue
			}
			// A stale migrate up for reissue this block is left out, as if
			// already marked: its reissue replaces it if one is scheduled.
			if _, ok := reissueCandidateItems[blockOut.Height][itemIdx]; ok {
				continue
			}
			availableCoins, ok := vaultsAvailableCoins[toi.VaultPubKey]
			if !ok {
				// This isn't one of the RetiringVaults.
				continue
			}
			if memo, memoErr := ParseMemo(mgr.GetVersion(), toi.Memo); memoErr == nil && memo.IsType(TxMigrate) {
				chain := toi.Coin.Asset.GetChain()
				if pendingChains := vaultsPendingMigrateChains[toi.VaultPubKey]; !pendingChains.Has(chain) {
					vaultsPendingMigrateChains[toi.VaultPubKey] = append(pendingChains, chain)
				}
			}
			// Deduct from the available Coins all pending outbounds and their MaxGas.
			for _, coin := range append(common.Coins{toi.Coin}, toi.MaxGas...) {
				availableCoins = availableCoins.SafeSub(coin)
			}
			// Having deducted from the Coins, ensure the map reflects the new amounts.
			vaultsAvailableCoins[toi.VaultPubKey] = availableCoins
		}
	}
	for height := startHeight; height <= scanEnd; height++ {
		var blockOut *TxOut
		blockOut, err = mgr.Keeper().GetTxOut(ctx, height)
		if err != nil {
			ctx.Logger().Error("fail to get block tx out", "error", err)
			continue
		}
		if height > offsetEnd && len(blockOut.TxArray) == 0 {
			// we've hit our max offset, and an empty block, we can assume the
			// rest will be empty as well
			break
		}
		processBlockOut(blockOut)
	}

	// Migrate outbounds may remain unobserved past SigningTransactionPeriod. The
	// vault's pending heights are durable references to those txouts, so scan them
	// explicitly even when they are older than the rolling txout window.
	stalePendingBlockOuts := make(map[int64]*TxOut)
	stalePendingHeights := make([]int64, 0)
	for vaultIdx := range retiring {
		vault := retiring[vaultIdx]
		// Expiry removes entries in place. Iterate a snapshot so those removals
		// cannot shift a still-unprocessed height past the range cursor.
		for _, height := range append([]int64(nil), vault.PendingTxBlockHeights...) {
			if height < 1 || height >= startHeight {
				continue
			}
			// Multiple retiring vaults may reference the same txout height, so
			// keep one loaded blockOut for both stale pruning and later accounting.
			blockOut, ok := stalePendingBlockOuts[height]
			if !ok {
				var blockOutErr error
				blockOut, blockOutErr = mgr.Keeper().GetTxOut(ctx, height)
				if blockOutErr != nil {
					ctx.Logger().Error("fail to get stale pending migrate tx out", "error", blockOutErr, "height", height)
					continue
				}
				stalePendingBlockOuts[height] = blockOut
				stalePendingHeights = append(stalePendingHeights, height)
			}

			// A migrate past its lifetime is marked stale only when the migration
			// round below schedules its reissue, in the same block, and it is not
			// put up for reissue while its chain is solvency-halted. Until the
			// mark, the migrate still counts as pending (types.PendingMigrateLapsed),
			// so one that left the wallet late is always netted by it or by its
			// reissue. Marking it at the lifetime, before the reissue, left blocks
			// with neither pending, in which a solvency report halted the chain;
			// the reissue, released after that halt began, was then outside its
			// cutoff, and the halted scanner could not observe the migrate, so the
			// halt held. Under a solvency halt the unmarked migrate stays netted at
			// the cutoff; it is reissued at the first migration tick after the halt
			// lifts, unless its observation has cleared it.
			if staleMigratePendingBlocks > 0 && mgr.Keeper().RefBlocksSince(ctx, height) > staleMigratePendingBlocks && migrationTick(vault) {
				// Only unobserved migrate requests for this vault and exact memo
				// height. Unrelated pending txouts at the same height still count.
				for itemIdx := range blockOut.TxArray {
					toi := &blockOut.TxArray[itemIdx]
					if !toi.OutHash.IsEmpty() || !toi.VaultPubKey.Equals(vault.PubKey) {
						continue
					}
					// A height is listed once per migrate scheduled at it, so this
					// block is walked once per listing: collect each item once.
					if _, ok := reissueCandidateItems[height][itemIdx]; ok {
						continue
					}
					memo, memoErr := ParseMemo(mgr.GetVersion(), toi.Memo)
					if memoErr != nil {
						ctx.Logger().Error("fail to parse stale pending migrate memo", "error", memoErr, "height", height, "memo", toi.Memo)
						continue
					}
					if !memo.IsType(TxMigrate) {
						continue
					}
					if memo.GetBlockHeight() != height {
						ctx.Logger().Info("stale pending migrate memo height does not match txout height",
							"vault_pubkey", vault.PubKey,
							"txout_height", height,
							"memo_height", memo.GetBlockHeight(),
							"chain", toi.Chain)
						continue
					}
					if chainSolvencyHalted(toi.Chain) {
						// The halted scanner can't observe the migrate, and a reissue
						// released now would fall outside the halt's cutoff: keep it
						// pending, netted at the cutoff, until the halt lifts.
						ctx.Logger().Info("deferring stale pending migrate while its chain is solvency-halted",
							"vault_pubkey", vault.PubKey,
							"height", height,
							"chain", toi.Chain)
						continue
					}
					assetKey := toi.Coin.Asset.String()
					if reissueCandidates[vault.PubKey] == nil {
						reissueCandidates[vault.PubKey] = make(map[string][]staleMigrateRef)
					}
					if _, ok := reissueCandidates[vault.PubKey][assetKey]; !ok {
						reissueCandidateAssets[vault.PubKey] = append(reissueCandidateAssets[vault.PubKey], assetKey)
					}
					reissueCandidates[vault.PubKey][assetKey] = append(reissueCandidates[vault.PubKey][assetKey], staleMigrateRef{height: height, idx: itemIdx})
					if reissueCandidateItems[height] == nil {
						reissueCandidateItems[height] = make(map[int]struct{})
					}
					reissueCandidateItems[height][itemIdx] = struct{}{}
				}
			}
		}
	}
	// Process cached stale txouts in height order; map iteration is not
	// deterministic and this path affects consensus accounting.
	sort.Slice(stalePendingHeights, func(i, j int) bool {
		return stalePendingHeights[i] < stalePendingHeights[j]
	})
	for _, height := range stalePendingHeights {
		processBlockOut(stalePendingBlockOuts[height])
	}

	// XMR and EVM token and aggregator outbounds live for 3x the period
	// LackSigning reschedules by, and bifrost signs them for that long; a
	// SigningTransactionPeriod Mimir above the constant also keeps ordinary
	// outbounds live past the window above. Reserve the older outbounds still
	// inside their own period, so a migration round never takes funds an
	// outbound that can still be signed needs. Migrates are left to the scans
	// above, and a height the pending-height scan loaded is skipped: it has
	// deducted every item there already. A Mimir period of 0, under which
	// LackSigning reschedules nothing, counts as the constant, as in bifrost.
	lackSigningRefPeriod := mgr.Keeper().GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	if lackSigningRefPeriod <= 0 {
		lackSigningRefPeriod = mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	}
	if lackSigningRefPeriod > 0 {
		extendedStart := max(mgr.Keeper().RefWindowStart(ctx, types.MaxTxOutSigningTransactionPeriod(lackSigningRefPeriod)), 1)
		itemWindowStarts := make(map[int64]int64)
		for height := extendedStart; height < startHeight; height++ {
			if _, ok := stalePendingBlockOuts[height]; ok {
				continue
			}
			blockOut, getErr := mgr.Keeper().GetTxOut(ctx, height)
			if getErr != nil {
				ctx.Logger().Error("fail to get block tx out", "error", getErr, "height", height)
				continue
			}
			for _, toi := range blockOut.TxArray {
				if !toi.OutHash.IsEmpty() {
					continue
				}
				availableCoins, ok := vaultsAvailableCoins[toi.VaultPubKey]
				if !ok {
					continue
				}
				if memo, memoErr := ParseMemo(mgr.GetVersion(), toi.Memo); memoErr == nil && memo.IsType(TxMigrate) {
					continue
				}
				period := toi.SigningTransactionPeriod(lackSigningRefPeriod)
				windowStart, cached := itemWindowStarts[period]
				if !cached {
					windowStart = mgr.Keeper().RefWindowStart(ctx, period)
					itemWindowStarts[period] = windowStart
				}
				if height < windowStart {
					continue
				}
				for _, coin := range append(common.Coins{toi.Coin}, toi.MaxGas...) {
					availableCoins = availableCoins.SafeSub(coin)
				}
				vaultsAvailableCoins[toi.VaultPubKey] = availableCoins
			}
		}
	}

	// markReissued marks vault's stale migrates of an asset, put up for reissue
	// this block, once the round has replaced them: by a scheduled reissue, or
	// by burning what is left as dust. Bifrost will not sign them then, and one
	// pending height is cleared for each.
	markReissued := func(vault *Vault, assetKey string) error {
		for _, ref := range reissueCandidates[vault.PubKey][assetKey] {
			blockOut := stalePendingBlockOuts[ref.height]
			toi := &blockOut.TxArray[ref.idx]
			ctx.Logger().Info("marking stale pending migrate txout for retry",
				"vault_pubkey", vault.PubKey,
				"height", ref.height,
				"age", ctx.BlockHeight()-ref.height,
				"chain", toi.Chain)
			// A sustained per-chain rate is a direct "migration keeps failing
			// on chain X" signal; the retry loop can otherwise spin
			// indefinitely with churn blocked and no metric at all.
			telemetry.IncrCounterWithLabels(
				[]string{"thornode", "churn", "migration_stale_pruned"},
				float32(1),
				[]metrics.Label{telemetry.NewLabel("chain", toi.Chain.String())},
			)
			toi.OutHash = common.BlankTxID
			vault.RemovePendingTxBlockHeights(ref.height)
			if err = mgr.Keeper().SetTxOut(ctx, blockOut); err != nil {
				return fmt.Errorf("fail to save stale pending migrate tx out: %w", err)
			}
		}
		delete(reissueCandidates[vault.PubKey], assetKey)
		return nil
	}

	for _, vault := range retiring {
		// RetiringVault status gates churn, so only real funds should keep a
		// vault retiring. A remaining deficit is accounting state and is kept
		// on the vault after it moves inactive.
		if !vault.HasFunds() {
			if vault.HasDeficit() {
				ctx.Logger().Info(
					"Retiring vault has no funds but still has deficit; marking inactive",
					"vault_pubkey", vault.PubKey,
					"deficit", vault.Deficit.String(),
				)
			}
			// nothing is left to reissue: mark its stale migrates
			for _, assetKey := range reissueCandidateAssets[vault.PubKey] {
				if err = markReissued(&vault, assetKey); err != nil {
					return err
				}
			}
			vault.UpdateStatus(InactiveVault, ctx.BlockHeight())
			if err = vm.k.SetVault(ctx, vault); err != nil {
				ctx.Logger().Error("fail to set vault to inactive", "error", err)
			}
			continue
		}

		availableCoins, vaultsAvailableCoinOk := vaultsAvailableCoins[vault.PubKey]
		if !vaultsAvailableCoinOk {
			// This should never happen.
			ctx.Logger().Error("RetiringVault Coins not found in map", "vault_pubkey", vault.PubKey)
			continue
		}
		pendingMigrateChains := vaultsPendingMigrateChains[vault.PubKey]

		// move partial funds every 30 minutes: in the block the vault started
		// retiring, then each time its age passes another migrateInterval
		retiringAge := vm.k.RefBlocksSince(ctx, vault.StatusSince)
		if migrationTick(vault) {
			for _, coin := range availableCoins {
				// non-native rune assets are no migrated, therefore they are
				// burned in each churn
				if coin.IsNative() {
					continue
				}
				// ERC20 RUNE will be burned when it reach router contract
				if coin.IsRune() && coin.Asset.GetChain().Equals(common.ETHChain) {
					continue
				}

				if coin.Amount.Equal(cosmos.ZeroUint()) {
					continue
				}

				chain := coin.Asset.GetChain()
				// Pause this chain until its previously scheduled migrates are observed
				// or expired. This preserves its gas and scheduling behavior while
				// allowing other chains to progress using their unreserved balances.
				if pendingMigrateChains.Has(chain) {
					ctx.Logger().Info("Skipping migration scheduling while a migrate transaction is still pending on this chain", "vault_pubkey", vault.PubKey, "chain", chain)
					continue
				}

				// Only vaults that carry the chain and can derive an address for it, which
				// is exactly what vaultCanSignChain tests.
				//
				// There used to be a fallback here that, when no active vault carried the
				// chain, targeted the regular Asgard family anyway - on the reasoning that
				// some churn/bootstrap paths materialize Asgards with an incomplete chain
				// list. That is no longer safe: handleObservedTxInQuorum no-ops an inbound
				// on a chain the receiving vault does not serve, so those funds would be
				// signed out of the retiring vault and never credited anywhere. It only
				// appeared to work before because AddFunds silently appended the chain on
				// observation - the same ungated write chain_activation.go's gates exist to
				// prevent - so the fallback was self-healing by way of the hole. Items the
				// fallback queued before the upgrade are still credited on arrival; see
				// isScheduledMigrateInbound.
				targetVaults := filterVaultsByChain(active, chain)
				// Keep the old explicit exclusion: a non-XMR chain must never migrate into
				// the XMR monovault. filterVaultsByChain happens to cover this today only
				// because the monovault is pinned to {THOR, XMR}, and that pinning is an
				// assumption held elsewhere rather than an invariant enforced here.
				if !chain.Equals(common.XMRChain) {
					kept := make(Vaults, 0, len(targetVaults))
					for _, targetVault := range targetVaults {
						if targetVault.HasChain(common.XMRChain) {
							continue
						}
						kept = append(kept, targetVault)
					}
					targetVaults = kept
				}
				if len(targetVaults) == 0 {
					// Stall rather than migrate somewhere the funds cannot be credited. The
					// coins stay in the retiring vault, which does carry the chain and can
					// still sign for it, and the retiring-vault funds check in
					// ValidatorMgr.BeginBlock holds the churn until an operator brings the
					// chain onto the active vaults - which is what Enable<CHAIN>Chain is for.
					// Recoverable and loud, where the old path was silent and lossy.
					ctx.Logger().Error("no active target vault for migration chain", "chain", chain.String())
					// A post-churn topology failure: the retiring vault keeps its
					// funds for this chain indefinitely, and nothing else in the
					// metric surface separates that from "migration is just slow".
					telemetry.IncrCounterWithLabels(
						[]string{"thornode", "churn", "migration_no_target_vault"},
						float32(1),
						[]metrics.Label{telemetry.NewLabel("chain", chain.String())},
					)
					continue
				}

				// Only prioritise migration to unreceived ActiveVaults for gas assets.
				if coin.Asset.IsGasAsset() {
					var filteredVaults Vaults
					for _, activeVault := range targetVaults {
						// Do not use HasAsset function so as to use zero-amount Coins to mark scheduled migrations,
						// without double-counting outbound item migration amounts.
						hasAsset := false
						for _, activeVaultCoin := range activeVault.Coins {
							if activeVaultCoin.Asset.Equals(coin.Asset) {
								hasAsset = true
								break
							}
						}
						// If there are vaults that has never received (or in this block had a migration scheduled for)
						// this Asset, prioritise them.
						if !hasAsset {
							filteredVaults = append(filteredVaults, activeVault)
						}
					}
					if len(filteredVaults) != 0 {
						targetVaults = filteredVaults
					}
				}

				// GetMostSecure also takes into account migration outbound items.
				target := vm.k.GetMostSecure(ctx, targetVaults, mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod))
				// get address of asgard pubkey
				var addr common.Address
				addr, err = target.GetAddress(coin.Asset.GetChain())
				if err != nil {
					return err
				}

				// get index of target vault in active slice
				targetVaultIndex := -1
				for i, activeVault := range active {
					if target.PubKey.Equals(activeVault.PubKey) {
						targetVaultIndex = i
						break
					}
				}
				if targetVaultIndex == -1 {
					ctx.Logger().Error("fail to identify active vault", "pubkey", target.PubKey)
					continue
				}

				// figure the nth time, we've sent migration txs from this vault
				nth := retiringAge/migrateInterval + 1

				// for the last migration round, only migrate the final amount
				// of non-gas assets. For the last migration round + 1, then
				// transfer all of the remaining gas assets. This was added
				// because of a rare condition where during the last migration
				// round one of the txns failed (ie stuck txn) but the other
				// did not (ie gas asset). This left the vault with some
				// non-gas asset but no gas asset to transfer them, hence
				// getting churn into a stuck position until someone donated
				// ETH to resolve it.
				// Here we await for all non-gas assets to have left the vault
				// before we transfer the remaining gas asset to stop this
				// scenario from happening
				if nth >= migrationRounds && vault.CoinLengthByChain(coin.Asset.GetChain()) > 1 && coin.Asset.IsGasAsset() {
					continue
				}

				// Default amount set to total remaining amount. Relies on the
				// signer, to successfully send these funds while respecting
				// gas requirements (so it'll actually send slightly less)
				amt := coin.Amount
				if nth < migrationRounds { // migrate partial funds prior to the final round
					// each round of migration, about the same amount is sent.  For example, if 5 rounds:
					// Round 1 = 1/5 ( 20% of current, 20% of start)
					// Round 2 = 1/4 ( 25% of current, 20% of start)
					// Round 3 = 1/3 ( 33% of current, 20% of start)
					// Round 4 = 1/2 ( 50% of current, 20% of start)
					// Round 5 = 1/1 (100% of current, 20% of start)
					amt = amt.QuoUint64(uint64(1 + migrationRounds - nth)) // as nth < migrationRounds, the denominator is never zero
				}
				amt = cosmos.RoundToDecimal(amt, coin.Decimals)

				// minus gas costs for our transactions
				gasAsset := chain.GetGasAsset()
				if coin.Asset.Equals(gasAsset) {
					gasMgr := mgr.GasMgr()
					gas, err := gasMgr.GetMaxGas(ctx, coin.Asset.GetChain())
					if err != nil {
						ctx.Logger().Error("fail to get max gas: %w", err)
						return err
					}
					// if remainder is less than the gas amount, just send it all now
					if common.SafeSub(coin.Amount, amt).LTE(gas.Amount) {
						amt = coin.Amount
					}

					gasAmount := gas.Amount.MulUint64(uint64(vault.CoinLengthByChain(coin.Asset.GetChain())))

					// deduct estimated transaction fee from send amount
					amt = common.SafeSub(amt, gasAmount)

					// burn the remainder if amount after deducting gas is below dust threshold
					dustThreshold := chain.DustThreshold()
					if chain.Equals(common.XMRChain) && amt.GT(dustThreshold) {
						// THORChain tracks XMR at 8 decimals while the signer spends at 12.
						// Leave a dust-sized buffer so final-round migrations do not fail on
						// small spendable-balance deltas after atomic conversion and output
						// accounting.
						amt = common.SafeSub(amt, dustThreshold)
					}

					if amt.LTE(dustThreshold) && nth > migrationRounds {
						// No migration should be attempted, but only burn dust if there are no pending outbounds.
						// (That is, truly only dust remaining in the vault for this Coin.)
						if !coin.Amount.Equal(vault.Coins.GetCoin(coin.Asset).Amount) {
							continue
						}

						if chain.Equals(common.XRPChain) || chain.Equals(common.SOLChain) {
							ctx.Logger().Info("left coin is account reserve, thus burn it", "coin", coin, "gas", gasAmount)
						} else {
							ctx.Logger().Info("left coin is not enough to pay for gas, thus burn it", "coin", coin, "gas", gasAmount)
						}
						vault.SubFundsWithClamping(common.Coins{
							coin,
						})
						// the burn replaces any stale migrate of this coin
						if err := markReissued(&vault, coin.Asset.String()); err != nil {
							return err
						}
						// use reserve to subsidise the pool for the lost
						p, err := vm.k.GetPool(ctx, coin.Asset)
						if err != nil {
							return fmt.Errorf("fail to get pool for asset %s, err:%w", coin.Asset, err)
						}
						runeAmt := p.AssetValueInRune(coin.Amount)
						if !runeAmt.IsZero() {
							if err := vm.k.SendFromModuleToModule(ctx, ReserveName, AsgardName, common.NewCoins(common.NewCoin(common.RuneAsset(), runeAmt))); err != nil {
								return fmt.Errorf("fail to transfer RUNE from reserve to asgard,err:%w", err)
							}
						}
						p.BalanceRune = p.BalanceRune.Add(runeAmt)
						p.BalanceAsset = common.SafeSub(p.BalanceAsset, coin.Amount)
						if err := vm.k.SetPool(ctx, p); err != nil {
							return fmt.Errorf("fail to save pool: %w", err)
						}
						if err := vm.k.SetVault(ctx, vault); err != nil {
							return fmt.Errorf("fail to save vault: %w", err)
						}
						emitPoolBalanceChangedEvent(ctx,
							NewPoolMod(p.Asset, runeAmt, true, coin.Amount, false),
							"burn dust",
							mgr)
						continue
					}

					// on the final migration round(s), deduct amt by 1 XRP (1e8) so that we don't try to transfer any of the account reserve
					// the account reserve balance will be burned on the next migration round
					if nth >= migrationRounds && (chain.Equals(common.XRPChain) || chain.Equals(common.SOLChain)) {
						if amt.GT(dustThreshold) {
							amt = common.SafeSub(amt, dustThreshold)
						} else {
							// if amt <= dustThreshold / XRP/SOL reserve requirement, skip the transaction
							continue
						}
					}
				}
				toi := TxOutItem{
					Chain:            chain,
					InHash:           common.BlankTxID,
					ToAddress:        addr,
					VaultPubKey:      vault.PubKey,
					VaultPubKeyEddsa: txOutVaultPubKeyEddsa(chain, vault.PubKeyEddsa),
					VaultPubKeyFrost: vault.PubKeyFrost,
					Coin: common.Coin{
						Asset:  coin.Asset,
						Amount: amt,
					},
					Memo: NewMigrateMemo(ctx.BlockHeight()).String(),
				}
				ok, err := vm.txOutStore.TryAddTxOutItem(ctx, mgr, toi, cosmos.ZeroUint())
				if err != nil && !errors.Is(err, ErrNotEnoughToPayFee) {
					return err
				}
				if ok {
					// The reissue is scheduled: mark the stale migrates it replaces.
					if err := markReissued(&vault, coin.Asset.String()); err != nil {
						return err
					}

					// Migration scheduling having been successful, add a zero Amount of this Asset to the target ActiveVault
					// (which will not be set)
					// to prioritise target vaults without it for this block's migrations from other RetiringVaults.
					// These markers cover only migrations scheduled in this call; earlier queued
					// migrations from other RetiringVaults are not represented here.
					active[targetVaultIndex].AddFunds(common.NewCoins(common.NewCoin(coin.Asset, cosmos.ZeroUint())))

					vault.AppendPendingTxBlockHeights(ctx.BlockHeight(), mgr.GetConstants())
					if err := vm.k.SetVault(ctx, vault); err != nil {
						return fmt.Errorf("fail to save vault: %w", err)
					}
				}
			}
		}
	}
	return nil
}

// paySaverYield - takes a pool asset and total rune collected in yield to the pool, then pays out savers their proportion of yield based on its size (relative to dual side LPs) and the SynthYieldBasisPoints
func (vm *NetworkMgr) paySaverYield(ctx cosmos.Context, asset common.Asset, runeAmt cosmos.Uint) error {
	pool, err := vm.k.GetPool(ctx, asset.GetLayer1Asset())
	if err != nil {
		return err
	}

	// if saver's layer 1 pool is empty, skip
	// if the pool is not active, no need to pay synths for yield
	if pool.BalanceAsset.IsZero() || pool.Status != PoolAvailable {
		return nil
	}

	saver, err := vm.k.GetPool(ctx, asset.GetSyntheticAsset())
	if err != nil {
		return err
	}

	if saver.BalanceAsset.IsZero() || saver.LPUnits.IsZero() {
		return nil
	}

	basisPts, err := vm.k.GetMimir(ctx, constants.SynthYieldBasisPoints.String())
	if basisPts < 0 || err != nil {
		constAccessor := constants.GetConstantValues(vm.k.GetVersion())
		basisPts = constAccessor.GetInt64Value(constants.SynthYieldBasisPoints)
		if err != nil {
			ctx.Logger().Error("fail to fetch mimir value", "key", constants.SynthYieldBasisPoints.String(), "error", err)
			return err
		}
	}

	// scale yield to 0 as utilization approaches MaxSynthsForSaversYield
	max := vm.k.GetConfigInt64(ctx, constants.MaxSynthsForSaversYield)
	if max > 0 {
		maxSaversForSynthYield := cosmos.NewUint(uint64(max))
		synthSupply := vm.k.GetTotalSupply(ctx, pool.Asset.GetSyntheticAsset())
		pool.CalcUnits(synthSupply)
		synthPerPoolDepth := common.GetUncappedShare(pool.SynthUnits, pool.GetPoolUnits(), cosmos.NewUint(10_000))
		lostYield := common.GetUncappedShare(synthPerPoolDepth, maxSaversForSynthYield, cosmos.NewUint(uint64(basisPts)))
		basisPts = common.SafeSub(cosmos.NewUint(uint64(basisPts)), lostYield).BigInt().Int64()
	}

	if basisPts <= 0 {
		return nil
	}

	assetAmt := pool.RuneValueInAsset(runeAmt)
	// get the portion of the assetAmt based on the pool depth (asset * 2) and
	// the saver asset balance
	earnings := common.GetSafeShare(saver.BalanceAsset, pool.BalanceAsset.MulUint64(2), assetAmt)
	earnings = common.GetSafeShare(cosmos.NewUint(uint64(basisPts)), cosmos.NewUint(10_000), earnings)
	if earnings.IsZero() {
		return nil
	}

	// Use CacheContext for atomicity: all state mutations succeed or none persist
	cacheCtx, commit := ctx.CacheContext()

	// Mint the corresponding amount of synths
	coin := common.NewCoin(saver.Asset.GetSyntheticAsset(), earnings)
	if err = vm.k.MintToModule(cacheCtx, ModuleName, coin); err != nil {
		ctx.Logger().Error("fail to mint synth rewards", "error", err)
		return err
	}

	// send synths to asgard module
	if err = vm.k.SendFromModuleToModule(cacheCtx, ModuleName, AsgardName, common.NewCoins(coin)); err != nil {
		ctx.Logger().Error("fail to move module synths", "error", err)
		return err
	}

	// update synthetic saver state with new synths
	saver.BalanceAsset = saver.BalanceAsset.Add(earnings)
	if err = vm.k.SetPool(cacheCtx, saver); err != nil {
		ctx.Logger().Error("fail to save saver", "saver", saver.Asset, "error", err)
		return err
	}

	// emit event
	modAddress, err := vm.k.GetModuleAddress(ModuleName)
	if err != nil {
		return err
	}
	asgardAddress, err := vm.k.GetModuleAddress(AsgardName)
	if err != nil {
		return err
	}
	tx := common.NewTx(common.BlankTxID, modAddress, asgardAddress, common.NewCoins(coin), nil, "THOR-SAVERS-YIELD")
	donateEvt := NewEventDonate(saver.Asset, tx)
	if err := vm.eventMgr.EmitEvent(cacheCtx, donateEvt); err != nil {
		return errFailSaveEvent.Wrapf("fail to save donate events: %s", err)
	}

	commit()
	return nil
}

func (vm *NetworkMgr) POLCycle(ctx cosmos.Context, mgr Manager) error {
	maxDeposit := mgr.Keeper().GetConfigInt64(ctx, constants.POLMaxNetworkDeposit)
	movement := mgr.Keeper().GetConfigInt64(ctx, constants.POLMaxPoolMovement)
	target := mgr.Keeper().GetConfigInt64(ctx, constants.POLTargetSynthPerPoolDepth)
	buf := mgr.Keeper().GetConfigInt64(ctx, constants.POLBuffer)
	targetSynthPerPoolDepth := cosmos.NewUint(uint64(target))
	maxMovement := cosmos.NewUint(uint64(movement))
	buffer := cosmos.NewUint(uint64(buf))

	// if POLTargetSynthPerPoolDepth is zero, disable POL
	if target == 0 {
		return nil
	}

	pol, err := mgr.Keeper().GetPOL(ctx)
	if err != nil {
		return err
	}

	nodeAccounts, err := mgr.Keeper().ListActiveValidators(ctx)
	if err != nil {
		return err
	}
	if len(nodeAccounts) == 0 {
		return fmt.Errorf("dev err: no active node accounts")
	}
	signer := nodeAccounts[0].NodeAddress

	polAddress, err := mgr.Keeper().GetModuleAddress(ReserveName)
	if err != nil {
		return err
	}
	asgardAddress, err := mgr.Keeper().GetModuleAddress(AsgardName)
	if err != nil {
		return err
	}

	pools, mimirVals := vm.fetchPOLPools(ctx, mgr)

	if len(pools) == 0 {
		return fmt.Errorf("no POL pools")
	}

	// polPoolValue only changes when a POL add commits or POL is removed;
	// most adds fail validation (e.g. paused deposits) and leave it as is
	polValue := &polValueMemo{}
	for idx, pool := range pools {
		val := mimirVals[idx]

		// use a local copy so forced-withdraw mutation doesn't leak to subsequent iterations
		loopTarget := targetSynthPerPoolDepth

		synthSupply := mgr.Keeper().GetTotalSupply(ctx, pool.Asset.GetSyntheticAsset())
		pool.CalcUnits(synthSupply)
		synthPerPoolDepth := common.GetUncappedShare(pool.SynthUnits, pool.GetPoolUnits(), cosmos.NewUint(10_000))

		// forced withdraw: val == 2 or pool not available — bypass buffer check
		if val == 2 || pool.Status != PoolAvailable {
			if err := vm.removePOLLiquidity(ctx, pool, polAddress, asgardAddress, signer, maxMovement, synthPerPoolDepth, cosmos.NewUint(10_000), mgr); err != nil {
				ctx.Logger().Error("fail to manage POL in pool", "pool", pool.Asset.String(), "error", err)
			}
			polValue.reset()
			continue
		}

		// detect if we need to deposit rune
		if common.SafeSub(synthPerPoolDepth, buffer).GT(loopTarget) {
			if maxDeposit <= pol.CurrentDeposit().Int64() {
				ctx.Logger().Info("maximum rune deployed from POL")
				continue
			}
			if isLUVIOverhangGuarded(ctx, mgr.Keeper(), pool, synthSupply) {
				ctx.Logger().Info("skip POL deposit, pool is in synth overhang", "pool", pool.Asset.String(), "synth supply", synthSupply.String(), "asset depth", pool.BalanceAsset.String())
				continue
			}
			if err := vm.addPOLLiquidity(ctx, pool, polAddress, asgardAddress, signer, maxMovement, synthPerPoolDepth, loopTarget, mgr, polValue); err != nil {
				ctx.Logger().Error("fail to manage POL in pool", "pool", pool.Asset.String(), "error", err)
			}
			continue
		}

		// detect if we need to withdraw rune
		if synthPerPoolDepth.Add(buffer).LT(loopTarget) {
			if err := vm.removePOLLiquidity(ctx, pool, polAddress, asgardAddress, signer, maxMovement, synthPerPoolDepth, loopTarget, mgr); err != nil {
				ctx.Logger().Error("fail to manage POL in pool", "pool", pool.Asset.String(), "error", err)
			}
			polValue.reset()
		}
	}

	return nil
}

// POLReserveSnapshot picks the POL Reserve target once per POLCycle: the
// eligible pool that earned the most liquidity fees this cycle per unit of RUNE
// depth. It also resets the cycle's fee counters.
func (vm *NetworkMgr) POLReserveSnapshot(ctx cosmos.Context, mgr Manager) error {
	polCycle := mgr.Keeper().GetConfigInt64(ctx, constants.POLCycle)
	if polCycle <= 0 || ctx.BlockHeight()%polCycle != 0 {
		return nil
	}

	drainPool, _, draining := activePOLDrain(ctx, mgr)

	iterator := mgr.Keeper().GetPoolIterator(ctx)
	var bestPool Pool
	var bestFee uint64
	var bestScore cosmos.Uint
	bestFound := false

	for ; iterator.Valid(); iterator.Next() {
		var pool Pool
		if err := mgr.Keeper().Cdc().Unmarshal(iterator.Value(), &pool); err != nil {
			ctx.Logger().Error("fail to unmarshal pool", "error", err)
			continue
		}
		if !polReserveDeployable(ctx, mgr, pool) {
			continue
		}
		// the add liquidity handler would reject the deposit; pick another pool
		if isLUVIOverhangGuarded(ctx, mgr.Keeper(), pool, mgr.Keeper().GetTotalSupply(ctx, pool.Asset.GetSyntheticAsset())) {
			continue
		}
		// a pool being drained cannot take deposits (LP lockup)
		if draining && pool.Asset.Equals(drainPool.Asset) {
			continue
		}

		fee, err := mgr.Keeper().GetPOLCycleLiquidityFee(ctx, pool.Asset)
		if err != nil || fee == 0 {
			continue
		}

		score := common.GetUncappedShare(cosmos.NewUint(fee), pool.BalanceRune, cosmos.NewUint(1e18))
		if !bestFound || score.GT(bestScore) {
			bestPool = pool
			bestFee = fee
			bestScore = score
			bestFound = true
		}
	}
	iterator.Close()

	if bestFound {
		mgr.Keeper().SetPOLReserveTarget(ctx, bestPool.Asset)
		selectEvt := NewEventPOLReserveSelect(bestPool.Asset, cosmos.NewUint(bestFee), bestPool.BalanceRune)
		if err := mgr.EventMgr().EmitEvent(ctx, selectEvt); err != nil {
			ctx.Logger().Error("fail to emit pol reserve select event", "error", err)
		}
		ctx.Logger().Info(
			"POL Reserve snapshot selected pool",
			"pool", bestPool.Asset.String(),
			"liquidity_fee", bestFee,
			"rune_depth", bestPool.BalanceRune.String(),
		)
	} else {
		mgr.Keeper().ClearPOLReserveTarget(ctx)
		ctx.Logger().Info("POL Reserve snapshot found no eligible pool with fees")
	}

	mgr.Keeper().ResetPOLCycleLiquidityFees(ctx)
	return nil
}

// polReserveTargetPool returns the pool the POL Reserve deploys into: the last
// snapshot's pick.
func (vm *NetworkMgr) polReserveTargetPool(ctx cosmos.Context, mgr Manager) (Pool, bool) {
	asset, found, err := mgr.Keeper().GetPOLReserveTarget(ctx)
	if err != nil {
		ctx.Logger().Error("fail to get pol reserve target", "error", err)
		return Pool{}, false
	}
	if !found {
		return Pool{}, false
	}
	pool, err := mgr.Keeper().GetPool(ctx, asset)
	if err != nil || pool.IsEmpty() {
		return Pool{}, false
	}
	return pool, true
}

// POLReserveCycle deploys RUNE from the pol_reserve module into the current
// target pool each block. When the target cannot take deposits the RUNE stays
// in pol_reserve until it can, or until a new target is picked.
func (vm *NetworkMgr) POLReserveCycle(ctx cosmos.Context, mgr Manager) error {
	maxDeployment := cosmos.SafeUintFromInt64(mgr.Keeper().GetConfigInt64(ctx, constants.POLReserveMaxDeployment))
	if maxDeployment.IsZero() {
		return nil
	}

	bal := mgr.Keeper().GetRuneBalanceOfModule(ctx, POLReserveName)
	if bal.IsZero() {
		return nil
	}
	if mgr.Keeper().IsGlobalTradingHalted(ctx) {
		return nil
	}

	targetPool, found := vm.polReserveTargetPool(ctx, mgr)
	if !found || !polReserveDeployable(ctx, mgr, targetPool) {
		return nil
	}
	// the add liquidity handler would reject the deposit; keep the RUNE in
	// pol_reserve until the pool leaves synth overhang
	if isLUVIOverhangGuarded(ctx, mgr.Keeper(), targetPool, mgr.Keeper().GetTotalSupply(ctx, targetPool.Asset.GetSyntheticAsset())) {
		return nil
	}
	if drainPool, _, draining := activePOLDrain(ctx, mgr); draining && drainPool.Asset.Equals(targetPool.Asset) {
		return nil
	}

	// Calculate deployment amount
	runeAmt := bal
	if runeAmt.GT(maxDeployment) {
		runeAmt = maxDeployment
	}

	nodeAccounts, err := mgr.Keeper().ListActiveValidators(ctx)
	if err != nil {
		return err
	}
	if len(nodeAccounts) == 0 {
		return fmt.Errorf("dev err: no active node accounts")
	}
	signer := nodeAccounts[0].NodeAddress

	polAddress, err := mgr.Keeper().GetModuleAddress(POLReserveName)
	if err != nil {
		return err
	}
	asgardAddress, err := mgr.Keeper().GetModuleAddress(AsgardName)
	if err != nil {
		return err
	}

	handler := newLuviProtocolHandler(mgr)
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), runeAmt))

	// Use CacheContext for atomicity: all state mutations succeed or none persist
	cacheCtx, commit := ctx.CacheContext()

	if err = mgr.Keeper().SendFromModuleToModule(cacheCtx, POLReserveName, AsgardName, coins); err != nil {
		return fmt.Errorf("fail to transfer from pol_reserve to asgard: %w", err)
	}

	tx := common.NewTx(common.BlankTxID, polAddress, asgardAddress, coins, nil, "THOR-POL-RESERVE-ADD")
	msg := NewMsgAddLiquidity(tx, targetPool.Asset, runeAmt, cosmos.ZeroUint(), polAddress, common.NoAddress, common.NoAddress, cosmos.ZeroUint(), signer)
	if _, err = handler(cacheCtx, msg); err != nil {
		return fmt.Errorf("fail to add POL Reserve liquidity to %s: %w", targetPool.Asset.String(), err)
	}

	// Update per-pool deposit tracking
	deposit, err := mgr.Keeper().GetPOLReserveDeposit(cacheCtx, targetPool.Asset)
	if err != nil {
		return fmt.Errorf("fail to get pol reserve deposit: %w", err)
	}
	deposit.RuneDeposited = deposit.RuneDeposited.Add(runeAmt)
	if err = mgr.Keeper().SetPOLReserveDeposit(cacheCtx, deposit); err != nil {
		return fmt.Errorf("fail to set pol reserve deposit: %w", err)
	}

	// Emit deployment event
	deployEvt := NewEventPOLReserveDeploy(targetPool.Asset, runeAmt)
	if err = mgr.EventMgr().EmitEvent(cacheCtx, deployEvt); err != nil {
		ctx.Logger().Error("fail to emit pol reserve deploy event", "error", err)
	}

	commit()

	ctx.Logger().Info(
		"POL Reserve deployed",
		"pool", targetPool.Asset.String(),
		"amount", runeAmt.String(),
	)

	return nil
}

// POLReserveDrain withdraws RUNE from the DrainPOLPool POL Reserve position back
// into pol_reserve at DrainRunePerBlock, starting the block after the drain is
// switched on. Withdrawals are whole basis points of the position, so RUNE owed
// below one basis point accrues until it covers one. Blocks where the position
// cannot be withdrawn (halts, pauses, LP lockup) accrue nothing.
func (vm *NetworkMgr) POLReserveDrain(ctx cosmos.Context, mgr Manager) error {
	k := mgr.Keeper()
	drainPool, rate, active := activePOLDrain(ctx, mgr)
	stateAsset, owed, found, err := k.GetPOLReserveDrainState(ctx)
	if err != nil {
		return fmt.Errorf("fail to get pol reserve drain state: %w", err)
	}
	if !active {
		if found {
			k.ClearPOLReserveDrainState(ctx)
		}
		return nil
	}
	asset := drainPool.Asset
	if !found || !stateAsset.Equals(asset) {
		// start owing from the next block; switching pools drops the old balance
		k.SetPOLReserveDrainState(ctx, asset, cosmos.ZeroUint())
		return nil
	}

	polAddress, err := k.GetModuleAddress(POLReserveName)
	if err != nil {
		return err
	}
	lp, err := k.GetLiquidityProvider(ctx, asset, polAddress)
	if err != nil {
		return fmt.Errorf("fail to get pol reserve liquidity provider: %w", err)
	}
	if lp.Units.IsZero() {
		if !owed.IsZero() {
			k.SetPOLReserveDrainState(ctx, asset, cosmos.ZeroUint())
		}
		return nil
	}
	if !polReserveDrainable(ctx, mgr, drainPool, lp) {
		return nil
	}

	newOwed := owed.Add(rate)

	// value the position in RUNE, as removePOLLiquidity does
	pool := drainPool
	pool.CalcUnits(k.GetTotalSupply(ctx, asset.GetSyntheticAsset()))
	lpValue := common.GetSafeShare(lp.Units, pool.GetPoolUnits(), pool.BalanceRune).MulUint64(2)
	if lpValue.IsZero() {
		return nil
	}
	// round down to whole basis points covered by the RUNE owed
	basisPts := newOwed.MulUint64(constants.MaxBasisPts).Quo(lpValue)
	if basisPts.GT(cosmos.NewUint(constants.MaxBasisPts)) {
		basisPts = cosmos.NewUint(constants.MaxBasisPts)
	}
	if basisPts.IsZero() {
		k.SetPOLReserveDrainState(ctx, asset, newOwed)
		return nil
	}

	nodeAccounts, err := k.ListActiveValidators(ctx)
	if err != nil {
		return err
	}
	if len(nodeAccounts) == 0 {
		return fmt.Errorf("dev err: no active node accounts")
	}
	signer := nodeAccounts[0].NodeAddress
	asgardAddress, err := k.GetModuleAddress(AsgardName)
	if err != nil {
		return err
	}

	// Use CacheContext for atomicity: a failed withdraw keeps this block's accrual out too
	cacheCtx, commit := ctx.CacheContext()

	balBefore := k.GetRuneBalanceOfModule(cacheCtx, POLReserveName)
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.ZeroUint()))
	tx := common.NewTx(common.BlankTxID, polAddress, asgardAddress, coins, nil, "THOR-POL-RESERVE-DRAIN")
	msg := NewMsgWithdrawLiquidity(tx, polAddress, basisPts, asset, common.RuneAsset(), signer)
	if _, err = NewInternalHandler(mgr)(cacheCtx, msg); err != nil {
		return fmt.Errorf("fail to drain POL Reserve liquidity from %s: %w", asset.String(), err)
	}
	// RuneDeposited stays cumulative; drained RUNE is in the pol_reserve_drain events
	received := common.SafeSub(k.GetRuneBalanceOfModule(cacheCtx, POLReserveName), balBefore)

	lpAfter, err := k.GetLiquidityProvider(cacheCtx, asset, polAddress)
	if err != nil {
		return fmt.Errorf("fail to get pol reserve liquidity provider: %w", err)
	}
	owedAfter := common.SafeSub(newOwed, received)
	if lpAfter.Units.IsZero() {
		owedAfter = cosmos.ZeroUint()
	}
	k.SetPOLReserveDrainState(cacheCtx, asset, owedAfter)

	drainEvt := NewEventPOLReserveDrain(asset, basisPts, received)
	if err = mgr.EventMgr().EmitEvent(cacheCtx, drainEvt); err != nil {
		ctx.Logger().Error("fail to emit pol reserve drain event", "error", err)
	}

	commit()

	ctx.Logger().Info(
		"POL Reserve drained",
		"pool", asset.String(),
		"basis_points", basisPts.String(),
		"amount", received.String(),
	)

	return nil
}

// generated a filtered list of pools that the POL is active with
func (mv *NetworkMgr) fetchPOLPools(ctx cosmos.Context, mgr Manager) (Pools, []int64) {
	var pools Pools
	mimirVals := make([]int64, 0)
	iterator := mgr.Keeper().GetPoolIterator(ctx)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		var pool Pool
		err := mgr.Keeper().Cdc().Unmarshal(iterator.Value(), &pool)
		if err != nil {
			ctx.Logger().Error("fail to unmarshal pool", "pool", pool.Asset.String(), "error", err)
			continue
		}

		if pool.Asset.IsSyntheticAsset() {
			continue
		}

		if pool.BalanceRune.IsZero() {
			continue
		}

		if pool.Status == PoolSuspended {
			continue
		}

		if mgr.Keeper().IsChainTradingHalted(ctx, pool.Asset.GetChain()) || mgr.Keeper().IsGlobalTradingHalted(ctx) {
			continue
		}

		// The POL key for the ETH.ETH pool would be POL-ETH-ETH .
		key := "POL-" + pool.Asset.MimirString()
		val, err := mgr.Keeper().GetMimir(ctx, key)
		if err != nil {
			ctx.Logger().Error("fail to manage POL in pool", "pool", pool.Asset.String(), "error", err)
			continue
		}

		// -1 is unset default behaviour; 0 is off (paused); 1 is on; 2 (elsewhere) is forced withdraw.
		switch val {
		case -1:
			continue // unset default behaviour:  pause POL movements
		case 0:
			continue // off behaviour:  pause POL movements
		case 1, 2:
			// 1: on behaviour - POL is enabled
			// 2: forced withdraw - handled in POLCycle
		default:
			continue // unknown value: fail-closed, skip pool
		}

		pools = append(pools, pool)
		mimirVals = append(mimirVals, val)
	}

	return pools, mimirVals
}

func (vm *NetworkMgr) addPOLLiquidity(
	ctx cosmos.Context,
	pool Pool,
	polAddress, asgardAddress common.Address,
	signer cosmos.AccAddress,
	maxMovement, synthPerPoolDepth, targetSynthPerPoolDepth cosmos.Uint,
	mgr Manager,
	polValue *polValueMemo,
) error {
	handler := newLuviProtocolHandler(mgr)

	// NOTE: move is in hundredths of a basis point
	move := synthPerPoolDepth.Sub(targetSynthPerPoolDepth).MulUint64(100)
	if move.GT(maxMovement) {
		move = maxMovement
	}

	runeAmt := common.GetSafeShare(move, cosmos.NewUint(1000_000), pool.BalanceRune)
	if runeAmt.IsZero() {
		return nil
	}
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), runeAmt))

	// rune pool tracks the reserve and pooler unit shares of pol
	runePool, err := mgr.Keeper().GetRUNEPool(ctx)
	if err != nil {
		return fmt.Errorf("fail to get rune pool: %s", err)
	}

	// if there are no units, this is the initial deposit
	depositUnits := runeAmt

	// check balance
	bal := mgr.Keeper().GetRuneBalanceOfModule(ctx, ReserveName)
	if runeAmt.GT(bal) {
		return nil
	}
	if err = mgr.Keeper().SendFromModuleToModule(ctx, ReserveName, AsgardName, coins); err != nil {
		return err
	}

	// Most adds fail validation (e.g. paused deposits), so the rune pool value
	// is read only once the deposit succeeds. The deposit runs in a cache
	// context, so ctx still holds the pools, synth supply and POL position from
	// before it; the reserve to asgard send above changes none of them.
	depositCtx, commitDeposit := ctx.CacheContext()
	tx := common.NewTx(common.BlankTxID, polAddress, asgardAddress, coins, nil, "THOR-POL-ADD")
	msg := NewMsgAddLiquidity(tx, pool.Asset, runeAmt, cosmos.ZeroUint(), polAddress, common.NoAddress, common.NoAddress, cosmos.ZeroUint(), signer)
	_, err = handler(depositCtx, msg)

	// compute the new provider units
	if err == nil && !runePool.TotalUnits().IsZero() {
		var rpValue cosmos.Uint
		rpValue, err = polValue.runePoolValue(ctx, mgr)
		if err != nil {
			err = fmt.Errorf("fail to get rune pool value: %s", err)
		} else {
			depositUnits = common.GetSafeShare(runeAmt, rpValue, runePool.TotalUnits())
		}
	}
	if err != nil {
		handlerErr := err
		// revert the rune back to the reserve
		if err = mgr.Keeper().SendFromModuleToModule(ctx, AsgardName, ReserveName, coins); err != nil {
			return err
		}
		return handlerErr
	}
	commitDeposit()
	polValue.reset()

	// deposit was successful, update the rune pool units accordingly
	runePool.ReserveUnits = runePool.ReserveUnits.Add(depositUnits)
	mgr.Keeper().SetRUNEPool(ctx, runePool)

	// rebalance ownership from reserve to poolers if able
	err = reserveExitRUNEPool(ctx, mgr)
	if err != nil {
		return fmt.Errorf("fail to exit runepool: %s", err)
	}
	return nil
}

func (vm *NetworkMgr) removePOLLiquidity(
	ctx cosmos.Context,
	pool Pool,
	polAddress, asgardAddress common.Address,
	signer cosmos.AccAddress,
	maxMovement, synthPerPoolDepth, targetSynthPerPoolDepth cosmos.Uint,
	mgr Manager,
) error {
	handler := newLuviProtocolHandler(mgr)

	lp, err := mgr.Keeper().GetLiquidityProvider(ctx, pool.Asset, polAddress)
	if err != nil {
		return err
	}
	if lp.Units.IsZero() {
		// no LP position to withdraw
		return nil
	}

	// NOTE: move is in hundredths of a basis point
	move := targetSynthPerPoolDepth.Sub(synthPerPoolDepth).MulUint64(100)
	if move.GT(maxMovement) {
		move = maxMovement
	}

	runeAmt := common.GetSafeShare(move, cosmos.NewUint(1000_000), pool.BalanceRune)
	if runeAmt.IsZero() {
		return nil
	}
	maxBps := cosmos.NewUint(constants.MaxBasisPts)
	lpRune := common.GetSafeShare(lp.Units, pool.GetPoolUnits(), pool.BalanceRune).MulUint64(2)
	basisPts := common.GetSafeShare(runeAmt, lpRune, maxBps)

	// if the move is smaller than 1 basis point of the position, withdraw 1 basis point
	if basisPts.IsZero() {
		basisPts = cosmos.OneUint()
	}

	// adjust rune amount to reflect basis points of withdraw
	runeAmt = common.GetSafeShare(basisPts, maxBps, lpRune)

	// rune pool tracks the reserve and pooler unit shares of pol
	runePool, err := mgr.Keeper().GetRUNEPool(ctx)
	if err != nil {
		return fmt.Errorf("fail to get runepool: %s", err)
	}

	// reserve acquires corresponding runepool units that will be withdrawn
	var rpValue cosmos.Uint
	rpValue, err = runePoolValue(ctx, mgr)
	if err != nil {
		return fmt.Errorf("fail to get rune pool value: %s", err)
	}
	reserveRunePoolValue := common.GetSafeShare(runePool.ReserveUnits, runePool.TotalUnits(), rpValue)

	// Use CacheContext for atomicity: if rebalance succeeds but handler fails,
	// all state changes (including rebalance) are automatically rolled back.
	cacheCtx, commit := ctx.CacheContext()

	if reserveRunePoolValue.LT(runeAmt) {
		rebalanceRune := common.SafeSub(runeAmt, reserveRunePoolValue)
		err = reserveEnterRUNEPool(cacheCtx, mgr, rebalanceRune)
		if err != nil {
			return fmt.Errorf("fail to enter runepool: %s", err)
		}

		// fetch updated runepool
		runePool, err = mgr.Keeper().GetRUNEPool(cacheCtx)
		if err != nil {
			return fmt.Errorf("fail to get runepool: %s", err)
		}

		// re-fetch rpValue after reserveEnterRUNEPool changed the RUNEPool module balance
		rpValue, err = runePoolValue(cacheCtx, mgr)
		if err != nil {
			return fmt.Errorf("fail to get rune pool value: %s", err)
		}
	}

	// process the withdraw
	withdrawUnits := common.GetSafeShare(runeAmt, rpValue, runePool.TotalUnits())
	coins := common.NewCoins(common.NewCoin(common.RuneAsset(), cosmos.ZeroUint()))
	tx := common.NewTx(common.BlankTxID, polAddress, asgardAddress, coins, nil, "THOR-POL-REMOVE")
	msg := NewMsgWithdrawLiquidity(
		tx,
		polAddress,
		basisPts,
		pool.Asset,
		common.RuneAsset(),
		signer,
	)

	_, err = handler(cacheCtx, msg)
	if err != nil {
		return err
	}

	// withdraw was successful, update the runepool units accordingly
	runePool.ReserveUnits = common.SafeSub(runePool.ReserveUnits, withdrawUnits)
	mgr.Keeper().SetRUNEPool(cacheCtx, runePool)

	commit()
	return nil
}

// TriggerKeygen generate a record to instruct signer kick off keygen process
func (vm *NetworkMgr) TriggerKeygen(ctx cosmos.Context, nas NodeAccounts) error {
	return vm.triggerKeygen(ctx, nas, AsgardKeygen)
}

func (vm *NetworkMgr) TriggerXMRKeygen(ctx cosmos.Context, nas NodeAccounts) error {
	return vm.triggerKeygen(ctx, nas, XMRMonovaultKeygen)
}

func (vm *NetworkMgr) triggerKeygen(ctx cosmos.Context, nas NodeAccounts, keygenType types.KeygenType) error {
	return vm.scheduleKeygen(ctx, nas, keygenType, ctx.BlockHeight())
}

func (vm *NetworkMgr) scheduleKeygen(ctx cosmos.Context, nas NodeAccounts, keygenType types.KeygenType, keygenHeight int64) error {
	if ctx.BlockHeight() != genesisBlockHeight {
		halt, err := vm.k.GetMimir(ctx, "HaltChurning")
		if halt > 0 && halt <= ctx.BlockHeight() && err == nil {
			ctx.Logger().Info("churn event skipped due to mimir has halted churning")
			return nil
		}
	}
	eligible, err := keygenEligibleNodeAccounts(ctx, vm.k, nas)
	if err != nil {
		return err
	}
	if err = validateKeygenEligibleThreshold(nas, eligible); err != nil {
		// An error here aborts the entire churn (all-or-nothing under the churn
		// CacheContext), so a handful of ForcedToLeave nodes shrinking a group
		// below threshold+1 can deadlock churn indefinitely with no metric.
		// The reason is derived from the closed set of eligibility outcomes, not
		// from the error text.
		reason := "below_eligible_threshold"
		if len(eligible) == 0 {
			reason = "no_eligible_members"
		}
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "churn", "keygen_schedule_failed"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", reason)},
		)
		return err
	}
	nas = eligible

	var members []string
	for i := range nas {
		members = append(members, nas[i].PubKeySet.Secp256k1.String())
	}
	keygen, err := NewKeygen(keygenHeight, members, keygenType)
	if err != nil {
		return fmt.Errorf("fail to create a new keygen: %w", err)
	}
	keygenBlock, err := vm.k.GetKeygenBlock(ctx, keygenHeight)
	if err != nil {
		return fmt.Errorf("fail to get keygen block from data store: %w", err)
	}

	if !keygenBlock.Contains(keygen) {
		keygenBlock.Keygens = append(keygenBlock.Keygens, keygen)
	}

	// check if we already have a an active vault with the same membership,
	// skip if we do
	active, err := vm.k.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return fmt.Errorf("fail to get active vaults: %w", err)
	}
	for _, vault := range active {
		if !vault.MembershipEquals(keygen.GetMembers()) {
			continue
		}
		if keygenType == XMRMonovaultKeygen && !vault.HasChain(common.XMRChain) {
			continue
		}
		if keygenType == AsgardKeygen && vault.HasChain(common.XMRChain) {
			continue
		}
		if vault.Status == ActiveVault {
			ctx.Logger().Info("skip keygen due to vault already existing")
			return nil
		}
	}

	vm.k.SetKeygenBlock(ctx, keygenBlock)
	// The denominator for keygen failure: churn actually reached the point of
	// asking the nodes to do work. Separates the regular Asgard path from the
	// independent XMR monovault path.
	telemetry.IncrCounterWithLabels(
		[]string{"thornode", "churn", "keygen_scheduled"}, 1,
		[]metrics.Label{telemetry.NewLabel("keygen_type", keygenType.String())},
	)
	// clear the init vault
	initVaults, err := vm.k.GetAsgardVaultsByStatus(ctx, InitVault)
	if err != nil {
		ctx.Logger().Error("fail to get init vault", "error", err)
		return nil
	}
	for _, v := range initVaults {
		if v.HasFunds() {
			continue
		}
		v.UpdateStatus(InactiveVault, ctx.BlockHeight())
		if err := vm.k.SetVault(ctx, v); err != nil {
			ctx.Logger().Error("fail to save vault", "error", err)
		}
	}
	return nil
}

// storeVaultAddressMappings stores address-to-pubkey mappings for a vault across
// all of its chains, using the pubkey matching each chain's signing algorithm.
func storeVaultAddressMappings(ctx cosmos.Context, k keeper.Keeper, vault Vault) {
	for _, chainStr := range vault.Chains {
		chain, err := common.NewChain(chainStr)
		if err != nil {
			ctx.Logger().Error("fail to parse chain", "chain", chainStr, "error", err)
			continue
		}

		pubkey, err := vault.AlgoPubKey(chain)
		if err != nil || pubkey.IsEmpty() {
			continue
		}

		addr, err := pubkey.GetAddress(chain)
		if err != nil {
			ctx.Logger().Error("fail to get address for chain", "chain", chain, "pubkey", pubkey, "error", err)
			continue
		}
		k.SetAddrPubKey(ctx, addr, pubkey)
		ctx.Logger().Debug("stored address-pubkey mapping", "chain", chain, "address", addr, "pubkey", pubkey)
	}
}

// RotateVault update vault to Retiring and new vault to active
func (vm *NetworkMgr) RotateVault(ctx cosmos.Context, vault Vault) error {
	active, err := vm.k.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return err
	}

	// find vaults the new vault conflicts with, mark them as inactive
	for _, asgard := range active {
		conflicts := false
		switch {
		case vault.HasChain(common.XMRChain):
			conflicts = asgard.HasChain(common.XMRChain)
		default:
			if asgard.HasChain(common.XMRChain) {
				conflicts = false
				break
			}
			for _, member := range asgard.GetMembership() {
				if vault.Contains(member) {
					conflicts = true
					break
				}
			}
		}
		if !conflicts {
			continue
		}
		asgard.UpdateStatus(RetiringVault, ctx.BlockHeight())
		if err := vm.k.SetVault(ctx, asgard); err != nil {
			return err
		}
		// A chain the outgoing vault served and its replacement does not was dropped by
		// the replacement's keygen, so it is dated by that keygen rather than by this
		// rotation. Recorded so chain activation cannot re-stamp it from an older readiness
		// proof once this vault has migrated out and taken the evidence with it. The XMR
		// family is pinned to {THOR, XMR} and never activated, so it records nothing.
		if !isChainActivationExempt(asgard) {
			for _, chain := range asgard.GetChains() {
				if !chain.IsTHORChain() && !vault.HasChain(chain) {
					vm.k.SetChainDroppedHeight(ctx, chain, vault.BlockHeight)
				}
			}
		}

		storeVaultAddressMappings(ctx, vm.k, asgard)

		ctx.EventManager().EmitEvent(
			cosmos.NewEvent(EventTypeInactiveVault,
				cosmos.NewAttribute("set asgard vault to inactive", asgard.PubKey.String())),
		)
	}

	// Update Node account membership
	for _, member := range vault.GetMembership() {
		na, err := vm.k.GetNodeAccountByPubKey(ctx, member)
		if err != nil {
			return err
		}
		na.TryAddSignerPubKey(vault.PubKey)
		if !vault.PubKeyFrost.IsEmpty() && !vault.PubKeyFrost.Equals(vault.PubKey) {
			na.TryAddSignerPubKey(vault.PubKeyFrost)
		}
		if err := vm.k.SetNodeAccount(ctx, na); err != nil {
			return err
		}
	}

	vault.UpdateStatus(ActiveVault, ctx.BlockHeight())
	if err := vm.k.SetVault(ctx, vault); err != nil {
		return err
	}

	// Store address-to-pubkey mappings for the new active vault
	storeVaultAddressMappings(ctx, vm.k, vault)

	ctx.EventManager().EmitEvent(
		cosmos.NewEvent(EventTypeActiveVault,
			cosmos.NewAttribute("add new asgard vault", vault.PubKey.String())),
	)
	if err := vm.cleanupAsgardIndex(ctx); err != nil {
		ctx.Logger().Error("fail to clean up asgard index", "error", err)
	}
	return nil
}

func (vm *NetworkMgr) cleanupAsgardIndex(ctx cosmos.Context) error {
	asgards, err := vm.k.GetAsgardVaults(ctx)
	if err != nil {
		return fmt.Errorf("fail to get all asgards,err: %w", err)
	}
	for _, vault := range asgards {
		if vault.PubKey.IsEmpty() {
			continue
		}
		if !vault.IsAsgard() {
			continue
		}
		if vault.Status == InactiveVault {
			if err := vm.k.RemoveFromAsgardIndex(ctx, vault.PubKey); err != nil {
				ctx.Logger().Error("fail to remove inactive asgard from index", "error", err)
			}
		}
	}
	return nil
}

func (vm *NetworkMgr) withdrawSavers(ctx cosmos.Context, pool Pool, na NodeAccount, mgr Manager) (done bool, err error) {
	handler := newLuviProtocolHandler(mgr)
	lpPerIteration := mgr.Keeper().GetConfigInt64(ctx, constants.RagnarokProcessNumOfLPPerIteration)
	totalCount := int64(0)

	saverIterator := vm.k.GetLiquidityProviderIterator(ctx, pool.Asset.GetSyntheticAsset())
	defer saverIterator.Close()
	for ; saverIterator.Valid(); saverIterator.Next() {
		var lp LiquidityProvider
		if err = vm.k.Cdc().Unmarshal(saverIterator.Value(), &lp); err != nil {
			return false, fmt.Errorf("fail to unmarshal liquidity provider, err: %w", err)
		}

		// A record with no units and no pending balances has nothing to claim,
		// so it is safe to remove without a payout. This also cleans up any
		// zero-unit records left behind by a prior successful withdraw.
		if lp.Units.IsZero() && lp.PendingAsset.IsZero() && lp.PendingRune.IsZero() {
			vm.k.RemoveLiquidityProvider(ctx, lp)
			continue
		}

		// create the saver withdraw message
		tx := common.GetRagnarokTx(pool.Asset.GetChain(), lp.AssetAddress, lp.AssetAddress)
		tx.ID, err = common.NewTxID(tx.Hash(ctx.BlockHeight()))
		if err != nil {
			ctx.Logger().Error("fail to create tx id", "error", err, "tx", tx)
			return false, fmt.Errorf("fail to create tx id: %w", err)
		}
		withdrawMsg := NewMsgWithdrawLiquidity(
			tx,
			lp.AssetAddress,
			cosmos.NewUint(uint64(MaxWithdrawBasisPoints)),
			pool.Asset.GetSyntheticAsset(),
			common.EmptyAsset,
			na.NodeAddress,
		)

		// best effort to process the withdraw
		ctx.Logger().Info("ragnarok saver", "pool", pool.Asset, "saver", lp.AssetAddress, "txid", tx.ID)
		_, herr := handler(ctx, withdrawMsg)
		if herr != nil {
			// The internal handler runs in a CacheContext that is discarded on
			// error, so a failed withdraw commits neither a payout nor any pool
			// accounting. Only remove the saver record when the position is
			// unrecoverable dust (payout below the outbound fee); for any other
			// (potentially transient) error keep the record so it is retried in a
			// later interval rather than deleting a saver's claim without paying
			// them. Because such a record remains in the iterator, totalCount
			// stays non-zero and the pool is not finalized until it clears.
			if errors.Is(herr, ErrNotEnoughToPayFee) {
				ctx.Logger().Info("saver withdraw below outbound fee, removing dust saver", "address", lp.AssetAddress, "error", herr)
				vm.k.RemoveLiquidityProvider(ctx, lp)
			} else {
				ctx.Logger().Error("saver withdraw failed, will retry", "address", lp.AssetAddress, "error", herr)
			}
		}

		// only process up to the max per iteration of savers per fund migration interval
		totalCount++
		if totalCount >= lpPerIteration {
			break
		}
	}

	// return false if there were any savers processed this round; a later round
	// that processes zero savers confirms all have been withdrawn (or removed)
	// and lets queued saver swaps settle before synth redemption proceeds.
	if totalCount > 0 {
		ctx.Logger().Info("savers withdrawn", "count", totalCount, "pool", pool.Asset)
		return false, nil
	}

	// return true (done) if there were no savers to withdraw this round
	return true, nil
}

func (vm *NetworkMgr) withdrawLPs(ctx cosmos.Context, pool Pool, na NodeAccount, mgr Manager) (done bool) {
	handler := newLuviProtocolHandler(mgr)
	lpPerIteration := mgr.Keeper().GetConfigInt64(ctx, constants.RagnarokProcessNumOfLPPerIteration)
	totalCount := int64(0)
	// retryRemaining tracks whether any LP could not be withdrawn for a
	// potentially transient/recoverable reason and must be retried in a later
	// interval rather than being deleted without a payout.
	retryRemaining := false
	// A dual-address LP is withdrawn symmetrically, and the handler schedules the
	// asset outbound before the RUNE one - so an asset leg that cannot cover its
	// own outbound fee rolls the whole withdraw back, RUNE leg included. The
	// RUNE-only retry below is the escape hatch, but assetToWithdraw() turns an
	// asymmetric withdraw back into a symmetric one while it is paused for the
	// chain, which would prove nothing about the RUNE leg.
	pauseAsym, _ := vm.k.GetMimir(ctx, fmt.Sprintf("PauseAsymWithdrawal-%s", pool.Asset.GetChain()))

	iterator := vm.k.GetLiquidityProviderIterator(ctx, pool.Asset)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		var lp LiquidityProvider
		if err := vm.k.Cdc().Unmarshal(iterator.Value(), &lp); err != nil {
			ctx.Logger().Error("fail to unmarshal liquidity provider", "error", err)
			continue
		}
		if lp.Units.IsZero() && lp.PendingAsset.IsZero() && lp.PendingRune.IsZero() {
			vm.k.RemoveLiquidityProvider(ctx, lp)
			continue
		}
		var withdrawAddr common.Address
		withdrawAsset := common.EmptyAsset
		if !lp.RuneAddress.IsEmpty() {
			withdrawAddr = lp.RuneAddress
			// if liquidity provider only add RUNE , then asset address will be empty
			if lp.AssetAddress.IsEmpty() {
				withdrawAsset = common.RuneAsset()
			}
		} else {
			// if liquidity provider only add Asset, then RUNE Address will be empty
			withdrawAddr = lp.AssetAddress
			withdrawAsset = lp.Asset
		}
		withdrawMsg := NewMsgWithdrawLiquidity(
			common.GetRagnarokTx(pool.Asset.GetChain(), withdrawAddr, withdrawAddr),
			withdrawAddr,
			cosmos.NewUint(uint64(MaxWithdrawBasisPoints)),
			pool.Asset,
			withdrawAsset,
			na.NodeAddress,
		)

		// withdraw is best effort only
		ctx.Logger().Info("ragnarok LP", "pool", pool.Asset, "rune_address", lp.RuneAddress, "asset_address", lp.AssetAddress)
		_, err := handler(ctx, withdrawMsg)
		if errors.Is(err, ErrNotEnoughToPayFee) && !lp.RuneAddress.IsEmpty() && !lp.AssetAddress.IsEmpty() {
			// Dust on one leg of a symmetric withdraw does not prove the position
			// as a whole is unpayable: the asset outbound is scheduled first, so
			// its failure rolls back a RUNE leg that was never even attempted.
			// Retry RUNE-only, which converts the asset side in the pool and emits
			// a single native outbound - nothing is forfeited, and reaching
			// ErrNotEnoughToPayFee again then does mean every remaining leg is
			// individually unpayable.
			if pauseAsym > 0 {
				// Deliberately not wrapped: this must NOT satisfy errors.Is for
				// ErrNotEnoughToPayFee below, since the RUNE leg is unproven and
				// the LP has to be retained rather than removed.
				err = fmt.Errorf("asymmetric withdraw paused for %s, cannot pay out the RUNE leg (%s)", pool.Asset.GetChain(), err)
			} else {
				ctx.Logger().Info(
					"LP asset leg below outbound fee, retrying RUNE-only",
					"liquidity provider", lp.RuneAddress,
					"asset address", lp.AssetAddress,
					"error", err,
				)
				runeOnlyMsg := NewMsgWithdrawLiquidity(
					common.GetRagnarokTx(pool.Asset.GetChain(), withdrawAddr, withdrawAddr),
					withdrawAddr,
					cosmos.NewUint(uint64(MaxWithdrawBasisPoints)),
					pool.Asset,
					common.RuneAsset(),
					na.NodeAddress,
				)
				_, err = handler(ctx, runeOnlyMsg)
			}
		}
		if err != nil {
			// The internal handler runs in a CacheContext that is discarded on
			// error, so a failed withdraw commits neither a payout nor any pool
			// accounting. Only remove the LP record when the position is
			// unrecoverable dust (payout below the outbound fee, i.e. the vault
			// has insufficient gas to pay it out); for any other (potentially
			// transient) error - chain halt, LP pause, etc. - keep the record so
			// it is retried in a later interval rather than deleting the LP's
			// claim without paying them. A retained record keeps the iterator
			// non-empty so the pool is not finalized until it clears.
			if errors.Is(err, ErrNotEnoughToPayFee) {
				if !lp.Units.IsZero() && (!lp.PendingRune.IsZero() || !lp.PendingAsset.IsZero()) {
					// The failed withdraw only proves the leg it attempted is dust.
					// withdraw() takes its unit branch whenever Units > 0, so a record
					// holding both units and staged pending liquidity has had its
					// pending claim untested - deleting it here would forfeit a claim
					// that may well be payable. Zero the (proven unpayable) units and
					// retain the record: the next pass takes withdraw()'s pending
					// branch and either pays the claim or proves it dust too, at which
					// point the zero-unit record falls through to removal below.
					// Retaining rather than zeroing would livelock - every pass would
					// re-take the unit branch and fail identically, so the pool could
					// never finalize. Zeroing orphans the units in the pool exactly as
					// removal already does, so the pool accounting is unchanged.
					ctx.Logger().Info(
						"LP unit withdraw below outbound fee, retaining pending claim",
						"liquidity provider", lp.RuneAddress,
						"asset address", lp.AssetAddress,
						"error", err,
					)
					lp.Units = cosmos.ZeroUint()
					vm.k.SetLiquidityProvider(ctx, lp)
					retryRemaining = true
				} else {
					ctx.Logger().Info(
						"LP withdraw below outbound fee, removing dust LP",
						"liquidity provider", lp.RuneAddress,
						"asset address", lp.AssetAddress,
						"error", err,
					)
					vm.k.RemoveLiquidityProvider(ctx, lp)
				}
			} else {
				ctx.Logger().Error(
					"fail to withdraw, will retry",
					"liquidity provider", lp.RuneAddress,
					"asset address", lp.AssetAddress,
					"error", err,
				)
				retryRemaining = true
			}
		} else if vm.lpClaimRemains(ctx, pool.Asset, lp) {
			// A successful withdraw does not always clear the whole position: a
			// full unit withdrawal pays out only the unit-derived share and
			// deliberately leaves any staged pending liquidity (PendingRune /
			// PendingAsset) untouched on a retained record. That claim is paid on
			// a later pass, when the now zero-unit record takes the pending
			// branch of withdraw(). Report not-done so the pool cannot be
			// finalized - and its pending accounting swept to the Reserve -
			// before the provider has been paid.
			retryRemaining = true
		}
		totalCount++
		if totalCount >= lpPerIteration {
			break
		}
	}

	// return true (done) only if the full set of LPs has been processed and none
	// still need to be retried in a later interval
	return totalCount < lpPerIteration && !retryRemaining
}

// lpClaimRemains re-reads an LP record after a withdraw was handled and reports
// whether the provider still has anything owed to them - units or pending
// (staged, not-yet-paired) liquidity. A record which no longer exists reads back
// as all-zero and correctly reports false.
func (vm *NetworkMgr) lpClaimRemains(ctx cosmos.Context, asset common.Asset, lp LiquidityProvider) bool {
	post, err := vm.k.GetLiquidityProvider(ctx, asset, lp.GetAddress())
	if err != nil {
		// Unable to prove the claim was settled - retry rather than finalize.
		ctx.Logger().Error(
			"fail to re-read liquidity provider after withdraw",
			"liquidity provider", lp.RuneAddress,
			"asset address", lp.AssetAddress,
			"error", err,
		)
		return true
	}
	return !post.Units.IsZero() || !post.PendingRune.IsZero() || !post.PendingAsset.IsZero()
}

// withdrawLiquidity will process a batch of LP per iteration, the batch size is defined by constants.RagnarokProcessNumOfLPPerIteration
// once the all LP get processed, none-gas pool will be removed , gas pool will be set to Suspended
func (vm *NetworkMgr) withdrawLiquidity(ctx cosmos.Context, pool Pool, na NodeAccount, mgr Manager) error {
	if pool.Status == PoolSuspended {
		ctx.Logger().Info("cannot further withdraw liquidity from a suspended pool", "pool", pool.Asset)
		return nil
	}

	// withdraw savers first
	done, err := vm.withdrawSavers(ctx, pool, na, mgr)
	if err != nil || !done {
		return err
	}

	// if saver withdraws are complete, set the pool status to staged and redeem synths
	if pool.Status == PoolAvailable {
		// redeem all synth asset from the pool, and send RUNE to reserve
		ctx.Logger().Info("redeeming synth to reserve", "pool", pool.Asset)
		if err = vm.redeemSynthAssetToReserve(ctx, pool); err != nil {
			ctx.Logger().Error("fail to redeem synth to reserve, continue to ragnarok", "error", err)
		}

		// Before updating the Status, get the pool with deducted BalanceRune from synth redemption.
		pool, err = vm.k.GetPool(ctx, pool.Asset)
		if err != nil {
			return fmt.Errorf("fail to get pool after synth redemption,err: %w", err)
		}

		ctx.Logger().Info("setting pool to staged", "pool", pool.Asset)
		pool.Status = PoolStaged
		if err = vm.k.SetPool(ctx, pool); err != nil {
			return fmt.Errorf("fail to set pool to stage,err: %w", err)
		}
		poolEvent := NewEventPool(pool.Asset, PoolStaged)
		if err = mgr.EventMgr().EmitEvent(ctx, poolEvent); err != nil {
			ctx.Logger().Error("fail to emit pool event", "error", err)
		}
	}

	done = vm.withdrawLPs(ctx, pool, na, mgr)
	if !done {
		return nil
	}

	// update with the deducted balances
	pool, err = vm.k.GetPool(ctx, pool.Asset)
	if err != nil {
		return fmt.Errorf("fail to get pool after ragnarok,err: %w", err)
	}

	// If any RUNE remains in the pool (such as if the last withdraw were Asset-address-only),
	// transfer it to the Reserve to prevent broken-invariant Pool Module oversolvency.
	remainingRune := common.NewCoin(common.RuneAsset(), pool.BalanceRune.Add(pool.PendingInboundRune))
	if !remainingRune.IsEmpty() {
		if err = vm.k.SendFromModuleToModule(ctx, AsgardName, ReserveName, common.NewCoins(remainingRune)); err != nil {
			// The remaining RUNE could not be moved to the Reserve. Do NOT proceed
			// to suspend/remove the pool: removing it here would delete the pool
			// accounting while the RUNE was never credited to the Reserve. Return
			// the error so this interval's ragnarok cache is rolled back and the
			// finalization is retried in a later interval once the transfer can
			// succeed.
			return fmt.Errorf("fail to transfer remaining pool ragnarok rune from asgard to reserve: %w", err)
		}
		pool.BalanceRune = cosmos.ZeroUint()
		pool.PendingInboundRune = cosmos.ZeroUint()
	}

	// The same applies to a pool asset which is itself a THORChain asset backed by
	// the Pool Module (TCY and whitelisted base-layer pools): if any remains - such
	// as if the last withdraw were RUNE-address-only - it has to be moved to the
	// Reserve rather than left behind a removed pool. An external L1 remainder has
	// no module balance to reconcile and is instead left orphaned in the vault for
	// the nodes to dispose of.
	if pool.Asset.IsTCY() || pool.Asset.IsWhitelisted() {
		remainingAsset := common.NewCoin(pool.Asset, pool.BalanceAsset.Add(pool.PendingInboundAsset))
		if !remainingAsset.IsEmpty() {
			if err = vm.k.SendFromModuleToModule(ctx, AsgardName, ReserveName, common.NewCoins(remainingAsset)); err != nil {
				return fmt.Errorf("fail to transfer remaining pool ragnarok asset from asgard to reserve: %w", err)
			}
			pool.BalanceAsset = cosmos.ZeroUint()
			pool.PendingInboundAsset = cosmos.ZeroUint()
		}
	}

	// suspend the pool
	poolEvent := NewEventPool(pool.Asset, PoolSuspended)
	if err = mgr.EventMgr().EmitEvent(ctx, poolEvent); err != nil {
		ctx.Logger().Error("fail to emit pool event", "error", err)
	}

	// store gas asset pools as suspended, remove token pools
	if pool.Asset.IsGasAsset() {
		pool.Status = PoolSuspended
		err = vm.k.SetPool(ctx, pool)
		if err != nil {
			ctx.Logger().Error("fail to set pool to suspended", "error", err)
		}
	} else {
		vm.k.RemovePool(ctx, pool.Asset)
	}

	// Now that the pool has been suspended or removed, clear PoolRagnarokStart
	// (used to treat synth supply as 0)
	// in case the pool is ever recreated.
	vm.k.DeletePoolRagnarokStart(ctx, pool.Asset)

	// burn coin from the lending module
	derivedAsset := pool.Asset.GetDerivedAsset()
	balance := vm.k.GetBalanceOfModule(ctx, LendingName, derivedAsset.Native())
	if !balance.IsZero() {
		coins := []common.Coin{common.NewCoin(derivedAsset, balance)}
		if err = vm.k.SendFromModuleToModule(ctx, LendingName, ModuleName, coins); err != nil {
			ctx.Logger().Error("failed to send derived asset to minter for burning", "error", err)
		} else {
			for i := range coins {
				if err = mgr.Keeper().BurnFromModule(ctx, ModuleName, coins[i]); err != nil {
					ctx.Logger().Error("failed to burn derived asset from minter module", "error", err, "coin", coins[i].String())
				}
			}
		}
	}

	// remove synth and derived asset pools
	vm.k.RemovePool(ctx, pool.Asset.GetSyntheticAsset())
	vm.k.RemovePool(ctx, pool.Asset.GetDerivedAsset())

	return nil
}

// UpdateNetwork Update the network data to reflect changing in this block
func (vm *NetworkMgr) UpdateNetwork(ctx cosmos.Context, mgr Manager) error {
	constAccessor := mgr.GetConstants()
	eventMgr := mgr.EventMgr()
	network, err := vm.k.GetNetwork(ctx)
	if err != nil {
		return fmt.Errorf("fail to get existing network data: %w", err)
	}

	// Drain the per-block REVSHARE accumulator unconditionally, BEFORE any
	// early-return guards below. Leaving entries in the accumulator across
	// blocks would violate the per-block-only invariant and could cause
	// double-payment or stale-bps payouts in later blocks.
	totalRevShare := vm.processRevShare(ctx, mgr)

	totalReserve := vm.k.GetRuneBalanceOfModule(ctx, ReserveName)

	// when total reserve is zero , can't pay reward
	if totalReserve.IsZero() {
		// UpdateNetwork's caller only logs non-nil errors, so this silent
		// nil-return produces no output at all today.
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "network", "block_rewards_skipped"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", "reserve_empty")},
		)
		return nil
	}
	availablePools, availablePoolsRune, err := getAvailablePoolsRune(ctx, vm.k)
	if err != nil {
		return fmt.Errorf("fail to get available pools and their rune: %w", err)
	}
	vaultsLiquidityRune, err := getVaultsLiquidityRune(ctx, vm.k)
	if err != nil {
		return fmt.Errorf("fail to get vaults liquidity rune: %w", err)
	}

	// If no Rune is in Available pools, then don't give out block rewards.
	if availablePoolsRune.IsZero() {
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "network", "block_rewards_skipped"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", "no_available_pool_rune")},
		)
		return nil // If no Rune is in available pools, then don't give out block rewards.
	}

	// get total liquidity fees
	currentHeight := uint64(ctx.BlockHeight())
	totalLiquidityFees, err := vm.k.GetTotalLiquidityFees(ctx, currentHeight)
	if err != nil {
		return fmt.Errorf("fail to get total liquidity fee: %w", err)
	}

	// NOTE: if we continue to have remaining gas to pay off (which is
	// extremely unlikely), ignore it for now (attempt to recover in the next
	// block). This should be OK as the asset amount in the pool has already
	// been deducted so the balances are correct. Just operating at a deficit.
	active, err := vm.k.ListActiveValidators(ctx)
	if err != nil {
		return fmt.Errorf("fail to get all active accounts: %w", err)
	}
	effectiveSecurityBond := getEffectiveSecurityBond(active)
	totalEffectiveBond, _ := getTotalEffectiveBond(active)

	emissionCurve := vm.k.GetConfigInt64(ctx, constants.EmissionCurve)

	// Override EmissionCurve to default (6) if reserve balance exceeds ReserveMaxCap
	reserveMaxCap := vm.k.GetConfigInt64(ctx, constants.ReserveMaxCap)
	if reserveMaxCap > 0 && totalReserve.GT(cosmos.NewUint(uint64(reserveMaxCap))) {
		emissionCurve = 6 // Default EmissionCurve value
	}

	devFundSystemIncomeBps := vm.k.GetConfigInt64(ctx, constants.DevFundSystemIncomeBps)
	systemIncomeBurnRateBps := vm.k.GetConfigInt64(ctx, constants.SystemIncomeBurnRateBps)
	tcyStakeSystemIncomeBps := vm.k.GetConfigInt64(ctx, constants.TCYStakeSystemIncomeBps)
	marketingFundSystemIncomeBps := vm.k.GetConfigInt64(ctx, constants.MarketingFundSystemIncomeBps)
	polReserveSystemIncomeBps := vm.k.GetConfigInt64(ctx, constants.POLReserveSystemIncomeBps)
	blocksPerYear := vm.k.ScaleConfigInt64(ctx, constants.BlocksPerYear, constAccessor.GetInt64Value(constants.BlocksPerYear))
	bondReward, totalPoolRewards, lpShare, devFundDeduct, systemIncomeBurnDeduct, tcyStakeDeduct, marketingFundDeduct, polReserveDeduct := vm.calcBlockRewards(ctx,
		availablePoolsRune, vaultsLiquidityRune, effectiveSecurityBond,
		totalEffectiveBond, totalReserve, totalLiquidityFees, totalRevShare, emissionCurve,
		blocksPerYear, devFundSystemIncomeBps, systemIncomeBurnRateBps, tcyStakeSystemIncomeBps, marketingFundSystemIncomeBps, polReserveSystemIncomeBps)

	// Use CacheContext for atomicity: the Reserve deductions, reward transfers,
	// mimir/burn updates and the final SetNetwork bookkeeping must either all
	// persist or none of them. Committing directly on ctx risks debiting the
	// Reserve (dev/marketing/burn/tcy/pol/bond) while a later error skips
	// SetNetwork, leaving RUNE moved but BondRewardRune/TotalBondUnits/income
	// splits unpersisted. commit() is only reached after every step succeeds.
	cacheCtx, commit := ctx.CacheContext()

	if !devFundDeduct.IsZero() {
		// Send to dev fund address
		devFundAddressConst := vm.k.GetConstants().GetStringValue(constants.DevFundAddress)
		var devFundAddress cosmos.AccAddress
		devFundAddress, err = cosmos.AccAddressFromBech32(devFundAddressConst)
		if err != nil {
			return fmt.Errorf("fail to AccAddressFromBech32(devFundAddressConst)")
		}
		coin := common.NewCoin(common.RuneNative, devFundDeduct)
		if err = vm.k.SendFromModuleToAccount(cacheCtx, ReserveName, devFundAddress, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to devFundAddress: %w", err)
		}
	}

	if !marketingFundDeduct.IsZero() {
		// Send to marketing fund address
		marketingFundAddressConst := vm.k.GetConstants().GetStringValue(constants.MarketingFundAddress)
		var marketingFundAddress cosmos.AccAddress
		marketingFundAddress, err = cosmos.AccAddressFromBech32(marketingFundAddressConst)
		if err != nil {
			return fmt.Errorf("fail to AccAddressFromBech32(marketingFundAddressConst)")
		}
		coin := common.NewCoin(common.RuneNative, marketingFundDeduct)
		if err = vm.k.SendFromModuleToAccount(cacheCtx, ReserveName, marketingFundAddress, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to marketingFundAddress: %w", err)
		}
	}

	if !systemIncomeBurnDeduct.IsZero() {
		coin := common.NewCoin(common.RuneNative, systemIncomeBurnDeduct)
		// Burn system income
		// Send to THORCHain module first, then burn
		if err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, ModuleName, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to devFundAddress: %w", err)
		}
		if err = vm.k.BurnFromModule(cacheCtx, ModuleName, coin); err != nil {
			return fmt.Errorf("fail to burn system income from reserve: %w", err)
		}
		burnEvt := NewEventMintBurn(BurnSupplyType, coin.Asset.Native(), coin.Amount, "burn_system_income")
		if err = vm.eventMgr.EmitEvent(cacheCtx, burnEvt); err != nil {
			cacheCtx.Logger().Error("fail to emit burn event", "error", err)
		}
		// Decrement the MaxRuneSupply mimir by the amount of RUNE burnt
		currentMaxRuneSupply := cosmos.SafeUintFromInt64(vm.k.GetConfigInt64(cacheCtx, constants.MaxRuneSupply))
		currentMaxRuneSupply = common.SafeSub(currentMaxRuneSupply, systemIncomeBurnDeduct)
		vm.k.SetMimir(cacheCtx, constants.MaxRuneSupply.String(), int64(currentMaxRuneSupply.Uint64()))
	}

	if !tcyStakeDeduct.IsZero() {
		coin := common.NewCoin(common.RuneNative, tcyStakeDeduct)
		if err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, TCYStakeName, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to tcy fund: %w", err)
		}
	}

	// Only divert a POL-income share to the Stable Reserve when the feature is
	// enabled; otherwise deployment never runs and the RUNE would sit idle in the
	// module. Gating here keeps the StableReservePOLShareBps and
	// StableReserveEnabled mimirs from silently disagreeing. When disabled, the
	// share flows to POLReserve via the remainder below.
	if !polReserveDeduct.IsZero() && vm.k.GetConfigInt64(cacheCtx, constants.StableReserveEnabled) > 0 {
		stableReservePOLShareBps := vm.k.GetConfigInt64(cacheCtx, constants.StableReservePOLShareBps)
		if stableReservePOLShareBps < 0 {
			stableReservePOLShareBps = 0
		}
		if stableReservePOLShareBps > 10_000 {
			stableReservePOLShareBps = 10_000
		}

		stableReserveDeduct := common.GetSafeShare(cosmos.NewUint(uint64(stableReservePOLShareBps)), cosmos.NewUint(10_000), polReserveDeduct)
		if !stableReserveDeduct.IsZero() {
			coin := common.NewCoin(common.RuneNative, stableReserveDeduct)
			if err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, StableReserveName, common.NewCoins(coin)); err != nil {
				return fmt.Errorf("fail to transfer funds from reserve to stable_reserve: %w", err)
			}
			polReserveDeduct = common.SafeSub(polReserveDeduct, stableReserveDeduct)
		}
	}

	if !polReserveDeduct.IsZero() {
		coin := common.NewCoin(common.RuneNative, polReserveDeduct)
		if err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, POLReserveName, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to pol_reserve: %w", err)
		}
	}

	// Pay out LP/node split from remaining totalPoolRewards
	network.LPIncomeSplit = int64(lpShare.Uint64())
	network.NodeIncomeSplit = int64(10_000) - network.LPIncomeSplit

	// Reserve-emitted block rewards (not liquidity fees) are based on totalReserve, thus the Reserve should always have enough for them.
	// The same does not go for liquidity fees; liquidity fees sent from pools to the Reserve (negative pool rewards)
	// are to be passed on as bond rewards, so pool reward transfers should be processed before the bond reward transfer.

	var evtPools []PoolAmt
	var luviReward *luviRewardCheck

	if !totalPoolRewards.IsZero() { // If Pool Rewards to hand out
		var rewardAmts []cosmos.Uint
		var rewardPools []Pool
		// Pool Rewards are based on Fee Share
		for _, pool := range availablePools {
			var amt, fees cosmos.Uint
			if totalLiquidityFees.IsZero() {
				amt = common.GetSafeShare(pool.BalanceRune, availablePoolsRune, totalPoolRewards)
				fees = cosmos.ZeroUint()
			} else {
				fees, err = vm.k.GetPoolLiquidityFees(cacheCtx, currentHeight, pool.Asset)
				if err != nil {
					cacheCtx.Logger().Error("fail to get fees", "error", err)
					continue
				}
				amt = common.GetSafeShare(fees, totalLiquidityFees, totalPoolRewards)
			}
			if err = vm.paySaverYield(cacheCtx, pool.Asset, amt.Add(fees)); err != nil {
				return fmt.Errorf("fail to pay saver yield: %w", err)
			}
			// when pool reward is zero, don't emit it
			if amt.IsZero() {
				continue
			}
			rewardAmts = append(rewardAmts, amt)
			evtPools = append(evtPools, PoolAmt{Asset: pool.Asset, Amount: int64(amt.Uint64())})
			rewardPools = append(rewardPools, pool)

		}
		// Pay out, checked by the LUVI reward allocation check (report-only)
		luviReward = beginLuviRewardCheck(cacheCtx, vm.k, rewardAmts, rewardPools)
		if err = vm.payPoolRewards(cacheCtx, rewardAmts, rewardPools); err != nil {
			return err
		}

	}

	if !bondReward.IsZero() {
		coin := common.NewCoin(common.RuneNative, bondReward)
		if err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, BondName, common.NewCoins(coin)); err != nil {
			cacheCtx.Logger().Error("fail to transfer funds from reserve to bond", "error", err)
			return fmt.Errorf("fail to transfer funds from reserve to bond: %w", err)
		}
	}
	network.BondRewardRune = network.BondRewardRune.Add(bondReward) // Add here for individual Node collection later

	rewardEvt := NewEventRewards(bondReward, evtPools, devFundDeduct, systemIncomeBurnDeduct, tcyStakeDeduct, marketingFundDeduct, polReserveDeduct)
	if err = eventMgr.EmitEvent(cacheCtx, rewardEvt); err != nil {
		return fmt.Errorf("fail to emit reward event: %w", err)
	}
	luviReward.end(cacheCtx, vm.k, eventMgr, rewardEvt)
	i, err := getTotalActiveNodeWithBond(cacheCtx, vm.k)
	if err != nil {
		return fmt.Errorf("fail to get total active node account: %w", err)
	}
	network.TotalBondUnits = network.TotalBondUnits.Add(cosmos.NewUint(uint64(i))) // Add 1 unit for each active Node

	if err = vm.k.SetNetwork(cacheCtx, network); err != nil {
		return err
	}

	// All reward transfers and network bookkeeping succeeded; commit atomically.
	commit()
	return nil
}

// processRevShare drains the per-block affiliate liquidity fee accumulator,
// paying out REVSHARE_bps * accrued / 10_000 from the Reserve to the
// AffiliateCollector module (credited to the thorname's collector entry)
// and emitting a rev_share event per thorname. Returns the total RUNE paid
// out, which the caller subtracts from systemIncome before splits.
//
// Invariants:
//   - The accumulator is always cleared after iteration, even on internal
//     errors, so entries never persist across blocks (per-block-only spec).
//   - A rev_share event is emitted for every entry in the accumulator,
//     including entries whose thorname is missing or expired (emitted with
//     empty owner and zero payout) so indexers never undercount.
//   - Payout + collector state changes are skipped when the thorname is
//     missing or expired to avoid orphaning RUNE under an empty owner
//     address.
func (vm *NetworkMgr) processRevShare(ctx cosmos.Context, mgr Manager) cosmos.Uint {
	accrued := vm.k.GetAffiliateLiquidityFees(ctx)
	totalRevShare := cosmos.ZeroUint()
	for _, entry := range accrued {
		tn, err := vm.k.GetTHORName(ctx, entry.Thorname)
		var owner cosmos.AccAddress
		// thorname may have gone away between attribution and payout (missing
		// or expired); in that case we still emit the event (with empty
		// owner) but skip the payout so RUNE isn't orphaned.
		canPay := err == nil && !tn.Owner.Empty()
		if canPay {
			owner = tn.Owner
		}
		// Map any aliased thorname (e.g. "-_" -> SWAPKIT) to the Mimir-safe token
		// nodes actually voted REVSHARE-<token> on; unaliased names pass through.
		bps, _ := vm.k.GetMimirWithRef(ctx, constants.MimirTemplateRevShareThorName, revShareThornameToAlias(entry.Thorname))
		payout := cosmos.ZeroUint()
		var col AffiliateFeeCollector
		if canPay && bps > 0 {
			payout = common.GetSafeShare(cosmos.NewUint(uint64(bps)), cosmos.NewUint(10_000), entry.Fee)
			if !payout.IsZero() {
				// A failed read, write or transfer must leave both balances unchanged.
				cacheCtx, commit := ctx.CacheContext()
				col, err = vm.k.GetAffiliateCollector(cacheCtx, tn.Name)
				if err == nil {
					col.RuneAmount = col.RuneAmount.Add(payout)
					err = vm.k.SetAffiliateCollector(cacheCtx, col)
				}
				if err == nil {
					err = vm.k.SendFromModuleToModule(cacheCtx, ReserveName, AffiliateCollectorName,
						common.NewCoins(common.NewCoin(common.RuneAsset(), payout)))
				}
				if err != nil {
					ctx.Logger().Error("fail to credit revshare", "thorname", entry.Thorname, "error", err)
					payout = cosmos.ZeroUint()
				} else {
					commit()
					totalRevShare = totalRevShare.Add(payout)
				}
			}
		}
		// After a successful REVSHARE credit, mirror the threshold check from
		// addRuneToAffiliateCollector so a thorname that ONLY receives REVSHARE
		// (no user-side affiliate cuts) still flushes to its preferred asset.
		// processRevShare otherwise bypasses the threshold check and would let
		// the collector accumulate indefinitely. The rollback path zeroes
		// payout, so !payout.IsZero() correctly excludes it.
		if canPay && !payout.IsZero() && !tn.PreferredAsset.IsEmpty() {
			ofRune, ofErr := mgr.GasMgr().GetAssetOutboundFee(ctx, tn.PreferredAsset, true)
			if ofErr != nil {
				ctx.Logger().Error("failed to get outbound fee for preferred asset, skipping flush from revshare",
					"thorname", entry.Thorname, "asset", tn.PreferredAsset, "error", ofErr)
			} else {
				multiplier := getEffectiveMultiplier(ctx, mgr, tn)
				threshold := ofRune.Mul(cosmos.NewUint(uint64(multiplier)))
				if col.RuneAmount.GT(threshold) {
					// triggerPreferredAssetSwap builds the swap-queue key from
					// (txID, queueIndex) where txID is sha256(name|coin|height) —
					// already unique per thorname per block, so queueIndex=0 is
					// safe and cannot collide with skim-path items (which use
					// the user-tx ID).
					if triggerErr := triggerPreferredAssetSwap(ctx, mgr, tn, col, 0); triggerErr != nil {
						ctx.Logger().Error("fail to trigger preferred asset swap from revshare",
							"thorname", entry.Thorname, "err", triggerErr)
					}
				}
			}
		}
		if emitErr := vm.eventMgr.EmitEvent(ctx, NewEventRevShare(entry.Thorname, owner, entry.Fee, bps, payout)); emitErr != nil {
			ctx.Logger().Error("fail to emit rev_share event", "error", emitErr)
		}
	}
	// Always drain the accumulator, even on internal errors, so entries never
	// persist across blocks.
	vm.k.DeleteAffiliateLiquidityFees(ctx)
	return totalRevShare
}

// Pays out Rewards
func (vm *NetworkMgr) payPoolRewards(ctx cosmos.Context, poolRewards []cosmos.Uint, pools Pools) error {
	for i, reward := range poolRewards {
		if reward.IsZero() {
			continue
		}
		coin := common.NewCoin(common.RuneNative, reward)
		if err := vm.k.SendFromModuleToModule(ctx, ReserveName, AsgardName, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to transfer funds from reserve to asgard: %w", err)
		}
		pools[i].BalanceRune = pools[i].BalanceRune.Add(reward)
		if err := vm.k.SetPool(ctx, pools[i]); err != nil {
			return fmt.Errorf("fail to set pool: %w", err)
		}
	}
	return nil
}

// Calculate pool deficit based on the pool's accrued fees compared with total fees.
func (vm *NetworkMgr) calcPoolDeficit(lpDeficit, totalFees, poolFees cosmos.Uint) cosmos.Uint {
	return common.GetSafeShare(poolFees, totalFees, lpDeficit)
}

// Calculate the block rewards that bonders and liquidity providers should receive
func (vm *NetworkMgr) calcBlockRewards(
	ctx cosmos.Context,
	availablePoolsRune,
	vaultsLiquidityRune,
	effectiveSecurityBond,
	totalEffectiveBond,
	totalReserve,
	totalLiquidityFees,
	totalRevShare cosmos.Uint,
	emissionCurve int64,
	blocksPerYear int64,
	devFundSystemIncomeBps int64,
	systemIncomeBurnRateBps int64,
	tcyStakeSystemIncomeBps int64,
	marketingFundSystemIncomeBps int64,
	polReserveSystemIncomeBps int64) (
	bondReward cosmos.Uint,
	totalPoolRewards cosmos.Uint,
	lpShare cosmos.Uint,
	devFundDeduct cosmos.Uint,
	systemIncomeBurnDeduct cosmos.Uint,
	tcyStakeDeduct cosmos.Uint,
	marketingFundDeduct cosmos.Uint,
	polReserveDeduct cosmos.Uint,
) {
	// Block Rewards will take the latest reserve, divide it by the emission
	// curve factor, then divide by blocks per year
	trD := cosmos.NewDec(int64(totalReserve.Uint64()))
	ecD := cosmos.NewDec(emissionCurve)
	bpyD := cosmos.NewDec(blocksPerYear)
	// Defensive check: ensure emission curve and blocks per year are positive
	if emissionCurve <= 0 || blocksPerYear <= 0 {
		ctx.Logger().Error("invalid emission curve or blocks per year", "emissionCurve", emissionCurve, "blocksPerYear", blocksPerYear)
		// Return zero rewards if config is invalid
		return cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint(), cosmos.ZeroUint()
	}
	blockRewardD := trD.Quo(ecD).Quo(bpyD)
	blockReward := cosmos.NewUint(uint64(blockRewardD.RoundInt64()))

	systemIncome := blockReward.Add(totalLiquidityFees) // Get total system income for block

	// Subtract REVSHARE payouts from systemIncome so all subsequent splits
	// (dev fund, burn, TCY stake, marketing, POL reserve, pool/bond) work
	// against the reduced base. The actual REVSHARE drain + payouts + events
	// are performed by processRevShare(ctx) inside UpdateNetwork *before*
	// its totalReserve / availablePoolsRune early-return guards, so payouts
	// and rev_share events still fire even when those guards skip the
	// remainder of UpdateNetwork (and therefore this calcBlockRewards call).
	systemIncome = common.SafeSub(systemIncome, totalRevShare)

	devFundSystemIncomeBpsUint := cosmos.SafeUintFromInt64(devFundSystemIncomeBps)
	systemIncomeBurnRateBpsUint := cosmos.SafeUintFromInt64(systemIncomeBurnRateBps)
	tcyStakeSystemIncomeBpsUint := cosmos.SafeUintFromInt64(tcyStakeSystemIncomeBps)
	marketingFundSystemIncomeBpsUint := cosmos.SafeUintFromInt64(marketingFundSystemIncomeBps)
	devFundDeduct = common.GetSafeShare(devFundSystemIncomeBpsUint, cosmos.NewUint(10_000), systemIncome)
	systemIncomeBurnDeduct = common.GetSafeShare(systemIncomeBurnRateBpsUint, cosmos.NewUint(10_000), systemIncome)
	tcyStakeDeduct = common.GetSafeShare(tcyStakeSystemIncomeBpsUint, cosmos.NewUint(10_000), systemIncome)
	marketingFundDeduct = common.GetSafeShare(marketingFundSystemIncomeBpsUint, cosmos.NewUint(10_000), systemIncome)
	polReserveSystemIncomeBpsUint := cosmos.SafeUintFromInt64(polReserveSystemIncomeBps)
	polReserveDeduct = common.GetSafeShare(polReserveSystemIncomeBpsUint, cosmos.NewUint(10_000), systemIncome)

	totalBps := devFundSystemIncomeBpsUint.Add(systemIncomeBurnRateBpsUint).Add(tcyStakeSystemIncomeBpsUint).Add(marketingFundSystemIncomeBpsUint).Add(polReserveSystemIncomeBpsUint)
	if totalBps.GT(cosmos.NewUint(10_000)) {
		ctx.Logger().Error(
			"total system income BPS exceeds 10000, deductions will be clamped",
			"total_bps", totalBps.String(),
			"dev_fund_bps", devFundSystemIncomeBpsUint.String(),
			"burn_bps", systemIncomeBurnRateBpsUint.String(),
			"tcy_stake_bps", tcyStakeSystemIncomeBpsUint.String(),
			"marketing_fund_bps", marketingFundSystemIncomeBpsUint.String(),
			"pol_reserve_bps", polReserveSystemIncomeBpsUint.String(),
		)
	}

	assetsBps := cosmos.NewUint(uint64(vm.k.GetConfigInt64(ctx, constants.PendulumAssetsBasisPoints)))
	useEffectiveSecurity := (vm.k.GetConfigInt64(ctx, constants.PendulumUseEffectiveSecurity) > 0)
	useVaultAssets := (vm.k.GetConfigInt64(ctx, constants.PendulumUseVaultAssets) > 0)

	if !tcyStakeDeduct.IsZero() {
		systemIncome = common.SafeSub(systemIncome, tcyStakeDeduct)
	}

	if devFundDeduct.GT(systemIncome) {
		devFundDeduct = systemIncome
	}

	if !devFundDeduct.IsZero() {
		systemIncome = common.SafeSub(systemIncome, devFundDeduct)
	}

	if systemIncomeBurnDeduct.GT(systemIncome) {
		systemIncomeBurnDeduct = systemIncome
	}
	if !systemIncomeBurnDeduct.IsZero() {
		systemIncome = common.SafeSub(systemIncome, systemIncomeBurnDeduct)
	}

	if marketingFundDeduct.GT(systemIncome) {
		marketingFundDeduct = systemIncome
	}
	if !marketingFundDeduct.IsZero() {
		systemIncome = common.SafeSub(systemIncome, marketingFundDeduct)
	}

	if polReserveDeduct.GT(systemIncome) {
		polReserveDeduct = systemIncome
	}
	if !polReserveDeduct.IsZero() {
		systemIncome = common.SafeSub(systemIncome, polReserveDeduct)
	}

	lpSplit := vm.getPoolShare(availablePoolsRune, vaultsLiquidityRune, effectiveSecurityBond, totalEffectiveBond, systemIncome, assetsBps, useEffectiveSecurity, useVaultAssets) // Get liquidity provider share
	bonderSplit := common.SafeSub(systemIncome, lpSplit)                                                                                                                          // Remainder to Bonders

	ctx.Logger().Info(
		"incentive pendulum",
		"total_effective_bond", totalEffectiveBond,
		"effective_security_bond", effectiveSecurityBond,
		"vaults_liquidity_rune", vaultsLiquidityRune,
		"available_pools_rune", availablePoolsRune,
		"block_reward", blockReward,
		"total_liquidity_fees", totalLiquidityFees,
		"dev_fund_reward", devFundDeduct,
		"income_burn", systemIncomeBurnDeduct,
		"marketing_fund_reward", marketingFundDeduct,
		"total_pendulum_rewards", systemIncome,
		"pendulum_assets_basis_points", assetsBps,
		"use_vault_assets", useVaultAssets,
		"use_effective_security", useEffectiveSecurity,
		"bond_rewards", bonderSplit,
		"pool_rewards", lpSplit,
		"tcy_stake_reward", tcyStakeDeduct,
		"pol_reserve_reward", polReserveDeduct,
		"system_income", systemIncome,
	)

	lpShare = common.GetSafeShare(lpSplit, systemIncome, cosmos.NewUint(10_000))

	return bonderSplit, lpSplit, lpShare, devFundDeduct, systemIncomeBurnDeduct, tcyStakeDeduct, marketingFundDeduct, polReserveDeduct
}

// getPoolShare calculates the pool share of the total rewards. The distribution is
// calculated such that the amount distributed to pools should equal the amount
// distributed to the security bond when security bond is 2x the value in pools.
//
// totalLiquidty: RUNE value in pools
// securityBond: RUNE value bonded by smallest 66% of nodes
// effectiveBond: total RUNE value bonded, with max per-node at 66th percentile
// totalRewards: total RUNE rewards to be distributed
func (vm *NetworkMgr) getPoolShare(
	pooledRune, vaultLiquidity, effectiveSecurityBond, totalEffectiveBond, totalRewards, assetsBps cosmos.Uint, useEffectiveSecurity, useVaultAssets bool,
) cosmos.Uint {
	securing := effectiveSecurityBond
	secured := vaultLiquidity

	if !useEffectiveSecurity {
		securing = totalEffectiveBond
	}
	if !useVaultAssets {
		secured = pooledRune
	}

	// Proportionally underestimate or overestimate the Assets (in terms of RUNE value) needing to be secured.
	secured = common.GetUncappedShare(assetsBps, cosmos.NewUint(constants.MaxBasisPts), secured)

	// no payments to liquidity providers when more liquidity than security
	if securing.LTE(secured) {
		return cosmos.ZeroUint()
	}

	// calculate the base node share rewards
	baseNodeShare := common.GetSafeShare(secured, securing, totalRewards)

	// base pool share is the remaining
	basePoolShare := common.SafeSub(totalRewards, baseNodeShare)

	// correct for share of node rewards not received by the security bond
	// and for that pools shouldn't receive rewards for vault liquidity not in pools
	adjustmentNodeShare := common.GetUncappedShare(totalEffectiveBond, effectiveSecurityBond, baseNodeShare)
	adjustmentPoolShare := common.GetSafeShare(pooledRune, vaultLiquidity, basePoolShare)

	if !useEffectiveSecurity {
		adjustmentNodeShare = baseNodeShare
	}
	if !useVaultAssets {
		adjustmentPoolShare = basePoolShare
	}

	adjustmentRewards := adjustmentPoolShare.Add(adjustmentNodeShare)

	// Derive the pool share according to the adjustment rewards,
	// totalRewards being the allocation to never be exceeded.
	return common.GetSafeShare(adjustmentPoolShare, adjustmentRewards, totalRewards)
}

// checkPoolRagnarok iterate through all the pools to see whether there are pools need to be ragnarok
// this function will only run in an interval , defined by constants.FundMigrationInterval
func (vm *NetworkMgr) checkPoolRagnarok(ctx cosmos.Context, mgr Manager) error {
	// check whether pool need to be ragnarok per constants.FundMigrationInterval
	migrateInterval := vm.k.GetConfigInt64(ctx, constants.FundMigrationInterval)
	if migrateInterval <= 0 || ctx.BlockHeight()%migrateInterval > 0 {
		return nil
	}
	pools, err := vm.k.GetPools(ctx)
	if err != nil {
		return err
	}

	for _, pool := range pools {
		// skip synth and derived pool records
		if pool.Asset.IsSyntheticAsset() || pool.Asset.IsDerivedAsset() {
			continue
		}

		if !vm.k.IsRagnarok(ctx, []common.Asset{pool.Asset}) {
			continue
		}

		if pool.Asset.IsGasAsset() && !vm.canRagnarokGasPool(ctx, pool.Asset.GetChain(), pools) {
			continue
		}
		cacheCtx, commit := ctx.CacheContext()
		if err := vm.ragnarokPool(cacheCtx, mgr, pool); err != nil {
			ctx.Logger().Error("fail to ragnarok pool", "error", err)
		} else {
			commit()
		}
	}

	return nil
}

// canRagnarokGasPool check whether a gas pool can be ragnarok
// On blockchain that support multiple assets, make sure gas pool doesn't get ragnarok before none-gas asset pool
func (vm *NetworkMgr) canRagnarokGasPool(ctx cosmos.Context, c common.Chain, allPools Pools) bool {
	for _, pool := range allPools {
		if pool.Status == PoolSuspended {
			continue
		}
		if pool.Asset.GetChain().Equals(c) && !pool.Asset.IsGasAsset() {
			ctx.Logger().
				With("asset", pool.Asset.String()).
				Info("gas asset pool can't ragnarok when none-gas asset pool still exist")
			return false
		}
	}
	return true
}

func (vm *NetworkMgr) redeemSynthAssetToReserve(ctx cosmos.Context, p Pool) error {
	totalSupply := vm.k.GetTotalSupply(ctx, p.Asset.GetSyntheticAsset())
	if totalSupply.IsZero() {
		return nil
	}
	runeValue := p.AssetValueInRune(totalSupply)

	// Never send more RUNE from the Pool Module than the Pool has available to send.
	if runeValue.GT(p.BalanceRune) {
		runeValue = p.BalanceRune
	}

	if err := vm.k.SendFromModuleToModule(ctx, AsgardName, ReserveName,
		common.NewCoins(common.NewCoin(common.RuneNative, runeValue))); err != nil {
		return fmt.Errorf("fail to send redeemed synth RUNE to reserve: %w", err)
	}

	p.BalanceRune = common.SafeSub(p.BalanceRune, runeValue)
	// Here didn't set synth unit to zero , but `GetTotalSupply` will check pool ragnarok status
	// with GetPoolRagnarokStart, then the synth supply will return zero.
	if err := vm.k.SetPool(ctx, p); err != nil {
		return fmt.Errorf("fail to save pool,err: %w", err)
	}
	vm.k.SetPoolRagnarokStart(ctx, p.Asset)
	ctx.Logger().
		With("synth_supply", totalSupply.String()).
		With("rune_amount", runeValue).
		Info("sending synth redeem RUNE to Reserve")
	return nil
}

func (vm *NetworkMgr) ragnarokPool(ctx cosmos.Context, mgr Manager, p Pool) error {
	if p.Status == PoolSuspended {
		ctx.Logger().Info("cannot further ragnarok a suspended pool", "pool", p.Asset)
		return nil
	}

	nas, err := vm.k.ListActiveValidators(ctx)
	if err != nil {
		ctx.Logger().Error("can't get active nodes", "error", err)
		return err
	}
	if len(nas) == 0 {
		return fmt.Errorf("can't find any active nodes")
	}
	na := nas[0]

	return vm.withdrawLiquidity(ctx, p, na, mgr)
}

type tcyDistribution struct {
	Account   cosmos.AccAddress
	TCYAmount cosmos.Uint
}

// Distribute the corresponding amount of RUNE on TCYStake based on the amount of $TCY
// an account has
func (vm *NetworkMgr) distributeTCYStake(ctx cosmos.Context, mgr Manager) {
	defer func() {
		if err := vm.claimingSwapRuneToTCY(ctx, mgr); err != nil {
			ctx.Logger().Error("fail to swap rune -> tcy", "error", err)
		}
	}()

	tcyStakeDistributionHalt := vm.k.GetConfigInt64(ctx, constants.TCYStakeDistributionHalt)
	if tcyStakeDistributionHalt > 0 {
		ctx.Logger().Info("tcy stake distribution is halted")
		return
	}

	tcyStakeBalance := mgr.Keeper().GetRuneBalanceOfModule(ctx, TCYStakeName)
	tcyStakeRune := common.NewCoin(common.RuneNative, tcyStakeBalance)
	minRuneMultiple := vm.k.GetConfigInt64(ctx, constants.MinRuneForTCYStakeDistribution)
	minTCYMultiple := vm.k.GetConfigInt64(ctx, constants.MinTCYForTCYStakeDistribution)

	claimingAcc := mgr.Keeper().GetModuleAccAddress(TCYClaimingName)

	// Distribute only if the amount of tcy rune is at least MinMultiple, if not just attempt to swap RUNE -> TCY
	tcyStakeRuneToDistribute := vm.getTCYStakeAmountToDistribute(tcyStakeRune.Amount, minRuneMultiple)
	if tcyStakeRuneToDistribute.IsZero() {
		return
	}

	tcyDistributions, distributableAmountOfTCY := vm.getTCYDistributions(ctx, mgr, minTCYMultiple, claimingAcc)

	for _, dist := range tcyDistributions {
		accRuneAmount := common.GetSafeShare(dist.TCYAmount, distributableAmountOfTCY, tcyStakeRuneToDistribute)
		accRuneCoin := common.NewCoin(common.RuneNative, accRuneAmount)

		var err error
		if dist.Account.Equals(claimingAcc) {
			err = mgr.Keeper().SendFromModuleToModule(ctx, TCYStakeName, TCYClaimingName, common.Coins{accRuneCoin})
		} else {
			err = mgr.Keeper().SendFromModuleToAccount(ctx, TCYStakeName, dist.Account, common.Coins{accRuneCoin})
		}

		if err != nil {
			// We will just log error but continue distributing funds
			ctx.Logger().Error("fail to send rune distribution", "amount", accRuneCoin.Amount.Uint64(), "account", dist.Account.String(), "error", err)
			// The payout is skipped and the RUNE stays in the TCYStake module with
			// no event and no retry. Unlabelled on purpose: the only natural label
			// (dist.Account) is an unbounded address.
			telemetry.IncrCounter(1, "thornode", "tcy", "distribution_failed")
		} else {
			evt := types.NewEventTCYDistribution(dist.Account, accRuneCoin.Amount)
			if err := mgr.EventMgr().EmitEvent(ctx, evt); err != nil {
				ctx.Logger().Error("fail to emit tcy distribution event", "error", err)
			}
		}
	}
}

func (vm *NetworkMgr) getTCYDistributions(ctx cosmos.Context, mgr Manager, minTCYMultiple int64, claimAccount cosmos.AccAddress) ([]tcyDistribution, math.Uint) {
	var (
		tcyDistributions         []tcyDistribution
		distributableAmountOfTCY = cosmos.ZeroUint()
		minTCYMultipleUint       = math.NewUint(uint64(minTCYMultiple))

		appendDistribution = func(tcyDistributions []tcyDistribution, address cosmos.AccAddress, amount math.Uint) []tcyDistribution {
			return append(tcyDistributions, tcyDistribution{
				Account:   address,
				TCYAmount: cosmos.NewUintFromBigInt(amount.BigInt()),
			})
		}
	)

	stakers, err := mgr.Keeper().ListTCYStakers(ctx)
	if err != nil {
		ctx.Logger().Error("failed to list tcy stakers", "err", err)
		return []tcyDistribution{}, math.ZeroUint()
	}

	for _, staker := range stakers {
		if staker.Amount.IsZero() && !tcysmartcontract.IsTCYSmartContractAddress(staker.Address) {
			ctx.Logger().Info("delete tcy staker", staker.Address.String())
			mgr.Keeper().DeleteTCYStaker(ctx, staker.Address)
			continue
		}

		// only consider amount greater or equal to MinTCYForTCYStakeDistribution
		if staker.Amount.LT(minTCYMultipleUint) {
			continue
		}

		acc, err := staker.Address.AccAddress()
		if err != nil {
			ctx.Logger().Error("fail to get acc address", err)
			continue
		}

		tcyDistributions = appendDistribution(tcyDistributions, acc, staker.Amount)
		distributableAmountOfTCY = distributableAmountOfTCY.Add(staker.Amount)
	}

	claimingBalance := mgr.Keeper().GetBalanceOfModule(ctx, TCYClaimingName, common.TCY.Native())
	if !claimingBalance.IsZero() {
		tcyDistributions = appendDistribution(tcyDistributions, claimAccount, claimingBalance)
		distributableAmountOfTCY = distributableAmountOfTCY.Add(claimingBalance)
	}

	// Send share that corresponds to asgard to claim module instead to swap for tcy
	asgardBalance := mgr.Keeper().GetBalanceOfModule(ctx, AsgardName, common.TCY.Native())
	if !asgardBalance.IsZero() {
		tcyDistributions = appendDistribution(tcyDistributions, claimAccount, asgardBalance)
		distributableAmountOfTCY = distributableAmountOfTCY.Add(asgardBalance)
	}

	// Not claimed TCY will go to claiming module
	tcySupply := mgr.Keeper().GetTotalSupply(ctx, common.TCY)
	notClaimedTCY := common.SafeSub(tcySupply, distributableAmountOfTCY)
	if !notClaimedTCY.IsZero() {
		tcyDistributions = appendDistribution(tcyDistributions, claimAccount, notClaimedTCY)
		distributableAmountOfTCY = distributableAmountOfTCY.Add(notClaimedTCY)
	}

	return tcyDistributions, distributableAmountOfTCY
}

// Get the amount to distribute based on the min rune multiplier, if we don't have funds or they're less than the multiplier
// we should not distribute the funds until have enough.
// We will only distribute in multiples, the rest should remain on fund
func (vm *NetworkMgr) getTCYStakeAmountToDistribute(tcyStakeAmount cosmos.Uint, minRuneMultiple int64) cosmos.Uint {
	multiple := cosmos.NewUint(uint64(minRuneMultiple))
	if multiple.IsZero() || tcyStakeAmount.LT(multiple) {
		return cosmos.ZeroUint()
	}

	remainder := tcyStakeAmount.Mod(multiple)
	return tcyStakeAmount.Sub(remainder) // Round down to the nearest multiple
}

func (vm *NetworkMgr) claimingSwapRuneToTCY(ctx cosmos.Context, mgr Manager) error {
	claimingSwapHalt := vm.k.GetConfigInt64(ctx, constants.TCYClaimingSwapHalt)
	if claimingSwapHalt > 0 {
		ctx.Logger().Info("claiming module tcy swap is halted")
		return nil
	}

	claimingRuneBalance := mgr.Keeper().GetRuneBalanceOfModule(ctx, TCYClaimingName)
	if claimingRuneBalance.IsZero() {
		ctx.Logger().Info("claiming module doesn't have rune to swap for tcy")
		return nil
	}

	pool, err := mgr.Keeper().GetPool(ctx, common.TCY)
	if err != nil {
		return err
	}

	// Use CacheContext for atomicity: all state mutations succeed or none persist
	cacheCtx, commit := ctx.CacheContext()

	err = mgr.Keeper().SendFromModuleToModule(cacheCtx, TCYClaimingName, AsgardName, common.NewCoins(common.NewCoin(common.RuneNative, claimingRuneBalance)))
	if err != nil {
		return err
	}

	assetDisbursement := pool.AssetDisbursementForRuneAdd(claimingRuneBalance)
	if assetDisbursement.IsZero() {
		return nil
	}

	pool.BalanceRune = pool.BalanceRune.Add(claimingRuneBalance)
	pool.BalanceAsset = common.SafeSub(pool.BalanceAsset, assetDisbursement)

	if err = vm.k.SetPool(cacheCtx, pool); err != nil {
		return fmt.Errorf("failed to set pool (%s): %w", pool.Asset.String(), err)
	}

	err = mgr.Keeper().SendFromModuleToModule(cacheCtx, AsgardName, TCYClaimingName, common.NewCoins(common.NewCoin(common.TCY, assetDisbursement)))
	if err != nil {
		return err
	}

	evt := NewEventPoolBalanceChanged(
		NewPoolMod(pool.Asset, claimingRuneBalance, true, assetDisbursement, false),
		"tcy claiming swap",
	)
	if err = vm.eventMgr.EmitEvent(cacheCtx, evt); err != nil {
		ctx.Logger().Error("fail to emit pool balance changed event", "error", err)
	}

	commit()
	return nil
}

// calculateNetworkSolvency calculates the aggregate solvency across all active vaults.
// Persisted Asgard deficits are subtracted regardless of vault status because they
// represent custody gaps that remain part of the network's accounting position.
// Returns a list of assets with their solvency amounts (positive = over-solvent, negative = under-solvent)
func (vm *NetworkMgr) calculateNetworkSolvency(ctx cosmos.Context, mgr Manager) ([]assetAmount, error) {
	// Persisted protobuf assets may still carry the spelling supplied at deposit.
	balances := make(map[string]*assetAmount)
	balanceFor := func(asset common.Asset) *assetAmount {
		return balances[asset.String()]
	}

	// Initialize with zero for all pool assets to ensure we detect under-solvency
	poolIterator := mgr.Keeper().GetPoolIterator(ctx)
	defer poolIterator.Close()
	for ; poolIterator.Valid(); poolIterator.Next() {
		var pool Pool
		if err := mgr.Keeper().Cdc().Unmarshal(poolIterator.Value(), &pool); err != nil {
			ctx.Logger().Error("fail to unmarshal pool", "error", err)
			continue
		}
		// Skip all THORChain native assets (synths, trade, secured, derived, whitelisted)
		// Vaults only hold external chain assets (BTC, ETH, AVAX, etc.)
		if pool.Asset.IsNative() {
			continue
		}
		asset := pool.Asset
		asset.Chain = common.Chain(asset.Chain.String())
		asset.Symbol = common.Symbol(asset.Symbol.String())
		asset.Ticker = asset.Symbol.Ticker()
		balances[asset.String()] = &assetAmount{Asset: asset, Amount: math.ZeroInt()}
	}

	// Step 1: Sum coins from active Asgard vaults and subtract every persisted
	// Asgard deficit. Inactive vaults are removed from the Asgard index after
	// churn, so use the vault iterator to retain their outstanding deficits.
	vaultIterator := vm.k.GetVaultIterator(ctx)
	defer vaultIterator.Close()
	for ; vaultIterator.Valid(); vaultIterator.Next() {
		var vault Vault
		if err := vm.k.Cdc().Unmarshal(vaultIterator.Value(), &vault); err != nil {
			return nil, fmt.Errorf("fail to unmarshal vault: %w", err)
		}
		if !vault.IsAsgard() {
			continue
		}
		if vault.Status == RetiringVault {
			// Churn is in progress, cannot calculate solvency accurately.
			return nil, fmt.Errorf("churn in progress, cannot calculate solvency")
		}

		if vault.Status == ActiveVault {
			for _, coin := range vault.Coins {
				// Only include coins that have pools.
				if balance := balanceFor(coin.Asset); balance != nil {
					coinAmount := math.NewIntFromBigInt(coin.Amount.BigInt())
					balance.Amount = balance.Amount.Add(coinAmount)
				}
			}
		}

		for _, deficit := range vault.Deficit {
			if balance := balanceFor(deficit.Asset); balance != nil {
				deficitAmount := math.NewIntFromBigInt(deficit.Amount.BigInt())
				balance.Amount = balance.Amount.Sub(deficitAmount)
			}
		}
	}

	// Step 2: Subtract pool balances (BalanceAsset and PendingInboundAsset)
	poolIterator2 := mgr.Keeper().GetPoolIterator(ctx)
	defer poolIterator2.Close()
	for ; poolIterator2.Valid(); poolIterator2.Next() {
		var pool Pool
		if err := mgr.Keeper().Cdc().Unmarshal(poolIterator2.Value(), &pool); err != nil {
			ctx.Logger().Error("fail to unmarshal pool", "error", err)
			continue
		}
		// Skip all THORChain native assets (synths, trade, secured, derived, whitelisted)
		// Vaults only hold external chain assets (BTC, ETH, AVAX, etc.)
		if pool.Asset.IsNative() {
			continue
		}
		balance := balanceFor(pool.Asset)
		if balance == nil {
			return nil, fmt.Errorf("unexpected asset %s not found in tracking map (pool)", pool.Asset)
		}
		// Subtract balance asset
		balanceAsset := math.NewIntFromBigInt(pool.BalanceAsset.BigInt())
		balance.Amount = balance.Amount.Sub(balanceAsset)
		// Subtract pending inbound asset
		pendingInbound := math.NewIntFromBigInt(pool.PendingInboundAsset.BigInt())
		balance.Amount = balance.Amount.Sub(pendingInbound)
	}

	// Step 3: Subtract swap queue items (legacy)
	swapQueueIterator := vm.k.GetSwapQueueIterator(ctx)
	defer swapQueueIterator.Close()
	for ; swapQueueIterator.Valid(); swapQueueIterator.Next() {
		var msg types.MsgSwap
		if err := vm.k.Cdc().Unmarshal(swapQueueIterator.Value(), &msg); err != nil {
			ctx.Logger().Error("fail to unmarshal swap queue item", "error", err)
			continue
		}
		// Subtract the source asset coin from the calculation
		if !msg.Tx.Coins.IsEmpty() {
			coin := msg.Tx.Coins[0]

			// For streaming swaps, subtract accumulated output from the TARGET asset
			// regardless of the source asset. The pool has already emitted these assets
			// (reducing pool.BalanceAsset), but no outbound exists until settleSwap runs.
			// Skip only synth targets: synths are minted without reducing the L1 pool
			// balance. Trade and secured targets DO reduce the underlying L1 pool balance
			// (only synths bypass the BalanceAsset subtraction in swapOne), yet their
			// trade/secured depth is not credited until settlement, so the in-flight
			// output is a real liability that must be subtracted here to avoid the
			// reduced pool balance appearing as excess vault funds.
			if msg.IsLegacyStreaming() && !msg.TargetAsset.IsSyntheticAsset() {
				swp, err := vm.k.GetStreamingSwap(ctx, msg.Tx.ID)
				if err == nil && swp.TxID.Equals(msg.Tx.ID) {
					targetAsset := msg.TargetAsset.GetLayer1Asset()
					if !targetAsset.IsNative() && !swp.Out.IsZero() {
						if balance := balanceFor(targetAsset); balance != nil {
							outAmount := math.NewIntFromBigInt(swp.Out.BigInt())
							balance.Amount = balance.Amount.Sub(outAmount)
						}
					}
				}
			}

			// Skip native source assets (no L1 balance to track)
			if coin.Asset.IsNative() {
				continue
			}
			balance := balanceFor(coin.Asset)
			if balance == nil {
				return nil, fmt.Errorf("unexpected asset %s not found in tracking map (legacy swap queue)", coin.Asset)
			}
			coinAmount := math.NewIntFromBigInt(coin.Amount.BigInt())
			// For streaming swaps, only deduct the remaining (unprocessed) amount
			// to avoid double-counting with pool balance which already includes processed amounts
			if msg.IsLegacyStreaming() {
				swp, err := vm.k.GetStreamingSwap(ctx, msg.Tx.ID)
				if err == nil && swp.TxID.Equals(msg.Tx.ID) {
					// Remaining = Deposit - In (what hasn't been swapped yet)
					remaining := common.SafeSub(swp.Deposit, swp.In)
					coinAmount = math.NewIntFromBigInt(remaining.BigInt())
				}
			}
			balance.Amount = balance.Amount.Sub(coinAmount)
		}
	}

	// Step 4: Subtract advanced swap queue items
	advSwapQueueIterator := vm.k.GetAdvSwapQueueItemIterator(ctx)
	defer advSwapQueueIterator.Close()
	for ; advSwapQueueIterator.Valid(); advSwapQueueIterator.Next() {
		var msg types.MsgSwap
		if err := vm.k.Cdc().Unmarshal(advSwapQueueIterator.Value(), &msg); err != nil {
			ctx.Logger().Error("fail to unmarshal adv swap queue item", "error", err)
			continue
		}
		if msg.State == nil {
			return nil, fmt.Errorf("missing state for advanced swap %s/%d", msg.Tx.ID, msg.Index)
		}
		// Subtract the source asset coin from the calculation
		if !msg.Tx.Coins.IsEmpty() {
			coin := msg.Tx.Coins[0]
			stateDeposit, stateIn, stateOut := msg.State.Deposit, msg.State.In, msg.State.Out
			// Older streaming swaps can keep their progress in a separate record.
			if stateDeposit.IsZero() && msg.IsStreaming() {
				swp, err := vm.k.GetStreamingSwap(ctx, msg.Tx.ID)
				if err == nil && swp.TxID.Equals(msg.Tx.ID) {
					stateDeposit, stateIn, stateOut = swp.Deposit, swp.In, swp.Out
				}
			}

			// Output has left the pool but is still owed until settlement. Include
			// completed single swaps retained after a failed payout, as well as
			// streaming swaps, before skipping native inputs such as RUNE.
			// Synth output does not reduce the L1 pool; trade and secured output
			// does, and their account balances are only credited at settlement.
			if !msg.TargetAsset.IsSyntheticAsset() {
				if !stateOut.IsZero() {
					targetAsset := msg.TargetAsset.GetLayer1Asset()
					if !targetAsset.IsNative() {
						if balance := balanceFor(targetAsset); balance != nil {
							outAmount := math.NewIntFromBigInt(stateOut.BigInt())
							balance.Amount = balance.Amount.Sub(outAmount)
						}
					}
				}
			}

			// Skip native source assets (no L1 balance to track)
			if coin.Asset.IsNative() {
				continue
			}
			balance := balanceFor(coin.Asset)
			if balance == nil {
				return nil, fmt.Errorf("unexpected asset %s not found in tracking map (advanced swap queue)", coin.Asset)
			}
			coinAmount := math.NewIntFromBigInt(coin.Amount.BigInt())
			// Processed input is already in the pool, including completed single
			// swaps awaiting settlement. Only the unspent deposit remains owed.
			if !stateDeposit.IsZero() {
				remaining := common.SafeSub(stateDeposit, stateIn)
				coinAmount = math.NewIntFromBigInt(remaining.BigInt())
			}
			balance.Amount = balance.Amount.Sub(coinAmount)
		}
	}

	// Step 5: Subtract trade and secured assets using total supply
	// Read account depths in the same deterministic order used for the result.
	sortedBalances := make([]*assetAmount, 0, len(balances))
	// analyze-ignore(map-iteration) - sorting by asset denomination immediately after
	for _, balance := range balances {
		sortedBalances = append(sortedBalances, balance)
	}
	sort.SliceStable(sortedBalances, func(i, j int) bool {
		return sortedBalances[i].Asset.String() < sortedBalances[j].Asset.String()
	})

	for _, balance := range sortedBalances {
		// Check total supply of trade asset (use Depth, not Units, as Depth represents
		// the actual asset amount owed to trade account holders)
		tradeAsset := balance.Asset.GetTradeAsset()
		tu, err := mgr.Keeper().GetTradeUnit(ctx, tradeAsset)
		if err == nil && tu.Depth.GT(math.ZeroUint()) {
			tradeAmount := math.NewIntFromBigInt(tu.Depth.BigInt())
			balance.Amount = balance.Amount.Sub(tradeAmount)
		}

		// Check depth of secured asset (use Depth, not share supply, as Depth represents
		// the actual asset amount owed to secured asset holders)
		securedAsset := balance.Asset.GetSecuredAsset()
		securedPool, err := mgr.Keeper().GetSecuredAsset(ctx, securedAsset)
		if err == nil && securedPool.Depth.GT(math.ZeroUint()) {
			securedAmount := math.NewIntFromBigInt(securedPool.Depth.BigInt())
			balance.Amount = balance.Amount.Sub(securedAmount)
		}
	}

	// Step 6: Subtract pending and scheduled outbounds (skip inactive vaults)

	// Step 6a: Scan backward for pending outbounds that haven't been signed yet.
	// Outbounds scheduled at past block heights with empty OutHash are still pending
	// (funds committed but not yet sent). Once OutHash is set, vault coins have already
	// been decremented in the same block, so those items should be skipped.
	// Scan back far enough to cover the longest chain-specific signing window.
	// Extended-window chains (XMR/EVM) legitimately remain unsigned for
	// xmrSigningPeriodMultiplier x the base SigningTransactionPeriod (multi-round
	// signing + confirmation latency), the same window LackSigning and outbound
	// observation matching use. Items are filtered per-item back to their own
	// chain-specific window below, so standard-window chains keep the base window.
	// Windows are measured in wall-clock time across a block time change, so
	// outbounds scheduled under a faster block time are still subtracted.
	refSigningPeriod := vm.k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	windowStart := signingWindowStarts(ctx, vm.k)
	startHeight := windowStart(refSigningPeriod * xmrSigningPeriodMultiplier)
	if startHeight < 1 {
		startHeight = 1
	}
	for height := startHeight; height < ctx.BlockHeight(); height++ {
		txOut, err := vm.k.GetTxOut(ctx, height)
		if err != nil {
			return nil, fmt.Errorf("fail to get txout for height %d: %w", height, err)
		}
		for _, item := range txOut.TxArray {
			// Only deduct items that haven't been signed yet.
			// When OutHash is set, vault.SubFundsWithClamping has already been called in the same block.
			if !item.OutHash.IsEmpty() {
				continue
			}
			// Only deduct outbounds still within their chain-specific signing window.
			// Items older than their own signing period have already been
			// rescheduled/handled by the slasher; extended-window chains (XMR/EVM)
			// keep the longer window.
			if height < windowStart(item.SigningTransactionPeriod(refSigningPeriod)) {
				continue
			}
			// Skip outbounds from inactive vaults
			vault, err := vm.k.GetVault(ctx, item.VaultPubKey)
			if err != nil {
				ctx.Logger().Error("fail to get vault for pending txout", "pubkey", item.VaultPubKey, "error", err)
				continue
			}
			if vault.Status == InactiveVault {
				continue
			}
			if !item.Coin.IsEmpty() {
				if item.Coin.Asset.IsNative() {
					continue
				}
				balance := balanceFor(item.Coin.Asset)
				if balance == nil {
					return nil, fmt.Errorf("unexpected asset %s not found in tracking map (pending txout)", item.Coin.Asset)
				}
				itemAmount := math.NewIntFromBigInt(item.Coin.Amount.BigInt())
				balance.Amount = balance.Amount.Sub(itemAmount)
			}
			// Also subtract MaxGas - the vault will spend gas when signing this outbound,
			// which is committed but not yet reflected in vault.Coins
			for _, gasCoin := range item.MaxGas {
				if gasCoin.Asset.IsNative() || gasCoin.IsEmpty() {
					continue
				}
				if balance := balanceFor(gasCoin.Asset); balance != nil {
					gasAmount := math.NewIntFromBigInt(gasCoin.Amount.BigInt())
					balance.Amount = balance.Amount.Sub(gasAmount)
				}
			}
		}
	}

	// Step 6b: Scan forward for scheduled outbounds (current block + future).
	// TxOutStorage.CalcTxOutHeight can push congested outbounds well past
	// MaxTxOutOffset, up to TxOutDelayMax. Scan the full TxOutDelayMax window so
	// those committed-but-unsigned items are still subtracted, mirroring the
	// GetPendingOutbounds keeper helper: only break once past MaxTxOutOffset and an
	// empty txout height is observed (scheduled items are contiguous within the
	// offset but sparse beyond it).
	maxOffset := vm.k.RefWindowEnd(ctx, vm.k.GetConfigInt64Ref(ctx, constants.MaxTxOutOffset)) - ctx.BlockHeight()
	txOutDelayMax := vm.k.RefWindowEnd(ctx, vm.k.GetConfigInt64Ref(ctx, constants.TxOutDelayMax)) - ctx.BlockHeight()
	for i := int64(0); i <= txOutDelayMax; i++ {
		height := ctx.BlockHeight() + i
		txOut, err := vm.k.GetTxOut(ctx, height)
		if err != nil {
			return nil, fmt.Errorf("fail to get txout for height %d: %w", height, err)
		}
		if i > maxOffset && len(txOut.TxArray) == 0 {
			// Past the max offset and hit an empty block; the remaining scheduled
			// heights are assumed empty as well.
			break
		}
		for _, item := range txOut.TxArray {
			// Skip outbounds from inactive vaults (e.g., pending refunds)
			// We only subtract outbounds from active vaults since we only added active vault balances
			vault, err := vm.k.GetVault(ctx, item.VaultPubKey)
			if err != nil {
				ctx.Logger().Error("fail to get vault for scheduled txout", "pubkey", item.VaultPubKey, "error", err)
				continue
			}
			if vault.Status == InactiveVault {
				continue
			}

			if !item.Coin.IsEmpty() {
				// Skip native assets
				if item.Coin.Asset.IsNative() {
					continue
				}
				balance := balanceFor(item.Coin.Asset)
				if balance == nil {
					return nil, fmt.Errorf("unexpected asset %s not found in tracking map (scheduled txout)", item.Coin.Asset)
				}
				itemAmount := math.NewIntFromBigInt(item.Coin.Amount.BigInt())
				balance.Amount = balance.Amount.Sub(itemAmount)
			}
			// Also subtract MaxGas for scheduled outbounds
			for _, gasCoin := range item.MaxGas {
				if gasCoin.Asset.IsNative() || gasCoin.IsEmpty() {
					continue
				}
				if balance := balanceFor(gasCoin.Asset); balance != nil {
					gasAmount := math.NewIntFromBigInt(gasCoin.Amount.BigInt())
					balance.Amount = balance.Amount.Sub(gasAmount)
				}
			}
		}
	}

	result := make([]assetAmount, 0, len(sortedBalances))
	for _, balance := range sortedBalances {
		result = append(result, *balance)
	}

	return result, nil
}

// processOverSolvency checks for over-solvency periodically and processes it
func (vm *NetworkMgr) processOverSolvency(ctx cosmos.Context, mgr Manager) error {
	// Check interval configuration first - skip if not configured or invalid
	overSolvencyInterval := vm.k.GetConfigInt64(ctx, constants.OverSolvencyCheckInterval)
	// "is the solvency calculation switched on at all" - a gauge, not a counter:
	// this branch returns before the IsPeriodLastBlock gate, so a counter here
	// would tick every block while the feature is simply off.
	telemetry.SetGauge(boolTelem(overSolvencyInterval > 0), "thornode", "solvency", "network_check_enabled")
	if overSolvencyInterval <= 0 {
		return nil // Interval not configured, skip processing
	}

	// Check if it's time to run the over-solvency check
	if !IsPeriodLastBlock(ctx, overSolvencyInterval) {
		return nil // Not time yet, exit early
	}

	// Skip processing if churn is in progress (retiring vaults exist)
	// to avoid calculations during vault migration
	retiringVaults, err := vm.k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "solvency", "network_check_skipped"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", "vault_error")},
		)
		return fmt.Errorf("failed to get retiring vaults: %w", err)
	}
	if len(retiringVaults) > 0 {
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "solvency", "network_check_skipped"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", "churn_in_progress")},
		)
		return nil // Churn in progress, skip processing
	}

	// Calculate network solvency (both over and under-solvency)
	solvencyAmounts, err := vm.calculateNetworkSolvency(ctx, mgr)
	if err != nil {
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "solvency", "network_check_skipped"}, 1,
			[]metrics.Label{telemetry.NewLabel("reason", "calc_error")},
		)
		return fmt.Errorf("failed to calculate network solvency: %w", err)
	}

	// The over-solvent filter below discards every negative amount, which is the
	// funds-are-missing half. Export the full signed set before it is thrown away.
	for _, solvencyAmt := range solvencyAmounts {
		telemetry.SetGaugeWithLabels(
			[]string{"thornode", "solvency", "network_delta"},
			telemInt(solvencyAmt.Amount),
			[]metrics.Label{telemetry.NewLabel("asset", solvencyAmt.Asset.String())},
		)
	}

	// Filter to only process Available-pool assets with positive amounts (over-solvent).
	// Staged pools are excluded here (not in calculateNetworkSolvency) so the
	// /thorchain/vaults/solvency endpoint still reports staged-pool exposure.
	overSolventAssets := make([]assetAmount, 0)
	for _, assetAmt := range solvencyAmounts {
		if !assetAmt.Amount.IsPositive() {
			continue
		}
		pool, err := mgr.Keeper().GetPool(ctx, assetAmt.Asset)
		if err != nil || pool.Status != PoolAvailable {
			continue
		}
		overSolventAssets = append(overSolventAssets, assetAmt)
	}

	if len(overSolventAssets) == 0 {
		return nil // No over-solvency, nothing to do
	}

	// Build event data
	eventGroups := make([]overSolvencyEventGroup, 0, len(overSolventAssets))
	for _, assetAmt := range overSolventAssets {
		overSolvencyBps := vm.getOverSolvencyToTreasuryBps(ctx, assetAmt.Asset)

		// Convert signed Int to unsigned Uint for the amount
		overSolventAmount := math.NewUintFromBigInt(assetAmt.Amount.BigInt())

		// Calculate how much to swap to over-solvency address using safe share
		swapAmount := common.GetSafeShare(math.NewUint(uint64(overSolvencyBps)), math.NewUint(constants.MaxBasisPts), overSolventAmount)

		// If mimir is > 0, process as system income (track fee and create swap to over-solvency address)
		swapCreated := false
		if overSolvencyBps > 0 && !swapAmount.IsZero() {
			coin := common.NewCoin(assetAmt.Asset, swapAmount)
			if err := vm.SwapToOverSolvencyIncome(ctx, mgr, coin); err != nil {
				ctx.Logger().Error("failed to process over-solvency income", "asset", assetAmt.Asset, "amount", swapAmount, "error", err)
			} else {
				swapCreated = true
			}
		}

		// Only include the swap amount in the event if the swap was actually created
		eventSwapAmount := cosmos.ZeroUint()
		if swapCreated {
			eventSwapAmount = swapAmount
		}
		eventAsset := types.AssetOverSolvency{
			Asset:               assetAmt.Asset,
			OverSolventAmount:   overSolventAmount,
			SwapToReserveAmount: eventSwapAmount,
		}

		grouped := false
		for i := range eventGroups {
			if eventGroups[i].bps == overSolvencyBps {
				eventGroups[i].assets = append(eventGroups[i].assets, eventAsset)
				grouped = true
				break
			}
		}
		if !grouped {
			eventGroups = append(eventGroups, overSolvencyEventGroup{
				bps:    overSolvencyBps,
				assets: []types.AssetOverSolvency{eventAsset},
			})
		}
	}

	// Emit event (only if there are over-solvent assets)
	for _, group := range eventGroups {
		evt := types.NewEventVaultOverSolvency(group.assets, group.bps)
		if err := vm.eventMgr.EmitEvent(ctx, evt); err != nil {
			ctx.Logger().Error("failed to emit vault over-solvency event", "error", err)
		}
	}

	return nil
}

func (vm *NetworkMgr) getOverSolvencyToTreasuryBps(ctx cosmos.Context, asset common.Asset) int64 {
	bps, err := vm.k.GetMimirWithRef(ctx, constants.MimirTemplateOverSolvencyToTreasuryBps, asset.MimirString())
	if err != nil || bps < 0 {
		bps = vm.k.GetConfigInt64(ctx, constants.OverSolvencyToTreasuryBps)
	}
	if bps < 0 {
		return 0
	}
	if bps > int64(constants.MaxBasisPts) {
		return int64(constants.MaxBasisPts)
	}
	return bps
}

// createSwapToOverSolvency creates a swap from the over-solvent asset to RUNE and sends to over-solvency address
func (vm *NetworkMgr) createSwapToOverSolvency(ctx cosmos.Context, mgr Manager, asset common.Asset, amount math.Uint) error {
	// Only create over-solvency swaps when advanced swap queue is enabled
	if !mgr.Keeper().AdvSwapQueueEnabled(ctx) {
		return fmt.Errorf("advanced swap queue is disabled, cannot create over-solvency swap")
	}

	// Get the over-solvency destination address
	overSolvencyAddrStr := mgr.Keeper().GetConstants().GetStringValue(constants.OverSolvencyAddress)
	overSolvencyAddr, err := cosmos.AccAddressFromBech32(overSolvencyAddrStr)
	if err != nil {
		return fmt.Errorf("fail to parse OverSolvencyAddress: %w", err)
	}

	// Get chain-appropriate address format for FromAddress/ToAddress
	// For trade/secured/synth assets, use the underlying L1 asset for vault lookup
	l1Asset := asset.GetLayer1Asset()
	chain := l1Asset.GetChain()

	// Get address from an active vault for the chain
	// This ensures we use a valid address format for the chain
	activeVaults, err := mgr.Keeper().GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return fmt.Errorf("failed to get active vaults: %w", err)
	}

	var chainAddr common.Address
	for _, vault := range activeVaults {
		if vault.HasAsset(l1Asset) {
			addr, addrErr := vault.GetAddress(chain)
			if addrErr != nil {
				ctx.Logger().Error("failed to get vault address for chain", "chain", chain, "error", addrErr)
				continue
			}
			chainAddr = addr
			break
		}
	}

	if chainAddr.IsEmpty() {
		return fmt.Errorf("no active vault with asset %s found for chain %s", asset, chain)
	}

	// Use the reserve module address as the signer (must be module account for internal transactions)
	reserveAddr := mgr.Keeper().GetModuleAccAddress(ReserveName)

	// Get max gas coin for the chain, with fallback to 1 unit of gas asset
	maxGasCoin, _, err := mgr.GasMgr().GetGasDetails(ctx, chain)
	if err != nil {
		ctx.Logger().Error("failed to get gas details for over-solvency swap", "chain", chain, "error", err)
	}
	if err != nil || maxGasCoin.IsEmpty() {
		maxGasCoin = common.NewCoin(chain.GetGasAsset(), cosmos.OneUint())
	}

	// Create a unique transaction ID for this internal swap
	// Generate a deterministic 64-character hex hash for chain compatibility
	hashInput := fmt.Sprintf("OVERSOLVENCY-%s-%d", asset.String(), ctx.BlockHeight())
	hash := sha256.Sum256([]byte(hashInput))
	txID, _ := common.NewTxID(hex.EncodeToString(hash[:]))

	// Create the swap message using streaming swap (interval=1, quantity=1)
	// This ensures the swap executes as a streaming swap with minimal slippage impact
	msg := types.MsgSwap{
		Version: types.SwapVersion_v2, // Use V2 to prevent legacy streaming logic
		Tx: common.Tx{
			ID:          txID,
			Chain:       chain,
			FromAddress: chainAddr,
			ToAddress:   chainAddr,
			Coins: common.Coins{
				common.NewCoin(asset, amount),
			},
			Gas: common.Gas{
				maxGasCoin,
			},
			Memo: fmt.Sprintf("SWAP:THOR.RUNE:%s", overSolvencyAddr.String()),
		},
		TargetAsset:          common.RuneAsset(),
		Destination:          common.Address(overSolvencyAddr.String()),
		TradeTarget:          cosmos.ZeroUint(),
		AffiliateAddress:     common.NoAddress,
		AffiliateBasisPoints: cosmos.ZeroUint(),
		StreamInterval:       1, // Execute as streaming swap with 1 block interval
		StreamQuantity:       1, // Execute in 1 swap (all at once)
		Signer:               reserveAddr,
		State: &types.SwapState{
			Interval:   1,
			Quantity:   1,
			Count:      0,
			LastHeight: 0,
			Deposit:    amount,
			In:         cosmos.ZeroUint(),
			Out:        cosmos.ZeroUint(),
		},
	}

	ctx.Logger().Info(
		"creating over-solvency swap",
		"txID", txID,
		"asset", asset,
		"amount", amount,
		"coins_amount", msg.Tx.Coins[0].Amount,
		"state_deposit", msg.State.Deposit,
		"state_in", msg.State.In,
		"state_out", msg.State.Out,
		"stream_interval", msg.StreamInterval,
		"stream_quantity", msg.StreamQuantity,
	)

	// Add to advanced swap queue
	if err := mgr.Keeper().SetAdvSwapQueueItem(ctx, msg); err != nil {
		return fmt.Errorf("failed to add swap to advanced queue: %w", err)
	}
	ctx.Logger().Info("added over-solvency swap to advanced queue", "txID", txID)

	return nil
}

// SwapToOverSolvencyIncome processes any coin as system income by:
// - For RUNE: transferring directly to over-solvency address
// - For non-RUNE: creating swap to over-solvency address (fee tracked during swap execution)
func (vm *NetworkMgr) SwapToOverSolvencyIncome(ctx cosmos.Context, mgr Manager, coin common.Coin) error {
	if coin.IsEmpty() || coin.Amount.IsZero() {
		return nil
	}

	// RUNE: direct transfer to over-solvency address
	if coin.IsRune() {
		overSolvencyAddrStr := mgr.Keeper().GetConstants().GetStringValue(constants.OverSolvencyAddress)
		overSolvencyAddr, err := cosmos.AccAddressFromBech32(overSolvencyAddrStr)
		if err != nil {
			return fmt.Errorf("fail to parse OverSolvencyAddress: %w", err)
		}
		if err := mgr.Keeper().SendFromModuleToAccount(ctx, AsgardName, overSolvencyAddr, common.NewCoins(coin)); err != nil {
			return fmt.Errorf("fail to send RUNE to over-solvency address: %w", err)
		}
		ctx.Logger().Info("processed RUNE income to over-solvency address", "amount", coin.Amount)
		return nil
	}

	// Non-RUNE: create swap to over-solvency address (fee tracked during swap execution)
	if err := vm.createSwapToOverSolvency(ctx, mgr, coin.Asset, coin.Amount); err != nil {
		return fmt.Errorf("fail to create swap to over-solvency address: %w", err)
	}

	ctx.Logger().Info(
		"processed asset income to over-solvency address",
		"asset", coin.Asset,
		"amount", coin.Amount,
	)
	return nil
}
