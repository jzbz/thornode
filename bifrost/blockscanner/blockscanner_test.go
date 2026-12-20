package blockscanner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	ckeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
)

func TestPackage(t *testing.T) { TestingT(t) }

var m *metrics.Metrics

type BlockScannerTestSuite struct {
	m      *metrics.Metrics
	bridge thorclient.ThorchainBridge
	cfg    config.BifrostClientConfiguration
	keys   *thorclient.Keys

	blockTime time.Duration
}

var _ = Suite(&BlockScannerTestSuite{})

func (s *BlockScannerTestSuite) SetUpSuite(c *C) {
	initMetricsOnce.Do(func() {
		var err error
		m, err = metrics.NewMetrics(config.BifrostMetricsConfiguration{
			Enabled:      false,
			ListenPort:   9090,
			ReadTimeout:  time.Second,
			WriteTimeout: time.Second,
			Chains:       common.Chains{common.ETHChain},
		})
		if err != nil {
			panic(err)
		}
	})
	c.Assert(m, NotNil)
	var err error
	thorchain.SetupConfigForTest()
	cfg := config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       "localhost",
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb := ckeys.NewInMemory(cdc)
	_, _, err = kb.NewMnemonic(cfg.SignerName, ckeys.English, cmd.THORChainHDPath, cfg.SignerPasswd, hd.Secp256k1)
	c.Assert(err, IsNil)

	s.cfg = cfg
	s.keys = thorclient.NewKeysWithKeybase(kb, cfg.SignerName, cfg.SignerPasswd)
	s.bridge, err = thorclient.NewThorchainBridge(s.cfg, s.m, s.keys)
	c.Assert(err, IsNil)
}

func (s *BlockScannerTestSuite) TearDownSuite(c *C) {
}

// testBlockTime is the THORChain block time the scanner tests run on. It paces
// the scan loop's paused-chain sleep, its mimir re-checks and the bridge's
// response cache; the mimir fixture halts the chain, so every Stop, rollback
// hand-off and cache expiry here waits out one block time. The tests assert
// loop progress and cache expiry, not the pace, and only hit the bridge's
// cached GETs (the uncached path's request deadline is one block time).
const testBlockTime = 10 * time.Millisecond

// SetUpTest shortens the THORChain block time for each test (see
// testBlockTime). Each test stops its scanner before TearDownTest restores the
// value.
func (s *BlockScannerTestSuite) SetUpTest(c *C) {
	s.blockTime = constants.ThorchainBlockTime
	constants.ThorchainBlockTime = testBlockTime
}

func (s *BlockScannerTestSuite) TearDownTest(c *C) {
	constants.ThorchainBlockTime = s.blockTime
}

func (s *BlockScannerTestSuite) TestNewBlockScanner(c *C) {
	mss := NewMockScannerStorage()
	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight: 1, // avoids querying thorchain for block height
	}, mss, nil, nil, DummyFetcher{})
	c.Check(cbs, IsNil)
	c.Check(err, NotNil)
	cbs, err = NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight: 1, // avoids querying thorchain for block height
	}, mss, nil, nil, DummyFetcher{})
	c.Check(cbs, IsNil)
	c.Check(err, NotNil)
	cbs, err = NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight: 1, // avoids querying thorchain for block height
	}, mss, m, s.bridge, DummyFetcher{})
	c.Check(cbs, NotNil)
	c.Check(err, IsNil)
}

func (s *BlockScannerTestSuite) TestStartBlockHeightOverridesPersistedPosition(c *C) {
	mss := NewMockScannerStorage()
	_ = mss.SetScanPos(9999)

	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight: 5000,
	}, mss, m, s.bridge, DummyFetcher{})
	c.Assert(err, IsNil)
	c.Assert(cbs, NotNil)

	txsQueue := make(chan types.TxIn, 1)
	feeQueue := make(chan common.NetworkFee, 1)
	cbs.Start(txsQueue, feeQueue, nil)

	c.Check(cbs.previousBlock, Equals, int64(5000))

	cbs.Stop()
}

