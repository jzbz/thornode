package signer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdktypes "github.com/cosmos/cosmos-sdk/types"

	"github.com/btcsuite/btcd/btcec"
	"github.com/cenkalti/backoff"
	"github.com/hashicorp/go-multierror"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	tssp "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"

	"gitlab.com/thorchain/thornode/v3/app"
	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/observer"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signing"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Signer will pull the tx out from thorchain and then forward it to chain
type Signer struct {
	// migrateGate caches the MIGRATE window gate for one THORChain height
	// (see migrateWindowState).
	migrateGate migrateGateCache

	logger                zerolog.Logger
	cfg                   config.Bifrost
	wg                    *sync.WaitGroup
	thorchainBridge       thorclient.ThorchainBridge
	stopChan              chan struct{}
	blockScanner          *blockscanner.BlockScanner
	thorchainBlockScanner *ThorchainBlockScan
	chains                map[common.Chain]chainclients.ChainClient
	storage               SignerStorage
	m                     *metrics.Metrics
	errCounter            *prometheus.CounterVec
	tssKeygen             keygenGenerator
	tssServer             *tssp.TssServer
	pubkeyMgr             pubkeymanager.PubKeyValidator
	constantsProvider     *ConstantsProvider
	localPubKeyECDSA      common.PubKey
	localPubKeyEDDSA      common.PubKey
	tssKeysignMetricMgr   *metrics.TssKeysignMetricMgr
	observer              signerObserver
	pipeline              *pipeline
	// Serializes local admission by payment across vaults, including workers
	// still finishing after the signer's timeout.
	activePayments sync.Map // CacheHash -> struct{}
	// Only this process knows which submissions returned an uncertain
	// result. After a restart every pending record is cache repair only.
	liveSubmissions sync.Map // queue key -> signed transaction ID
	// The normal keygen consumer is serial, but scheduled retries re-enter from
	// independent goroutines. Signer-owned admission prevents a retry or replayed
	// delivery from starting a second XMR sidecar DKG while one is already active.
	xmrKeygen xmrKeygenSlot
	// Waiting workers are joined before signer resources close. The mutex makes
	// worker admission and shutdown atomic; it is never held during an RPC.
	keygenWorkerMu sync.Mutex
	keygenWorkerWG sync.WaitGroup
	keygenRetries  sync.Map // keygenRetryID -> *keygenRetry
}

// keygenGenerator is the ordinary TSS execution boundary. Keeping its narrow
// contract explicit lets retry tests observe real dispatch without a network DKG.
type keygenGenerator interface {
	GenerateNewKey(int64, common.PubKeys) (common.PubKeySet, []ttypes.Blame, error)
}

// signerObserver keeps readiness and signed observations on one owner.
type signerObserver interface {
	ObserveSigned(types.TxIn)
	IsChainClientStarted(common.Chain) bool
}

type pendingKeygenBroadcast struct {
	height               int64
	poolPk               common.PubKey
	secp256k1Signature   []byte
	blame                []ttypes.Blame
	input                common.PubKeys
	keygenType           ttypes.KeygenType
	chains               common.Chains
	keygenTime           int64
	poolPubKeyEddsa      common.PubKey
	poolPubKeyFrost      common.PubKey
	frostKeyshareHex     string
	observedMoneroHeight int64
}

// keygenCheckBridge suppresses signer filtering for the self-check signature
// because the new key has not been saved into a vault policy yet.
type keygenCheckBridge struct {
	thorclient.ThorchainBridge
}

// GetKeysignPolicy returns an empty policy so go-tss falls back to the local
// keygen membership for the pre-vault check signature.
func (b keygenCheckBridge) GetKeysignPolicy(common.PubKey, int64) (thorclient.KeysignPolicy, error) {
	return thorclient.KeysignPolicy{}, nil
}

type keygenBackups struct {
	keyshares      []byte
	keysharesEddsa []byte
	keysharesFrost []byte
}

var (
	encryptKeysharesFn    = tss.EncryptKeyshares
	encryptRawKeysharesFn = tss.EncryptRawKeyshares
	keygenNowFn           = time.Now
)

const secp256k1VerificationSignatureTimeout = tss.RemoteSignTimeout + 30*time.Second

// txOutLocker owns a payment-specific sign-and-broadcast boundary. The returned
// release function must also retire any per-attempt lock bookkeeping.
type txOutLocker interface {
	LockTxOut(tx types.TxOutItem) func()
}

// These clients can protect a possibly submitted payment using its signed
// bytes alone, without broadcasting or reporting an observation on restart.
type acceptedTxCacheRecorder interface {
	SignedTxID(signed []byte) (string, error)
	RetryAcceptedTxCache(tx types.TxOutItem, signed []byte, acceptedID string) error
}

func lockChainTxOut(chain chainclients.ChainClient, tx types.TxOutItem) func() {
	if lockable, ok := chain.(txOutLocker); ok {
		return lockable.LockTxOut(tx)
	}
	if lock := chainVaultLock(chain, chainVaultLockKey(chain, tx)); lock != nil {
		lock.Lock()
		return lock.Unlock
	}
	return func() {}
}

type vaultLocker interface {
	GetVaultLock(vaultPubKey string) *sync.Mutex
}

type vaultLockKeyResolver interface {
	GetVaultLockKey(tx types.TxOutItem) string
}

func chainVaultLock(chain chainclients.ChainClient, vaultPubKey string) *sync.Mutex {
	lockable, ok := chain.(vaultLocker)
	if !ok {
		return nil
	}
	return lockable.GetVaultLock(vaultPubKey)
}

func chainVaultLockKey(chain chainclients.ChainClient, tx types.TxOutItem) string {
	resolver, ok := chain.(vaultLockKeyResolver)
	if !ok {
		return tx.VaultPubKey.String()
	}
	key := strings.TrimSpace(resolver.GetVaultLockKey(tx))
	if key == "" {
		return tx.VaultPubKey.String()
	}
	return key
}

func txOutItemEqualsIgnoringGas(a, b types.TxOutItem) bool {
	a.MaxGas = b.MaxGas
	a.GasRate = b.GasRate
	return a.Equals(b)
}

func txOutItemGasChanged(a, b types.TxOutItem) bool {
	return a.GasRate != b.GasRate || !a.MaxGas.Equals(b.MaxGas)
}

// NewSigner create a new instance of signer
func NewSigner(cfg config.Bifrost,
	thorchainBridge thorclient.ThorchainBridge,
	thorKeys *thorclient.Keys,
	pubkeyMgr pubkeymanager.PubKeyValidator,
	tssServer *tssp.TssServer,
	chains map[common.Chain]chainclients.ChainClient,
	m *metrics.Metrics,
	tssKeysignMetricMgr *metrics.TssKeysignMetricMgr,
	obs *observer.Observer,
) (*Signer, error) {
	storage, err := NewSignerStore(cfg.Signer.SignerDbPath, cfg.Signer.LevelDB, thorchainBridge.GetConfig().SignerPasswd)
	if err != nil {
		return nil, fmt.Errorf("fail to create thorchain scan storage: %w", err)
	}
	if tssKeysignMetricMgr == nil {
		return nil, fmt.Errorf("fail to create signer , tss keysign metric manager is nil")
	}
	var na *ttypes.NodeAccount
	for i := 0; i < 300; i++ { // wait for 5 min before timing out
		var signerAddr sdktypes.AccAddress
		signerAddr, err = thorKeys.GetSignerInfo().GetAddress()
		if err != nil {
			return nil, fmt.Errorf("failed to get address from thorKeys signer: %w", err)
		}
		na, err = thorchainBridge.GetNodeAccount(signerAddr.String())
		if err != nil {
			return nil, fmt.Errorf("fail to get node account from thorchain,err:%w", err)
		}

		if !na.PubKeySet.Secp256k1.IsEmpty() {
			break
		}
		time.Sleep(constants.ThorchainBlockTime)
		log.Info().Msg("Waiting for node account to be registered...")
	}

	if na.PubKeySet.Secp256k1.IsEmpty() {
		return nil, fmt.Errorf("unable to find pubkey for this node account. exiting... ")
	}
	pubkeyMgr.AddNodePubKey(na.PubKeySet.Secp256k1, common.SigningAlgoSecp256k1)

	if !na.PubKeySet.Ed25519.IsEmpty() {
		pubkeyMgr.AddNodePubKey(na.PubKeySet.Ed25519, common.SigningAlgoEd25519)
	}

	cfg.Signer.BlockScanner.ChainID = common.THORChain // hard code to thorchain

	// Create pubkey manager and add our private key
	thorchainBlockScanner, err := NewThorchainBlockScan(cfg.Signer.BlockScanner, storage, thorchainBridge, m, pubkeyMgr)
	if err != nil {
		return nil, fmt.Errorf("fail to create thorchain block scan: %w", err)
	}

	blockScanner, err := blockscanner.NewBlockScanner(cfg.Signer.BlockScanner, storage, m, thorchainBridge, thorchainBlockScanner)
	if err != nil {
		return nil, fmt.Errorf("fail to create block scanner: %w", err)
	}

	kg, err := tss.NewTssKeyGen(thorKeys, tssServer, thorchainBridge)
	if err != nil {
		return nil, fmt.Errorf("fail to create Tss Key gen,err:%w", err)
	}
	constantProvider := NewConstantsProvider(thorchainBridge)
	return &Signer{
		logger:                log.With().Str("module", "signer").Logger(),
		cfg:                   cfg,
		wg:                    &sync.WaitGroup{},
		stopChan:              make(chan struct{}),
		blockScanner:          blockScanner,
		thorchainBlockScanner: thorchainBlockScanner,
		chains:                chains,
		m:                     m,
		storage:               storage,
		errCounter:            m.GetCounterVec(metrics.SignerError),
		pubkeyMgr:             pubkeyMgr,
		thorchainBridge:       thorchainBridge,
		tssKeygen:             kg,
		tssServer:             tssServer,
		constantsProvider:     constantProvider,
		localPubKeyECDSA:      na.PubKeySet.Secp256k1,
		localPubKeyEDDSA:      na.PubKeySet.Ed25519,
		tssKeysignMetricMgr:   tssKeysignMetricMgr,
		observer:              obs,
	}, nil
}

func (s *Signer) getChain(chainID common.Chain) (chainclients.ChainClient, error) {
	chain, ok := s.chains[chainID]
	if !ok {
		s.logger.Debug().Str("chain", chainID.String()).Msg("is not supported yet")
		return nil, errors.New("not supported")
	}
	return chain, nil
}

// Start signer process
func (s *Signer) Start() error {
	s.wg.Add(1)
	go s.processTxnOut(s.thorchainBlockScanner.GetTxOutMessages(), 1)

	s.wg.Add(1)
	go s.processKeygen(s.thorchainBlockScanner.GetKeygenMessages())

	s.wg.Add(1)
	go s.signTransactions()

	s.blockScanner.Start(nil, nil, nil)
	return nil
}

func (s *Signer) shouldSign(tx types.TxOutItem) bool {
	return s.pubkeyMgr.HasPubKey(tx.VaultPubKey) ||
		s.pubkeyMgr.HasPubKey(tx.VaultPubKeyEddsa) ||
		s.pubkeyMgr.HasPubKey(tx.VaultPubKeyFrost)
}

// withObservedAggregator fills the aggregator fields of a stored sign-time
// observation that lacks them, as one persisted before the EVM clients carried
// them does, so retrying that broadcast after an upgrade does not post an
// observation THORNode cannot match to the aggregator outbound.
func withObservedAggregator(obs *types.TxInItem, tx types.TxOutItem) *types.TxInItem {
	if obs == nil || tx.Aggregator == "" || obs.Aggregator != "" {
		return obs
	}
	filled := *obs
	filled.Aggregator, filled.AggregatorTarget, filled.AggregatorTargetLimit = tx.ObservedAggregator()
	return &filled
}

func (s *Signer) shouldAutoObserve(tx types.TxOutItem) bool {
	// Monero outbounds need sign-time observation even when global auto-observe is disabled.
	// The chain scanner can later see the mined tx as an incoming change output, which is
	// insufficient to attribute the scheduled outbound on THORChain.
	if tx.Chain.Equals(common.XMRChain) {
		return true
	}

	// Memoless outbounds are intentionally broadcast without the canonical memo on-chain.
	// The signer still has OriginalMemo, so submit the observation directly instead of
	// waiting for a scanner observation that cannot reconstruct the inbound linkage.
	return s.cfg.Signer.AutoObserve || (tx.Memo == "" && tx.OriginalMemo != "")
}

// signTransactions - looks for work to do by getting a list of all unsigned
// transactions stored in the storage
func (s *Signer) signTransactions() {
	s.logger.Info().Msg("start to sign transactions")
	defer s.logger.Info().Msg("stop to sign transactions")
	defer s.wg.Done()
	for {
		select {
		case <-s.stopChan:
			return
		default:
			// When THORChain is catching up , bifrost might get stale data from thornode , thus it shall pause signing
			catchingUp, err := s.thorchainBridge.IsCatchingUp()
			if err != nil {
				s.logger.Error().Err(err).Msg("fail to get thorchain sync status")
				time.Sleep(constants.ThorchainBlockTime)
				break // this will break select
			}
			if !catchingUp {
				s.processTransactions()
			}
			time.Sleep(1 * time.Second)
		}
	}
}

