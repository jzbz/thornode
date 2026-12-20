package signer

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

////////////////////////////////////////////////////////////////////////////////////////
// Init
////////////////////////////////////////////////////////////////////////////////////////

func init() {
	// add caller to logger for debugging
	log.Logger = log.With().Caller().Logger()
}

////////////////////////////////////////////////////////////////////////////////////////
// mockPipelineSigner
////////////////////////////////////////////////////////////////////////////////////////

type mockPipelineSigner struct {
	sync.Mutex
	stopped          bool
	storageListItems []TxOutStoreItem
	processed        []TxOutStoreItem

	// halted and haltReads are only touched from the SpawnSignings goroutine,
	// so they stay outside the mutex the tests hold to block completions.
	halted    map[common.Chain]bool
	haltReads map[common.Chain]int
	// haltUnknown makes the halt reading for a chain fail.
	haltUnknown map[common.Chain]bool

	// halt prune hooks: periodErr fails the period read, periodReads and
	// dropped count calls, onList runs inside storageList (to stage races).
	periodErr   error
	periodReads int
	dropped     []TxOutStoreItem
	onList      func()

	// versionUnknown makes the MIGRATE window gate unreadable.
	versionUnknown bool

	// refsImportResult is what importSavedSpentRefs reports; refsImports
	// counts calls (guarded by the mutex, since a routine makes them).
	refsImportResult bool
	refsImports      int
}

func (m *mockPipelineSigner) isStopped() bool {
	return m.stopped
}

func (m *mockPipelineSigner) signingHalted(chain common.Chain, _ int64) (bool, bool) {
	if m.haltReads == nil {
		m.haltReads = make(map[common.Chain]int)
	}
	m.haltReads[chain]++
	if m.haltUnknown[chain] {
		return false, false
	}
	return m.halted[chain], true
}

func (m *mockPipelineSigner) signingClockAt(int64) (signingClock, error) {
	m.periodReads++
	return signingClock{period: 300}, m.periodErr
}

func (m *mockPipelineSigner) migrateWindowState(int64) (bool, bool) {
	if m.versionUnknown {
		return false, false
	}
	return true, true
}

func (m *mockPipelineSigner) dropStaleHalted(item TxOutStoreItem, _ int64, _ signingClock, _, _ bool) {
	m.dropped = append(m.dropped, item)
}

func (m *mockPipelineSigner) importSavedSpentRefs(TxOutStoreItem) bool {
	m.Lock()
	defer m.Unlock()
	m.refsImports++
	return m.refsImportResult
}

func (m *mockPipelineSigner) storageList() []TxOutStoreItem {
	if m.onList != nil {
		m.onList()
	}
	return m.storageListItems
}

func (*mockPipelineSigner) canRepairCache(common.Chain) bool { return true }

func (m *mockPipelineSigner) processTransaction(item TxOutStoreItem) {
	m.Lock()
	defer m.Unlock()

	// set processed
	m.processed = append(m.processed, item)

	// remove from storage list
	for i, tx := range m.storageListItems {
		if tx.TxOutItem.Equals(item.TxOutItem) {
			m.storageListItems = append(m.storageListItems[:i], m.storageListItems[i+1:]...)
			break
		}
	}
}

// immediatePipelineSigner leaves its input immutable and reports completions
// through a channel, so signings can finish while SpawnSignings is still running.
type immediatePipelineSigner struct {
	items     []TxOutStoreItem
	completed chan TxOutStoreItem
}

func (m *immediatePipelineSigner) isStopped() bool { return false }

func (m *immediatePipelineSigner) storageList() []TxOutStoreItem { return m.items }

func (m *immediatePipelineSigner) signingHalted(common.Chain, int64) (bool, bool) {
	return false, true
}

func (m *immediatePipelineSigner) signingClockAt(int64) (signingClock, error) {
	return signingClock{period: 300}, nil
}

func (m *immediatePipelineSigner) importSavedSpentRefs(TxOutStoreItem) bool { return true }

func (m *immediatePipelineSigner) migrateWindowState(int64) (bool, bool) { return true, true }

