package keeperv1

import (
	"fmt"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
)

func (k KVStore) IsTradingHalt(ctx cosmos.Context, msg cosmos.Msg) bool {
	// consider halted if ragnarok in progress for either asset or chain gas asset
	// gather source and target assets
	checkAssets := []common.Asset{}
	switch m := msg.(type) {
	case *MsgSwap:
		if len(m.Tx.Coins) == 0 {
			return k.IsGlobalTradingHalted(ctx)
		}
		// regardless ragnarok, synth to equivalent layer1 asset is allowed
		source := m.Tx.Coins[0].Asset
		if !(source.IsSyntheticAsset() && m.TargetAsset.Equals(source.GetLayer1Asset())) {
			checkAssets = []common.Asset{m.Tx.Coins[0].Asset, m.TargetAsset}
		}

	case *MsgAddLiquidity:
		checkAssets = []common.Asset{m.Asset}
	}

	if k.IsRagnarok(ctx, checkAssets) {
		return true
	}

	switch m := msg.(type) {
	case *MsgSwap:
		source := common.EmptyChain
		sourceAsset := common.EmptyAsset
		if len(m.Tx.Coins) > 0 {
			sourceAsset = m.Tx.Coins[0].Asset
			source = m.Tx.Coins[0].Asset.GetLayer1Asset().Chain
		}
		target := m.TargetAsset.GetLayer1Asset().Chain

		if sourceAsset.IsTCY() {
			return k.IsTCYTradingHalted(ctx) || k.IsChainTradingHalted(ctx, target)
		} else if m.TargetAsset.IsTCY() {
			return k.IsTCYTradingHalted(ctx) || k.IsChainTradingHalted(ctx, source)
		}

		return k.IsChainTradingHalted(ctx, source) || k.IsChainTradingHalted(ctx, target) || k.IsGlobalTradingHalted(ctx)
	case *MsgAddLiquidity:
		if m.Asset.IsTCY() {
			return k.IsTCYTradingHalted(ctx)
		}
		return k.IsChainTradingHalted(ctx, m.Asset.Chain) || k.IsGlobalTradingHalted(ctx)
	default:
		return k.IsGlobalTradingHalted(ctx)
	}
}

// IsNewSwapHalted reports whether a new swap from source to target must be
// refused at ingress because HaltNewSwaps (global) or Halt<Chain>NewSwaps is in
// effect for the source or target layer1 chain. Unlike IsTradingHalt, the swap
// queues do not consult it: swaps already queued (market, streaming and limit)
// keep executing, so the queue drains while no new swaps are accepted.
func (k KVStore) IsNewSwapHalted(ctx cosmos.Context, source, target common.Asset) bool {
	if k.isHeightMimirActive(ctx, constants.MimirKeyHaltNewSwapsGlobal) {
		return true
	}
	return k.isChainNewSwapKeyActive(ctx, source.GetLayer1Asset().Chain) ||
		k.isChainNewSwapKeyActive(ctx, target.GetLayer1Asset().Chain)
}

// IsChainNewSwapHalted reports whether new swaps to or from the chain are
// refused at ingress: HaltNewSwaps (global) or Halt<Chain>NewSwaps.
func (k KVStore) IsChainNewSwapHalted(ctx cosmos.Context, chain common.Chain) bool {
	return k.isHeightMimirActive(ctx, constants.MimirKeyHaltNewSwapsGlobal) ||
		k.isChainNewSwapKeyActive(ctx, chain)
}

// isChainNewSwapKeyActive reports whether Halt<Chain>NewSwaps is in effect for
// an external chain. THORChain has no per-chain key: native assets are paused
// only by the global key.
func (k KVStore) isChainNewSwapKeyActive(ctx cosmos.Context, chain common.Chain) bool {
	if chain.IsEmpty() || chain.IsTHORChain() {
		return false
	}
	return k.isHeightMimirActive(ctx, fmt.Sprintf(constants.MimirTemplateHaltNewSwaps, chain))
}

