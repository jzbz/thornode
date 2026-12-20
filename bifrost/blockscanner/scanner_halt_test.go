package blockscanner

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/viper"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
)

type scannerHaltTestBridge struct {
	thorclient.ThorchainBridge

	mu               sync.Mutex
	mimirCalls       []string
	getMimir         func(string) (int64, error)
	getBlockHeight   func() (int64, error) // nil serves blockHeight
	blockHeight      int64
	blockHeightCalls atomic.Int32
}

func (b *scannerHaltTestBridge) GetMimir(key string) (int64, error) {
	b.mu.Lock()
	b.mimirCalls = append(b.mimirCalls, key)
	b.mu.Unlock()
	return b.getMimir(key)
}

func (b *scannerHaltTestBridge) GetBlockHeight() (int64, error) {
	b.blockHeightCalls.Add(1)
	if b.getBlockHeight != nil {
		return b.getBlockHeight()
	}
	return b.blockHeight, nil
}

func (b *scannerHaltTestBridge) calls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.mimirCalls...)
}

func TestXMRScannerHalt(t *testing.T) {
	tests := []struct {
		name       string
		haltValue  int64
		mimirErr   error
		wantPaused bool
	}{
		{name: "unset", haltValue: -1, wantPaused: true},
		{name: "any negative value fails closed", haltValue: -2, wantPaused: true},
		{name: "zero explicitly opens", wantPaused: false},
		{name: "positive value pauses", haltValue: 1, wantPaused: true},
		{name: "all positive values pause", haltValue: 101, wantPaused: true},
		{name: "mimir query error", mimirErr: errors.New("mimir unavailable"), wantPaused: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bridge := &scannerHaltTestBridge{
				getMimir: func(key string) (int64, error) {
					if key != mimirHaltScannerXMR {
						t.Fatalf("unexpected Mimir lookup %q", key)
					}
					return test.haltValue, test.mimirErr
				},
			}

			if got := IsXMRScannerPaused(zerolog.Nop(), bridge); got != test.wantPaused {
				t.Fatalf("IsXMRScannerPaused() = %t, want %t", got, test.wantPaused)
			}
			if got := bridge.calls(); len(got) != 1 || got[0] != mimirHaltScannerXMR {
				t.Fatalf("Mimir lookups = %v, want [%s]", got, mimirHaltScannerXMR)
			}
			if got := bridge.blockHeightCalls.Load(); got != 0 {
				t.Fatalf("GetBlockHeight calls = %d, want 0", got)
			}
		})
	}
}