func runWithContext(ctx context.Context, fn func() ([]byte, *types.TxInItem, error)) ([]byte, *types.TxInItem, error) {
	ch := make(chan error, 1)
	var checkpoint []byte
	var txIn *types.TxInItem
	go func() {
		var err error
		checkpoint, txIn, err = fn()
		ch <- err
	}()
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case err := <-ch:
		return checkpoint, txIn, err
	}
}

func (s *Signer) processTransactions() {
	signerConcurrency, err := s.thorchainBridge.GetMimir(constants.SignerConcurrency.String())
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to get signer concurrency mimir")
		return
	}

	// default to 10 if unset
	if signerConcurrency <= 0 {
		signerConcurrency = 10
	}

	// if previously set to different concurrency, drain existing signings
	if s.pipeline != nil && s.pipeline.concurrency != signerConcurrency {
		s.pipeline.Wait()
		s.pipeline = nil
	}

	// if not set, or set to different concurrency, create new pipeline
	if s.pipeline == nil {
		s.pipeline, err = newPipeline(signerConcurrency)
		if err != nil {
			s.logger.Error().Err(err).Msg("fail to create new pipeline")
			return
		}
	}

	// process transactions
	s.pipeline.SpawnSignings(s, s.thorchainBridge)
}

// processTxnOut processes outbound TxOuts and save them to storage
func (s *Signer) processTxnOut(ch <-chan types.TxOut, idx int) {
	s.logger.Info().Int("idx", idx).Msg("start to process tx out")
	defer s.logger.Info().Int("idx", idx).Msg("stop to process tx out")
	defer s.wg.Done()
	for {
		select {
		case <-s.stopChan:
			return
		case txOut, more := <-ch:
			if !more {
				return
			}
			s.logger.Info().Msgf("Received a TxOut Array of %v from the Thorchain", txOut)
			if err := s.storeTxOut(txOut); err != nil {
				s.logger.Error().Err(err).Msg("fail to save tx out items to storage")
			}
		}
	}
}

// storeTxOut filters fresh impossible XMR attempts before they enter the signing
// queue. Rescheduled obligations are checked anew; nothing is marked paid on
// THORChain. Existing records, including recovery artifacts, are never replaced
// by an XMR redelivery.
func (s *Signer) storeTxOut(txOut types.TxOut) error {
	items := make([]TxOutStoreItem, 0, len(txOut.TxArray))
	var storeErrors []error
	for i, tx := range txOut.TxArray {
		item := NewTxOutStoreItem(txOut.Height, tx.TxOutItem(txOut.Height), int64(i))
		if item.TxOutItem.Chain.Equals(common.XMRChain) {
			existing, err := s.storage.Get(item.Key())
			if err != nil {
				// An unreadable record may contain recovery evidence. Leave it
				// untouched, but do not prevent the other attempts from being
				// saved. Nothing is marked paid: a missing attempt can return
				// through THORChain rescheduling or redelivery after recovery.
				storeErrors = append(storeErrors, fmt.Errorf("read XMR signer record %s: %w", item.Key(), err))
				continue
			}
			if existing.RetrievalKey != "" {
				continue
			}
			if admission, ok := s.chains[common.XMRChain].(interface {
				CanSkipUnsupportedXMRDestination(types.TxOutItem) (bool, error)
			}); ok {
				skip, checkErr := admission.CanSkipUnsupportedXMRDestination(item.TxOutItem)
				if checkErr != nil {
					s.logger.Warn().Err(checkErr).Msg("retaining XMR attempt while admission state is unknown")
				} else if skip {
					continue
				}
			}
		}
		items = append(items, item)
	}
	if len(items) > 0 {
		storeErrors = append(storeErrors, s.storage.Batch(items))
	}
	return errors.Join(storeErrors...)
}

func (s *Signer) processKeygen(ch <-chan ttypes.KeygenBlock) {
	s.logger.Info().Msg("start to process keygen")
	defer s.logger.Info().Msg("stop to process keygen")
	defer s.wg.Done()
	for {
		select {
		case <-s.stopChan:
			return
		case keygenBlock, more := <-ch:
			if !more {
				return
			}
			s.logger.Info().Interface("keygenBlock", keygenBlock).Msg("received a keygen block from thorchain")
			s.processKeygenBlock(keygenBlock)
		}
	}
}

// scheduleKeygenRetry retains unknown policy for all keygen types, including
// Asgard. This is shared retry behavior, not an XMR-only execution gate.
func (s *Signer) scheduleKeygenRetry(keygenBlock ttypes.KeygenBlock, keygenReq ttypes.Keygen) bool {
	if s.isStopped() {
		return false
	}
	retry := &keygenRetry{block: keygenBlock, keygen: keygenReq}
	id := retryID(keygenBlock, keygenReq)
	if _, loaded := s.keygenRetries.LoadOrStore(id, retry); loaded {
		return true // One waiting worker already owns this retry intent.
	}
	finished, err := s.prepareKeygenRetry(retry)
	if finished {
		s.keygenRetries.CompareAndDelete(id, retry)
		return false
	}
	if err != nil {
		s.logger.Warn().Err(err).Msg("retaining keygen retry while policy is unavailable")
	}
	targetRetryHeight := retry.targetHeight
	if !s.startKeygenWorker(func() {
		defer s.keygenRetries.CompareAndDelete(id, retry)
		ticker := blocktime.NewTicker()
		defer ticker.Stop()
		for {
			select {
			case <-s.stopChan:
				return
			case <-ticker.C:
				if retry.targetHeight == 0 {
					finished, err := s.prepareKeygenRetry(retry)
					if finished {
						return
					}
					if err != nil {
						continue
					}
				}
				if s.tryKeygenRetry(retry) {
					return
				}
			}
		}
	}) {
		s.keygenRetries.CompareAndDelete(id, retry)
		return false
	}

	s.logger.Info().
		Interface("keygenBlock", keygenBlock).
		Int64("retryHeight", targetRetryHeight).
		Msg("scheduled keygen retry")

	return true
}

func singleKeygenBlock(height int64, keygen ttypes.Keygen) ttypes.KeygenBlock {
	return ttypes.KeygenBlock{
		Height:  height,
		Keygens: []ttypes.Keygen{keygen},
	}
}

// orderedKeygensForProcessing returns a stable copy ordered by ceremony risk;
// XMR/FROST keygen enters its sidecar DKG before regular keygen backup work.
func orderedKeygensForProcessing(keygens []ttypes.Keygen) []ttypes.Keygen {
	ordered := append([]ttypes.Keygen(nil), keygens...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return keygenProcessingPriority(ordered[i].Type) < keygenProcessingPriority(ordered[j].Type)
	})
	return ordered
}

// keygenProcessingPriority ranks keygen types by how sensitive they are to
// startup delay in the current block.
func keygenProcessingPriority(keygenType ttypes.KeygenType) int {
	// A churn block can contain both regular Asgard keygen and XMR/FROST
	// monovault keygen. Run XMR first so all nodes enter the sidecar DKG
	// ceremony before regular keygen self-check signing or keyshare backup work
	// can delay one participant long enough to make the FROST ceremony timeout.
	if keygenType == ttypes.KeygenType_XMRMonovaultKeygen {
		return 0
	}
	return 1
}

func (s *Signer) processKeygenBlock(keygenBlock ttypes.KeygenBlock) {
	s.logger.Info().Interface("keygenBlock", keygenBlock).Msg("processing keygen block")

	// Process XMR/FROST keygens before regular TSS keygens so every node enters
	// the sidecar ceremony before regular keygen self-checks can delay a leader.
	for _, keygenReq := range orderedKeygensForProcessing(keygenBlock.Keygens) {
		s.processKeygenRequest(keygenBlock, keygenReq)
	}
}

// processKeygenRequest is the execution choke point for one keygen request.
// XMR ownership remains held through result construction and broadcast, while
// non-XMR requests retain the existing direct path without guard contention.
func (s *Signer) processKeygenRequest(keygenBlock ttypes.KeygenBlock, keygenReq ttypes.Keygen) {
	if keygenReq.Type != ttypes.KeygenType_XMRMonovaultKeygen {
		s.runKeygenRequest(keygenBlock, keygenReq)
		return
	}
	s.processXMRKeygenRequest(keygenBlock, keygenReq, false)
}

// processXMRKeygenRequest admits once and transfers only the admitted
// continuation when policy is unavailable. Retry context survives that wait.
func (s *Signer) processXMRKeygenRequest(keygenBlock ttypes.KeygenBlock, keygenReq ttypes.Keygen, retry bool) {
	current, disposition := s.xmrKeygen.admit(keygenBlock.Height, keygenReq, retry)
	if current == nil {
		s.logger.Warn().Int64("keygen_height", keygenBlock.Height).
			Stringer("keygen_id", keygenReq.ID).Str("disposition", disposition).
			Msg("XMR monovault keygen admission")
		return
	}
	if current = s.runAdmittedXMRKeygen(current); current != nil {
		// Transfer the admitted slot, not a new admission. Returning here leaves
		// finishAndPromote to the worker and lets the consumer process Asgard.
		if !s.startKeygenWorker(func() { s.retainXMRKeygen(current) }) {
			s.runAdmittedXMRKeygen(current) // Shutdown drains ownership without DKG.
		}
	}
}

// runKeygenRequest executes an admitted request through result broadcast.
// All returns come back to the admission loop, which releases or transfers XMR
// ownership even when execution fails or the next attempt is halted.
func (s *Signer) runKeygenRequest(keygenBlock ttypes.KeygenBlock, keygenReq ttypes.Keygen) {
	keygenChains := s.keygenChainsForType(keygenReq.Type)
	go s.warnOnChainsMissingFromKeygen(keygenChains, keygenReq.Type)
	var keygenStart time.Time
	var pubKey common.PubKeySet
	var blame []ttypes.Blame
	var frostPubKey common.PubKey
	var frostKeyshareHex string
	var observedMoneroHeight int64
	var err error
	var secp256k1Sig []byte

	switch keygenReq.Type {
	case ttypes.KeygenType_XMRMonovaultKeygen:
		keygenStart = keygenNowFn()
		pubKey.Ed25519, frostPubKey, frostKeyshareHex, observedMoneroHeight, err = s.runCustomKeygenHooks(
			keygenChains,
			keygenReq.GetMembers().Strings(),
			keygenBlock.Height,
			common.EmptyPubKey,
			common.EmptyPubKey,
		)
		if err != nil {
			s.errCounter.WithLabelValues("fail_custom_keygen_hook", "").Inc()
			s.logger.Error().Err(err).Interface("keygenBlock", keygenBlock).Msg("xmr monovault keygen hooks failed")
			if s.scheduleKeygenRetry(keygenBlock, keygenReq) {
				return
			}
			s.logger.Error().Interface("keygen", keygenReq).Msg("done with keygen retries after xmr monovault keygen failure")
			return
		}
		if pubKey.Ed25519.IsEmpty() {
			pubKey.Ed25519 = frostPubKey
		}
		if frostPubKey.IsEmpty() {
			frostPubKey = pubKey.Ed25519
		}
		pubKey.Secp256k1 = frostPubKey
	default:
		keygenStart = keygenNowFn()
		pubKey, blame, err = s.tssKeygen.GenerateNewKey(keygenBlock.Height, keygenReq.GetMembers())
		if len(blame) > 0 {
			for _, b := range blame {
				s.logger.Error().
					Str("reason", b.FailReason).
					Interface("nodes", b.BlameNodes).
					Msg("keygen blame")
			}
		}
		if err != nil {
			s.errCounter.WithLabelValues("fail_to_keygen_pubkey", "").Inc()
			s.logger.Error().Err(err).Msg("fail to generate new pubkey")
		}

		// re-enqueue the keygen block to retry if we failed to generate a key
		if pubKey.Secp256k1.IsEmpty() || pubKey.Ed25519.IsEmpty() {
			if s.scheduleKeygenRetry(keygenBlock, keygenReq) {
				return
			}
			s.logger.Error().Interface("keygen", keygenReq).Msg("done with keygen retries")
			return
		}

		// Give chain clients with custom keygen logic a chance to initialize chain-specific
		// signer state (for example Monero multisig address mapping) before keygen is finalized.
		pubKey.Ed25519, frostPubKey, frostKeyshareHex, observedMoneroHeight, err = s.runCustomKeygenHooks(
			keygenChains,
			keygenReq.GetMembers().Strings(),
			keygenBlock.Height,
			pubKey.Secp256k1,
			pubKey.Ed25519,
		)
		if err != nil {
			s.errCounter.WithLabelValues("fail_custom_keygen_hook", "").Inc()
			s.logger.Error().Err(err).Interface("keygenBlock", keygenBlock).Msg("custom keygen hooks failed")
			if s.scheduleKeygenRetry(keygenBlock, keygenReq) {
				return
			}
			s.logger.Error().Interface("keygen", keygenReq).Msg("done with keygen retries after custom keygen hook failure")
			return
		}

		// generate a verification signature to ensure we can sign with the new key
		secp256k1Sig = s.secp256k1VerificationSignature(pubKey.Secp256k1, keygenBlock.Height)
	}
	keygenTime := keygenNowFn().Sub(keygenStart).Milliseconds()

	if pubKey.Secp256k1.IsEmpty() || pubKey.Ed25519.IsEmpty() {
		if s.scheduleKeygenRetry(keygenBlock, keygenReq) {
			return
		}
		s.logger.Error().Interface("keygen", keygenReq).Msg("done with keygen retries after empty keygen result")
		return
	}

	s.flushPendingKeygenBroadcasts([]pendingKeygenBroadcast{{
		height:               keygenBlock.Height,
		poolPk:               pubKey.Secp256k1,
		secp256k1Signature:   secp256k1Sig,
		blame:                blame,
		input:                keygenReq.GetMembers(),
		keygenType:           keygenReq.Type,
		chains:               keygenChains,
		keygenTime:           keygenTime,
		poolPubKeyEddsa:      pubKey.Ed25519,
		poolPubKeyFrost:      frostPubKey,
		frostKeyshareHex:     frostKeyshareHex,
		observedMoneroHeight: observedMoneroHeight,
	}})
}

