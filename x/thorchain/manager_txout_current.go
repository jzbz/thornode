package thorchain

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	sdkmath "cosmossdk.io/math"
	"github.com/blang/semver"
	"github.com/cosmos/cosmos-sdk/telemetry"
	"github.com/hashicorp/go-metrics"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

// TxOutStorage is going to manage all the outgoing tx
type TxOutStorage struct {
	keeper        keeper.Keeper
	constAccessor constants.ConstantValues
	eventMgr      EventManager
	gasManager    GasManager
}

// newTxOutStorage will create a new instance of TxOutStore.
func newTxOutStorage(keeper keeper.Keeper, constAccessor constants.ConstantValues, eventMgr EventManager, gasManager GasManager) *TxOutStorage {
	return &TxOutStorage{
		keeper:        keeper,
		eventMgr:      eventMgr,
		constAccessor: constAccessor,
		gasManager:    gasManager,
	}
}

func (tos *TxOutStorage) EndBlock(ctx cosmos.Context, mgr Manager) error {
	// update the max gas for all outbounds in this block. This can be useful
	// if an outbound transaction was scheduled into the future, and the gas
	// for that blockchain changes in that time span. This avoids the need to
	// reschedule the transaction to Asgard.
	txOut, err := tos.GetBlockOut(ctx)
	if err != nil {
		return err
	}

	maxGasCache := make(map[common.Chain]common.Coin)
	gasRateCache := make(map[common.Chain]int64)
	gasDetailsFailed := make(map[common.Chain]bool)

	for i, tx := range txOut.TxArray {
		voter, err := tos.keeper.GetObservedTxInVoter(ctx, tx.InHash)
		if err != nil {
			ctx.Logger().Error("fail to get observe tx in voter", "error", err)
			continue
		}

		// if the outbound height exists and is in the past, then no need to calculate new max gas
		if voter.OutboundHeight > 0 && voter.OutboundHeight < ctx.BlockHeight() {
			continue
		}

		// update max gas, take the larger of the current gas, or the last gas used

		maxGasCoin, okMaxGas := maxGasCache[tx.Chain]
		gasRate, okGasRate := gasRateCache[tx.Chain]
		// update cache if needed
		if !okMaxGas || !okGasRate {
			if gasDetailsFailed[tx.Chain] {
				continue
			}
			var err error
			maxGasCoin, gasRate, err = mgr.GasMgr().GetGasDetails(ctx, tx.Chain)
			if err != nil {
				ctx.Logger().Error("fail to get gas details", "chain", tx.Chain, "error", err)
				gasDetailsFailed[tx.Chain] = true
				// every queued outbound on this chain now keeps a stale MaxGas and can
				// underpay and stall - the "stuck after a gas spike" incident class
				telemetry.IncrCounterWithLabels(
					[]string{"thornode", "txout", "gas_details_failed"},
					float32(1),
					[]metrics.Label{telemetry.NewLabel("chain", tx.Chain.String())},
				)
				continue
			}
			maxGasCache[tx.Chain] = maxGasCoin
			gasRateCache[tx.Chain] = gasRate
		}

		if len(tx.MaxGas) == 0 || (!maxGasCoin.IsEmpty() && !maxGasCoin.Amount.Equal(tx.MaxGas[0].Amount)) {
			// Update MaxGas in ObservedTxVoter action first; only update txOut if voter update succeeds
			// to maintain consistency between the txOut item and the voter action.
			if err := updateTxOutGas(ctx, tos.keeper, tx, common.Gas{maxGasCoin}); err != nil {
				ctx.Logger().Error("Failed to update MaxGas of action in ObservedTxVoter", "hash", tx.InHash, "error", err)
			} else {
				txOut.TxArray[i].MaxGas = common.Gas{maxGasCoin}
			}
		}
		if gasRate > 0 && txOut.TxArray[i].GasRate != gasRate {
			// Equals checks GasRate so update actions GasRate too (before updating in the queue item)
			// for future updates of MaxGas, which must match for matchActionItem in AddOutTx.
			// Only update txOut GasRate if voter update succeeds to prevent permanent desync.
			if err := updateTxOutGasRate(ctx, tos.keeper, tx, gasRate); err != nil {
				ctx.Logger().Error("Failed to update GasRate of action in ObservedTxVoter", "hash", tx.InHash, "error", err)
			} else {
				txOut.TxArray[i].GasRate = gasRate
			}
		}
	}

	if err := tos.keeper.SetTxOut(ctx, txOut); err != nil {
		return fmt.Errorf("fail to save tx out : %w", err)
	}
	return nil
}

// GetBlockOut read the TxOut from kv store
func (tos *TxOutStorage) GetBlockOut(ctx cosmos.Context) (*TxOut, error) {
	return tos.keeper.GetTxOut(ctx, ctx.BlockHeight())
}

// GetOutboundItems read all the outbound item from kv store
func (tos *TxOutStorage) GetOutboundItems(ctx cosmos.Context) ([]TxOutItem, error) {
	block, err := tos.keeper.GetTxOut(ctx, ctx.BlockHeight())
	if block == nil {
		return nil, nil
	}
	return block.TxArray, err
}

// GetOutboundItemByToAddress read all the outbound items filter by the given to address
func (tos *TxOutStorage) GetOutboundItemByToAddress(ctx cosmos.Context, to common.Address) []TxOutItem {
	filterItems := make([]TxOutItem, 0)
	items, _ := tos.GetOutboundItems(ctx)
	for _, item := range items {
		if item.ToAddress.Equals(to) {
			filterItems = append(filterItems, item)
		}
	}
	return filterItems
}

// ClearOutboundItems remove all the tx out items , mostly used for test
func (tos *TxOutStorage) ClearOutboundItems(ctx cosmos.Context) {
	_ = tos.keeper.ClearTxOut(ctx, ctx.BlockHeight())
}

// When TryAddTxOutItem returns an error, there should be no state changes from it,
// including funds movements or fee events from prepareTxOutItem.
// So, use CacheContext to only commit state changes when cachedTryAddTxOutItem doesn't return an error.
func (tos *TxOutStorage) TryAddTxOutItem(ctx cosmos.Context, mgr Manager, toi TxOutItem, minOut cosmos.Uint) (bool, error) {
	if toi.ToAddress.IsNoop() {
		return true, nil
	}

	// EVM outbounds to the null address should be dropped and a security event emitted
	if toi.Chain.IsEVM() && toi.ToAddress.Equals(common.EVMNullAddress) {
		ctx.Logger().Error("evm outbound to null address", "txout", toi)
		etx := common.Tx{
			ID:        toi.InHash,
			Chain:     toi.Chain,
			ToAddress: toi.ToAddress,
			Coins:     common.Coins{toi.Coin},
			Gas:       toi.MaxGas,
			Memo:      toi.Memo,
		}
		event := NewEventSecurity(etx, "evm outbound to null address")
		if err := tos.eventMgr.EmitEvent(ctx, event); err != nil {
			ctx.Logger().Error("failed to emit security event", "error", err)
		}
		return true, nil
	}

	cacheCtx, commit := ctx.CacheContext()

	// Deduct affiliate fee from outbound amount
	amount, err := tos.takeAffiliateFee(cacheCtx, mgr, toi)
	if err != nil {
		ctx.Logger().Error("fail to take affiliate fee", "error", err)
	} else if !toi.Coin.Asset.IsTradeAsset() && !toi.Coin.Asset.IsSecuredAsset() {
		// For Trade and Secured Assets do not decrement the affiliate fee here,
		// as the affiliate fee swap will take it from the user's balance after the outbound.
		// (Since Trade/Secured Withdraw is done in the MsgSwap internal handler,
		//  not the MsgDeposit external handler.)
		toi.Coin.Amount = amount
	}

	success, err := tos.cachedTryAddTxOutItem(cacheCtx, mgr, toi, minOut)
	if err == nil {
		commit()
	}
	return success, err
}

// isAffiliateFeeExemptOutbound returns true if the outbound memo indicates a
// transaction type that is exempt from affiliate fees.
func (tos *TxOutStorage) isAffiliateFeeExemptOutbound(memo string) bool {
	return strings.HasPrefix(memo, constants.MemoPrefixRefund) ||
		strings.HasPrefix(memo, constants.MemoPrefixMigrate)
}

// isAffiliateFeeExemptInbound returns true if the inbound memo indicates a transaction
// type that is exempt from affiliate fees.
func (tos *TxOutStorage) isAffiliateFeeExemptInbound(memo string) bool {
	return memo == "" || strings.HasPrefix(memo, constants.MemoPrefixPreferredAssetSwap)
}

// takeAffiliateFee - take affiliate fee from outbound amount using the inbound memo.
// should not skim fees for refunds. returns the outbound amount less the affiliate
// fee(s)
func (tos *TxOutStorage) takeAffiliateFee(ctx cosmos.Context, mgr Manager, toi TxOutItem) (cosmos.Uint, error) {
	if tos.isAffiliateFeeExemptOutbound(toi.Memo) {
		return toi.Coin.Amount, nil
	}

	// Get inbound tx
	// Skip affiliate fee for protocol-generated swaps that have no observed transaction
	inboundVoter, err := tos.keeper.GetObservedTxInVoter(ctx, toi.InHash)
	if err != nil {
		return toi.Coin.Amount, nil
	}
	if tos.isAffiliateFeeExemptInbound(inboundVoter.Tx.Tx.Memo) {
		return toi.Coin.Amount, nil
	}

	memo, err := ParseMemoWithTHORNames(ctx, tos.keeper, inboundVoter.Tx.Tx.Memo)
	if err != nil {
		return toi.Coin.Amount, fmt.Errorf("fail to parse memo: %w", err)
	}

	// If the current outbound asset is RUNE and the original target asset is NOT RUNE, we
	// know this is the affiliate fee outbound. In this case we should skip taking an
	// additional fee. For swaps to RUNE the affiliate fee will be paid out as a direct
	// RUNE transfer with no txout manager outbound, so it won't get back to this check.
	if toi.Coin.Asset.IsRune() && !memo.GetAsset().IsRune() {
		return toi.Coin.Amount, nil
	}

	// Only allow outbound affiliate fees for swaps that have an affiliate fee
	if memo.IsType(TxSwap) && len(memo.GetAffiliatesBasisPoints()) > 0 {
		tx := common.Tx{
			ID:          toi.InHash,
			Chain:       toi.Chain,
			FromAddress: inboundVoter.Tx.Tx.FromAddress,
			ToAddress:   toi.ToAddress,
			Coins:       common.Coins{toi.Coin},
			Gas:         common.Gas{common.NewCoin(toi.Chain.GetGasAsset(), cosmos.NewUint(1))},
			Memo:        inboundVoter.Tx.Tx.Memo,
		}

		nodeAccounts, err := mgr.Keeper().ListActiveValidators(ctx)
		if err != nil {
			return toi.Coin.Amount, err
		}
		if len(nodeAccounts) == 0 {
			return toi.Coin.Amount, fmt.Errorf("dev err: no active node accounts")
		}
		signer := nodeAccounts[0].NodeAddress

		totalAffiliateFee, err := skimAffiliateFees(ctx, mgr, tx, signer, toi.Coin, inboundVoter.Tx.Tx.Memo)
		if err != nil {
			ctx.Logger().Error("fail to skim affiliate fees", "error", err)
		}
		// Deduct affiliate fee from outbound amount
		toi.Coin.Amount = common.SafeSub(toi.Coin.Amount, totalAffiliateFee)
	}

	return toi.Coin.Amount, nil
}

