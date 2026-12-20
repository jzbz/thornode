package utxo

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcutil"
	bchtxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/bchd-txscript"
	dogetxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/dogd-txscript"
	ltctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/ltcd-txscript"
	btctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"

	btypes "gitlab.com/thorchain/thornode/v3/bifrost/blockscanner/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
)

////////////////////////////////////////////////////////////////////////////////////////
// Address Checks
////////////////////////////////////////////////////////////////////////////////////////

func (c *Client) getAsgardAddress() ([]common.Address, error) {
	return utxo.GetAsgardAddressCached(&c.asgardCache, c.cfg.ChainID, c.bridge, blocktime.Get())
}

func (c *Client) isAsgardAddress(addressToCheck string) bool {
	isAsgard, err := c.checkAsgardAddress(addressToCheck)
	if err != nil {
		c.log.Err(err).Msg("fail to get asgard addresses")
	}
	return isAsgard
}

// checkAsgardAddress reports whether addressToCheck is an asgard address. It
// returns an error only when no asgard addresses are known: a failed refresh
// with addresses still cached is checked against those.
func (c *Client) checkAsgardAddress(addressToCheck string) (bool, error) {
	asgards, err := c.getAsgardAddress()
	if err != nil && len(asgards) == 0 {
		return false, fmt.Errorf("fail to get asgard addresses: %w", err)
	}
	for _, addr := range asgards {
		if strings.EqualFold(addr.String(), addressToCheck) {
			return true, nil
		}
	}
	return false, nil
}

////////////////////////////////////////////////////////////////////////////////////////
// Reorg Handling
////////////////////////////////////////////////////////////////////////////////////////

func (c *Client) processReorg(block *btcjson.GetBlockVerboseTxResult) ([]types.TxIn, error) {
	previousHeight := block.Height - 1
	prevBlockMeta, err := c.temporalStorage.GetBlockMeta(previousHeight)
	if err != nil {
		return nil, fmt.Errorf("fail to get block meta of height(%d): %w", previousHeight, err)
	}
	if prevBlockMeta == nil {
		return nil, nil
	}
	// the block's previous hash need to be the same as the block hash chain client recorded in block meta
	// blockMetas[PreviousHeight].BlockHash == Block.PreviousHash
	if strings.EqualFold(prevBlockMeta.BlockHash, block.PreviousHash) {
		return nil, nil
	}

	c.log.Info().
		Int64("currentHeight", block.Height).
		Str("previousHash", block.PreviousHash).
		Int64("blockMetaHeight", prevBlockMeta.Height).
		Str("blockMetaHash", prevBlockMeta.BlockHash).
		Msg("re-org detected")

	blockHeights, err := c.reConfirmTx(block.Height)
	if err != nil {
		c.log.Err(err).Msgf("fail to reprocess all txs")
	}
	var txIns []types.TxIn
	for _, height := range blockHeights {
		c.log.Info().Int64("height", height).Msg("rescanning block")
		var b *btcjson.GetBlockVerboseTxResult
		b, err = c.getBlock(height)
		if err != nil {
			c.log.Err(err).Int64("height", height).Msg("fail to get block from RPC")
			continue
		}
		var txIn types.TxIn
		txIn, err = c.extractTxs(b)
		if err != nil {
			c.log.Err(err).Msgf("fail to extract txIn from block")
			continue
		}
		if len(txIn.TxArray) == 0 {
			continue
		}
		txIns = append(txIns, txIn)
	}
	return txIns, nil
}

// reConfirmTx is triggered on detection of a re-org. It will walk backwards from the
// provided height until it finds a block with a matching hash, returning a slice all
// heights between the re-org height and the height of the common ancestor.
func (c *Client) reConfirmTx(height int64) ([]int64, error) {
	var rescanBlockHeights []int64

	// calculate the earliest look back height
	earliestHeight := height - c.cfg.BlockScanner.MaxReorgRescanBlocks
	if earliestHeight < 1 {
		earliestHeight = 1
	}

	// the current block is not yet in block meta, start from previous block
	for i := height - 1; i >= earliestHeight; i-- {
		blockMeta, err := c.temporalStorage.GetBlockMeta(i)
		if err != nil {
			return nil, fmt.Errorf("fail to get block meta %d from local storage: %w", i, err)
		}

		hash, err := c.rpc.GetBlockHash(blockMeta.Height)
		if err != nil {
			c.log.Err(err).Msgf("fail to get block verbose tx result: %d", blockMeta.Height)
		}
		if strings.EqualFold(blockMeta.BlockHash, hash) {
			break // we know about this block, everything prior is okay
		}

		c.log.Info().Int64("height", blockMeta.Height).Msg("re-confirming transactions")

		var errataTxs []types.ErrataTx
		for _, tx := range blockMeta.CustomerTransactions {
			// check if the tx still exists in chain
			if c.confirmTx(tx) {
				c.log.Info().Int64("height", blockMeta.Height).Str("txid", tx).Msg("transaction still exists")
				continue
			}

			// otherwise add it to the errata txs
			c.log.Info().Int64("height", blockMeta.Height).Str("txid", tx).Msg("errata tx")
			errataTxs = append(errataTxs, types.ErrataTx{
				TxID:  common.TxID(tx),
				Chain: c.cfg.ChainID,
			})

			blockMeta.RemoveCustomerTransaction(tx)
		}

		if len(errataTxs) > 0 {
			c.globalErrataQueue <- types.ErrataBlock{
				Height: blockMeta.Height,
				Txs:    errataTxs,
			}
		}

		rescanBlockHeights = append(rescanBlockHeights, blockMeta.Height)

		// update the stored block meta with the new block hash
		var r *btcjson.GetBlockVerboseResult
		r, err = c.rpc.GetBlockVerbose(hash)
		if err != nil {
			c.log.Err(err).Int64("height", blockMeta.Height).Msg("fail to get block verbose result")
		}
		blockMeta.PreviousHash = r.PreviousHash
		blockMeta.BlockHash = r.Hash
		if err = c.temporalStorage.SaveBlockMeta(blockMeta.Height, blockMeta); err != nil {
			c.log.Err(err).Int64("height", blockMeta.Height).Msg("fail to save block meta of height")
		}
	}
	return rescanBlockHeights, nil
}

func (c *Client) confirmTx(txid string) bool {
	// since daemons are run with the tx index enabled, this covers block and mempool
	_, err := c.rpc.GetRawTransaction(txid)
	if err != nil {
		c.log.Err(err).Str("txid", txid).Msg("fail to get tx")
	}
	return err == nil
}

////////////////////////////////////////////////////////////////////////////////////////
// Mempool Cache
////////////////////////////////////////////////////////////////////////////////////////

func (c *Client) removeFromMemPoolCache(hash string) {
	if err := c.temporalStorage.UntrackMempoolTx(hash); err != nil {
		c.log.Err(err).Str("txid", hash).Msg("fail to remove from mempool cache")
	}
}

func (c *Client) tryAddToMemPoolCache(hash string) bool {
	added, err := c.temporalStorage.TrackMempoolTx(hash)
	if err != nil {
		c.log.Err(err).Str("txid", hash).Msg("fail to add to mempool cache")
	}
	return added
}

func (c *Client) canDeleteBlock(blockMeta *utxo.BlockMeta) bool {
	if blockMeta == nil {
		return true
	}
	for _, tx := range blockMeta.SelfTransactions {
		if result, err := c.rpc.GetMempoolEntry(tx); err == nil && result != nil {
			c.log.Info().Str("txid", tx).Msg("still in mempool, block cannot be deleted")
			return false
		}
	}
	return true
}

// btcFixedMinRelayFeeSats is the daemon-independent BTC min-relay-fee floor (sats).
// It MUST be identical on every node: it is signing-consensus-relevant (see
// updateNetworkInfo). 1000 sat == Bitcoin Core's historical 0.00001 BTC/kvB default
// (<=29.0), which the network majority runs; pinning here keeps all nodes aligned
// regardless of Core version. Do not make this per-node configurable.
const btcFixedMinRelayFeeSats uint64 = 1000