func (m *immediatePipelineSigner) dropStaleHalted(TxOutStoreItem, int64, signingClock, bool, bool) {}

func (*immediatePipelineSigner) canRepairCache(common.Chain) bool { return true }

func (m *immediatePipelineSigner) processTransaction(item TxOutStoreItem) {
	m.completed <- item
}

////////////////////////////////////////////////////////////////////////////////////////
// Test Data
////////////////////////////////////////////////////////////////////////////////////////

var (
	vault1 = ttypes.GetRandomPubKey()
	vault2 = ttypes.GetRandomPubKey()

	tosis = []TxOutStoreItem{
		{
			TxOutItem: types.TxOutItem{
				Chain:       common.BTCChain,
				ToAddress:   ttypes.GetRandomBTCAddress(),
				VaultPubKey: vault1,
			},
		},
		{
			TxOutItem: types.TxOutItem{
				Chain:       common.BTCChain,
				ToAddress:   ttypes.GetRandomBTCAddress(),
				VaultPubKey: vault2,
			},
		},
		{ // same vault/chain as previous, should not happen concurrent
			TxOutItem: types.TxOutItem{
				Chain:       common.BTCChain,
				ToAddress:   ttypes.GetRandomBTCAddress(),
				VaultPubKey: vault2,
			},
		},
		{
			TxOutItem: types.TxOutItem{
				Chain:       common.ETHChain,
				ToAddress:   ttypes.GetRandomETHAddress(),
				VaultPubKey: vault1,
			},
		},
		{
			TxOutItem: types.TxOutItem{
				Chain:       common.ETHChain,
				ToAddress:   ttypes.GetRandomETHAddress(),
				VaultPubKey: vault2,
			},
		},
	}
)

////////////////////////////////////////////////////////////////////////////////////////
// PipelineSigner
////////////////////////////////////////////////////////////////////////////////////////

type PipelineSuite struct{}

var _ = Suite(&PipelineSuite{})

func (s *PipelineSuite) TestPipelineInit(c *C) {
	// valid
	for i := 1; i < 3; i++ {
		pipeline, err := newPipeline(int64(i))
		c.Assert(pipeline, NotNil)
		c.Assert(err, IsNil)
	}

	// invalid
	for i := -1; i < 1; i++ {
		pipeline, err := newPipeline(int64(i))
		c.Assert(pipeline, IsNil)
		c.Assert(err, NotNil)
	}
}

func (s *PipelineSuite) TestPipelineSequential(c *C) {
	pipeline, err := newPipeline(1)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn one signing
	mockSigner.Lock() // prevent signing completion
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 1)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// attempting another should be noop since semaphore is taken
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 1)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// release lock and first signing should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 4)
	c.Assert(len(mockSigner.processed), Equals, 1)
	c.Assert(mockSigner.processed[0].TxOutItem.Equals(tosis[0].TxOutItem), Equals, true)

	// complete remaining signings
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 0)
	c.Assert(len(mockSigner.processed), Equals, 5)
	c.Assert(mockSigner.processed[1].TxOutItem.Equals(tosis[1].TxOutItem), Equals, true)
	c.Assert(mockSigner.processed[2].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)
	c.Assert(mockSigner.processed[3].TxOutItem.Equals(tosis[3].TxOutItem), Equals, true)
}

func (s *PipelineSuite) TestPipelineSequentialStop(c *C) {
	pipeline, err := newPipeline(1)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn one signing
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)

	// stop the signer
	mockSigner.stopped = true

	// release lock and first signing should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 4)
	c.Assert(len(mockSigner.processed), Equals, 1)

	// no more signings should be spawned
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 4)
	c.Assert(len(mockSigner.processed), Equals, 1)
}

func (s *PipelineSuite) TestPipelineConcurrent(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn signings - only 4/5 of test data should be concurrent
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 4)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// release lock and all signings should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 1)
	c.Assert(len(mockSigner.processed), Equals, 4)

	// the remaining signing should be the 3rd item
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)

	// complete remaining signings
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.processed), Equals, 5)
	c.Assert(len(mockSigner.storageListItems), Equals, 0)
}

