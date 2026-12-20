package tron

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron/api"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type recoverySolvencyBridge struct {
	thorclient.ThorchainBridge
	asgards ttypes.Vaults
}

func (*recoverySolvencyBridge) GetMimir(string) (int64, error)                     { return -1, nil }
func (*recoverySolvencyBridge) GetBlockHeight() (int64, error)                     { return 1000, nil }
func (*recoverySolvencyBridge) GetNetworkFee(common.Chain) (uint64, uint64, error) { return 1, 1, nil }

func (b *recoverySolvencyBridge) GetAsgards() (ttypes.Vaults, error) { return b.asgards, nil }
func (*recoverySolvencyBridge) FetchNodeStatus() (ttypes.NodeStatus, error) {
	return ttypes.NodeStatus_Active, nil
}

type recoverySolvencyAttester chan common.Solvency

func (a recoverySolvencyAttester) AttestSolvency(_ context.Context, solvency common.Solvency) error {
	a <- solvency
	return nil
}

func TestTRONSolvencyAfterReceiptRecovery(t *testing.T) {
	const height int64 = 100
	const address = "41b8c702bc7c186ad437b798dae8c61727d3c69a85"
	vaultAddress, err := api.ConvertAddress(address)
	if err != nil {
		t.Fatal(err)
	}
	txID := strings.Repeat("a", 64)
	var tip, failedReceipts atomic.Int64
	var receiptReady atomic.Bool
	tip.Store(height - 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wallet/getnowblock":
			_, _ = fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":%d}}}`, tip.Load()+ConfirmationBlocks)
		case "/wallet/getblockbynum":
			var request struct {
				Num int64 `json:"num"`
			}
			if decodeErr := json.NewDecoder(r.Body).Decode(&request); decodeErr != nil {
				http.Error(w, decodeErr.Error(), 400)
				return
			}
			if request.Num != height {
				_, _ = fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":%d}}}`, request.Num)
				return
			}
			_, _ = fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":100,"timestamp":1000}},"transactions":[{"txID":%q,"raw_data":{"contract":[{"type":"TransferContract","parameter":{"value":{"owner_address":%q,"to_address":%q,"amount":5000000}}}]},"ret":[{"contractRet":"SUCCESS"}]}]}`, txID, address, address)
		case "/wallet/gettransactioninfobyid":
			if !receiptReady.Load() {
				failedReceipts.Add(1)
				_, _ = fmt.Fprint(w, `{"Error":"receipt unavailable"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"blockNumber":100,"fee":700}`, txID)
		case "/wallet/getaccount":
			_, _ = fmt.Fprint(w, `{"balance":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	vault := ttypes.Vault{PubKey: ttypes.GetRandomPubKey(), Coins: common.NewCoins(common.NewCoin(common.TRXAsset, cosmos.NewUint(common.One)))}
	bridge := &recoverySolvencyBridge{asgards: ttypes.Vaults{vault}}
	scanner := &TronBlockScanner{
		config: config.BifrostBlockScannerConfiguration{ChainID: common.TRONChain, ObservationFlexibilityBlocks: 3},
		logger: zerolog.Nop(), api: api.NewTronApi(server.URL, time.Second),
		pubkeyMgr: receiptRetryVaultValidator{MockPoolAddressValidator: pubkeymanager.NewMockPoolAddressValidator(), address: vaultAddress},
	}
	reports := make(recoverySolvencyAttester, 4)
	client := &TronClient{
		logger: zerolog.Nop(), config: config.BifrostChainConfiguration{ChainID: common.TRONChain}, chainId: common.TRONChain.String(),
		tronScanner: scanner, bridge: bridge, api: scanner.api,
	}
	shared, err := blockscanner.NewBlockScanner(config.BifrostBlockScannerConfiguration{
		ChainID: common.TRONChain, StartBlockHeight: height - 2, BlockHeightDiscoverBackoff: time.Millisecond,
	}, blockscanner.NewMockScannerStorage(), &metrics.Metrics{}, bridge, scanner)
	if err != nil {
		t.Fatal(err)
	}
	client.blockScanner = shared
	stopper := make(chan struct{})
	var wg sync.WaitGroup
	dispatcher := reporter.NewDispatcher(map[common.Chain]reporter.ChainClient{common.TRONChain: client}, nil, bridge, reports, nil, stopper, &wg)
	shared.Start(make(chan stypes.TxIn, 4), make(chan common.NetworkFee, 4), dispatcher)
	defer func() { shared.Stop(); close(stopper); wg.Wait() }()
	wait := func(ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !ready() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !ready() {
			t.Fatal("scanner did not reach expected state")
		}
	}
	wait(func() bool { return shared.PreviousHeight() == height-1 && shared.IsHealthy() })
	// Fresh reporters first check the preceding canonical cadence boundary.
	// Drain that baseline before introducing the unavailable block or receipt.
	select {
	case baseline := <-reports:
		if baseline.Height != 90-19 {
			t.Fatalf("unexpected initial report height: %d", baseline.Height)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("initial solvency report did not complete")
	}
	tip.Store(height)
	wait(func() bool { return failedReceipts.Load() >= 3 && !shared.IsHealthy() })
	if shared.PreviousHeight() != height-1 || len(reports) != 0 {
		t.Fatal("failed receipt advanced scanner or emitted solvency")
	}
	receiptReady.Store(true)
	wait(func() bool { return shared.PreviousHeight() == height && shared.IsHealthy() })
	select {
	case report := <-reports:
		if report.Height != height-19 || !report.PubKey.Equals(vault.PubKey) || !report.Chain.Equals(common.TRONChain) {
			t.Fatalf("unexpected insolvency report: %+v", report)
		}
		if !report.Coins.GetCoin(common.TRXAsset).Amount.LT(vault.Coins.GetCoin(common.TRXAsset).Amount) {
			t.Fatal("fixture must be insolvent")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("successful receipt retry skipped insolvency report")
	}
	if len(reports) != 0 {
		t.Fatal("duplicate solvency report")
	}
	// FetchTxs can also run in a prefetch worker. It must not report on its own.
	if _, err := scanner.FetchTxs(height, height); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 0 {
		t.Fatal("FetchTxs still reports outside the ordered loop")
	}
}

// A scan lagging the chain still labels TRON reports from the chain height, as
// develop did: the balance is read at the latest state, so labelling it with
// the scanned block's older bucket would make THORChain discard it as stale.
func TestTRONSolvencyLabelsLaggingScanFromChainHeight(t *testing.T) {
	checkTRONScanLag(t, 1089, 1100, 1089)
}

// The first block is just inside the scan-lag limit at fetch time. The tip
// advances during its fetch, so only the following block may report.
func TestTRONSolvencyRechecksScanLagWhenTipAdvances(t *testing.T) {
	checkTRONScanLag(t, 1060, 1101, 1061)
}

func checkTRONScanLag(t *testing.T, firstBlock, tipAfterFetch, wantFirstRead int64) {
	t.Helper()
	const chainHeight int64 = 1100
	var tip atomic.Int64
	tip.Store(chainHeight)
	var sharedScanner atomic.Pointer[blockscanner.BlockScanner]
	firstRead := make(chan int64, 1)
	var recordFirstRead sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wallet/getnowblock":
			_, _ = fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":%d}}}`, tip.Load()+ConfirmationBlocks)
		case "/wallet/getblockbynum":
			var request struct {
				Num int64 `json:"num"`
			}
			if decodeErr := json.NewDecoder(r.Body).Decode(&request); decodeErr != nil {
				http.Error(w, decodeErr.Error(), 400)
				return
			}
			if request.Num == firstBlock {
				tip.Store(tipAfterFetch)
			}
			_, _ = fmt.Fprintf(w, `{"block_header":{"raw_data":{"number":%d,"timestamp":1000}}}`, request.Num)
		case "/wallet/getaccount":
			recordFirstRead.Do(func() { firstRead <- sharedScanner.Load().PreviousHeight() })
			_, _ = fmt.Fprint(w, `{"balance":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	vault := ttypes.Vault{PubKey: ttypes.GetRandomPubKey(), Coins: common.NewCoins(common.NewCoin(common.TRXAsset, cosmos.NewUint(common.One)))}
	bridge := &recoverySolvencyBridge{asgards: ttypes.Vaults{vault}}
	scanner := &TronBlockScanner{
		config: config.BifrostBlockScannerConfiguration{ChainID: common.TRONChain},
		logger: zerolog.Nop(), api: api.NewTronApi(server.URL, time.Second),
		pubkeyMgr: pubkeymanager.NewMockPoolAddressValidator(),
	}
	reports := make(recoverySolvencyAttester, 4)
	// The reporter allows the same 40-block scan lag as the block scanner.
	client := &TronClient{
		logger: zerolog.Nop(), chainId: common.TRONChain.String(),
		config: config.BifrostChainConfiguration{
			ChainID:      common.TRONChain,
			BlockScanner: config.BifrostBlockScannerConfiguration{ObservationFlexibilityBlocks: 40},
		},
		tronScanner: scanner, bridge: bridge, api: scanner.api,
	}
	shared, err := blockscanner.NewBlockScanner(config.BifrostBlockScannerConfiguration{
		ChainID: common.TRONChain, StartBlockHeight: firstBlock - 1, ObservationFlexibilityBlocks: 40,
		MaxHealthyLag:              10 * time.Minute,
		BlockHeightDiscoverBackoff: time.Millisecond,
	}, blockscanner.NewMockScannerStorage(), &metrics.Metrics{}, bridge, scanner)
	if err != nil {
		t.Fatal(err)
	}
	client.blockScanner = shared
	sharedScanner.Store(shared)
	stopper := make(chan struct{})
	var wg sync.WaitGroup
	dispatcher := reporter.NewDispatcher(map[common.Chain]reporter.ChainClient{common.TRONChain: client}, nil, bridge, reports, nil, stopper, &wg)
	shared.Start(make(chan stypes.TxIn, 16), make(chan common.NetworkFee, 16), dispatcher)
	defer func() { shared.Stop(); close(stopper); wg.Wait() }()

	select {
	case report := <-reports:
		if want := chainHeight - 19; report.Height != want {
			t.Fatalf("report height = %d, want %d from the chain height's bucket", report.Height, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lagging scan sent no solvency report")
	}
	select {
	case got := <-firstRead:
		if got != wantFirstRead {
			t.Fatalf("first vault read at scanned height %d, want %d", got, wantFirstRead)
		}
	default:
		t.Fatal("reported without a vault read")
	}
	select {
	case extra := <-reports:
		t.Fatalf("unexpected second solvency report at height %d", extra.Height)
	case <-time.After(200 * time.Millisecond):
	}
}
