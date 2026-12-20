package signer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type evmOrderingClient struct {
	MockSuccessChainClient
	sync.Mutex
	attempts      []string
	nonceAdvanced bool
	cache         *signercache.CacheManager
}

func (c *evmOrderingClient) SignTx(tx types.TxOutItem, height int64) ([]byte, []byte, *types.TxInItem, error) {
	c.Lock()
	c.attempts = append(c.attempts, tx.Memo)
	c.Unlock()
	if c.cache != nil {
		check, err := c.cache.SignTxCacheCheck(tx.CacheHash(), nil, nil)
		if err != nil || check.SkipSign {
			return nil, nil, nil, err
		}
		return c.MockSuccessChainClient.SignTx(tx, height)
	}
	if tx.Memo == "first" {
		if c.nonceAdvanced {
			return nil, nil, nil, nil
		}
		return nil, []byte("0"), nil, tss.ErrNotSelectedForKeysign
	}
	return c.MockSuccessChainClient.SignTx(tx, height)
}

func (s *SignCoverageSuite) TestEVMNonselectionPreservesPipelineOrderAcrossRestart(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200},
		vault:       ttypes.Vault{Status: ttypes.VaultStatus_RetiringVault},
	}
	path := c.MkDir()
	storage, err := NewSignerStore(path, config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	client := &evmOrderingClient{}
	sign := &Signer{
		logger: log.Logger, cfg: config.Bifrost{Signer: config.BifrostSignerConfiguration{RescheduleBufferBlocks: 5}},
		thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: client, common.AVAXChain: &MockSuccessChainClient{}},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: storage,
		localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}
	// Exercise steady-state queue ordering independently of the constants
	// provider's existing concurrent first-load path.
	c.Assert(sign.constantsProvider.EnsureConstants(bridge.blockHeight), IsNil)
	first := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault, ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		Coins: common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))), Memo: "first",
	}, 0)
	second := first
	second.Index = 1
	second.TxOutItem.Memo = "second"
	other := first
	other.Index = 2
	other.TxOutItem.Chain = common.AVAXChain
	c.Assert(storage.Batch([]TxOutStoreItem{second, other, first}), IsNil)
	pipeline, err := newPipeline(2)
	c.Assert(err, IsNil)
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, DeepEquals, []string{"first"})
	c.Assert(storage.List(), HasLen, 2) // Other chain progressed independently.
	c.Assert(storage.Close(), IsNil)

	storage, err = NewSignerStore(path, config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer storage.Close()
	sign.storage = storage
	stored, err := storage.Get(first.Key())
	c.Assert(err, IsNil)
	c.Assert(string(stored.Checkpoint), Equals, "0")
	pipeline, err = newPipeline(2)
	c.Assert(err, IsNil)
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, DeepEquals, []string{"first", "first"})

	// Chain nonce evidence releases the unsigned item before THORNode observes
	// it, so a newly eligible signer can join the next outbound's party.
	c.Assert(stored.TxOutItem.OutHash.IsEmpty(), Equals, true)
	client.nonceAdvanced = true
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, HasLen, 3)
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, DeepEquals, []string{"first", "first", "first", "second"})
	c.Assert(storage.List(), HasLen, 0)
}

func (s *SignCoverageSuite) TestEVMPendingCheckpointDoesNotLogFailure(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{blockHeight: 100, constants: map[string]int64{
		constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200,
	}}
	storage, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer storage.Close()
	client := &MockSignErrorChainClient{signErr: chainclienttypes.ErrTxPending, checkpoint: []byte("pending-checkpoint")}
	var logs bytes.Buffer
	sign := &Signer{
		logger: zerolog.New(&logs), thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: client},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: storage,
		localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault,
		ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
	}, 0)
	c.Assert(storage.Set(item), IsNil)
	sign.processTransaction(item)
	retained, err := storage.Get(item.Key())
	c.Assert(err, IsNil)
	c.Assert(retained.Checkpoint, DeepEquals, client.checkpoint)
	c.Assert(strings.Contains(logs.String(), `"level":"error"`), Equals, false)
	// Real failures still surface as errors and retain the item.
	logs.Reset()
	client.signErr = errors.New("signing failed")
	sign.processTransaction(retained)
	c.Assert(strings.Contains(logs.String(), `"level":"error"`), Equals, true)
}