const (
	blockBadResult  = `{ "jsonrpc": "2.0", "id": "", "result": { "block_meta": { "block_id": { "hash": "D063E5F1562F93D46FD4F01CA24813DD60B919D1C39CC34EF1DBB0EA07D0F7F8"1EB49C7042E5622189EDD4FA" } } } }`
	lastBlockResult = `[ { "chain": "ETH", "last_observed_in": 1, "last_signed_out": 1, "thorchain": 3 }]`
)

// pauseCheckCountingBridge counts the scan loop's chain-pause checks
// (IsChainPaused reads the THORChain height once per check), so a test can wait
// for the loop to make progress instead of sleeping.
type pauseCheckCountingBridge struct {
	thorclient.ThorchainBridge
	checks atomic.Int64
}

func (b *pauseCheckCountingBridge) GetBlockHeight() (int64, error) {
	b.checks.Add(1)
	return b.ThorchainBridge.GetBlockHeight()
}

// waitForPauseChecks waits until the scan loop has run n chain-pause checks.
// Checks are a THORChain block time apart, so n >= 2 means at least one full
// pass of the loop, through its paused sleep or its discover backoff.
func waitForPauseChecks(c *C, b *pauseCheckCountingBridge, n int64) {
	deadline := time.Now().Add(10 * time.Second)
	for b.checks.Load() < n {
		if time.Now().After(deadline) {
			c.Fatalf("scan loop ran %d chain-pause checks, want %d", b.checks.Load(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *BlockScannerTestSuite) TestBlockScanner(c *C) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.RequestURI, thorclient.MimirEndpoint):
			buf, err := os.ReadFile("../../test/fixtures/endpoints/mimir/mimir.json")
			c.Assert(err, IsNil)
			_, err = w.Write(buf)
			c.Assert(err, IsNil)
		case strings.HasPrefix(r.RequestURI, "/thorchain/lastblock"):
			// NOTE: weird pattern in GetBlockHeight uses first thorchain height.
			_, err := w.Write([]byte(`[
          {
            "chain": "NOOP",
            "lastobservedin": 0,
            "lastsignedout": 0,
            "thorchain": 0
          }
        ]`))
			c.Assert(err, IsNil)
		}
	})
	mss := NewMockScannerStorage()
	server := httptest.NewServer(h)
	defer server.Close()
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       server.Listener.Addr().String(),
		ChainRPC:        server.Listener.Addr().String(),
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}, s.m, s.keys)
	c.Assert(err, IsNil)

	counting := &pauseCheckCountingBridge{ThorchainBridge: bridge}
	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight:           1, // avoids querying thorchain for block height
		BlockScanProcessors:        1,
		HTTPRequestTimeout:         time.Second,
		HTTPRequestReadTimeout:     time.Second * 30,
		HTTPRequestWriteTimeout:    time.Second * 30,
		MaxHTTPRequestRetry:        3,
		BlockHeightDiscoverBackoff: time.Second,
		BlockRetryInterval:         time.Second,
		ChainID:                    common.ETHChain,
	}, mss, m, counting, DummyFetcher{})
	c.Check(cbs, NotNil)
	c.Check(err, IsNil)
	var counter int
	go func() {
		for item := range cbs.GetMessages() {
			_ = item
			counter++
		}
	}()
	globalChan := make(chan types.TxIn)
	nfChan := make(chan common.NetworkFee)
	cbs.Start(globalChan, nfChan, nil)
	waitForPauseChecks(c, counting, 2)
	cbs.Stop()
}

