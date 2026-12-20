package ethereum

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	ecommon "github.com/ethereum/go-ethereum/common"
	ecore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	etypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signing"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
)

func (c *Client) unstuck() {
	c.logger.Info().Msg("start ETH chain unstuck process")
	defer c.logger.Info().Msg("stop ETH chain unstock process")
	defer c.wg.Done()
	for {
		select {
		case <-c.stopchan:
			// time to exit
			return
		case <-time.After(blocktime.Get()):
			c.unstuckAction()
		}
	}
}

func (c *Client) unstuckAction() {
	// Honour HALTSIGNING / HaltSigning<Chain> before starting an unstuck pass.
	// unstuckTx builds and TSS-signs a fresh cancel transaction, which would
	// otherwise bypass signer/sign.go's halt gating.
	if signing.IsSigningHalted(c.bridge, common.ETHChain, c.logger) {
		return
	}

	height, err := c.bridge.GetBlockHeight()
	if err != nil {
		c.logger.Err(err).Msg("fail to get THORChain block height")
		return
	}

	// We only attempt unstuck on transactions within the reschedule buffer blocks of the
	// next signing period. This will ensure we do not clear the signer cache and
	// re-attempt signing right before a reschedule, which may assign to a different vault
	// (behavior post https://gitlab.com/thorchain/thornode/-/merge_requests/3266 should
	// not) or adjust gas values for the tx out. This should result in no more than one
	// sign and broadcast per signing period for a given outbound.
	// The signing period is in blocks at the block time it was read with, and
	// the buffer in reference blocks of wall-clock time, so read the constants
	// and the block time as one snapshot: an old period paired with a new
	// block time would open the unstuck window early.
	constValues, blockTimeMs, history, err := signing.ReadConstants(c.bridge)
	if err != nil {
		c.logger.Err(err).Msg("failed to get THORChain constants")
		return
	}
	signingPeriod := constValues[constants.SigningTransactionPeriod.String()]
	if signingPeriod <= 0 {
		c.logger.Err(err).Int64("signingPeriod", signingPeriod).Msg("invalid signing period")
		return
	}
	bufferRefBlocks := config.GetBifrost().Signer.RescheduleBufferBlocks

	signedTxItems, err := c.ethScanner.blockMetaAccessor.GetSignedTxItems()
	if err != nil {
		c.logger.Err(err).Msg("fail to get all signed tx items")
		return
	}
	for _, item := range signedTxItems {
		clog := c.logger.With().
			Str("txid", item.Hash).
			Str("vault", item.VaultPubKey).
			Interface("txout", item.TxOutItem).
			Logger()

		// this should not possible , but just skip it
		if item.Height > height {
			clog.Warn().Msg("signed outbound height greater than current thorchain height")
			continue
		}

		// ages are wall-clock time over the block time history
		txOutHeight := item.Height
		if item.TxOutItem != nil {
			txOutHeight = item.TxOutItem.Height
		}
		waiting, outsideBuffer := signing.UnstuckWindow(history, item.Height, txOutHeight, height, signingPeriod, blockTimeMs, bufferRefBlocks)
		if waiting {
			// not time yet , continue to wait for this tx to commit
			continue
		}

		// only attempt unstuck during the reschedule buffer of the signing period
		if item.TxOutItem != nil && outsideBuffer {
			clog.Warn().Msg("waiting for start of reschedule buffer blocks to unstuck")
			continue
		}

		// HaltOutbound: a cancel is a zero-value self-send, so stuck outbounds are
		// still cancelled (external ones too: that removes a live copy of the
		// payment and frees the nonce for later migrations). Only an entry without
		// its TxOutItem is held back while the halt is on (fail closed).
		if signing.IsCancelBlockedByOutboundHalt(c.bridge, common.ETHChain, item.TxOutItem, clog) {
			continue
		}

		clog.Warn().Msg("attempting unstuck")

		err = c.unstuckTx(clog, item)
		if err != nil {
			clog.Err(err).Msg("failed to unstuck tx")
			// Break on error so that if a keysign fails from members getting out of sync
			// (for multiple cancel transactions)
			// all vault members will together next try to keysign the first item in the list.
			break
		}

		// remove stuck transaction from block meta
		if err = c.ethScanner.blockMetaAccessor.RemoveSignedTxItem(item.Hash); err != nil {
			clog.Err(err).Msg("failed to remove block meta tx item")
		}
	}
}

