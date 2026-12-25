package decred

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/decred/dcrd/wire"
	"github.com/hashicorp/go-multierror"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/core"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signing"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type dcrSignCheckpoint struct {
	UnsignedTx    []byte      `json:"unsigned_tx"`
	SelectedUTXOs []core.UTXO `json:"selected_utxos"`
	FeeAtoms      uint64      `json:"fee_atoms"`
	PaymentAtoms  uint64      `json:"payment_atoms"`
	ChangeAtoms   uint64      `json:"change_atoms"`
	EstimatedSize int64       `json:"estimated_size"`
	VaultScript   []byte      `json:"vault_script"`
}

func (c *Client) getMaximumUTXOsToSpend() int {
	const mimirMaxUTXOsToSpend = "MaxUTXOsToSpend"
	val, err := c.bridge.GetMimir(mimirMaxUTXOsToSpend)
	if err != nil {
		c.logger.Err(err).Msg("fail to get MaxUTXOsToSpend")
	}
	if val > 0 {
		return int(val)
	}
	if c.cfg.UTXO.MaxUTXOsToSpend > 0 {
		return int(c.cfg.UTXO.MaxUTXOsToSpend)
	}
	return core.MaxUTXOsToSpend
}

func (c *Client) resolveGasRate(tx stypes.TxOutItem) uint64 {
	if tx.GasRate > 0 {
		return uint64(tx.GasRate)
	}
	feeAtoms, txSize, err := c.store.GetTransactionFee()
	if err == nil && feeAtoms > 0 && txSize > 0 {
		return feeAtoms / uint64(txSize)
	}
	if last := c.lastFeeRate.Load(); last > 0 {
		return last
	}
	return core.DefaultMinSatsPerByte
}

func (c *Client) signerCacheExpiry() time.Duration {
	if c.cfg.SignerCacheExpiry > 0 {
		return c.cfg.SignerCacheExpiry
	}
	return 72 * time.Hour
}

// dcrSignerCacheHash keeps scheduled outbound cache keys unchanged while binding
// local consolidation receipts to the sorted outpoint set so successive disjoint
// consolidation batches with identical totals never collide.
func dcrSignerCacheHash(tx stypes.TxOutItem, inputs []*wire.TxIn) string {
	if tx.Memo != "consolidate" {
		return tx.CacheHash()
	}
	outpoints := make([]string, len(inputs))
	for i, in := range inputs {
		outpoints[i] = core.OutPoint{
			TxID: in.PreviousOutPoint.Hash.String(),
			Vout: in.PreviousOutPoint.Index,
		}.Key()
	}
	sort.Strings(outpoints)
	identity := tx.CacheVault(tx.Chain) + "|" + strings.Join(outpoints, "|")
	return fmt.Sprintf("dcr-consolidation-v1-%X", sha256.Sum256([]byte(identity)))
}

func (c *Client) hasSignedDCRTx(tx stypes.TxOutItem, cacheHash string) (bool, error) {
	mimirKey := fmt.Sprintf(constants.MimirTemplateSkipSignerCache, c.cfg.ChainID)
	gateFn := func() bool {
		skipCache, err := c.bridge.GetMimir(mimirKey)
		return err == nil && skipCache > 0
	}
	verifyFn := func(sig string) signercache.LookupResult {
		ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
		defer cancel()
		switch core.VerifyTxPresence(ctx, c.rpc, sig) {
		case core.TxPresenceFound:
			return signercache.LookupFound
		case core.TxPresenceNotFound:
			return signercache.LookupNotFound
		default:
			return signercache.LookupAmbiguous
		}
	}
	check, cacheErr := c.signerCacheManager.SignTxCacheCheck(cacheHash, gateFn, verifyFn)
	if check.Phase != signercache.PhaseNoEntry {
		ev := c.logger.Info()
		if check.Noteworthy() {
			ev = c.logger.Warn()
		}
		ev.Stringer("phase", check.Phase).
			Str("sig", check.Sig).
			Interface("tx", tx).
			Msg(check.Phase.String())
	}
	return check.SkipSign, cacheErr
}

