package thorchain

import (
	"context"

	"github.com/cosmos/cosmos-sdk/telemetry"
	"github.com/hashicorp/go-metrics"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// MigrateHandler is a handler to process MsgMigrate
type MigrateHandler struct {
	mgr Manager
}

// NewMigrateHandler create a new instance of MigrateHandler
func NewMigrateHandler(mgr Manager) MigrateHandler {
	return MigrateHandler{
		mgr: mgr,
	}
}

// Run is the main entry point of Migrate handler
func (h MigrateHandler) Run(ctx cosmos.Context, m cosmos.Msg) (*cosmos.Result, error) {
	msg, ok := m.(*MsgMigrate)
	if !ok {
		return nil, errInvalidMessage
	}
	if err := h.validate(ctx, *msg); err != nil {
		return nil, err
	}
	return h.handle(ctx, *msg)
}

func (h MigrateHandler) validate(ctx cosmos.Context, msg MsgMigrate) error {
	if err := msg.ValidateBasic(); nil != err {
		return err
	}
	return nil
}

func (h MigrateHandler) handle(ctx cosmos.Context, msg MsgMigrate) (*cosmos.Result, error) {
	ctx.Logger().Info("receive MsgMigrate", "request tx hash", msg.Tx.Tx.ID)
	// update txOut record with our TxID that sent funds out of the pool
	txOut, err := h.mgr.Keeper().GetTxOut(ctx, msg.BlockHeight)
	if err != nil {
		ctx.Logger().Error("unable to get txOut record", "error", err)
		return nil, cosmos.ErrUnknownRequest(err.Error())
	}

	migTx := msg.Tx.Tx

	// matchesCoin reports whether migTx pays the item's coin, allowing for the
	// gas asset's split between amount and gas.
	matchesCoin := func(tx TxOutItem) bool {
		if migTx.Coins.Contains(tx.Coin) {
			return true
		}
		// when outbound is gas asset
		if !tx.Coin.Asset.Equals(tx.Chain.GetGasAsset()) {
			return false
		}
		asset := tx.Chain.GetGasAsset()
		intendToSpend := tx.Coin.Amount.Add(tx.MaxGas.ToCoins().GetCoin(asset).Amount)
		actualSpend := migTx.Coins.GetCoin(asset).Amount.Add(migTx.Gas.ToCoins().GetCoin(asset).Amount)
		if !intendToSpend.Equal(actualSpend) {
			return false
		}
		maxGasAmt := tx.MaxGas.ToCoins().GetCoin(asset).Amount
		realGasAmt := migTx.Gas.ToCoins().GetCoin(asset).Amount
		if !maxGasAmt.GTE(realGasAmt) {
			return false
		}
		ctx.Logger().Info("override match coin", "intend to spend", intendToSpend, "actual spend", actualSpend)
		// although here might detect there some some discrepancy between MaxGas , and actual gas
		// but migrate is internal tx , asset didn't leave the network , thus doesn't need to update pool
		return true
	}
	// matches reports whether tx is the item migTx pays. With stale false it
	// is an unobserved item (empty OutHash), as before. With stale true it is
	// the exact MIGRATE:<height> item that migrateFunds marked stale
	// (OutHash = BlankTxID) before reissuing it: bifrost signs a MIGRATE until
	// shortly before that mark, so a migrate signed late can still confirm
	// after it. Its funds reach the target vault like any migrate's, and the
	// reissue is a separate item at its own height, so it is not slashed.
	matches := func(tx TxOutItem, stale bool) bool {
		if !migTx.Chain.Equals(tx.Chain) || !tx.InHash.Equals(common.BlankTxID) {
			return false
		}
		if stale {
			if !tx.OutHash.Equals(common.BlankTxID) || !thortypes.IsMigrateMemoForHeight(tx.Memo, msg.BlockHeight) {
				return false
			}
		} else if !tx.OutHash.IsEmpty() {
			return false
		}
		// migrate is the memo used by thorchain to identify fund migration between asgard vault.
		// it use migrate:{block height} to mark a tx out caused by vault rotation
		// this type of tx out is special , because it doesn't have relevant tx in to trigger it, it is trigger by thorchain itself.
		sourcePubKey, addrErr := txOutSourcePubKey(tx)
		if addrErr != nil {
			ctx.Logger().Error("fail to resolve source vault pubkey", "chain", tx.Chain, "error", addrErr)
			return false
		}
		fromAddress, addrErr := sourcePubKey.GetAddress(tx.Chain)
		if addrErr != nil {
			ctx.Logger().Error("fail to get address from pubkey", "chain", tx.Chain, "error", addrErr)
			return false
		}
		if !tx.ToAddress.Equals(migTx.ToAddress) || !fromAddress.Equals(migTx.FromAddress) {
			return false
		}
		return matchesCoin(tx)
	}

	shouldSlash := true
	// An unobserved item is matched first, so a stale item is matched only when
	// no live one is paid, whatever their order in the txout.
	for _, stale := range []bool{false, true} {
		for i, tx := range txOut.TxArray {
			if !matches(tx, stale) {
				continue
			}
			if stale {
				ctx.Logger().Info("migrate observed after its stale mark; matched the replaced item",
					"height", msg.BlockHeight, "chain", tx.Chain, "tx", migTx.ID)
			}
			txOut.TxArray[i].OutHash = migTx.ID
			shouldSlash = false

			if err = h.mgr.Keeper().SetTxOut(ctx, txOut); nil != err {
				return nil, ErrInternal(err, "fail to save tx out")
			}
			break
		}
		if !shouldSlash {
			break
		}
	}

	if shouldSlash {
		ctx.Logger().Info("slash node account,migration has no matched txout", "outbound tx", msg.Tx.Tx)
		if err = h.slash(ctx, msg.Tx); err != nil {
			return nil, ErrInternal(err, "fail to slash account")
		}
	}

	if err = h.mgr.Keeper().SetLastSignedHeight(ctx, msg.BlockHeight); err != nil {
		ctx.Logger().Info("fail to update last signed height", "error", err)
	}

	return &cosmos.Result{}, nil
}

func (h MigrateHandler) slash(ctx cosmos.Context, tx ObservedTx) error {
	toSlash := make(common.Coins, len(tx.Tx.Coins))
	copy(toSlash, tx.Tx.Coins)
	toSlash = toSlash.Add(tx.Tx.Gas.ToCoins()...)

	ctx = ctx.WithContext(context.WithValue(ctx.Context(), constants.CtxMetricLabels, []metrics.Label{
		telemetry.NewLabel("reason", "failed_migration"),
		telemetry.NewLabel("chain", telemChain(tx.Tx.Chain)),
	}))

	return h.mgr.Slasher().SlashVault(ctx, tx.ObservedPubKey, toSlash, h.mgr)
}