// xmrMonovaultKeygenAllowed is Bifrost's execution-side keygen gate. The
// temporary enable Mimir makes rollout opt-in; only then is the independently
// operable halt checked. It covers records already delivered to Bifrost and
// local retry re-entry without changing THORNode's scheduling behavior. Every
// unknown or unavailable enable state fails closed for execution; the error
// return lets admission retain the request instead of treating it as a halt.
func (s *Signer) xmrMonovaultKeygenAllowed(keygenHeight int64) (bool, error) {
	enabled, err := s.thorchainBridge.GetMimir(constants.MimirKeyEnableMonovaultKeygen)
	if err != nil {
		s.logger.Error().
			Err(err).
			Int64("keygen_height", keygenHeight).
			Msg("skipping XMR monovault keygen: unable to verify EnableMonovaultKeygen")
		return false, err
	}
	if enabled <= 0 {
		s.logger.Info().
			Int64("keygen_height", keygenHeight).
			Int64("enable_mimir", enabled).
			Msg("skipping XMR monovault keygen: EnableMonovaultKeygen is not active")
		return false, nil
	}

	halt, err := s.thorchainBridge.GetMimir(constants.MimirKeyHaltMonovaultKeygen)
	if err != nil {
		s.logger.Error().
			Err(err).
			Int64("keygen_height", keygenHeight).
			Msg("skipping XMR monovault keygen: unable to verify HaltMonovaultKeygen")
		return false, err
	}
	if halt <= 0 {
		return true, nil
	}

	currentHeight, err := s.keygenCurrentHeight(keygenHeight)
	if err != nil {
		s.logger.Error().
			Err(err).
			Int64("keygen_height", keygenHeight).
			Int64("halt_mimir", halt).
			Int64("current_height", currentHeight).
			Msg("skipping XMR monovault keygen: unable to verify halt activation height")
		return false, err
	}
	if halt <= currentHeight {
		s.logger.Warn().
			Int64("keygen_height", keygenHeight).
			Int64("halt_mimir", halt).
			Int64("current_height", currentHeight).
			Msg("skipping XMR monovault keygen due to HaltMonovaultKeygen")
		return false, nil
	}

	s.logger.Info().
		Int64("keygen_height", keygenHeight).
		Int64("halt_mimir", halt).
		Int64("current_height", currentHeight).
		Msg("HaltMonovaultKeygen is scheduled for a future height; allowing XMR monovault keygen")
	return true, nil
}

func (s *Signer) flushPendingKeygenBroadcasts(pending []pendingKeygenBroadcast) {
	if len(pending) == 0 {
		return
	}

	msgs := make([]sdktypes.Msg, len(pending))
	for i, item := range pending {
		// Build individual keygen messages in-process one at a time. The real
		// backup/encryption work inside buildKeygenMsg has shown signs of
		// wedging some nodes when multiple builders run concurrently.
		msg, err := s.buildKeygenMsg(item.height, item.poolPk, item.secp256k1Signature, item.blame, item.input, item.keygenType, item.chains, item.keygenTime, item.poolPubKeyEddsa, item.poolPubKeyFrost, item.frostKeyshareHex, item.observedMoneroHeight)
		if err != nil {
			s.errCounter.WithLabelValues("fail_to_broadcast_keygen", "").Inc()
			s.logger.Error().Err(err).Str("keygen_type", item.keygenType.String()).Msg("fail to build keygen")
			return
		}
		msgs[i] = msg
	}

	txID, err := s.broadcastKeygenMsgs(pending[0].height, msgs...)
	if err != nil {
		s.errCounter.WithLabelValues("fail_to_broadcast_keygen", "").Inc()
		s.logger.Error().Err(err).Msg("fail to broadcast keygen")
		return
	}

	for _, item := range pending {
		s.logger.Info().
			Stringer("txid", txID).
			Int64("block", item.height).
			Str("keygen_type", item.keygenType.String()).
			Msg("sent keygen tx to thorchain")

		if !item.poolPk.IsEmpty() {
			algo := common.SigningAlgoSecp256k1
			if item.keygenType == ttypes.KeygenType_XMRMonovaultKeygen {
				algo = common.SigningAlgoEd25519
			}
			s.pubkeyMgr.AddPubKey(item.poolPk, true, algo)
		}
		if !item.poolPubKeyEddsa.IsEmpty() {
			s.pubkeyMgr.AddPubKey(item.poolPubKeyEddsa, true, common.SigningAlgoEd25519)
		}
		for _, pk := range item.input {
			s.pubkeyMgr.AddPubKey(pk, false, common.SigningAlgoSecp256k1)
		}
	}
}

func (s *Signer) keygenChainsForType(keygenType ttypes.KeygenType) common.Chains {
	if keygenType == ttypes.KeygenType_XMRMonovaultKeygen {
		return common.Chains{common.THORChain, common.XMRChain}
	}
	chains := common.Chains{common.THORChain}
	for chain, chainCfg := range s.cfg.GetChains() {
		if chainCfg.OptToRetire || chainCfg.Disabled || chain == common.XMRChain {
			continue
		}
		chains = append(chains, chain)
	}
	return chains.Distinct()
}

// warnOnChainsMissingFromKeygen reports chains the active vaults serve that this
// bifrost is not configured for. THORNode keeps a chain in a new vault only when
// a supermajority of the keygen members report it, so a node running with a
// chain disabled can drop that chain from its vault and stall the churn on the
// init vault chain set guard. Log only - never block or alter the report.
//
// Runs off the keygen goroutine: GetAsgards goes through the retrying HTTP
// client with no overall deadline, so a stalled thornode must not delay this
// node's entry into the ceremony past the party timeout.
func (s *Signer) warnOnChainsMissingFromKeygen(keygenChains common.Chains, keygenType ttypes.KeygenType) {
	if keygenType == ttypes.KeygenType_XMRMonovaultKeygen {
		return // fixed chain set, not derived from local config
	}
	asgards, err := s.thorchainBridge.GetAsgards()
	if err != nil {
		s.logger.Debug().Err(err).Msg("fail to fetch asgards for keygen chain check")
		return
	}
	var missing common.Chains
	for _, vault := range asgards {
		for _, chain := range vault.GetChains() {
			if chain.Equals(common.XMRChain) || keygenChains.Has(chain) || missing.Has(chain) {
				continue
			}
			missing = append(missing, chain)
		}
	}
	for _, chain := range missing {
		s.logger.Error().
			Stringer("chain", chain).
			Msg("chain is served by the active vaults but disabled in this bifrost - keygen will report without it and may stall the churn")
	}
}

func (s *Signer) runCustomKeygenHooks(
	chains common.Chains,
	keys []string,
	blockHeight int64,
	poolPubKey common.PubKey,
	poolPubKeyEddsa common.PubKey,
) (common.PubKey, common.PubKey, string, int64, error) {
	var customHookErr error
	effectivePoolPubKeyEddsa := poolPubKeyEddsa
	var frostPoolPubKey common.PubKey
	var frostKeyshareHex string
	var observedMoneroHeight int64
	for chainID, chainClient := range s.chains {
		if !chains.Has(chainID) {
			continue
		}
		custom, ok := chainClient.(chainclients.CustomKeygenChainClient)
		if !ok || !custom.CustomKeygen() {
			continue
		}

		result, err := custom.Keygen(chainclienttypes.CustomKeygenRequest{
			Members:         keys,
			BlockHeight:     blockHeight,
			PoolPubKey:      poolPubKey,
			PoolPubKeyEddsa: effectivePoolPubKeyEddsa,
		})
		if err != nil {
			s.logger.Error().Err(err).Str("chain", chainID.String()).Msg("custom keygen failed")
			for _, b := range result.Blame {
				s.logger.Error().
					Str("chain", chainID.String()).
					Str("reason", b.FailReason).
					Interface("nodes", b.BlameNodes).
					Msg("custom keygen blame")
			}
			customHookErr = errors.Join(customHookErr, fmt.Errorf("custom keygen failed for %s: %w", chainID.String(), err))
			continue
		}
		if result.FrostKeyshareHex != "" {
			frostKeyshareHex = result.FrostKeyshareHex
		}
		if result.ObservedMoneroHeight > 0 {
			observedMoneroHeight = result.ObservedMoneroHeight
		}
		if !result.PoolPubKeyFrost.IsEmpty() {
			frostPoolPubKey = result.PoolPubKeyFrost
		}
		if chainID == common.XMRChain && !result.PoolPubKeyFrost.IsEmpty() {
			effectivePoolPubKeyEddsa = common.EmptyPubKey
		}
		if !result.PoolPubKeyEddsa.IsEmpty() && !result.PoolPubKeyEddsa.Equals(effectivePoolPubKeyEddsa) {
			effectivePoolPubKeyEddsa = result.PoolPubKeyEddsa
			s.logger.Info().
				Str("chain", chainID.String()).
				Str("pool_pubkey_eddsa", result.PoolPubKeyEddsa.String()).
				Str("pool_pubkey_frost", frostPoolPubKey.String()).
				Msg("custom keygen updated eddsa vault pubkey (FROST group key)")
		}
		if !result.Address.IsEmpty() {
			s.logger.Info().
				Str("chain", chainID.String()).
				Str("address", result.Address.String()).
				Msg("custom keygen produced chain address")
		}
	}
	return effectivePoolPubKeyEddsa, frostPoolPubKey, frostKeyshareHex, observedMoneroHeight, customHookErr
}

// secp256k1VerificationSignature signs the public key with its own private key as a
// sanity check that the parties can sign. Asgard keygen requires a quorum on this
// check signature before THORNode accepts the keygen. Nodes outside the signing
// party may legitimately return no signature.
func (s *Signer) secp256k1VerificationSignature(pk common.PubKey, thorchainHeight int64) []byte {
	return s.secp256k1VerificationSignatureWithTimeout(
		pk,
		thorchainHeight,
		secp256k1VerificationSignatureTimeout,
		s.secp256k1VerificationSignatureSync,
	)
}

func (s *Signer) secp256k1VerificationSignatureWithTimeout(
	pk common.PubKey,
	thorchainHeight int64,
	timeout time.Duration,
	sign func(common.PubKey, int64) []byte,
) []byte {
	type verificationResult struct {
		sig []byte
	}
	resultCh := make(chan verificationResult, 1)
	go func() {
		resultCh <- verificationResult{sig: sign(pk, thorchainHeight)}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case result := <-resultCh:
		return result.sig
	case <-timer.C:
		s.logger.Warn().
			Stringer("pubkey", pk).
			Stringer("timeout", timeout).
			Msg("timed out generating secp256k1 keygen check signature")
		return nil
	}
}

func (s *Signer) secp256k1VerificationSignatureSync(pk common.PubKey, thorchainHeight int64) []byte {
	// create keysign instance
	ks, err := tss.NewKeySign(s.tssServer, keygenCheckBridge{ThorchainBridge: s.thorchainBridge})
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to create keysign for secp256k1 check signing")
		return nil
	}
	ks.Start()
	defer ks.Stop()

	// sign the public key with its own private key
	data := []byte(pk.String())
	// The check signature proves the newly generated secp256k1 key can sign
	// before thornode has saved the new vault, so attach an empty policy and
	// let go-tss resolve the full local keygen membership.
	sigBytes, _, err := ks.RemoteSign(data, common.SigningAlgoSecp256k1, pk.String(), thorchainHeight)
	if err != nil {
		if errors.Is(err, tss.ErrNotSelectedForKeysign) {
			return nil
		}
		// this is expected in some cases if we were not in the signing party
		s.logger.Info().Err(err).Msg("fail secp256k1 check signing")
		return nil

	} else if sigBytes == nil {
		// This is expected in other cases when not in the signing party,
		// when RemoteSign's len(resp.R) and len(resp.S) are both nil.
		return nil
	}

	// build the signature
	if len(sigBytes) < 64 {
		s.logger.Error().Int("len", len(sigBytes)).Msg("unexpected sigBytes length")
		return nil
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	ss := new(big.Int).SetBytes(sigBytes[32:])
	signature := &btcec.Signature{R: r, S: ss}

	// verify the signature (thornode will also verify and reject if invalid)
	spk, err := pk.Secp256K1()
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to get secp256k1 pubkey")
		return nil
	}
	if !signature.Verify(data, spk) {
		s.logger.Error().Msg("secp256k1 check signature verification failed")
	} else {
		s.logger.Info().Msg("secp256k1 check signature verified")
	}

	return sigBytes
}