// SignTx builds, checkpoints, signs (via TSS or node key), and txscript-verifies
// a Decred outbound, migration, or consolidation transaction.
func (c *Client) SignTx(tx stypes.TxOutItem, thorchainHeight int64) ([]byte, []byte, *stypes.TxInItem, error) {
	return c.signTx(tx, thorchainHeight, nil)
}

func (c *Client) signTx(tx stypes.TxOutItem, thorchainHeight int64, preloadedUTXOs []core.UTXO) ([]byte, []byte, *stypes.TxInItem, error) {
	if !tx.Chain.Equals(common.DCRChain) {
		return nil, nil, nil, errors.New("not DCR chain")
	}
	if tx.Coins.IsEmpty() {
		return nil, nil, nil, nil
	}
	if tx.Memo != "consolidate" {
		if signed, cacheErr := c.hasSignedDCRTx(tx, tx.CacheHash()); cacheErr != nil || signed {
			return nil, nil, nil, cacheErr
		}
	}
	if !tx.ToAddress.IsPayable(common.DCRChain) {
		c.incSignerError("invalid_to_address")
		return nil, nil, nil, fmt.Errorf("to address %s is not a payable DCR address", tx.ToAddress)
	}

	vaultAddr, err := tx.VaultPubKey.GetAddress(common.DCRChain)
	if err != nil || vaultAddr.IsEmpty() {
		return nil, nil, nil, fmt.Errorf("fail to derive DCR vault address for %s: %w", tx.VaultPubKey, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()

	var unsigned *core.UnsignedTx
	var checkpointBytes []byte

	// Reuse existing round-7 checkpoint strictly; never silently rebuild a new tx
	// when a checkpoint exists, as an earlier attempt may have produced signature shares.
	if len(tx.Checkpoint) > 0 {
		var cp dcrSignCheckpoint
		if err := json.Unmarshal(tx.Checkpoint, &cp); err != nil {
			return nil, nil, nil, fmt.Errorf("fail to unmarshal DCR checkpoint: %w", err)
		}
		if len(cp.UnsignedTx) == 0 {
			return nil, nil, nil, errors.New("empty unsigned tx in DCR checkpoint")
		}
		var msgTx wire.MsgTx
		if err := msgTx.Deserialize(bytes.NewReader(cp.UnsignedTx)); err != nil {
			return nil, nil, nil, fmt.Errorf("fail to deserialize DCR checkpoint tx: %w", err)
		}
		unspent, err := c.inputsStillUnspent(ctx, cp.SelectedUTXOs)
		if err != nil {
			return nil, tx.Checkpoint, nil, fmt.Errorf("fail to verify DCR checkpoint vins: %w", err)
		}
		if !unspent {
			c.logger.Warn().Stringer("in_hash", tx.InHash).Msg("checkpoint DCR vin already spent, aborting SignTx")
			return nil, nil, nil, nil
		}
		unsigned = &core.UnsignedTx{
			MsgTx:         &msgTx,
			SelectedUTXOs: cp.SelectedUTXOs,
			FeeAtoms:      cp.FeeAtoms,
			PaymentAtoms:  cp.PaymentAtoms,
			ChangeAtoms:   cp.ChangeAtoms,
			EstimatedSize: cp.EstimatedSize,
			VaultScript:   cp.VaultScript,
		}
		checkpointBytes = tx.Checkpoint
	} else {
		utxos := preloadedUTXOs
		if utxos == nil {
			utxos, err = c.store.GetVerifiedUTXOs(ctx, c.rpc, vaultAddr.String(), core.MinSpendableConfirmations)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("fail to get verified DCR vault UTXOs: %w", err)
			}
		}

		mode := core.TxModeOutbound
		if parsedMemo, mErr := mem.ParseMemo(common.LatestVersion, tx.Memo); mErr == nil {
			switch parsedMemo.GetType() {
			case mem.TxMigrate:
				mode = core.TxModeMigrate
			case mem.TxConsolidate:
				mode = core.TxModeConsolidate
			}
		}

		var maxGasAtoms uint64
		if !tx.MaxGas.IsEmpty() {
			maxGasAtoms = tx.MaxGas.ToCoins().GetCoin(common.DCRAsset).Amount.Uint64()
		}

		unsigned, err = core.BuildUnsignedTx(core.TxBuildRequest{
			FromVaultAddress: vaultAddr.String(),
			ToAddress:        tx.ToAddress.String(),
			AmountAtoms:      tx.Coins.GetCoin(common.DCRAsset).Amount.Uint64(),
			Memo:             tx.Memo,
			GasRateAtomsPerB: c.resolveGasRate(tx),
			MaxGasAtoms:      maxGasAtoms,
			MaxUTXOsToSpend:  c.getMaximumUTXOsToSpend(),
			UTXOs:            utxos,
			Params:           c.params,
			IsConsolidate:    mode == core.TxModeConsolidate,
		}, mode)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("fail to build unsigned DCR tx: %w", err)
		}

		var rawUnsigned bytes.Buffer
		if err := unsigned.MsgTx.Serialize(&rawUnsigned); err != nil {
			return nil, nil, nil, fmt.Errorf("fail to serialize unsigned DCR checkpoint: %w", err)
		}
		checkpointBytes, err = json.Marshal(dcrSignCheckpoint{
			UnsignedTx:    rawUnsigned.Bytes(),
			SelectedUTXOs: unsigned.SelectedUTXOs,
			FeeAtoms:      unsigned.FeeAtoms,
			PaymentAtoms:  unsigned.PaymentAtoms,
			ChangeAtoms:   unsigned.ChangeAtoms,
			EstimatedSize: unsigned.EstimatedSize,
			VaultScript:   unsigned.VaultScript,
		})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("fail to marshal DCR checkpoint: %w", err)
		}
	}

	if tx.Memo == "consolidate" {
		if signed, cacheErr := c.hasSignedDCRTx(tx, dcrSignerCacheHash(tx, unsigned.MsgTx.TxIn)); cacheErr != nil || signed {
			return nil, nil, nil, cacheErr
		}
	}

	signer, err := c.ksWrapper.GetSignable(tx.VaultPubKey, thorchainHeight)
	if err != nil {
		return nil, checkpointBytes, nil, fmt.Errorf("fail to create DCR signable: %w", err)
	}

	signed, err := core.SignAndVerifyTx(unsigned, signer)
	if err != nil {
		if len(tx.Checkpoint) == 0 && allNotSelectedForKeysign(err) {
			return nil, nil, nil, nil
		}
		partyNeverFormed := allJoinPartyFailures(err, len(unsigned.SelectedUTXOs))
		err = utxo.PostKeysignFailure(c.bridge, tx, c.logger, thorchainHeight, err)
		if len(tx.Checkpoint) == 0 && partyNeverFormed {
			c.logger.Warn().Stringer("in_hash", tx.InHash).Msg("keysign party did not form; discarding unsigned DCR tx checkpoint")
			c.countPartyNotFormed()
			return nil, nil, nil, fmt.Errorf("fail to sign DCR tx: %w", err)
		}
		return nil, checkpointBytes, nil, fmt.Errorf("fail to sign DCR tx: %w", err)
	}

	if feeErr := c.store.UpsertTransactionFee(signed.FeeAtoms, int32(signed.SizeBytes)); feeErr != nil {
		c.logger.Err(feeErr).Msg("fail to persist signed DCR tx fee")
	}

	chainHeight, err := c.GetHeight()
	if err != nil {
		chainHeight = c.scanner.CurrentHeight()
	}
	txIn := stypes.NewTxInItem(
		chainHeight+1,
		signed.TxID,
		tx.Memo,
		vaultAddr.String(),
		tx.ToAddress.String(),
		common.NewCoins(common.NewCoin(common.DCRAsset, cosmos.NewUint(signed.PaymentAtoms))),
		common.Gas(common.NewCoins(common.NewCoin(common.DCRAsset, cosmos.NewUint(signed.FeeAtoms)))),
		tx.VaultPubKey,
		"",
		"",
		nil,
	)
	return signed.RawBytes, nil, txIn, nil
}