// (cached)TryAddTxOutItem add an outbound tx to block
// return bool indicate whether the transaction had been added successful or not
// return error indicate error
func (tos *TxOutStorage) cachedTryAddTxOutItem(ctx cosmos.Context, mgr Manager, toi TxOutItem, minOut cosmos.Uint) (bool, error) {
	outputs, totalOutboundFeeRune, err := tos.prepareTxOutItem(ctx, toi)
	if err != nil {
		return false, fmt.Errorf("failed to prepare tx out item: %w", err)
	}
	if len(outputs) == 0 {
		return false, ErrNotEnoughToPayFee
	}

	sumOut := cosmos.ZeroUint()
	for _, o := range outputs {
		sumOut = sumOut.Add(o.Coin.Amount)
	}
	if sumOut.LT(minOut) {
		// **NOTE** this error string is utilized by the adv swap queue manager to
		// catch the error. DO NOT change this error string without updating
		// the adv swap queue manager as well
		return false, fmt.Errorf("outbound amount does not meet requirements (%d/%d)", sumOut.Uint64(), minOut.Uint64())
	}

	// calculate the single block height to send all of these txout items,
	// using the summed amount
	outboundHeight := ctx.BlockHeight()
	cloutApplied := cosmos.ZeroUint()
	if !toi.Chain.IsTHORChain() && !toi.InHash.IsEmpty() && !toi.InHash.Equals(common.BlankTxID) {
		voter, err := tos.keeper.GetObservedTxInVoter(ctx, toi.InHash)
		if err != nil {
			ctx.Logger().Error("fail to get observe tx in voter", "error", err)
			return false, fmt.Errorf("fail to get observe tx in voter,err:%w", err)
		}

		var targetHeight int64
		// Build a synthetic TxOutItem representing the whole batch so
		// CalcTxOutHeight sees the total Coin and MaxGas values.
		scheduled := outputs[0]
		scheduled.Coin.Amount = cosmos.ZeroUint()
		scheduled.MaxGas = common.Gas{}
		for _, output := range outputs {
			scheduled.Coin.Amount = scheduled.Coin.Amount.Add(output.Coin.Amount)
			scheduled.MaxGas = scheduled.MaxGas.Add(output.MaxGas...)
		}
		targetHeight, cloutApplied, err = tos.CalcTxOutHeight(ctx, mgr.GetVersion(), scheduled)
		if err != nil {
			ctx.Logger().Error("failed to calc target block height for txout item", "error", err)
		}

		// adjust delay to include streaming swap time since inbound consensus:
		// the wall-clock time since then, in whole blocks at the current block
		// time (ctx.BlockHeight() - voter.Height without a block time change)
		if voter.Height > 0 {
			elapsedMs := tos.keeper.GetBlockTimeHistory(ctx).ElapsedMs(voter.Height, ctx.BlockHeight(), constants.ThorchainBlockTime.Milliseconds())
			targetHeight -= elapsedMs / tos.keeper.GetBlockTimeMs(ctx)
		}

		if targetHeight > outboundHeight {
			outboundHeight = targetHeight
		}

		// While each outbound has its own security-appropriate outbound delay,
		// ensure the voter.OutboundHeight reflects the furthest-future scheduled outbound height
		// so as to serve as an estimate of when the entire transaction may be completed.
		if outboundHeight > voter.OutboundHeight {
			voter.OutboundHeight = outboundHeight
			tos.keeper.SetObservedTxInVoter(ctx, voter)
		}
	}

	// sum total output asset
	sumOutput := cosmos.ZeroUint()
	for _, output := range outputs {
		sumOutput = sumOutput.Add(output.Coin.Amount)
	}

	// add tx to block out
	totalCloutShare := cosmos.ZeroUint()
	for i, output := range outputs {
		cloutShare := cosmos.ZeroUint()
		if i < len(outputs)-1 {
			cloutShare = common.GetSafeShare(output.Coin.Amount, sumOutput, cloutApplied)
			totalCloutShare = totalCloutShare.Add(cloutShare)
		} else {
			cloutShare = common.SafeSub(cloutApplied, totalCloutShare) // remainder
		}
		output.CloutSpent = &cloutShare
		if err := tos.addToBlockOut(ctx, mgr, output, outboundHeight); err != nil {
			return false, err
		}
	}

	// Add total outbound fee to the OutboundGasWithheldRune. totalOutboundFeeRune will be 0 if these are Migration outbounds
	// Don't count outbounds on THORChain ($RUNE and Synths)
	if !totalOutboundFeeRune.IsZero() && !toi.Chain.IsTHORChain() {
		if err := mgr.Keeper().AddToOutboundFeeWithheldRune(ctx, toi.Coin.Asset, totalOutboundFeeRune); err != nil {
			ctx.Logger().Error("fail to add to outbound fee withheld rune", "outbound asset", toi.Coin.Asset, "error", err)
		}
	}

	return true, nil
}

// UnSafeAddTxOutItem - blindly adds a tx out, skipping vault selection, transaction
// fee deduction, etc
func (tos *TxOutStorage) UnSafeAddTxOutItem(ctx cosmos.Context, mgr Manager, toi TxOutItem, height int64) error {
	if toi.ToAddress.IsNoop() {
		return nil
	}

	// EVM outbounds to the null address should be dropped and a security event emitted
	if toi.Chain.IsEVM() && toi.ToAddress.Equals(common.EVMNullAddress) {
		ctx.Logger().Error("evm outbound to null address in UnSafeAddTxOutItem", "txout", toi)
		etx := common.Tx{
			ID:        toi.InHash,
			Chain:     toi.Chain,
			ToAddress: toi.ToAddress,
			Coins:     common.Coins{toi.Coin},
			Gas:       toi.MaxGas,
			Memo:      toi.Memo,
		}
		event := NewEventSecurity(etx, "evm outbound to null address in UnSafeAddTxOutItem")
		if err := tos.eventMgr.EmitEvent(ctx, event); err != nil {
			ctx.Logger().Error("failed to emit security event", "error", err)
		}
		return nil
	}

	// BCH chain will convert legacy address to new format automatically , thus when observe it back can't be associated with the original inbound
	// so here convert the legacy address to new format
	if toi.Chain.Equals(common.BCHChain) {
		newBCHAddress, err := common.ConvertToNewBCHAddressFormat(toi.ToAddress)
		if err != nil {
			return fmt.Errorf("fail to convert BCH address to new format: %w", err)
		}
		if newBCHAddress.IsEmpty() {
			return fmt.Errorf("empty to address , can't send out")
		}
		toi.ToAddress = newBCHAddress
	}
	// Preserve legacy ZEC TEX destinations so the signer continues to reject them.
	return tos.addToBlockOut(ctx, mgr, toi, height)
}

// selectFallbackVault selects a vault to assign an outbound to when no vault has sufficient
// available balance. This allows the outbound to enter the recovery flow (slasher will
// reschedule or trigger reverse swap) rather than silently dropping the funds.
// The vault with the highest balance of the required asset is selected, as long as it has
// minimum gas to attempt signing.
// Note: vaults passed here may have had pending outbounds deducted, so we fetch original
// balances from the keeper to make selection decisions based on actual vault holdings.
func (tos *TxOutStorage) selectFallbackVault(ctx cosmos.Context, toi TxOutItem, maxGasCoin common.Coin, vaults Vaults) Vault {
	var bestVault Vault
	bestAmount := cosmos.ZeroUint()

	for _, vault := range vaults {
		// Skip if vault is frozen for this chain
		if len(vault.Frozen) > 0 {
			chains, err := common.NewChains(vault.Frozen)
			if err != nil {
				ctx.Logger().Error("failed to convert chains", "error", err)
			}
			if chains.Has(toi.Chain) {
				continue
			}
		}

		// Get the original vault from keeper to check actual balances
		// (not the pending-outbound-deducted balances)
		originalVault, err := tos.keeper.GetVault(ctx, vault.PubKey)
		if err != nil {
			ctx.Logger().Error("failed to get vault from keeper", "error", err)
			continue
		}

		// Skip if vault address matches ToAddress (prevent self-sends)
		fromAddr, err := originalVault.GetAddress(toi.Chain)
		if err != nil || fromAddr.IsEmpty() || toi.ToAddress.Equals(fromAddr) {
			continue
		}

		// Must have minimum gas asset to attempt signing (use original balance)
		gasAsset := originalVault.GetCoin(toi.Chain.GetGasAsset())
		if gasAsset.IsEmpty() || gasAsset.Amount.LT(maxGasCoin.Amount) {
			continue
		}

		// Must have some amount of the required asset (use original balance)
		vaultCoinAmount := originalVault.GetCoin(toi.Coin.Asset).Amount
		if vaultCoinAmount.IsZero() {
			continue
		}

		// Select the vault with the highest balance of the required asset
		if vaultCoinAmount.GT(bestAmount) {
			bestAmount = vaultCoinAmount
			bestVault = originalVault
		}
	}

	return bestVault
}

