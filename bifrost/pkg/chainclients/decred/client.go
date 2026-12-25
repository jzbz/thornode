package decred

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"sync"
	stdsync "sync/atomic"
	"time"

	"github.com/decred/dcrd/chaincfg/chainhash"
	"github.com/decred/dcrd/chaincfg/v3"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.uber.org/atomic"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/core"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/decred/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	tssp "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const (
	rpcMaxRetries = 10

	// dcrNetworkFeeHeartbeatBlocks emits aligned-height MsgNetworkFee heartbeats
	// even when Decred fees stay flat at 10 atoms/B, keeping THORChain's
	// EnableDCRChain readiness proof (ObservedNetworkFeeVoters) fresh across churns.
	// 20 Decred blocks ~= 100 minutes; aligned on fetchHeight so every validator
	// votes on the exact same height.
	dcrNetworkFeeHeartbeatBlocks int64 = 20

	// defaultVaultBackfillLookback bounds initial VaultUTXOStore backfill when a
	// validator joins mid-churn with StartBlockHeight == 0 (~30 days of 5-minute
	// Decred blocks, spanning multiple vault churns without scanning from genesis).
	defaultVaultBackfillLookback int64 = 8640
)

// Client is THORChain's Bifrost ChainClient for Decred (DCR).
//
// It wraps the decoupled pure-Go decred/rpc and decred/core packages, enforcing:
//   - Single-container dcrd --txindex (HTTPS TLS via rpc.cert) + LevelDB VaultUTXOStore + consensus gettxout
//   - Two-layer hybrid PoW/PoS VoteBits defense (Layer 1 approval-bound scanner + voting-block BlockMeta;
//     Layer 2 async 1s-bounded VoteBits finality verification inside ConfirmationCountReady)
//   - Mandatory BLAKE-256r14 address derivation, vout.Version == 0, Low-S normalization, and txscript verification
//   - Deterministic subsidy-only confirmation counting (1% PoW + 89% PoS + 10% Treasury total subsidy)
//   - Runtime-asserted hooks: GetVaultLock, OnObservedTxInDurable, SignedTxID, RetryAcceptedTxCache
type Client struct {
	logger                zerolog.Logger
	cfg                   config.BifrostChainConfiguration
	m                     *metrics.Metrics
	chain                 common.Chain
	params                *chaincfg.Params
	rpc                   *rpc.Client
	store                 *core.Store
	scanner               *core.Scanner
	finality              *core.FinalityChecker
	privateKey            *secp256k1.PrivateKey
	ksWrapper             *KeySignWrapper
	blockScanner          *blockscanner.BlockScanner
	bridge                thorclient.ThorchainBridge
	globalTxsQueue        chan<- types.TxIn
	globalErrataQueue     chan<- types.ErrataBlock
	globalNetworkFeeQueue chan<- common.NetworkFee
	nodePubKey            common.PubKey
	asgardCache           stdsync.Pointer[utxo.AsgardCache]
	tssKeySigner          *tss.KeySign
	signerCacheManager    *signercache.CacheManager
	wg                    *sync.WaitGroup
	lastFeeRate           stdsync.Uint64
	lastPostedFeeRate     stdsync.Uint64
	networkFeeLock        sync.Mutex
	signerLock            *sync.Mutex
	vaultLocks            map[string]*sync.Mutex
	txBlockLock           sync.Mutex
	backfillMu            sync.Mutex
	backfillCtx           context.Context
	backfillCancel        context.CancelFunc
	consolidateInProgress *atomic.Bool
	stopchan              chan struct{}
	stopOnce              sync.Once
}

var (
	_ chainclienttypes.ChainClient      = (*Client)(nil)
	_ blockscanner.BlockScannerFetcher  = (*Client)(nil)
	_ blockscanner.SolvencyHeightSource = (*Client)(nil)
	_ reporter.ChainClient              = (*Client)(nil)
)

