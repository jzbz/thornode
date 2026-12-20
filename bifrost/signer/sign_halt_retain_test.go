package signer

import (
	"errors"
	"strings"

	"github.com/rs/zerolog/log"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

var errMimirUnavailable = errors.New("mimir unavailable")

// haltRetainSigner builds a signer with a real store and a chain client that
// counts SignTx calls. The default signing window is 300 blocks with a
// 100-block reschedule buffer, so an item is stale after 200 blocks.
func haltRetainSigner(c *C, height int64, mimirs map[string]int64) (*Signer, *mockSignBridge, *signCountChainClient) {
	bridge := &mockSignBridge{
		blockHeight: height,
		constants: map[string]int64{
			constants.SigningTransactionPeriod.String(): 300,
			constants.ChurnInterval.String():            43200,
		},
		mimirs: mimirs,
	}
	client := &signCountChainClient{MockChainClient: &MockChainClient{}}
	storage, err := NewSignerStore("", config.LevelDBOptions{}, "")
	c.Assert(err, IsNil)
	sign := &Signer{
		storage:           storage,
		logger:            log.With().Str("module", "test").Logger(),
		cfg:               config.Bifrost{Signer: config.BifrostSignerConfiguration{RescheduleBufferBlocks: 100}},
		thorchainBridge:   bridge,
		constantsProvider: NewConstantsProvider(bridge),
		chains:            map[common.Chain]chainclients.ChainClient{common.ETHChain: client},
		pubkeyMgr:         pubkeymanager.NewMockPoolAddressValidator(),
		m:                 GetMetricForTest(c),
	}
	return sign, bridge, client
}

func haltRetainItem(c *C, height int64, memo string) TxOutStoreItem {
	vaultPubKey, err := common.NewPubKey(pubkeymanager.MockPubkey)
	c.Assert(err, IsNil)
	return TxOutStoreItem{
		TxOutItem: types.TxOutItem{
			Chain:       common.ETHChain,
			VaultPubKey: vaultPubKey,
			ToAddress:   "0x90f2b1ae50e6018230e90a33f98c7844a0ab635a",
			Coins:       common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))},
			Memo:        memo,
		},
		Height: height,
	}
}

// An item processed under HALTSIGNING or HaltSigning<Chain> stays in the store
// and signs on the first pass after the halt lifts. Before this change it was
// removed as if broadcast, and THORChain had to reschedule it.
func (s *SignCoverageSuite) TestProcessTransaction_SigningHaltRetainsItem(c *C) {
	for _, mimirs := range []map[string]int64{
		{"HALTSIGNING": 50},
		{"HaltSigningETH": 50},
	} {
		for _, memo := range []string{outboundHaltOutMemo, mem.NewMigrateMemo(90).String()} {
			sign, bridge, client := haltRetainSigner(c, 100, mimirs)
			item := haltRetainItem(c, 90, memo)
			c.Assert(sign.storage.Set(item), IsNil)

			for i := 0; i < 3; i++ {
				sign.processTransaction(item)
			}
			comment := Commentf("mimirs %v memo %q", mimirs, memo)
			c.Assert(sign.storage.List(), HasLen, 1, comment)
			c.Assert(client.signs, Equals, 0, comment)

			bridge.mimirs = map[string]int64{}
			sign.processTransaction(item)
			c.Assert(client.signs, Equals, 1, comment)
			c.Assert(sign.storage.List(), HasLen, 0, comment)
			c.Assert(sign.storage.Close(), IsNil)
		}
	}
}