func (c *Client) updateNetworkInfo() {
	// For BTC the min-relay-fee floor is signing-consensus-relevant: minRelayFeeSats
	// feeds both the reported network fee (sendNetworkFee) and the outbound fee floor
	// (applyFeeLimits), which shape the change output, its sighash and the TSS message
	// id. Bitcoin Core <=29.0 reports relayfee 0.00001 BTC/kvB (1000 sat) while 29.1+
	// and 30.x default to 0.000001 (100 sat), so a daemon-derived floor makes nodes on
	// different Core lines build different change outputs for the same outbound — the
	// minority then signs a different message, is absent from the majority's party, and
	// is blamed/jailed with no error in its own log. Pin BTC to a fixed floor
	// independent of the daemon — and independent of whether the GetNetworkInfo RPC
	// succeeds, so an RPC failure can never leave the BTC floor at 0 — so every node
	// computes the same fee regardless of Core version. Other UTXO chains keep their
	// daemon-derived relay fee.
	if c.cfg.ChainID.Equals(common.BTCChain) {
		c.minRelayFeeSats.Store(btcFixedMinRelayFeeSats)
		return
	}
	networkInfo, err := c.rpc.GetNetworkInfo()
	if err != nil {
		c.log.Err(err).Msg("fail to get network info")
		return
	}
	amt, err := btcutil.NewAmount(networkInfo.RelayFee)
	if err != nil {
		c.log.Err(err).Msg("fail to get minimum relay fee")
		return
	}
	c.minRelayFeeSats.Store(uint64(amt.ToUnit(btcutil.AmountSatoshi)))
}

var (
	errNoVin              = errors.New("no vin available in tx")
	errMissingVinZeroTx   = errors.New("missing vin zero tx")
	errVinLookupFailed    = errors.New("fail to query raw tx")
	errVinVoutOutOfRange  = errors.New("vin vout index out of range")
	errNotSingleSigSender = errors.New("sender utxo must be single-sig")
	errPayToPubKeySender  = errors.New("no address available in pay-to-pubkey vout")
	errNoAddressInVout    = errors.New("no address available in vout")
)

func isUnresolvedSenderError(err error) bool {
	return errors.Is(err, errVinLookupFailed) ||
		errors.Is(err, errVinVoutOutOfRange) ||
		errors.Is(err, errMissingVinZeroTx) ||
		errors.Is(err, errNoAddressInVout)
}

// vaultFeeStats summarizes THORChain vault-originated transactions observed in a
// single block so network-fee reporting can exclude THORChain's own 1.5x outbounds.
// totalSize holds the chain's fee denominator: weight (BTC/LTC), size (BCH), or vsize (DOGE).
type vaultFeeStats struct {
	txCount    int
	feeSats    uint64 // exact on-chain miner fee: sum(vin) - sum(all vouts)
	totalSize  int64  // chain-selected size sum: Weight (BTC/LTC), Size (BCH), Vsize (DOGE)
	incomplete bool   // true if vault ownership, fee, or exact size could not be resolved
}

type vaultTxFee struct {
	counted bool
	feeSats uint64
	size    int64
}

func (v *vaultFeeStats) add(txFee vaultTxFee) {
	if !txFee.counted {
		return
	}
	v.txCount++
	v.feeSats += txFee.feeSats
	v.totalSize += txFee.size
}

// parseBCHAmountSats converts a BCH float64 coin amount into exact satoshis,
// rejecting NaN, infinity, negative values, and values exceeding btcutil.MaxSatoshi
// before converting to int64.
func parseBCHAmountSats(coins float64) (int64, bool) {
	if math.IsNaN(coins) || math.IsInf(coins, 0) || math.Signbit(coins) {
		return 0, false
	}
	// analyze-ignore(float-comparison)
	if coins > float64(btcutil.MaxSatoshi)/float64(common.One) {
		return 0, false
	}
	amt, err := btcutil.NewAmount(coins)
	if err != nil || amt < 0 {
		return 0, false
	}
	return int64(amt), true
}

// marketFeeRate computes ((totalFee - vaultFee) * scale) / (totalSize - vaultSize)
// using checked integer arithmetic. Returns ok=false on negative inputs, underflow,
// zero remaining fee, non-positive remaining size, zero scale, or multiplication overflow.
func marketFeeRate(totalFee, totalSize int64, vaultFee uint64, vaultSize int64, scale uint64) (uint64, bool) {
	if scale == 0 || totalFee < 0 || totalSize <= 0 || vaultSize < 0 {
		return 0, false
	}
	remainingSize := totalSize - vaultSize
	if remainingSize <= 0 {
		return 0, false
	}
	if uint64(totalFee) <= vaultFee {
		return 0, false
	}
	remainingFee := uint64(totalFee) - vaultFee
	if remainingFee > math.MaxUint64/scale {
		return 0, false
	}
	return (remainingFee * scale) / uint64(remainingSize), true
}

func countNonCoinbaseTxs(block *btcjson.GetBlockVerboseTxResult) int {
	count := 0
	for i := range block.Tx {
		tx := &block.Tx[i]
		if len(tx.Vin) == 1 && tx.Vin[0].IsCoinBase() {
			continue
		}
		count++
	}
	return count
}

func (c *Client) vaultTxSize(tx *btcjson.TxRawResult) (int64, bool) {
	switch c.cfg.ChainID {
	case common.BTCChain, common.LTCChain:
		if tx.Weight <= 0 {
			return 0, false
		}
		return int64(tx.Weight), true
	case common.BCHChain:
		if tx.Size <= 0 {
			return 0, false
		}
		return int64(tx.Size), true
	case common.DOGEChain:
		if tx.Vsize <= 0 {
			return 0, false
		}
		return int64(tx.Vsize), true
	default:
		return 0, false
	}
}

// hasVaultInputCandidate reports whether tx.Vin[0] carries a compressed secp256k1
// pubkey matching a cached Asgard vault in its witness (P2WPKH) or scriptSig (P2PKH).
// Used solely to include below-dust vault spends in the vin[0] batch; ownership is
// still verified via getSender on the spent prevout.
func (c *Client) hasVaultInputCandidate(tx *btcjson.TxRawResult, asgardPubKeys map[string]struct{}) bool {
	if len(asgardPubKeys) == 0 || len(tx.Vin) == 0 {
		return false
	}
	vin := tx.Vin[0]
	if len(vin.Witness) == 2 && len(vin.Witness[1]) == 66 {
		if _, ok := asgardPubKeys[strings.ToLower(vin.Witness[1])]; ok {
			return true
		}
	}
	if vin.ScriptSig != nil {
		scriptHex := vin.ScriptSig.Hex
		if len(scriptHex)%2 == 0 && len(scriptHex) >= 68 && strings.EqualFold(scriptHex[len(scriptHex)-68:len(scriptHex)-66], "21") {
			if _, ok := asgardPubKeys[strings.ToLower(scriptHex[len(scriptHex)-66:])]; ok {
				return true
			}
		}
	}
	return false
}

