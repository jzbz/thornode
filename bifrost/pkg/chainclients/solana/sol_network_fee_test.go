package solana

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/solana/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

type networkFeeDispatcher func(chain common.Chain, height int64)

func (d networkFeeDispatcher) Process(chain common.Chain, height int64) { d(chain, height) }

type networkFeeBridge struct {
	thorclient.ThorchainBridge
	err            error
	called         chan struct{}
	agreed         uint64 // 0 keeps the default agreed fee of 5000
	lastObservedIn int64  // 0 never matches a boundary
	lastErr        error
}

func (b *networkFeeBridge) GetNetworkFee(common.Chain) (uint64, uint64, error) {
	if b.called != nil {
		close(b.called)
	}
	if b.agreed != 0 {
		return 1, b.agreed, b.err
	}
	return 1, 5000, b.err
}

func (b *networkFeeBridge) GetLastObservedInHeight(common.Chain) (int64, error) {
	return b.lastObservedIn, b.lastErr
}

type networkFeePubKeys struct{ pubkeymanager.PubKeyValidator }

func (*networkFeePubKeys) GetAlgoPubKeys(common.SigningAlgo, bool) common.PubKeys {
	return nil
}

type networkFeeStorage struct {
	blockscanner.ScannerStorageSolana
}

func (*networkFeeStorage) SetScanPos(uint64) error { return nil }

type networkFeeRPC struct {
	mu          sync.Mutex
	tip         uint64
	rate        uint64
	fail        bool
	blocks      []uint64
	blockFees   map[uint64][]uint64
	blockErrors map[uint64]bool
	floor       uint64
	floorError  bool
	// listingFloor simulates a getBlocks backend that has pruned below this slot
	// while getFirstAvailableBlock is answered by another backend (floor).
	listingFloor uint64
	// noWitness drops the block the chain otherwise holds at the bottom of each
	// listing, below the fee window.
	noWitness bool
	// noTopWitness drops the block the chain otherwise holds just above each
	// boundary, inside the listing.
	noTopWitness bool
	// archiveHead simulates a listing served from an archive whose newest block
	// is this slot: blocks above it are omitted. Zero means no archive.
	archiveHead uint64
	// windows records the fee window [boundary-10, boundary] of each listing;
	// requests records the raw getBlocks range.
	windows  [][2]uint64
	requests [][2]uint64
	// emptyWindows lists boundaries whose window holds no blocks.
	emptyWindows map[uint64]bool
	// root simulates a load-balanced getBlocks backend whose finalized root lags
	// getSlot; zero means the listing backend is caught up.
	root            uint64
	minContextSlots []uint64
}