func (s *Signer) buildKeygenMsg(height int64, poolPk common.PubKey, secp256k1Signature []byte, blame []ttypes.Blame, input common.PubKeys, keygenType ttypes.KeygenType, chains common.Chains, keygenTime int64, poolPubKeyEddsa common.PubKey, poolPubKeyFrost common.PubKey, frostKeyshareHex string, observedMoneroHeight int64) (sdktypes.Msg, error) {
	secpKeysharePath := ""
	eddsaKeysharePath := ""
	if s.cfg.Signer.BackupKeyshares && keygenType != ttypes.KeygenType_XMRMonovaultKeygen {
		if !poolPk.IsEmpty() {
			secpKeysharePath = filepath.Join(app.DefaultNodeHome, fmt.Sprintf("localstate-%s.json", poolPk))
		}
		if !poolPubKeyEddsa.IsEmpty() {
			eddsaKeysharePath = filepath.Join(app.DefaultNodeHome, fmt.Sprintf("localstate-%s.json", poolPubKeyEddsa))
		}
	}

	backups := s.buildKeygenBackups(secpKeysharePath, eddsaKeysharePath, frostKeyshareHex)
	keygenMsg, err := s.thorchainBridge.GetKeygenStdTx(poolPk, secp256k1Signature, backups.keyshares, blame, input, keygenType, chains, height, keygenTime, poolPubKeyEddsa, backups.keysharesEddsa, backups.keysharesFrost, poolPubKeyFrost, observedMoneroHeight)
	if err != nil {
		return nil, fmt.Errorf("fail to get keygen id: %w", err)
	}
	return keygenMsg, nil
}

func (s *Signer) sendKeygenToThorchain(height int64, poolPk common.PubKey, secp256k1Signature []byte, blame []ttypes.Blame, input common.PubKeys, keygenType ttypes.KeygenType, keygenTime int64, poolPubKeyEddsa common.PubKey, poolPubKeyFrost common.PubKey, frostKeyshareHex string, observedMoneroHeight int64) error {
	chains := s.keygenChainsForType(keygenType)
	keygenMsg, err := s.buildKeygenMsg(height, poolPk, secp256k1Signature, blame, input, keygenType, chains, keygenTime, poolPubKeyEddsa, poolPubKeyFrost, frostKeyshareHex, observedMoneroHeight)
	if err != nil {
		return err
	}

	txID, err := s.broadcastKeygenMsgs(height, keygenMsg)
	if err != nil {
		return err
	}

	s.logger.Info().
		Stringer("txid", txID).
		Int64("block", height).
		Str("keygen_type", keygenType.String()).
		Msg("sent keygen tx to thorchain")

	return nil
}

func (s *Signer) buildKeygenBackups(secpKeysharePath, eddsaKeysharePath, frostKeyshareHex string) keygenBackups {
	if !s.cfg.Signer.BackupKeyshares {
		return keygenBackups{}
	}

	type backupResult struct {
		kind string
		data []byte
		err  error
		path string
	}

	results := make(chan backupResult, 3)
	seedPhrase, seedErr := common.GetSignerSeedPhrase()
	if seedErr != nil {
		s.logger.Error().Err(seedErr).Msg("fail to get signer seed phrase")
		return keygenBackups{}
	}
	// The seed encrypts the keyshare disaster-recovery backup, and EncryptKeyshares
	// requires a 24-word (256-bit) seed. A shorter — but still valid BIP39 — seed is
	// accepted at startup so the node can run and sign, but it cannot produce a DR
	// backup. Surface that loudly on every keygen instead of failing each encrypt
	// attempt with an opaque "not 24 words" error.
	if wordCount := len(strings.Fields(seedPhrase)); wordCount < 24 {
		s.logger.Error().Int("seed_words", wordCount).Msgf(
			"signer seed is %d words: NO keyshare disaster-recovery backup written — regenerate as a 24-word seed to enable DR", wordCount)
		return keygenBackups{}
	}
	expected := 0

	if secpKeysharePath != "" {
		expected++
		path := secpKeysharePath
		go func() {
			data, err := encryptKeysharesFn(path, seedPhrase)
			results <- backupResult{kind: "secp256k1", data: data, err: err, path: path}
		}()
	}

	if eddsaKeysharePath != "" {
		if _, statErr := os.Stat(eddsaKeysharePath); statErr == nil {
			expected++
			path := eddsaKeysharePath
			go func() {
				data, err := encryptKeysharesFn(path, seedPhrase)
				results <- backupResult{kind: "eddsa", data: data, err: err, path: path}
			}()
		} else if !errors.Is(statErr, os.ErrNotExist) {
			s.logger.Error().Err(statErr).Str("path", eddsaKeysharePath).Msg("fail to stat eddsa keyshares")
		}
	}

	if frostKeyshareHex != "" {
		rawKey, decodeErr := hex.DecodeString(frostKeyshareHex)
		if decodeErr != nil {
			s.logger.Error().Err(decodeErr).Msg("fail to decode frost keyshare hex")
		} else {
			expected++
			go func(raw []byte) {
				data, err := encryptRawKeysharesFn(raw, seedPhrase)
				results <- backupResult{kind: "frost", data: data, err: err}
			}(rawKey)
		}
	}

	var backups keygenBackups
	for i := 0; i < expected; i++ {
		result := <-results
		if result.err != nil {
			switch result.kind {
			case "secp256k1":
				s.logger.Error().Err(result.err).Str("path", result.path).Msg("fail to encrypt secp256k1 keyshares")
			case "eddsa":
				s.logger.Error().Err(result.err).Str("path", result.path).Msg("fail to encrypt eddsa keyshares")
			case "frost":
				s.logger.Error().Err(result.err).Msg("fail to encrypt frost keyshare")
			}
			continue
		}
		switch result.kind {
		case "secp256k1":
			backups.keyshares = result.data
		case "eddsa":
			backups.keysharesEddsa = result.data
		case "frost":
			backups.keysharesFrost = result.data
		}
	}

	return backups
}

func (s *Signer) broadcastKeygenMsgs(height int64, msgs ...sdktypes.Msg) (common.TxID, error) {
	if len(msgs) == 0 {
		return common.BlankTxID, nil
	}
	strHeight := strconv.FormatInt(height, 10)
	var txID common.TxID

	bf := backoff.NewExponentialBackOff()
	bf.MaxElapsedTime = time.Minute
	err := backoff.Retry(func() error {
		var err error
		txID, err = s.thorchainBridge.Broadcast(msgs...)
		if err != nil {
			s.logger.Warn().Err(err).Msg("fail to send keygen tx to thorchain")
			s.errCounter.WithLabelValues("fail_to_send_to_thorchain", strHeight).Inc()
			return fmt.Errorf("fail to send the tx to thorchain: %w", err)
		}
		return nil
	}, bf)
	return txID, err
}

// retireOrRepair handles a skip before broadcast. A pending submission
// may have landed, even after expiry, halt or reschedule. Move its guard
// to the cache before removing the queue entry. Never auto-observe repair.
func (s *Signer) retireOrRepair(item TxOutStoreItem) ([]byte, *types.TxInItem, error) {
	if item.PendingTxID == "" {
		return nil, nil, nil
	}
	s.liveSubmissions.Delete(item.Key())
	tx := item.TxOutItem
	chain, err := s.getChain(tx.Chain)
	if err != nil {
		return nil, nil, err
	}
	recorder, ok := chain.(acceptedTxCacheRecorder)
	if !ok {
		return nil, nil, fmt.Errorf("cannot repair pending %s transaction cache", tx.Chain)
	}
	release := lockChainTxOut(chain, tx)
	defer release()
	err = recorder.RetryAcceptedTxCache(tx, item.SignedTx, item.PendingTxID)
	if errors.Is(err, signercache.ErrSignerCacheConflict) {
		return nil, nil, nil // A durable hold also completes the repair.
	}
	return nil, nil, err
}

// signAndBroadcast will sign the tx and broadcast it to the corresponding chain. On
// SignTx error for the chain client, if we receive checkpoint bytes we also return them
// with the error so they can be set on the TxOutStoreItem and re-used on a subsequent
// retry to avoid double spend. The second returned value is an optional observation
// that should be submitted to THORChain.
func (s *Signer) signAndBroadcast(item TxOutStoreItem) ([]byte, *types.TxInItem, error) {
	return s.signAndBroadcastAt(item, nil)
}