func (tos *TxOutStorage) emitInsufficientAvailableBalanceSecurityEvent(ctx cosmos.Context, toi TxOutItem, maxGasCoin common.Coin) {
	if toi.MaxGas.IsEmpty() && !maxGasCoin.IsEmpty() {
		toi.MaxGas = common.Gas{maxGasCoin}
	}
	etx := common.Tx{
		ID:        toi.InHash,
		Chain:     toi.Chain,
		ToAddress: toi.ToAddress,
		Coins:     common.Coins{toi.Coin},
		Gas:       toi.MaxGas,
		Memo:      toi.Memo,
	}
	event := NewEventSecurity(etx, "outbound scheduled with insufficient available vault balance")
	if err := tos.eventMgr.EmitEvent(ctx, event); err != nil {
		ctx.Logger().Error("failed to emit security event", "error", err)
	}
}

func (tos *TxOutStorage) DiscoverOutbounds(ctx cosmos.Context, transactionFeeAmount cosmos.Uint, maxGasCoin common.Coin, toi TxOutItem, vaults Vaults) ([]TxOutItem, cosmos.Uint) {
	tokenGasReserve := tos.keeper.GetConfigInt64(ctx, constants.VaultTokenGasReserve)
	var decimals int64
	if tokenGasReserve > 0 {
		pool, err := tos.keeper.GetPool(ctx, toi.Coin.Asset.GetLayer1Asset())
		if err != nil {
			ctx.Logger().Error("fail to get pool", "error", err)
		}
		decimals = pool.Decimals
	}
	return tos.discoverOutbounds(ctx, transactionFeeAmount, maxGasCoin, toi, vaults, vaults, tokenGasReserve, decimals)
}

// roundingDust returns the smallest amount that survives rounding to an
// asset's native decimals in prepareTxOutItem; anything less rounds to zero.
func roundingDust(decimals int64) cosmos.Uint {
	if decimals > 0 && decimals < cosmos.DefaultCoinDecimals {
		return cosmos.PowerOfTen(uint64(cosmos.DefaultCoinDecimals - decimals))
	}
	return cosmos.ZeroUint()
}

// vaultsNetOfPending returns copies of vaults with the pending outbounds
// deducted, leaving vaults unchanged.
func vaultsNetOfPending(vaults Vaults, pending []TxOutItem) Vaults {
	result := make(Vaults, len(vaults))
	for i := range vaults {
		result[i] = vaults[i]
		result[i].Coins = vaults[i].Coins.Copy()
		result[i].DeductVaultPendingOutbounds(pending)
	}
	return result
}

// nonGasTokenCount counts the non-gas assets on chain that the vault holds a
// non-zero amount of.
func nonGasTokenCount(vault Vault, chain common.Chain) uint64 {
	gasAsset := chain.GetGasAsset()
	var count uint64
	for _, coin := range vault.Coins {
		if coin.Asset.GetChain().Equals(chain) && !coin.Asset.Equals(gasAsset) && !coin.Amount.IsZero() {
			count++
		}
	}
	return count
}

// sortOutboundVaults orders vaults for an outbound of toi: by how many vaults of
// their size the outbound would need, fewest first, skipping vaults without
// the asset and vaults frozen on the chain.
func sortOutboundVaults(ctx cosmos.Context, toi TxOutItem, maxGasCoin common.Coin, vaults Vaults) Vaults {
	// When there is more than one vault, sort the vaults by
	// (as an integer) how many vaults of that size
	// would be necessary to fulfill the outbound (smallest number first).
	// Having already been sorted by security, for a given vaults-necessary
	// the lowest security ones will still be ordered first.
	// The greater a vault's vaults-necessary, the less its security would be
	// decreased by taking part in the outbound;
	// also, outbounds from negligible-amount vaults (other than wasting gas) risk creating
	// duplicate txout items of which all but one would be stuck in the outbound queue.
	// Note that for vaults of equal (integer) vaults-necessary, any previous sort order remains.
	if len(vaults) > 1 {
		type VaultsNecessary struct {
			Vault    Vault
			Estimate uint64
		}

		vaultsNecessary := make([]VaultsNecessary, 0)

		for _, vault := range vaults {
			// Avoid a divide-by-zero by ignoring vaults with zero of the asset.
			if vault.GetCoin(toi.Coin.Asset).Amount.IsZero() {
				continue
			}

			// if vault is frozen, don't send more txns to sign, as they may be
			// delayed. Once a txn is skipped here, it will not be rescheduled again.
			if len(vault.Frozen) > 0 {
				chains, err := common.NewChains(vault.Frozen)
				if err != nil {
					ctx.Logger().Error("failed to convert chains", "error", err)
				}
				if chains.Has(maxGasCoin.Asset.GetChain()) {
					continue
				}
			}

			estimate := toi.Coin.Amount.Quo(vault.GetCoin(toi.Coin.Asset).Amount)
			var estimateU64 uint64
			if estimate.BigInt().IsUint64() {
				estimateU64 = estimate.Uint64()
			} else {
				estimateU64 = math.MaxUint64
			}
			vaultsNecessary = append(vaultsNecessary, VaultsNecessary{
				Vault:    vault,
				Estimate: estimateU64,
			})
		}

		// If more than one vault remains, sort by vaults-necessary ascending.
		if len(vaultsNecessary) > 1 {
			sort.SliceStable(vaultsNecessary, func(i, j int) bool {
				return vaultsNecessary[i].Estimate < vaultsNecessary[j].Estimate
			})
		}

		// Set 'vaults' to the sorted order.
		vaults = make(Vaults, len(vaultsNecessary))
		for i, v := range vaultsNecessary {
			vaults[i] = v.Vault
		}
	}
	return vaults
}

// discoverOutbounds is DiscoverOutbounds with the VaultTokenGasReserve Mimir
// already read. When tokenGasReserve is above zero, vaults are net of every
// pending outbound on the chain, and a gas-asset outbound also leaves
// tokenGasReserve x MaxGas in each vault per token it holds on the chain, so
// the vault can still send those tokens out. If the vaults cannot fill the
// outbound that way, or doing so would split off an output the fee deduction
// would drop, selection runs exactly as with the Mimir off, on fallbackVaults:
// the same vaults net only of pending outbounds of the asset. decimals are the
// asset pool's native decimals, which prepareTxOutItem rounds each output to.
func (tos *TxOutStorage) discoverOutbounds(ctx cosmos.Context, transactionFeeAmount cosmos.Uint, maxGasCoin common.Coin, toi TxOutItem, vaults, fallbackVaults Vaults, tokenGasReserve, decimals int64) ([]TxOutItem, cosmos.Uint) {
	isRagnarok := false
	if memo, err := ParseMemo(tos.keeper.GetVersion(), toi.GetMemo()); err == nil {
		isRagnarok = memo.IsType(TxRagnarok)
	}

	// Ragnarok sweeps everything, so it always selects as with the Mimir off:
	// it skips the first pass and goes straight to fallbackVaults.
	if tokenGasReserve > 0 && isRagnarok {
		vaults = fallbackVaults
	} else if tokenGasReserve > 0 {
		// Only gas-asset outbounds hold back gas for the vault's tokens, and
		// only they are dropped below the dust threshold after the fee. Any
		// output whose amount after the fee rounds to zero at the asset's
		// decimals would be sent as nothing.
		reserve, dustThreshold := int64(0), roundingDust(decimals)
		if toi.Coin.Asset.Equals(maxGasCoin.Asset) {
			reserve = tokenGasReserve
			if chainDust := toi.Chain.DustThreshold(); chainDust.GT(dustThreshold) {
				dustThreshold = chainDust
			}
		}
		outputs, left := allocateOutbounds(transactionFeeAmount, maxGasCoin, toi, sortOutboundVaults(ctx, toi, maxGasCoin, vaults), false, reserve)
		if left.Coin.Amount.IsZero() && !hasUnpayableFragment(outputs, transactionFeeAmount, dustThreshold) {
			return outputs, cosmos.ZeroUint()
		}
		// Neither the reserve nor gas committed to queued outbounds of other
		// assets may block an outbound the vaults can pay with the Mimir off,
		// nor split off a fragment the fee deduction would drop.
		vaults = fallbackVaults
	}

	// Save original vaults before any filtering for potential fallback selection.
	// We need this because the sort logic below may filter out vaults with zero available balance.
	originalVaults := vaults
	vaults = sortOutboundVaults(ctx, toi, maxGasCoin, vaults)
	outputs, toi := allocateOutbounds(transactionFeeAmount, maxGasCoin, toi, vaults, isRagnarok, 0)

	// Ragnarok can intentionally leave a chain-specific residual behind, such as
	// XRP's account reserve or SOL's rent reserve. Do not route that
	// non-spendable remainder through
	// fallback/recovery, because the pool is being closed and the residual is not
	// an actionable outbound deficit.
	if isRagnarok && !toi.Coin.Amount.IsZero() && len(outputs) > 0 {
		ctx.Logger().Info("leaving ragnarok residual unscheduled",
			"asset", toi.Coin.Asset.String(),
			"amount", toi.Coin.Amount.String())
		toi.Coin.Amount = cosmos.ZeroUint()
	}

	// If we still have remaining amount, handle it based on whether we have partial outputs.
	// This allows the outbound to enter the recovery flow (slasher will reschedule or trigger reverse swap)
	// rather than silently dropping the funds.
	if !toi.Coin.Amount.IsZero() {
		if len(outputs) == 0 {
			// No outputs were created - select a fallback vault.
			// Use originalVaults (not filtered by available balance) to find a vault that has the asset.
			fallbackVault := tos.selectFallbackVault(ctx, toi, maxGasCoin, originalVaults)
			if !fallbackVault.PubKey.IsEmpty() {
				ctx.Logger().Info("selecting fallback vault for outbound with insufficient available balance",
					"vault", fallbackVault.PubKey.String(),
					"asset", toi.Coin.Asset.String(),
					"amount", toi.Coin.Amount.String())
				toi.VaultPubKey = fallbackVault.PubKey
				toi.VaultPubKeyEddsa = txOutVaultPubKeyEddsa(toi.Chain, fallbackVault.PubKeyEddsa)
				toi.VaultPubKeyFrost = fallbackVault.PubKeyFrost
				outputs = append(outputs, toi)
				if !isRagnarok {
					tos.emitInsufficientAvailableBalanceSecurityEvent(ctx, toi, maxGasCoin)
					// quote endpoints replay this whole path under simulate(); counting
					// those would drown the real signal in API traffic.
					if !isSimulationMode(ctx) {
						telemetry.IncrCounterWithLabels(
							[]string{"thornode", "outbound", "insufficient_vault_balance"},
							float32(1),
							[]metrics.Label{
								telemetry.NewLabel("chain", toi.Chain.String()),
								telemetry.NewLabel("asset", toi.Coin.Asset.String()),
								telemetry.NewLabel("reason", "fallback_vault"),
							},
						)
					}
				}
				toi.Coin.Amount = cosmos.ZeroUint()
			}
		} else {
			// Partial outputs exist but there's a remainder that couldn't be allocated.
			// Add the remainder to the smallest output - this will cause that outbound to fail
			// during signing (insufficient vault balance) and be rescheduled through the normal
			// recovery flow until a vault has sufficient balance.
			smallestIdx := 0
			smallestAmount := outputs[0].Coin.Amount
			for i := 1; i < len(outputs); i++ {
				if outputs[i].Coin.Amount.LT(smallestAmount) {
					smallestIdx = i
					smallestAmount = outputs[i].Coin.Amount
				}
			}
			ctx.Logger().Info("adding remainder to smallest output for recovery flow",
				"vault", outputs[smallestIdx].VaultPubKey.String(),
				"asset", toi.Coin.Asset.String(),
				"original_amount", outputs[smallestIdx].Coin.Amount.String(),
				"remainder", toi.Coin.Amount.String())
			outputs[smallestIdx].Coin.Amount = outputs[smallestIdx].Coin.Amount.Add(toi.Coin.Amount)
			tos.emitInsufficientAvailableBalanceSecurityEvent(ctx, outputs[smallestIdx], maxGasCoin)
			// quote endpoints replay this whole path under simulate(); counting
			// those would drown the real signal in API traffic.
			if !isSimulationMode(ctx) {
				telemetry.IncrCounterWithLabels(
					[]string{"thornode", "outbound", "insufficient_vault_balance"},
					float32(1),
					[]metrics.Label{
						telemetry.NewLabel("chain", toi.Chain.String()),
						telemetry.NewLabel("asset", toi.Coin.Asset.String()),
						telemetry.NewLabel("reason", "partial_remainder"),
					},
				)
			}
			toi.Coin.Amount = cosmos.ZeroUint()
		}
	}

	return outputs, toi.Coin.Amount
}