func newNetworkFeeScanner(t *testing.T, fixture *networkFeeRPC) *SOLScanner {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		switch request.Method {
		case "getSlot":
			response["result"] = fixture.tip
		case "getFirstAvailableBlock":
			if fixture.floorError {
				response["error"] = map[string]any{"code": -32000, "message": "retention check unavailable"}
			} else {
				response["result"] = fixture.floor
			}
		case "getBlocks":
			var first, last uint64
			if len(request.Params) < 2 || json.Unmarshal(request.Params[0], &first) != nil || json.Unmarshal(request.Params[1], &last) != nil {
				http.Error(w, "invalid slot range", http.StatusBadRequest)
				return
			}
			var config struct {
				MinContextSlot *uint64 `json:"minContextSlot"`
			}
			if len(request.Params) > 2 && json.Unmarshal(request.Params[2], &config) != nil {
				http.Error(w, "invalid getBlocks config", http.StatusBadRequest)
				return
			}
			if config.MinContextSlot != nil {
				fixture.minContextSlots = append(fixture.minContextSlots, *config.MinContextSlot)
			}
			// The scanner asks for [boundary-60, min(tip, boundary+50)]; with the
			// fixture's 50-slot interval the boundary follows from the start.
			boundary := (first + 10 + solFeeListingWitnessSlots) / 50 * 50
			fixture.requests = append(fixture.requests, [2]uint64{first, last})
			fixture.windows = append(fixture.windows, [2]uint64{boundary - 10, boundary})
			// A configured listing describes the window it overlaps, and is
			// returned as is so that out-of-range entries reach the scanner.
			// Other windows hold one block, at their boundary. The chain also
			// holds a block at the start of every requested range and one just
			// above the boundary, outside the fee window, unless noWitness or
			// noTopWitness is set.
			listed := []uint64{boundary}
			if fixture.blocks != nil {
				overlaps := len(fixture.blocks) == 0
				for _, b := range fixture.blocks {
					overlaps = overlaps || (b >= boundary-10 && b <= boundary)
				}
				if overlaps {
					listed = slices.Clone(fixture.blocks)
				}
			}
			if fixture.emptyWindows[boundary] {
				listed = []uint64{}
			}
			if !fixture.noWitness && !slices.Contains(listed, first) {
				listed = append([]uint64{first}, listed...)
			}
			if !fixture.noTopWitness && last > boundary && !slices.Contains(listed, boundary+1) {
				listed = append(listed, boundary+1)
			}
			if fixture.archiveHead > 0 {
				// An archive-served listing stops at the archive's newest block.
				archived := make([]uint64, 0, len(listed))
				for _, b := range listed {
					if b <= fixture.archiveHead {
						archived = append(archived, b)
					}
				}
				listed = archived
			}
			for _, floor := range []uint64{fixture.floor, fixture.listingFloor} {
				if floor == 0 {
					continue
				}
				// getBlocks silently omits blocks below the retention floor.
				retained := make([]uint64, 0, len(listed))
				for _, b := range listed {
					if b >= floor {
						retained = append(retained, b)
					}
				}
				listed = retained
			}
			switch {
			case fixture.fail:
				response["error"] = map[string]any{"code": -32000, "message": "temporary sampling failure"}
			case fixture.root != 0 && config.MinContextSlot != nil && *config.MinContextSlot > fixture.root:
				response["error"] = map[string]any{"code": -32016, "message": "Minimum context slot has not been reached"}
			case fixture.root != 0:
				// Agave clamps a finalized listing to the serving backend's root
				// without reporting that the requested range was truncated.
				clamped := make([]uint64, 0, len(listed))
				for _, b := range listed {
					if b <= min(last, fixture.root) {
						clamped = append(clamped, b)
					}
				}
				response["result"] = clamped
			default:
				response["result"] = listed
			}
		case "getBlock":
			var slot uint64
			if len(request.Params) == 0 || json.Unmarshal(request.Params[0], &slot) != nil {
				http.Error(w, "invalid block slot", http.StatusBadRequest)
				return
			}
			var blockCfg struct {
				TransactionDetails string `json:"transactionDetails"`
			}
			if len(request.Params) < 2 || json.Unmarshal(request.Params[1], &blockCfg) != nil || blockCfg.TransactionDetails != "accounts" {
				http.Error(w, "fee sampling must request transactionDetails accounts", http.StatusBadRequest)
				return
			}
			if fixture.blockErrors[slot] {
				response["error"] = map[string]any{"code": -32000, "message": "temporary block failure"}
				break
			}
			if slot < fixture.floor {
				response["error"] = map[string]any{"code": -32001, "message": "Block cleaned up, does not exist on node"}
				break
			}
			fees := []uint64{fixture.rate, fixture.rate, fixture.rate, fixture.rate}
			if configured, ok := fixture.blockFees[slot]; ok {
				fees = configured
			}
			transactions := make([]any, len(fees))
			for i := range transactions {
				transactions[i] = map[string]any{
					"transaction": map[string]any{"signatures": []string{"sig"}, "message": map[string]any{}},
					"meta":        map[string]any{"fee": fees[i], "err": nil},
				}
			}
			response["result"] = map[string]any{"transactions": transactions}
		default:
			http.Error(w, "unexpected RPC method "+request.Method, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode RPC response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	cfg := getConfigForTest(server.URL)
	cfg.GasCacheBlocks = 3
	cfg.GasPriceResolution = 100
	cfg.Solana.FeeUpdateInterval = 50
	cfg.Solana.FeeSampleSlots = 10
	scanner := &SOLScanner{
		cfg: cfg, logger: zerolog.Nop(), solRpc: rpc.NewSolRPC(server.URL, testRPCTimeout),
		bridge: &networkFeeBridge{}, pubKeyMgr: &networkFeePubKeys{},
		lastMimirCheck: time.Now(), lastHeight: fixture.tip, netFeeTip: fixture.tip,
		netFeeSlotMultiple: 2, globalNetworkFeeQueue: make(chan common.NetworkFee, 10),
	}
	return scanner
}

func TestSOLNetworkFeeIndependentOfPreviousSamples(t *testing.T) {
	chain := map[uint64][]uint64{
		50: {5000, 5000, 5000}, 100: {9000, 9000, 9000}, 150: {6000, 6000, 6000}, 200: {7000, 7000, 7000},
	}
	for name, scanned := range map[string][]uint64{
		"cold_start": nil, "every_boundary": {50, 100, 150}, "missed_a_boundary": {50, 150},
	} {
		t.Run(name, func(t *testing.T) {
			scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, blockFees: chain})
			for _, slot := range scanned {
				require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(slot))
			}
			for len(scanner.globalNetworkFeeQueue) > 0 {
				<-scanner.globalNetworkFeeQueue
			}
			require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
			require.Len(t, scanner.globalNetworkFeeQueue, 1)
			fee := <-scanner.globalNetworkFeeQueue
			require.Equal(t, int64(200), fee.Height)
			// Median of 5000, 6000, 7000 and 9000.
			require.Equal(t, uint64(6500), fee.TransactionRate, "same slot must not depend on earlier scans")
		})
	}
}

func warmNetworkFeeSamples(t *testing.T, scanner *SOLScanner) {
	t.Helper()
	for _, slot := range []uint64{50, 100, 150} {
		require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(slot))
	}
	for len(scanner.globalNetworkFeeQueue) > 0 {
		<-scanner.globalNetworkFeeQueue
	}
}

