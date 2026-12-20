package reporter

import (
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ctypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// heldReadClient answers GetVaultAccount from per-vault accounts and errors.
// Each read is held until hold reads are in flight at once, or wait has
// passed, so reads made one at a time never reach hold. It records the most
// reads it saw in flight and the height each read asked for.
type heldReadClient struct {
	*mockChainClient
	vaultAccounts map[string]common.Account
	vaultErrors   map[string]error
	hold          int64
	wait          time.Duration
	inFlight      atomic.Int64
	maxSeen       atomic.Int64
	mu            sync.Mutex
	heights       []int64
}

func (h *heldReadClient) GetVaultAccount(vault ctypes.Vault, height *big.Int) (common.Account, error) {
	h.mu.Lock()
	h.heights = append(h.heights, height.Int64())
	h.mu.Unlock()
	n := h.inFlight.Add(1)
	defer h.inFlight.Add(-1)
	for seen := h.maxSeen.Load(); n > seen && !h.maxSeen.CompareAndSwap(seen, n); seen = h.maxSeen.Load() {
	}
	deadline := time.Now().Add(h.wait)
	for h.inFlight.Load() < h.hold && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err, ok := h.vaultErrors[vault.PubKey.String()]; ok {
		return common.Account{}, err
	}
	return h.vaultAccounts[vault.PubKey.String()], nil
}

// newHeldReadClient makes n vaults of 1000 units of chain's gas asset each.
// The client holds i+1 units for vault i, so every vault is insolvent and
// reported, each with its own balance.
func newHeldReadClient(chain common.Chain, n int, hold int64, wait time.Duration) (*heldReadClient, ctypes.Vaults) {
	client := &heldReadClient{
		mockChainClient: &mockChainClient{
			chain:                 chain,
			blockScannerIsHealthy: true,
			gas:                   cosmos.NewUint(1),
			cfg: config.BifrostChainConfiguration{
				SolvencyBlocks: 10,
				BlockScanner: config.BifrostBlockScannerConfiguration{
					ObservationFlexibilityBlocks: 10,
				},
			},
			chainHeight: 120,
		},
		vaultAccounts: map[string]common.Account{},
		vaultErrors:   map[string]error{},
		hold:          hold,
		wait:          wait,
	}
	gasAsset := chain.GetGasAsset()
	var vaults ctypes.Vaults
	for i := range n {
		vault := ctypes.Vault{
			PubKey: ctypes.GetRandomPubKey(),
			Coins:  common.NewCoins(common.NewCoin(gasAsset, cosmos.NewUint(1000*common.One))),
		}
		client.vaultAccounts[vault.PubKey.String()] = common.Account{
			Coins: common.NewCoins(common.NewCoin(gasAsset, cosmos.NewUint(uint64(i+1)*common.One))),
		}
		vaults = append(vaults, vault)
	}
	return client, vaults
}

func collectHeldReads(c *C, client ChainClient, vaults ctypes.Vaults) ReportBatch {
	bridge := &thorMockBridge{}
	bridge.getAsgardsFunc = func() (ctypes.Vaults, error) { return vaults, nil }
	batch, err := newSolvencyReporter(client, bridge).Collect(fromBlockScanner, 120)
	c.Assert(err, IsNil)
	return batch
}

// checkHeldReport checks msg reports vault at height 120 with units of the
// chain's gas asset.
func checkHeldReport(c *C, solvency common.Solvency, chain common.Chain, vault ctypes.Vault, units uint64) {
	c.Check(solvency.Chain, Equals, chain)
	c.Check(solvency.PubKey.Equals(vault.PubKey), Equals, true, Commentf("report for %s, want %s", solvency.PubKey, vault.PubKey))
	c.Check(solvency.Height, Equals, int64(120))
	c.Check(solvency.Coins.GetCoin(chain.GetGasAsset()).Amount.Equal(cosmos.NewUint(units*common.One)), Equals, true,
		Commentf("vault %s: %s", vault.PubKey, solvency.Coins))
}

func (s *SolvencySuite) TestCollectReadsVaultsConcurrently(c *C) {
	client, vaults := newHeldReadClient(common.BTCChain, 4, 4, time.Second)
	batch := collectHeldReads(c, client, vaults)

	// Every read waits up to 1 s for the others, so a goroutine that starts late
	// on a loaded runner can still miss the rest; any overlap shows concurrency.
	c.Check(client.maxSeen.Load() > 1, Equals, true, Commentf("want vault reads in flight together, saw at most %d", client.maxSeen.Load()))
	c.Check(client.heights, DeepEquals, []int64{120, 120, 120, 120})
	c.Assert(batch, HasLen, len(vaults))
	for i, msg := range batch {
		checkHeldReport(c, msg, common.BTCChain, vaults[i], uint64(i+1))
	}
}

func (s *SolvencySuite) TestCollectVaultReadConcurrencyIsCapped(c *C) {
	// Reads are held until every vault's read is in flight, which only an
	// uncapped Collect reaches; a capped one waits out each hold instead.
	n := solvencyReadConcurrency + 2
	client, vaults := newHeldReadClient(common.BTCChain, n, int64(n), 250*time.Millisecond)
	batch := collectHeldReads(c, client, vaults)

	seen := client.maxSeen.Load()
	c.Check(seen <= int64(solvencyReadConcurrency), Equals, true, Commentf("saw %d reads at once, want at most %d", seen, solvencyReadConcurrency))
	c.Check(seen > 1, Equals, true, Commentf("want vault reads in flight together, saw at most %d", seen))
	c.Assert(batch, HasLen, len(vaults))
	for i, msg := range batch {
		checkHeldReport(c, msg, common.BTCChain, vaults[i], uint64(i+1))
	}
}

func (s *SolvencySuite) TestCollectReadFailureSkipsOnlyThatVault(c *C) {
	client, vaults := newHeldReadClient(common.BTCChain, 3, 3, time.Second)
	client.vaultErrors[vaults[1].PubKey.String()] = fmt.Errorf("unavailable")
	batch := collectHeldReads(c, client, vaults)

	c.Assert(batch, HasLen, 2, Commentf("the failed vault is skipped"))
	checkHeldReport(c, batch[0], common.BTCChain, vaults[0], 1)
	checkHeldReport(c, batch[1], common.BTCChain, vaults[2], 3)
}

// limitedReadClient caps its own solvency reads with SolvencyReadLimiter.
type limitedReadClient struct {
	*heldReadClient
	limit int
}

func (l *limitedReadClient) SolvencyReadConcurrency() int { return l.limit }

func (s *SolvencySuite) TestCollectHonoursTheClientsReadLimit(c *C) {
	// A limit of 0 or less still reads, one vault at a time.
	for _, limit := range []int{1, 0} {
		held, vaults := newHeldReadClient(common.XMRChain, 3, 2, 200*time.Millisecond)
		client := &limitedReadClient{heldReadClient: held, limit: limit}
		batch := collectHeldReads(c, client, vaults)

		c.Check(held.maxSeen.Load(), Equals, int64(1), Commentf("limit %d: want vaults read one at a time", limit))
		c.Assert(batch, HasLen, len(vaults))
		for i, msg := range batch {
			checkHeldReport(c, msg, common.XMRChain, vaults[i], uint64(i+1))
		}
	}
}

// batchReadClient reads every vault in one GetVaultAccounts call. It answers
// from per-vault accounts and errors and records each call's vaults and
// height. GetVaultAccount is heldReadClient's, which records its heights.
type batchReadClient struct {
	*heldReadClient
	calls   int
	vaults  []ctypes.Vaults
	heights []int64
	// short drops the last account and error, as a broken reader might.
	short bool
}

func (b *batchReadClient) GetVaultAccounts(vaults ctypes.Vaults, height *big.Int) ([]common.Account, []error) {
	b.calls++
	b.vaults = append(b.vaults, vaults)
	b.heights = append(b.heights, height.Int64())
	accounts := make([]common.Account, len(vaults))
	readErrs := make([]error, len(vaults))
	for i, vault := range vaults {
		accounts[i] = b.vaultAccounts[vault.PubKey.String()]
		readErrs[i] = b.vaultErrors[vault.PubKey.String()]
	}
	if b.short {
		return accounts[:len(accounts)-1], readErrs[:len(readErrs)-1]
	}
	return accounts, readErrs
}

func (s *SolvencySuite) TestCollectReadsEveryVaultInOneCallWhenTheClientCan(c *C) {
	held, vaults := newHeldReadClient(common.ETHChain, 3, 0, 0)
	held.vaultErrors[vaults[1].PubKey.String()] = fmt.Errorf("unavailable")
	client := &batchReadClient{heldReadClient: held}
	// A vault with no ETH funds is left out of the read, as before.
	other := ctypes.Vault{
		PubKey: ctypes.GetRandomPubKey(),
		Coins:  common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(common.One))),
	}
	batch := collectHeldReads(c, client, append(ctypes.Vaults{other}, vaults...))

	c.Assert(client.calls, Equals, 1)
	c.Check(client.heights, DeepEquals, []int64{120})
	c.Check(client.vaults[0], DeepEquals, vaults)
	c.Check(held.heights, HasLen, 0, Commentf("no vault is read alone"))
	c.Assert(batch, HasLen, 2, Commentf("the failed vault is skipped"))
	checkHeldReport(c, batch[0], common.ETHChain, vaults[0], 1)
	checkHeldReport(c, batch[1], common.ETHChain, vaults[2], 3)
}