func (s *BlockScannerTestSuite) TestBadBlock(c *C) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.Logf("================>:%s", r.RequestURI)
		switch {
		case strings.HasPrefix(r.RequestURI, thorclient.MimirEndpoint):
			buf, err := os.ReadFile("../../test/fixtures/endpoints/mimir/mimir.json")
			c.Assert(err, IsNil)
			_, err = w.Write(buf)
			c.Assert(err, IsNil)
		case strings.HasPrefix(r.RequestURI, "/block"): // trying to get block
			if _, err := w.Write([]byte(blockBadResult)); err != nil {
				c.Error(err)
			}
		}
	})
	mss := NewMockScannerStorage()
	server := httptest.NewTLSServer(h)
	defer server.Close()
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       server.Listener.Addr().String(),
		ChainRPC:        server.Listener.Addr().String(),
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}, s.m, s.keys)
	c.Assert(err, IsNil)
	counting := &pauseCheckCountingBridge{ThorchainBridge: bridge}
	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight:           1, // avoids querying thorchain for block height
		BlockScanProcessors:        1,
		HTTPRequestTimeout:         time.Second,
		HTTPRequestReadTimeout:     time.Second * 30,
		HTTPRequestWriteTimeout:    time.Second * 30,
		MaxHTTPRequestRetry:        3,
		BlockHeightDiscoverBackoff: 10 * time.Millisecond,
		BlockRetryInterval:         time.Second,
		ChainID:                    common.ETHChain,
	}, mss, m, counting, DummyFetcher{})
	c.Check(cbs, NotNil)
	c.Check(err, IsNil)
	cbs.Start(make(chan types.TxIn), make(chan common.NetworkFee), nil)
	waitForPauseChecks(c, counting, 2)
	cbs.Stop()
}

func (s *BlockScannerTestSuite) TestBadConnection(c *C) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.RequestURI, thorclient.MimirEndpoint) {
			buf, err := os.ReadFile("../../test/fixtures/endpoints/mimir/mimir.json")
			c.Assert(err, IsNil)
			_, err = w.Write(buf)
			c.Assert(err, IsNil)
		}
	})
	mss := NewMockScannerStorage()
	server := httptest.NewServer(h)
	defer server.Close()
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       server.Listener.Addr().String(),
		ChainRPC:        server.Listener.Addr().String(),
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}, s.m, s.keys)
	c.Assert(err, IsNil)

	counting := &pauseCheckCountingBridge{ThorchainBridge: bridge}
	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight:           1, // avoids querying thorchain for block height
		BlockScanProcessors:        1,
		HTTPRequestTimeout:         time.Second,
		HTTPRequestReadTimeout:     time.Second,
		HTTPRequestWriteTimeout:    time.Second,
		MaxHTTPRequestRetry:        3,
		BlockHeightDiscoverBackoff: time.Second,
		BlockRetryInterval:         time.Second,
		ChainID:                    common.ETHChain,
	}, mss, m, counting, DummyFetcher{})
	c.Check(cbs, NotNil)
	c.Check(err, IsNil)
	cbs.Start(make(chan types.TxIn), make(chan common.NetworkFee), nil)
	waitForPauseChecks(c, counting, 2)
	cbs.Stop()
}