func TestSOLNetworkFeeSamplingFailureDoesNotPublishCache(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 9000}
	scanner := newNetworkFeeScanner(t, fixture)
	warmNetworkFeeSamples(t, scanner)
	fixture.mu.Lock()
	fixture.fail = true
	fixture.mu.Unlock()
	scanner.lastFeeRate.Store(5000)
	require.Error(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Empty(t, scanner.globalNetworkFeeQueue, "a failed sample must not relabel the previous fee with a new slot")
	require.Equal(t, uint64(5000), scanner.lastFeeRate.Load())
}

func TestSOLNetworkFeeScanDoesNotSkipBoundary(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.scan()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.NotEmpty(t, fixture.windows)
	require.Equal(t, uint64(150), fixture.windows[0][1], "after slot 100, process 150 before 200")
}

func TestSOLNetworkFeeScanRetriesFailedBoundary(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000, fail: true}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.scan()
	require.Equal(t, uint64(2), scanner.netFeeSlotMultiple, "failed sampling must leave the reporting cursor unchanged")
	fixture.mu.Lock()
	fixture.fail = false
	fixture.mu.Unlock()
	scanner.scan()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.GreaterOrEqual(t, len(fixture.windows), 2)
	require.Equal(t, fixture.windows[0], fixture.windows[1], "retry the failed bucket before advancing")
}

func TestSOLNetworkFeeScanCatchesUpWithoutDuplicates(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	for range 3 {
		scanner.scan()
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	// Boundary 150 reads its history once; boundary 200 only adds its own window.
	require.Equal(t, [][2]uint64{{140, 150}, {90, 100}, {40, 50}, {190, 200}}, fixture.windows)
	require.Len(t, scanner.globalNetworkFeeQueue, 2)
	require.Equal(t, int64(150), (<-scanner.globalNetworkFeeQueue).Height)
	require.Equal(t, int64(200), (<-scanner.globalNetworkFeeQueue).Height)
}

func TestSOLNetworkFeeWaitsUntilBoundaryIsCrossed(t *testing.T) {
	fixture := &networkFeeRPC{tip: 150, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.scan()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Empty(t, fixture.windows)
	require.Equal(t, uint64(2), scanner.netFeeSlotMultiple)
}

func TestSOLNetworkFeeFailedBlockDoesNotPublishPartialSample(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	warmNetworkFeeSamples(t, scanner)
	fixture.mu.Lock()
	fixture.blocks = []uint64{190, 195, 200}
	fixture.blockFees = map[uint64][]uint64{200: {7000}}
	fixture.blockErrors = map[uint64]bool{195: true}
	fixture.mu.Unlock()
	scanner.lastFeeRate.Store(5000)
	require.Error(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(5000), scanner.lastFeeRate.Load())
	fixture.mu.Lock()
	fixture.blockErrors = nil
	fixture.mu.Unlock()
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, uint64(7000), (<-scanner.globalNetworkFeeQueue).TransactionRate)
}

func TestSOLNetworkFeeSkippedSlotsDoNotRequireBlocks(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000, blocks: []uint64{141, 147, 149}}
	scanner := newNetworkFeeScanner(t, fixture)
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(150))
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, int64(150), (<-scanner.globalNetworkFeeQueue).Height)
}

func TestSOLNetworkFeeFailureDoesNotStopVaultScan(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 7000, fail: true})
	scanner.lastHeight = 0
	scanner.db = &networkFeeStorage{}
	scanner.healthy = &atomic.Bool{}
	var reportedSlot int64
	scanner.setReporterDispatcher(networkFeeDispatcher(func(_ common.Chain, height int64) {
		reportedSlot = height
	}))
	scanner.scan()
	require.Equal(t, int64(201), reportedSlot, "fee RPC failures must not stop independent vault/solvency scanning")
	require.Equal(t, uint64(201), scanner.getLastHeight())
}

func TestSOLNetworkFeeUnchangedNetworkRateDoesNotPublish(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 5000})
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue, "steady fees must not add a new report every boundary")
	require.Equal(t, uint64(3), scanner.netFeeSlotMultiple, "a successful unchanged sample still advances")
	require.Equal(t, uint64(5000), scanner.lastFeeRate.Load())
}

func TestSOLNetworkFeeBridgeFailureRetriesWithoutPublication(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 7000})
	bridge := &networkFeeBridge{err: errors.New("THORChain API temporarily unavailable")}
	scanner.bridge = bridge
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(2), scanner.netFeeSlotMultiple)
	bridge.err = nil
	scanner.scan()
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, int64(150), (<-scanner.globalNetworkFeeQueue).Height)
	require.Equal(t, uint64(3), scanner.netFeeSlotMultiple)
}