// allocateOutbounds assigns toi across the vaults in order and returns the
// outputs and what is left of toi. When tokenGasReserve is above zero each vault
// keeps tokenGasReserve x MaxGas of the gas asset per token it holds on the
// chain; callers pass it only for gas-asset outbounds.
func allocateOutbounds(transactionFeeAmount cosmos.Uint, maxGasCoin common.Coin, toi TxOutItem, vaults Vaults, isRagnarok bool, tokenGasReserve int64) ([]TxOutItem, TxOutItem) {
	var outputs []TxOutItem
	for _, vault := range vaults {
		// Ensure THORNode are not sending from and to the same address
		fromAddr, err := vault.GetAddress(toi.Chain)
		if err != nil || fromAddr.IsEmpty() || toi.ToAddress.Equals(fromAddr) {
			continue
		}

		vaultCoinAmount := vault.GetCoin(toi.Coin.Asset).Amount
		// if the asset in the vault is not enough to pay for the fee , then skip it
		if vaultCoinAmount.LTE(transactionFeeAmount) {
			continue
		}
		// if the vault doesn't have gas asset in it , or it doesn't have enough to pay for gas
		gasAsset := vault.GetCoin(toi.Chain.GetGasAsset())
		if gasAsset.IsEmpty() || gasAsset.Amount.LT(maxGasCoin.Amount) {
			continue
		}

		// If the outbound Asset is the gas Asset, assigning to the limit would go over the limit,
		// so reduce the available vaultCoinAmount by that MaxGas Amount.
		if toi.Coin.Asset.Equals(maxGasCoin.Asset) && !isRagnarok {
			vaultCoinAmount = common.SafeSub(vaultCoinAmount, maxGasCoin.Amount)
			if vaultCoinAmount.IsZero() {
				continue
			}
		}

		// XRP wallets must keep 1 XRP (the dust threshold) in the wallet
		if toi.Coin.Asset.Equals(common.XRPAsset) {
			vaultCoinAmount = common.SafeSub(vaultCoinAmount, common.XRPChain.DustThreshold())
			if vaultCoinAmount.IsZero() {
				continue
			}
		}

		// SOL Ragnarok sweeps must leave enough balance for the source account to
		// remain rent-exempt. Without this cap, the txout item can drain the vault
		// down to gas-sized dust: signing succeeds, but Solana rejects every
		// broadcast with "insufficient funds for rent" and Ragnarok cannot finish.
		// Reuse the chain dust threshold here because migration already treats it
		// as SOL's account-reserve amount when draining retiring vaults.
		if isRagnarok && toi.Coin.Asset.Equals(common.SOLAsset) {
			vaultCoinAmount = common.SafeSub(vaultCoinAmount, common.SOLChain.DustThreshold())
			if vaultCoinAmount.IsZero() {
				continue
			}
		}

		// Keep enough gas for the vault to send out the tokens it holds on
		// this chain, so a gas-asset outbound cannot strand them.
		if tokenGasReserve > 0 {
			if tokens := nonGasTokenCount(vault, toi.Chain); tokens > 0 {
				reserve := maxGasCoin.Amount.MulUint64(uint64(tokenGasReserve)).MulUint64(tokens)
				vaultCoinAmount = common.SafeSub(vaultCoinAmount, reserve)
				if vaultCoinAmount.IsZero() {
					continue
				}
			}
		}

		toi.VaultPubKey = vault.PubKey
		toi.VaultPubKeyEddsa = txOutVaultPubKeyEddsa(toi.Chain, vault.PubKeyEddsa)
		toi.VaultPubKeyFrost = vault.PubKeyFrost

		if toi.Coin.Amount.LTE(vaultCoinAmount) {
			outputs = append(outputs, toi)
			toi.Coin.Amount = cosmos.ZeroUint()
			break
		} else {
			remainingAmount := common.SafeSub(toi.Coin.Amount, vaultCoinAmount)
			toi.Coin.Amount = common.SafeSub(toi.Coin.Amount, remainingAmount)
			outputs = append(outputs, toi)
			toi.Coin.Amount = remainingAmount
		}
	}
	return outputs, toi
}

// hasUnpayableFragment reports whether any output is too small to survive the
// outbound fee: prepareTxOutItem drops an output with nothing left after the
// fee, and a gas-asset output whose amount after the fee is below the dust
// threshold, after the inbound was already debited. dustThreshold also covers
// an amount after the fee that rounds to zero at the asset's decimals.
func hasUnpayableFragment(outputs []TxOutItem, transactionFeeAmount, dustThreshold cosmos.Uint) bool {
	for _, output := range outputs {
		if isUnpayableFragment(output, transactionFeeAmount, dustThreshold) {
			return true
		}
	}
	return false
}

func isUnpayableFragment(output TxOutItem, transactionFeeAmount, dustThreshold cosmos.Uint) bool {
	if output.Coin.Asset.Equals(output.Chain.GetGasAsset()) {
		// A gas-asset amount after the fee of exactly the dust threshold is also
		// refused, defensively: a memoless EVM payment of exactly DustThreshold
		// has the shape of a cancel or approval (isCancelOrApprovalTx) and is
		// booked as a payment only when it still matches its scheduled item
		// (scheduledDustPayment), so the reserve does not create that shape.
		// The comparison is on the amount before native-decimal rounding.
		return output.Coin.Amount.LTE(transactionFeeAmount.Add(dustThreshold))
	}
	// A token amount after the fee of exactly the rounding dust is one native
	// unit and is paid; less rounds to nothing. With no rounding dust, anything
	// above the fee is paid.
	if dustThreshold.IsZero() {
		return output.Coin.Amount.LTE(transactionFeeAmount)
	}
	return output.Coin.Amount.LT(transactionFeeAmount.Add(dustThreshold))
}