func TestIsChainPausedUsesXMRScannerHalt(t *testing.T) {
	type pauseCase struct {
		name            string
		haltValue       int64
		mimirErr        error
		mimirValues     map[string]int64
		wantPaused      bool
		wantHeightCalls int32
		wantCalls       []string
	}
	tests := []pauseCase{
		{
			name:       "active halt stops before shared halt lookups",
			haltValue:  1,
			wantPaused: true,
			wantCalls:  []string{mimirHaltScannerXMR},
		},
		{
			name:       "policy read error stops before shared halt lookups",
			mimirErr:   errors.New("scanner policy unavailable"),
			wantPaused: true,
			wantCalls:  []string{mimirHaltScannerXMR},
		},
		{
			name:            "clear halt continues shared scanner work",
			wantHeightCalls: 1,
			wantCalls: []string{
				mimirHaltScannerXMR,
				"HaltXMRChain",
				"SolvencyHaltXMRChain",
				"HaltChainGlobal",
				"NodePauseChainGlobal",
			},
		},
		{
			name:            "clear scanner halt preserves existing XMR chain halt",
			mimirValues:     map[string]int64{"HaltXMRChain": 1},
			wantPaused:      true,
			wantHeightCalls: 1,
			wantCalls: []string{
				mimirHaltScannerXMR,
				"HaltXMRChain",
			},
		},
	}
	sharedHalts := []string{"HaltXMRChain", "SolvencyHaltXMRChain", "HaltChainGlobal", "NodePauseChainGlobal"}
	for i, key := range sharedHalts {
		for _, value := range []int64{99, 100, 101} {
			paused := value <= 100
			if key == "NodePauseChainGlobal" {
				paused = value >= 100
			}
			calls := append([]string{mimirHaltScannerXMR}, sharedHalts...)
			if paused {
				calls = calls[:i+2]
			}
			tests = append(tests, pauseCase{
				name:            fmt.Sprintf("clear scanner gate/%s/%d", key, value),
				mimirValues:     map[string]int64{key: value},
				wantPaused:      paused,
				wantHeightCalls: 1,
				wantCalls:       calls,
			})
		}
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bridge := &scannerHaltTestBridge{
				getMimir: func(key string) (int64, error) {
					if key == mimirHaltScannerXMR {
						return test.haltValue, test.mimirErr
					}
					if value, ok := test.mimirValues[key]; ok {
						return value, nil
					}
					return 0, nil
				},
				blockHeight: 100,
			}

			cfg := config.BifrostBlockScannerConfiguration{ChainID: common.XMRChain}
			if got, err := IsChainPaused(cfg, zerolog.Nop(), bridge, new(int64)); err != nil || got != test.wantPaused {
				t.Fatalf("IsChainPaused() = %t, %v, want %t", got, err, test.wantPaused)
			}
			if got := bridge.blockHeightCalls.Load(); got != test.wantHeightCalls {
				t.Fatalf("GetBlockHeight calls = %d, want %d", got, test.wantHeightCalls)
			}
			if got := bridge.calls(); !slices.Equal(got, test.wantCalls) {
				t.Fatalf("Mimir lookups = %v, want %v", got, test.wantCalls)
			}
		})
	}
}

func TestIsChainPausedSkipsScannerHaltForNonXMR(t *testing.T) {
	bridge := &scannerHaltTestBridge{
		getMimir: func(key string) (int64, error) {
			if key == "HaltScannerETH" || key == mimirHaltScannerXMR {
				t.Fatalf("non-XMR scanner issued irrelevant scanner-halt lookup %q", key)
			}
			return 0, nil
		},
		blockHeight: 100,
	}

	cfg := config.BifrostBlockScannerConfiguration{ChainID: common.ETHChain}
	if paused, err := IsChainPaused(cfg, zerolog.Nop(), bridge, new(int64)); err != nil || paused {
		t.Fatalf("ETH scanner was paused: %t, %v", paused, err)
	}
	if got := bridge.blockHeightCalls.Load(); got != 1 {
		t.Fatalf("GetBlockHeight calls = %d, want 1", got)
	}
	wantMimirCalls := []string{
		"HaltETHChain",
		"SolvencyHaltETHChain",
		"HaltChainGlobal",
		"NodePauseChainGlobal",
	}
	if got := bridge.calls(); !slices.Equal(got, wantMimirCalls) {
		t.Fatalf("Mimir lookups = %v, want %v", got, wantMimirCalls)
	}
}

type activationTestFetcher struct {
	chain        common.Chain
	tip          atomic.Int64
	fetched      []int64
	mempoolCalls atomic.Int32
}

func (f *activationTestFetcher) GetHeight() (int64, error) { return f.tip.Load(), nil }

func (f *activationTestFetcher) FetchTxs(height, _ int64) (types.TxIn, error) {
	f.fetched = append(f.fetched, height)
	return types.TxIn{Chain: f.chain, TxArray: []*types.TxInItem{{BlockHeight: height, Tx: fmt.Sprint(height)}}}, nil
}

func (f *activationTestFetcher) FetchMemPool(int64) (types.TxIn, error) {
	f.mempoolCalls.Add(1)
	return types.TxIn{}, nil
}

func (*activationTestFetcher) GetNetworkFee() (uint64, uint64) { return 1, 1 }

type activationTestBridge struct{ scannerHaltTestBridge }

func (*activationTestBridge) GetNetworkFee(common.Chain) (uint64, uint64, error) {
	return 1, 1, nil
}

