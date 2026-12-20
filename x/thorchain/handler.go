package thorchain

import (
	"fmt"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/common/tokenlist"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// MsgHandler is an interface expect all handler to implement
type MsgHandler interface {
	Run(ctx cosmos.Context, msg cosmos.Msg) (*cosmos.Result, error)
}

// SwapHandlerWithEmit is a specialized interface for handlers that need to return emit values
type SwapHandlerWithEmit interface {
	RunWithEmit(ctx cosmos.Context, msg cosmos.Msg) (*cosmos.Result, cosmos.Uint, error)
}

// NewInternalHandler returns a handler for "thorchain" internal type messages.
func NewInternalHandler(mgr Manager) cosmos.Handler {
	return func(ctx cosmos.Context, msg cosmos.Msg) (*cosmos.Result, error) {
		handlerMap := getInternalHandlerMapping(mgr)
		msgType := sdk.MsgTypeURL(msg)
		h, ok := handlerMap[msgType]
		if !ok {
			errMsg := fmt.Sprintf("Unrecognized thorchain Msg type: %v", msgType)
			return nil, cosmos.ErrUnknownRequest(errMsg)
		}

		// CacheContext() returns a context which caches all changes and only forwards
		// to the underlying context when commit() is called. Call commit() only when
		// the handler succeeds, otherwise return error and the changes will be discarded.
		// On commit, cached events also have to be explicitly emitted.
		// The LUVI guard (luvi_guard.go) checks the pools the handler wrote and
		// fails a user value flow that lowers their LP value beyond rounding.
		cacheCtx, commit := ctx.CacheContext()
		res, err := runTracedHandler(
			cacheCtx,
			mgr.Tracer(),
			handlerTrace{
				path:    pathInternal,
				msg:     msg,
				msgType: msgType,
			},
			func() (*cosmos.Result, error) {
				var result *cosmos.Result
				err := runLuviGuarded(ctx, cacheCtx, mgr, msg, func(runCtx cosmos.Context) error {
					var runErr error
					result, runErr = h.Run(runCtx, msg)
					return runErr
				})
				return result, err
			},
		)
		if err == nil {
			// Success, commit the cached changes and events
			commit()
		}

		return res, err
	}
}

func getInternalHandlerMapping(mgr Manager) map[string]MsgHandler {
	// New arch handlers
	m := make(map[string]MsgHandler)
	m[sdk.MsgTypeURL(&MsgOutboundTx{})] = NewOutboundTxHandler(mgr)
	m[sdk.MsgTypeURL(&MsgSwap{})] = NewSwapHandler(mgr)
	m[sdk.MsgTypeURL(&MsgReserveContributor{})] = NewReserveContributorHandler(mgr)
	m[sdk.MsgTypeURL(&MsgBond{})] = NewBondHandler(mgr)
	m[sdk.MsgTypeURL(&MsgBondYield{})] = NewBondYieldHandler(mgr)
	m[sdk.MsgTypeURL(&MsgUnBond{})] = NewUnBondHandler(mgr)
	m[sdk.MsgTypeURL(&MsgReBond{})] = NewReBondHandler(mgr)
	m[sdk.MsgTypeURL(&MsgLeave{})] = NewLeaveHandler(mgr)
	m[sdk.MsgTypeURL(&MsgMaint{})] = NewMaintHandler(mgr)
	m[sdk.MsgTypeURL(&MsgDonate{})] = NewDonateHandler(mgr)
	m[sdk.MsgTypeURL(&MsgWithdrawLiquidity{})] = NewWithdrawLiquidityHandler(mgr)
	m[sdk.MsgTypeURL(&MsgAddLiquidity{})] = NewAddLiquidityHandler(mgr)
	m[sdk.MsgTypeURL(&MsgRefundTx{})] = NewRefundHandler(mgr)
	m[sdk.MsgTypeURL(&MsgMigrate{})] = NewMigrateHandler(mgr)
	m[sdk.MsgTypeURL(&MsgRagnarok{})] = NewRagnarokHandler(mgr)
	m[sdk.MsgTypeURL(&MsgNoOp{})] = NewNoOpHandler(mgr)
	m[sdk.MsgTypeURL(&MsgConsolidate{})] = NewConsolidateHandler(mgr)
	m[sdk.MsgTypeURL(&MsgManageTHORName{})] = NewManageTHORNameHandler(mgr)
	m[sdk.MsgTypeURL(&MsgReferenceMemo{})] = NewReferenceMemoHandler(mgr)
	m[sdk.MsgTypeURL(&MsgTradeAccountDeposit{})] = NewTradeAccountDepositHandler(mgr)
	m[sdk.MsgTypeURL(&MsgTradeAccountWithdrawal{})] = NewTradeAccountWithdrawalHandler(mgr)
	m[sdk.MsgTypeURL(&MsgSecuredAssetDeposit{})] = NewSecuredAssetDepositHandler(mgr)
	m[sdk.MsgTypeURL(&MsgSecuredAssetWithdraw{})] = NewSecuredAssetWithdrawHandler(mgr)
	m[sdk.MsgTypeURL(&MsgRunePoolDeposit{})] = NewRunePoolDepositHandler(mgr)
	m[sdk.MsgTypeURL(&MsgRunePoolWithdraw{})] = NewRunePoolWithdrawHandler(mgr)
	m[sdk.MsgTypeURL(&MsgModifyLimitSwap{})] = NewModifyLimitSwapHandler(mgr)
	m[sdk.MsgTypeURL(&MsgSwitch{})] = NewSwitchHandler(mgr)
	m[sdk.MsgTypeURL(&MsgTCYClaim{})] = NewTCYClaimHandler(mgr)
	m[sdk.MsgTypeURL(&MsgTCYStake{})] = NewTCYStakeHandler(mgr)
	m[sdk.MsgTypeURL(&MsgTCYUnstake{})] = NewTCYUnstakeHandler(mgr)
	m[sdk.MsgTypeURL(&MsgOperatorRotate{})] = NewOperatorRotateHandler(mgr)
	return m
}

func getMsgSwapFromMemo(ctx cosmos.Context, keeper keeper.Keeper, memo SwapMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	// Refund an inbound whose destination can never be paid. Queued swaps are not
	// re-checked.
	if err := checkSwapMemoPayable(memo); err != nil {
		return nil, err
	}
	if memo.Destination.IsEmpty() {
		memo.Destination = tx.Tx.FromAddress
	}

	// Determine version based on configuration
	version := types.SwapVersion_v1
	if keeper.AdvSwapQueueEnabled(ctx) {
		version = types.SwapVersion_v2
	}

	return NewMsgSwap(tx.Tx, memo.GetAsset(), memo.Destination, memo.SlipLimit, memo.AffiliateAddress, memo.AffiliateBasisPoints, memo.GetDexAggregator(), memo.GetDexTargetAddress(), memo.GetDexTargetLimit(), memo.GetSwapType(), memo.GetStreamQuantity(), memo.GetStreamInterval(), version, signer), nil
}

func getMsgReferenceMemo(memo ReferenceWriteMemo, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgReferenceMemo(memo.GetAsset(), memo.GetMemo(), signer), nil
}

func getMsgWithdrawFromMemo(memo WithdrawLiquidityMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	withdrawAmount := cosmos.NewUint(MaxWithdrawBasisPoints)
	if !memo.GetAmount().IsZero() {
		withdrawAmount = memo.GetAmount()
	}
	return NewMsgWithdrawLiquidity(tx.Tx, tx.Tx.FromAddress, withdrawAmount, memo.GetAsset(), memo.GetWithdrawalAsset(), signer), nil
}

// checkSwapMemoPayable rejects a swap memo whose destination is on the target
// chain but cannot be paid there.
func checkSwapMemoPayable(memo SwapMemo) error {
	targetChain := memo.GetAsset().GetChain()
	if memo.Destination.IsChain(targetChain) && !memo.Destination.IsPayable(targetChain) {
		return fmt.Errorf("destination %s cannot be paid on %s", memo.Destination, targetChain)
	}
	return nil
}

// checkAddLiquidityMemoPayable rejects an add-liquidity memo that names an
// address that cannot be paid: the paired address, which is the position's
// asset address on a RUNE-side add and its RUNE address on an asset-side add,
// or the address of a paid affiliate. Both addresses of a secured-asset
// position are THOR addresses.
//
// The asset address an XMR memo carries next to the paired address is not
// checked here. It is also the deposit's only refund address, so rejecting it
// would leave the deposit with nowhere to be refunded to; processOneTxIn treats
// an unpayable one as absent. ReferenceMemoHandler rejects it when the memo is
// registered, before any funds move.
//
// It runs only when a deposit is admitted, not in getMsgAddLiquidityFromMemo:
// the swap handler calls that again when a streamed savers deposit settles,
// with the memo admitted when the stream started. Rejecting the memo there would
// fail the last sub-swap after earlier ones had committed their output, and the
// depositor would get neither the savers position nor that output back.
func checkAddLiquidityMemoPayable(memo AddLiquidityMemo, inboundChain common.Chain) error {
	assetChain := memo.GetAsset().GetLayer1Asset().GetChain()
	pairedRole, pairedChain := "rune address", common.THORChain
	if inboundChain.Equals(common.THORChain) {
		pairedRole, pairedChain = "asset address", assetChain
		if memo.GetAsset().IsSecuredAsset() {
			pairedChain = common.THORChain
		}
	}
	if pairedAddr := memo.GetDestination(); pairedAddr.IsChain(pairedChain) && !pairedAddr.IsPayable(pairedChain) {
		return fmt.Errorf("%s %s cannot be paid on %s", pairedRole, pairedAddr, pairedChain)
	}
	return checkAddLiquidityAffiliatePayable(memo)
}

// checkAddLiquidityAffiliatePayable rejects an add-liquidity memo whose paid
// affiliate has an address that cannot be paid. A THOR affiliate address becomes
// the RUNE address of the affiliate's LP position and any other one its asset
// address, so the latter must be payable on the pool's chain and network. A
// savers position has no RUNE address, so its affiliate needs an address on the
// asset's chain. An affiliate with zero basis points gets no position, so its
// address is not checked. A THORName with no alias for the position's chain
// resolves to an empty address, which MsgAddLiquidity also rejects.
func checkAddLiquidityAffiliatePayable(memo AddLiquidityMemo) error {
	assetChain := memo.GetAsset().GetLayer1Asset().GetChain()
	affAddr, affBps := memo.AffiliateAddress, memo.AffiliateBasisPoints
	if affBps.IsNil() || affBps.IsZero() {
		return nil
	}
	if affAddr.IsEmpty() {
		return cosmos.ErrUnknownRequest("affiliate address is empty while affiliate basis points is non-zero")
	}
	affChain := assetChain
	if affAddr.IsChain(common.THORChain) && !memo.GetAsset().IsSyntheticAsset() {
		affChain = common.THORChain
	}
	if !isPayableOnCurrentNetwork(affAddr, affChain) {
		return fmt.Errorf("affiliate address %s cannot be paid on %s", affAddr, affChain)
	}
	return nil
}

func getMsgAddLiquidityFromMemo(ctx cosmos.Context, memo AddLiquidityMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	// Extract the Rune amount and the asset amount from the transaction. At least one of them must be
	// nonzero. If THORNode saw two types of coins, one of them must be the asset coin.
	runeCoin := tx.Tx.Coins.GetCoin(common.RuneAsset())
	assetCoin := tx.Tx.Coins.GetCoin(memo.GetAsset())

	var runeAddr common.Address
	var assetAddr common.Address
	if tx.Tx.Chain.Equals(common.THORChain) {
		runeAddr = tx.Tx.FromAddress
		assetAddr = memo.GetDestination()
	} else {
		runeAddr = memo.GetDestination()
		assetAddr = tx.Tx.FromAddress
		assetSender := tx.Tx.ObservedSender()
		if assetSender.RefundAddressRequired {
			// Some inbound observations cannot recover the sender address. Use the
			// asset address explicitly registered in the memo; otherwise
			// treat the asset-side address as absent and let staged liquidity
			// resolution reuse the real address supplied on the RUNE-side memo.
			memoAssetAddr := memo.GetAssetAddress()
			if !memoAssetAddr.IsEmpty() && memoAssetAddr.IsChain(memo.GetAsset().GetLayer1Asset().GetChain()) {
				assetAddr = memoAssetAddr
			} else {
				assetAddr = assetSender.Address
			}
		}
	}
	// in case we are providing native rune and another native asset
	if memo.GetAsset().Chain.Equals(common.THORChain) {
		assetAddr = runeAddr
	}

	return NewMsgAddLiquidity(tx.Tx, memo.GetAsset(), runeCoin.Amount, assetCoin.Amount, runeAddr, assetAddr, memo.AffiliateAddress, memo.AffiliateBasisPoints, signer), nil
}

func getMsgDonateFromMemo(memo DonateMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	runeCoin := tx.Tx.Coins.GetCoin(common.RuneAsset())
	assetCoin := tx.Tx.Coins.GetCoin(memo.GetAsset())
	return NewMsgDonate(tx.Tx, memo.GetAsset(), runeCoin.Amount, assetCoin.Amount, signer), nil
}

func getMsgModifyLimitSwap(memo ModifyLimitSwapMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	// Get the deposit asset and amount from the transaction
	var depositAsset common.Asset
	var depositAmount cosmos.Uint
	if len(tx.Tx.Coins) > 0 {
		depositAsset = tx.Tx.Coins[0].Asset
		depositAmount = tx.Tx.Coins[0].Amount
	}
	return NewMsgModifyLimitSwap(tx.Tx.FromAddress, memo.Source, memo.Target, memo.ModifiedTargetAmount, signer, depositAsset, depositAmount), nil
}

func getMsgRefundFromMemo(memo RefundMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgRefundTx(tx, memo.GetTxID(), signer), nil
}

func getMsgOutboundFromMemo(memo OutboundMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgOutboundTx(tx, memo.GetTxID(), signer), nil
}

func getMsgMigrateFromMemo(memo MigrateMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgMigrate(tx, memo.GetBlockHeight(), signer), nil
}

func getMsgRagnarokFromMemo(memo RagnarokMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgRagnarok(tx, memo.GetBlockHeight(), signer), nil
}

func getMsgLeaveFromMemo(memo LeaveMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgLeave(tx.Tx, memo.GetAccAddress(), signer), nil
}

func getMsgBondFromMemo(memo BondMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	coin := tx.Tx.Coins.GetCoin(common.RuneAsset())
	return NewMsgBond(tx.Tx, memo.GetAccAddress(), coin.Amount, tx.Tx.FromAddress, memo.BondProviderAddress, signer, memo.NodeOperatorFee), nil
}

func getMsgBondYieldFromMemo(memo BondYieldMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgBondYield(tx.Tx, memo.GetAccAddress(), memo.GetBps(), memo.PayoutTarget, signer), nil
}

func getMsgUnbondFromMemo(memo UnbondMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgUnBond(tx.Tx, memo.GetAccAddress(), memo.GetAmount(), tx.Tx.FromAddress, memo.BondProviderAddress, signer), nil
}

func getMsgRebondFromMemo(memo RebondMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return NewMsgReBond(tx.Tx, memo.GetNodeAddress(), memo.GetNewProviderAddress(), memo.GetAmount(), signer), nil
}

func getMsgMaintFromMemo(memo MaintMemo, signer cosmos.AccAddress) (cosmos.Msg, error) {
	return types.NewMsgMaint(memo.GetAccAddress(), signer), nil
}

func getMsgManageTHORNameFromMemo(memo ManageTHORNameMemo, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	if len(tx.Tx.Coins) == 0 {
		return nil, fmt.Errorf("transaction must have rune in it")
	}
	return NewMsgManageTHORName(memo.Name, memo.Chain, memo.Address, tx.Tx.Coins[0], memo.Expire, memo.PreferredAsset, memo.Owner, signer, memo.PreferredAssetOutboundFeeMultiplier), nil
}

func processOneTxIn(ctx cosmos.Context, keeper keeper.Keeper, tx ObservedTx, signer cosmos.AccAddress) (cosmos.Msg, error) {
	if len(tx.Tx.Coins) != 1 {
		return nil, cosmos.ErrInvalidCoins("only send 1 coins per message")
	}

	memo, err := ParseMemoWithTHORNames(ctx, keeper, tx.Tx.Memo)
	if err != nil {
		ctx.Logger().Error("fail to parse memo", "error", err)
		return nil, err
	}

	// THORNode should not have one tx across chain, if it is cross chain it should be separate tx
	var newMsg cosmos.Msg
	// interpret the memo and initialize a corresponding msg event
	switch m := memo.(type) {
	case AddLiquidityMemo:
		m.Asset = fuzzyAssetMatch(ctx, keeper, m.Asset)
		if tx.Tx.ObservedSender().RefundAddressRequired && !isPayableOnCurrentNetwork(m.GetRefundAddress(), tx.Tx.Chain) {
			// The position would keep an asset address that cannot be paid, and
			// a RUNE-side add naming a payable one would not match it. Treat it
			// as absent, so that the RUNE-side add supplies the address.
			m.AssetAddress = common.NoAddress
			// Rejecting the add for its affiliate alone would cost the
			// depositor the whole deposit. Drop the affiliate instead.
			if affErr := checkAddLiquidityAffiliatePayable(m); affErr != nil {
				ctx.Logger().Info("dropping affiliate from add liquidity", "in_hash", tx.Tx.ID, "reason", affErr)
				m.AffiliateAddress = common.NoAddress
				m.AffiliateBasisPoints = cosmos.ZeroUint()
			}
		}
		if err = checkAddLiquidityMemoPayable(m, tx.Tx.Chain); err == nil {
			newMsg, err = getMsgAddLiquidityFromMemo(ctx, m, tx, signer)
		}
	case WithdrawLiquidityMemo:
		m.Asset = fuzzyAssetMatch(ctx, keeper, m.Asset)
		m.WithdrawalAsset = fuzzyAssetMatch(ctx, keeper, m.WithdrawalAsset)
		newMsg, err = getMsgWithdrawFromMemo(m, tx, signer)
	case SwapMemo:
		m.Asset = fuzzyAssetMatch(ctx, keeper, m.Asset)
		m.DexTargetAddress = externalAssetMatch(m.Asset.GetChain(), m.DexTargetAddress)
		newMsg, err = getMsgSwapFromMemo(ctx, keeper, m, tx, signer)
	case ModifyLimitSwapMemo:
		newMsg, err = getMsgModifyLimitSwap(m, tx, signer)
	case DonateMemo:
		m.Asset = fuzzyAssetMatch(ctx, keeper, m.Asset)
		newMsg, err = getMsgDonateFromMemo(m, tx, signer)
	case RefundMemo:
		newMsg, err = getMsgRefundFromMemo(m, tx, signer)
	case OutboundMemo:
		newMsg, err = getMsgOutboundFromMemo(m, tx, signer)
	case MigrateMemo:
		newMsg, err = getMsgMigrateFromMemo(m, tx, signer)
	case BondMemo:
		newMsg, err = getMsgBondFromMemo(m, tx, signer)
	case BondYieldMemo:
		newMsg, err = getMsgBondYieldFromMemo(m, tx, signer)
	case UnbondMemo:
		newMsg, err = getMsgUnbondFromMemo(m, tx, signer)
	case RebondMemo:
		newMsg, err = getMsgRebondFromMemo(m, tx, signer)
	case RagnarokMemo:
		newMsg, err = getMsgRagnarokFromMemo(m, tx, signer)
	case LeaveMemo:
		newMsg, err = getMsgLeaveFromMemo(m, tx, signer)
	case ReserveMemo:
		res := NewReserveContributor(tx.Tx.FromAddress, tx.Tx.Coins.GetCoin(common.RuneAsset()).Amount)
		newMsg = NewMsgReserveContributor(tx.Tx, res, signer)
	case NoOpMemo:
		newMsg = NewMsgNoOp(tx, signer, m.Action)
	case ConsolidateMemo:
		newMsg = NewMsgConsolidate(tx, signer)
	case ReferenceWriteMemo:
		newMsg, err = getMsgReferenceMemo(m, signer)
	case ManageTHORNameMemo:
		newMsg, err = getMsgManageTHORNameFromMemo(m, tx, signer)
	case TradeAccountDepositMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgTradeAccountDeposit(coin.Asset, coin.Amount, m.GetAccAddress(), signer, tx.Tx)
	case TradeAccountWithdrawalMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgTradeAccountWithdrawal(coin.Asset, coin.Amount, m.GetAddress(), signer, tx.Tx)
	case SecuredAssetDepositMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgSecuredAssetDeposit(coin.Asset, coin.Amount, m.GetAccAddress(), signer, tx.Tx)
	case SecuredAssetWithdrawMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgSecuredAssetWithdraw(coin.Asset, coin.Amount, m.GetAddress(), signer, tx.Tx)
	case StableReserveDepositMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgSecuredAssetDeposit(coin.Asset, coin.Amount, signer, signer, tx.Tx)
	case StableReserveWithdrawMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgSecuredAssetWithdraw(coin.Asset.GetSecuredAsset(), m.GetAmount(), tx.Tx.FromAddress, signer, tx.Tx)
	case RunePoolDepositMemo:
		newMsg = NewMsgRunePoolDeposit(signer, tx.Tx)
	case RunePoolWithdrawMemo:
		newMsg = NewMsgRunePoolWithdraw(signer, tx.Tx, m.GetBasisPts(), m.GetAffiliateAddress(), m.GetAffiliateBasisPoints())
	case SwitchMemo:
		coin := tx.Tx.Coins[0]
		newMsg = NewMsgSwitch(coin.Asset, coin.Amount, m.GetAccAddress(), signer, tx.Tx)
	case TCYClaimMemo:
		newMsg = NewMsgTCYClaim(m.Address, tx.Tx.FromAddress, signer)
	case TCYStakeMemo:
		newMsg = NewMsgTCYStake(tx.Tx, signer)
	case TCYUnstakeMemo:
		newMsg = NewMsgTCYUnstake(tx.Tx, m.BasisPoints, signer)
	case MaintMemo:
		newMsg, err = getMsgMaintFromMemo(m, signer)
	case OperatorRotateMemo:
		newMsg = NewMsgOperatorRotate(signer, m.OperatorAddress, tx.Tx.Coins[0])
	default:
		return nil, errInvalidMemo
	}

	if err != nil {
		return newMsg, err
	}

	newMsgV, ok := newMsg.(sdk.HasValidateBasic)
	if !ok {
		return newMsg, fmt.Errorf("msg does not implement sdk.HasValidateBasic: %T", newMsg)
	}

	return newMsg, newMsgV.ValidateBasic()
}

func fuzzyAssetMatch(ctx cosmos.Context, keeper keeper.Keeper, origAsset common.Asset) common.Asset {
	asset := origAsset.GetLayer1Asset()
	// if it's already an exact match with successfully-added liquidity, return it immediately
	pool, err := keeper.GetPool(ctx, asset)
	if err != nil {
		return origAsset
	}
	// Only check BalanceRune after checking the error so that no panic if there were an error.
	if !pool.BalanceRune.IsZero() {
		return origAsset
	}

	parts := strings.Split(asset.Symbol.String(), "-")
	hasNoSymbol := len(parts) < 2 || len(parts[1]) == 0
	var symbol string
	if !hasNoSymbol {
		symbol = strings.ToLower(parts[1])
	}
	winner := NewPool()
	// if no asset found, return original asset
	winner.Asset = origAsset
	iterator := keeper.GetPoolIterator(ctx)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		if err = keeper.Cdc().Unmarshal(iterator.Value(), &pool); err != nil {
			ctx.Logger().Error("fail to fetch pool", "asset", asset, "err", err)
			continue
		}

		// check chain match
		if !asset.Chain.Equals(pool.Asset.Chain) {
			continue
		}

		// check ticker match
		if !asset.Ticker.Equals(pool.Asset.Ticker) {
			continue
		}

		// check if no symbol given (ie "USDT" or "USDT-")
		if hasNoSymbol {
			// Use LTE rather than LT so this function can only return origAsset or a match
			if winner.BalanceRune.LTE(pool.BalanceRune) {
				winner = pool
			}
			continue
		}

		if strings.HasSuffix(strings.ToLower(pool.Asset.Symbol.String()), symbol) {
			// Use LTE rather than LT so this function can only return origAsset or a match
			if winner.BalanceRune.LTE(pool.BalanceRune) {
				winner = pool
			}
			continue
		}
	}
	// Since the Chain and Ticker must already match, replace just the Symbol with the winner's,
	// keeping other fields like Synth and Trade the same as the original.
	origAsset.Symbol = winner.Asset.Symbol
	return origAsset
}

func externalAssetMatch(chain common.Chain, hint string) string {
	if len(hint) == 0 {
		return hint
	}
	if chain.IsEVM() {
		// find all potential matches
		firstMatch := ""
		addrHint := strings.ToLower(hint)
		for _, token := range tokenlist.GetEVMTokenList(chain).Tokens {
			if strings.HasSuffix(strings.ToLower(token.Address), addrHint) {
				// store first found address
				if firstMatch == "" {
					firstMatch = token.Address
				} else {
					return hint
				}
			}
		}
		if firstMatch != "" {
			return firstMatch
		}
	}
	return hint
}