func TestSOLNetworkFeeLongOutageBoundsAvailableHistoryReplay(t *testing.T) {
	fixture := &networkFeeRPC{tip: 10001, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	for range 3 {
		scanner.scan()
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Equal(t, [][2]uint64{
		{9940, 9950}, {9890, 9900}, {9840, 9850}, {9790, 9800}, {9740, 9750}, {9990, 10000},
	}, fixture.windows, "an archival provider must not trigger replay of every ancient fee boundary")
}

func TestSOLNetworkFeeLowVolumeRequiresHistoryCoverage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		blocks     []uint64
		floor      uint64
		floorError bool
		wantError  bool
	}{
		{name: "complete", blocks: []uint64{140, 145, 150}},
		{name: "partially_pruned", blocks: []uint64{150}, floor: 149, wantError: true},
		// The listing's own witness proves coverage; a failed floor lookup from a
		// separate request does not hold a complete window pending.
		{name: "floor_lookup_not_needed", blocks: []uint64{150}, floorError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &networkFeeRPC{
				tip: 201, rate: 9000, blocks: tc.blocks,
				blockFees: map[uint64][]uint64{150: {5000}}, floor: tc.floor, floorError: tc.floorError,
			}
			scanner := newNetworkFeeScanner(t, fixture)
			scanner.cfg.GasCacheBlocks = 100
			err := scanner.checkRecentBlocksAndUpdateNetworkFee(150)
			if tc.wantError {
				require.Error(t, err)
				require.Empty(t, scanner.globalNetworkFeeQueue)
				return
			}
			require.NoError(t, err)
			require.Len(t, scanner.globalNetworkFeeQueue, 1)
			require.Equal(t, uint64(9000), (<-scanner.globalNetworkFeeQueue).TransactionRate)
		})
	}
}

func TestSOLNetworkFeeRejectsInvalidBlockListing(t *testing.T) {
	for _, blocks := range [][]uint64{{89, 150}, {150, 201}, {150, 150}} {
		scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 7000, blocks: blocks})
		require.Error(t, scanner.checkRecentBlocksAndUpdateNetworkFee(150))
		require.Empty(t, scanner.globalNetworkFeeQueue)
	}
}

func TestSOLNetworkFeeConfigValidatedOnce(t *testing.T) {
	valid := getConfigForTest("http://localhost")
	valid.GasPriceResolution = 100
	valid.Solana.FeeUpdateInterval = 50
	valid.Solana.FeeSampleSlots = 10
	require.NoError(t, validateSOLFeeConfig(valid))
	for name, mutate := range map[string]func(*config.BifrostBlockScannerConfiguration){
		"zero_interval":        func(c *config.BifrostBlockScannerConfiguration) { c.Solana.FeeUpdateInterval = 0 },
		"zero_sample_slots":    func(c *config.BifrostBlockScannerConfiguration) { c.Solana.FeeSampleSlots = 0 },
		"zero_tx_target":       func(c *config.BifrostBlockScannerConfiguration) { c.GasCacheBlocks = 0 },
		"zero_resolution":      func(c *config.BifrostBlockScannerConfiguration) { c.GasPriceResolution = 0 },
		"resolution_above_cap": func(c *config.BifrostBlockScannerConfiguration) { c.GasPriceResolution = solMaxReportedFeeRate + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			mutate(&cfg)
			require.Error(t, validateSOLFeeConfig(cfg))
		})
	}
}

func TestSOLNetworkFeeBlockedPublicationStops(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, rate: 7000})
	scanner.globalNetworkFeeQueue = make(chan common.NetworkFee)
	scanner.stopChan = make(chan struct{})
	bridgeCalled := make(chan struct{})
	scanner.bridge = &networkFeeBridge{called: bridgeCalled}
	done := make(chan error, 1)
	go func() { done <- scanner.checkRecentBlocksAndUpdateNetworkFee(150) }()
	select {
	case <-bridgeCalled:
	case <-time.After(time.Second):
		close(scanner.stopChan)
		t.Fatal("fee producer did not reach publication")
	}
	select {
	case err := <-done:
		t.Fatalf("unbuffered publication returned before shutdown: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(scanner.stopChan)
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		// Release a broken producer before failing so the regression cannot leak it.
		select {
		case <-scanner.globalNetworkFeeQueue:
		case <-time.After(time.Second):
		}
		t.Fatal("shutdown did not release the fee producer")
	}
	require.Zero(t, scanner.lastFeeRate.Load())
}

func TestSOLNetworkFeeStartupRetriesAnchoredBoundary(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000, fail: true}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.netFeeSlotMultiple = 0
	require.Error(t, scanner.initializeNetworkFee(201))
	require.NotNil(t, scanner.netFeePendingSlot)
	require.Equal(t, uint64(200), *scanner.netFeePendingSlot)
	require.Zero(t, scanner.netFeeSlotMultiple)
	fixture.mu.Lock()
	fixture.fail = false
	fixture.tip = 251
	fixture.mu.Unlock()
	scanner.lastHeight = 251
	scanner.scan()
	require.Nil(t, scanner.netFeePendingSlot)
	require.Equal(t, uint64(4), scanner.netFeeSlotMultiple)
	require.Equal(t, int64(200), (<-scanner.globalNetworkFeeQueue).Height)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Equal(t, [][2]uint64{{190, 200}, {190, 200}, {140, 150}, {90, 100}, {40, 50}}, fixture.windows)
}