func (s *BlockScannerTestSuite) TestIsChainPaused(c *C) {
	mimirMap := map[string]int{
		"HaltETHChain":         0,
		"SolvencyHaltETHChain": 0,
		"HaltChainGlobal":      0,
		"NodePauseChainGlobal": 0,
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.Logf("================>:%s", r.RequestURI)
		switch {
		case strings.HasPrefix(r.RequestURI, thorclient.LastBlockEndpoint):
			if _, err := w.Write([]byte(lastBlockResult)); err != nil {
				c.Error(err)
			}
		case strings.HasPrefix(r.RequestURI, thorclient.MimirEndpoint):
			parts := strings.Split(r.RequestURI, "/key/")
			mimirKey := parts[1]

			mimirValue := 0
			if val, found := mimirMap[mimirKey]; found {
				mimirValue = val
			}

			if _, err := w.Write([]byte(strconv.Itoa(mimirValue))); err != nil {
				c.Error(err)
			}
		}
	})

	// setup scanner
	mss := NewMockScannerStorage()
	server := httptest.NewServer(h)
	defer server.Close()
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       server.Listener.Addr().String(),
		ChainRPC:        server.Listener.Addr().String(),
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}, s.m, s.keys)
	c.Assert(err, IsNil)

	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight:           1, // avoids querying thorchain for block height
		BlockScanProcessors:        1,
		HTTPRequestTimeout:         time.Second,
		HTTPRequestReadTimeout:     time.Second * 30,
		HTTPRequestWriteTimeout:    time.Second * 30,
		MaxHTTPRequestRetry:        3,
		BlockHeightDiscoverBackoff: time.Second,
		BlockRetryInterval:         time.Second,
		ChainID:                    common.ETHChain,
	}, mss, m, bridge, DummyFetcher{})
	c.Check(cbs, NotNil)
	c.Check(err, IsNil)

	// Should not be paused
	isHalted, err := IsChainPaused(cbs.cfg, cbs.logger, cbs.thorchainBridge, new(int64))
	c.Assert(err, IsNil)
	c.Assert(isHalted, Equals, false)

	// Setting Halt<chain>Chain should pause
	mimirMap["HaltETHChain"] = 2
	// Wait for one block's time so as to replace the cache with an updated query.
	time.Sleep(constants.ThorchainBlockTime)
	isHalted, err = IsChainPaused(cbs.cfg, cbs.logger, cbs.thorchainBridge, new(int64))
	c.Assert(err, IsNil)
	c.Assert(isHalted, Equals, true)
	mimirMap["HaltETHChain"] = 0

	// Setting SolvencyHalt<chain>Chain should pause
	mimirMap["SolvencyHaltETHChain"] = 2
	// Wait for one block's time so as to replace the cache with an updated query.
	time.Sleep(constants.ThorchainBlockTime)
	isHalted, err = IsChainPaused(cbs.cfg, cbs.logger, cbs.thorchainBridge, new(int64))
	c.Assert(err, IsNil)
	c.Assert(isHalted, Equals, true)
	mimirMap["SolvencyHaltETHChain"] = 0

	// Setting HaltChainGlobal should pause
	mimirMap["HaltChainGlobal"] = 2
	// Wait for one block's time so as to replace the cache with an updated query.
	time.Sleep(constants.ThorchainBlockTime)
	isHalted, err = IsChainPaused(cbs.cfg, cbs.logger, cbs.thorchainBridge, new(int64))
	c.Assert(err, IsNil)
	c.Assert(isHalted, Equals, true)
	mimirMap["HaltChainGlobal"] = 0

	// Setting NodePauseChainGlobal should pause
	mimirMap["NodePauseChainGlobal"] = 4 // node pause only halts for an hour, so pause height needs to be larger than thor height
	// Wait for one block's time so as to replace the cache with an updated query.
	time.Sleep(constants.ThorchainBlockTime)
	isHalted, err = IsChainPaused(cbs.cfg, cbs.logger, cbs.thorchainBridge, new(int64))
	c.Assert(err, IsNil)
	c.Assert(isHalted, Equals, true)
}