func (c *Client) sendNetworkFeeWithVaultStats(block *btcjson.GetBlockVerboseTxResult, height int64, vaultStats vaultFeeStats) error {
	if vaultStats.incomplete {
		c.log.Info().
			Int64("height", height).
			Str("reason", "incomplete_vault_stats").
			Msg("skipping network fee report")
		return nil
	}
	if block != nil {
		nonCoinbase := countNonCoinbaseTxs(block)
		if len(block.Tx) == 0 || nonCoinbase == 0 || vaultStats.txCount >= nonCoinbase {
			if vaultStats.txCount > 0 {
				c.log.Info().
					Int64("height", height).
					Int("vaultTxs", vaultStats.txCount).
					Int("nonCoinbaseTxs", nonCoinbase).
					Str("reason", "vault_only_block").
					Msg("skipping network fee report")
			}
			return nil
		}
	}

	hash := ""
	if block != nil && block.Hash != "" {
		hash = block.Hash
	} else {
		var err error
		hash, err = c.rpc.GetBlockHash(height)
		if err != nil {
			return fmt.Errorf("fail to get block hash: %w", err)
		}
	}

	// get block stats
	var feeRate uint64
	switch c.cfg.ChainID {
	case common.BCHChain:
		// BCH is a special case since the response uses floats
		type BlockStats struct {
			AverageFeeRate float64 `json:"avgfeerate"`
			TotalFee       float64 `json:"totalfee"`
			TotalSize      int64   `json:"total_size"`
		}
		var bs BlockStats
		err := c.rpc.Call(&bs, "getblockstats", hash)
		if err != nil {
			return fmt.Errorf("fail to get block stats: %w", err)
		}
		if vaultStats.txCount > 0 || bs.TotalSize > 0 {
			totalFeeSats, amtOK := parseBCHAmountSats(bs.TotalFee)
			if !amtOK {
				c.log.Info().
					Int64("height", height).
					Str("reason", "invalid_bch_total_fee").
					Msg("skipping network fee report")
				return nil
			}
			var ok bool
			feeRate, ok = marketFeeRate(totalFeeSats, bs.TotalSize, vaultStats.feeSats, vaultStats.totalSize, 1)
			if !ok {
				c.log.Info().
					Int64("height", height).
					Int64("totalFee", totalFeeSats).
					Int64("totalSize", bs.TotalSize).
					Uint64("vaultFee", vaultStats.feeSats).
					Int64("vaultSize", vaultStats.totalSize).
					Str("reason", "invalid_market_fee_residual").
					Msg("skipping network fee report")
				return nil
			}
		} else {
			avgSats, amtOK := parseBCHAmountSats(bs.AverageFeeRate)
			if !amtOK || avgSats == 0 {
				return nil
			}
			feeRate = uint64(avgSats)
		}

	case common.LTCChain, common.BTCChain:
		// Decode totalfee and total_weight alongside avgfeerate; btcjson.GetBlockStatsResult omits totalfee.
		type BlockStats struct {
			AverageFeeRate int64 `json:"avgfeerate"`
			TotalFee       int64 `json:"totalfee"`
			TotalWeight    int64 `json:"total_weight"`
		}
		var bs BlockStats
		err := c.rpc.Call(&bs, "getblockstats", hash)
		if err != nil {
			return fmt.Errorf("fail to get block stats: %w", err)
		}
		if vaultStats.txCount > 0 || (bs.TotalFee > 0 && bs.TotalWeight > 0) {
			var ok bool
			feeRate, ok = marketFeeRate(bs.TotalFee, bs.TotalWeight, vaultStats.feeSats, vaultStats.totalSize, 4)
			if !ok {
				c.log.Info().
					Int64("height", height).
					Int64("totalFee", bs.TotalFee).
					Int64("totalWeight", bs.TotalWeight).
					Uint64("vaultFee", vaultStats.feeSats).
					Int64("vaultWeight", vaultStats.totalSize).
					Str("reason", "invalid_market_fee_residual").
					Msg("skipping network fee report")
				return nil
			}
		} else {
			if bs.AverageFeeRate <= 0 {
				return nil
			}
			feeRate = uint64(bs.AverageFeeRate)
		}

	default:
		c.log.Fatal().Msg("unsupported chain")
	}

	c.networkFeeLock.Lock()
	defer c.networkFeeLock.Unlock()

	minRelayFeeSats := c.minRelayFeeSats.Load()
	if c.cfg.UTXO.EstimatedAverageTxSize*feeRate < minRelayFeeSats {
		feeRate = minRelayFeeSats / c.cfg.UTXO.EstimatedAverageTxSize
		if feeRate*c.cfg.UTXO.EstimatedAverageTxSize < minRelayFeeSats {
			feeRate++
		}
	}

	if feeRate < uint64(c.cfg.UTXO.MinSatsPerVByte) {
		feeRate = uint64(c.cfg.UTXO.MinSatsPerVByte)
	}

	if feeRate == 0 {
		return nil
	}

	// if gas cache blocks are set, use the max gas over that window
	if c.cfg.BlockScanner.GasCacheBlocks > 0 {
		c.feeRateCache = append(c.feeRateCache, feeRate)
		if len(c.feeRateCache) > c.cfg.BlockScanner.GasCacheBlocks {
			c.feeRateCache = c.feeRateCache[len(c.feeRateCache)-c.cfg.BlockScanner.GasCacheBlocks:]
		}
		for _, rate := range c.feeRateCache {
			if rate > feeRate {
				feeRate = rate
			}
		}
	}

	c.m.GetGauge(metrics.GasPrice(c.cfg.ChainID)).Set(float64(feeRate))

	// skip update if fee has not changed
	if c.lastFeeRate.Load() == feeRate {
		return nil
	}

	c.lastFeeRate.Store(feeRate)
	c.m.GetCounter(metrics.GasPriceChange(c.cfg.ChainID)).Inc()

	c.globalNetworkFeeQueue <- common.NetworkFee{
		Chain:           c.cfg.ChainID,
		Height:          height,
		TransactionSize: c.cfg.UTXO.EstimatedAverageTxSize,
		TransactionRate: feeRate,
	}

	c.log.Debug().Msg("send network fee to THORNode successfully")
	return nil
}