// signAndBroadcastAt is signAndBroadcast that, when signStart is not nil,
// stores in it the THORChain height an attempt started at once it reaches
// chain.SignTx, so processTransaction can start the failure clock of an
// attempt that outlives its timeout.
func (s *Signer) signAndBroadcastAt(item TxOutStoreItem, signStart *atomic.Int64) ([]byte, *types.TxInItem, error) {
	height := item.Height
	tx := item.TxOutItem

	if _, ok := s.chains[tx.Chain].(acceptedTxCacheRecorder); ok {
		key := tx.CacheHash()
		if _, active := s.activePayments.LoadOrStore(key, struct{}{}); active {
			return nil, nil, chainclienttypes.ErrTxPending
		}
		defer s.activePayments.Delete(key)
		// A worker can hold an older snapshot of the queue. Recheck after
		// admission, before it can sign, broadcast or discard this attempt.
		if item.PendingTxID == "" {
			pending, err := s.storage.CacheRepairPending(key)
			if err != nil {
				return nil, nil, fmt.Errorf("check pending cache repair: %w", err)
			}
			if pending {
				return nil, nil, chainclienttypes.ErrTxPending
			}
		}
	}

	// Only a known, in-process uncertain submission may retry the same
	// bytes. Acceptance and restart both require cache repair only.
	pending := item.PendingTxID != ""
	if pending {
		id, live := s.liveSubmissions.Load(item.Key())
		if !live || id != item.PendingTxID {
			return s.retireOrRepair(item)
		}
		// The queue guard stays in place through every retry. Never fall
		// through to SignTx with a corrupt or missing saved payload.
		recorder, ok := s.chains[tx.Chain].(acceptedTxCacheRecorder)
		if !ok || len(item.SignedTx) == 0 {
			return nil, nil, fmt.Errorf("cannot retry pending %s submission", tx.Chain)
		}
		signedID, err := recorder.SignedTxID(item.SignedTx)
		if err != nil {
			return nil, nil, fmt.Errorf("identify pending %s transaction: %w", tx.Chain, err)
		}
		if signedID != item.PendingTxID {
			return nil, nil, fmt.Errorf("pending %s transaction ID does not match signed bytes", tx.Chain)
		}
	}

	// Block legacy TEX outbounds before signing or rebroadcasting saved bytes.
	if tx.Chain.Equals(common.ZECChain) && strings.HasPrefix(tx.ToAddress.String(), "tex") {
		s.logger.Warn().Stringer("to_address", tx.ToAddress).Str("memo", tx.Memo).
			Msg("skipping ZEC TEX outbound; requires manual reconciliation")
		return nil, nil, nil
	}

	// set the checkpoint on the tx out item if it was stored
	if item.Checkpoint != nil {
		tx.Checkpoint = item.Checkpoint
	}

	blockHeight, err := s.thorchainBridge.GetBlockHeight()
	if err != nil {
		s.logger.Error().Err(err).Msgf("fail to get block height")
		return nil, nil, err
	}
	// The scanner reads the height uncached, so it can deliver this item while
	// the cached height is still a block behind it. THORChain is at least at the
	// item's height, and a signing halt that activates there must apply.
	blockHeight = max(blockHeight, height)
	clock, err := s.signingClockAt(blockHeight)
	if err != nil {
		s.logger.Error().Err(err).Msgf("fail to get signing period (%s)", constants.SigningTransactionPeriod)
		return nil, nil, err
	}
	signingTransactionPeriod, blockTimeMs, blockTimeHistory := clock.period, clock.blockTimeMs, clock.history
	s.logger.Debug().Int64("constant", clock.period).Int64("reschedule", clock.reschedulePeriod).Msg("signing transaction period")

	// A pending submission must respect the original signing window even
	// if an earlier keysign crossed the terminal round.
	inactiveVaultRound7Retry := false
	if item.Round7Retry && !pending {
		mimirKey := "MAXOUTBOUNDATTEMPTS"
		var maxOutboundAttemptsMimir int64
		maxOutboundAttemptsMimir, err = s.thorchainBridge.GetMimir(mimirKey)
		if err != nil {
			s.logger.Err(err).Msgf("fail to get %s", mimirKey)
			return nil, nil, err
		}
		attempt := round7Attempts(height, blockHeight, signingTransactionPeriod, blockTimeMs, blockTimeHistory)
		if attempt > maxOutboundAttemptsMimir {
			s.logger.Warn().
				Int64("outbound_height", height).
				Int64("current_height", blockHeight).
				Int64("attempt", attempt).
				Msg("round 7 retry outbound tx has reached max outbound attempts")
			return nil, nil, nil
		}

		// determine if the round 7 retry is for an inactive vault
		var vault ttypes.Vault
		vault, err = s.thorchainBridge.GetVault(item.TxOutItem.VaultPubKey.String())
		if err != nil {
			log.Err(err).
				Stringer("vault_pubkey", item.TxOutItem.VaultPubKey).
				Msg("failed to get tx out item vault")
			return nil, nil, err
		}
		inactiveVaultRound7Retry = vault.Status == ttypes.VaultStatus_InactiveVault
	}

	// Stale items must stop here so an old transaction cannot be broadcast after
	// THORChain has rescheduled the outbound. XMR is the only exception: its
	// vault-independent durable claim prevents a replacement signing ceremony,
	// so a persisted payload can safely rebroadcast the exact same transaction.
	hasSignedRetry := len(item.SignedTx) > 0
	allowStaleSignedRetry := hasSignedRetry && tx.Chain.Equals(common.XMRChain)
	extended, extendedKnown := false, true
	if hasExtendedWindow(tx, clock) {
		extended, extendedKnown = s.migrateWindowState(blockHeight)
	}
	// The MIGRATE window proper: only a MIGRATE that can take it gets the
	// MIGRATE-only treatments below (the timeout and party-failure exemptions,
	// and the SignedHeight raise after a failed first broadcast).
	migrateWindow := extended && isMigrateMemo(tx.Memo) && !ttypes.MigrateKeepsBaseWindow(tx.Chain)
	buffer := s.cfg.Signer.RescheduleBufferBlocks
	if !allowStaleSignedRetry && (pending || !item.Round7Retry || inactiveVaultRound7Retry) {
		if signedRetryExpired(item, tx, clock, blockHeight, buffer, extended) {
			// Past only its failure window: under a signing halt that restarts the
			// failure clock instead, as in the halt prune, and the item is retained.
			// An unreadable halt retains it too, without touching the clock, as
			// CheckSigningHalt's read error does below: the halt may be holding it.
			if !hasSignedRetry && item.FailedHeight > 0 {
				retained := item
				retained.FailedHeight = 0
				if !signedRetryExpired(retained, tx, clock, blockHeight, buffer, extended || !extendedKnown) {
					halted, known := s.signingHalted(tx.Chain, blockHeight)
					if !known {
						return nil, nil, errSigningHaltUnknown
					}
					if halted {
						return nil, nil, fmt.Errorf("%w: failure clock restarted", errSigningHalted)
					}
				}
			}
			// With the version unknown, the check above used the closed-gate
			// window. An item still inside the open-gate window is retained
			// until the version can be read; one stale under both is dropped.
			if !extendedKnown && !signedRetryExpired(item, tx, clock, blockHeight, buffer, true) {
				s.logger.Warn().Str("memo", tx.Memo).Msg("extended window gate unknown; retaining item past its base window")
				return nil, nil, errMigrateWindowUnknown
			}
			// signedRetryExpired decided which window applies; the log carries
			// the heights it decided from rather than recomputing the window.
			s.logger.Error().Int64("height", height).Int64("block_height", blockHeight).
				Int64("signed_height", item.SignedHeight).Int64("failed_height", item.FailedHeight).
				Bool("extended", extended).Msg("tx is past its signing window, skip it")
			// A pending submission may still land: move its guard to the cache
			// first, and keep the item if that fails.
			if pending {
				if _, _, err = s.retireOrRepair(item); err != nil {
					return nil, nil, err
				}
			}
			return nil, nil, errPastSigningWindow
		}
	}

	chain, err := s.getChain(tx.Chain)
	if err != nil {
		s.logger.Error().Err(err).Msgf("not supported %s", tx.Chain.String())
		return nil, nil, err
	}
	halted, global, err := signing.CheckSigningHalt(s.thorchainBridge, tx.Chain, blockHeight)
	if err != nil {
		s.logger.Err(err).Msg("fail to check signing halt")
		return nil, nil, err
	}
	if halted {
		// Keep the item: THORChain still expects this outbound and, for a
		// MIGRATE, will not reissue it until it is stale. The pipeline normally
		// skips a halted chain before reaching here; this covers the halt that
		// activates at the item's own height (see blockHeight above).
		if global {
			return nil, nil, fmt.Errorf("%w: HALTSIGNING", errSigningHalted)
		}
		return nil, nil, fmt.Errorf("%w: %s", errSigningHalted, tx.Chain)
	}
	// HALTOUTBOUND / HaltOutbound<Chain> stops every outbound except internal
	// vault-to-vault transfers (MIGRATE or CONSOLIDATE to an Active or Retiring
	// Asgard vault), so the churn keeps migrating while no value leaves. It
	// fails closed: a mimir or vault read error retries the item instead of
	// signing it. Saved signed bytes are covered too, since this runs before the
	// rebroadcast below.
	outboundBlocked, outboundGlobal, err := signing.OutboundHaltBlocks(s.thorchainBridge, tx, blockHeight)
	if err != nil {
		s.logger.Err(err).Msg("fail to check outbound halt")
		return nil, nil, err
	}
	if outboundBlocked {
		if outboundGlobal {
			s.logger.Info().Str("memo", tx.Memo).Msg("external outbound skipped: HALTOUTBOUND is active")
		} else {
			s.logger.Info().Str("memo", tx.Memo).Msgf("external outbound skipped: outbound for %s is halted", tx.Chain)
		}
		return s.retireOrRepair(item)
	}
	if !s.shouldSign(tx) {
		s.logger.Info().Str("signer_address", chain.GetAddress(tx.VaultPubKey)).Msg("different pool address, ignore")
		return s.retireOrRepair(item)
	}

	if len(tx.ToAddress) == 0 {
		s.logger.Info().Msg("To address is empty, THORNode don't know where to send the fund , ignore")
		return s.retireOrRepair(item)
	}

	// don't sign if the block scanner is unhealthy. This is because the
	// network may not be able to detect the outbound transaction, and
	// therefore reschedule the transaction to another signer. In a disaster
	// scenario, the network could broadcast a transaction several times,
	// bleeding funds.
	if !chain.IsBlockScannerHealthy() {
		return nil, nil, fmt.Errorf("the block scanner for chain %s is unhealthy, not signing transactions due to it", chain.GetChain())
	}

	start := time.Now()
	defer func() {
		if h := s.m.GetHistograms(metrics.SignAndBroadcastDuration(chain.GetChain())); h != nil {
			h.Observe(time.Since(start).Seconds())
		}
	}()

	if !tx.OutHash.IsEmpty() {
		s.logger.Info().Str("OutHash", tx.OutHash.String()).Msg("tx had been sent out before")
		return s.retireOrRepair(item)
	}

	// We get the keysign object from thorchain again to ensure it hasn't
	// been signed already, and we can skip. This helps us not get stuck on
	// a task that we'll never sign, because 2/3rds already has and will
	// never be available to sign again.
	txOut, err := s.thorchainBridge.GetKeysign(height, tx.VaultPubKey.String())
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to get keysign items")
		return nil, nil, err
	}
	for _, txArray := range txOut.TxArray {
		latestTx := txArray.TxOutItem(item.TxOutItem.Height)
		if !txOutItemEqualsIgnoringGas(latestTx, tx) {
			continue
		}
		if !latestTx.OutHash.IsEmpty() {
			// already been signed, we can skip it
			s.logger.Info().Str("tx_id", latestTx.OutHash.String()).Msgf("already signed. skipping...")
			return s.retireOrRepair(item)
		}
		// Signed bytes, a checkpoint, or a terminal-round marker all cross the
		// transaction-immutability boundary. Gas may be part of the chain tx hash,
		// so only a wholly unexposed attempt may adopt refreshed gas.
		if len(item.SignedTx) == 0 && len(item.Checkpoint) == 0 && !item.Round7Retry && txOutItemGasChanged(latestTx, tx) {
			s.logger.Info().
				Str("chain", tx.Chain.String()).
				Str("memo", tx.Memo).
				Int64("old_gas_rate", tx.GasRate).
				Int64("new_gas_rate", latestTx.GasRate).
				Msg("refreshing signer txout gas from latest keysign")
			tx.MaxGas = latestTx.MaxGas
			tx.GasRate = latestTx.GasRate
			item.TxOutItem.MaxGas = latestTx.MaxGas
			item.TxOutItem.GasRate = latestTx.GasRate
			if s.storage != nil {
				if storeErr := s.storage.Set(item); storeErr != nil {
					s.logger.Error().Err(storeErr).Msg("fail to persist refreshed txout gas")
					return nil, nil, fmt.Errorf("persist refreshed txout gas before signing: %w", storeErr)
				}
			}
		}
		break
	}

	// Chain-specific payment locks cover cross-vault retries; existing vault
	// locks continue to serialize UTXO consolidation with ordinary outbounds.
	releaseTxOut := lockChainTxOut(chain, tx)
	defer releaseTxOut()

	// If SignedTx is set, we already signed and should only retry broadcast.
	var signedTx, checkpoint []byte
	var elapse time.Duration
	var observation *types.TxInItem
	if hasSignedRetry {
		s.logger.Info().Str("memo", tx.Memo).Msg("retrying broadcast of already signed tx")
		signedTx = item.SignedTx
		observation = withObservedAggregator(item.Observation, tx)
	} else {
		tx.SigningID = item.Key()
		// A MIGRATE with its window open is exempt, as from partyFailure: by
		// the signer's retry policy a MIGRATE attempt that outlives the 5-minute
		// timeout is charged to the party, not the item (a UTXO migrate with
		// many inputs waits on several TSS batches and can be slow, not
		// failed), so it keeps retrying for its window.
		if signStart != nil && !migrateWindow {
			signStart.Store(blockHeight)
		}
		startKeySign := time.Now()
		signedTx, checkpoint, observation, err = chain.SignTx(tx, height)
		if err != nil {
			if errors.Is(err, chainclienttypes.ErrTxPending) || errors.Is(err, tss.ErrNotSelectedForKeysign) {
				s.logger.Debug().Err(err).Msg("signing transaction pending")
			} else if !errors.Is(err, chainclienttypes.ErrUnsupportedXMRDestination) {
				s.logger.Error().Err(err).Msg("fail to sign tx")
			}
			// A MIGRATE whose keysign fails after its party formed keeps its window:
			// that failure belongs to the party, not the item, and a dropped MIGRATE
			// waits for the stale reissue rather than a LackSigning reschedule. A
			// failure with no round (a join-party failure, or one with no evidence
			// the party formed) still starts the clock: members that built
			// different messages can only recover by rebuilding them.
			partyFailure := migrateWindow && keysignFailedAfterJoin(err)
			if isItemSignFailure(err) && !partyFailure {
				err = &signFailedError{item: item, height: blockHeight, err: err}
			}
			return checkpoint, nil, err
		}
		elapse = time.Since(startKeySign)

		// Store the signed payload before broadcast so a restart can retry the
		// same transaction. Persist the chain-provided observation with it:
		// most chains return nil, while XMR uses the observation to carry spent
		// refs that must survive until import/observation is durable.
		item.SignedTx = signedTx
		item.Observation = observation
		// The height this attempt started at, already in hand: no THORChain
		// read sits between signing and persisting the bytes.
		item.SignedHeight = blockHeight
		if storeErr := s.storage.Set(item); storeErr != nil {
			s.logger.Error().Err(storeErr).Msg("fail to persist signed tx before broadcast")
			// Never broadcast an unpersisted signature, but hand the signed result
			// back so processTransaction retries the write before another attempt
			// can re-sign (and possibly pick a different nonce).
			return checkpoint, observation, &unsavedSignedTxError{item: item, err: storeErr}
		}
	}

	// looks like the transaction is already signed
	if len(signedTx) == 0 {
		s.logger.Warn().Msgf("signed transaction is empty")
		return nil, nil, nil
	}

	// Prepare both fresh and saved payloads. After this write, a crash at
	// any point in BroadcastTx can only lead to cache repair. No second
	// queue write is required after the network accepts the payment.
	if recorder, ok := chain.(acceptedTxCacheRecorder); ok && !pending {
		id, idErr := recorder.SignedTxID(signedTx)
		if idErr != nil {
			return nil, nil, fmt.Errorf("identify signed transaction: %w", idErr)
		}
		if id == "" {
			return nil, nil, errors.New("empty signed transaction ID")
		}
		item.PendingTxID = id
		if checkpoint != nil {
			item.Checkpoint = checkpoint
		}
		if storeErr := s.storage.Set(item); storeErr != nil {
			return nil, nil, fmt.Errorf("persist submission before broadcast: %w", storeErr)
		}
	}

	// Only another ambiguous result can authorize a further live retry.
	// An accepted payment with a failed cache write needs repair only.
	if pending {
		s.liveSubmissions.Delete(item.Key())
	}
	hash, err := chain.BroadcastTx(tx, signedTx)
	if errors.Is(err, signercache.ErrSignerCacheConflict) {
		// The broadcast was accepted and the conflict hold persisted. Retire
		// the saved attempt without rebroadcasting or auto-observing success.
		s.logger.Warn().Err(err).Str("txout_hash", tx.CacheHash()).Msg("accepted broadcast held for reconciliation")
		return nil, nil, nil
	}
	if err != nil {
		// A rejection of this RPC cannot disprove an earlier acceptance.
		// Retain the durable guard and recheck the same signed bytes while
		// the window is open. Only a proven terminal failure retires them.
		if item.PendingTxID != "" && (pending || !errors.Is(err, chainclienttypes.ErrBroadcastRejected)) {
			if !errors.Is(err, signercache.ErrSignerCacheUnavailable) && !errors.Is(err, chainclienttypes.ErrTxExpired) {
				s.liveSubmissions.Store(item.Key(), item.PendingTxID)
			}
			return nil, nil, err
		}
		item.PendingTxID = ""
		s.logger.Error().Err(err).Str("memo", tx.Memo).Msg("fail to broadcast tx to chain")

		// A chain client returns ErrResignRequired when the signed bytes can never
		// land (e.g. a SOL tx whose blockhash expired mid-keysign): re-broadcasting
		// the same bytes loops forever. Clear the stored signed tx + checkpoint so
		// the next pass re-enters SignTx, where the chain's sign-time validity gate
		// re-evaluates (for SOL, dropping the item for a deterministic fresh-height
		// reschedule). Every other broadcast error keeps the signed tx for a plain
		// broadcast retry, since re-signing wastes a keysign and risks a double
		// broadcast when the tx may still land.
		if errors.Is(err, types.ErrResignRequired) {
			item.SignedTx = nil
			item.SignedHeight = 0
			item.Checkpoint = nil
			if storeErr := s.storage.Set(item); storeErr != nil {
				s.logger.Error().Err(storeErr).Msg("fail to clear signed tx for re-sign")
			}
			return nil, observation, err
		}

		// store the signed tx for the next retry
		item.SignedTx = signedTx
		item.Observation = observation
		// For a MIGRATE just signed here, whose retries count from SignedHeight,
		// move it to the height this first broadcast ended at, so a long
		// vault-lock wait or keysign does not use up the span. The read sits
		// after the broadcast, never between signing and it, and only ever
		// lengthens the span: a failed or cached read keeps the start height.
		if migrateWindow && !hasSignedRetry {
			if h, hErr := s.thorchainBridge.GetBlockHeight(); hErr == nil && h > item.SignedHeight {
				item.SignedHeight = h
			}
		}
		// A compare-and-set: a routine that outlived its timeout may have
		// raised SignedHeight for these bytes since this copy was loaded.
		if written, storeErr := s.storage.RecordSignedRetry(item); storeErr != nil {
			s.logger.Error().Err(storeErr).Msg("fail to update tx out store item with signed tx")
		} else if !written {
			s.logger.Warn().Str("memo", tx.Memo).Msg("kept the stored signature over this attempt's signed retry")
		}

		return nil, observation, err
	}
	s.logger.Info().
		Str("chain", chain.GetChain().String()).
		Str("txid", hash).
		Str("memo", tx.Memo).
		Msg("broadcasted tx to chain")

	if s.isTssKeysign(tx.VaultPubKey) || s.isTssKeysign(tx.VaultPubKeyEddsa) {
		s.tssKeysignMetricMgr.SetTssKeysignMetric(hash, elapse.Milliseconds())
	}

	return nil, observation, nil
}