func (s *PipelineSuite) TestPipelineConcurrentLockCreation(c *C) {
	var items []TxOutStoreItem
	for i := 0; i < 16; i++ {
		vault := ttypes.GetRandomPubKey()
		for _, chain := range []common.Chain{common.BTCChain, common.ETHChain} {
			items = append(items, TxOutStoreItem{
				Index: int64(len(items)),
				TxOutItem: types.TxOutItem{
					VaultPubKey: vault,
					Chain:       chain,
				},
			})
		}
	}
	pipeline, err := newPipeline(int64(len(items)))
	c.Assert(err, IsNil)
	mockSigner := &immediatePipelineSigner{
		items:     items,
		completed: make(chan TxOutStoreItem, len(items)),
	}

	// Workers must be free to release their locks while the loop adds other
	// vault/chain entries. A shared mock mutex would hide the map access race.
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()

	c.Assert(len(mockSigner.completed), Equals, len(items))
	completed := make(map[vaultChain]int)
	for range items {
		item := <-mockSigner.completed
		completed[vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}]++
	}
	for _, item := range items {
		vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}
		c.Assert(completed[vc], Equals, 1)
		c.Assert(len(pipeline.vaultChainLock[vc]), Equals, 0)
	}
	for _, sem := range pipeline.vaultStatusConcurrency {
		c.Assert(len(sem), Equals, 0)
	}
}

func (s *PipelineSuite) TestPipelineConcurrentStop(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn signings - only 4/5 of test data should be concurrent
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 4)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// stop the signer
	mockSigner.stopped = true

	// release lock and all signings should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 1)
	c.Assert(len(mockSigner.processed), Equals, 4)

	// no more signings should be spawned
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 1)
	c.Assert(len(mockSigner.processed), Equals, 4)

	// the remaining signing should be the 3rd item
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)
}

func (s *PipelineSuite) TestPipelineConcurrentLimited(c *C) {
	pipeline, err := newPipeline(2)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn signings - 4/5 test data should be concurrent, but semaphore limits to 2
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 2)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// release lock and all signings should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 3)
	c.Assert(len(mockSigner.processed), Equals, 2)

	// the remaining signing should be the last 3 items
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)
	c.Assert(mockSigner.storageListItems[1].TxOutItem.Equals(tosis[3].TxOutItem), Equals, true)
	c.Assert(mockSigner.storageListItems[2].TxOutItem.Equals(tosis[4].TxOutItem), Equals, true)

	// complete 2 more signings
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.processed), Equals, 4)
	c.Assert(len(mockSigner.storageListItems), Equals, 1)

	// the remaining signing should be the last item
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[4].TxOutItem), Equals, true)

	// finish
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.processed), Equals, 5)
	c.Assert(len(mockSigner.storageListItems), Equals, 0)
}

func (s *PipelineSuite) TestPipelineConcurrentLimitedStop(c *C) {
	pipeline, err := newPipeline(2)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
	}

	// spawn signings - 4/5 test data should be concurrent, but semaphore limits to 2
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 2)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// stop the signer
	mockSigner.stopped = true

	// release lock and all signings should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 3)
	c.Assert(len(mockSigner.processed), Equals, 2)

	// the remaining signing should be the last 3 items
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)
	c.Assert(mockSigner.storageListItems[1].TxOutItem.Equals(tosis[3].TxOutItem), Equals, true)
	c.Assert(mockSigner.storageListItems[2].TxOutItem.Equals(tosis[4].TxOutItem), Equals, true)

	// no more signings should be spawned
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 3)
	c.Assert(len(mockSigner.processed), Equals, 2)
}

func (s *PipelineSuite) TestPipelineRound7Retry(c *C) {
	s.testPipelineRetry(c, true, false)
}

func (s *PipelineSuite) TestPipelineBroadcastRetry(c *C) {
	s.testPipelineRetry(c, false, true)
}