// prepareTxOutItem will do some data validation which include the following
// 1. Make sure it has a legitimate memo
// 2. choose an appropriate vault(s) to send from (active asgard, then retiring asgard)
// 3. deduct transaction fee, keep in mind, only take transaction fee when active nodes are  more then minimumBFT
// return list of outbound transactions
func (tos *TxOutStorage) prepareTxOutItem(ctx cosmos.Context, toi TxOutItem) ([]TxOutItem, sdkmath.Uint, error) {
	var outputs []TxOutItem
	var remaining cosmos.Uint

	// Default the memo to the standard outbound memo
	if toi.Memo == "" {
		toi.Memo = NewOutboundMemo(toi.InHash).String()
	}

	// Ensure the InHash is set
	if toi.InHash.IsEmpty() {
		toi.InHash = common.BlankTxID
	} else {
		// fetch inbound txn memo, and append arbitrary data (if applicable)
		inboundVoter, err := tos.keeper.GetObservedTxInVoter(ctx, toi.InHash)
		if err == nil {
			toi.Memo = appendOutboundMemoData(toi.Chain, toi.Memo, inboundVoter.Tx.Tx.Memo)
		}
	}

	// Apply memoless outbound logic if enabled
	enableMemolessOutbound := tos.keeper.GetConfigInt64(ctx, constants.EnableMemolessOutbound)
	applyMemolessOutboundLogic(tos.keeper.GetVersion(), &toi, enableMemolessOutbound)

	if toi.ToAddress.IsEmpty() {
		return outputs, cosmos.ZeroUint(), fmt.Errorf("empty to address, can't send out")
	}
	if !toi.ToAddress.IsChain(toi.Chain) {
		return outputs, cosmos.ZeroUint(), fmt.Errorf("to address(%s), is not of chain(%s)", toi.ToAddress, toi.Chain)
	}

	// BCH chain will convert legacy address to new format automatically , thus when observe it back can't be associated with the original inbound
	// so here convert the legacy address to new format
	var newBCHAddress common.Address
	var err error
	if toi.Chain.Equals(common.BCHChain) {
		newBCHAddress, err = common.ConvertToNewBCHAddressFormat(toi.ToAddress)
		if err != nil {
			return outputs, cosmos.ZeroUint(), fmt.Errorf("fail to convert BCH address to new format: %w", err)
		}
		if newBCHAddress.IsEmpty() {
			return outputs, cosmos.ZeroUint(), fmt.Errorf("empty to address , can't send out")
		}
		toi.ToAddress = newBCHAddress
	}
	// Normalize before copying the destination into both voter.Actions and the
	// outbound queue so the stored address matches the daemon's observation.
	if toi.Chain.Equals(common.ZECChain) && strings.HasPrefix(toi.ToAddress.String(), "tex") {
		toi.ToAddress, err = common.ConvertToZECTransparentAddress(toi.ToAddress)
		if err != nil {
			return outputs, cosmos.ZeroUint(), fmt.Errorf("fail to normalize ZEC outbound address: %w", err)
		}
	}

	// ensure amount is rounded to appropriate decimals
	pool, err := tos.keeper.GetPool(ctx, toi.Coin.Asset.GetLayer1Asset())
	if err != nil {
		return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get pool for txout manager: %w", err)
	}
	transactionFeeAmount, err := tos.gasManager.GetAssetOutboundFee(ctx, toi.Coin.Asset, false)
	if err != nil {
		return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get outbound fee: %w", err)
	}
	maxGasCoin, gasRate, err := tos.gasManager.GetGasDetails(ctx, toi.Chain)
	if err != nil {
		return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get max gas details: %w", err)
	}

	// Here is the VaultPubKey selection, if not a THORChain-native outbound.
	if toi.Chain.IsTHORChain() {
		outputs = append(outputs, toi)
	} else {
		if !toi.VaultPubKey.IsEmpty() {
			// a vault is already manually selected, blindly go forth with that
			outputs = append(outputs, toi)
		} else {
			// THORNode don't have a vault already selected to send from, discover one.
			// List all pending outbounds for the asset, this will be used
			// to deduct balances of vaults that have outstanding txs assigned
			// With VaultTokenGasReserve on, count every pending outbound on the
			// chain, so the gas check sees gas already committed to queued
			// outbounds of other assets (a token outbound behind queued
			// gas-asset outbounds from the same vault, and the reverse).
			// Ragnarok selects as if the Mimir were off: it zeroes any
			// residual the vaults cannot pay instead of sending it to
			// recovery, so a vault skipped for gas committed elsewhere would
			// lose that part of the payout.
			tokenGasReserve := tos.keeper.GetConfigInt64(ctx, constants.VaultTokenGasReserve)
			if memo, memoErr := ParseMemo(tos.keeper.GetVersion(), toi.GetMemo()); memoErr == nil && memo.IsType(TxRagnarok) {
				tokenGasReserve = 0
			}
			var pendingOutbounds, pendingOfAsset []TxOutItem
			if tokenGasReserve > 0 {
				pendingOutbounds = tos.keeper.GetPendingOutboundsByChain(ctx, toi.Chain)
				// The reserve-free fallback selects as with the Mimir off, so it
				// deducts only the pending outbounds of the asset. They are the
				// ones GetPendingOutbounds returns.
				for _, item := range pendingOutbounds {
					if item.Coin.Asset.Equals(toi.Coin.Asset) {
						pendingOfAsset = append(pendingOfAsset, item)
					}
				}
			} else {
				pendingOutbounds = tos.keeper.GetPendingOutbounds(ctx, toi.Coin.Asset)
			}

			// analyze-ignore(unscaled-config): SortBySecurity takes reference blocks
			refSigningTransactionPeriod := tos.constAccessor.GetInt64Value(constants.SigningTransactionPeriod)

			// ///////////// COLLECT ACTIVE ASGARD VAULTS ///////////////////
			var activeAsgards Vaults
			activeAsgards, err = tos.keeper.GetAsgardVaultsByStatus(ctx, ActiveVault)
			if err != nil {
				return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get active vaults: %w", err)
			}
			// Compromised vaults stay Active on-chain so they can be observed and
			// recovered, but they must not receive newly scheduled outbounds.
			activeAsgards = filterCompromisedVaults(ctx, tos.keeper, activeAsgards)

			// All else being equal, prefer lower-security vaults for outbounds.
			activeAsgards = tos.keeper.SortBySecurity(ctx, activeAsgards, refSigningTransactionPeriod)
			activeAsgards = filterActiveVaultsForOutboundChain(activeAsgards, toi.Chain)

			var fallbackActive Vaults
			if tokenGasReserve > 0 {
				fallbackActive = vaultsNetOfPending(activeAsgards, pendingOfAsset)
			}
			for i := range activeAsgards {
				// having sorted by security, deduct the value of any assigned pending outbounds
				activeAsgards[i].DeductVaultPendingOutbounds(pendingOutbounds)
			}
			// //////////////////////////////////////////////////////////////

			// ///////////// COLLECT RETIRING ASGARD VAULTS /////////////////
			var retiringAsgards Vaults
			retiringAsgards, err = tos.keeper.GetAsgardVaultsByStatus(ctx, RetiringVault)
			if err != nil {
				return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get retiring vaults: %w", err)
			}
			// Retiring vaults are still valid outbound candidates, so apply the same
			// compromised-vault exclusion before they are considered for fallback.
			retiringAsgards = filterCompromisedVaults(ctx, tos.keeper, retiringAsgards)

			// All else being equal, prefer lower-security vaults for outbounds.
			retiringAsgards = tos.keeper.SortBySecurity(ctx, retiringAsgards, refSigningTransactionPeriod)
			retiringAsgards = filterActiveVaultsForOutboundChain(retiringAsgards, toi.Chain)

			var fallbackRetiring Vaults
			if tokenGasReserve > 0 {
				fallbackRetiring = vaultsNetOfPending(retiringAsgards, pendingOfAsset)
			}
			for i := range retiringAsgards {
				// having sorted by security, deduct the value of any assigned pending outbounds
				retiringAsgards[i].DeductVaultPendingOutbounds(pendingOutbounds)
			}
			// //////////////////////////////////////////////////////////////

			// iterate over discovered vaults and find vaults to send funds from

			// All else being equal, choose active Asgards over retiring Asgards.
			vaults := make(Vaults, 0, len(activeAsgards)+len(retiringAsgards))
			vaults = append(vaults, activeAsgards...)
			vaults = append(vaults, retiringAsgards...)
			fallbackVaults := vaults
			if tokenGasReserve > 0 {
				fallbackVaults = make(Vaults, 0, len(fallbackActive)+len(fallbackRetiring))
				fallbackVaults = append(fallbackVaults, fallbackActive...)
				fallbackVaults = append(fallbackVaults, fallbackRetiring...)
			}
			outputs, remaining = tos.discoverOutbounds(ctx, transactionFeeAmount, maxGasCoin, toi, vaults, fallbackVaults, tokenGasReserve, pool.Decimals)

			// Check we found enough funds to satisfy the request, error if we didn't
			if !remaining.IsZero() {
				return nil, cosmos.ZeroUint(), fmt.Errorf("insufficient funds for outbound request: %s %s remaining", toi.ToAddress.String(), remaining.String())
			}
		}
	}

	// get the lending address to avoid deducting the outbound fee
	lendAddr, err := tos.keeper.GetModuleAddress(LendingName)
	if err != nil {
		return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get lending address: %w", err)
	}
	// Here is the deduction from each output of either the MaxGas cost or the full outbound fee, but not both.
	var finalOutput []TxOutItem
	var feeEvents []*EventFee
	finalRuneFee := cosmos.ZeroUint()
	for i := range outputs {
		if outputs[i].MaxGas.IsEmpty() {
			outputs[i].MaxGas = common.Gas{
				maxGasCoin,
			}
			// THOR Chain doesn't need to have max gas
			if outputs[i].MaxGas.IsEmpty() && !outputs[i].Chain.Equals(common.THORChain) {
				return nil, cosmos.ZeroUint(), fmt.Errorf("max gas cannot be empty: %s", outputs[i].MaxGas)
			}

			outputs[i].GasRate = gasRate
		}

		// If the memo is unparsable, or Ragnarok, don't deduct an outbound fee.
		memo, err := ParseMemoWithTHORNames(ctx, tos.keeper, outputs[i].GetMemo())
		feeDeduction := (err == nil && !memo.IsType(TxRagnarok))

		// Every `continue` below abandons this output. Quote endpoints replay this
		// whole path under simulate(), so those are not counted or every API request
		// would report a phantom drop.
		dropped := func(reason string) {
			if isSimulationMode(ctx) {
				return
			}
			telemetry.IncrCounterWithLabels(
				[]string{"thornode", "outbound", "dropped"},
				float32(1),
				[]metrics.Label{
					telemetry.NewLabel("chain", toi.Chain.String()),
					telemetry.NewLabel("asset", outputs[i].Coin.Asset.String()),
					telemetry.NewLabel("reason", reason),
				},
			)
		}

		// THORChain txouts by nature allow fee deduction, but InactiveVault outbounds
		// require either no deduction or gas cost deduction instead.
		if !outputs[i].Chain.IsTHORChain() {
			vault, err := tos.keeper.GetVault(ctx, outputs[i].VaultPubKey)
			if err != nil {
				// An error is assumed for an empty VaultPubKey (THORChain outbound),
				// but here avoided by the earlier conditional.
				ctx.Logger().Error("fail to get vault", "error", err)
			}

			// Whether the vault is truly an InactiveVault or the GetVault could not succeed
			// (InactiveVault is the default VaultStatus, 0),
			// do not try to deduct an outbound fee and instead only try to deduct gas asset MaxGas.
			if vault.Status == InactiveVault {
				feeDeduction = false
			}

			// Keep gas cost (instead of outbound fee) deduction within the not-THORChain conditional
			// to never deduct for THORChain-outbound Ragnarok memos,
			// as these are set by the withdraw handler for BlankTxID actions like POL withdrawals.
			if !feeDeduction && outputs[i].Coin.Asset.IsGasAsset() {
				gasAmt := outputs[i].MaxGas.ToCoins().GetCoin(outputs[i].Coin.Asset).Amount
				outputs[i].Coin.Amount = common.SafeSub(outputs[i].Coin.Amount, gasAmt)
			}
		}

		// Deduct OutboundTransactionFee from TOI and add to Reserve.
		// Migrate transaction coins remain in their pools and their gas costs are covered by the Reserve.
		if feeDeduction && !memo.IsType(TxMigrate) && !toi.ToAddress.Equals(lendAddr) {
			if outputs[i].Coin.Asset.IsRune() {
				runeFee := transactionFeeAmount // Fee is the prescribed RUNE fee
				if runeFee.GT(outputs[i].Coin.Amount) {
					runeFee = outputs[i].Coin.Amount // Fee is the full amount
				}
				finalRuneFee = finalRuneFee.Add(runeFee)
				outputs[i].Coin.Amount = common.SafeSub(outputs[i].Coin.Amount, runeFee)
				fee := common.NewFee(common.Coins{common.NewCoin(outputs[i].Coin.Asset, runeFee)}, cosmos.ZeroUint())
				feeEvents = append(feeEvents, NewEventFee(outputs[i].InHash, fee, cosmos.ZeroUint()))
			} else if !pool.GetPoolUnits().IsZero() { // if pool units is zero, no asset fee is taken
				assetFee := transactionFeeAmount
				if outputs[i].Coin.Amount.LTE(assetFee) {
					assetFee = outputs[i].Coin.Amount // Fee is the full amount
				}

				coinAmountAfterFee := common.SafeSub(outputs[i].Coin.Amount, assetFee) // Calculate amount after fee deduction

				// Check dust threshold BEFORE making any state changes (Finding 1)
				// This prevents pool balance corruption when outputs are dropped
				if toi.Coin.Asset.IsGasAsset() && coinAmountAfterFee.LT(toi.Chain.DustThreshold()) {
					ctx.Logger().
						With("inbound", toi.InHash).
						With("amount", coinAmountAfterFee).
						With("fee", transactionFeeAmount).
						Error("dropping gas asset output below dust threshold")
					dropped("below_dust")
					continue
				}

				// Check for zero coin BEFORE making any state changes (Finding 2)
				// This prevents pool balance corruption and fee event inconsistency
				if coinAmountAfterFee.IsZero() {
					ctx.Logger().Info("tx out item would have zero coin after fee, checking if withdrawal", "tx_out", outputs[i].String())
					// Need to determine whether the outbound is triggered by a withdrawal request
					if !outputs[i].InHash.IsEmpty() && !outputs[i].InHash.Equals(common.BlankTxID) {
						inboundVoter, err := tos.keeper.GetObservedTxInVoter(ctx, outputs[i].InHash)
						if err != nil {
							ctx.Logger().Error("fail to get observed txin voter", "error", err)
							dropped("voter_lookup_failed")
							continue
						}
						if inboundVoter.Tx.IsEmpty() {
							dropped("voter_empty")
							continue
						}
						inboundMemo, err := ParseMemoWithTHORNames(ctx, tos.keeper, inboundVoter.Tx.Tx.Memo)
						if err != nil {
							ctx.Logger().Error("fail to parse inbound transaction memo", "error", err)
							dropped("memo_parse_failed")
							continue
						}
						if inboundMemo.IsType(TxWithdraw) {
							return nil, cosmos.ZeroUint(), errors.New("tx out item has zero coin")
						}
					}
					dropped("zero_coin_after_fee")
					continue
				}

				// Now safe to deduct fee since we've confirmed the output won't be dropped
				outputs[i].Coin.Amount = coinAmountAfterFee

				if outputs[i].Coin.Asset.IsSyntheticAsset() || outputs[i].Coin.Asset.IsDerivedAsset() {
					// burn the native asset which used to pay for fee, that's only required when sending Synthetic/Derived assets from asgard
					// (not for instance applicable for Trade/Secured Assets which are not (1-to-1) Cosmos-SDK coins transferred from the Pool Module)
					// Only burn if assetFee > 0 (synths have zero fee, so skip for them)
					if outputs[i].GetModuleName() == AsgardName && !assetFee.IsZero() {
						// Finding 4: Return errors from synth/derived fee burning to prevent supply accounting errors
						if err := tos.keeper.SendFromModuleToModule(ctx,
							AsgardName,
							ModuleName,
							common.NewCoins(common.NewCoin(outputs[i].Coin.Asset, assetFee))); err != nil {
							return nil, cosmos.ZeroUint(), fmt.Errorf("fail to move native asset fee from asgard to Module: %w", err)
						}
						if err := tos.keeper.BurnFromModule(ctx, ModuleName, common.NewCoin(outputs[i].Coin.Asset, assetFee)); err != nil {
							return nil, cosmos.ZeroUint(), fmt.Errorf("fail to burn native asset: %w", err)
						}
						burnEvt := NewEventMintBurn(BurnSupplyType, outputs[i].Coin.Asset.Native(), assetFee, "burn_native_fee")
						if err := tos.eventMgr.EmitEvent(ctx, burnEvt); err != nil {
							ctx.Logger().Error("fail to emit burn event", "error", err)
						}
					}
				}

				poolDeduct := pool.RuneDisbursementForAssetAdd(assetFee)
				if poolDeduct.GT(pool.BalanceRune) {
					poolDeduct = pool.BalanceRune
				}
				finalRuneFee = finalRuneFee.Add(poolDeduct)
				if !outputs[i].Coin.Asset.IsSyntheticAsset() {
					pool.BalanceAsset = pool.BalanceAsset.Add(assetFee) // Add Asset fee to Pool
				}
				pool.BalanceRune = common.SafeSub(pool.BalanceRune, poolDeduct) // Deduct Rune from Pool
				fee := common.NewFee(common.Coins{common.NewCoin(outputs[i].Coin.Asset, assetFee)}, poolDeduct)
				feeEvents = append(feeEvents, NewEventFee(outputs[i].InHash, fee, cosmos.ZeroUint()))
			}
		}
		// After applying all fees, check if the coin is still empty
		// (this can happen for RUNE outputs where the fee equals the amount)
		if outputs[i].Coin.IsEmpty() {
			ctx.Logger().Info("tx out item has zero coin", "tx_out", outputs[i].String())

			// Need to determinate whether the outbound is triggered by a withdrawal request
			// if the outbound is trigger by withdrawal request, and emit asset is not enough to pay for the fee
			// this need to return with an error , thus handler_withdraw can restore LP's LPUnits
			// and also the fee event will not be emitted
			if !outputs[i].InHash.IsEmpty() && !outputs[i].InHash.Equals(common.BlankTxID) {
				inboundVoter, err := tos.keeper.GetObservedTxInVoter(ctx, outputs[i].InHash)
				if err != nil {
					ctx.Logger().Error("fail to get observed txin voter", "error", err)
					dropped("voter_lookup_failed")
					continue
				}
				if inboundVoter.Tx.IsEmpty() {
					dropped("voter_empty")
					continue
				}
				inboundMemo, err := ParseMemoWithTHORNames(ctx, tos.keeper, inboundVoter.Tx.Tx.Memo)
				if err != nil {
					ctx.Logger().Error("fail to parse inbound transaction memo", "error", err)
					dropped("memo_parse_failed")
					continue
				}
				if inboundMemo.IsType(TxWithdraw) {
					return nil, cosmos.ZeroUint(), errors.New("tx out item has zero coin")
				}
			}
			dropped("zero_coin")
			continue
		}

		// If the outbound coin is synthetic, respecting decimals is unnecessary
		// and leaves unburnt synths in the Pool Module
		if !outputs[i].Coin.Asset.IsSyntheticAsset() {
			// sanity check: ensure outbound amount respect asset decimals
			outputs[i].Coin.Amount = cosmos.RoundToDecimal(outputs[i].Coin.Amount, pool.Decimals)
		}

		if !outputs[i].InHash.Equals(common.BlankTxID) {
			// increment out number of out tx for this in tx
			voter, err := tos.keeper.GetObservedTxInVoter(ctx, outputs[i].InHash)
			if err != nil {
				return nil, cosmos.ZeroUint(), fmt.Errorf("fail to get observed tx voter: %w", err)
			}
			voter.FinalisedHeight = ctx.BlockHeight()
			voter.Actions = append(voter.Actions, outputs[i])
			tos.keeper.SetObservedTxInVoter(ctx, voter)
		}

		finalOutput = append(finalOutput, outputs[i])
	}

	if !pool.IsEmpty() {
		if err := tos.keeper.SetPool(ctx, pool); err != nil { // Set Pool
			return nil, cosmos.ZeroUint(), fmt.Errorf("fail to save pool: %w", err)
		}
	}
	for _, feeEvent := range feeEvents {
		if err := tos.eventMgr.EmitFeeEvent(ctx, feeEvent); err != nil {
			ctx.Logger().Error("fail to emit fee event", "error", err)
		}
	}
	if !finalRuneFee.IsZero() {
		if toi.Coin.IsRune() {
			// If the source module is the Reserve, leave the fee in the Reserve without a transfer.
			if toi.ModuleName != ReserveName {
				sourceModule := toi.GetModuleName() // Ensure that non-"".
				coin := common.NewCoin(common.RuneAsset(), finalRuneFee)
				// Finding 3: Return error instead of just logging to prevent fund accounting mismatch
				// If this transfer fails, the fee has been deducted from the outbound but Reserve never receives it
				if err := tos.keeper.SendFromModuleToModule(ctx, sourceModule, ReserveName, common.NewCoins(coin)); err != nil {
					return nil, cosmos.ZeroUint(), fmt.Errorf("fail to send fee to reserve: %w", err)
				}
			}
		} else {
			// GetModuleName() to ensure that non-"" (AsgardName).
			sourceModule := toi.GetModuleName()

			// Layer 1 or Synth Asset is implicitly swapped in a pool
			// whether in vault or burnt from another network module,
			// but Derived Asset has no outbound fee taken
			// so that the emitted amount passed to the loan handler
			// and the amount transferred to the Lending module are the same.
			// (If a fee were taken, then being for a Derived Asset pool
			//  it would contribute to Lending breathing room
			//  rather than affecting Pool Module RUNE.)
			//
			// If the source module is the Reserve, leave the fee in the Reserve without a transfer.
			if !toi.Coin.Asset.IsDerivedAsset() && sourceModule != ReserveName {
				coin := common.NewCoin(common.RuneAsset(), finalRuneFee)
				// Finding 3: Return error instead of just logging to prevent fund accounting mismatch
				// If this transfer fails, the fee has been deducted from pool balances but Reserve never receives it
				if err := tos.keeper.SendFromModuleToModule(ctx, sourceModule, ReserveName, common.NewCoins(coin)); err != nil {
					return nil, cosmos.ZeroUint(), fmt.Errorf("fail to send fee to reserve: %w", err)
				}
			}
		}
	}

	return finalOutput, finalRuneFee, nil
}