func (s *SignCoverageSuite) TestEVMRetiredApprovalReleasesPipelineLane(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200},
		vault:       ttypes.Vault{Status: ttypes.VaultStatus_RetiringVault},
	}
	storage, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer storage.Close()
	// The EVM client returns no transaction, checkpoint or observation after
	// proving a mined approval reverted. Exercise that result through the queue.
	client := &evmOrderingClient{nonceAdvanced: true}
	sign := &Signer{
		logger:          log.Logger,
		cfg:             config.Bifrost{Signer: config.BifrostSignerConfiguration{AutoObserve: true, RescheduleBufferBlocks: 5}},
		thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.AVAXChain: client},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: storage,
		localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
		// A false auto-observation would reach the deliberately nil observer.
	}
	c.Assert(sign.constantsProvider.EnsureConstants(bridge.blockHeight), IsNil)
	first := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.AVAXChain, VaultPubKey: vault, ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		Coins: common.NewCoins(common.NewCoin(common.AVAXAsset, cosmos.NewUint(1000))), Memo: "first",
	}, 0)
	first.Checkpoint = []byte("saved-signed-approval")
	second := first
	second.Index = 1
	second.Checkpoint = nil
	second.TxOutItem.Memo = "second"
	c.Assert(storage.Batch([]TxOutStoreItem{second, first}), IsNil)
	pipeline, err := newPipeline(1)
	c.Assert(err, IsNil)
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, DeepEquals, []string{"first"})
	c.Assert(client.broadcastTxs, Equals, 0)
	remaining := storage.List()
	c.Assert(remaining, HasLen, 1)
	c.Assert(remaining[0].Key(), Equals, second.Key())
	pipeline.SpawnSignings(sign, bridge)
	pipeline.Wait()
	c.Assert(client.attempts, DeepEquals, []string{"first", "second"})
	c.Assert(client.broadcastTxs, Equals, 1)
	c.Assert(storage.List(), HasLen, 0)
}

func (s *SignCoverageSuite) TestSignerCacheFailureThenHoldReleasesLane(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100,
		constants:   map[string]int64{constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200},
		mimirs:      map[string]int64{"MAXOUTBOUNDATTEMPTS": 5},
		vault:       ttypes.Vault{Status: ttypes.VaultStatus_ActiveVault},
	}
	queue, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer queue.Close()
	cache := func() (*signercache.CacheManager, *leveldb.DB) {
		db, openErr := leveldb.Open(storage.NewMemStorage(), nil)
		c.Assert(openErr, IsNil)
		cm, newErr := signercache.NewSignerCacheManager(db)
		c.Assert(newErr, IsNil)
		return cm, db
	}
	unavailable, db := cache()
	c.Assert(db.Close(), IsNil)
	client := &evmOrderingClient{cache: unavailable}
	sign := &Signer{
		logger: log.Logger, thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: client},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: queue,
		localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}
	c.Assert(sign.constantsProvider.EnsureConstants(bridge.blockHeight), IsNil)
	first := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault, ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		Coins: common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))), Memo: "first",
	}, 0)
	second := first
	second.Index = 1
	second.TxOutItem.Memo = "second"
	first.Checkpoint = []byte("pinned nonce")
	first.Round7Retry = true
	c.Assert(queue.Batch([]TxOutStoreItem{second, first}), IsNil)
	pipeline, err := newPipeline(1)
	c.Assert(err, IsNil)
	run := func() {
		pipeline.SpawnSignings(sign, bridge)
		pipeline.Wait()
	}
	run()
	c.Assert(client.attempts, DeepEquals, []string{"first"})
	retained, err := queue.Get(first.Key())
	c.Assert(err, IsNil)
	c.Assert(retained.Checkpoint, DeepEquals, first.Checkpoint)
	c.Assert(retained.Round7Retry, Equals, true)
	c.Assert(queue.List(), HasLen, 2)
	c.Assert(client.broadcastTxs, Equals, 0)

	// A readable, ownerless guard must let this vault progress on the next tick.
	client.cache, db = cache()
	defer db.Close()
	key := first.TxOutItem.CacheHash()
	c.Assert(client.cache.SetSigned(key, "vault", "observed"), IsNil)
	c.Assert(client.cache.SetSignedWithExpiry(key, "vault", "conflict", 1), IsNil)
	run()
	c.Assert(queue.List(), HasLen, 1)
	c.Assert(client.broadcastTxs, Equals, 0)
	run()
	c.Assert(client.attempts, DeepEquals, []string{"first", "first", "second"})
	c.Assert(client.broadcastTxs, Equals, 1)
	c.Assert(queue.List(), HasLen, 0)
	c.Assert(client.cache.HasSigned(key), Equals, true)
}