func (s *PipelineSuite) testPipelineRetry(c *C, round7, broadcast bool) {
	pipeline, err := newPipeline(1)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// use a copy of the test data so we can modify it
	retryTosis := append([]TxOutStoreItem{}, tosis...)

	// multiple items in retry for one vault/chain should be skipped
	if round7 {
		retryTosis[1].Round7Retry = true
		retryTosis[2].Round7Retry = true
	}
	if broadcast {
		retryTosis[1].SignedTx = []byte("broadcast")
		retryTosis[2].SignedTx = []byte("broadcast")
	}

	// mocks
	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, retryTosis...),
	}

	// spawn signings - the first item should process since retry items are skipped
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 1)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// release lock and signing should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 4)
	c.Assert(len(mockSigner.processed), Equals, 1)

	// the first item should have been the first one processed
	c.Assert(mockSigner.processed[0].TxOutItem.Equals(retryTosis[0].TxOutItem), Equals, true)

	// this time only 1 item for vault/chain should be in retry so it should process first
	if round7 {
		retryTosis[1].Round7Retry = false
	}
	if broadcast {
		retryTosis[1].SignedTx = nil
	}
	mockSigner = &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, retryTosis...),
	}

	// spawn signings - only the retry item should be started
	mockSigner.Lock()
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 1)
	c.Assert(len(mockSigner.storageListItems), Equals, 5)
	c.Assert(len(mockSigner.processed), Equals, 0)

	// release lock and signing should complete
	mockSigner.Unlock()
	pipeline.Wait()
	c.Assert(len(pipeline.vaultStatusConcurrency[ttypes.VaultStatus_ActiveVault]), Equals, 0)
	c.Assert(len(mockSigner.storageListItems), Equals, 4)
	c.Assert(len(mockSigner.processed), Equals, 1)

	// the retry item should have been the first one processed
	c.Assert(mockSigner.processed[0].TxOutItem.Equals(retryTosis[2].TxOutItem), Equals, true)
}

func (s *PipelineSuite) TestPipelineGetVaultError(c *C) {
	pipeline, err := newPipeline(2)
	c.Assert(pipeline, NotNil)
	c.Assert(err, IsNil)

	// Use a bridge that always returns error on GetVault
	bridge := &vaultErrBridge{}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis[0:1]...),
	}

	// SpawnSignings should handle GetVault error gracefully (logs and returns)
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()

	// No items should be processed since GetVault failed
	c.Assert(len(mockSigner.processed), Equals, 0)
}

// vaultErrBridge is a mock bridge that always returns an error on GetVault
type vaultErrBridge struct {
	fakeBridge
}

func (b *vaultErrBridge) GetVault(pubkey string) (ttypes.Vault, error) {
	return ttypes.Vault{}, fmt.Errorf("vault not found")
}

// A signing halt keeps the chain's items in storage, in order, without spawning
// them; the other chains keep signing, and the halted items resume first when
// the halt lifts.
func (s *PipelineSuite) TestPipelineRetainsHaltedChain(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: append([]TxOutStoreItem{}, tosis...),
		halted:           map[common.Chain]bool{common.BTCChain: true},
	}

	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(mockSigner.processed, HasLen, 2)
	for _, item := range mockSigner.processed {
		c.Assert(item.TxOutItem.Chain.Equals(common.ETHChain), Equals, true)
	}
	c.Assert(mockSigner.storageListItems, HasLen, 3)
	for i, item := range mockSigner.storageListItems {
		c.Assert(item.TxOutItem.Equals(tosis[i].TxOutItem), Equals, true)
	}
	// one halt read per chain per pass, however many lanes it has
	c.Assert(mockSigner.haltReads[common.BTCChain], Equals, 1)
	c.Assert(mockSigner.haltReads[common.ETHChain], Equals, 1)
	c.Assert(pipeline.haltedChains[common.BTCChain], Equals, true)

	// further passes during the halt change nothing
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(mockSigner.processed, HasLen, 2)
	c.Assert(mockSigner.storageListItems, HasLen, 3)

	// the halt lifts: the retained items sign, oldest first per vault/chain
	mockSigner.halted = nil
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(mockSigner.processed, HasLen, 4)
	c.Assert(mockSigner.processed[2].TxOutItem.Chain.Equals(common.BTCChain), Equals, true)
	c.Assert(mockSigner.processed[3].TxOutItem.Chain.Equals(common.BTCChain), Equals, true)
	c.Assert(mockSigner.storageListItems, HasLen, 1)
	c.Assert(mockSigner.storageListItems[0].TxOutItem.Equals(tosis[2].TxOutItem), Equals, true)
	c.Assert(pipeline.haltedChains[common.BTCChain], Equals, false)
}