// A halt scheduled for a later height does not hold the item.
func (s *SignCoverageSuite) TestProcessTransaction_FutureSigningHaltSigns(c *C) {
	sign, _, client := haltRetainSigner(c, 100, map[string]int64{"HaltSigningETH": 101})
	item := haltRetainItem(c, 90, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Assert(client.signs, Equals, 1)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// The stale check still runs first: a halted item past its signing window is
// discarded, as before, because THORChain reschedules it.
func (s *SignCoverageSuite) TestProcessTransaction_StaleHaltedItemDiscarded(c *C) {
	sign, _, client := haltRetainSigner(c, 400, map[string]int64{"HaltSigningETH": 50})
	item := haltRetainItem(c, 90, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Assert(client.signs, Equals, 0)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// HaltOutbound keeps its existing drop (!5337): an external item it blocks is
// discarded, so it cannot hold the vault/chain lane in front of a MIGRATE.
func (s *SignCoverageSuite) TestProcessTransaction_HaltOutboundStillDiscards(c *C) {
	sign, bridge, client := haltRetainSigner(c, 100, map[string]int64{"HaltOutboundETH": 50})
	bridge.asgards = nil
	item := haltRetainItem(c, 90, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Assert(client.signs, Equals, 0)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// signingHalted reads the halt at the current height and answers true only on
// a positive reading.
func (s *SignCoverageSuite) TestSigningHalted(c *C) {
	for _, tc := range []struct {
		mimirs map[string]int64
		want   bool
	}{
		{map[string]int64{}, false},
		{map[string]int64{"HALTSIGNING": 100}, true},
		{map[string]int64{"HaltSigningETH": 100}, true},
		{map[string]int64{"HaltSigningETH": 101}, false},
		{map[string]int64{"HaltSigningBTC": 50}, false},
	} {
		sign, _, _ := haltRetainSigner(c, 100, tc.mimirs)
		halted, known := sign.signingHalted(common.ETHChain, 100)
		c.Check(halted, Equals, tc.want, Commentf("mimirs %v", tc.mimirs))
		c.Check(known, Equals, true, Commentf("mimirs %v", tc.mimirs))
		c.Assert(sign.storage.Close(), IsNil)
	}

	sign, bridge, _ := haltRetainSigner(c, 100, map[string]int64{"HALTSIGNING": 50})
	bridge.mimirErr = errMimirUnavailable
	halted, known := sign.signingHalted(common.ETHChain, 100)
	c.Check(halted, Equals, false)
	c.Check(known, Equals, false)
	c.Assert(sign.storage.Close(), IsNil)
}

// End to end through the pipeline: during a halt nothing spawns, a fresh item
// and a MIGRATE inside its lifetime are kept, an item past its window is
// dropped (THORChain has rescheduled it), and once the halt lifts the kept
// items sign oldest first.
func (s *SignCoverageSuite) TestSpawnSignings_SigningHaltKeepsFreshDropsStale(c *C) {
	sign, bridge, client := haltRetainSigner(c, 400, map[string]int64{"HaltSigningETH": 50})
	bridge.vault.Status = ttypes.VaultStatus_ActiveVault
	stale := haltRetainItem(c, 100, outboundHaltOutMemo)
	fresh := haltRetainItem(c, 350, "OUT:"+strings.Repeat("B", 64))
	migrate := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	for _, item := range []TxOutStoreItem{stale, fresh, migrate} {
		c.Assert(sign.storage.Set(item), IsNil)
	}
	p, err := newPipeline(10)
	c.Assert(err, IsNil)

	for i := 0; i < 3; i++ {
		p.SpawnSignings(sign, bridge)
		p.Wait()
	}
	c.Assert(client.signs, Equals, 0)
	kept := sign.storage.List()
	c.Assert(kept, HasLen, 2)
	for _, item := range kept {
		c.Check(item.Key() == stale.Key(), Equals, false)
	}

	bridge.mimirs = map[string]int64{}
	p.SpawnSignings(sign, bridge)
	p.Wait()
	c.Assert(client.signs, Equals, 1)
	c.Assert(sign.storage.List(), HasLen, 1)
	c.Assert(sign.storage.List()[0].Key(), Equals, fresh.Key())
	p.SpawnSignings(sign, bridge)
	p.Wait()
	c.Assert(client.signs, Equals, 2)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// A pending submission on a halted chain is held like any halted item: no
// repair or broadcast, its guard stays, and the halt prune leaves it even past
// its window. On the first pass after the halt lifts it drains by cache repair
// alone (no in-process submission is live here), without a broadcast.
func (s *SignCoverageSuite) TestSpawnSignings_SigningHaltHoldsPendingSubmission(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{"HaltSigningTRON": 50})
	tron := &acceptedCacheClient{chain: common.TRONChain}
	sign.chains[common.TRONChain] = tron
	item := haltRetainItem(c, 10, outboundHaltOutMemo)
	item.TxOutItem.Chain = common.TRONChain
	item.SignedTx, item.PendingTxID = []byte("signed"), "accepted"
	c.Assert(sign.storage.Set(item), IsNil)
	guarded := func() bool {
		pending, err := sign.storage.CacheRepairPending(item.TxOutItem.CacheHash())
		c.Assert(err, IsNil)
		return pending
	}
	p, err := newPipeline(10)
	c.Assert(err, IsNil)

	for i := 0; i < 3; i++ {
		p.SpawnSignings(sign, bridge)
		p.Wait()
	}
	c.Assert(tron.repairs, HasLen, 0)
	c.Assert(tron.broadcastTxs, Equals, 0)
	c.Assert(guarded(), Equals, true)
	c.Assert(sign.storage.List(), HasLen, 1)

	bridge.mimirs = map[string]int64{}
	p.SpawnSignings(sign, bridge)
	p.Wait()
	c.Assert(tron.repairs, DeepEquals, []string{"accepted/signed"})
	c.Assert(tron.broadcastTxs, Equals, 0)
	c.Assert(guarded(), Equals, false)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// dropStaleHalted leaves signed bytes and terminal-round items alone.
func (s *SignCoverageSuite) TestDropStaleHalted_LeavesSignedAndRetryItems(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	signed := haltRetainItem(c, 100, outboundHaltOutMemo)
	signed.SignedTx = []byte("signed")
	retry := haltRetainItem(c, 101, "OUT:"+strings.Repeat("C", 64))
	retry.Round7Retry = true
	for _, item := range []TxOutStoreItem{signed, retry} {
		c.Assert(sign.storage.Set(item), IsNil)
		sign.dropStaleHalted(item, 400, signingClock{period: 300}, true, true)
	}
	c.Assert(sign.storage.List(), HasLen, 2)
	c.Assert(sign.storage.Close(), IsNil)
}

// A MIGRATE keeps THORChain's migrate lifetime less one base period
// (SigningTransactionPeriod x (StaleMigratePendingSigningPeriodMultiplier-1),
// less the reschedule buffer) instead of the base signing window, so its last
// signing leaves a base period and the buffer before migrateFunds marks it
// stale. Other outbounds keep the base window.
func (s *SignCoverageSuite) TestProcessTransaction_MigrateKeepsChainLifetime(c *C) {
	const itemHeight = 1000
	lifetime := int64(300) * constants.StaleMigratePendingSigningPeriodMultiplier
	window := lifetime - 300
	for _, tc := range []struct {
		name      string
		age       int64
		memo      string
		wantSigns int
	}{
		{"migrate past the base window", 1000, mem.NewMigrateMemo(itemHeight).String(), 1},
		{"migrate at the end of its window", window - 100, mem.NewMigrateMemo(itemHeight).String(), 1},
		{"migrate past its window", window - 99, mem.NewMigrateMemo(itemHeight).String(), 0},
		{"outbound past the base window", 1000, outboundHaltOutMemo, 0},
		{"outbound at the end of the base window", 200, outboundHaltOutMemo, 1},
	} {
		sign, _, client := haltRetainSigner(c, itemHeight+tc.age, map[string]int64{})
		item := haltRetainItem(c, itemHeight, tc.memo)
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.signs, Equals, tc.wantSigns, Commentf("%s", tc.name))
		c.Check(sign.storage.List(), HasLen, 0, Commentf("%s", tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A signing halt that outlasts the base window (here ~2,100 blocks) still
// leaves the MIGRATE to sign when it lifts, instead of a ~3,600 block wait for
// THORChain to reissue it.
func (s *SignCoverageSuite) TestProcessTransaction_MigrateSurvivesLongHalt(c *C) {
	const itemHeight = 1000
	sign, bridge, client := haltRetainSigner(c, itemHeight+10, map[string]int64{"HaltSigningETH": 900})
	item := haltRetainItem(c, itemHeight, mem.NewMigrateMemo(itemHeight).String())
	c.Assert(sign.storage.Set(item), IsNil)
	for _, age := range []int64{10, 500, 1500, 2100} {
		bridge.blockHeight = itemHeight + age
		sign.processTransaction(item)
		c.Assert(sign.storage.List(), HasLen, 1, Commentf("age %d", age))
	}
	c.Assert(client.signs, Equals, 0)

	bridge.mimirs = map[string]int64{}
	sign.processTransaction(item)
	c.Assert(client.signs, Equals, 1)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// Before reissuing a stale migrate, THORChain marks the old txout with
// OutHash=BlankTxID. The longer window must never sign that old item.
func (s *SignCoverageSuite) TestProcessTransaction_MigrateMarkedStaleIsSkipped(c *C) {
	const itemHeight = 1000
	sign, bridge, client := haltRetainSigner(c, itemHeight+1000, map[string]int64{})
	item := haltRetainItem(c, itemHeight, mem.NewMigrateMemo(itemHeight).String())
	bridge.keysign = types.TxOut{
		Height: itemHeight,
		TxArray: []types.TxArrayItem{{
			Chain:       item.TxOutItem.Chain,
			ToAddress:   item.TxOutItem.ToAddress,
			VaultPubKey: item.TxOutItem.VaultPubKey,
			Coin:        item.TxOutItem.Coins[0],
			Memo:        item.TxOutItem.Memo,
			OutHash:     common.BlankTxID,
		}},
	}
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Assert(client.signs, Equals, 0)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

func (s *SignCoverageSuite) TestIsMigrateMemo(c *C) {
	c.Check(isMigrateMemo(mem.NewMigrateMemo(10).String()), Equals, true)
	c.Check(isMigrateMemo("migrate:10"), Equals, true)
	c.Check(isMigrateMemo(mem.NewConsolidateMemo().String()), Equals, false)
	c.Check(isMigrateMemo(outboundHaltOutMemo), Equals, false)
	c.Check(isMigrateMemo(""), Equals, false)
	c.Check(isMigrateMemo("MIGRATE:notaheight"), Equals, false)
}

// usdcAsset is an ERC-20 asset, so an ETH outbound of it is an EVM token
// outbound with THORChain's extended lifetime.
const usdcAsset = "ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48"

// The signer's window matches THORChain's per-item lifetime
// (TxOutItem.SigningTransactionPeriod, the one LackSigning uses), so EVM token
// and aggregator outbounds keep the extended period, and a MIGRATE keeps the
// migrate lifetime less one base period on top of it.
func (s *SignCoverageSuite) TestSigningWindowForMatchesChainLifetime(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	limit := cosmos.NewUint(5)
	migrate := mem.NewMigrateMemo(90).String()
	for _, tc := range []struct {
		name   string
		tx     types.TxOutItem
		want   int64
		closed int64 // with the gate closed: the window before the gate
	}{
		{"BTC", types.TxOutItem{Chain: common.BTCChain, Coins: common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1))}}, 300, 300},
		{"ETH gas", types.TxOutItem{Chain: common.ETHChain, Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}}, 300, 300},
		{"ETH token", types.TxOutItem{Chain: common.ETHChain, Coins: common.Coins{common.NewCoin(usdc, cosmos.NewUint(1))}}, 900, 300},
		{"ETH aggregator", types.TxOutItem{Chain: common.ETHChain, Aggregator: "0x1", Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}}, 900, 300},
		{"ETH aggregator limit", types.TxOutItem{Chain: common.ETHChain, Aggregator: "0x1", AggregatorTargetLimit: &limit, Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}}, 900, 300},
		// no aggregator: the client sends a plain transferOut, which THORChain
		// matches as a gas-asset or token outbound, so a target asset or limit
		// alone extends nothing
		{"ETH gas, limit only", types.TxOutItem{Chain: common.ETHChain, AggregatorTargetLimit: &limit, Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}}, 300, 300},
		{"ETH gas, target only", types.TxOutItem{Chain: common.ETHChain, AggregatorTargetAsset: "0x2", Coins: common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}}, 300, 300},
		{"ETH token, limit only", types.TxOutItem{Chain: common.ETHChain, AggregatorTargetLimit: &limit, Coins: common.Coins{common.NewCoin(usdc, cosmos.NewUint(1))}}, 900, 300},
		{"XMR", types.TxOutItem{Chain: common.XMRChain, Coins: common.Coins{common.NewCoin(common.XMRAsset, cosmos.NewUint(1))}}, 900, 900},
		{"BTC migrate", types.TxOutItem{Chain: common.BTCChain, Memo: migrate, Coins: common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1))}}, 2700, 300},
		{"ETH token migrate", types.TxOutItem{Chain: common.ETHChain, Memo: migrate, Coins: common.Coins{common.NewCoin(usdc, cosmos.NewUint(1))}}, 2700, 300},
		{"XMR migrate", types.TxOutItem{Chain: common.XMRChain, Memo: migrate, Coins: common.Coins{common.NewCoin(common.XMRAsset, cosmos.NewUint(1))}}, 2700, 900},
		{"TRON migrate", types.TxOutItem{Chain: common.TRONChain, Memo: migrate, Coins: common.Coins{common.NewCoin(common.TRXAsset, cosmos.NewUint(1))}}, 300, 300},
		{"SOL migrate", types.TxOutItem{Chain: common.SOLChain, Memo: migrate, Coins: common.Coins{common.NewCoin(common.SOLAsset, cosmos.NewUint(1))}}, 300, 300},
	} {
		c.Check(signingWindowFor(tc.tx, 300, true), Equals, tc.want, Commentf(tc.name))
		// with the gate closed, every item keeps the window it had before the
		// gate: the period, or 3x for XMR
		c.Check(signingWindowFor(tc.tx, 300, false), Equals, tc.closed, Commentf(tc.name))
		if isMigrateMemo(tc.tx.Memo) && !ttypes.MigrateKeepsBaseWindow(tc.tx.Chain) {
			continue
		}
		if tc.tx.Aggregator == "" && (tc.tx.AggregatorTargetAsset != "" || tc.tx.AggregatorTargetLimit != nil) {
			continue // the chain's helper counts these as aggregator items; see above
		}
		// parity with the chain's own helper, built independently
		chainItem := ttypes.TxOutItem{
			Chain:                 tc.tx.Chain,
			Coin:                  tc.tx.Coins[0],
			Aggregator:            tc.tx.Aggregator,
			AggregatorTargetLimit: tc.tx.AggregatorTargetLimit,
		}
		c.Check(baseSigningWindow(tc.tx, 300, true), Equals, chainItem.SigningTransactionPeriod(300), Commentf(tc.name))
	}
}

// An EVM token outbound past the base window, but inside THORChain's extended
// lifetime, still signs; a gas-asset outbound of the same age does not.
func (s *SignCoverageSuite) TestProcessTransaction_EVMTokenKeepsExtendedWindow(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		asset     common.Asset
		wantSigns int
	}{
		{usdc, 1},
		{common.ETHAsset, 0},
	} {
		sign, _, client := haltRetainSigner(c, 400, map[string]int64{})
		item := haltRetainItem(c, 150, outboundHaltOutMemo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(tc.asset, cosmos.NewUint(1000))}
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.signs, Equals, tc.wantSigns, Commentf("%s", tc.asset))
		c.Check(sign.storage.List(), HasLen, 0, Commentf("%s", tc.asset))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A TRON or SOL MIGRATE keeps the base window even with the MIGRATE window
// open: past it, an unsigned one is dropped without a keysign, while an ETH
// MIGRATE of the same age still signs.
func (s *SignCoverageSuite) TestProcessTransaction_BaseWindowMigrateChains(c *C) {
	for _, tc := range []struct {
		chain     common.Chain
		coin      common.Coin
		wantSigns int
	}{
		{common.ETHChain, common.NewCoin(common.ETHAsset, cosmos.NewUint(1000)), 1},
		{common.TRONChain, common.NewCoin(common.TRXAsset, cosmos.NewUint(1000)), 0},
		{common.SOLChain, common.NewCoin(common.SOLAsset, cosmos.NewUint(1000)), 0},
	} {
		sign, _, client := haltRetainSigner(c, 400, map[string]int64{})
		sign.chains[tc.chain] = client
		item := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String()) // age 250: past the base window
		item.TxOutItem.Chain = tc.chain
		item.TxOutItem.Coins = common.Coins{tc.coin}
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.signs, Equals, tc.wantSigns, Commentf("%s", tc.chain))
		c.Check(sign.storage.List(), HasLen, 0, Commentf("%s", tc.chain))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// signedBytesChainClient returns signed bytes, so signAndBroadcast reaches
// BroadcastTx (MockChainClient without a keysign returns none).
type signedBytesChainClient struct {
	*MockChainClient
	signs        int
	onSign       func()
	onBroadcast  func()
	broadcastErr error
}

func (c *signedBytesChainClient) SignTx(types.TxOutItem, int64) ([]byte, []byte, *types.TxInItem, error) {
	c.signs++
	if c.onSign != nil {
		c.onSign()
	}
	return []byte("signed"), nil, nil, nil
}

func (c *signedBytesChainClient) BroadcastTx(tx types.TxOutItem, b []byte) (string, error) {
	if c.onBroadcast != nil {
		c.onBroadcast()
	}
	if c.broadcastErr != nil {
		c.broadcastCount++
		return "", c.broadcastErr
	}
	return c.MockChainClient.BroadcastTx(tx, b)
}

// A MIGRATE past the base window, held through a halt, is signed and
// broadcast exactly once after the halt lifts, and leaves the store.
func (s *SignCoverageSuite) TestSpawnSignings_HaltedMigrateBroadcastsOnceAfterHalt(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{"HaltSigningETH": 50})
	bridge.vault.Status = ttypes.VaultStatus_RetiringVault
	client := &signedBytesChainClient{MockChainClient: &MockChainClient{}}
	sign.chains[common.ETHChain] = client
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	migrate := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	c.Assert(sign.storage.Set(migrate), IsNil)
	p, err := newPipeline(10)
	c.Assert(err, IsNil)

	for i := 0; i < 3; i++ {
		p.SpawnSignings(sign, bridge)
		p.Wait()
	}
	c.Assert(client.signs, Equals, 0)
	c.Assert(client.broadcastCount, Equals, 0)
	c.Assert(sign.storage.List(), HasLen, 1)

	bridge.mimirs = map[string]int64{}
	for i := 0; i < 2; i++ {
		p.SpawnSignings(sign, bridge)
		p.Wait()
	}
	c.Assert(client.signs, Equals, 1)
	c.Assert(client.broadcastCount, Equals, 1)
	c.Assert(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// refsApplierChainClient records spent-ref imports and reports a fixed outcome.
type refsApplierChainClient struct {
	*MockChainClient
	applied int
	outcome bool
}

func (c *refsApplierChainClient) ApplySpentOutputRefsWithOutcome(_ chainclienttypes.SpentOutputRefsImport, onOutcome func(bool)) {
	c.applied++
	onOutcome(c.outcome)
}

// The import-only path runs the real applySpentOutputRefsFromObs with the
// item's saved observation and reports its outcome, without signing.
func (s *SignCoverageSuite) TestImportSavedSpentRefs(c *C) {
	for _, outcome := range []bool{true, false} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		client := &refsApplierChainClient{MockChainClient: &MockChainClient{}, outcome: outcome}
		sign.chains[common.XMRChain] = client
		item := haltRetainItem(c, 350, outboundHaltOutMemo)
		item.TxOutItem.Chain = common.XMRChain
		item.SignedTx = []byte("signed")
		item.Observation = &types.TxInItem{
			Tx:              strings.Repeat("a", 64),
			SpentOutputRefs: []*common.OutputRef{{TxHash: strings.Repeat("b", 64)}},
		}
		c.Check(hasSavedSpentRefs(item), Equals, true)
		c.Check(sign.importSavedSpentRefs(item), Equals, outcome)
		c.Check(client.applied, Equals, 1)
		c.Check(client.signCount, Equals, 0)
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The MIGRATE lifetime waits for the THORNode to advertise the
// MigrateSigningWindow constant, which only builds with the consensus half
// have: without it (or with it at 0) a MIGRATE past the base window is dropped
// as before; with it, it signs; when the constants cannot be read it is
// retained, unsigned, so one failed read can neither sign it early nor drop it.
func (s *SignCoverageSuite) TestProcessTransaction_MigrateWindowGate(c *C) {
	for _, tc := range []struct {
		name      string
		closed    bool
		value     *int64
		err       error
		wantSigns int
		wantKept  int
	}{
		{"constant absent", true, nil, nil, 0, 0},
		{"constant 0", false, new(int64), nil, 0, 0},
		{"read error", false, nil, errors.New("constants unavailable"), 0, 1},
		{"constant advertised", false, nil, nil, 1, 0},
	} {
		sign, bridge, client := haltRetainSigner(c, 400, map[string]int64{})
		bridge.gateClosed, bridge.gateErr = tc.closed, tc.err
		if tc.value != nil {
			bridge.constants[constants.MigrateSigningWindow.String()] = *tc.value
		}
		item := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String())
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.signs, Equals, tc.wantSigns, Commentf(tc.name))
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The gate is read from THORNode, not from the constants provider's cache, so
// the window opens at the upgrade that starts advertising MigrateSigningWindow
// instead of at the cache's next refresh, up to a churn interval later.
func (s *SignCoverageSuite) TestProcessTransaction_MigrateWindowGateNotCached(c *C) {
	sign, bridge, client := haltRetainSigner(c, 400, map[string]int64{})
	bridge.gateClosed = true
	item := haltRetainItem(c, 350, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item) // fills the provider's cache without the constant
	c.Assert(client.signs, Equals, 1)

	bridge.gateClosed = false // the upgrade
	migrate := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String())
	c.Assert(sign.storage.Set(migrate), IsNil)
	sign.processTransaction(migrate)
	c.Check(client.signs, Equals, 2)
	c.Assert(sign.storage.Close(), IsNil)
}

// The gate reading is cached for the THORChain height it was made at: a
// second read at that height costs no request, the next height reads again
// (so the window opens at the upgrade's height), and a failed read is not
// cached.
func (s *SignCoverageSuite) TestMigrateWindowStateCachedPerHeight(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
	reads := func() int { return bridge.constantsCalls }
	enabled, known := sign.migrateWindowState(400)
	c.Assert(enabled && known, Equals, true)
	c.Assert(reads(), Equals, 1)
	enabled, known = sign.migrateWindowState(400)
	c.Check(enabled && known, Equals, true)
	c.Check(reads(), Equals, 1)

	bridge.gateClosed = true
	enabled, _ = sign.migrateWindowState(400) // still the cached reading
	c.Check(enabled, Equals, true)
	enabled, known = sign.migrateWindowState(401)
	c.Check(enabled, Equals, false)
	c.Check(known, Equals, true)
	c.Check(reads(), Equals, 2)

	bridge.gateErr = errors.New("constants unavailable")
	_, known = sign.migrateWindowState(402)
	c.Check(known, Equals, false)
	_, known = sign.migrateWindowState(402)
	c.Check(known, Equals, false)
	c.Check(reads(), Equals, 4) // neither failed read was cached
	c.Assert(sign.storage.Close(), IsNil)
}

// The halt prune works from its pass's listing. A signing routine that
// outlived its timeout can persist SignedTx (or a terminal-round marker) after
// that listing; the prune keeps such a record instead of deleting it from the
// stale copy, and still removes one that stayed unexposed.
func (s *SignCoverageSuite) TestDropStaleHalted_KeepsRecordExposedAfterListing(c *C) {
	for _, tc := range []struct {
		name     string
		expose   func(*TxOutStoreItem)
		wantKept int
	}{
		{"signed after the listing", func(i *TxOutStoreItem) { i.SignedTx = []byte("signed") }, 1},
		{"terminal round after the listing", func(i *TxOutStoreItem) { i.Round7Retry = true }, 1},
		{"still unexposed", func(*TxOutStoreItem) {}, 0},
	} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		listed := haltRetainItem(c, 100, "OUT:"+common.BlankTxID.String())
		c.Assert(sign.storage.Set(listed), IsNil)
		stored := listed
		tc.expose(&stored)
		c.Assert(sign.storage.Set(stored), IsNil)
		sign.dropStaleHalted(listed, 400, signingClock{period: 300}, true, true)
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The halt prune keeps a MIGRATE past its base window while the network
// version is unknown, and drops it when the gate is known to be closed.
func (s *SignCoverageSuite) TestDropStaleHalted_UnknownVersionKeepsMigrate(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	migrate := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String())
	c.Assert(sign.storage.Set(migrate), IsNil)
	sign.dropStaleHalted(migrate, 400, signingClock{period: 300}, false, false)
	c.Check(sign.storage.List(), HasLen, 1)
	sign.dropStaleHalted(migrate, 400, signingClock{period: 300}, false, true)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// A signed retry with no recorded SignedHeight (stored by an older build) keeps
// the base window even for a MIGRATE: dead bytes must not hold the lane for the
// migrate lifetime.
func (s *SignCoverageSuite) TestProcessTransaction_SignedMigrateRetryKeepsBaseWindow(c *C) {
	sign, _, client := haltRetainSigner(c, 400, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	item := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String())
	item.SignedTx = []byte("signed")
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Check(client.broadcastCount, Equals, 0)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// With the MIGRATE window gate unknown a MIGRATE is retained only up to its
// open-gate window: past it, it is stale whatever the gate says, both in
// signAndBroadcast and in the halt prune.
func (s *SignCoverageSuite) TestUnknownVersionStillDropsPastMigrateLifetime(c *C) {
	sign, bridge, client := haltRetainSigner(c, 4000, map[string]int64{})
	bridge.gateErr = errors.New("constants unavailable")
	item := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Check(client.signs, Equals, 0)
	c.Check(sign.storage.List(), HasLen, 0)

	c.Assert(sign.storage.Set(item), IsNil)
	sign.dropStaleHalted(item, 4000, signingClock{period: 300}, false, false)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// A signed MIGRATE keeps one base window of broadcast retries counted from the
// height its signing finished, capped at the unsigned MIGRATE window, however
// late in its window it was signed. One without a recorded signing height, a
// TRON MIGRATE and any MIGRATE with the gate closed keep the plain base
// window. Here the item is at 100, the period 300 and the buffer 100, so a
// window w allows broadcasts up to height w.
func (s *SignCoverageSuite) TestProcessTransaction_SignedMigrateRetryWindow(c *C) {
	unknown := errors.New("constants unavailable")
	for _, tc := range []struct {
		name         string
		chain        common.Chain
		closed       bool
		gateErr      error
		signedHeight int64
		height       int64
		wantBcast    int
		wantKept     int
	}{
		{"signed at its own height, last block", common.ETHChain, false, nil, 100, 300, 1, 0},
		{"signed at its own height, next block", common.ETHChain, false, nil, 100, 301, 0, 0},
		{"signed at age 100, last block", common.ETHChain, false, nil, 200, 400, 1, 0},
		{"signed at age 100, next block", common.ETHChain, false, nil, 200, 401, 0, 0},
		{"signed one block inside the base window, past it", common.ETHChain, false, nil, 299, 301, 1, 0},
		{"signed late, last block", common.ETHChain, false, nil, 310, 510, 1, 0},
		{"signed late, next block", common.ETHChain, false, nil, 310, 511, 0, 0},
		{"no signing height", common.ETHChain, false, nil, 0, 400, 0, 0},
		{"window cap, last block", common.ETHChain, false, nil, 2650, 2700, 1, 0},
		{"window cap, next block", common.ETHChain, false, nil, 2650, 2701, 0, 0},
		{"TRON keeps the base window", common.TRONChain, false, nil, 380, 400, 0, 0},
		{"SOL keeps the base window", common.SOLChain, false, nil, 380, 400, 0, 0},
		{"below the gate", common.ETHChain, true, nil, 380, 400, 0, 0},
		// version unknown: stale under both gate states is dropped; stale only
		// under the closed gate it is retained, not broadcast
		{"unknown gate, stale either way", common.ETHChain, false, unknown, 150, 400, 0, 0},
		{"unknown gate, no signing height", common.ETHChain, false, unknown, 0, 301, 0, 0},
		{"unknown gate, inside the open-gate window", common.ETHChain, false, unknown, 310, 450, 0, 1},
	} {
		sign, bridge, client := haltRetainSigner(c, tc.height, map[string]int64{})
		bridge.gateClosed, bridge.gateErr = tc.closed, tc.gateErr
		sign.chains[common.TRONChain] = client
		sign.chains[common.SOLChain] = client
		sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
		item := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
		if !tc.chain.Equals(common.ETHChain) {
			item.TxOutItem.Chain = tc.chain
			item.TxOutItem.Coins = common.Coins{common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(1))}
		}
		item.SignedTx = []byte("signed")
		item.SignedHeight = tc.signedHeight
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.broadcastCount, Equals, tc.wantBcast, Commentf(tc.name))
		c.Check(client.signs, Equals, 0, Commentf(tc.name))
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A MIGRATE whose signing attempt starts one block inside its base window and
// whose first broadcast fails is rebroadcast, without re-signing, on the next
// pass past the base cutoff: no cliff at the window's end.
func (s *SignCoverageSuite) TestProcessTransaction_SignedNearBaseCutoffRebroadcasts(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 299, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client := &signedBytesChainClient{MockChainClient: &MockChainClient{broadcastFailCount: 1}}
	sign.chains[common.ETHChain] = client
	item := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].SignedHeight, Equals, int64(299))
	c.Check(client.signs, Equals, 1)
	c.Check(client.broadcastCount, Equals, 1)

	bridge.blockHeight = 301 // past the base cutoff (300 - 100 buffer + the item's 100)
	sign.processTransaction(stored[0])
	c.Check(client.signs, Equals, 1)
	c.Check(client.broadcastCount, Equals, 2)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// firstExpiry returns the first height at which signedRetryExpired reports
// item past its window, with no reschedule buffer.
func firstExpiry(item TxOutStoreItem, clock signingClock, migrateWindow bool) int64 {
	for now := item.Height; now < item.Height+100_000; now++ {
		if signedRetryExpired(item, item.TxOutItem, clock, now, 0, migrateWindow) {
			return now
		}
	}
	return -1
}

// signedRetryExpired never gives a signed TRON MIGRATE the extra span, even
// when a caller passes an open gate; any other signed MIGRATE gets one base
// window from its signing height, capped at the unsigned MIGRATE window.
// Without a block time change each window ends window blocks after its start.
func (s *SignCoverageSuite) TestSignedRetryExpiredTRONKeepsBase(c *C) {
	clock := signingClock{period: 300}
	item := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	item.TxOutItem.Chain = common.TRONChain
	item.TxOutItem.Coins = common.Coins{common.NewCoin(common.TRXAsset, cosmos.NewUint(1))}
	item.SignedTx, item.SignedHeight = []byte("signed"), 380
	c.Check(firstExpiry(item, clock, true), Equals, int64(100+300+1))
	item.TxOutItem.Chain = common.ETHChain
	item.TxOutItem.Coins = common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}
	c.Check(firstExpiry(item, clock, true), Equals, int64(380+300+1))
	item.SignedHeight = 150
	c.Check(firstExpiry(item, clock, true), Equals, int64(150+300+1))
	c.Check(firstExpiry(item, clock, false), Equals, int64(100+300+1))
	item.SignedHeight = 2700 // the cap: the unsigned MIGRATE window from the item's height
	c.Check(firstExpiry(item, clock, true), Equals, int64(100+2700+1))
}

// Signing windows are wall-clock time across a block time change, as
// THORChain's migrate lifetime is. Blocks run at the reference time up to
// height 1000 and at half of it after, so the period reads 600 blocks.
// Counted in plain blocks, every window below would end later than it does in
// wall-clock time, after THORChain had already marked the migrate stale.
func (s *SignCoverageSuite) TestSigningWindowsAcrossBlockTimeChange(c *C) {
	refMs := constants.ThorchainBlockTime.Milliseconds()
	clock := signingClock{period: 600, blockTimeMs: refMs / 2, history: constants.BlockTimeHistory{{Height: 1000, Ms: refMs / 2}}}
	migrate := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())

	// Unsigned MIGRATE: 9 periods (2,700 reference blocks of wall-clock time)
	// are blocks 101-1000 (900 reference) and about 3,600 half-time blocks after,
	// so it ends near 4,600; 9 x 600 plain blocks would run to 5,500.
	expiry := firstExpiry(migrate, clock, true)
	c.Check(expiry >= 4598 && expiry <= 4602, Equals, true, Commentf("unsigned MIGRATE expires at %d", expiry))

	// Signed MIGRATE: one base period (300 reference blocks) from SignedHeight
	// 900 is blocks 901-1000 (100 reference) and about 400 half-time blocks, so
	// it ends near 1,400; SignedHeight - Height + base in plain blocks gives 1,500.
	signed := migrate
	signed.SignedTx, signed.SignedHeight = []byte("signed"), 900
	expiry = firstExpiry(signed, clock, true)
	c.Check(expiry >= 1398 && expiry <= 1402, Equals, true, Commentf("signed MIGRATE expires at %d", expiry))

	// The halt prune measures the same way: with the buffer, the unsigned
	// MIGRATE is kept at 4,000 and dropped at 5,000, which plain blocks would
	// still keep.
	sign, _, _ := haltRetainSigner(c, 5000, map[string]int64{})
	c.Assert(sign.cfg.Signer.RescheduleBufferBlocks < 200, Equals, true)
	c.Assert(sign.storage.Set(migrate), IsNil)
	sign.dropStaleHalted(migrate, 4000, clock, true, true)
	c.Check(sign.storage.List(), HasLen, 1)
	sign.dropStaleHalted(migrate, 5000, clock, true, true)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// A retained signed retry past its window under both gate states must not hold
// the lane while the version is unreadable: SpawnSignings retires it, and the
// fresh outbound behind it on the same vault and chain then signs.
func (s *SignCoverageSuite) TestSpawnSignings_UnknownVersionRetiresStaleSignedRetry(c *C) {
	for _, signedHeight := range []int64{0, 150} {
		sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
		bridge.gateErr = errors.New("constants unavailable")
		client := &signedBytesChainClient{MockChainClient: &MockChainClient{}}
		sign.chains[common.ETHChain] = client
		sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
		stale := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
		stale.SignedTx = []byte("signed")
		stale.SignedHeight = signedHeight
		fresh := haltRetainItem(c, 390, "OUT:"+common.BlankTxID.String())
		c.Assert(sign.storage.Set(stale), IsNil)
		c.Assert(sign.storage.Set(fresh), IsNil)
		p, err := newPipeline(10)
		c.Assert(err, IsNil)
		for i := 0; i < 3; i++ {
			p.SpawnSignings(sign, bridge)
			p.Wait()
		}
		c.Check(client.signs, Equals, 1, Commentf("signed height %d", signedHeight))
		c.Check(sign.storage.List(), HasLen, 0, Commentf("signed height %d", signedHeight))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The signer saves the signed bytes with the attempt's start height and
// broadcasts them with no THORChain read in between. When that first broadcast
// fails, it raises SignedHeight to the height then; it clears it with the bytes
// when a broadcast requires a re-sign.
func (s *SignCoverageSuite) TestSignAndBroadcast_RecordsSignedHeight(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client := &signedBytesChainClient{MockChainClient: &MockChainClient{broadcastFailCount: 1}}
	client.onSign = func() { bridge.blockHeight = 430 }
	var atBroadcast int64
	client.onBroadcast = func() {
		if items := sign.storage.List(); len(items) == 1 {
			atBroadcast = items[0].SignedHeight
		}
	}
	sign.chains[common.ETHChain] = client
	item := haltRetainItem(c, 350, mem.NewMigrateMemo(350).String())
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Check(atBroadcast, Equals, int64(400)) // saved with the start height, nothing read before the broadcast
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].SignedHeight, Equals, int64(430))
	c.Check(len(stored[0].SignedTx) > 0, Equals, true)
	c.Assert(sign.storage.Close(), IsNil)

	sign, _, _ = haltRetainSigner(c, 400, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client = &signedBytesChainClient{MockChainClient: &MockChainClient{}, broadcastErr: types.ErrResignRequired}
	sign.chains[common.ETHChain] = client
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	stored = sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(len(stored[0].SignedTx), Equals, 0)
	c.Check(stored[0].SignedHeight, Equals, int64(0))
	c.Assert(sign.storage.Close(), IsNil)

	// a failed rebroadcast of bytes signed earlier keeps their SignedHeight:
	// raising it on every retry would let dead bytes hold the lane for the
	// whole MIGRATE window instead of one base window
	sign, _, _ = haltRetainSigner(c, 400, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client = &signedBytesChainClient{MockChainClient: &MockChainClient{broadcastFailCount: 1}}
	sign.chains[common.ETHChain] = client
	retry := haltRetainItem(c, 350, mem.NewMigrateMemo(350).String())
	retry.SignedTx = []byte("signed")
	retry.SignedHeight = 360
	c.Assert(sign.storage.Set(retry), IsNil)
	sign.processTransaction(retry)
	c.Check(client.signs, Equals, 0)
	stored = sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].SignedHeight, Equals, int64(360))
	c.Assert(sign.storage.Close(), IsNil)
}