func activationScannerDefaults(t *testing.T) config.Config {
	t.Helper()
	// Read the repository defaults without inheriting the caller's environment
	// or mutating the global configuration shared by the other test suites.
	v := viper.New()
	v.SetConfigFile("../../config/default.yaml")
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	var defaults config.Config
	if err := v.Unmarshal(&defaults); err != nil {
		t.Fatal(err)
	}
	cfg := defaults.Bifrost.Chains.XMR.BlockScanner
	if cfg.ScanMemPool || cfg.BlockHeightDiscoverBackoff != 30*time.Second {
		t.Fatalf("unexpected XMR scanner defaults: %+v", cfg)
	}
	return defaults
}

func newActivationTestScanner(t *testing.T, cfg config.BifrostBlockScannerConfiguration, bridge *activationTestBridge) (*BlockScanner, *activationTestFetcher, *MockScannerStorage, chan types.TxIn) {
	t.Helper()
	// A known stored cursor isolates activation from birthday discovery.
	cfg.StartBlockHeight = 1
	fetcher := &activationTestFetcher{chain: cfg.ChainID}
	fetcher.tip.Store(2)
	storage := NewMockScannerStorage()
	if err := storage.SetScanPos(1); err != nil {
		t.Fatal(err)
	}
	scanner, err := NewBlockScanner(cfg, storage, &metrics.Metrics{}, bridge, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	scanner.logger = zerolog.Nop()
	queue := make(chan types.TxIn, 4)
	scanner.Start(queue, make(chan common.NetworkFee, 4), nil)
	return scanner, fetcher, storage, queue
}

func TestXMRScannerActivationRetriesWithoutMovingCursorAndKeepsETHScanning(t *testing.T) {
	defaults := activationScannerDefaults(t)
	cfg := defaults.Bifrost.Chains.XMR.BlockScanner
	synctest.Test(t, func(t *testing.T) {
		var policyMu sync.Mutex
		halt, policyErr := int64(-1), error(nil)
		setPolicy := func(value int64, err error) {
			policyMu.Lock()
			defer policyMu.Unlock()
			halt, policyErr = value, err
		}
		bridge := &activationTestBridge{scannerHaltTestBridge: scannerHaltTestBridge{
			blockHeight: 100,
			getMimir: func(key string) (int64, error) {
				if key == mimirHaltScannerXMR {
					policyMu.Lock()
					defer policyMu.Unlock()
					return halt, policyErr
				}
				return 0, nil
			},
		}}
		xmr, xmrFetcher, storage, queue := newActivationTestScanner(t, cfg, bridge)
		defer xmr.Stop()
		ethCfg := defaults.Bifrost.Chains.ETH.BlockScanner
		eth, ethFetcher, _, _ := newActivationTestScanner(t, ethCfg, bridge)
		defer eth.Stop()
		synctest.Wait()

		assertPaused := func() {
			t.Helper()
			pos, err := storage.GetScanPos()
			if err != nil || pos != 1 || xmr.PreviousHeight() != 1 || xmr.IsHealthy() || len(xmrFetcher.fetched) != 0 || len(queue) != 0 {
				t.Fatalf("closed gate advanced scanner: pos=%d cursor=%d healthy=%t fetched=%v deliveries=%d err=%v", pos, xmr.PreviousHeight(), xmr.IsHealthy(), xmrFetcher.fetched, len(queue), err)
			}
		}
		assertPaused()
		if eth.PreviousHeight() != 2 || !eth.IsHealthy() {
			t.Fatal("unset XMR policy prevented ETH progress")
		}
		// Even a zero result must stay closed when the policy read fails.
		setPolicy(0, errors.New("policy temporarily unavailable"))
		ethFetcher.tip.Store(3)
		for range 2 {
			time.Sleep(max(constants.ThorchainBlockTime, ethCfg.BlockHeightDiscoverBackoff))
			synctest.Wait()
			assertPaused()
			if eth.PreviousHeight() != 3 || !eth.IsHealthy() {
				t.Fatal("unreadable XMR policy prevented ETH progress")
			}
		}
		setPolicy(0, nil)
		time.Sleep(constants.ThorchainBlockTime)
		synctest.Wait()
		if xmr.PreviousHeight() != 2 || !xmr.IsHealthy() || len(queue) != 1 {
			t.Fatal("explicit activation did not resume the existing scanner")
		}
		// A read outage must also close a previously open scanner. Its cursor
		// remains unchanged while another chain advances on the same bridge.
		setPolicy(0, errors.New("running scanner policy unavailable"))
		xmrFetcher.tip.Store(3)
		ethFetcher.tip.Store(4)
		time.Sleep(cfg.BlockHeightDiscoverBackoff)
		synctest.Wait()
		pos, err := storage.GetScanPos()
		if err != nil || pos != 2 || xmr.PreviousHeight() != 2 || xmr.IsHealthy() || len(queue) != 1 {
			t.Fatal("running XMR scanner crossed a policy read outage")
		}
		if eth.PreviousHeight() != 4 || !eth.IsHealthy() {
			t.Fatal("XMR policy read outage prevented ETH progress")
		}
		setPolicy(1, nil)
		time.Sleep(constants.ThorchainBlockTime)
		synctest.Wait()
		if xmr.PreviousHeight() != 2 || xmr.IsHealthy() || len(queue) != 1 {
			t.Fatal("renewed scanner halt resumed work")
		}
		setPolicy(0, nil)
		time.Sleep(constants.ThorchainBlockTime)
		synctest.Wait()
		if xmr.PreviousHeight() != 3 || !xmr.IsHealthy() || !slices.Equal(xmrFetcher.fetched, []int64{2, 3}) || len(queue) != 2 {
			t.Fatalf("reactivation lost or duplicated work: cursor=%d fetched=%v deliveries=%d", xmr.PreviousHeight(), xmrFetcher.fetched, len(queue))
		}
		if xmrFetcher.mempoolCalls.Load() != 0 {
			t.Fatal("scanner activation bypassed the disabled mempool default")
		}
	})
}

func TestXMRScannerStopJoinsPausedWorker(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.XMR.BlockScanner
	synctest.Test(t, func(t *testing.T) {
		bridge := &activationTestBridge{scannerHaltTestBridge: scannerHaltTestBridge{
			getMimir: func(string) (int64, error) { return 0, errors.New("policy unavailable") },
		}}
		scanner, fetcher, storage, queue := newActivationTestScanner(t, cfg, bridge)
		var stopOnce sync.Once
		defer stopOnce.Do(scanner.Stop)
		synctest.Wait()
		stopped := make(chan struct{})
		go func() {
			stopOnce.Do(scanner.Stop)
			close(stopped)
		}()
		// The current pause uses one block-time sleep; Stop owns and joins that
		// worker, but does not promise to interrupt the sleep immediately.
		time.Sleep(constants.ThorchainBlockTime)
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("Stop did not join the paused scanner after its polling interval")
		}
		calls := len(bridge.calls())
		time.Sleep(2 * cfg.BlockHeightDiscoverBackoff)
		synctest.Wait()
		pos, err := storage.GetScanPos()
		if err != nil || pos != 1 || len(fetcher.fetched) != 0 || len(queue) != 0 || len(bridge.calls()) != calls {
			t.Fatal("scanner retained work after Stop returned")
		}
	})
}