// SignedTxID implements Signer's acceptedTxCacheRecorder hook (bifrost/signer/sign.go:154),
// validating the signed Decred transaction bytes and returning its canonical TxID.
func (c *Client) SignedTxID(signed []byte) (string, error) {
	if len(signed) == 0 {
		return "", errors.New("empty signed DCR transaction")
	}
	var msgTx wire.MsgTx
	if err := msgTx.Deserialize(bytes.NewReader(signed)); err != nil {
		return "", fmt.Errorf("decode signed DCR transaction: %w", err)
	}
	if len(msgTx.TxIn) == 0 || len(msgTx.TxOut) == 0 {
		return "", errors.New("signed DCR transaction missing inputs or outputs")
	}
	for i, in := range msgTx.TxIn {
		if len(in.SignatureScript) == 0 {
			return "", fmt.Errorf("signed DCR transaction missing signature script on input %d", i)
		}
	}
	return msgTx.TxHash().String(), nil
}

// RetryAcceptedTxCache implements Signer's acceptedTxCacheRecorder hook
// (bifrost/signer/sign.go:155), persisting the signer cache record without
// re-broadcasting when a prior submit succeeded before local cache write.
func (c *Client) RetryAcceptedTxCache(tx stypes.TxOutItem, signed []byte, acceptedID string) error {
	id, err := c.SignedTxID(signed)
	if err != nil {
		return err
	}
	if !strings.EqualFold(id, acceptedID) {
		return errors.New("accepted DCR transaction ID does not match signed bytes")
	}
	var msgTx wire.MsgTx
	if err := msgTx.Deserialize(bytes.NewReader(signed)); err != nil {
		return fmt.Errorf("deserialize signed DCR tx for cache retry: %w", err)
	}
	expiry := time.Now().Add(c.signerCacheExpiry()).UnixMilli()
	return c.signerCacheManager.SetSignedWithExpiry(
		dcrSignerCacheHash(tx, msgTx.TxIn),
		tx.CacheVault(c.GetChain()),
		id,
		expiry,
	)
}