// sendNetworkFeeFromBlockWithVaultStats sends network fee to THORNode based on the
// block result, for chains like Dogecoin and Zcash which do not use getblockstats.
func (c *Client) sendNetworkFeeFromBlockWithVaultStats(blockResult *btcjson.GetBlockVerboseTxResult, vaultStats vaultFeeStats) error {
	height := blockResult.Height
	transactionSize := c.cfg.UTXO.EstimatedAverageTxSize
	var feeRateSats uint64

	if c.GetChain() == common.ZECChain {
		// ZEC uses ZIP-317 static fee calculation, independent of block contents.
		// Report the most a ZEC outbound takes from the vault beyond its payment,
		// for MaxUTXOsToSpend-1 inputs and the longest memo the signer carries: the
		// fee of an OP_RETURN and 9 continuation outputs (14 actions) plus the value
		// locked in those unspendable continuation outputs. THORNode reserves
		// MaxGas, 1.5x this rate, in the vault for each outbound and caps the fee at
		// it; the extra half leaves room for more inputs. Input selection has no
		// fixed input limit, and buildTx refuses to sign when the fee of the inputs
		// it needs exceeds MaxGas.
		//
		// Network fee votes only agree on identical rates, and ZEC's agreed height
		// for transaction expiry comes from them, so change this value only in a
		// coordinated release.
		tx := wire.MsgTx{TxIn: make([]*wire.TxIn, c.getMaximumUtxosToSpend()-1)}
		memoScripts, err := zecMemoScripts(strings.Repeat("X", constants.MaxMemoSize))
		if err != nil {
			return fmt.Errorf("fail to build ZEC network fee memo: %w", err)
		}
		feeRateSats = c.getGasCoinZEC(&tx, memoScripts).Amount.Uint64()
		feeRateSats += uint64(len(memoScripts)-1) * uint64(common.ZECChain.P2WPKHOutputValue())
		transactionSize = 1
	} else {
		if vaultStats.incomplete {
			c.log.Info().
				Int64("height", height).
				Str("reason", "incomplete_vault_stats").
				Msg("skipping network fee report")
			return nil
		}

		var total float64 // total coinbase value, block reward + all transaction fees in the block
		var totalVSize int64
		nonCoinbase := 0
		for _, tx := range blockResult.Tx {
			if len(tx.Vin) == 1 && tx.Vin[0].IsCoinBase() {
				for _, opt := range tx.Vout {
					total += opt.Value
				}
			} else {
				if tx.Vsize <= 0 {
					c.log.Info().
						Int64("height", height).
						Str("reason", "missing_tx_vsize").
						Msg("skipping network fee report")
					return nil
				}
				nonCoinbase++
				totalVSize += int64(tx.Vsize)
			}
		}

		// skip updating network fee if there are no non-vault transactions in the block
		if nonCoinbase == 0 || totalVSize <= 0 || vaultStats.txCount >= nonCoinbase {
			if vaultStats.txCount > 0 {
				c.log.Info().
					Int64("height", height).
					Int("vaultTxs", vaultStats.txCount).
					Int("nonCoinbaseTxs", nonCoinbase).
					Str("reason", "vault_only_block").
					Msg("skipping network fee report")
			}
			return nil
		}

		amt, err := btcutil.NewAmount(total - c.cfg.ChainID.DefaultCoinbase())
		if err != nil {
			return fmt.Errorf("fail to parse total block fee amount, err: %w", err)
		}

		if vaultStats.txCount == 0 {
			if amt < 0 {
				c.log.Info().
					Int64("height", height).
					Str("reason", "negative_block_fee").
					Msg("skipping network fee report")
				return nil
			}
			// average fee rate in sats/vbyte or default min relay fee
			feeRateSats = uint64(amt.ToUnit(btcutil.AmountSatoshi) / float64(totalVSize))
		} else {
			var ok bool
			feeRateSats, ok = marketFeeRate(int64(amt), totalVSize, vaultStats.feeSats, vaultStats.totalSize, 1)
			if !ok {
				c.log.Info().
					Int64("height", height).
					Int64("totalFee", int64(amt)).
					Int64("totalVSize", totalVSize).
					Uint64("vaultFee", vaultStats.feeSats).
					Int64("vaultVSize", vaultStats.totalSize).
					Str("reason", "invalid_market_fee_residual").
					Msg("skipping network fee report")
				return nil
			}
		}

		if c.cfg.UTXO.DefaultMinRelayFeeSats > feeRateSats {
			feeRateSats = c.cfg.UTXO.DefaultMinRelayFeeSats
		}
	}

	// round to prevent fee observation noise
	resolution := uint64(c.cfg.BlockScanner.GasPriceResolution)
	feeRateSats = ((feeRateSats / resolution) + 1) * resolution

	c.networkFeeLock.Lock()
	defer c.networkFeeLock.Unlock()

	// ZEC fees are static, but its agreed chain height must stay fresh for
	// deterministic transaction expiry. Report every quarter of the expiry
	// window even when fees are unchanged, using the scanned block height so
	// validators report the same heights regardless of local timing.
	// See ZecTxExpiry for the cadence, scanner-lag and quorum-latency budget.
	zecHeightReport := c.GetChain() == common.ZECChain && height%zecHeightReportInterval == 0

	// skip fee if less than 1 resolution away from the last
	lastFeeRate := c.lastFeeRate.Load()
	feeDelta := new(big.Int).Sub(big.NewInt(int64(feeRateSats)), big.NewInt(int64(lastFeeRate)))
	feeDelta.Abs(feeDelta)
	if !zecHeightReport && lastFeeRate != 0 && feeDelta.Cmp(big.NewInt(c.cfg.BlockScanner.GasPriceResolution)) != 1 {
		return nil
	}

	c.log.Info().
		Int64("height", height).
		Uint64("lastFeeRate", lastFeeRate).
		Uint64("feeRateSats", feeRateSats).
		Msg("sendNetworkFee")

	c.globalNetworkFeeQueue <- common.NetworkFee{
		Chain:           c.cfg.ChainID,
		Height:          height,
		TransactionSize: transactionSize,
		TransactionRate: feeRateSats,
	}

	c.lastFeeRate.Store(feeRateSats)

	return nil
}

func (c *Client) getBlock(height int64) (*btcjson.GetBlockVerboseTxResult, error) {
	hash, err := c.rpc.GetBlockHash(height)
	if err != nil {
		return &btcjson.GetBlockVerboseTxResult{}, err
	}
	block, shielded, err := c.getBlockVerboseTxs(hash)
	if err == nil && block.Hash == hash {
		// remember the coinbase value for the confirmation count of this block
		if value, cbErr := coinbaseValue(block); cbErr == nil {
			c.coinbases.put(height, hash, value+shielded)
		}
	}
	return block, err
}

func (c *Client) isValidUTXO(hexPubKey string) bool {
	buf, decErr := hex.DecodeString(hexPubKey)
	if decErr != nil {
		c.log.Err(decErr).Msgf("fail to decode hex string, %s", hexPubKey)
		return false
	}

	switch c.cfg.ChainID {
	case common.DOGEChain:
		scriptType, addresses, requireSigs, err := dogetxscript.ExtractPkScriptAddrs(buf, c.getChainCfgDOGE())
		if err != nil {
			c.log.Err(err).Msg("fail to extract pub key script")
			return false
		}
		switch scriptType {
		case dogetxscript.MultiSigTy:
			return false
		default:
			return len(addresses) == 1 && requireSigs == 1
		}
	case common.BCHChain:
		scriptType, addresses, requireSigs, err := bchtxscript.ExtractPkScriptAddrs(buf, c.getChainCfgBCH())
		if err != nil {
			c.log.Err(err).Msg("fail to extract pub key script")
			return false
		}
		switch scriptType {
		case bchtxscript.MultiSigTy:
			return false

		default:
			return len(addresses) == 1 && requireSigs == 1
		}

	case common.LTCChain:
		scriptType, addresses, requireSigs, err := ltctxscript.ExtractPkScriptAddrs(buf, c.getChainCfgLTC())
		if err != nil {
			c.log.Err(err).Msg("fail to extract pub key script")
			return false
		}
		switch scriptType {
		case ltctxscript.MultiSigTy:
			return false
		default:
			return len(addresses) == 1 && requireSigs == 1
		}

	case common.BTCChain, common.ZECChain:
		// there is no specific txscript package for zcash and vaults are
		// using p2pkh only, which is compatible to btc
		scriptType, addresses, requireSigs, err := btctxscript.ExtractPkScriptAddrs(buf, c.getChainCfgBTC())
		if err != nil {
			c.log.Err(err).Msg("fail to extract pub key script")
			return false
		}
		switch scriptType {
		case btctxscript.MultiSigTy:
			return false
		default:
			return len(addresses) == 1 && requireSigs == 1
		}

	default:
		c.log.Fatal().Msg("unsupported chain")
		return false
	}
}

func (c *Client) isRBFEnabled(tx *btcjson.TxRawResult) bool {
	for _, vin := range tx.Vin {
		if vin.Sequence < (0xffffffff - 1) {
			return true
		}
	}
	return false
}

func (c *Client) getTxIn(tx *btcjson.TxRawResult, height int64, isMemPool bool, vinZeroTxs map[string]*btcjson.TxRawResult) (types.TxInItem, error) {
	txInItem, _, _, err := c.getTxInWithVaultFee(tx, height, isMemPool, vinZeroTxs, false, nil, false)
	return txInItem, err
}

func (c *Client) buildVaultTxFee(tx *btcjson.TxRawResult, minerFee uint64, minerFeeValid bool) (vaultTxFee, bool) {
	size, sizeOK := c.vaultTxSize(tx)
	if !sizeOK || !minerFeeValid {
		return vaultTxFee{}, true
	}
	return vaultTxFee{
		counted: true,
		feeSats: minerFee,
		size:    size,
	}, false
}

func (c *Client) measureVaultTxFee(tx *btcjson.TxRawResult, vinZeroTxs map[string]*btcjson.TxRawResult) (vaultTxFee, bool) {
	if _, sizeOK := c.vaultTxSize(tx); !sizeOK {
		return vaultTxFee{}, true
	}
	_, minerFee, minerFeeValid, err := c.getGasWithMinerFee(tx, false, vinZeroTxs)
	if err != nil {
		return vaultTxFee{}, true
	}
	return c.buildVaultTxFee(tx, minerFee, minerFeeValid)
}