// appendOutboundMemoData budgets only optional passthrough data. In particular,
// an OUT memo containing a Solana signature already exceeds one OP_RETURN.
// Chains supporting extended outbound data use existing continuation outputs,
// leaving room for the recipient and change within the scanner's output limit.
func appendOutboundMemoData(chain common.Chain, memo, inboundMemo string) string {
	_, data, found := strings.Cut(inboundMemo, "|")
	if !found {
		return memo
	}
	limit := chain.MaxOutboundMemoLength()
	if chain.IsUTXO() {
		// UTXO memo decoding accepts printable ASCII only. Trim optional data
		// at the first unsupported byte instead of making the entire outbound
		// unobservable (including NUL, which denotes continuation padding).
		// '^' is the continuation marker: Bifrost removes the first caret of an
		// extended memo, so a literal one would be observed as a different memo.
		for i := 0; i < len(data); i++ {
			if data[i] < 0x20 || data[i] > 0x7e || data[i] == '^' {
				data = data[:i]
				break
			}
		}
	} else if chain.Equals(common.DCRChain) {
		// Decred OP_RETURN memo decoding accepts printable ASCII only (0x20..0x7e).
		// Trim optional data at the first unsupported byte so outbounds remain
		// observable. Decred fits memos in a single OP_RETURN without '^'
		// continuation markers, so literal '^' is preserved.
		for i := 0; i < len(data); i++ {
			if data[i] < 0x20 || data[i] > 0x7e {
				data = data[:i]
				break
			}
		}
	}
	remaining := limit - len(memo) - 1 // the separating '|'
	if remaining < 0 {
		return memo
	}
	if len(data) > remaining {
		// Do not split a UTF-8 rune in a protobuf string.
		for remaining > 0 && !utf8.RuneStart(data[remaining]) {
			remaining--
		}
		data = data[:remaining]
	}
	return memo + "|" + data
}