func (c *Client) inputsStillUnspent(ctx context.Context, utxos []core.UTXO) (bool, error) {
	if len(utxos) == 0 {
		return false, nil
	}
	for _, u := range utxos {
		txout, err := c.rpc.GetTxOut(ctx, u.TxID, u.Vout, wire.TxTreeRegular, false)
		if err != nil {
			return false, fmt.Errorf("gettxout(%s:%d): %w", u.TxID, u.Vout, err)
		}
		if txout == nil {
			return false, nil
		}
		if txout.Confirmations < core.MinSpendableConfirmations {
			return false, fmt.Errorf("checkpoint input %s:%d has %d confirmations (need %d)",
				u.TxID, u.Vout, txout.Confirmations, core.MinSpendableConfirmations)
		}
	}
	return true, nil
}

// BroadcastTx broadcasts a signed Decred transaction via sendrawtransaction(..., allowHighFees=true),
// handling duplicate-tx answers from faster sibling validators idempotently.
func (c *Client) BroadcastTx(txOut stypes.TxOutItem, payload []byte) (string, error) {
	var msgTx wire.MsgTx
	if err := msgTx.Deserialize(bytes.NewReader(payload)); err != nil {
		return "", fmt.Errorf("fail to deserialize DCR broadcast payload: %w", err)
	}
	txHash := msgTx.TxHash().String()

	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()

	height, err := c.scanner.ApprovedHeight(ctx)
	if err != nil {
		height = c.scanner.CurrentHeight()
	}

	recordSelfTx := func() {
		if metaErr := c.store.UpdateBlockMeta(height, func(bm *core.BlockMeta) {
			bm.AddSelfTransaction(txHash)
		}); metaErr != nil {
			c.logger.Err(metaErr).Str("txid", txHash).Msg("fail to record self DCR tx in block meta")
		}
	}

	cacheHash := dcrSignerCacheHash(txOut, msgTx.TxIn)
	expiry := time.Now().Add(c.signerCacheExpiry()).UnixMilli()

	_, err = c.rpc.SendRawTransaction(ctx, hex.EncodeToString(payload), true)
	if err != nil {
		if rpc.IsDuplicateTxErr(err) {
			c.logger.Info().Str("hash", txHash).Msg("DCR tx already broadcast by another validator")
			recordSelfTx()
			if cacheErr := c.signerCacheManager.SetSignedWithExpiry(cacheHash, txOut.CacheVault(c.GetChain()), txHash, expiry); cacheErr != nil {
				c.logger.Err(cacheErr).Msg("fail to mark DCR txout as signed")
			}
			return txHash, nil
		}
		return "", fmt.Errorf("fail to broadcast DCR tx %s: %w", txHash, err)
	}

	recordSelfTx()
	c.logger.Info().Str("hash", txHash).Msg("broadcast DCR tx successfully")
	if cacheErr := c.signerCacheManager.SetSignedWithExpiry(cacheHash, txOut.CacheVault(c.GetChain()), txHash, expiry); cacheErr != nil {
		c.logger.Err(cacheErr).Msg("fail to mark DCR txout as signed")
	}
	return txHash, nil
}