func TestSOLNetworkFeeEmptyWindowAdvancesWithoutPublishing(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201, blocks: []uint64{}})
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(3), scanner.netFeeSlotMultiple)
}

func TestSOLNetworkFeePrunedWindowReanchorsWithoutCompleting(t *testing.T) {
	// The provider retains nothing below slot 160.
	fixture := &networkFeeRPC{tip: 201, rate: 7000, floor: 160}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(2), scanner.netFeeSlotMultiple)
	require.NotNil(t, scanner.netFeePendingSlot)
	require.Equal(t, uint64(200), *scanner.netFeePendingSlot)

	// Boundary 200's own window is retained, but its history is not. A report
	// on a shorter history would differ from one made with a deeper provider,
	// so nothing is voted until a boundary's whole history is above the floor.
	// With a 50-slot interval, five boundaries and a 10-slot window, the first
	// such boundary is 400 (oldest window 190-200).
	for _, tip := range []uint64{201, 251, 301, 351} {
		fixture.mu.Lock()
		fixture.tip = tip
		fixture.mu.Unlock()
		scanner.lastHeight = tip
		for range 3 {
			scanner.scan()
		}
		require.Empty(t, scanner.globalNetworkFeeQueue, "tip %d: history below the retention floor must keep reporting pending", tip)
		require.Equal(t, uint64(2), scanner.netFeeSlotMultiple)
	}

	fixture.mu.Lock()
	fixture.tip = 401
	fixture.mu.Unlock()
	scanner.lastHeight = 401
	for range 3 {
		scanner.scan()
	}
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, int64(400), (<-scanner.globalNetworkFeeQueue).Height)
	require.Nil(t, scanner.netFeePendingSlot)
	require.Equal(t, uint64(8), scanner.netFeeSlotMultiple)
}

func TestSOLNetworkFeeLaggingListingBackendRetries(t *testing.T) {
	for _, tc := range []struct {
		name string
		root uint64
	}{
		{name: "truncated", root: 147},
		{name: "empty", root: 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &networkFeeRPC{
				tip: 201, rate: 7000, root: tc.root, blocks: []uint64{141, 145, 150},
				blockFees: map[uint64][]uint64{145: {9000, 9000, 9000, 9000}},
			}
			scanner := newNetworkFeeScanner(t, fixture)
			scanner.scan()
			require.Empty(t, scanner.globalNetworkFeeQueue, "a listing clamped below the boundary must not be voted")
			require.Equal(t, uint64(2), scanner.netFeeSlotMultiple, "a lagging listing backend must not complete the boundary")
			fixture.mu.Lock()
			fixture.root = 0
			fixture.mu.Unlock()
			scanner.scan()
			require.Len(t, scanner.globalNetworkFeeQueue, 1)
			fee := <-scanner.globalNetworkFeeQueue
			require.Equal(t, int64(150), fee.Height)
			require.Equal(t, uint64(7000), fee.TransactionRate)
			require.Equal(t, uint64(3), scanner.netFeeSlotMultiple)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			// The minimum context slot is the first slot above each boundary.
			require.Equal(t, []uint64{151, 151, 101, 51}, fixture.minContextSlots, "each listing must require a root above its boundary")
		})
	}
}

func TestSOLNetworkFeeLateNodeAttestsCommittedBoundary(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	// Consensus for slot 200 at 7000 already landed before this node sampled it.
	scanner.bridge = &networkFeeBridge{agreed: 7000, lastObservedIn: 200}
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Len(t, scanner.globalNetworkFeeQueue, 1, "late signer must attest to earn the refund")
	fee := <-scanner.globalNetworkFeeQueue
	require.Equal(t, int64(200), fee.Height)
	require.Equal(t, uint64(7000), fee.TransactionRate)

	// An unchanged fee agreed at an earlier boundary stays suppressed.
	fixture.mu.Lock()
	fixture.tip = 251
	fixture.mu.Unlock()
	scanner.netFeeTip = 251
	scanner.bridge = &networkFeeBridge{agreed: 7000, lastObservedIn: 150}
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(250))
	require.Empty(t, scanner.globalNetworkFeeQueue)
}

func TestSOLNetworkFeeLateSignerLookupFailureRetries(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	bridge := &networkFeeBridge{agreed: 7000, lastObservedIn: 150, lastErr: errors.New("THORChain API temporarily unavailable")}
	scanner.bridge = bridge
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(2), scanner.netFeeSlotMultiple, "an unknown agreed height must keep the boundary pending")
	bridge.lastErr = nil
	scanner.scan()
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, int64(150), (<-scanner.globalNetworkFeeQueue).Height)
	require.Equal(t, uint64(3), scanner.netFeeSlotMultiple)
}