// unsavedSignedTxError reports a signed payload whose pre-broadcast write failed.
// It carries the complete item that should have been written (signed payload,
// observation and any gas refreshed before signing) so the retry write cannot
// pair the signature with the caller's stale copy.
type unsavedSignedTxError struct {
	item TxOutStoreItem
	err  error
}

func (e *unsavedSignedTxError) Error() string {
	return "persist signed tx before broadcast: " + e.err.Error()
}

func (e *unsavedSignedTxError) Unwrap() error { return e.err }

func (s *Signer) isTssKeysign(pubKey common.PubKey) bool {
	return !s.localPubKeyECDSA.Equals(pubKey) && !s.localPubKeyEDDSA.Equals(pubKey)
}

// Stop the signer process
func (s *Signer) Stop() error {
	s.logger.Info().Msg("receive request to stop signer")
	defer s.logger.Info().Msg("signer stopped successfully")
	s.keygenWorkerMu.Lock()
	close(s.stopChan)
	s.keygenWorkerMu.Unlock()
	s.wg.Wait()
	// Retry execution must finish before its resources close, just like the
	// normal consumer. This is not bounded by one keygen timeout: phase timers,
	// sidecar calls and result waits are separate until active DKG cancellation
	// is implemented.
	s.keygenWorkerWG.Wait()
	if err := s.m.Stop(); err != nil {
		s.logger.Error().Err(err).Msg("fail to stop metric server")
	}
	s.blockScanner.Stop()
	return s.storage.Close()
}

////////////////////////////////////////////////////////////////////////////////////////
// pipelineSigner Interface
////////////////////////////////////////////////////////////////////////////////////////

func (s *Signer) isStopped() bool {
	select {
	case <-s.stopChan:
		return true
	default:
		return false
	}
}

// signingWindowFor is how long the signer keeps an unsigned item, in blocks,
// before the reschedule buffer: THORChain's per-item lifetime, extended for a
// MIGRATE to one base period short of the migrate lifetime. Both extensions
// wait for the gate (extended, see migrateWindowState).
func signingWindowFor(tx types.TxOutItem, signingTransactionPeriod int64, extended bool) int64 {
	// Start from THORChain's per-item lifetime, the one LackSigning uses: XMR
	// and EVM token/aggregator outbounds get the extended period. Scanner
	// catch-up and a failed FROST join (XMR) or approval and aggregator paths
	// (EVM) can consume the base period before the item is signed. The
	// reschedule buffer and completed-request check still apply.
	signingWindow := baseSigningWindow(tx, signingTransactionPeriod, extended)
	if extended && isMigrateMemo(tx.Memo) && !ttypes.MigrateKeepsBaseWindow(tx.Chain) {
		// Extend toward THORChain's MIGRATE lifetime. LackSigning never
		// reschedules a migrate; migrateFunds reissues it only once it is
		// older than the lifetime, after marking the old txout
		// OutHash=BlankTxID, which the keysign lookup in signAndBroadcast reads
		// as already signed. Dropping it at the base window would leave the
		// churn waiting for the rest of that lifetime with nothing to sign, for
		// example after a long signing halt.
		signingWindow = max(signingWindow, migrateSigningWindow(signingTransactionPeriod))
	}
	return signingWindow
}

// migrateSigningWindow is how long the signer keeps an unsigned MIGRATE once
// the gate is open: THORChain's migrate lifetime less one base period. The
// reschedule buffer comes off it as for any item. The base period keeps at
// least that long, plus the buffer, between the last signing and the stale
// mark for the transaction to confirm and be observed, although its gas rate
// dates from when it was scheduled. A migrate observed after migrateFunds marks
// it stale still matches the replaced item in MigrateHandler, so its vault is
// not slashed, but the reissue was sized with those funds still in the vault.
func migrateSigningWindow(signingTransactionPeriod int64) int64 {
	return signingTransactionPeriod * (constants.StaleMigratePendingSigningPeriodMultiplier - 1)
}

// migrateWindowState reports whether the extended windows are open, and
// whether that could be read: the MIGRATE window in signingWindowFor, the 3x
// lifetime of an EVM token or aggregator outbound in baseSigningWindow, and a
// mimir period longer than the constant in periodFor. Each rests on consensus
// code that only runs after its coordinated upgrade, while bifrost can run
// this build earlier: for the MIGRATE window, solvency netting out a retiring
// vault's pending migrates for the migrate lifetime and MigrateHandler
// matching a migrate observed after its stale mark; for the other two,
// migrateFunds reserving an outbound's funds from migration for its own
// lifetime. So the windows open only while this node's THORNode lists the
// MigrateSigningWindow constant, which only builds with that code have: the
// gate follows the consensus code itself, not a release number. The constants
// are read here, not from the provider's cache, so the windows open at the
// upgrade rather than at the cache's next refresh. An unreadable answer
// neither opens them nor closes them: an item past its closed-gate window is
// then retained, unsigned, until it can be read, so one failed read can
// neither sign it early nor drop it.
//
// A reading is cached for the THORChain height it was made at, so a lane and
// the halt prune do not fetch the constants on every pass; it can only change
// at an upgrade, which is a later height. A failed read is not cached.
func (s *Signer) migrateWindowState(height int64) (enabled, known bool) {
	if cached, ok := s.migrateGate.get(height); ok {
		return cached, true
	}
	values, err := s.thorchainBridge.GetConstants()
	if err != nil {
		s.logger.Debug().Err(err).Msg("fail to read constants for the MIGRATE window")
		return false, false
	}
	value, ok := values[constants.MigrateSigningWindow.String()]
	enabled = ok && value > 0
	s.migrateGate.set(height, enabled)
	return enabled, true
}

// migrateGateCache holds the last MIGRATE window gate reading and the
// THORChain height it was made at.
type migrateGateCache struct {
	mu      sync.Mutex
	height  int64
	enabled bool
	valid   bool
}

func (c *migrateGateCache) get(height int64) (enabled, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.height != height || height <= 0 {
		return false, false
	}
	return c.enabled, true
}

func (c *migrateGateCache) set(height int64, enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.height, c.enabled, c.valid = height, enabled, true
}

// errPastSigningWindow drops an item whose copy is past its signing window.
// processTransaction removes the stored record only while it still matches
// the copy (RemoveIfUnchanged): a routine that outlived its timeout may have
// saved signed bytes, or raised SignedHeight after a failed first broadcast,
// since, and that record keeps its own window.
var errPastSigningWindow = errors.New("past its signing window")

// errMigrateWindowUnknown retains an item past its closed-gate window, but
// inside its extended one, while the gate (migrateWindowState) cannot be read.
var errMigrateWindowUnknown = errors.New("extended window gate unknown; retaining item past its base signing window")

// errSigningHaltUnknown retains an item past only its failure window while
// the signing halt cannot be read: a halt may be holding it.
var errSigningHaltUnknown = errors.New("signing halt unknown; retaining item past its failure window")

// signingClock is what a signing window is measured with:
// SigningTransactionPeriod in blocks at the current block time, and that block
// time and its history, read together so a window converts to wall-clock time
// consistently. period is the constant, which /thorchain/constants reports.
// reschedulePeriod is the period LackSigning reschedules by: a positive
// SIGNINGTRANSACTIONPERIOD mimir, scaled the same way, or 0 while none is set.
type signingClock struct {
	period           int64
	reschedulePeriod int64
	blockTimeMs      int64
	history          constants.BlockTimeHistory
}

// periodFor is the period an item's windows are measured in. An outbound
// LackSigning can reschedule uses LackSigning's own period, so the signer stops
// before THORChain schedules its replacement, also when a mimir shortens the
// period below the constant. A mimir longer than the constant applies only
// once extended is set (see baseSigningWindow): before that, THORNode reserves
// the outbound's funds from migration for the constant only. A MIGRATE keeps
// the constant: LackSigning never reschedules one, and migrateFunds marks it
// stale on the constant.
func (c signingClock) periodFor(tx types.TxOutItem, extended bool) int64 {
	if c.reschedulePeriod <= 0 || isMigrateMemo(tx.Memo) {
		return c.period
	}
	if !extended {
		return min(c.reschedulePeriod, c.period)
	}
	return c.reschedulePeriod
}

// hasExtendedWindow reports whether any of tx's windows depends on the gate
// (see migrateWindowState): a MIGRATE that can take the MIGRATE window, an
// item whose THORChain lifetime is longer than the period (an EVM token or
// aggregator outbound), or an outbound under a mimir longer than the constant.
func hasExtendedWindow(tx types.TxOutItem, clock signingClock) bool {
	if isMigrateMemo(tx.Memo) && !ttypes.MigrateKeepsBaseWindow(tx.Chain) {
		return true
	}
	if baseSigningWindow(tx, clock.period, true) != baseSigningWindow(tx, clock.period, false) {
		return true
	}
	return !isMigrateMemo(tx.Memo) && clock.reschedulePeriod > clock.period
}

// passed reports whether a window of window blocks (at the current block
// time) starting at height from has passed by now, less the reschedule buffer
// (reference blocks). Ages are wall-clock time over the block time history, as
// THORChain measures them (signingWindowExpired); without a block time change
// this is now - window > from - buffer.
func (c signingClock) passed(from, now, window, buffer int64) bool {
	return signingWindowExpired(from, now, window, buffer, c.blockTimeMs, c.history)
}

// signedRetryExpired reports whether an item is past the signer's window for it
// at now. An unsigned item gets signingWindowFor from its height
// (migrateSigningWindow for a MIGRATE once the gate is open). A signed retry
// gets the base window, so dead bytes cannot hold the lane for the lifetime.
// Any other signed outbound with a SignedHeight also expires once its
// failedSigningWindow has passed from both its height and SignedHeight: an EVM
// token or aggregator item, whose base window is 3x, would otherwise
// rebroadcast bytes that cannot land at the head of its lane until age 3x, as a
// failing unsigned one does not (unsignedExpired). One signed late, after a
// halt, still gets that span from SignedHeight. Once the gate is open, a signed
// MIGRATE also keeps one base window counted from SignedHeight, but never past
// the unsigned MIGRATE window from its height. A transient broadcast failure or
// a restart then gets the same retry span however late in its window the item
// was signed, and dead bytes hold the lane for at most one base window less the
// buffer after signing: what the base window already allows an item signed at
// its own height. SignedHeight is first the attempt's start height, saved with
// the bytes, then raised to the height its first broadcast ended at if that
// broadcast fails and the read succeeds. Each span is measured on its own in
// wall-clock time, so none of them is a block difference across a block time
// change.
func signedRetryExpired(item TxOutStoreItem, tx types.TxOutItem, clock signingClock, now, buffer int64, extended bool) bool {
	if len(item.SignedTx) == 0 {
		return unsignedExpired(item, tx, clock, now, buffer, extended)
	}
	period := clock.periodFor(tx, extended)
	base := baseSigningWindow(tx, period, extended)
	baseExpired := clock.passed(item.Height, now, base, buffer)
	if !isMigrateMemo(tx.Memo) && item.SignedHeight > 0 {
		failed := failedSigningWindow(tx, period)
		return baseExpired || (clock.passed(item.Height, now, failed, buffer) && clock.passed(item.SignedHeight, now, failed, buffer))
	}
	if !extended || !isMigrateMemo(tx.Memo) || item.SignedHeight <= 0 {
		return baseExpired
	}
	// signingWindowFor is the unsigned MIGRATE window, or the base window for
	// a chain that keeps it (TRON, SOL), so the cap also denies those the extra
	// span
	capExpired := clock.passed(item.Height, now, signingWindowFor(tx, period, true), buffer)
	return capExpired || (baseExpired && clock.passed(item.SignedHeight, now, base, buffer))
}