func allNotSelectedForKeysign(err error) bool {
	if err == nil {
		return false
	}
	var merr *multierror.Error
	if !errors.As(err, &merr) {
		return errors.Is(err, tss.ErrNotSelectedForKeysign)
	}
	if len(merr.Errors) == 0 {
		return false
	}
	for _, item := range merr.Errors {
		if !errors.Is(item, tss.ErrNotSelectedForKeysign) {
			return false
		}
	}
	return true
}

func allJoinPartyFailures(err error, inputs int) bool {
	var merr *multierror.Error
	if !errors.As(err, &merr) || inputs == 0 || len(merr.Errors) != inputs {
		return false
	}
	for _, item := range merr.Errors {
		var ksErr tss.KeysignError
		if !errors.As(item, &ksErr) || !ksErr.IsJoinPartyFailure() {
			return false
		}
	}
	return true
}

// consolidateKeysignBlockCadence is the THORChain block interval between shared
// boundaries that UTXO-consolidation keysigns anchor on (~5 min at 6s/block),
// matching bifrost/pkg/chainclients/utxo/signer_internal.go so every vault
// member converges on one TSS leader and keysign session.
const consolidateKeysignBlockCadence = 50

func anchorConsolidateHeight(height int64) int64 {
	if height < consolidateKeysignBlockCadence {
		return height
	}
	return height / consolidateKeysignBlockCadence * consolidateKeysignBlockCadence
}

func shouldConsolidateVault(nodeStatus ttypes.NodeStatus, vault ttypes.Vault, nodePubKey common.PubKey) bool {
	if !vault.Contains(nodePubKey) {
		return false
	}
	if nodeStatus == ttypes.NodeStatus_Active {
		return true
	}
	return vault.Status == ttypes.VaultStatus_RetiringVault
}