// blockHeightLookup names the THORChain height read in pauseLookups, next to the
// Mimir keys.
const blockHeightLookup = "block height"

var ethPauseLookups = []string{
	blockHeightLookup,
	"HaltETHChain",
	"SolvencyHaltETHChain",
	"HaltChainGlobal",
	"NodePauseChainGlobal",
}

// pauseLookups serves the lookups behind IsChainPaused at THORChain height 100.
// Tests change the settings, and which lookups fail, while a scanner runs.
type pauseLookups struct {
	mu       sync.Mutex
	settings map[string]int64
	failing  []string
}

func (p *pauseLookups) set(settings map[string]int64, failing ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settings, p.failing = settings, failing
}

func (p *pauseLookups) get(lookup string, value int64) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slices.Contains(p.failing, lookup) {
		return 0, errors.New("THORNode unavailable")
	}
	if setting, ok := p.settings[lookup]; ok {
		return setting, nil
	}
	return value, nil
}

func (p *pauseLookups) bridge() *activationTestBridge {
	return &activationTestBridge{scannerHaltTestBridge: scannerHaltTestBridge{
		getMimir:       func(key string) (int64, error) { return p.get(key, -1) },
		getBlockHeight: func() (int64, error) { return p.get(blockHeightLookup, 100) },
	}}
}