// A saved retry bypasses SignTx. The accepted bytes must still go through the
// conditional cache write and must not loop once the conflict is durable.
type replayConflictClient struct {
	evmOrderingClient
}

func (client *replayConflictClient) BroadcastTx(tx types.TxOutItem, signed []byte) (string, error) {
	client.broadcastTxs++
	return "", client.cache.RecordAcceptedBroadcast(tx.CacheHash(), tx.CacheVault(tx.Chain), string(signed), 1, nil, func(string) signercache.LookupResult { return signercache.LookupAmbiguous })
}

func (s *SignCoverageSuite) TestSavedBroadcastConflictRetiresWithoutSigning(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	bridge := &mockSignBridge{
		blockHeight: 100, constants: map[string]int64{constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200},
		vault: ttypes.Vault{Status: ttypes.VaultStatus_ActiveVault},
	}
	queue, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	defer queue.Close()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	c.Assert(err, IsNil)
	defer db.Close()
	client := &replayConflictClient{}
	client.cache, err = signercache.NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	observer := &destinationTestObserver{}
	sign := &Signer{
		observer: observer, cfg: config.Bifrost{Signer: config.BifrostSignerConfiguration{AutoObserve: true}},
		logger: log.Logger, thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
		chains:    map[common.Chain]chainclients.ChainClient{common.ETHChain: client},
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: queue,
		localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
	}
	c.Assert(sign.constantsProvider.EnsureConstants(bridge.blockHeight), IsNil)
	item := NewTxOutStoreItem(90, types.TxOutItem{
		Chain: common.ETHChain, VaultPubKey: vault, ToAddress: "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
		Coins: common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))), Memo: "retry",
	}, 0)
	key := item.TxOutItem.CacheHash()
	c.Assert(client.cache.SetSignedWithExpiry(key, "another-vault", "payment-b", 1), IsNil)
	item.SignedTx = []byte("payment-a")
	item.Observation = &types.TxInItem{Tx: "payment-a"}
	item.Round7Retry = true
	c.Assert(queue.Set(item), IsNil)
	sign.processTransaction(item)
	c.Assert(client.attempts, HasLen, 0)
	c.Assert(client.broadcastTxs, Equals, 1)
	c.Assert(queue.List(), HasLen, 0)
	c.Assert(observer.observations.Load(), Equals, int32(0))
	client.cache.RemoveSigned("payment-a")
	client.cache.RemoveSigned("payment-b")
	check, err := client.cache.SignTxCacheCheck(key, nil, nil)
	c.Assert(err, IsNil)
	c.Assert(check.Phase, Equals, signercache.PhaseUnresolvedHold)
}

type acceptedCacheClient struct {
	evmOrderingClient
	chain       common.Chain
	repairs     []string
	repairErr   error
	onBroadcast func()
	submitErr   error
}

func (client *acceptedCacheClient) GetChain() common.Chain { return client.chain }

func (*acceptedCacheClient) SignedTxID(signed []byte) (string, error) {
	if string(signed) != "signed" {
		return "", errors.New("unexpected payload")
	}
	return "accepted", nil
}

func (client *acceptedCacheClient) BroadcastTx(types.TxOutItem, []byte) (string, error) {
	client.broadcastTxs++
	if client.onBroadcast != nil {
		client.onBroadcast()
	}
	if client.submitErr != nil && !errors.Is(client.submitErr, signercache.ErrSignerCacheUnavailable) {
		return "", client.submitErr
	}
	return "accepted", client.submitErr
}

func (client *acceptedCacheClient) RetryAcceptedTxCache(_ types.TxOutItem, signed []byte, id string) error {
	client.repairs = append(client.repairs, id+"/"+string(signed))
	return client.repairErr
}