// NewClient constructs a new Decred Bifrost ChainClient.
func NewClient(
	thorKeys *thorclient.Keys,
	cfg config.BifrostChainConfiguration,
	server *tssp.TssServer,
	bridge thorclient.ThorchainBridge,
	m *metrics.Metrics,
) (*Client, error) {
	logger := log.Logger.With().Str("module", "decred").Logger()
	if cfg.ChainID.IsEmpty() {
		cfg.ChainID = common.DCRChain
	}

	timeout := cfg.BlockScanner.HTTPRequestTimeout
	if timeout <= 0 {
		timeout = rpc.DefaultRPCTimeout
	}
	retries := cfg.MaxRPCRetries
	if retries <= 0 {
		retries = rpcMaxRetries
	}

	rpcClient, err := rpc.NewClient(rpc.Config{
		Host:        cfg.RPCHost,
		User:        cfg.UserName,
		Pass:        cfg.Password,
		DisableTLS:  cfg.DisableTLS,
		TLSCertPath: cfg.TLSCertPath,
		Timeout:     timeout,
		MaxRetries:  retries,
		Logger:      logger,
	})
	if err != nil {
		return nil, fmt.Errorf("fail to create decred rpc client: %w", err)
	}

	tssKm, err := tss.NewKeySign(server, bridge)
	if err != nil {
		return nil, fmt.Errorf("fail to create tss signer: %w", err)
	}

	thorPrivateKey, err := thorKeys.GetPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("fail to get THORChain private key: %w", err)
	}
	dcrPrivKey, err := getDCRPrivateKey(thorPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("fail to convert private key for DCR: %w", err)
	}
	ksWrapper, err := NewKeySignWrapper(dcrPrivKey, tssKm)
	if err != nil {
		return nil, fmt.Errorf("fail to create decred keysign wrapper: %w", err)
	}

	nodePubKey, err := getBech32AccountPubKey(dcrPrivKey)
	if err != nil {
		return nil, fmt.Errorf("fail to get node pubkey: %w", err)
	}

	params := core.ChainParams(common.CurrentChainNetwork)
	backfillCtx, backfillCancel := context.WithCancel(context.Background())
	c := &Client{
		logger:                logger,
		cfg:                   cfg,
		m:                     m,
		chain:                 cfg.ChainID,
		params:                params,
		rpc:                   rpcClient,
		privateKey:            dcrPrivKey,
		ksWrapper:             ksWrapper,
		bridge:                bridge,
		nodePubKey:            nodePubKey,
		tssKeySigner:          tssKm,
		wg:                    &sync.WaitGroup{},
		signerLock:            &sync.Mutex{},
		vaultLocks:            make(map[string]*sync.Mutex),
		backfillCtx:           backfillCtx,
		backfillCancel:        backfillCancel,
		consolidateInProgress: atomic.NewBool(false),
		stopchan:              make(chan struct{}),
	}

	minRate, maxRate := c.feeRateBounds()
	c.lastFeeRate.Store(minRate)

	var path string
	if len(c.cfg.BlockScanner.DBPath) > 0 {
		path = fmt.Sprintf("%s/%s", c.cfg.BlockScanner.DBPath, c.cfg.BlockScanner.ChainID)
	}
	storage, err := blockscanner.NewBlockScannerStorage(path, c.cfg.ScannerLevelDB)
	if err != nil {
		return nil, fmt.Errorf("fail to create blockscanner storage: %w", err)
	}

	c.store, err = core.NewStore(storage.GetInternalDb())
	if err != nil {
		return nil, fmt.Errorf("fail to create decred store: %w", err)
	}

	c.scanner, err = core.NewScanner(c.rpc, c.store, core.ScannerConfig{
		Params:               params,
		MaxReorgRescanBlocks: c.cfg.BlockScanner.MaxReorgRescanBlocks,
		MinSatsPerByte:       minRate,
		MaxSatsPerByte:       maxRate,
		MinConfirmations:     c.minConfirmations(),
		Logger:               logger,
		OnMetric:             c.incObserverError,
	}, &c.txBlockLock, func() {
		if c.finality != nil {
			c.finality.NotifyReorg()
		}
	})
	if err != nil {
		return nil, fmt.Errorf("fail to create decred core scanner: %w", err)
	}

	c.finality = core.NewFinalityChecker(c.rpc, c.store, c.scanner.CurrentHeight, &c.txBlockLock, logger)

	c.blockScanner, err = blockscanner.NewBlockScanner(c.cfg.BlockScanner, storage, m, bridge, c)
	if err != nil {
		return nil, fmt.Errorf("fail to create block scanner: %w", err)
	}

	c.signerCacheManager, err = signercache.NewSignerCacheManager(storage.GetInternalDb())
	if err != nil {
		return nil, fmt.Errorf("fail to create signer cache manager: %w", err)
	}

	return c, nil
}