func TestHaltedChainStaysPausedWhenLookupFails(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.ETH.BlockScanner
	for setting, value := range map[string]int64{
		"HaltETHChain":         100,
		"SolvencyHaltETHChain": 100,
		"HaltChainGlobal":      100,
		"NodePauseChainGlobal": 100,
	} {
		for name, failing := range map[string][]string{
			"setting":       {setting},
			"block height":  {blockHeightLookup},
			"every lookup":  ethPauseLookups,
			"other setting": slices.DeleteFunc(slices.Clone(ethPauseLookups), func(l string) bool { return l == setting || l == blockHeightLookup }),
		} {
			t.Run(setting+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					halted := map[string]int64{setting: value}
					lookups := &pauseLookups{settings: halted}
					scanner, fetcher, _, queue := newActivationTestScanner(t, cfg, lookups.bridge())
					defer scanner.Stop()
					assertPaused := func(when string) {
						t.Helper()
						synctest.Wait()
						if scanner.PreviousHeight() != 1 || scanner.IsHealthy() || len(fetcher.fetched) != 0 || len(queue) != 0 {
							t.Fatalf("halted chain scanned %s: cursor=%d healthy=%t fetched=%v", when, scanner.PreviousHeight(), scanner.IsHealthy(), fetcher.fetched)
						}
					}
					assertPaused("before the failure")

					lookups.set(halted, failing...)
					for range 3 {
						time.Sleep(constants.ThorchainBlockTime)
						assertPaused("while a lookup failed")
					}

					lookups.set(halted)
					time.Sleep(constants.ThorchainBlockTime)
					assertPaused("after the lookups recovered")

					lookups.set(nil)
					time.Sleep(constants.ThorchainBlockTime)
					synctest.Wait()
					if scanner.PreviousHeight() != 2 || !scanner.IsHealthy() {
						t.Fatalf("lifted halt did not resume the scanner: cursor=%d healthy=%t", scanner.PreviousHeight(), scanner.IsHealthy())
					}
				})
			})
		}
	}
}

func TestRunningChainKeepsScanningWhenLookupFails(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.ETH.BlockScanner
	// A node pause stays in Mimir after it expires.
	expired := map[string]int64{"NodePauseChainGlobal": 99}
	for name, failing := range map[string][]string{
		"block height":         {blockHeightLookup},
		"HaltETHChain":         {"HaltETHChain"},
		"SolvencyHaltETHChain": {"SolvencyHaltETHChain"},
		"HaltChainGlobal":      {"HaltChainGlobal"},
		"NodePauseChainGlobal": {"NodePauseChainGlobal"},
		"every lookup":         ethPauseLookups,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lookups := &pauseLookups{settings: expired}
				scanner, fetcher, _, _ := newActivationTestScanner(t, cfg, lookups.bridge())
				defer scanner.Stop()
				synctest.Wait()
				if scanner.PreviousHeight() != 2 || !scanner.IsHealthy() {
					t.Fatal("scanner did not start")
				}

				lookups.set(expired, failing...)
				for tip := int64(3); tip <= 5; tip++ {
					fetcher.tip.Store(tip)
					time.Sleep(max(constants.ThorchainBlockTime, cfg.BlockHeightDiscoverBackoff))
					synctest.Wait()
					if scanner.PreviousHeight() != tip || !scanner.IsHealthy() {
						t.Fatalf("failed lookup stopped a running chain: cursor=%d want=%d healthy=%t", scanner.PreviousHeight(), tip, scanner.IsHealthy())
					}
				}
			})
		})
	}
}