// Halted lanes sort first (they are the oldest items), but must not take the
// vault status capacity that unhalted lanes need.
func (s *PipelineSuite) TestPipelineHaltedLanesDoNotTakeCapacity(c *C) {
	pipeline, err := newPipeline(2)
	c.Assert(err, IsNil)

	var items []TxOutStoreItem
	for i := 0; i < 4; i++ {
		items = append(items, TxOutStoreItem{
			TxOutItem: types.TxOutItem{
				Chain:       common.BTCChain,
				ToAddress:   ttypes.GetRandomBTCAddress(),
				VaultPubKey: ttypes.GetRandomPubKey(),
			},
			Height: int64(10 + i),
		})
	}
	eth := TxOutStoreItem{
		TxOutItem: types.TxOutItem{
			Chain:       common.ETHChain,
			ToAddress:   ttypes.GetRandomETHAddress(),
			VaultPubKey: vault1,
		},
		Height: 100,
	}
	items = append(items, eth)

	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: items,
		halted:           map[common.Chain]bool{common.BTCChain: true},
	}
	pipeline.SpawnSignings(mockSigner, bridge)
	pipeline.Wait()
	c.Assert(mockSigner.processed, HasLen, 1)
	c.Assert(mockSigner.processed[0].TxOutItem.Equals(eth.TxOutItem), Equals, true)
	c.Assert(mockSigner.storageListItems, HasLen, 4)
}

// A locked vault/chain is skipped before its chain's halt is read.
func (s *PipelineSuite) TestPipelineLockedLaneSkipsHaltRead(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	bridge := fakeBridge{nil}
	mockSigner := &mockPipelineSigner{
		storageListItems: []TxOutStoreItem{tosis[0]},
	}
	mockSigner.Lock() // hold the first signing
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(mockSigner.haltReads[common.BTCChain], Equals, 1)
	pipeline.SpawnSignings(mockSigner, bridge)
	c.Assert(mockSigner.haltReads[common.BTCChain], Equals, 1)
	mockSigner.Unlock()
	pipeline.Wait()
}

func haltPruneItems(chain common.Chain, n int) []TxOutStoreItem {
	var items []TxOutStoreItem
	for i := 0; i < n; i++ {
		items = append(items, TxOutStoreItem{
			TxOutItem: types.TxOutItem{
				Chain:       chain,
				ToAddress:   ttypes.GetRandomBTCAddress(),
				VaultPubKey: ttypes.GetRandomPubKey(),
			},
			Height: int64(10 + i),
		})
	}
	return items
}

// A lane whose routine releases its lock while storage is being read was busy
// when the pass began, so its item (possibly a stale copy of a record the
// routine just updated) is left for the next pass, not pruned.
func (s *PipelineSuite) TestPipelineHaltPruneSkipsLaneReleasedDuringList(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	item := haltPruneItems(common.BTCChain, 1)[0]
	vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}
	lock := make(chan struct{}, 1)
	lock <- struct{}{}
	pipeline.vaultChainLock[vc] = lock

	mockSigner := &mockPipelineSigner{
		storageListItems: []TxOutStoreItem{item},
		halted:           map[common.Chain]bool{common.BTCChain: true},
		onList:           func() { <-lock },
	}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.dropped, HasLen, 0)

	// the next pass sees the lane free and prunes it
	mockSigner.onList = nil
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.dropped, HasLen, 1)
}