func (s *SolvencySuite) TestCollectSkipsEveryVaultWhenTheBatchIsMisaligned(c *C) {
	held, vaults := newHeldReadClient(common.ETHChain, 3, 0, 0)
	client := &batchReadClient{heldReadClient: held, short: true}
	bridge := &thorMockBridge{}
	bridge.getAsgardsFunc = func() (ctypes.Vaults, error) { return vaults, nil }
	reporter := newSolvencyReporter(client, bridge)

	batch, err := reporter.Collect(fromBlockScanner, 120)
	c.Assert(err, IsNil)

	// Accounts that can't be matched to their vaults are not reported, and
	// the round is retried as if every read had failed.
	c.Check(batch, HasLen, 0)
	c.Check(reporter.getLastSolvencyAttemptHeight(), Equals, int64(0))
}

func (s *SolvencySuite) TestCollectKeepsTheDefaultCapOverAHigherClientLimit(c *C) {
	// Reads are held until every vault's read is in flight, which only a read
	// above the default cap reaches.
	n := solvencyReadConcurrency + 2
	held, vaults := newHeldReadClient(common.BTCChain, n, int64(n), 250*time.Millisecond)
	client := &limitedReadClient{heldReadClient: held, limit: 100}
	batch := collectHeldReads(c, client, vaults)

	seen := held.maxSeen.Load()
	c.Check(seen <= int64(solvencyReadConcurrency), Equals, true, Commentf("saw %d reads at once, want at most %d", seen, solvencyReadConcurrency))
	c.Assert(batch, HasLen, len(vaults))
}