func TestScannerWaitsForFirstPauseCheck(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.ETH.BlockScanner
	for _, test := range []struct {
		name     string
		settings map[string]int64
		failing  []string
		wantScan bool
	}{
		{name: "every lookup fails", failing: ethPauseLookups},
		{name: "halt lookup fails", failing: []string{"HaltETHChain"}},
		{name: "halt is set and height fails", settings: map[string]int64{"HaltETHChain": 1}, failing: []string{blockHeightLookup}},
		{name: "nothing is set and height fails", failing: []string{blockHeightLookup}, wantScan: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lookups := &pauseLookups{settings: test.settings, failing: test.failing}
				scanner, fetcher, _, _ := newActivationTestScanner(t, cfg, lookups.bridge())
				defer scanner.Stop()
				time.Sleep(3 * constants.ThorchainBlockTime)
				synctest.Wait()
				if scanned := len(fetcher.fetched) > 0; scanned != test.wantScan || scanner.IsHealthy() != test.wantScan {
					t.Fatalf("scanned=%t healthy=%t, want %t", scanned, scanner.IsHealthy(), test.wantScan)
				}

				lookups.set(nil)
				time.Sleep(constants.ThorchainBlockTime)
				synctest.Wait()
				if !slices.Equal(fetcher.fetched, []int64{2}) || !scanner.IsHealthy() {
					t.Fatalf("scanner did not resume at its cursor: fetched=%v healthy=%t", fetcher.fetched, scanner.IsHealthy())
				}
			})
		})
	}
}

func TestRunningChainPausesDespiteFailedLookup(t *testing.T) {
	cfg := config.BifrostBlockScannerConfiguration{ChainID: common.ETHChain}
	settings := ethPauseLookups[1:]
	for _, active := range settings {
		lookups := &pauseLookups{
			settings: map[string]int64{active: 100},
			failing:  slices.DeleteFunc(slices.Clone(settings), func(l string) bool { return l == active }),
		}
		if paused, err := IsChainPaused(cfg, zerolog.Nop(), lookups.bridge(), new(int64)); err != nil || !paused {
			t.Fatalf("failed lookups hid an active %s: paused=%t err=%v", active, paused, err)
		}
	}
}

// The height a scanner read last is a lower bound for the current one, so it
// still settles most settings that change while the height cannot be read. A
// scanner that never read one knows only that the height is at least 1.
func TestRunningChainJudgesNewSettingsByLastHeight(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.ETH.BlockScanner
	type change struct {
		setting         string
		value           int64
		neverReadHeight bool
		wantPaused      bool
	}
	tests := []change{
		{setting: "NodePauseChainGlobal", value: 99}, // expired
		{setting: "NodePauseChainGlobal", value: 100, wantPaused: true},
		{setting: "NodePauseChainGlobal", value: 820, wantPaused: true},
		// THORNode sets a solvency halt at its current height, which the last
		// height read is always behind.
		{setting: "SolvencyHaltETHChain", value: 101, wantPaused: true},
		{setting: "SolvencyHaltETHChain", value: 820, wantPaused: true},
		{setting: "SolvencyHaltETHChain", value: 0},
		{setting: "SolvencyHaltETHChain", value: 0, neverReadHeight: true},
		{setting: "SolvencyHaltETHChain", value: 2, neverReadHeight: true, wantPaused: true},
	}
	for _, setting := range []string{"HaltETHChain", "SolvencyHaltETHChain", "HaltChainGlobal"} {
		tests = append(tests,
			change{setting: setting, value: 1, wantPaused: true},
			change{setting: setting, value: 100, wantPaused: true},
			change{setting: setting, value: 1, neverReadHeight: true, wantPaused: true},
		)
	}
	// A halt can be scheduled for a later height, so one above the last height
	// read is not known to be reached.
	for _, setting := range []string{"HaltETHChain", "HaltChainGlobal"} {
		tests = append(tests,
			change{setting: setting, value: 101},
			change{setting: setting, value: 2, neverReadHeight: true},
		)
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("%s/%d/neverReadHeight=%t", test.setting, test.value, test.neverReadHeight), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lookups := &pauseLookups{}
				if test.neverReadHeight {
					lookups.failing = []string{blockHeightLookup}
				}
				scanner, fetcher, _, _ := newActivationTestScanner(t, cfg, lookups.bridge())
				defer scanner.Stop()
				synctest.Wait()
				if scanner.PreviousHeight() != 2 || !scanner.IsHealthy() {
					t.Fatal("scanner did not start")
				}

				lookups.set(map[string]int64{test.setting: test.value}, blockHeightLookup)
				time.Sleep(max(constants.ThorchainBlockTime, cfg.BlockHeightDiscoverBackoff))
				synctest.Wait()
				fetcher.tip.Store(3)
				time.Sleep(max(constants.ThorchainBlockTime, cfg.BlockHeightDiscoverBackoff))
				synctest.Wait()
				if paused := scanner.PreviousHeight() == 2 && !scanner.IsHealthy(); paused != test.wantPaused {
					t.Fatalf("paused=%t, want %t: cursor=%d healthy=%t", paused, test.wantPaused, scanner.PreviousHeight(), scanner.IsHealthy())
				}
			})
		})
	}
}