// The halt prune reads SigningTransactionPeriod once per pass, and skips the
// pass's pruning when that read fails rather than retrying it per item.
func (s *PipelineSuite) TestPipelineHaltPruneReadsPeriodOnce(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	mockSigner := &mockPipelineSigner{
		storageListItems: haltPruneItems(common.BTCChain, 3),
		halted:           map[common.Chain]bool{common.BTCChain: true},
	}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.periodReads, Equals, 1)
	c.Assert(mockSigner.dropped, HasLen, 3)

	mockSigner.periodReads = 0
	mockSigner.dropped = nil
	mockSigner.periodErr = errors.New("constants unavailable")
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.periodReads, Equals, 1)
	c.Assert(mockSigner.dropped, HasLen, 0)
	c.Assert(mockSigner.processed, HasLen, 0)
}

// The prune's unknown-version state is kept while a halt has items to prune
// and reset on a pass with none, so an outage that outlives its halt, or its
// last item, does not carry over to the next one.
func (s *PipelineSuite) TestPipelinePruneVersionStateResetsWithHalt(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	mockSigner := &mockPipelineSigner{
		storageListItems: haltPruneItems(common.BTCChain, 2),
		halted:           map[common.Chain]bool{common.BTCChain: true},
		versionUnknown:   true,
	}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.pruneVersionUnknown, Equals, true)
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.pruneVersionUnknown, Equals, true)

	// the halt ends while the version is still unreadable
	mockSigner.halted = map[common.Chain]bool{common.BTCChain: false}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains, HasLen, 0)
	c.Assert(pipeline.pruneVersionUnknown, Equals, false)

	// the halt's last item is pruned while the version is unreadable: the next
	// pass has nothing to prune, and the state resets though the halt is on
	mockSigner.halted = map[common.Chain]bool{common.BTCChain: true}
	mockSigner.storageListItems = haltPruneItems(common.BTCChain, 1)
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.pruneVersionUnknown, Equals, true)
	mockSigner.storageListItems = nil
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains[common.BTCChain], Equals, true)
	c.Assert(pipeline.pruneVersionUnknown, Equals, false)
}

// A chain whose queue empties during a halt (its last item pruned, or drained)
// is still read on later passes, so the resume is logged and its per-halt
// state cleared, and the next halt is logged as a new one.
func (s *PipelineSuite) TestPipelineHaltEndsAfterQueueEmpties(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	mockSigner := &mockPipelineSigner{
		storageListItems: haltPruneItems(common.XMRChain, 1),
		halted:           map[common.Chain]bool{common.XMRChain: true},
	}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains[common.XMRChain], Equals, true)
	pipeline.haltRefsImported[common.XMRChain] = map[string]struct{}{"item": {}}

	// the queue empties while the halt holds: the chain is still read
	mockSigner.storageListItems = nil
	mockSigner.haltReads = nil
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.haltReads[common.XMRChain], Equals, 1)
	c.Assert(pipeline.haltedChains[common.XMRChain], Equals, true)

	// the halt lifts with nothing queued: the resume clears the per-halt state
	mockSigner.halted = nil
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains, HasLen, 0)
	c.Assert(pipeline.haltRefsImported, HasLen, 0)

	// with no halt logged, an empty queue reads no chain
	mockSigner.haltReads = nil
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(mockSigner.haltReads, HasLen, 0)

	// the next halt is a new transition
	mockSigner.storageListItems = haltPruneItems(common.XMRChain, 1)
	mockSigner.halted = map[common.Chain]bool{common.XMRChain: true}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains[common.XMRChain], Equals, true)
}

// A failed halt reading neither logs a resume nor forgets the halt.
func (s *PipelineSuite) TestPipelineFailedHaltReadKeepsLoggedState(c *C) {
	pipeline, err := newPipeline(10)
	c.Assert(err, IsNil)

	mockSigner := &mockPipelineSigner{
		storageListItems: haltPruneItems(common.BTCChain, 1),
		halted:           map[common.Chain]bool{common.BTCChain: true},
	}
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	pipeline.Wait()
	c.Assert(pipeline.haltedChains[common.BTCChain], Equals, true)

	mockSigner.haltUnknown = map[common.Chain]bool{common.BTCChain: true}
	mockSigner.Lock() // the unknown reading lets the item through to signing
	pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
	c.Assert(pipeline.haltedChains[common.BTCChain], Equals, true)
	mockSigner.Unlock()
	pipeline.Wait()
}