// isHeightMimirActive reports whether a height-valued halt mimir is in effect:
// set to a positive height at or below the current block.
func (k KVStore) isHeightMimirActive(ctx cosmos.Context, key string) bool {
	v, err := k.GetMimir(ctx, key)
	return err == nil && v > 0 && v <= ctx.BlockHeight()
}

func (k KVStore) IsGlobalTradingHalted(ctx cosmos.Context) bool {
	if k.RagnarokInProgress(ctx) {
		return true
	}
	haltTrading, err := k.GetMimir(ctx, constants.MimirKeyHaltTradingGlobal)
	if err == nil && haltTrading > 0 && haltTrading <= ctx.BlockHeight() {
		return true
	}
	return false
}

func (k KVStore) IsChainTradingHalted(ctx cosmos.Context, chain common.Chain) bool {
	mimirKey := fmt.Sprintf(constants.MimirTemplateHaltTrading, chain)
	haltChainTrading, err := k.GetMimir(ctx, mimirKey)
	if err == nil && (haltChainTrading > 0 && haltChainTrading <= ctx.BlockHeight()) {
		ctx.Logger().Debug("trading is halt", "chain", chain)
		return true
	}
	// further to check whether the chain is halted
	return k.IsChainHalted(ctx, chain)
}

func (k KVStore) IsChainHalted(ctx cosmos.Context, chain common.Chain) bool {
	haltChain, err := k.GetMimir(ctx, "HaltChainGlobal")
	if err == nil && (haltChain > 0 && haltChain <= ctx.BlockHeight()) {
		ctx.Logger().Debug("global is halt")
		return true
	}

	pauseChain, err := k.GetMimir(ctx, "NodePauseChainGlobal")
	if err == nil && pauseChain >= ctx.BlockHeight() {
		ctx.Logger().Debug("node global is pause")
		return true
	}

	haltMimirKey := fmt.Sprintf("Halt%sChain", chain)
	haltChain, err = k.GetMimir(ctx, haltMimirKey)
	if err == nil && (haltChain > 0 && haltChain <= ctx.BlockHeight()) {
		ctx.Logger().Debug("chain is halt via admin or double-spend check", "chain", chain)
		return true
	}

	solvencyHaltMimirKey := fmt.Sprintf("SolvencyHalt%sChain", chain)
	haltChain, err = k.GetMimir(ctx, solvencyHaltMimirKey)
	if err == nil && (haltChain > 0 && haltChain <= ctx.BlockHeight()) {
		ctx.Logger().Debug("chain is halt via solvency check", "chain", chain)
		return true
	}
	return false
}

// TODO: This is key is named `Pause` yet behaves like a `Halt`
// (halt from a height rather than pause until a height).
func (k KVStore) IsLPPaused(ctx cosmos.Context, chain common.Chain) bool {
	// check if global LP is paused
	pauseLPGlobal, err := k.GetMimir(ctx, "PauseLP")
	if err == nil && pauseLPGlobal > 0 && pauseLPGlobal <= ctx.BlockHeight() {
		return true
	}

	pauseLP, err := k.GetMimir(ctx, fmt.Sprintf("PauseLP%s", chain))
	if err == nil && pauseLP > 0 && pauseLP <= ctx.BlockHeight() {
		ctx.Logger().Debug("chain has paused LP actions", "chain", chain)
		return true
	}
	return false
}

func (k KVStore) IsPoolDepositPaused(ctx cosmos.Context, asset common.Asset) bool {
	// check if deposits into pool are paused
	v, err := k.GetMimirWithRef(ctx, constants.MimirTemplatePauseLPDeposit, asset.MimirString())
	if err == nil && v > 0 {
		return true
	}
	return false
}

func (k KVStore) IsTCYTradingHalted(ctx cosmos.Context) bool {
	haltTCYTrading, err := k.GetMimir(ctx, "HaltTCYTrading")
	if err == nil && (haltTCYTrading > 0 && haltTCYTrading <= ctx.BlockHeight()) {
		ctx.Logger().Debug("TCY trading is halt")
		return true
	}

	return k.IsGlobalTradingHalted(ctx) || k.IsChainHalted(ctx, common.THORChain)
}