func (c *Client) getTxInWithVaultFee(
	tx *btcjson.TxRawResult,
	height int64,
	isMemPool bool,
	vinZeroTxs map[string]*btcjson.TxRawResult,
	collectVaultFees bool,
	asgardAddrSet map[string]struct{},
	wasRequested bool,
) (types.TxInItem, vaultTxFee, bool, error) {
	if c.ignoreTx(tx, height) {
		c.log.Debug().Int64("height", height).Str("txid", tx.Hash).Msg("ignore tx not matching format")
		return types.TxInItem{}, vaultTxFee{}, false, nil
	}
	// RBF enabled transaction will not be observed until committed to block
	if c.isRBFEnabled(tx) && isMemPool {
		return types.TxInItem{}, vaultTxFee{}, false, nil
	}
	sender, err := c.getSender(tx, vinZeroTxs)
	if err != nil {
		incomplete := false
		if collectVaultFees {
			if vinZeroTxs != nil && !wasRequested && errors.Is(err, errMissingVinZeroTx) {
				// Intentionally skipped by getVinZeroTxs (non-vault dust or bad/oversized memo).
				incomplete = false
			} else if isUnresolvedSenderError(err) {
				incomplete = true
			}
		}
		return types.TxInItem{}, vaultTxFee{}, incomplete, fmt.Errorf("fail to get sender from tx: %w", err)
	}

	isSenderAsgard := false
	if collectVaultFees {
		_, isSenderAsgard = asgardAddrSet[strings.ToLower(sender)]
	}
	measureIfVault := func() (vaultTxFee, bool) {
		if !isSenderAsgard {
			return vaultTxFee{}, false
		}
		return c.measureVaultTxFee(tx, vinZeroTxs)
	}

	memo, err := c.getMemo(tx)
	if err != nil {
		vf, inc := measureIfVault()
		return types.TxInItem{}, vf, inc, fmt.Errorf("fail to get memo from tx: %w", err)
	}
	if len([]byte(memo)) > constants.MaxMemoSize {
		vf, inc := measureIfVault()
		return types.TxInItem{}, vf, inc, fmt.Errorf("memo (%s) longer than max allow length (%d)", memo, constants.MaxMemoSize)
	}
	m, err := mem.ParseMemo(common.LatestVersion, memo)
	if err != nil {
		c.log.Debug().Err(err).Str("memo", memo).Msg("fail to parse memo")
	}
	output, err := c.getOutput(sender, tx, m.IsType(mem.TxConsolidate))
	if err != nil {
		vf, inc := measureIfVault()
		if errors.Is(err, btypes.ErrFailOutputMatchCriteria) {
			c.log.Debug().Int64("height", height).Str("txid", tx.Hash).Msg("ignore tx not matching format")
			return types.TxInItem{}, vf, inc, nil
		}
		return types.TxInItem{}, vf, inc, fmt.Errorf("fail to get output from tx: %w", err)
	}

	addresses := c.getAddressesFromScriptPubKey(output.ScriptPubKey)
	toAddr := addresses[0]

	// strip BCH address prefixes
	if c.cfg.ChainID.Equals(common.BCHChain) {
		toAddr = c.stripBCHAddress(toAddr)
	}

	isInbound := c.isAsgardAddress(toAddr)
	if isInbound {
		// only inbound UTXO need to be validated against multi-sig
		if !c.isValidUTXO(output.ScriptPubKey.Hex) {
			vf, inc := measureIfVault()
			return types.TxInItem{}, vf, inc, fmt.Errorf("invalid utxo")
		}
	}
	amount, err := btcutil.NewAmount(output.Value)
	if err != nil {
		vf, inc := measureIfVault()
		return types.TxInItem{}, vf, inc, fmt.Errorf("fail to parse float64: %w", err)
	}
	amt := uint64(amount.ToUnit(btcutil.AmountSatoshi))

	gas, minerFee, minerFeeValid, err := c.getGasWithMinerFee(tx, isInbound, vinZeroTxs)
	if err != nil {
		return types.TxInItem{}, vaultTxFee{}, isSenderAsgard, fmt.Errorf("fail to get gas from tx: %w", err)
	}

	var txVaultFee vaultTxFee
	txVaultIncomplete := false
	if isSenderAsgard {
		txVaultFee, txVaultIncomplete = c.buildVaultTxFee(tx, minerFee, minerFeeValid)
	}

	return types.TxInItem{
		BlockHeight: height,
		Tx:          tx.Txid,
		Sender:      sender,
		To:          toAddr,
		Coins: common.Coins{
			common.NewCoin(c.cfg.ChainID.GetGasAsset(), cosmos.NewUint(amt)),
		},
		Memo: memo,
		Gas:  gas,
	}, txVaultFee, txVaultIncomplete, nil
}

// stripBCHAddress removes prefix on bch addresses.
func (c *Client) stripBCHAddress(addr string) string {
	split := strings.Split(addr, ":")
	if len(split) > 1 {
		return split[1]
	}
	return split[0]
}