// Start launches the TSS keysign worker and the approval-bound block scanner.
func (c *Client) Start(
	globalTxsQueue chan types.TxIn,
	globalErrataQueue chan types.ErrataBlock,
	globalNetworkFeeQueue chan common.NetworkFee,
	reporterDispatcher reporter.Dispatcher,
) {
	c.globalTxsQueue = globalTxsQueue
	c.globalErrataQueue = globalErrataQueue
	c.globalNetworkFeeQueue = globalNetworkFeeQueue
	c.tssKeySigner.Start()
	c.blockScanner.Start(globalTxsQueue, globalNetworkFeeQueue, reporterDispatcher)
}

// Stop gracefully halts TSS keysign, the block scanner, finality waiters, and consolidation.
func (c *Client) Stop() {
	if c.backfillCancel != nil {
		c.backfillCancel()
	}
	c.stopOnce.Do(func() {
		close(c.stopchan)
	})
	if c.finality != nil {
		c.finality.Stop()
	}
	c.blockScanner.Stop()
	c.tssKeySigner.Stop()
	c.wg.Wait()
}

// GetConfig returns the chain configuration.
func (c *Client) GetConfig() config.BifrostChainConfiguration {
	return c.cfg
}

// GetChain returns common.DCRChain.
func (c *Client) GetChain() common.Chain {
	return common.DCRChain
}

// GetHeight returns the highest PoS-approved height (max(0, tip - 1)) so the
// shared BlockScanner never scans an unvoted Decred tip block.
func (c *Client) GetHeight() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()
	return c.scanner.ApprovedHeight(ctx)
}

// GetNetworkFee returns (estimatedAverageTxSize, lastFeeRate).
func (c *Client) GetNetworkFee() (transactionSize, transactionFeeRate uint64) {
	return c.estimatedTxSize(), c.lastFeeRate.Load()
}

// GetBlockScannerHeight returns the block scanner's last scanned height.
func (c *Client) GetBlockScannerHeight() (int64, error) {
	return c.blockScanner.PreviousHeight(), nil
}

// RollbackBlockScanner rolls back the block scanner to re-observe recent blocks.
func (c *Client) RollbackBlockScanner() error {
	return c.blockScanner.RollbackToLastObserved()
}

// GetLatestTxForVault returns the latest observed inbound and broadcast txids for vault.
func (c *Client) GetLatestTxForVault(vault string) (string, string, error) {
	lastObserved, err := c.signerCacheManager.GetLatestRecordedTx(types.InboundCacheKey(vault, c.GetChain().String()))
	if err != nil {
		return "", "", err
	}
	lastBroadcasted, err := c.signerCacheManager.GetLatestRecordedTx(types.BroadcastCacheKey(vault, c.GetChain().String()))
	return lastObserved, lastBroadcasted, err
}

// IsBlockScannerHealthy reports block scanner health.
func (c *Client) IsBlockScannerHealthy() bool {
	return c.blockScanner.IsHealthy()
}

// SolvencyReportHeight labels Decred solvency reports with chainHeight because
// GetAccount reads the live consensus UTXO set rather than historical state.
func (c *Client) SolvencyReportHeight(_, chainHeight int64) int64 {
	return chainHeight
}

// GetGasEstimateForSolvency returns the solvency gas buffer (3 * txSize * feeRate).
func (c *Client) GetGasEstimateForSolvency() cosmos.Uint {
	txSize := c.estimatedTxSize()
	feeRate := c.lastFeeRate.Load()
	if feeRate == 0 && c.bridge != nil {
		netTxSize, netFeeRate, err := c.bridge.GetNetworkFee(c.cfg.ChainID)
		if err != nil {
			return cosmos.ZeroUint()
		}
		feeRate = netFeeRate
		if netTxSize > 0 {
			txSize = netTxSize
		}
	}
	return cosmos.NewUint(3 * txSize * feeRate)
}

