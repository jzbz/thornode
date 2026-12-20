package solana

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/blocktime"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/constants"
)

// pauseLookupBridge serves the lookups behind blockscanner.IsChainPaused at
// THORChain height 100.
type pauseLookupBridge struct {
	networkFeeBridge
	mu         sync.Mutex
	haltSOL    int64
	nodePause  int64
	fail       bool
	failHeight bool
	attempts   int
}

func (b *pauseLookupBridge) set(haltSOL int64, fail bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.haltSOL, b.fail = haltSOL, fail
}

// pauseWithoutHeight sets a node pause while only the height read fails.
func (b *pauseLookupBridge) pauseWithoutHeight(nodePause int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nodePause, b.failHeight = nodePause, true
}

func (b *pauseLookupBridge) checks() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attempts
}

func (b *pauseLookupBridge) GetBlockHeight() (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.attempts++
	if b.fail || b.failHeight {
		return 0, errors.New("THORNode unavailable")
	}
	return 100, nil
}

func (b *pauseLookupBridge) GetMimir(key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail {
		return 0, errors.New("THORNode unavailable")
	}
	switch key {
	case "HaltSOLChain":
		return b.haltSOL, nil
	case "NodePauseChainGlobal":
		return b.nodePause, nil
	}
	return -1, nil
}

type pauseLookupStorage struct{ networkFeeStorage }

func (*pauseLookupStorage) GetScanPos() (uint64, error) { return 0, nil }

// newPauseLookupScanner returns a scanner and the count of its completed scans.
func newPauseLookupScanner(t *testing.T, bridge *pauseLookupBridge) (*SOLScanner, *atomic.Int64) {
	t.Helper()
	defaultBlockTime := constants.ThorchainBlockTime
	constants.ThorchainBlockTime = time.Millisecond
	blocktime.Set(1)
	t.Cleanup(func() {
		constants.ThorchainBlockTime = defaultBlockTime
		blocktime.Set(defaultBlockTime.Milliseconds())
	})
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 5000})
	scanner.bridge = bridge
	scanner.db = &pauseLookupStorage{}
	scanner.healthy = &atomic.Bool{}
	scanner.stopChan = make(chan struct{})
	scans := &atomic.Int64{}
	scanner.setReporterDispatcher(networkFeeDispatcher(func(common.Chain, int64) { scans.Add(1) }))
	return scanner, scans
}

func TestSOLScannerKeepsPauseStateWhenLookupFails(t *testing.T) {
	bridge := &pauseLookupBridge{}
	scanner, scans := newPauseLookupScanner(t, bridge)
	// scan runs one pass that is due a pause check and has slots to read, and
	// reports whether the pass read them.
	scan := func() bool {
		scanner.lastMimirCheck = time.Time{}
		scanner.lastHeight = 0
		before := scans.Load()
		scanner.scan()
		return scans.Load() > before
	}

	bridge.set(100, false)
	require.False(t, scan(), "a halted chain must not scan")
	bridge.set(100, true)
	require.False(t, scan(), "a failed lookup must not resume a halted chain")
	require.False(t, scanner.IsHealthy())
	bridge.set(0, false)
	require.True(t, scan(), "a lifted halt must resume the chain")
	bridge.set(0, true)
	require.True(t, scan(), "a failed lookup must not pause a running chain")
	require.True(t, scanner.IsHealthy())
	bridge.set(0, false)
	bridge.pauseWithoutHeight(99)
	require.True(t, scan(), "an expired node pause must not pause a running chain")
	bridge.pauseWithoutHeight(820)
	require.False(t, scan(), "a new node pause must pause the chain without a current height")
}

func TestSOLScannerWaitsForFirstPauseCheck(t *testing.T) {
	bridge := &pauseLookupBridge{fail: true}
	scanner, scans := newPauseLookupScanner(t, bridge)
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner.Start()
	}()
	defer func() {
		close(scanner.stopChan)
		<-done
	}()

	require.Eventually(t, func() bool { return bridge.checks() >= 3 }, 5*time.Second, time.Millisecond)
	require.Zero(t, scans.Load(), "the chain must not scan before a pause check succeeds")
	bridge.set(0, false)
	require.Eventually(t, func() bool { return scans.Load() > 0 }, 5*time.Second, time.Millisecond)
}