func TestSOLNetworkFeeDeadbandAroundAgreedFee(t *testing.T) {
	for _, tc := range []struct {
		name           string
		agreed         uint64
		sample         uint64
		lastObservedIn int64
		publish        bool
	}{
		{name: "one_step_up", agreed: 5000, sample: 5100},
		{name: "one_step_down", agreed: 5000, sample: 4900},
		{name: "two_steps_up", agreed: 5000, sample: 5200, publish: true},
		{name: "two_steps_down", agreed: 5000, sample: 4800, publish: true},
		{name: "no_agreed_fee", agreed: 0, sample: 5000, publish: true},
		{name: "within_band_at_agreed_height", agreed: 5000, sample: 5100, lastObservedIn: 200},
		{name: "equal_at_agreed_height", agreed: 5000, sample: 5000, lastObservedIn: 200, publish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201})
			scanner.bridge = &backfillFeeBridge{rate: tc.agreed, lastObservedIn: tc.lastObservedIn}
			require.NoError(t, scanner.sendNetworkFeeIfNecessary(200, []uint64{tc.sample}))
			if tc.publish {
				require.Len(t, scanner.globalNetworkFeeQueue, 1)
				fee := <-scanner.globalNetworkFeeQueue
				require.Equal(t, int64(200), fee.Height)
				require.Equal(t, tc.sample, fee.TransactionRate)
			} else {
				require.Empty(t, scanner.globalNetworkFeeQueue)
			}
			require.Equal(t, tc.sample, scanner.lastFeeRate.Load(), "lastFeeRate records the local sample even when suppressed")
		})
	}
}

func TestSOLNetworkFeeSingleBlockOutlierDoesNotSetRate(t *testing.T) {
	// Every boundary block holds at least GasCacheBlocks eligible transactions, so
	// each boundary sample is one block's median. The leader of block 250 fills it
	// with its own high-fee transactions.
	fixture := &networkFeeRPC{tip: 251, rate: 5000, blockFees: map[uint64][]uint64{
		250: {1_000_000_000, 1_000_000_000, 1_000_000_000, 1_000_000_000},
	}}
	scanner := newNetworkFeeScanner(t, fixture)
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(250))
	require.Empty(t, scanner.globalNetworkFeeQueue, "one leader's block must not move the reported fee")
	require.Equal(t, uint64(5000), scanner.lastFeeRate.Load())

	// A second outlier boundary is still a minority of the history.
	fixture.mu.Lock()
	fixture.tip = 301
	fixture.blockFees[300] = fixture.blockFees[250]
	fixture.mu.Unlock()
	scanner.netFeeTip = 301
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(300))
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, uint64(5000), scanner.lastFeeRate.Load())
}

func TestSOLNetworkFeeHistoryFetchesEachBoundaryOnce(t *testing.T) {
	fixture := &networkFeeRPC{tip: 10001, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.netFeeSlotMultiple = 199
	scanner.scan() // boundary 10000 and its history
	for _, tip := range []uint64{10051, 10101, 10151} {
		fixture.mu.Lock()
		fixture.tip = tip
		fixture.mu.Unlock()
		scanner.lastHeight = tip
		scanner.scan()
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Equal(t, [][2]uint64{
		{9990, 10000},
		{9940, 9950},
		{9890, 9900},
		{9840, 9850},
		{9790, 9800},
		{10040, 10050},
		{10090, 10100},
		{10140, 10150},
	}, fixture.windows, "a steady-state report must fetch only its own boundary")
	require.Len(t, scanner.netFeeSamples, solFeeHistoryBoundaries, "samples older than the history must be dropped")
}

func TestSOLNetworkFeeHistoryFailureKeepsBoundaryPending(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000, blockErrors: map[uint64]bool{100: true}}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.netFeeSlotMultiple = 3
	scanner.scan()
	require.Empty(t, scanner.globalNetworkFeeQueue, "a report must not be voted on a shorter history")
	require.Equal(t, uint64(3), scanner.netFeeSlotMultiple)
	fixture.mu.Lock()
	fixture.blockErrors = nil
	fixture.mu.Unlock()
	scanner.scan()
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, int64(200), (<-scanner.globalNetworkFeeQueue).Height)
	require.Equal(t, uint64(4), scanner.netFeeSlotMultiple)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Equal(t, [][2]uint64{{190, 200}, {140, 150}, {90, 100}, {90, 100}, {40, 50}}, fixture.windows,
		"the retry must fetch only the boundaries it is missing")
}

func TestSOLNetworkFeeEmptyHistoryBoundaryIsOmitted(t *testing.T) {
	fixture := &networkFeeRPC{
		tip: 201, emptyWindows: map[uint64]bool{150: true},
		blockFees: map[uint64][]uint64{50: {5000, 5000, 5000}, 100: {9000, 9000, 9000}, 200: {7000, 7000, 7000}},
	}
	scanner := newNetworkFeeScanner(t, fixture)
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, uint64(7000), (<-scanner.globalNetworkFeeQueue).TransactionRate, "median of 5000, 7000 and 9000")

	// The empty window is remembered, not listed again.
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Len(t, fixture.windows, 4)
}