// unsignedExpired reports whether an unsigned item is past its window at now.
// It keeps signingWindowFor from its height (the extended lifetime for an EVM
// token or aggregator outbound, and for a MIGRATE once the gate is open) while
// it is only retained: by a halt, a pending state or an unknown network
// version, none of which is an attempt. Once an attempt has failed on the
// item's own account (FailedHeight), it also expires one failedSigningWindow
// after both its height and that attempt, as the signer dropped every item
// before the extended windows existed. A MIGRATE whose keysign first fails at
// resume after a long halt still gets that window from the failure, and an
// item that fails early never holds its lane longer than before.
func unsignedExpired(item TxOutStoreItem, tx types.TxOutItem, clock signingClock, now, buffer int64, extended bool) bool {
	period := clock.periodFor(tx, extended)
	if clock.passed(item.Height, now, signingWindowFor(tx, period, extended), buffer) {
		return true
	}
	if item.FailedHeight <= 0 {
		return false
	}
	window := failedSigningWindow(tx, period)
	return clock.passed(item.Height, now, window, buffer) && clock.passed(item.FailedHeight, now, window, buffer)
}

// failedSigningWindow is the window an item that has failed on its own
// account gets, from its height and from that failure: the signer's window
// before the extended lifetimes, SigningTransactionPeriod, or THORChain's XMR
// lifetime for XMR.
func failedSigningWindow(tx types.TxOutItem, signingTransactionPeriod int64) int64 {
	if tx.Chain.Equals(common.XMRChain) {
		return ttypes.MaxTxOutSigningTransactionPeriod(signingTransactionPeriod)
	}
	return signingTransactionPeriod
}

// signFailedError marks a SignTx error on the item's own account, with the
// THORChain height the attempt started at and the item as signAndBroadcast
// last persisted it (with any refreshed gas), so processTransaction can record
// the item's FailedHeight without reverting that write.
type signFailedError struct {
	item   TxOutStoreItem
	height int64
	err    error
}

func (e *signFailedError) Error() string { return e.err.Error() }

func (e *signFailedError) Unwrap() error { return e.err }

// isItemSignFailure reports whether a SignTx error is a failure of the
// attempt rather than a retain: pending, not selected, a durable-nonce wait,
// an expiry or an unsupported XMR destination are handled on their own.
func isItemSignFailure(err error) bool {
	return err != nil &&
		!errors.Is(err, chainclienttypes.ErrTxPending) &&
		!errors.Is(err, tss.ErrNotSelectedForKeysign) &&
		!errors.Is(err, chainclienttypes.ErrDurableSerializeWait) &&
		!errors.Is(err, chainclienttypes.ErrPrerequisiteUnreadable) &&
		!errors.Is(err, chainclienttypes.ErrTxExpired) &&
		!errors.Is(err, chainclienttypes.ErrUnsupportedXMRDestination)
}

// keysignFailedAfterJoin reports whether err carries a keysign failure and
// every keysign failure in it names a TSS round, which go-tss records once the
// party has formed and the local party has sent a message. A UTXO tx's inputs
// can span several TSS requests (at most 15 messages each, each with its own
// leader), and their errors come back in one multierror in completion order,
// so each is checked rather than the first: one input whose party never
// formed is enough to start the failure clock. Plain errors beside them are
// skipped: the shared UTXO PostKeysignFailure appends one when it cannot post
// the blame, which says nothing about the party.
func keysignFailedAfterJoin(err error) bool {
	errs := []error{err}
	var merr *multierror.Error
	if errors.As(err, &merr) {
		errs = merr.Errors
	}
	found := false
	for _, e := range errs {
		var ksErr tss.KeysignError
		if !errors.As(e, &ksErr) {
			continue
		}
		if ksErr.Blame.Round == "" {
			return false
		}
		found = true
	}
	return found
}

// baseSigningWindow is THORChain's per-item lifetime for tx
// (TxOutItem.SigningTransactionPeriod), without the MIGRATE extension, once
// extended is set (see migrateWindowState). Until then it is the window the
// signer kept before that gate existed: the period, or 3x for XMR. A THORNode
// without the gate's consensus half reserves an ordinary outbound's funds
// from a retiring vault's migration for one period only, so signing an EVM
// token or aggregator outbound after that could spend funds a migration has
// taken.
//
// An item counts as an aggregator outbound only when it names an aggregator:
// without one the EVM clients send a plain transferOut, whose observation
// carries no aggregator fields, so THORChain matches it within one period
// (a gas asset) or the token period. A target asset or limit alone would
// otherwise let the signer pay a gas asset after the matcher stops looking,
// and the vault would be slashed for it.
func baseSigningWindow(tx types.TxOutItem, signingTransactionPeriod int64, extended bool) int64 {
	if !extended {
		return failedSigningWindow(tx, signingTransactionPeriod)
	}
	item := ttypes.TxOutItem{Chain: tx.Chain}
	if tx.Aggregator != "" {
		item.Aggregator = tx.Aggregator
		item.AggregatorTargetAsset = tx.AggregatorTargetAsset
		item.AggregatorTargetLimit = tx.AggregatorTargetLimit
	}
	if len(tx.Coins) > 0 {
		item.Coin = tx.Coins[0]
	}
	return item.SigningTransactionPeriod(signingTransactionPeriod)
}

// isMigrateMemo reports whether memo parses as a MIGRATE.
func isMigrateMemo(memo string) bool {
	parsed, err := mem.ParseMemo(common.LatestVersion, memo)
	return err == nil && parsed.IsType(mem.TxMigrate)
}

// errSigningHalted retains a queue item while HALTSIGNING or HaltSigning<Chain>
// is active. Dropping it instead would lose the outbound until THORChain
// reschedules it, which for a MIGRATE takes until it is stale.
var errSigningHalted = errors.New("signing halted")

// signingHalted reports whether HALTSIGNING or HaltSigning<Chain> is active at
// the given THORChain height, and whether the reading succeeded. halted is true
// only on a positive reading: a read error returns false, so the item reaches
// signAndBroadcast, which fails closed.
func (s *Signer) signingHalted(chain common.Chain, height int64) (halted, known bool) {
	halted, _, err := signing.CheckSigningHalt(s.thorchainBridge, chain, height)
	if err != nil {
		return false, false
	}
	return halted, true
}

// signingClockAt reads SigningTransactionPeriod with its block time and
// history, and the period LackSigning reschedules by, for signAndBroadcast and
// for the halt prune (once per pipeline pass).
//
// /thorchain/constants reports the constant, but LackSigning uses a
// SIGNINGTRANSACTIONPERIOD mimir when one is set (GetConfigInt64Ref: any value
// from 0 up), in reference blocks, scaled to the block time like the constant.
// A positive mimir becomes reschedulePeriod. A mimir of 0 makes LackSigning
// error out without rescheduling anything, so there is no replacement to race
// and the constant stays in use; an unset mimir (-1) leaves the constant as
// LackSigning's period too. The mimir can't be cached with the constants,
// which refresh once per churn interval, and a failed read returns an error:
// signAndBroadcast keeps the item unsigned and the prune skips the pass, since
// the window would otherwise rest on a period that may be too long.
func (s *Signer) signingClockAt(height int64) (signingClock, error) {
	period, blockTimeMs, history, err := s.constantsProvider.GetInt64ValueWithBlockTime(height, constants.SigningTransactionPeriod)
	if err != nil {
		return signingClock{}, err
	}
	mimir, err := s.thorchainBridge.GetMimir(constants.SigningTransactionPeriod.String())
	if err != nil {
		return signingClock{}, fmt.Errorf("fail to get %s mimir: %w", constants.SigningTransactionPeriod, err)
	}
	clock := signingClock{period: period, blockTimeMs: blockTimeMs, history: history}
	if mimir > 0 {
		clock.reschedulePeriod = constants.SigningTransactionPeriod.Unit().Scale(mimir, constants.ThorchainBlockTime.Milliseconds(), blockTimeMs)
	}
	return clock, nil
}

// hasSavedSpentRefs reports whether item carries an XMR signing observation
// whose spent output refs may still need importing.
func hasSavedSpentRefs(item TxOutStoreItem) bool {
	return item.TxOutItem.Chain.Equals(common.XMRChain) &&
		item.Observation != nil && len(item.Observation.SpentOutputRefs) > 0
}

// importSavedSpentRefs applies only the saved spent output refs of a retained
// XMR item, without signing or broadcasting, so a signing halt does not
// suspend the sidecar's spent-output bookkeeping. It reports whether the
// import is durable.
func (s *Signer) importSavedSpentRefs(item TxOutStoreItem) bool {
	ctx, cancel := context.WithTimeout(context.Background(), signingTimeoutForChain(item.TxOutItem.Chain))
	defer cancel()
	return s.applySpentOutputRefsFromObs(ctx, item.TxOutItem, item.Observation)
}

// dropStaleHalted removes an item that a signing halt is holding once it is
// past its signing window, as signAndBroadcast would. The pipeline does not
// spawn halted items, so without this THORChain's reschedules would pile up in
// the store for the whole halt and drain ahead of the live copy afterwards.
// Items with signed bytes or a terminal-round marker are left to
// signAndBroadcast's own rules.
func (s *Signer) dropStaleHalted(item TxOutStoreItem, height int64, clock signingClock, migrateWindow, migrateWindowKnown bool) {
	if item.Round7Retry || len(item.SignedTx) > 0 {
		return
	}
	// With the MIGRATE window gate unknown, a MIGRATE is kept until it can be
	// read, but never past its open-gate window.
	// A signing halt restarts the failure clock: a failure before the halt
	// says nothing about the item after it, so a halted item is judged on its
	// extended window alone, and its FailedHeight is cleared so that it
	// resumes on that window.
	retained := item
	retained.FailedHeight = 0
	if !unsignedExpired(retained, item.TxOutItem, clock, height, s.cfg.Signer.RescheduleBufferBlocks, migrateWindow || !migrateWindowKnown) {
		if item.FailedHeight > 0 {
			if _, err := s.storage.ClearFailedHeight(item); err != nil {
				s.logger.Error().Err(err).Msg("fail to clear the failure height of a halted tx out store item")
			}
		}
		return
	}
	// The prune works from this pass's listing. A signing routine that outlived
	// its timeout may have persisted SignedTx since, so remove the record only
	// while it is unchanged, as processTransaction's past-window drop does.
	removed, err := s.storage.RemoveIfUnchanged(item)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to remove stale halted tx out store item")
		return
	}
	if removed {
		s.logger.Info().
			Str("chain", item.TxOutItem.Chain.String()).
			Int64("height", item.Height).
			Int64("current_height", height).
			Str("memo", item.TxOutItem.Memo).
			Msg("discarded stale outbound held by a signing halt; THORChain reschedules it")
	}
}

func (s *Signer) canRepairCache(chain common.Chain) bool {
	_, ok := s.chains[chain].(acceptedTxCacheRecorder)
	return ok
}

func (s *Signer) storageList() []TxOutStoreItem {
	items := s.storage.List()
	if s.observer != nil && s.observer.IsChainClientStarted(common.XMRChain) {
		return items
	}
	// Filter only the materialized list. Deferred XMR, including signed retries,
	// stays durable without consuming signing attempts or expiring in the pipeline.
	return slices.DeleteFunc(items, func(item TxOutStoreItem) bool {
		return item.TxOutItem.Chain.Equals(common.XMRChain)
	})
}