// GetAddress derives the vault's BLAKE-256 P2PKH Decred address (Ds/Ts/Rs).
func (c *Client) GetAddress(poolPubKey common.PubKey) string {
	addr, err := poolPubKey.GetAddress(common.DCRChain)
	if err != nil {
		c.logger.Error().Err(err).Str("pool_pub_key", poolPubKey.String()).Msg("fail to get DCR pool address")
		return ""
	}
	return addr.String()
}

// GetAccount returns the live consensus-verified, PoS-approved (confirmations >= 2)
// version-0 DCR balance for pkey from VaultUTXOStore + dcrd gettxout.
func (c *Client) GetAccount(pkey common.PubKey, height *big.Int) (common.Account, error) {
	if height != nil {
		c.logger.Debug().Msg("height was provided to DCR GetAccount and will be ignored (live consensus UTXO set)")
	}
	if pkey.IsEmpty() {
		return common.Account{}, errors.New("pubkey can't be empty")
	}
	dcrAddr, err := pkey.GetAddress(common.DCRChain)
	if err != nil {
		return common.Account{}, fmt.Errorf("fail to get DCR address for pubkey(%s): %w", pkey, err)
	}
	if dcrAddr.IsEmpty() {
		return common.Account{}, fmt.Errorf("no DCR address for pubkey(%s)", pkey)
	}
	return c.GetAccountByAddress(dcrAddr.String(), nil)
}

// GetVaultAccount resolves the vault's secp256k1 key and queries its DCR balance.
// Safe for concurrent calls from THORChain's unified solvency reporter.
func (c *Client) GetVaultAccount(vault ttypes.Vault, height *big.Int) (common.Account, error) {
	pubKey, err := vault.AlgoPubKey(c.GetChain())
	if err != nil {
		return common.Account{}, err
	}
	return c.GetAccount(pubKey, height)
}

// GetAccountByAddress returns the live consensus-verified, PoS-approved
// (confirmations >= 2) version-0 DCR balance for address.
func (c *Client) GetAccountByAddress(address string, _ *big.Int) (common.Account, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()

	utxos, err := c.store.GetVerifiedUTXOs(ctx, c.rpc, address, core.MinSpendableConfirmations)
	if err != nil {
		return common.Account{}, fmt.Errorf("fail to get verified DCR UTXOs for %s: %w", address, err)
	}
	var total uint64
	for _, u := range utxos {
		if u.Value > 0 {
			total += uint64(u.Value)
		}
	}
	return common.NewAccount(0, 0, common.Coins{
		common.NewCoin(common.DCRAsset, cosmos.NewUint(total)),
	}, false), nil
}

// OnObservedTxIn updates block metadata and signer-cache records for observed transactions.
func (c *Client) OnObservedTxIn(txIn types.TxInItem, blockHeight int64) {
	if err := c.OnObservedTxInDurable(txIn, blockHeight); err != nil {
		c.logger.Err(err).Int64("height", blockHeight).Str("txid", txIn.Tx).Msg("fail to update DCR observed tx state")
	}
}

// OnObservedTxInDurable implements Observer's durableObservedTxCommitter hook
// (bifrost/observer/observe.go:93), ensuring permanent signer-cache updates reach
// LevelDB before Observer retires the deck item.
func (c *Client) OnObservedTxInDurable(txIn types.TxInItem, blockHeight int64) error {
	if _, err := chainhash.NewHashFromStr(txIn.Tx); err != nil {
		c.logger.Error().Err(err).Str("txid", txIn.Tx).Msg("invalid DCR tx hash in OnObservedTxInDurable")
		return nil
	}

	var vaultAddr string
	if !txIn.ObservedVaultPubKey.IsEmpty() {
		if addr, err := txIn.ObservedVaultPubKey.GetAddress(common.DCRChain); err == nil {
			vaultAddr = addr.String()
		}
	}
	if err := c.store.UpdateBlockMeta(blockHeight, func(bm *core.BlockMeta) {
		if vaultAddr != "" && txIn.Sender == vaultAddr {
			bm.AddSelfTransaction(txIn.Tx)
		} else {
			bm.AddCustomerTransaction(txIn.Tx)
		}
	}); err != nil {
		return fmt.Errorf("update DCR block meta at %d: %w", blockHeight, err)
	}

	m, err := mem.ParseMemo(common.LatestVersion, txIn.Memo)
	if err != nil {
		c.logger.Debug().Err(err).Str("memo", txIn.Memo).Msg("fail to parse DCR memo in OnObservedTxInDurable")
		return nil
	}
	if !m.IsOutbound() || m.GetTxID().IsEmpty() {
		return nil
	}
	return c.signerCacheManager.RecordPermanentIfCompatible(
		txIn.CacheHash(c.GetChain(), m.GetTxID().String()),
		txIn.CacheVault(c.GetChain()),
		txIn.Tx,
	)
}