// A retained XMR item with saved spent output refs runs the import alone
// while signing is halted: once per halt when it is durable, every pass until
// then, and never the signing path.
func (s *PipelineSuite) TestPipelineHaltImportsSavedSpentRefs(c *C) {
	for _, durable := range []bool{true, false} {
		pipeline, err := newPipeline(10)
		c.Assert(err, IsNil)

		item := haltPruneItems(common.XMRChain, 1)[0]
		item.SignedTx = []byte("signed")
		item.Observation = &types.TxInItem{
			SpentOutputRefs: []*common.OutputRef{{TxHash: strings.Repeat("a", 64), OutputIndex: 0}},
		}
		plain := haltPruneItems(common.XMRChain, 1)[0]
		plain.Height = 50

		mockSigner := &mockPipelineSigner{
			storageListItems: []TxOutStoreItem{item, plain},
			halted:           map[common.Chain]bool{common.XMRChain: true},
			refsImportResult: durable,
		}
		comment := Commentf("durable %v", durable)
		for i := 0; i < 2; i++ {
			pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
			pipeline.Wait()
		}
		want := 2
		if durable {
			want = 1
		}
		c.Assert(mockSigner.refsImports, Equals, want, comment)
		c.Assert(mockSigner.processed, HasLen, 0, comment)
		c.Assert(mockSigner.storageListItems, HasLen, 2, comment)

		// the halt lifts: the items sign, and the next halt imports again
		mockSigner.halted = nil
		pipeline.SpawnSignings(mockSigner, fakeBridge{nil})
		pipeline.Wait()
		c.Assert(mockSigner.processed, HasLen, 2, comment)
		c.Assert(pipeline.haltRefsImported[common.XMRChain], HasLen, 0, comment)
	}
}

func (s *PipelineSuite) TestDisabledChainCacheRepairDoesNotStarveOtherChains(c *C) {
	for _, concurrency := range []int64{1, 2, 3} {
		p, err := newPipeline(concurrency)
		c.Assert(err, IsNil)
		queue, err := NewSignerStore("", config.LevelDBOptions{}, "")
		c.Assert(err, IsNil)
		older := NewTxOutStoreItem(10, types.TxOutItem{Chain: common.XRPChain, VaultPubKey: vault1, Memo: "older"}, 0)
		newer := NewTxOutStoreItem(11, types.TxOutItem{Chain: common.TRONChain, VaultPubKey: vault2, Memo: "newer"}, 0)
		older.PendingTxID, older.SignedTx = "older", []byte("signed")
		newer.PendingTxID, newer.SignedTx = "newer", []byte("signed")
		c.Assert(queue.Set(older), IsNil)
		c.Assert(queue.Set(newer), IsNil)

		// Only TRON is loaded. Each of these concurrency settings has one repair slot.
		tron := &acceptedCacheClient{chain: common.TRONChain}
		// The pipeline reads signing halts through the signer's bridge.
		sign := &Signer{
			storage: queue, logger: log.Logger, thorchainBridge: &vaultErrBridge{},
			chains: map[common.Chain]chainclients.ChainClient{common.TRONChain: tron},
		}
		p.SpawnSignings(sign, &vaultErrBridge{})
		p.Wait()
		c.Assert(tron.repairs, DeepEquals, []string{"newer/signed"}, Commentf("concurrency %d", concurrency))
		remaining := queue.List()
		c.Assert(remaining, HasLen, 1)
		c.Assert(remaining[0].PendingTxID, Equals, older.PendingTxID)
		pending, err := queue.CacheRepairPending(older.TxOutItem.CacheHash())
		c.Assert(err, IsNil)
		c.Assert(pending, Equals, true)

		// Re-enabling XRP should drain the original repair without rebroadcasting.
		xrp := &acceptedCacheClient{chain: common.XRPChain}
		sign.chains[common.XRPChain] = xrp
		p.SpawnSignings(sign, &vaultErrBridge{})
		p.Wait()
		c.Assert(xrp.repairs, DeepEquals, []string{"older/signed"})
		c.Assert(xrp.broadcastTxs+tron.broadcastTxs, Equals, 0)
		c.Assert(queue.List(), HasLen, 0)
		c.Assert(queue.Close(), IsNil)
	}
}