func (s *BlockScannerTestSuite) TestRollbackScanner(c *C) {
	// Define test variables
	lastObservedHeight := int64(100)
	startBlockHeight := lastObservedHeight + 20 // We're ahead of the last observed height

	// Mock HTTP responses
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.Logf("Test request URI: %s", r.RequestURI)
		switch {
		case strings.HasPrefix(r.RequestURI, thorclient.MimirEndpoint):
			buf, err := os.ReadFile("../../test/fixtures/endpoints/mimir/mimir.json")
			c.Assert(err, IsNil)
			_, err = w.Write(buf)
			c.Assert(err, IsNil)
		case strings.HasPrefix(r.RequestURI, "/thorchain/lastblock"):
			// Return last observed height for ETH chain
			resp := fmt.Sprintf(`[{"chain": "ETH", "last_observed_in": %d, "last_signed_out": 0, "thorchain": 150}]`, lastObservedHeight)
			_, err := w.Write([]byte(resp))
			c.Assert(err, IsNil)
		case strings.HasPrefix(r.RequestURI, "/thorchain/constants"):
			// Return constants used in rollback calculation - note integers WITHOUT quotes
			resp := `{"int_64_values": {"ObservationDelayFlexibility": 10, "ThorchainBlockTime": 6000000000}}`
			_, err := w.Write([]byte(resp))
			c.Assert(err, IsNil)
		}
	})

	// Setup scanner with mock storage and bridge
	mss := NewMockScannerStorage()
	server := httptest.NewServer(h)
	defer server.Close()

	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       server.Listener.Addr().String(),
		ChainRPC:        server.Listener.Addr().String(),
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: ".",
	}, s.m, s.keys)
	c.Assert(err, IsNil)

	// Create block scanner with initial position higher than where we'll rollback to
	cbs, err := NewBlockScanner(config.BifrostBlockScannerConfiguration{
		StartBlockHeight:           startBlockHeight,
		BlockScanProcessors:        1,
		HTTPRequestTimeout:         time.Second,
		HTTPRequestReadTimeout:     time.Second * 30,
		HTTPRequestWriteTimeout:    time.Second * 30,
		MaxHTTPRequestRetry:        3,
		BlockHeightDiscoverBackoff: time.Second,
		BlockRetryInterval:         time.Second,
		ChainID:                    common.ETHChain,
	}, mss, m, bridge, DummyFetcher{})
	c.Assert(err, IsNil)

	// Set the scanner's current position to be ahead
	atomic.StoreInt64(&cbs.previousBlock, startBlockHeight)
	err = mss.SetScanPos(startBlockHeight)
	c.Assert(err, IsNil)

	// Verify initial position
	c.Assert(cbs.PreviousHeight(), Equals, startBlockHeight)

	// Start scanner
	globalChan := make(chan types.TxIn)
	nfChan := make(chan common.NetworkFee)
	cbs.Start(globalChan, nfChan, nil)
	defer cbs.Stop()

	// Call rollback
	err = cbs.RollbackToLastObserved()
	c.Assert(err, IsNil)

	// rollbackChan is unbuffered and the scan loop applies a rollback before it
	// receives the next one, so a repeat request returns only once the first has
	// been applied. At the same target the repeat is a no-op.
	c.Assert(cbs.RollbackToLastObserved(), IsNil)

	// Verify rollback occurred
	currentHeight := cbs.PreviousHeight()
	c.Assert(currentHeight < startBlockHeight, Equals, true, Commentf("Expected height < %d, got %d", startBlockHeight, currentHeight))
	c.Assert(currentHeight <= lastObservedHeight, Equals, true, Commentf("Expected height <= %d, got %d", lastObservedHeight, currentHeight))

	// Verify storage was updated as well
	pos, err := mss.GetScanPos()
	c.Assert(err, IsNil)
	c.Assert(pos, Equals, currentHeight)

	// Test edge case: current height already below rollback height
	// Set the scanner to a height below the last observed
	lowerHeight := lastObservedHeight - 50
	atomic.StoreInt64(&cbs.previousBlock, lowerHeight)
	err = mss.SetScanPos(lowerHeight)
	c.Assert(err, IsNil)

	// Call rollback again
	err = cbs.RollbackToLastObserved()
	c.Assert(err, IsNil)

	// Wait for that rollback to be applied (see above)
	c.Assert(cbs.RollbackToLastObserved(), IsNil)

	// Verify height didn't change (since we were already below the rollback point)
	c.Assert(cbs.PreviousHeight(), Equals, lowerHeight, Commentf("Height should not change when already below rollback point"))

	// Verify storage wasn't modified
	pos, err = mss.GetScanPos()
	c.Assert(err, IsNil)
	c.Assert(pos, Equals, lowerHeight)
}