func TestSOLNetworkFeeLateNodeAfterLaterObservationStaysSilent(t *testing.T) {
	// Known limit of the late-signer check: THORChain's last observed SOL height
	// also advances on observed transactions. Once one from a later slot lands,
	// a late node can no longer tell that boundary 200 reached quorum, and it
	// keeps the non-signer penalty.
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 251, rate: 7000})
	scanner.bridge = &networkFeeBridge{agreed: 7000, lastObservedIn: 201}
	require.NoError(t, scanner.checkRecentBlocksAndUpdateNetworkFee(200))
	require.Empty(t, scanner.globalNetworkFeeQueue)
}

func TestSOLNetworkFeeCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		agreed  uint64
		sample  uint64
		want    uint64
		publish bool
	}{
		{name: "ordinary_increase", agreed: 5000, sample: 7000, want: 7000, publish: true},
		{name: "extreme_sample", agreed: 5000, sample: 1_000_000_000, want: solMaxReportedFeeRate, publish: true},
		{name: "rounding_stays_under_cap", agreed: 5000, sample: solMaxReportedFeeRate + 49, want: solMaxReportedFeeRate, publish: true},
		{name: "extreme_sample_at_capped_agreed_fee", agreed: solMaxReportedFeeRate, sample: 1_000_000_000, want: solMaxReportedFeeRate},
		// One step above the cap is inside the deadband: capped nodes must not
		// re-vote every boundary while it stands.
		{name: "one_step_above_cap_stays_silent", agreed: solMaxReportedFeeRate + 100, sample: 1_000_000_000, want: solMaxReportedFeeRate},
		{name: "two_steps_above_cap_corrects", agreed: solMaxReportedFeeRate + 200, sample: 1_000_000_000, want: solMaxReportedFeeRate, publish: true},
		{name: "recovers_high_stored_rate", agreed: 500_000, sample: 5000, want: 5000, publish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201})
			scanner.bridge = &backfillFeeBridge{rate: tc.agreed}
			require.NoError(t, scanner.sendNetworkFeeIfNecessary(200, []uint64{tc.sample}))
			if tc.publish {
				require.Len(t, scanner.globalNetworkFeeQueue, 1)
				require.Equal(t, tc.want, (<-scanner.globalNetworkFeeQueue).TransactionRate)
			} else {
				require.Empty(t, scanner.globalNetworkFeeQueue)
			}
			require.Equal(t, tc.want, scanner.lastFeeRate.Load())
		})
	}
}

func TestSOLNetworkFeeCapRoundsDownToResolution(t *testing.T) {
	scanner := newNetworkFeeScanner(t, &networkFeeRPC{tip: 201})
	scanner.cfg.GasPriceResolution = 3000 // the cap, 10,000, is not a multiple
	scanner.bridge = &backfillFeeBridge{rate: 3000}
	require.NoError(t, scanner.sendNetworkFeeIfNecessary(200, []uint64{9800}))
	require.Len(t, scanner.globalNetworkFeeQueue, 1)
	require.Equal(t, uint64(9000), (<-scanner.globalNetworkFeeQueue).TransactionRate, "rounding must not publish above the cap")
}

func TestSOLNetworkFeeListingMustWitnessBelowWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture *networkFeeRPC
		target  int
		wantErr bool
	}{
		// tcdwarf's case: the listing backend has pruned the bottom of the window,
		// while getFirstAvailableBlock is answered by an archive backend (floor 0).
		{name: "pruned_low_volume_listing_stays_pending", fixture: &networkFeeRPC{blocks: []uint64{140, 145, 150}, listingFloor: 141}, target: 100, wantErr: true},
		{name: "pruned_empty_listing_stays_pending", fixture: &networkFeeRPC{emptyWindows: map[uint64]bool{150: true}, listingFloor: 141}, target: 3, wantErr: true},
		{name: "unwitnessed_low_volume_listing_stays_pending", fixture: &networkFeeRPC{blocks: []uint64{145, 150}, noWitness: true}, target: 100, wantErr: true},
		{name: "genuine_bottom_skip_is_accepted", fixture: &networkFeeRPC{blocks: []uint64{145, 150}}, target: 100},
		{name: "empty_window_with_witness_is_complete", fixture: &networkFeeRPC{emptyWindows: map[uint64]bool{150: true}}, target: 3, wantErr: true},
		{name: "high_volume_needs_no_witness", fixture: &networkFeeRPC{noWitness: true}, target: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := tc.fixture
			fixture.tip, fixture.rate = 201, 7000
			scanner := newNetworkFeeScanner(t, fixture)
			scanner.cfg.GasCacheBlocks = tc.target
			rate, err := scanner.sampleNetworkFeeBoundary(150)
			if !tc.wantErr {
				require.NoError(t, err)
				require.Equal(t, uint64(7000), rate)
				return
			}
			require.Error(t, err)
			if tc.name == "empty_window_with_witness_is_complete" {
				require.ErrorIs(t, err, errNoSOLFeeSampleBlocks, "a witnessed empty window is a complete empty sample")
				return
			}
			require.ErrorIs(t, err, errSOLFeeSampleUnavailable)
			require.NotErrorIs(t, err, errNoSOLFeeSampleBlocks, "a pruned listing must not be cached as an empty window")
		})
	}
}