// getVinZeroTxsForFee batch-fetches vin[0] parent transactions for observable candidates
// and any below-dust vault-input candidates. Invariant: feeOnly[i] implies requested[i].
func (c *Client) getVinZeroTxsForFee(block *btcjson.GetBlockVerboseTxResult, asgardPubKeys map[string]struct{}) (map[string]*btcjson.TxRawResult, []bool, []bool, error) {
	vinZeroTxs := make(map[string]*btcjson.TxRawResult)
	requested := make([]bool, len(block.Tx))
	feeOnly := make([]bool, len(block.Tx))
	start := time.Now()

	dustThreshold := c.cfg.ChainID.DustThreshold().Uint64()

	// create our batches
	batches := [][]string{}
	batch := []string{}
	var count, ignoreCount, failMemoSkipCount, skipDustCount int // just for debug logs
	for i := range block.Tx {
		if c.ignoreTx(&block.Tx[i], block.Height) {
			ignoreCount++
			continue
		}

		// skip if sum of vout value is under thorchain dust threshold unless vin[0] matches an Asgard pubkey
		voutSats, err := sumVoutSats(&block.Tx[i])
		isFeeOnly := false
		if err != nil {
			c.log.Error().Err(err).Str("txid", block.Tx[i].Txid).Msg("fail to sum vout sats")
		} else if voutSats < dustThreshold {
			if c.hasVaultInputCandidate(&block.Tx[i], asgardPubKeys) {
				isFeeOnly = true
			} else {
				skipDustCount++
				continue
			}
		}

		if !isFeeOnly {
			memo, err := c.getMemo(&block.Tx[i])
			if err != nil || len(memo) > constants.MaxMemoSize {
				failMemoSkipCount++
				continue
			}
		}

		requested[i] = true
		feeOnly[i] = isFeeOnly
		count++
		batch = append(batch, block.Tx[i].Vin[0].Txid)
		if len(batch) >= c.cfg.UTXO.TransactionBatchSize {
			batches = append(batches, batch)
			batch = []string{}
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}

	c.log.Debug().
		Int64("height", block.Height).
		Int("ignoreCount", ignoreCount).
		Int("failMemoSkipCount", failMemoSkipCount).
		Int("skipDustCount", skipDustCount).
		Int("count", count).
		Int("batchSize", c.cfg.UTXO.TransactionBatchSize).
		Int("batchCount", len(batches)).
		Msg("getVinZeroTxs")

	// get the vin zero txs one batch at a time
	retries := 0
	for i := 0; i < len(batches); i++ {
		results, errs, err := c.rpc.BatchGetRawTransactionVerbose(batches[i])

		// if there was no rpc error, check for any tx errors
		txErrCount := 0
		if err == nil {
			for _, txErr := range errs {
				if txErr != nil {
					err = txErr
				}
				txErrCount++
			}
		}

		// retry the batch a few times on any errors to avoid wasted work
		if err != nil {
			if retries >= 3 {
				return nil, requested, feeOnly, err
			}

			c.log.Err(err).Int("txErrCount", txErrCount).Msgf("retrying block txs batch %d", i)
			time.Sleep(time.Second)
			retries++
			i-- // retry the same batch
			continue
		}

		// add transactions to block result
		for _, tx := range results {
			vinZeroTxs[tx.Txid] = tx
		}
	}

	c.log.Debug().
		Int64("height", block.Height).
		Dur("duration", time.Since(start)).
		Msg("getVinZeroTxs complete")

	return vinZeroTxs, requested, feeOnly, nil
}

func (c *Client) extractTxs(block *btcjson.GetBlockVerboseTxResult) (types.TxIn, error) {
	txIn, _, err := c.extractTxsWithVaultFees(block, false)
	return txIn, err
}

func (c *Client) extractTxsWithVaultFees(block *btcjson.GetBlockVerboseTxResult, collectVaultFees bool) (types.TxIn, vaultFeeStats, error) {
	txIn := types.TxIn{
		Chain:   c.GetChain(),
		MemPool: false,
	}

	var vaultStats vaultFeeStats
	var asgardAddrSet map[string]struct{}
	var asgardPubKeys map[string]struct{}
	if collectVaultFees {
		snap, fresh, asgardErr := utxo.GetAsgardSnapshotCached(&c.asgardCache, c.cfg.ChainID, c.bridge, blocktime.Get())
		if asgardErr != nil {
			c.log.Warn().Err(asgardErr).Int64("height", block.Height).Msg("fail to refresh asgard snapshot for vault fee exclusion")
		}
		if asgardErr != nil || !fresh || snap == nil || len(snap.Addresses) == 0 {
			vaultStats.incomplete = true
		} else {
			asgardAddrSet = make(map[string]struct{}, len(snap.Addresses))
			for _, addr := range snap.Addresses {
				asgardAddrSet[strings.ToLower(addr.String())] = struct{}{}
			}
			asgardPubKeys = snap.PubKeyHex
		}
	}

	var vinZeroTxs map[string]*btcjson.TxRawResult
	var requested []bool
	var feeOnly []bool
	var err error
	if !c.disableVinZeroBatch {
		vinZeroTxs, requested, feeOnly, err = c.getVinZeroTxsForFee(block, asgardPubKeys)
		if err != nil {
			c.log.Error().Err(err).Msg("fail to get txid to vin zero tx, getTxIn will fan out")
		}
	}

	var txItems []*types.TxInItem
	for idx, tx := range block.Tx {
		// mempool transaction get committed to block , thus remove it from mempool cache
		c.removeFromMemPoolCache(tx.Hash)

		// Below-dust vault-input candidates bypass observation (every output is below
		// DustThreshold) and are classified solely for network-fee exclusion.
		if len(feeOnly) > idx && feeOnly[idx] {
			if collectVaultFees && !vaultStats.incomplete {
				sender, senderErr := c.getSender(&block.Tx[idx], vinZeroTxs)
				if senderErr != nil {
					if isUnresolvedSenderError(senderErr) {
						vaultStats.incomplete = true
					}
				} else if _, isVault := asgardAddrSet[strings.ToLower(sender)]; isVault {
					vf, inc := c.measureVaultTxFee(&block.Tx[idx], vinZeroTxs)
					if inc {
						vaultStats.incomplete = true
					} else {
						vaultStats.add(vf)
					}
				}
			}
			continue
		}

		wasRequested := len(requested) > idx && requested[idx]
		var txInItem types.TxInItem
		var txVaultFee vaultTxFee
		var txVaultIncomplete bool
		txInItem, txVaultFee, txVaultIncomplete, err = c.getTxInWithVaultFee(
			&block.Tx[idx],
			block.Height,
			false,
			vinZeroTxs,
			collectVaultFees && !vaultStats.incomplete,
			asgardAddrSet,
			wasRequested,
		)
		if txVaultIncomplete {
			vaultStats.incomplete = true
		} else if txVaultFee.counted {
			vaultStats.add(txVaultFee)
		}

		if err != nil {
			// expected since vouts below dust threshold are skipped for vinZeroTxs
			c.log.Debug().Str("txid", tx.Txid).Err(err).Msg("fail to get TxInItem")
			continue
		}
		if txInItem.IsEmpty() {
			continue
		}
		if txInItem.Coins.IsEmpty() {
			continue
		}
		if txInItem.Coins[0].Amount.LT(c.cfg.ChainID.DustThreshold()) {
			continue
		}
		var added bool
		added, err = c.temporalStorage.TrackObservedTx(txInItem.Tx)
		if err != nil {
			c.log.Err(err).Msgf("fail to determine whether hash(%s) had been observed before", txInItem.Tx)
		}
		if !added {
			c.log.Info().Msgf("tx: %s had been report before, ignore", txInItem.Tx)
			continue
		}
		txItems = append(txItems, &txInItem)
	}
	txIn.TxArray = txItems
	return txIn, vaultStats, nil
}

// ignoreTx checks if we can already ignore a tx according to preset rules
// Allow up to 10 Vouts with value and 2 OP_RETURN Vouts (for getMemo appending).
func (c *Client) ignoreTx(tx *btcjson.TxRawResult, height int64) bool {
	if len(tx.Vin) == 0 || len(tx.Vout) == 0 || len(tx.Vout) > 12 {
		return true
	}
	if tx.Vin[0].Txid == "" {
		return true
	}
	// LockTime <= current height doesn't affect spendability,
	// and most wallets for users doing Memoless Savers deposits automatically set LockTime to the current height.
	if tx.LockTime > uint32(height) {
		return true
	}
	countWithOutput := 0
	for _, vout := range tx.Vout {
		// analyze-ignore(float-comparison)
		if vout.Value > 0 {
			countWithOutput++
		}
	}

	// none of the output has any value
	if countWithOutput == 0 {
		return true
	}
	// there are more than ten outputs with value in them, not THORChain format
	if countWithOutput > 10 {
		return true
	}
	return false
}

// getOutput retrieve the correct output for both inbound
// outbound tx.
// logic is if sender is a vault then prefer the first Vout with value,
// else prefer the first Vout with value that's to a vault
// an exception need to be made for consolidate tx , because consolidate tx will be send from asgard back asgard itself
func (c *Client) getOutput(sender string, tx *btcjson.TxRawResult, consolidate bool) (btcjson.Vout, error) {
	isSenderAsgard := c.isAsgardAddress(sender)
	for _, vout := range tx.Vout {
		if strings.EqualFold(vout.ScriptPubKey.Type, "nulldata") {
			continue
		}
		// analyze-ignore(float-comparison)
		if vout.Value <= 0 {
			continue
		}
		addresses := c.getAddressesFromScriptPubKey(vout.ScriptPubKey)
		if len(addresses) != 1 {
			// If more than one address, ignore this Vout.
			// TODO check what we do if get multiple addresses
			continue
		}
		receiver := addresses[0]
		if c.cfg.ChainID.Equals(common.BCHChain) {
			receiver = c.stripBCHAddress(receiver)
		}
		// To be observed, either the sender or receiver must be an observed THORChain vault;
		// if the sender is a vault then assume the first Vout is the output (and a later Vout could be change).
		// If the sender isn't a vault, then do do not for instance
		// return a change address Vout as the output if before the vault-inbound Vout.
		if !isSenderAsgard && !c.isAsgardAddress(receiver) {
			continue
		}

		if consolidate && receiver == sender {
			return vout, nil
		}
		if !consolidate && receiver != sender {
			return vout, nil
		}
	}
	return btcjson.Vout{}, btypes.ErrFailOutputMatchCriteria
}

// isFromAsgard returns true if the tx is from asgard and false if not or on error.
// Since this is used to determine UTXOs used for outbounds, the risk of false negative
// is only that vault members may not find consensus on the outbound, whereas aborting
// on the error would guarantee the member is not a part of consensus. Returning a false
// negative should never be done, as it could result in members using an unconfirmed or
// dust VIN not sent by asgard in an outbound, which can be gamed by a malicious party.
func (c *Client) isFromAsgard(txid string) bool {
	fromAsgard, err := c.checkFromAsgard(txid)
	if err != nil {
		c.log.Error().Err(err).Str("txid", txid).Msg("fail to check whether tx is from asgard")
		return false
	}
	return fromAsgard
}

// checkFromAsgard reports whether txid was sent from an asgard address. It
// returns an error when it can't tell: a transaction lookup failed, or no
// asgard addresses are known. A sender that can't be determined from the
// transaction itself is not asgard.
func (c *Client) checkFromAsgard(txid string) (bool, error) {
	tx, err := c.rpc.GetRawTransactionVerbose(txid)
	if err != nil {
		return false, fmt.Errorf("fail to get tx %s: %w", txid, err)
	}
	if len(tx.Vin) == 0 || tx.Vin[0].Txid == "" {
		return false, nil
	}

	// the sender is the owner of the output vin 0 spends
	vinZeroTxID := tx.Vin[0].Txid
	vinZeroTx, err := c.rpc.GetRawTransactionVerbose(vinZeroTxID)
	if err != nil {
		return false, fmt.Errorf("fail to get vin 0 tx %s of tx %s: %w", vinZeroTxID, txid, err)
	}
	sender, err := c.getSender(tx, map[string]*btcjson.TxRawResult{vinZeroTxID: vinZeroTx})
	if err != nil {
		if isUnresolvedSenderError(err) {
			return false, fmt.Errorf("fail to get sender of tx %s: %w", txid, err)
		}
		c.log.Error().Err(err).Str("txid", txid).Msg("fail to get sender")
		return false, nil
	}

	return c.checkAsgardAddress(sender)
}

// getSender returns sender address for a btc tx, using vin:0
func (c *Client) getSender(tx *btcjson.TxRawResult, vinZeroTxs map[string]*btcjson.TxRawResult) (string, error) {
	if len(tx.Vin) == 0 {
		return "", errNoVin
	}

	var vout btcjson.Vout
	if vinZeroTxs != nil {
		vinTx, ok := vinZeroTxs[tx.Vin[0].Txid]
		if !ok || vinTx == nil {
			// if vouts are below dust this is expected, so skip log noise
			value, err := sumVoutSats(tx)
			if err != nil || value >= c.cfg.ChainID.DustThreshold().Uint64() {
				c.log.Debug().Str("txid", tx.Txid).Msg("vin zero tx not found")
			}
			return "", errMissingVinZeroTx
		}
		if uint64(tx.Vin[0].Vout) >= uint64(len(vinTx.Vout)) {
			return "", fmt.Errorf("%w: vout %d for tx %s", errVinVoutOutOfRange, tx.Vin[0].Vout, tx.Vin[0].Txid)
		}
		vout = vinTx.Vout[tx.Vin[0].Vout]
	} else {
		vinTx, err := c.rpc.GetRawTransactionVerbose(tx.Vin[0].Txid)
		if err != nil {
			return "", errVinLookupFailed
		}
		if uint64(tx.Vin[0].Vout) >= uint64(len(vinTx.Vout)) {
			return "", fmt.Errorf("%w: vout %d for tx %s", errVinVoutOutOfRange, tx.Vin[0].Vout, tx.Vin[0].Txid)
		}
		vout = vinTx.Vout[tx.Vin[0].Vout]
	}

	// Validate sender UTXO is single-sig to prevent multisig sender spoofing.
	// An attacker could create a bare multisig with [victim_pubkey, attacker_pubkey],
	// sign with their key, and have the transaction attributed to the victim
	// (since ExtractPkScriptAddrs returns addresses[0] for bare multisig).
	// P2SH/P2WSH-wrapped multisig is unaffected (returns single 3xxx/bc1q address).
	if !c.isValidUTXO(vout.ScriptPubKey.Hex) {
		return "", errNotSingleSigSender
	}

	addresses := c.getAddressesFromScriptPubKey(vout.ScriptPubKey)
	if len(addresses) == 0 {
		// Legacy P2PK scripts pass isValidUTXO, but daemons such as Litecoin Core 0.21.4
		// deliberately omit Addresses for TxoutType::PUBKEY. Asgard vaults never use P2PK,
		// so classify P2PK deterministically rather than as an unresolved RPC failure.
		if isPayToPubKeyScript(vout.ScriptPubKey.Hex) {
			return "", errPayToPubKeySender
		}
		return "", errNoAddressInVout
	}
	address := addresses[0]

	if c.cfg.ChainID.Equals(common.BCHChain) {
		address = c.stripBCHAddress(address)
	}
	return address, nil
}

func isPayToPubKeyScript(hexScript string) bool {
	buf, err := hex.DecodeString(hexScript)
	if err != nil {
		return false
	}
	return btctxscript.GetScriptClass(buf) == btctxscript.PubKeyTy
}

func (c *Client) getAddressesFromScriptPubKey(scriptPubKey btcjson.ScriptPubKeyResult) []string {
	if c.cfg.ChainID.Equals(common.BTCChain) {
		return c.getAddressesFromScriptPubKeyBTC(scriptPubKey)
	}
	return scriptPubKey.Addresses
}

// getMemo returns memo for a btc tx, using vout OP_RETURN
func (c *Client) getMemo(tx *btcjson.TxRawResult) (string, error) {
	var memo string

	if c.cfg.ChainID.Equals(common.ZECChain) {
		if len(tx.Vin) == 0 || len(tx.Vout) == 0 {
			c.log.Error().Str("txid", tx.Txid).Msg("shielded tx")
			return "", nil
		}
	}

	for _, vOut := range tx.Vout {
		switch strings.ToLower(vOut.ScriptPubKey.Type) {
		case "witness_v0_keyhash", "pubkeyhash", "nulldata":
			// do nothing
		case "nonstandard":
			// zcashd reports the synthetic segwit-style memo continuation outputs as
			// nonstandard, even though the script still disassembles to `0 <20-byte-data>`.
			if !c.cfg.ChainID.Equals(common.ZECChain) {
				continue
			}
		default:
			continue
		}

		buf, err := hex.DecodeString(vOut.ScriptPubKey.Hex)
		if err != nil {
			c.log.Err(err).Msg("fail to hex decode scriptPubKey")
			continue
		}

		var asm string
		switch c.cfg.ChainID {
		case common.DOGEChain:
			asm, err = dogetxscript.DisasmString(buf)
		case common.BCHChain:
			asm, err = bchtxscript.DisasmString(buf)
		case common.LTCChain:
			asm, err = ltctxscript.DisasmString(buf)
		case common.BTCChain:
			asm, err = btctxscript.DisasmString(buf)
		case common.ZECChain:
			asm, err = btctxscript.DisasmString(buf)

		default:
			c.log.Fatal().Msg("unsupported chain")
		}

		if err != nil {
			c.log.Err(err).Msg("fail to disasm script pubkey")
			continue
		}
		fields := strings.Fields(asm)

		if len(fields) < 2 {
			// we need at least OP_RETURN + data, or 0 + address
			continue
		}

		if fields[0] == "OP_RETURN" {
			// skip "0" field to avoid log noise
			if fields[1] == "0" {
				continue
			}

			var decoded string
			decoded, err = c.decodeHexString(fields[1])
			if err != nil {
				// silently return no memo to reduce log noise
				return "", nil
			}
			memo += decoded
			continue
		}

		// don't inspect further non OP_RETURN outputs unless we found one
		if len(memo) < constants.MaxOpReturnDataSize {
			continue
		}

		// marker can be at position >= 79 for a single / multiple OP_RETURN_
		if strings.LastIndex(memo, "^") < constants.MaxOpReturnDataSize-1 {
			// no continuation marker found
			continue
		}

		var pubkey string

		switch len(fields) {
		case 2:
			// Pay-to-witness-public-key-hash (P2WPKH) script format
			// Format: <0> <20-byte-key-hash>
			if fields[0] != "0" {
				continue
			}

			pubkey = fields[1]
		case 5:
			// Pay-to-public-key-hash (P2PKH) script format
			// Format: OP_DUP OP_HASH160 <20-byte-key-hash> OP_EQUALVERIFY OP_CHECKSIG
			requiredOps := []string{
				"OP_DUP", "OP_HASH160", fields[2],
				"OP_EQUALVERIFY", "OP_CHECKSIG",
			}

			isValidScript := true
			for i := 0; i < 4; i++ {
				if fields[i] != requiredOps[i] {
					isValidScript = false
					break
				}
			}

			if !isValidScript {
				continue
			}

			pubkey = fields[2]
		default:
			continue
		}

		// process pubkey

		// pubkey hash is ripemd-160, which is 20 bytes, 40 chars in hex
		if len(pubkey) != 40 {
			continue
		}

		// remove trailing zeros, if found
		pubkey = c.regexpRemoveTrailingZeros.ReplaceAllString(pubkey, "")

		decoded, err := c.decodeHexString(pubkey)
		if err != nil {
			// silently return no memo to reduce log noise
			return "", nil
		}
		memo += decoded

		// if pubkey has been stripped (was ending with "00") stop processing
		if len(pubkey) != 40 {
			break
		}

		// if memo > max size, stop processing
		if len(memo) >= constants.MaxMemoSize {
			break
		}
	}

	if strings.LastIndex(memo, "^") >= constants.MaxOpReturnDataSize-1 {
		memo = strings.Replace(memo, "^", "", 1)
	}

	return memo, nil
}

// decodeHexString decodes a provided hex string and returns the result
// as string or "" if the decoding failed
func (c *Client) decodeHexString(hexString string) (string, error) {
	errMsg := "fail to decode data: " + hexString

	decoded, err := hex.DecodeString(hexString)
	if err != nil {
		c.log.Debug().Err(err).Msg(errMsg)
		return "", err
	}

	// check for non alphanumeric chars
	// only allow letters: a-z A-Z, numbers, space and the following symbols:
	// !"#$%&'()*+,-./:;<=>?@[\]^_`{|}~
	for i, b := range decoded {
		if b < 0x20 || b > 0x7E {
			err := fmt.Errorf("invalid hex value at position %d: 0x%X", i, b)
			c.log.Debug().Err(err).Msg(errMsg)
			return "", err
		}
	}

	return string(decoded), nil
}

// getGasWithMinerFee returns both observation gas (counting post-OP_RETURN memo
// continuation outputs as gas on outbounds) and the exact on-chain miner fee
// (sum(vin) - sum(all vouts)). When sum(vin) < sum(all vouts) (e.g. valid ZEC
// shielded-to-transparent transactions), minerFeeValid is false while err stays
// nil so legacy observation is unchanged.
func (c *Client) getGasWithMinerFee(tx *btcjson.TxRawResult, isInbound bool, vinZeroTxs map[string]*btcjson.TxRawResult) (common.Gas, uint64, bool, error) {
	var sumVin uint64 = 0
	for _, vin := range tx.Vin {
		var vinTx *btcjson.TxRawResult
		var ok bool
		if vinZeroTxs != nil {
			vinTx, ok = vinZeroTxs[vin.Txid]
		}
		if !ok || vinTx == nil {
			var err error
			vinTx, err = c.rpc.GetRawTransactionVerbose(vin.Txid)
			if err != nil {
				return common.Gas{}, 0, false, fmt.Errorf("fail to query raw tx from node")
			}
		}
		if uint64(vin.Vout) >= uint64(len(vinTx.Vout)) {
			return common.Gas{}, 0, false, fmt.Errorf("%w: vout %d for tx %s", errVinVoutOutOfRange, vin.Vout, vin.Txid)
		}

		amount, err := btcutil.NewAmount(vinTx.Vout[vin.Vout].Value)
		if err != nil {
			return nil, 0, false, err
		}
		sumVin += uint64(amount.ToUnit(btcutil.AmountSatoshi))
	}
	var sumVout uint64 = 0
	var sumAllVout uint64 = 0
	seenNullData := false
	for _, vout := range tx.Vout {
		// Ignore all values after the first OP_RETURN on outbounds to consider the values
		// in the extra p2wpkh outputs as part of the gas and avoid insolvency.
		if !isInbound && strings.ToLower(vout.ScriptPubKey.Type) == "nulldata" {
			seenNullData = true
		}

		amount, err := btcutil.NewAmount(vout.Value)
		if err != nil {
			return nil, 0, false, err
		}
		sats := uint64(amount.ToUnit(btcutil.AmountSatoshi))
		sumAllVout += sats
		if !seenNullData {
			sumVout += sats
		}
	}
	totalGas := sumVin - sumVout
	var minerFee uint64
	minerFeeValid := sumVin >= sumAllVout
	if minerFeeValid {
		minerFee = sumVin - sumAllVout
	}
	return common.Gas{
		common.NewCoin(c.cfg.ChainID.GetGasAsset(), cosmos.NewUint(totalGas)),
	}, minerFee, minerFeeValid, nil
}

func (c *Client) getCoinbaseValue(blockHeight int64) (int64, error) {
	hash, err := c.rpc.GetBlockHash(blockHeight)
	if err != nil {
		return 0, fmt.Errorf("fail to get block verbose tx: %w", err)
	}
	// A block's content is fixed by its hash, so reuse the value computed when
	// this block was scanned instead of fetching the whole block again.
	if value, ok := c.coinbases.get(blockHeight, hash); ok {
		return value, nil
	}
	result, shielded, err := c.getBlockVerboseTxs(hash)
	if err != nil {
		return 0, fmt.Errorf("fail to get block verbose tx: %w", err)
	}
	value, err := coinbaseValue(result)
	if err != nil {
		return 0, err
	}
	return value + shielded, nil
}

// coinbaseValue returns the total transparent output value of the block's
// coinbase tx. For ZEC, getBlockVerboseTxs returns the shielded part.
func coinbaseValue(result *btcjson.GetBlockVerboseTxResult) (int64, error) {
	for _, tx := range result.Tx {
		if len(tx.Vin) == 1 && tx.Vin[0].IsCoinBase() {
			total := float64(0)
			for _, opt := range tx.Vout {
				total += opt.Value
			}
			amt, err := btcutil.NewAmount(total)
			if err != nil {
				return 0, fmt.Errorf("fail to parse amount: %w", err)
			}
			return int64(amt), nil
		}
	}
	return 0, fmt.Errorf("fail to get coinbase value")
}

// getBlockRequiredConfirmation find out how many confirmation the given txIn need to have before it can be send to THORChain
func (c *Client) getBlockRequiredConfirmation(txIn types.TxIn, height int64) (int64, error) {
	asgardAddresses, err := c.getAsgardAddress()
	if err != nil {
		c.log.Err(err).Msg("fail to get asgard addresses")
	}
	totalTxValue := txIn.GetTotalTransactionValue(c.cfg.ChainID.GetGasAsset(), asgardAddresses)
	totalFeeAndSubsidy, err := c.getCoinbaseValue(height)
	if err != nil {
		c.log.Err(err).Msgf("fail to get coinbase value")
	}
	confMul, err := utxo.GetConfMulBasisPoint(c.GetChain().String(), c.bridge)
	if err != nil {
		c.log.Err(err).Msgf("fail to get conf multiplier mimir value for %s", c.GetChain().String())
	}
	if totalFeeAndSubsidy == 0 {
		var cbValue btcutil.Amount
		cbValue, err = btcutil.NewAmount(c.cfg.ChainID.DefaultCoinbase())
		if err != nil {
			return 0, fmt.Errorf("fail to get default coinbase value: %w", err)
		}
		totalFeeAndSubsidy = int64(cbValue)
	}
	confValue := common.GetUncappedShare(confMul, cosmos.NewUint(constants.MaxBasisPts), cosmos.SafeUintFromInt64(totalFeeAndSubsidy))
	confirm := totalTxValue.Quo(confValue).Uint64()
	confirm, err = utxo.MaxConfAdjustment(confirm, c.GetChain().String(), c.bridge)
	if err != nil {
		c.log.Err(err).Msgf("fail to get max conf value adjustment for %s", c.GetChain().String())
	}
	if confirm < c.cfg.MinConfirmations {
		confirm = c.cfg.MinConfirmations
	}
	c.log.Info().Msgf("totalTxValue:%s, totalFeeAndSubsidy:%d, confirm:%d", totalTxValue, totalFeeAndSubsidy, confirm)

	return int64(confirm), nil
}