func (s *PipelineSuite) TestPipelinePrioritizesCacheRepairAcrossVaults(c *C) {
	for _, chain := range []common.Chain{common.XRPChain, common.TRONChain} {
		repair := NewTxOutStoreItem(10, types.TxOutItem{VaultPubKey: vault1, Chain: chain, Memo: "payment"}, 0)
		repair.SignedTx, repair.PendingTxID = []byte("signed"), "accepted"
		competing := NewTxOutStoreItem(9, repair.TxOutItem, 0)
		competing.TxOutItem.VaultPubKey = vault2
		c.Assert(competing.TxOutItem.CacheHash(), Equals, repair.TxOutItem.CacheHash())
		unrelated := NewTxOutStoreItem(11, types.TxOutItem{VaultPubKey: vault2, Chain: chain, Memo: "other"}, 0)
		pinned := NewTxOutStoreItem(8, types.TxOutItem{VaultPubKey: vault1, Chain: chain, Memo: "pinned"}, 0)
		pinned.Round7Retry = true
		p, err := newPipeline(2)
		c.Assert(err, IsNil)
		mock := &immediatePipelineSigner{
			items:     []TxOutStoreItem{pinned, competing, repair, unrelated},
			completed: make(chan TxOutStoreItem, 4),
		}
		p.SpawnSignings(mock, fakeBridge{nil})
		p.Wait()
		close(mock.completed)
		got := make(map[string]int)
		for item := range mock.completed {
			got[item.Key()]++
		}
		c.Assert(got, DeepEquals, map[string]int{repair.Key(): 1, unrelated.Key(): 1})
		mock.items = []TxOutStoreItem{repair}
		mock.completed = make(chan TxOutStoreItem, 1)
		p.SpawnSignings(mock, &vaultErrBridge{})
		p.Wait()
		c.Assert(len(mock.completed), Equals, 1)
		c.Assert((<-mock.completed).PendingTxID, Equals, repair.PendingTxID)
	}
}

func (s *PipelineSuite) TestFailingRepairYieldsToOtherRepairsAndRefunds(c *C) {
	for _, concurrency := range []int64{1, 2, 3, 4} {
		p, err := newPipeline(concurrency)
		c.Assert(err, IsNil)
		first := NewTxOutStoreItem(10, types.TxOutItem{VaultPubKey: vault1, Chain: common.XRPChain, Memo: "first"}, 0)
		second := NewTxOutStoreItem(11, types.TxOutItem{VaultPubKey: vault2, Chain: common.TRONChain, Memo: "second"}, 0)
		first.PendingTxID, second.PendingTxID = "xrp", "tron"
		refund := NewTxOutStoreItem(12, types.TxOutItem{VaultPubKey: vault2, Chain: common.BTCChain, Memo: "refund"}, 0)
		competing := NewTxOutStoreItem(13, first.TxOutItem, 0)
		competing.TxOutItem.VaultPubKey = vault2
		// All items stay on disk, as if every worker failed. Even a single
		// shared slot must reach each eligible item within four passes.
		mock := &immediatePipelineSigner{
			items:     []TxOutStoreItem{first, second, refund, competing},
			completed: make(chan TxOutStoreItem, 4),
		}
		bridge := &mockSignBridge{vault: ttypes.Vault{Status: ttypes.VaultStatus_InactiveVault}}
		got := make(map[string]bool)
		for range 4 {
			p.SpawnSignings(mock, bridge)
			p.Wait()
			c.Assert(len(mock.completed), Equals, max(1, int(concurrency/2)))
			for len(mock.completed) > 0 {
				item := <-mock.completed
				got[item.Key()] = true
			}
		}
		c.Assert(got, DeepEquals, map[string]bool{first.Key(): true, second.Key(): true, refund.Key(): true}, Commentf("concurrency %d", concurrency))
	}
}