// An unreadable XMR scanner switch counts as paused, and that is then the state
// to keep while any other lookup fails.
func TestXMRStaysPausedUntilEveryLookupSucceeds(t *testing.T) {
	cfg := activationScannerDefaults(t).Bifrost.Chains.XMR.BlockScanner
	synctest.Test(t, func(t *testing.T) {
		open := map[string]int64{mimirHaltScannerXMR: 0}
		lookups := &pauseLookups{settings: open}
		scanner, fetcher, _, _ := newActivationTestScanner(t, cfg, lookups.bridge())
		defer scanner.Stop()
		synctest.Wait()
		if scanner.PreviousHeight() != 2 || !scanner.IsHealthy() {
			t.Fatal("scanner did not start")
		}
		fetcher.tip.Store(3)
		for _, failing := range []string{mimirHaltScannerXMR, "HaltXMRChain"} {
			lookups.set(open, failing)
			time.Sleep(cfg.BlockHeightDiscoverBackoff)
			synctest.Wait()
			if scanner.PreviousHeight() != 2 || scanner.IsHealthy() {
				t.Fatalf("XMR scanned while %s was unreadable", failing)
			}
		}
		lookups.set(open)
		time.Sleep(constants.ThorchainBlockTime)
		synctest.Wait()
		if scanner.PreviousHeight() != 3 || !scanner.IsHealthy() {
			t.Fatal("XMR did not resume once every lookup succeeded")
		}
	})
}

// A failed lookup is logged even when the answer does not depend on it.
func TestIsChainPausedLogsIrrelevantLookupFailures(t *testing.T) {
	cfg := config.BifrostBlockScannerConfiguration{ChainID: common.ETHChain}
	for _, test := range []struct {
		name       string
		settings   map[string]int64
		failing    string
		wantPaused bool
	}{
		{name: "height with nothing set", failing: blockHeightLookup},
		{name: "setting next to an active halt", settings: map[string]int64{"HaltChainGlobal": 1}, failing: "HaltETHChain", wantPaused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			lookups := &pauseLookups{settings: test.settings, failing: []string{test.failing}}
			paused, err := IsChainPaused(cfg, zerolog.New(&logs), lookups.bridge(), new(int64))
			if err != nil || paused != test.wantPaused {
				t.Fatalf("IsChainPaused() = %t, %v, want %t", paused, err, test.wantPaused)
			}
			if !strings.Contains(logs.String(), test.failing) || !strings.Contains(logs.String(), "THORNode unavailable") {
				t.Fatalf("failed %s lookup was not logged: %q", test.failing, logs.String())
			}
		})
	}
}