type failAcceptanceStore struct{ SignerStorage }

func (s failAcceptanceStore) Set(item TxOutStoreItem) error {
	if item.PendingTxID != "" {
		return leveldb.ErrReadOnly
	}
	return s.SignerStorage.Set(item)
}

func (s *SignCoverageSuite) TestAcceptedPaymentRetriesOnlyCacheAcrossRestart(c *C) {
	vault, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		chain               common.Chain
		submitErr, terminal error
	}{
		{common.XRPChain, signercache.ErrSignerCacheUnavailable, nil},
		{common.XRPChain, signercache.ErrSignerCacheUnavailable, signercache.ErrSignerCacheConflict},
		{common.XRPChain, context.DeadlineExceeded, nil},
		{common.TRONChain, io.ErrUnexpectedEOF, nil},
	} {
		terminal := tc.terminal
		path := c.MkDir()
		queue, openErr := NewSignerStore(path, config.LevelDBOptions{}, "")
		c.Assert(openErr, IsNil)
		bridge := &mockSignBridge{
			blockHeight: 100, constants: map[string]int64{constants.SigningTransactionPeriod.String(): 300, constants.ChurnInterval.String(): 43200},
			vault: ttypes.Vault{Status: ttypes.VaultStatus_ActiveVault},
		}
		client := &acceptedCacheClient{chain: tc.chain, submitErr: tc.submitErr, repairErr: signercache.ErrSignerCacheUnavailable}
		observer := &destinationTestObserver{}
		newSigner := func() *Signer {
			sign := &Signer{
				observer: observer, cfg: config.Bifrost{Signer: config.BifrostSignerConfiguration{AutoObserve: true}},
				logger: log.Logger, thorchainBridge: bridge, constantsProvider: NewConstantsProvider(bridge),
				chains:    map[common.Chain]chainclients.ChainClient{tc.chain: client},
				pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(), m: GetMetricForTest(c), storage: queue,
				localPubKeyECDSA: vault, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr(),
			}
			c.Assert(sign.constantsProvider.EnsureConstants(bridge.blockHeight), IsNil)
			return sign
		}
		sign := newSigner()
		delivery := types.TxOut{Height: 90, TxArray: []types.TxArrayItem{{
			Chain: tc.chain, VaultPubKey: vault, ToAddress: "rQwpQ54X5gJyLGg4QGp3HSkjdf3u37NqiZ",
			Coin: common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(1000)), Memo: "retry",
		}}}
		if tc.chain == common.TRONChain {
			delivery.TxArray[0].ToAddress = "TU6nEM4GTca2L5AuDTnY1qp1rkQ2t8NxvM"
		}
		item := NewTxOutStoreItem(delivery.Height, delivery.TxArray[0].TxOutItem(delivery.Height), 0)
		other := NewTxOutStoreItem(91, item.TxOutItem, 0)
		other.TxOutItem.VaultPubKey = ttypes.GetRandomPubKey()
		key := item.TxOutItem.CacheHash()
		c.Assert(other.TxOutItem.CacheHash(), Equals, key)
		c.Assert(other.Key(), Not(Equals), item.Key())
		item.SignedTx = []byte("signed")
		item.Checkpoint = []byte("sequence")
		item.Observation = &types.TxInItem{Tx: "accepted"}
		c.Assert(queue.Set(item), IsNil)
		sign.storage = failAcceptanceStore{queue}
		_, _, err = sign.signAndBroadcast(item)
		c.Assert(errors.Is(err, leveldb.ErrReadOnly), Equals, true)
		c.Assert(client.broadcastTxs, Equals, 0)
		sign.storage = queue

		// Once the client starts submitting, even a simultaneous outage of
		// both stores must leave a durable guard. No in-memory state survives.
		var concurrentErr, outageErr, readErr error
		var guarded bool
		client.onBroadcast = func() {
			client.onBroadcast = nil
			guarded, readErr = queue.CacheRepairPending(key)
			if terminal != nil {
				outageErr = queue.GetInternalDb().SetReadOnly()
			}
			_, _, concurrentErr = sign.signAndBroadcast(other)
		}
		sign.processTransaction(item)
		c.Assert(readErr, IsNil)
		c.Assert(guarded, Equals, true)
		c.Assert(outageErr, IsNil)
		c.Assert(errors.Is(concurrentErr, chainclienttypes.ErrTxPending), Equals, true)
		c.Assert(client.broadcastTxs, Equals, 1)
		pending, readErr := queue.CacheRepairPending(key)
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, true, Commentf("%s: %v", tc.chain, tc.submitErr))
		if terminal == nil {
			c.Assert(sign.storeTxOut(delivery), IsNil)
		}
		c.Assert(queue.Close(), IsNil)
		queue, openErr = NewSignerStore(path, config.LevelDBOptions{}, "")
		c.Assert(openErr, IsNil)
		sign = newSigner()
		c.Assert(sign.storeTxOut(delivery), IsNil)
		_, _, err = sign.signAndBroadcast(other)
		c.Assert(errors.Is(err, chainclienttypes.ErrTxPending), Equals, true)
		// Expiry would retire a normal broadcast retry. This is local repair.
		bridge.blockHeight = 1000
		for _, nextErr := range []error{signercache.ErrSignerCacheUnavailable, terminal} {
			items := queue.List()
			c.Assert(items, HasLen, 1)
			c.Assert(items[0].PendingTxID, Equals, "accepted")
			c.Assert(items[0].Checkpoint, DeepEquals, item.Checkpoint)
			c.Assert(items[0].SignedTx, DeepEquals, item.SignedTx)
			c.Assert(items[0].Observation, NotNil)
			c.Assert(items[0].Observation.Tx, Equals, "accepted")
			client.repairErr = nextErr
			sign.processTransaction(items[0])
		}
		c.Assert(client.attempts, HasLen, 0)
		c.Assert(client.broadcastTxs, Equals, 1)
		c.Assert(client.repairs, DeepEquals, []string{"accepted/signed", "accepted/signed"})
		c.Assert(observer.observations.Load(), Equals, int32(0))
		c.Assert(queue.List(), HasLen, 0)
		pending, readErr = queue.CacheRepairPending(key)
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, false)

		// A regular rejected submission still retries its original bytes.
		// Success must remove both keys using the original queue snapshot.
		bridge.blockHeight = 100
		c.Assert(queue.Set(item), IsNil)
		client.submitErr = chainclienttypes.ErrBroadcastRejected
		sign.processTransaction(item)
		saved, err := queue.Get(item.Key())
		c.Assert(err, IsNil)
		c.Assert(saved.PendingTxID, Equals, "")
		c.Assert(saved.SignedTx, DeepEquals, item.SignedTx)
		pending, readErr = queue.CacheRepairPending(key)
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, false)
		client.submitErr = nil
		sign.processTransaction(saved)
		c.Assert(client.broadcastTxs, Equals, 3)
		c.Assert(queue.List(), HasLen, 0)
		pending, readErr = queue.CacheRepairPending(key)
		c.Assert(readErr, IsNil)
		c.Assert(pending, Equals, false)
		c.Assert(queue.Close(), IsNil)
	}
}