// FetchMemPool scans dcrd's mempool strictly for vault-originated spends.
func (c *Client) FetchMemPool(height int64) (types.TxIn, error) {
	txIn := types.TxIn{
		Chain:   common.DCRChain,
		MemPool: true,
	}
	vaults, err := c.vaultResolver()
	if err != nil {
		return txIn, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()

	obs, err := c.scanner.FetchMemPoolVaultSpends(ctx, height, vaults)
	if err != nil {
		return txIn, err
	}
	txIn.TxArray = toTxInItems(obs)
	return txIn, nil
}

// FetchTxs scans the PoS-approved block at fetchHeight, handles voting-block
// reorgs/disapprovals, posts ErrataBlocks/rescans, reports network fees, and
// schedules UTXO consolidation when at the chain tip.
func (c *Client) FetchTxs(fetchHeight, chainHeight int64) (types.TxIn, error) {
	txIn := types.TxIn{
		Chain: common.DCRChain,
	}
	vaults, err := c.vaultResolver()
	if err != nil {
		return txIn, fmt.Errorf("fail to resolve DCR vault addresses: %w", err)
	}

	if err := c.ensureVaultsBackfilled(vaults, fetchHeight-1); err != nil {
		return txIn, fmt.Errorf("fail to backfill DCR vault UTXOs: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.rpcTimeout())
	defer cancel()

	res, err := c.scanner.FetchApprovedBlock(ctx, fetchHeight, vaults)
	if err != nil {
		return txIn, err
	}

	// Emit errata transactions discovered during PoW reorg or VoteBits disapproval.
	if len(res.ErrataTxs) > 0 && c.globalErrataQueue != nil {
		errataBlock := types.ErrataBlock{
			Height: fetchHeight,
			Txs:    make([]types.ErrataTx, 0, len(res.ErrataTxs)),
		}
		for _, e := range res.ErrataTxs {
			errataBlock.Txs = append(errataBlock.Txs, types.ErrataTx{
				TxID:  common.TxID(e.TxID),
				Chain: common.DCRChain,
			})
		}
		select {
		case c.globalErrataQueue <- errataBlock:
		case <-c.stopchan:
			return txIn, nil
		}
	}

	// Re-submit any newly discovered transactions from replacement blocks.
	if len(res.RescannedTxs) > 0 && c.globalTxsQueue != nil {
		select {
		case c.globalTxsQueue <- types.TxIn{
			Chain:   common.DCRChain,
			TxArray: toTxInItems(res.RescannedTxs),
		}:
		case <-c.stopchan:
			return txIn, nil
		}
	}

	if res.MarketFeeRate > 0 {
		c.lastFeeRate.Store(c.scanner.ClampFeeRate(res.MarketFeeRate))
	}

	if chainHeight-fetchHeight <= c.cfg.BlockScanner.ObservationFlexibilityBlocks {
		c.sendNetworkFee(fetchHeight)
	}

	txIn.TxArray = toTxInItems(res.ObservedTxs)

	if !c.consolidateInProgress.Load() && chainHeight-fetchHeight <= 1 {
		if c.consolidateInProgress.CompareAndSwap(false, true) {
			c.wg.Add(1)
			go c.consolidateUTXOs()
		}
	}

	return txIn, nil
}

// GetConfirmationCount returns the additional voted-block confirmations required
// for txIn using deterministic total Decred block subsidy (PoW + PoS + Treasury).
func (c *Client) GetConfirmationCount(txIn types.TxIn) int64 {
	if len(txIn.TxArray) == 0 || txIn.MemPool {
		return 0
	}
	blockHeight := txIn.TxArray[0].BlockHeight
	vaults, err := c.vaultResolver()
	if err != nil {
		// Fail closed: without vault list, count every tx as inbound.
		c.logger.Err(err).Msg("fail to get asgard addresses for confirmation count; failing closed")
		vaults = nil
	}

	confMul, err := utxo.GetConfMulBasisPoint(c.GetChain().String(), c.bridge)
	if err != nil {
		c.logger.Err(err).Msg("fail to get ConfMultiplierBasisPoints-DCR mimir")
	}

	var maxConf uint64
	if maxVal, mErr := c.bridge.GetMimirWithRef(constants.MimirTemplateMaxConfirmations, c.GetChain().String()); mErr == nil && maxVal > 0 {
		maxConf = uint64(maxVal)
	}

	obs := fromTxInItems(txIn.TxArray)
	confirm := c.scanner.RequiredConfirmations(obs, blockHeight, vaults, int64(confMul.Uint64()), maxConf)
	c.logger.Info().Int64("block_height", blockHeight).Int64("confirmation_required", confirm).Msg("computed DCR confirmations")
	return confirm
}

// ConfirmationCountReady enforces both approved-height depth and live Layer-2
// PoS VoteBits finality verification before Observer marks a deck item final.
// Any tx invalidated by stakeholder disapproval (even when dcrd --txindex still
// reports positive confirmations) emits an ErrataBlock and never finalizes.
func (c *Client) ConfirmationCountReady(txIn types.TxIn) bool {
	if len(txIn.TxArray) == 0 || txIn.MemPool {
		return true
	}
	blockHeight := txIn.TxArray[0].BlockHeight
	confirm := txIn.ConfirmationRequired
	if (c.scanner.CurrentHeight() - blockHeight) < confirm {
		return false
	}

	// Kick off async finality lookups concurrently before claiming results.
	for _, item := range txIn.TxArray {
		if item != nil {
			c.finality.StartTxDepth(item.Tx, item.BlockHeight)
		}
	}

	// Share a single timeout budget across the entire batch while Observer holds o.lock.
	expired := make(chan struct{})
	timer := time.AfterFunc(c.finality.LookupTimeout(), func() { close(expired) })
	defer timer.Stop()

	var errataTxs []types.ErrataTx
	allConfirmed := true
	for _, item := range txIn.TxArray {
		if item == nil {
			continue
		}
		status := c.finality.CheckObservationFinalityWithDeadline(item.Tx, item.BlockHeight, confirm, expired)
		switch status {
		case core.TxStatusConfirmed:
			continue
		case core.TxStatusErrata:
			allConfirmed = false
			errataTxs = append(errataTxs, types.ErrataTx{
				TxID:  common.TxID(item.Tx),
				Chain: common.DCRChain,
			})
		default:
			allConfirmed = false
		}
	}

	if len(errataTxs) > 0 && c.globalErrataQueue != nil {
		// Dispatch asynchronously so we never block while Observer holds o.lock.
		eb := types.ErrataBlock{Height: blockHeight, Txs: errataTxs}
		go func() {
			select {
			case c.globalErrataQueue <- eb:
			case <-c.stopchan:
			}
		}()
	}

	return allConfirmed
}

// GetVaultLock implements the runtime-asserted per-vault locker checked by
// Bifrost Signer (bifrost/signer/sign.go:169). Serializes outbound SignTx +
// BroadcastTx against consolidateUTXOs for each vault pubkey.
func (c *Client) GetVaultLock(vaultPubKey string) *sync.Mutex {
	c.signerLock.Lock()
	defer c.signerLock.Unlock()
	l, ok := c.vaultLocks[vaultPubKey]
	if !ok {
		l = &sync.Mutex{}
		c.vaultLocks[vaultPubKey] = l
	}
	return l
}

// -----------------------------------------------------------------------------
// Internal helpers
// -----------------------------------------------------------------------------

type addrSetResolver struct {
	set  map[string]struct{}
	list []string
}

func (r *addrSetResolver) IsVaultAddress(addr string) bool {
	_, ok := r.set[addr]
	return ok
}

func (r *addrSetResolver) VaultAddresses() []string {
	return r.list
}

func (c *Client) vaultResolver() (core.VaultResolver, error) {
	addrs, err := utxo.GetAsgardAddressCached(&c.asgardCache, common.DCRChain, c.bridge, constants.ThorchainBlockTime)
	if err != nil && len(addrs) == 0 {
		return nil, err
	}
	r := &addrSetResolver{
		set:  make(map[string]struct{}, len(addrs)),
		list: make([]string, 0, len(addrs)),
	}
	for _, a := range addrs {
		s := a.String()
		if s == "" {
			continue
		}
		if _, dup := r.set[s]; !dup {
			r.set[s] = struct{}{}
			r.list = append(r.list, s)
		}
	}
	return r, nil
}

// ensureVaultsBackfilled populates VaultUTXOStore once per newly-seen active vault
// address so validators joining mid-churn recover pre-join PoS-approved UTXOs
// before reporting solvency or building outbound transactions.
func (c *Client) ensureVaultsBackfilled(vaults core.VaultResolver, toApprovedHeight int64) error {
	if vaults == nil || toApprovedHeight < 1 {
		return nil
	}
	addrs := vaults.VaultAddresses()
	if len(addrs) == 0 {
		return nil
	}
	missing := make(map[string]struct{})
	for _, addr := range addrs {
		h, err := c.store.GetVaultBackfillHeight(addr)
		if err != nil {
			return fmt.Errorf("check vault backfill height for %s: %w", addr, err)
		}
		if h == 0 {
			missing[addr] = struct{}{}
		}
	}
	if len(missing) == 0 {
		return nil
	}

	c.backfillMu.Lock()
	defer c.backfillMu.Unlock()

	for addr := range missing {
		h, err := c.store.GetVaultBackfillHeight(addr)
		if err != nil {
			return fmt.Errorf("re-check vault backfill height for %s: %w", addr, err)
		}
		if h > 0 {
			delete(missing, addr)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	baseFromHeight := toApprovedHeight - defaultVaultBackfillLookback + 1
	if c.cfg.BlockScanner.StartBlockHeight > 0 {
		baseFromHeight = c.cfg.BlockScanner.StartBlockHeight
	}
	if baseFromHeight < 1 {
		baseFromHeight = 1
	}
	if baseFromHeight > toApprovedHeight {
		baseFromHeight = toApprovedHeight
	}

	// Group missing vaults by resume height so interrupted backfills continue from
	// their checkpointed height without rescanning already-indexed blocks.
	byStart := make(map[int64]map[string]struct{})
	for addr := range missing {
		startH := baseFromHeight
		prog, err := c.store.GetVaultBackfillProgress(addr)
		if err != nil {
			return fmt.Errorf("check vault backfill progress for %s: %w", addr, err)
		}
		if prog >= startH {
			if prog < toApprovedHeight {
				startH = prog + 1
			} else {
				startH = toApprovedHeight
			}
		}
		if byStart[startH] == nil {
			byStart[startH] = make(map[string]struct{})
		}
		byStart[startH][addr] = struct{}{}
	}

	starts := make([]int64, 0, len(byStart))
	for h := range byStart {
		starts = append(starts, h)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })

	timeout := c.rpcTimeout()
	if timeout < 2*time.Minute {
		timeout = 2 * time.Minute
	}
	parentCtx := c.backfillCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	for _, startH := range starts {
		group := byStart[startH]
		c.logger.Info().
			Int("vaults", len(group)).
			Int64("from_height", startH).
			Int64("to_height", toApprovedHeight).
			Msg("backfilling DCR VaultUTXOStore for newly seen vault(s)")

		if err := c.store.BackfillVaults(ctx, c.rpc, c.params, group, startH, toApprovedHeight); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) sendNetworkFee(height int64) {
	if c.globalNetworkFeeQueue == nil {
		return
	}
	feeRate := c.lastFeeRate.Load()
	if feeRate == 0 {
		feeRate, _ = c.feeRateBounds()
	}

	resolution := uint64(c.cfg.BlockScanner.GasPriceResolution)
	if resolution == 0 {
		resolution = 1
	}

	c.networkFeeLock.Lock()
	defer c.networkFeeLock.Unlock()

	lastPosted := c.lastPostedFeeRate.Load()
	heartbeat := height%dcrNetworkFeeHeartbeatBlocks == 0
	var delta uint64
	if feeRate >= lastPosted {
		delta = feeRate - lastPosted
	} else {
		delta = lastPosted - feeRate
	}
	if !heartbeat && lastPosted != 0 && delta < resolution {
		return
	}

	txSize := c.estimatedTxSize()
	c.logger.Info().
		Int64("height", height).
		Uint64("last_fee_rate", lastPosted).
		Uint64("fee_rate", feeRate).
		Uint64("tx_size", txSize).
		Bool("heartbeat", heartbeat).
		Msg("sendNetworkFee")

	select {
	case c.globalNetworkFeeQueue <- common.NetworkFee{
		Chain:           common.DCRChain,
		Height:          height,
		TransactionSize: txSize,
		TransactionRate: feeRate,
	}:
		c.lastPostedFeeRate.Store(feeRate)
	case <-c.stopchan:
	}
}

func (c *Client) estimatedTxSize() uint64 {
	if c.cfg.UTXO.EstimatedAverageTxSize > 0 {
		return c.cfg.UTXO.EstimatedAverageTxSize
	}
	return core.EstimateAverageTxSize
}

func (c *Client) minConfirmations() int64 {
	if c.cfg.MinConfirmations > 0 {
		return int64(c.cfg.MinConfirmations)
	}
	return core.DefaultMinConfirmations
}

func (c *Client) feeRateBounds() (uint64, uint64) {
	minRate := core.DefaultMinSatsPerByte
	if c.cfg.UTXO.MinSatsPerVByte > 0 {
		minRate = uint64(c.cfg.UTXO.MinSatsPerVByte)
	}
	maxRate := core.DefaultMaxSatsPerByte
	if c.cfg.UTXO.MaxSatsPerVByte > 0 {
		maxRate = uint64(c.cfg.UTXO.MaxSatsPerVByte)
	}
	if maxRate < minRate {
		maxRate = minRate
	}
	return minRate, maxRate
}

func (c *Client) rpcTimeout() time.Duration {
	if c.cfg.BlockScanner.HTTPRequestTimeout > 0 {
		return c.cfg.BlockScanner.HTTPRequestTimeout
	}
	return rpc.DefaultRPCTimeout
}

func (c *Client) incObserverError(name string) {
	if c.m == nil {
		return
	}
	if counter := c.m.GetCounterVec(metrics.ObserverError); counter != nil {
		counter.WithLabelValues(name, common.DCRChain.String()).Inc()
	}
}

func (c *Client) incSignerError(name string) {
	if c.m == nil {
		return
	}
	if counter := c.m.GetCounterVec(metrics.SignerError); counter != nil {
		counter.WithLabelValues(name, common.DCRChain.String()).Inc()
	}
}

func (c *Client) countPartyNotFormed() {
	if c.m == nil {
		return
	}
	if counter := c.m.GetCounterVec(metrics.UTXOKeysignPartyNotFormed); counter != nil {
		counter.WithLabelValues(common.DCRChain.String()).Inc()
	}
}

func toTxInItems(obs []core.ObservedTx) []*types.TxInItem {
	if len(obs) == 0 {
		return nil
	}
	items := make([]*types.TxInItem, 0, len(obs))
	for _, o := range obs {
		items = append(items, &types.TxInItem{
			BlockHeight: o.BlockHeight,
			Tx:          o.Tx,
			Sender:      o.Sender,
			To:          o.To,
			Coins:       o.Coins,
			Memo:        o.Memo,
			Gas:         o.Gas,
		})
	}
	return items
}

func fromTxInItems(items []*types.TxInItem) []core.ObservedTx {
	out := make([]core.ObservedTx, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, core.ObservedTx{
			BlockHeight: item.BlockHeight,
			Tx:          item.Tx,
			Sender:      item.Sender,
			To:          item.To,
			Coins:       item.Coins,
			Memo:        item.Memo,
			Gas:         item.Gas,
		})
	}
	return out
}