// unstuckTx is the method used to unstuck ETH address
// when unstuckTx return an err , then the same hash should retry otherwise it can be removed
func (c *Client) unstuckTx(clog zerolog.Logger, item types.SignedTxItem) error {
	ctx, cancel := c.getContext()
	defer cancel()
	tx, pending, err := c.client.TransactionByHash(ctx, ecommon.HexToHash(item.Hash))
	if err != nil {
		if errors.Is(err, ethereum.NotFound) {
			clog.Err(err).Msg("transaction not found on chain")

			removed, removeErr := c.signerCacheManager.RemoveDroppedSigned(item.Hash)
			if removeErr != nil {
				return fmt.Errorf("failed to release dropped transaction: %w", removeErr)
			}
			if !removed {
				clog.Info().Msg("no matching standalone signer cache entry to release")
			}
			return nil
		}
		return fmt.Errorf("fail to get transaction by hash: %s, error: %w", item.Hash, err)
	}
	// the transaction is not pending any more
	if !pending {
		clog.Info().Msg("transaction already committed")
		return nil
	}

	pubKey, err := common.NewPubKey(item.VaultPubKey)
	if err != nil {
		clog.Err(err).Msg("vault public key is invalid")
		// this should not happen , and if it does , there is no point to try it again , just remove it
		return nil
	}
	address, err := pubKey.GetAddress(common.ETHChain)
	if err != nil {
		clog.Err(err).Msg("fail to get ETH address")
		return nil
	}

	clog = clog.With().Uint64("nonce", tx.Nonce()).Logger()
	clog.Info().Msg("cancel tx with nonce")

	// double the current suggest gas price
	currentGasRate := big.NewInt(1).Mul(c.GetGasPrice(), big.NewInt(2))
	// inflate the originGasPrice by 10% as per ETH chain , the transaction to cancel an existing tx in the mempool
	// need to pay at least 10% more than the original price , otherwise it will not allow it.
	// the error will be "replacement transaction underpriced"
	// this is the way how to get 110% of the original gas price
	originGasPrice := tx.GasPrice()
	inflatedOriginalGasPrice := big.NewInt(1).Div(big.NewInt(1).Mul(tx.GasPrice(), big.NewInt(11)), big.NewInt(10))
	if inflatedOriginalGasPrice.Cmp(currentGasRate) > 0 {
		currentGasRate = big.NewInt(1).Mul(originGasPrice, big.NewInt(2))
	}

	var cancelTx *etypes.Transaction
	if c.cfg.BlockScanner.FixedGasRate == 0 {
		to := ecommon.HexToAddress(address.String())

		// tip cap at configured percentage of max fee
		tipCap := new(big.Int).Mul(currentGasRate, big.NewInt(int64(c.cfg.EVM.MaxGasTipPercentage)))
		tipCap.Div(tipCap, big.NewInt(100))

		cancelTx = etypes.NewTx(&etypes.DynamicFeeTx{
			ChainID:   c.chainID,
			Nonce:     tx.Nonce(),
			To:        &to,
			Value:     big.NewInt(0),
			Gas:       c.cfg.BlockScanner.MaxGasLimit,
			GasFeeCap: currentGasRate,
			GasTipCap: tipCap,
		})
	} else {
		cancelTx = etypes.NewTransaction(tx.Nonce(), ecommon.HexToAddress(address.String()), big.NewInt(0), c.cfg.BlockScanner.MaxGasLimit, currentGasRate, nil)
	}

	rawBytes, err := c.kw.Sign(cancelTx, pubKey, item.TxOutItem.Height)
	if err != nil {
		return fmt.Errorf("fail to sign tx for cancelling with nonce: %d, err: %w", tx.Nonce(), err)
	}
	broadcastTx := &etypes.Transaction{}
	if err = broadcastTx.UnmarshalJSON(rawBytes); err != nil {
		return fmt.Errorf("fail to unmarshal tx, err: %w", err)
	}
	ctx, cancel = c.getContext()
	defer cancel()
	if err = c.client.SendTransaction(ctx, broadcastTx); err != nil && err.Error() != txpool.ErrAlreadyKnown.Error() && err.Error() != ecore.ErrNonceTooLow.Error() {
		return fmt.Errorf("fail to broadcast the cancel transaction, hash: %s, err: %w", item.Hash, err)
	}

	clog = clog.With().Stringer("unstuck_txid", broadcastTx.Hash()).Logger()
	clog.Info().Msg("broadcast new tx, old tx cancelled")

	// add cancel transaction to signer cache so scanner removes outbound on confirmation
	toi := item.TxOutItem
	expiry := time.Now().Add(c.getSignerCacheExpiry()).UnixMilli()
	recorded, err := c.signerCacheManager.RecordCancelIfCurrent(toi.CacheHash(), toi.CacheVault(c.GetChain()), item.Hash, broadcastTx.Hash().Hex(), expiry)
	if err != nil {
		clog.Error().Err(err).Msg("fail to set signed tx, unstuck outbound will not retry")
	} else if !recorded {
		clog.Warn().Msg("signer cache entry no longer names the cancelled payment; cancel not recorded")
	}

	return nil
}

// AddSignedTxItem add the transaction to key value store
func (c *Client) AddSignedTxItem(hash string, height int64, vaultPubKey string, toi *stypes.TxOutItem) error {
	return c.ethScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        hash,
		Height:      height,
		VaultPubKey: vaultPubKey,
		TxOutItem:   toi,
	})
}