// consolidateUTXOs consolidates fragmented PoS-approved vault UTXOs when signing
// is unhalted on THORChain.
func (c *Client) consolidateUTXOs() {
	defer func() {
		c.wg.Done()
		c.consolidateInProgress.Store(false)
	}()

	nodeStatus, err := c.bridge.FetchNodeStatus()
	if err != nil {
		c.logger.Err(err).Msg("fail to get node status")
		return
	}
	if signing.IsSigningHalted(c.bridge, c.GetChain(), c.logger) {
		return
	}
	vaults, err := c.bridge.GetAsgards()
	if err != nil {
		c.logger.Err(err).Msg("fail to get current asgards")
		return
	}
	utxosToSpend := c.getMaximumUTXOsToSpend()

	for _, vault := range vaults {
		if !shouldConsolidateVault(nodeStatus, vault, c.nodePubKey) {
			continue
		}
		func() {
			vaultLock := c.GetVaultLock(vault.PubKey.String())
			if vaultLock == nil {
				c.logger.Error().Str("vault", vault.PubKey.String()).Msg("fail to get DCR vault lock")
				return
			}
			vaultLock.Lock()
			defer vaultLock.Unlock()

			addr, err := vault.PubKey.GetAddress(common.DCRChain)
			if err != nil || addr.IsEmpty() {
				c.logger.Err(err).Str("vault", vault.PubKey.String()).Msg("fail to derive DCR vault address")
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
			defer cancel()

			candidates, err := c.store.GetVerifiedUTXOs(ctx, c.rpc, addr.String(), core.MinSpendableConfirmations)
			if err != nil {
				c.logger.Err(err).Msg("fail to get verified DCR UTXOs for consolidation")
				return
			}
			selected := core.SelectUTXOs(candidates, 0, utxosToSpend, utxosToSpend, core.DustThresholdAtoms)
			if len(selected) < utxosToSpend {
				return
			}

			var total uint64
			for _, u := range selected {
				total += uint64(u.Value)
			}

			height, err := c.bridge.GetBlockHeight()
			if err != nil {
				c.logger.Err(err).Msg("fail to get THORChain height for consolidation")
				return
			}
			// Anchor consolidation signing height to the shared cadence boundary
			// so all vault members derive the same keysign leader and session.
			height = anchorConsolidateHeight(height)

			// Price consolidation from THORChain's consensus-agreed fee at the
			// shared signing height rather than node-local lastFeeRate so every
			// vault member signs identical unsigned transaction bytes.
			_, observedFeeRate, err := c.bridge.GetNetworkFeeAtHeight(c.GetChain(), height)
			if err != nil {
				c.logger.Err(err).Int64("signing_height", height).Msg("fail to get agreed DCR network fee for consolidation")
				return
			}
			if observedFeeRate == 0 {
				c.logger.Info().
					Int64("signing_height", height).
					Str("vault_pubkey", vault.PubKey.String()).
					Msg("deferring DCR consolidation: no agreed network fee at signing height")
				return
			}
			if observedFeeRate > (math.MaxInt64-1)/3 {
				c.logger.Error().Uint64("observed_fee_rate", observedFeeRate).Msg("observed DCR fee rate overflows consolidation gas rate")
				return
			}
			feeRate := (observedFeeRate*3 + 1) / 2
			if feeRate < core.DefaultMinSatsPerByte {
				feeRate = core.DefaultMinSatsPerByte
			}

			txOutItem := stypes.TxOutItem{
				Chain:            common.DCRChain,
				ToAddress:        addr,
				VaultPubKey:      vault.PubKey,
				VaultPubKeyEddsa: vault.PubKeyEddsa,
				Coins:            common.Coins{common.NewCoin(common.DCRAsset, cosmos.NewUint(total))},
				Memo:             mem.NewConsolidateMemo().String(),
				MaxGas:           nil,
				GasRate:          int64(feeRate),
			}
			if signing.IsTxOutBlockedByOutboundHalt(c.bridge, txOutItem, c.logger) {
				return
			}
			rawTx, _, _, err := c.signTx(txOutItem, height, candidates)
			if err != nil {
				c.logger.Err(err).Msg("fail to sign DCR consolidate tx")
				return
			}
			if len(rawTx) == 0 {
				return
			}
			txID, err := c.BroadcastTx(txOutItem, rawTx)
			if err != nil {
				c.logger.Err(err).Msg("fail to broadcast DCR consolidate tx")
				return
			}
			c.logger.Info().Str("hash", txID).Msg("broadcast DCR consolidate tx successfully")
		}()
	}
}