// An uncertain RPC result permits only a retry of the original bytes and
// only while this signer knows the outcome of every submission it made.
func (s *SignCoverageSuite) TestPendingSubmissionLiveRetry(c *C) {
	for _, tc := range []struct {
		name        string
		chain       common.Chain
		first, next error
		stop        string
	}{
		{"truncated reply", common.TRONChain, io.ErrUnexpectedEOF, nil, ""},
		{"timeout then rejection", common.TRONChain, io.ErrUnexpectedEOF, chainclienttypes.ErrBroadcastRejected, ""},
		{"timeout then accepted", common.XRPChain, context.DeadlineExceeded, signercache.ErrSignerCacheUnavailable, ""},
		{"accepted", common.TRONChain, signercache.ErrSignerCacheUnavailable, nil, "repair"},
		{"expiry", common.XRPChain, context.DeadlineExceeded, nil, "expiry"},
		{"halt", common.TRONChain, io.ErrUnexpectedEOF, nil, "halt"},
		{"outbound halt", common.XRPChain, context.DeadlineExceeded, nil, "outbound halt"},
		{"wrong ID", common.TRONChain, io.ErrUnexpectedEOF, nil, "wrong ID"},
	} {
		sign, bridge, vault := outboundHaltSigner(c, map[string]int64{"MAXOUTBOUNDATTEMPTS": 10})
		bridge.keysignErr = nil
		bridge.vault = vault
		client := &acceptedCacheClient{chain: tc.chain, submitErr: tc.first}
		sign.chains[tc.chain] = client
		queue, err := NewSignerStore("", config.LevelDBOptions{}, "")
		c.Assert(err, IsNil)
		sign.storage, sign.m = queue, GetMetricForTest(c)
		sign.localPubKeyECDSA = vault.PubKey
		observer := &destinationTestObserver{}
		sign.observer, sign.cfg.Signer.AutoObserve = observer, true
		item := outboundHaltItem(c, vault, false, outboundHaltOutMemo)
		item.TxOutItem.Chain = tc.chain
		item.SignedTx, item.Checkpoint = []byte("signed"), []byte("pinned")
		item.Observation = &types.TxInItem{Tx: "accepted"}
		item.Round7Retry = tc.stop == "expiry"
		c.Assert(queue.Set(item), IsNil)
		sign.processTransaction(item)
		saved, err := queue.Get(item.Key())
		c.Assert(err, IsNil)
		c.Assert(saved.PendingTxID, Equals, "accepted", Commentf("%s", tc.name))
		other := NewTxOutStoreItem(91, item.TxOutItem, 0)
		other.TxOutItem.VaultPubKey = vault2
		_, _, err = sign.signAndBroadcast(other)
		c.Assert(errors.Is(err, chainclienttypes.ErrTxPending), Equals, true)
		client.submitErr = tc.next
		switch tc.stop {
		case "halt":
			bridge.mimirs["HALTSIGNING"] = 1
		case "outbound halt":
			bridge.mimirs[constants.MimirKeyHaltOutbound] = 1
		case "expiry":
			bridge.blockHeight = 450
		case "wrong ID":
			saved.SignedTx = []byte("changed")
			c.Assert(queue.Set(saved), IsNil)
		}
		sign.processTransaction(saved)
		stop := tc.stop
		if stop == "halt" {
			// A signing halt retains the live submission and its guard: no
			// broadcast and no repair. The same bytes go out once it lifts.
			c.Assert(client.broadcastTxs, Equals, 1)
			c.Assert(client.repairs, HasLen, 0)
			pending, readErr := queue.CacheRepairPending(item.TxOutItem.CacheHash())
			c.Assert(readErr, IsNil)
			c.Assert(pending, Equals, true)
			delete(bridge.mimirs, "HALTSIGNING")
			sign.processTransaction(saved)
			stop = ""
		}
		if stop == "wrong ID" {
			c.Assert(client.broadcastTxs, Equals, 1)
			c.Assert(client.repairs, HasLen, 0)
			c.Assert(queue.List(), HasLen, 1)
			c.Assert(queue.Close(), IsNil)
			continue
		}
		if stop != "" {
			c.Assert(client.broadcastTxs, Equals, 1)
			c.Assert(client.repairs, DeepEquals, []string{"accepted/signed"})
		} else {
			c.Assert(client.broadcastTxs, Equals, 2, Commentf("%s", tc.name))
			c.Assert(client.repairs, HasLen, 0)
			if tc.next != nil {
				pending, readErr := queue.CacheRepairPending(item.TxOutItem.CacheHash())
				c.Assert(readErr, IsNil)
				c.Assert(pending, Equals, true)
				saved, err = queue.Get(item.Key())
				c.Assert(err, IsNil)
				c.Assert(saved.Checkpoint, DeepEquals, item.Checkpoint)
				c.Assert(saved.SignedTx, DeepEquals, item.SignedTx)
				client.submitErr = nil
				sign.processTransaction(saved)
				if errors.Is(tc.next, signercache.ErrSignerCacheUnavailable) {
					c.Assert(client.broadcastTxs, Equals, 2)
					c.Assert(client.repairs, HasLen, 1)
				} else {
					c.Assert(client.broadcastTxs, Equals, 3)
				}
			}
		}
		c.Assert(client.attempts, HasLen, 0)
		c.Assert(observer.observations.Load(), Equals, int32(1-len(client.repairs)))
		c.Assert(queue.List(), HasLen, 0)
		c.Assert(queue.Close(), IsNil)
	}
}