func TestSOLNetworkFeeBadConfigSkipsFeeReporting(t *testing.T) {
	fixture := &networkFeeRPC{tip: 201, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	scanner.feeConfigErr = errors.New("invalid SOL fee settings")
	scanner.errCounter = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_sol_scan_errors_total", Help: "SOL scanner errors in this test"}, []string{"error_name", "additional"})
	require.NotPanics(t, scanner.scan)
	require.NotPanics(t, scanner.scan)
	require.Empty(t, scanner.globalNetworkFeeQueue)
	require.Equal(t, float64(2), testutil.ToFloat64(scanner.errCounter.WithLabelValues("fee_reporting_disabled", "")),
		"every pass must count the disabled state so an alert can watch it")
	stale := time.Now().Add(-solFeeDisabledLogInterval - time.Second)
	scanner.lastFeeDisabledLog = stale
	scanner.scan()
	require.True(t, scanner.lastFeeDisabledLog.After(stale), "the disabled state must be logged again after the interval")
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Empty(t, fixture.windows, "a scanner with invalid fee settings must not sample fees")
}

func TestSOLNetworkFeeListingMustReachAboveBoundary(t *testing.T) {
	// The window 140-150 is complete in the chain. Starting the listing below a
	// backend's local ledger makes Agave serve the whole range from its archive;
	// archiveHead is the archive's newest block.
	for _, tc := range []struct {
		name        string
		archiveHead uint64
		tip         uint64
		noTop       bool
		wantErr     bool
	}{
		{name: "archive_truncates_window", archiveHead: 147, tip: 251, wantErr: true},
		{name: "archive_hides_whole_window", archiveHead: 135, tip: 251, wantErr: true},
		{name: "archive_stops_at_boundary", archiveHead: 150, tip: 251, wantErr: true},
		{name: "archive_caught_up", archiveHead: 400, tip: 251},
		{name: "local_ledger", tip: 251},
		{name: "nothing_above_boundary_yet", tip: 151, noTop: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &networkFeeRPC{
				tip: tc.tip, rate: 7000, archiveHead: tc.archiveHead, noTopWitness: tc.noTop,
				blocks: []uint64{141, 145, 150}, blockFees: map[uint64][]uint64{145: {9000, 9000, 9000, 9000}},
			}
			scanner := newNetworkFeeScanner(t, fixture)
			rate, err := scanner.networkFeeBoundarySample(150)
			if !tc.wantErr {
				require.NoError(t, err)
				require.Equal(t, uint64(7000), rate, "the newest block in the window sets the sample")
				return
			}
			require.ErrorIs(t, err, errSOLFeeSampleUnavailable)
			require.NotErrorIs(t, err, errNoSOLFeeSampleBlocks, "a short listing must not pass as an empty window")
			require.NotContains(t, scanner.netFeeSamples, uint64(150), "a short listing must not be cached")
		})
	}
}

func TestSOLNetworkFeeListingRange(t *testing.T) {
	fixture := &networkFeeRPC{tip: 175, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	_, err := scanner.networkFeeBoundarySample(150)
	require.NoError(t, err)
	_, err = scanner.networkFeeBoundarySample(100)
	require.NoError(t, err)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	// 50 slots below the window; 50 above the boundary, capped at the tip.
	require.Equal(t, [][2]uint64{{90, 175}, {40, 150}}, fixture.requests)
	require.Equal(t, []uint64{151, 101}, fixture.minContextSlots, "the context slot is the first slot above the boundary, not the top of the range")
}

func TestSOLNetworkFeeLaggingListingBackendKeepsProgressing(t *testing.T) {
	// getBlocks is served by a backend whose root stays 60 slots behind getSlot,
	// more than the 50-slot top extension, while both advance. Each window is
	// complete and has a finalized block above its boundary by the time the
	// backend's root passes it.
	fixture := &networkFeeRPC{tip: 221, root: 161, rate: 7000}
	scanner := newNetworkFeeScanner(t, fixture)
	var heights []int64
	for tip := uint64(221); tip <= 521; tip += 20 {
		fixture.mu.Lock()
		fixture.tip, fixture.root = tip, tip-60
		fixture.mu.Unlock()
		scanner.lastHeight = tip
		scanner.scan()
		for len(scanner.globalNetworkFeeQueue) > 0 {
			heights = append(heights, (<-scanner.globalNetworkFeeQueue).Height)
		}
	}
	require.NotEmpty(t, heights, "a progressing backend behind getSlot must still produce fee votes")
	require.Equal(t, int64(450), heights[len(heights)-1], "reporting must keep pace with the lagging backend's root")
	require.GreaterOrEqual(t, scanner.netFeeSlotMultiple, uint64(9))
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	for _, ctx := range fixture.minContextSlots {
		require.Equal(t, uint64(1), ctx%50, "the context slot must be the first slot above a boundary")
	}
}