func (tos *TxOutStorage) addToBlockOut(ctx cosmos.Context, mgr Manager, item TxOutItem, outboundHeight int64) error {
	// if we're sending native assets, transfer them now and return
	if item.Chain.IsTHORChain() {
		return tos.nativeTxOut(ctx, mgr, item)
	}

	// The outbound queue should never receive an item with a nil pointer field.
	if item.AggregatorTargetLimit == nil {
		aggregatorTargetLimit := cosmos.ZeroUint()
		item.AggregatorTargetLimit = &aggregatorTargetLimit
	}
	if item.CloutSpent == nil {
		cloutSpent := cosmos.ZeroUint()
		item.CloutSpent = &cloutSpent
	}

	vault, err := tos.keeper.GetVault(ctx, item.VaultPubKey)
	if err != nil {
		ctx.Logger().Error("fail to get vault", "error", err)
	}
	memo, _ := ParseMemo(mgr.GetVersion(), item.GetMemo()) // ignore err
	labels := []metrics.Label{
		telemetry.NewLabel("vault_type", vault.Type.String()),
		telemetry.NewLabel("pubkey", item.VaultPubKey.String()),
		telemetry.NewLabel("memo_type", memo.GetType().String()),
	}
	telemetry.SetGaugeWithLabels([]string{"thornode", "vault", "out_txn"}, float32(1), labels)
	if err := tos.eventMgr.EmitEvent(ctx, NewEventScheduledOutbound(item)); err != nil {
		ctx.Logger().Error("fail to emit scheduled outbound event", "error", err)
	}

	if err := tos.keeper.AppendTxOut(ctx, outboundHeight, item); err != nil {
		return err
	}
	// the gauge above is pinned at 1 and carries no rate; a counter here gives
	// outbounds-scheduled-per-chain, whose drop to zero on one chain while inbounds
	// continue is the wedged-outbound-path detector. Emitted only after AppendTxOut
	// succeeds so a failed append is not counted as scheduled (a later failure in the
	// enclosing CacheContext still cannot roll it back - counters are process-local).
	// Quote endpoints replay this path under simulate(), so exclude them or API
	// traffic hides the wedge.
	if !isSimulationMode(ctx) {
		telemetry.IncrCounterWithLabels(
			[]string{"thornode", "outbound", "scheduled"},
			float32(1),
			[]metrics.Label{
				telemetry.NewLabel("chain", item.Chain.String()),
				telemetry.NewLabel("memo_type", memo.GetType().String()),
				telemetry.NewLabel("vault_type", vault.Type.String()),
			},
		)
	}
	return nil
}

func (tos *TxOutStorage) calcClout(ctx cosmos.Context, runeValue cosmos.Uint, toi TxOutItem) (cosmos.Uint, cosmos.Uint) {
	// disable swapper clout for dex agg txs
	if txOutHasAggregator(toi) {
		return runeValue, cosmos.ZeroUint()
	}

	cloutOut, err := tos.keeper.GetSwapperClout(ctx, toi.ToAddress)
	if err != nil {
		ctx.Logger().Error("fail to get swapper clout destination address", "error", err)
	}
	voter, err := tos.keeper.GetObservedTxInVoter(ctx, toi.InHash)
	if err != nil {
		ctx.Logger().Error("fail to get txin for clout calculation", "error", err)
	}
	cloutIn, err := tos.keeper.GetSwapperClout(ctx, voter.Tx.Tx.FromAddress)
	if err != nil {
		ctx.Logger().Error("fail to get swapper clout destination address", "error", err)
	}

	swapperCloutReset := tos.keeper.GetConfigInt64Ref(ctx, constants.CloutReset)
	swapperCloutLimit := tos.keeper.GetConfigInt64(ctx, constants.CloutLimit)

	// if last clout spend was over an hour ago (wall-clock), restore clout
	// available to 100%
	restoreClout(ctx, tos.keeper, &cloutOut, swapperCloutReset)
	restoreClout(ctx, tos.keeper, &cloutIn, swapperCloutReset)

	clout1, clout2, newValue := tos.splitClout(
		ctx,
		cosmos.SafeUintFromInt64(swapperCloutLimit),
		cloutIn.Available(),
		cloutOut.Available(),
		runeValue,
	)

	// sanity check, newValue + clout1 + clout2 should equal runeValue
	if !newValue.Add(clout1).Add(clout2).Equal(runeValue) {
		return runeValue, cosmos.ZeroUint()
	}

	if !clout1.IsZero() {
		cloutIn.Spent = cloutIn.Spent.Add(clout1)
		cloutIn.LastSpentHeight = ctx.BlockHeight()
		if err := tos.keeper.SetSwapperClout(ctx, cloutIn); err != nil {
			ctx.Logger().Error("fail to save swapper clout", "error", err)
		}
	}

	if !clout2.IsZero() {
		if cloutIn.Address.Equals(cloutOut.Address) {
			// cloutOut is about to overwrite cloutIn, so reincrement with clout1.
			cloutOut.Spent = cloutOut.Spent.Add(clout1)
		}
		cloutOut.Spent = cloutOut.Spent.Add(clout2)
		cloutOut.LastSpentHeight = ctx.BlockHeight()
		if err := tos.keeper.SetSwapperClout(ctx, cloutOut); err != nil {
			ctx.Logger().Error("fail to save swapper clout", "error", err)
		}
	}

	return newValue, clout1.Add(clout2)
}

// splitClout tries to split runeValue into two Uints, ensuring that it doesn't exceed the given clout1 and clout2.
func (tos *TxOutStorage) splitClout(ctx cosmos.Context, swapperCloutLimit, clout1, clout2, runeValue cosmos.Uint) (cosmos.Uint, cosmos.Uint, cosmos.Uint) {
	if clout1.Add(clout2).GT(swapperCloutLimit) {
		halfLimit := swapperCloutLimit.QuoUint64(2)
		switch {
		case clout1.GT(halfLimit) && clout2.GT(halfLimit):
			clout1 = halfLimit
			clout2 = halfLimit
		case clout1.GT(clout2):
			clout1 = common.SafeSub(swapperCloutLimit, clout2)
		case clout2.GT(clout1):
			clout2 = common.SafeSub(swapperCloutLimit, clout1)
		}
	}

	// sanity check - ensure total available clout does not exceed our limit
	if clout1.Add(clout2).GT(swapperCloutLimit) {
		ctx.Logger().Error("dev error: clout1 + clout2 cannot exceed clout limit", "clout1", clout1, "clout2", clout2, "clout limit", swapperCloutLimit)
		return cosmos.ZeroUint(), cosmos.ZeroUint(), runeValue
	}

	totalClout := clout1.Add(clout2)
	if totalClout.IsZero() {
		return cosmos.ZeroUint(), cosmos.ZeroUint(), runeValue
	}

	appliedClout := cosmos.MinUint(totalClout, runeValue)
	amountFromClout1 := appliedClout.Mul(clout1).Quo(totalClout)
	amountFromClout2 := appliedClout.Sub(amountFromClout1)

	return amountFromClout1, amountFromClout2, common.SafeSub(runeValue, amountFromClout1.Add(amountFromClout2))
}