func (s *Signer) processTransaction(item TxOutStoreItem) {
	s.logger.Info().
		Str("chain", item.TxOutItem.Chain.String()).
		Int64("height", item.Height).
		Int("status", int(item.Status)).
		Interface("tx", item.TxOutItem).
		Msg("Signing transaction")

	ctx, cancel := signingContext(item.TxOutItem.Chain)
	var signStart atomic.Int64
	checkpoint, obs, err := runWithContext(ctx, func() ([]byte, *types.TxInItem, error) {
		return s.signAndBroadcastAt(item, &signStart)
	})
	// A drop past the signing window is handled as a result, below.
	pastWindow := errors.Is(err, errPastSigningWindow)
	if pastWindow {
		err = nil
	}

	if errors.Is(err, chainclienttypes.ErrTxExpired) {
		// Expiry is terminal for this attempt, including saved payloads and
		// terminal-round retries. Never auto-observe it as a successful outbound.
		s.logger.Warn().Err(err).Interface("tx", item.TxOutItem).
			Msg("retiring expired transaction; awaiting THORChain rescheduling")
		if removeErr := s.storage.Remove(item); removeErr != nil {
			s.logger.Error().Err(removeErr).Msg("fail to remove expired tx out store item")
		}
		cancel()
		return
	}

	// Apply spent output refs from the signing observation before handling
	// errors. The observation is populated during FROST signing and contains
	// the real inputs consumed. Applying immediately ensures the sidecar
	// marks outputs spent even when broadcast fails (another signer may have
	// broadcast the same tx successfully).
	// If the chain client can report import durability, keep the txout item
	// until refs are applied so a restart can retry the same signed payload.
	// Fall back to the stored observation from a prior signing attempt.
	obsForRefs := obs
	if obsForRefs == nil {
		obsForRefs = item.Observation
	}
	if !s.applySpentOutputRefsFromObs(ctx, item.TxOutItem, obsForRefs) {
		s.logger.Warn().
			Interface("tx", item.TxOutItem).
			Msg("xmr spent output refs not durable; keeping tx out store item for retry")
		cancel()
		return
	}

	if err != nil {
		if errors.Is(err, chainclienttypes.ErrUnsupportedXMRDestination) && item.TxOutItem.Chain.Equals(common.XMRChain) &&
			!item.Round7Retry && len(item.SignedTx) == 0 && len(item.Checkpoint) == 0 && len(item.TxOutItem.Checkpoint) == 0 &&
			item.Observation == nil && len(checkpoint) == 0 && obs == nil {
			// Retire only this local unsigned attempt, never the on-chain
			// obligation. A delete failure leaves it retryable; THORChain can
			// also supply the same unsupported destination in a later schedule.
			if removeErr := s.storage.Remove(item); removeErr != nil {
				s.logger.Error().Err(removeErr).Str("item", item.Key()).
					Msg("fail to retire unsupported unsigned XMR destination")
			} else {
				s.logger.Warn().Str("chain", item.TxOutItem.Chain.String()).Str("item", item.Key()).
					Stringer("destination", item.TxOutItem.ToAddress).
					Msg("retired local unsigned attempt for unsupported destination; on-chain obligation remains pending")
			}
			cancel()
			return
		}
		// Always store the checkpoint of the built tx if we have one. This ensures the same
		// vault will never attempt multiple txs for an outbound, as further protection
		// against cases like https://gitlab.com/thorchain/thornode/-/merge_requests/4344.
		// In tradeoff, we accept a higher likelihood of temporary stuck outbounds.
		ksErr := tss.KeysignError{}
		// Terminal-round failure = the keysign crossed a signature-exposure
		// boundary (secp256k1 KEYSIGN9 under tss-lib v3, EDDSAKEYSIGN3 under
		// ed25519, or FROST frost_share/frost_result). FROST preprocess remains
		// non-terminal because no signature share has been broadcast yet.
		// Round7Retry persists on the item — its name is the legacy v1 label and
		// is kept stable for on-disk schema compatibility.
		isTerminalRound := errors.As(err, &ksErr) && ksErr.IsTerminalRound()
		// A signature whose pre-broadcast write failed already exists; retry that
		// write so the next pass only rebroadcasts these bytes instead of re-signing.
		var unsaved *unsavedSignedTxError
		hasUnsaved := errors.As(err, &unsaved)
		if hasUnsaved {
			item = unsaved.item
			if checkpoint == nil {
				checkpoint = item.Checkpoint
			}
		}
		// The first attempt that fails on its own account starts the item's
		// fallback window (unsignedExpired). With a checkpoint it is written in
		// the same compare-and-set, from this routine's copy, so neither write
		// overwrites the other.
		var signFailed *signFailedError
		recordFailure := errors.As(err, &signFailed) && !hasUnsaved &&
			len(item.SignedTx) == 0 && item.FailedHeight == 0 && signFailed.height > 0
		if recordFailure {
			// signAndBroadcast's copy, which carries any gas it refreshed and
			// persisted before signing
			item = signFailed.item
			item.FailedHeight = signFailed.height
		}
		if checkpoint != nil || isTerminalRound || hasUnsaved {
			item.Checkpoint = checkpoint
			if isTerminalRound {
				s.logger.Error().Err(err).Interface("tx", item.TxOutItem).Msg("terminal-round signing error")
				item.Round7Retry = true
			}
			// A compare-and-set, like the failure-only write below: a routine
			// that outlived its timeout may have saved signed bytes after this
			// copy was loaded, and those win.
			if written, storeErr := s.storage.RecordCheckpoint(item); storeErr != nil {
				s.logger.Error().Err(storeErr).Msg("fail to persist checkpoint after sign failure")
			} else if !written {
				s.logger.Warn().Interface("tx", item.TxOutItem).Msg("kept the stored signature over this attempt's checkpoint")
			}
		} else if recordFailure {
			// A write made only to record the failure sets FailedHeight alone on
			// a record still unexposed: a routine that outlived its timeout may
			// have saved signed bytes after this copy was loaded, and any gas
			// this attempt refreshed was persisted before it signed.
			if _, storeErr := s.storage.MarkFailedAt(item, item.FailedHeight); storeErr != nil {
				s.logger.Error().Err(storeErr).Msg("fail to record the failure height of a tx out store item")
			}
		}

		// An attempt that reached SignTx and outlived its timeout is a failure
		// on the item's account, like a SignTx error: for non-XMR chains the
		// timeout and the keysign's own run about the same time, and the
		// routine's error is lost when the timeout fires first. Only this
		// timeout counts, not a deadline wrapped in the routine's own error,
		// and not for a MIGRATE with its window open (signAndBroadcastAt).
		// Only FailedHeight is written, and only on a record still unexposed:
		// the routine may sign later.
		if ctxErr := ctx.Err(); ctxErr != nil && err == ctxErr && !hasUnsaved && len(item.SignedTx) == 0 && item.FailedHeight == 0 {
			if started := signStart.Load(); started > 0 {
				if _, storeErr := s.storage.MarkFailedAt(item, started); storeErr != nil {
					s.logger.Error().Err(storeErr).Msg("fail to record the failure height of a timed-out signing attempt")
				}
			}
		}

		switch {
		case errors.Is(err, chainclienttypes.ErrTxPending) || errors.Is(err, tss.ErrNotSelectedForKeysign):
			s.logger.Debug().Interface("tx", item.TxOutItem).Err(err).Msg("retaining pending signing transaction")
		case errors.Is(err, errSigningHalted):
			s.logger.Debug().Interface("tx", item.TxOutItem).Err(err).Msg("retaining transaction while signing is halted")
			// a halt restarts the failure clock (see dropStaleHalted)
			if item.FailedHeight > 0 {
				if _, clearErr := s.storage.ClearFailedHeight(item); clearErr != nil {
					s.logger.Error().Err(clearErr).Msg("fail to clear the failure height of a halted tx out store item")
				}
			}
		case errors.Is(err, errMigrateWindowUnknown):
			s.logger.Debug().Interface("tx", item.TxOutItem).Err(err).Msg("retaining MIGRATE until the MIGRATE window gate can be read")
		case errors.Is(err, errSigningHaltUnknown):
			s.logger.Warn().Interface("tx", item.TxOutItem).Err(err).Msg("retaining transaction until the signing halt can be read")
		default:
			s.logger.Error().Interface("tx", item.TxOutItem).Err(err).Msg("fail to sign and broadcast tx out store item")
		}
		cancel()
		return
		// The 'item' for loop should not be items[0],
		// because problems which return 'nil, nil' should be skipped over instead of blocking others.
		// When signAndBroadcast returns an error (such as from a keysign timeout),
		// a 'return' and not a 'continue' should be used so that nodes can all restart the list,
		// for when the keysign failure was from a loss of list synchrony.
		// Otherwise, out-of-sync lists would cycle one timeout at a time, maybe never resynchronising.
	}
	cancel()

	// if enabled and the observation is non-nil, instant observe the outbound
	if s.shouldAutoObserve(item.TxOutItem) && obs != nil {
		s.observer.ObserveSigned(types.TxIn{
			Chain:                  item.TxOutItem.Chain,
			TxArray:                []*types.TxInItem{obs},
			MemPool:                true,
			Filtered:               true,
			ConfirmationRequired:   0,
			AllowFutureObservation: true,
		})
	}

	if pastWindow {
		// Only this copy is known to be past its window. A record that a
		// timed-out routine signed since, or whose SignedHeight it raised,
		// keeps its own window (a span from SignedHeight for a signed EVM
		// token, or a base window from it for a MIGRATE).
		removed, removeErr := s.storage.RemoveIfUnchanged(item)
		switch {
		case removeErr != nil:
			s.logger.Error().Err(removeErr).Msg("fail to remove a tx out store item past its signing window")
		case !removed:
			s.logger.Debug().Interface("tx", item.TxOutItem).Msg("past-window copy left the stored record: it is gone or changed since this copy was loaded")
		}
		return
	}

	// We have a successful broadcast! Remove the item from our store
	if err = s.storage.Remove(item); err != nil {
		s.logger.Error().Err(err).Msg("fail to update tx out store item")
	}
}

// signingContext bounds one processTransaction attempt by
// signingTimeoutForChain; tests replace it to end an attempt at a known point.
var signingContext = func(chain common.Chain) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), signingTimeoutForChain(chain))
}

func signingTimeoutForChain(chain common.Chain) time.Duration {
	if chain.Equals(common.XMRChain) {
		return 15 * time.Minute
	}
	// a single non-XMR keysign should not take longer than 5 minutes, regardless TSS or local
	return 5 * time.Minute
}

func (s *Signer) applySpentOutputRefsFromObs(ctx context.Context, tx types.TxOutItem, obs *types.TxInItem) bool {
	if obs == nil || len(obs.SpentOutputRefs) == 0 {
		return true
	}
	chain, ok := s.chains[tx.Chain]
	if !ok {
		return !tx.Chain.Equals(common.XMRChain)
	}
	obsTx := common.NewObservedTx(
		common.NewTx(
			common.TxID(obs.Tx),
			common.Address(obs.Sender),
			common.Address(obs.To),
			obs.Coins,
			obs.Gas,
			obs.Memo,
		),
		obs.BlockHeight,
		obs.ObservedVaultPubKey,
		obs.BlockHeight,
	)
	obsTx.SpentOutputRefs = common.OutputRefsFromPointers(obs.SpentOutputRefs)
	obsTx.XmrTxKey = obs.TxKey
	s.logger.Info().
		Str("tx_hash", obs.Tx).
		Int("refs", len(obs.SpentOutputRefs)).
		Msg("applying spent output refs from signing observation")
	outcome := make(chan bool, 1)
	onOutcome := func(applied bool) {
		// The contract is exactly-once, but keep a misbehaving implementation
		// from blocking its retry goroutine after the signer has timed out.
		select {
		case outcome <- applied:
		default:
		}
	}
	applier, ok := chain.(chainclienttypes.SpentOutputRefsApplier)
	if !ok {
		// Exact spent refs and wire-memo authentication are XMR signing
		// invariants. Never discard an XMR TxOut without the production hook.
		return !tx.Chain.Equals(common.XMRChain)
	}
	applier.ApplySpentOutputRefsWithOutcome(chainclienttypes.SpentOutputRefsImport{
		Tx:       obsTx,
		WireMemo: types.XMRWireMemo(tx.Memo, tx.OriginalMemo),
	}, onOutcome)
	select {
	case applied := <-outcome:
		return applied
	case <-ctx.Done():
		return false
	case <-s.stopChan:
		return false
	}
}

// signingWindowExpired reports whether an outbound scheduled at height is too
// old to sign at blockHeight: within rescheduleBufferBlocks (reference blocks)
// of THORChain rescheduling it after signingWindow blocks at blockTimeMs. Ages
// are measured in wall-clock time over the block time history, as THORChain
// does, so the two agree across a block time change; without a change this is
// blockHeight - signingWindow > height - rescheduleBufferBlocks. A window no
// longer than the buffer leaves nothing to sign; only an unknown block time
// falls back to that block count.
func signingWindowExpired(height, blockHeight, signingWindow, rescheduleBufferBlocks, blockTimeMs int64, history constants.BlockTimeHistory) bool {
	if blockTimeMs <= 0 {
		return blockHeight-signingWindow > height-rescheduleBufferBlocks
	}
	refMs := constants.ThorchainBlockTime.Milliseconds()
	// the scaled window times its block time overstates the wall-clock period
	// by under one block, which the buffer covers
	maxAgeMs := signingWindow*blockTimeMs - rescheduleBufferBlocks*refMs
	if maxAgeMs <= 0 {
		// The window (current blocks) and the buffer (reference blocks) are
		// both durations here: a SIGNINGTRANSACTIONPERIOD mimir of 100 at a
		// quarter of the reference block time is a 400-block window of 600 s
		// against a 900 s buffer, so LackSigning may reschedule any item
		// before a keysign started now could finish.
		return true
	}
	// expired once strictly older than maxAgeMs, as the block count above
	return height <= history.HeightAgo(blockHeight, maxAgeMs+1, refMs)
}

// round7Attempts returns how many signing periods have passed since height in
// wall-clock time, as THORNode counts outbound attempts across a block time
// change: (blockHeight - height) / signingWindow without one. signingWindow is
// the period in blocks at blockTimeMs.
func round7Attempts(height, blockHeight, signingWindow, blockTimeMs int64, history constants.BlockTimeHistory) int64 {
	periodMs := signingWindow * blockTimeMs
	if periodMs <= 0 {
		return (blockHeight - height) / signingWindow
	}
	return history.ElapsedMs(height, blockHeight, constants.ThorchainBlockTime.Milliseconds()) / periodMs
}