func (tos *TxOutStorage) CalcTxOutHeight(ctx cosmos.Context, version semver.Version, toi TxOutItem) (int64, cosmos.Uint, error) {
	// non-outbound transactions are skipped. This is so this code does not
	// affect internal transactions (ie consolidation and migrate txs)
	memo, _ := ParseMemo(version, toi.GetMemo()) // ignore err
	if !memo.IsType(TxRefund) && !memo.IsType(TxOutbound) {
		return ctx.BlockHeight(), cosmos.ZeroUint(), nil
	}

	// The delay is computed in reference blocks and converted once: scaling the
	// threshold and rate first would scale the backlog's rate reduction by the
	// square of the block time ratio. The scaled threshold is only the
	// per-block capacity below.
	minTxOutVolumeThresholdRef := tos.keeper.GetConfigInt64Ref(ctx, constants.MinTxOutVolumeThreshold)
	minTxOutVolumeThreshold := tos.keeper.ScaleConfigInt64(ctx, constants.MinTxOutVolumeThreshold, minTxOutVolumeThresholdRef)
	txOutDelayRateRef := tos.keeper.GetConfigInt64Ref(ctx, constants.TxOutDelayRate)
	txOutDelayMaxRef := tos.keeper.GetConfigInt64Ref(ctx, constants.TxOutDelayMax)
	txOutDelayMax := tos.keeper.ScaleConfigInt64(ctx, constants.TxOutDelayMax, txOutDelayMaxRef)
	maxTxOutOffsetRef := tos.keeper.GetConfigInt64Ref(ctx, constants.MaxTxOutOffset)

	// only delay if volume threshold and delay rate are positive
	if minTxOutVolumeThresholdRef <= 0 || txOutDelayRateRef <= 0 || maxTxOutOffsetRef <= 0 {
		return ctx.BlockHeight(), cosmos.ZeroUint(), nil
	}

	// convert to big ints for safer math
	minVolumeThresholdRef := cosmos.NewUint(uint64(minTxOutVolumeThresholdRef))
	minVolumeThreshold := cosmos.NewUint(uint64(max(minTxOutVolumeThreshold, 0)))
	delayRate := cosmos.NewUint(uint64(txOutDelayRateRef))
	maxOffsetRef := cosmos.NewUint(uint64(maxTxOutOffsetRef))

	// get txout item value in rune
	runeValue, _ := tos.keeper.GetTOIsValue(ctx, toi)

	// reduce rune value based on clout
	runeValue, cloutApplied := tos.calcClout(ctx, runeValue, toi)
	// if clout was large enough to cover the outbound value, no delay applied
	if runeValue.IsZero() {
		return ctx.BlockHeight(), cloutApplied, nil
	}

	// sum value of scheduled txns (including this one), including those an
	// earlier, faster block time scheduled further ahead than the current window
	sumValue := runeValue
	cloutValue := cosmos.ZeroUint()
	scanEnd := tos.keeper.RefWindowEnd(ctx, txOutDelayMaxRef)
	offsetEnd := tos.keeper.RefWindowEnd(ctx, maxTxOutOffsetRef)
	for height := ctx.BlockHeight() + 1; height <= scanEnd; height++ {
		value, clout, err := tos.keeper.GetTxOutValue(ctx, height)
		if err != nil {
			ctx.Logger().Error("fail to get tx out array from key value store", "error", err)
			continue
		}
		if height > offsetEnd && value.IsZero() {
			// we've hit our max offset, and an empty block, we can assume the
			// rest will be empty as well
			break
		}
		sumValue = sumValue.Add(value)
		cloutValue = cloutValue.Add(clout)
	}

	// reduce delay rate relative to the total scheduled value. In high volume
	// scenarios, this causes the network to send outbound transactions slower,
	// giving the community & NOs time to analyze and react. In an attack
	// scenario, the attacker is likely going to move as much value as possible
	// (as we've seen in the past). The act of doing this will slow down their
	// own transaction(s), reducing the attack's effectiveness.
	// The common.One is because delayRate, sumValue, and minVolumeThreshold
	// all have the same number of decimals (which cancel otherwise).
	rateReduction := cosmos.NewUint(common.One).Mul(common.SafeSub(sumValue, cloutValue)).Quo(minVolumeThresholdRef)
	if rateReduction.GTE(delayRate) {
		delayRate = cosmos.NewUint(1)
	} else {
		delayRate = delayRate.Sub(rateReduction)
	}

	// calculate the minimum number of blocks in the future the txn has to be.
	// min shouldn't be anything longer than the max txout offset
	minRefBlocks := runeValue.Quo(delayRate)
	if minRefBlocks.GT(maxOffsetRef) {
		minRefBlocks = maxOffsetRef
	}
	targetBlock := ctx.BlockHeight() + tos.keeper.RefBlocks(ctx, int64(minRefBlocks.Uint64()))

	// find targetBlock that has space for new txout item.
	count := int64(0)
	for count < txOutDelayMax { // max set 1 day into the future
		txOutValue, _, err := tos.keeper.GetTxOutValue(ctx, targetBlock)
		if err != nil {
			ctx.Logger().Error("fail to get txOutValue for block height", "error", err)
			break
		}
		if txOutValue.IsZero() {
			// the txout has no outbound txns, let's use this one
			break
		}
		if txOutValue.Add(runeValue).LTE(minVolumeThreshold) {
			// the txout + this txout item has enough space to fit, lets use this one
			break
		}
		targetBlock++
		count++
	}

	return targetBlock, cloutApplied, nil
}

func (tos *TxOutStorage) nativeTxOut(ctx cosmos.Context, mgr Manager, toi TxOutItem) error {
	addr, err := toi.ToAddress.AccAddress()
	if err != nil {
		return err
	}

	toi.ModuleName = toi.GetModuleName() // Ensure that non-"".

	// mint if we're sending from THORChain module
	if toi.ModuleName == ModuleName {
		if err = tos.keeper.MintToModule(ctx, toi.ModuleName, toi.Coin); err != nil {
			return fmt.Errorf("fail to mint coins during txout: %w", err)
		}
		mintEvt := NewEventMintBurn(MintSupplyType, toi.Coin.Asset.Native(), toi.Coin.Amount, "native_tx_out")
		if err = tos.eventMgr.EmitEvent(ctx, mintEvt); err != nil {
			ctx.Logger().Error("fail to emit mint event", "error", err)
		}
	}

	polAddress, err := tos.keeper.GetModuleAddress(ReserveName)
	if err != nil {
		ctx.Logger().Error("fail to get from address", "err", err)
		return err
	}

	affColAddress, err := tos.keeper.GetModuleAddress(AffiliateCollectorName)
	if err != nil {
		ctx.Logger().Error("fail to get from address", "err", err)
		return err
	}

	claimingAddress, err := tos.keeper.GetModuleAddress(TCYClaimingName)
	if err != nil {
		ctx.Logger().Error("fail to get from address", "err", err)
		return err
	}

	// pol_reserve is a blocked bank recipient; POL Reserve drain withdrawals reach it module to module
	polReserveAddress, err := tos.keeper.GetModuleAddress(POLReserveName)
	if err != nil {
		ctx.Logger().Error("fail to get from address", "err", err)
		return err
	}

	// send funds to/from modules
	var sdkErr error

	switch {
	case toi.Coin.Asset.IsTradeAsset():
		// Even if trade accounts are not enabled, outbounds (as for streaming swap refunds) should complete.
		_, err = mgr.TradeAccountManager().Deposit(ctx, toi.Coin.Asset, toi.Coin.Amount, addr, common.NoAddress, toi.InHash)
		if err != nil {
			return ErrInternal(err, "fail to deposit to trade account")
		}
	case toi.Coin.Asset.IsSecuredAsset():
		// Even if secured assets are halted, outbounds (as for streaming swap refunds) should complete.
		_, err = mgr.SecuredAssetManager().Deposit(ctx, toi.Coin.Asset.GetLayer1Asset(), toi.Coin.Amount, addr, common.NoAddress, toi.InHash)
		if err != nil {
			return ErrInternal(err, "fail to deposit secured asset")
		}
	case polAddress.Equals(toi.ToAddress):
		sdkErr = tos.keeper.SendFromModuleToModule(ctx, toi.ModuleName, ReserveName, common.NewCoins(toi.Coin))
	case affColAddress.Equals(toi.ToAddress):
		sdkErr = tos.keeper.SendFromModuleToModule(ctx, toi.ModuleName, AffiliateCollectorName, common.NewCoins(toi.Coin))
	case claimingAddress.Equals(toi.ToAddress):
		sdkErr = tos.keeper.SendFromModuleToModule(ctx, toi.ModuleName, TCYClaimingName, common.NewCoins(toi.Coin))
	case polReserveAddress.Equals(toi.ToAddress):
		sdkErr = tos.keeper.SendFromModuleToModule(ctx, toi.ModuleName, POLReserveName, common.NewCoins(toi.Coin))
	default:
		sdkErr = tos.keeper.SendFromModuleToAccount(ctx, toi.ModuleName, addr, common.NewCoins(toi.Coin))
	}

	if sdkErr != nil {
		return sdkErr
	}

	from, err := tos.keeper.GetModuleAddress(toi.ModuleName)
	if err != nil {
		ctx.Logger().Error("fail to get from address", "err", err)
		return err
	}
	outboundTxFee := tos.keeper.GetOutboundTxFee(ctx)

	tx := common.NewTx(
		common.BlankTxID,
		from,
		toi.ToAddress,
		common.Coins{toi.Coin},
		common.Gas{common.NewCoin(common.RuneAsset(), outboundTxFee)},
		toi.GetMemo(),
	)

	active, err := tos.keeper.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		ctx.Logger().Error("fail to get active vaults", "err", err)
		return err
	}
	if len(active) == 0 {
		err = fmt.Errorf("dev error: no pubkey for native txn")
		ctx.Logger().Error(
			"native txout missing active asgard vault",
			"err", err,
			"module", toi.ModuleName,
			"to", toi.ToAddress.String(),
			"memo", toi.GetMemo(),
		)
		return err
	}
	// analyze-ignore(unscaled-config): SortBySecurity takes reference blocks
	refSigningTransactionPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	activeVault, err := selectActiveVaultForChain(ctx, tos.keeper, active, common.THORChain, refSigningTransactionPeriod)
	if err != nil {
		ctx.Logger().Error("fail to select active vault for native txn", "err", err)
		return err
	}
	observedPubKey := activeVault.PubKey

	observedTx := ObservedTx{
		ObservedPubKey: observedPubKey,
		BlockHeight:    ctx.BlockHeight(),
		Tx:             tx,
		FinaliseHeight: ctx.BlockHeight(),
	}
	m, err := processOneTxIn(ctx, tos.keeper, observedTx, tos.keeper.GetModuleAccAddress(AsgardName))
	if err != nil {
		ctx.Logger().Error("fail to process txOut", "error", err, "tx", tx.String())
		return err
	}

	handler := NewInternalHandler(mgr)

	_, err = handler(ctx, m)
	if err != nil {
		ctx.Logger().Error("TxOut Handler failed:", "error", err)
		return err
	}

	return nil
}
