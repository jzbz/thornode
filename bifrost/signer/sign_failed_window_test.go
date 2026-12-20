package signer

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/go-multierror"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	tssMessages "gitlab.com/thorchain/thornode/v3/bifrost/p2p/messages"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/blame"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

var errBuildFailed = errors.New("build failed")

// failSignChainClient fails every SignTx with err.
type failSignChainClient struct {
	*MockChainClient
	err        error
	checkpoint []byte
	signs      int
}

func (c *failSignChainClient) SignTx(types.TxOutItem, int64) ([]byte, []byte, *types.TxInItem, error) {
	c.signs++
	return nil, c.checkpoint, nil, c.err
}

// An unsigned item keeps its extended window while it is only retained. Once
// an attempt fails on its own account it also expires one failed window (the
// signer's window before the extended lifetimes) after both its height and
// that failure: never sooner than before, and never later than the extended
// window.
func (s *SignCoverageSuite) TestUnsignedExpiredAfterOwnFailure(c *C) {
	const h = int64(1000)
	clock := signingClock{period: 300}
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	item := func(memo string, chain common.Chain, asset common.Asset, failedAt int64) TxOutStoreItem {
		it := haltRetainItem(c, h, memo)
		it.TxOutItem.Chain = chain
		it.TxOutItem.Coins = common.Coins{common.NewCoin(asset, cosmos.NewUint(1000))}
		if failedAt > 0 {
			it.FailedHeight = h + failedAt
		}
		return it
	}
	expiryAge := func(it TxOutStoreItem, migrateWindow bool) int64 {
		return firstExpiry(it, clock, migrateWindow) - h
	}
	migrate := mem.NewMigrateMemo(h).String()
	for _, tc := range []struct {
		name          string
		item          TxOutStoreItem
		migrateWindow bool
		want          int64
	}{
		{"token, no failure", item(outboundHaltOutMemo, common.ETHChain, usdc, 0), true, 901},
		{"token, failed at its height", item(outboundHaltOutMemo, common.ETHChain, usdc, 0+1), true, 302},
		{"token, failed early", item(outboundHaltOutMemo, common.ETHChain, usdc, 10), true, 311},
		{"token, gate closed", item(outboundHaltOutMemo, common.ETHChain, usdc, 0), false, 301},
		{"gas asset, failed early", item(outboundHaltOutMemo, common.ETHChain, common.ETHAsset, 10), false, 301},
		{"migrate, no failure", item(migrate, common.ETHChain, common.ETHAsset, 0), true, 2701},
		{"migrate, failed at resume", item(migrate, common.ETHChain, common.ETHAsset, 2000), true, 2301},
		{"migrate, failed near its end", item(migrate, common.ETHChain, common.ETHAsset, 2600), true, 2701},
		{"migrate, gate closed", item(migrate, common.ETHChain, common.ETHAsset, 10), false, 301},
		// develop's XMR window is already THORChain's 3x XMR lifetime
		{"xmr, failed early", item(outboundHaltOutMemo, common.XMRChain, common.XMRAsset, 100), false, 901},
	} {
		c.Check(expiryAge(tc.item, tc.migrateWindow), Equals, tc.want, Commentf(tc.name))
	}
	// A failure recorded at a cached height below the item's own still keeps a
	// base window from the item's height.
	early := item(outboundHaltOutMemo, common.ETHChain, usdc, 0)
	early.FailedHeight = h - 1
	c.Check(expiryAge(early, false), Equals, int64(301))
}

// A signing halt restarts the failure clock. The halt prune judges a halted
// item on its extended window alone and clears its FailedHeight, so the item
// resumes on that window; it is still dropped past it.
func (s *SignCoverageSuite) TestDropStaleHalted_RestartsFailureClock(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		now         int64
		wantKept    int
		wantCleared bool
	}{
		{361, 1, true}, // past the failure window, inside the 3x window
		{950, 1, true}, // the 3x window's last block
		{951, 0, false},
	} {
		sign, _, _ := haltRetainSigner(c, tc.now, map[string]int64{})
		item := haltRetainItem(c, 150, outboundHaltOutMemo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		item.FailedHeight = 160
		item.Checkpoint = []byte("nonce-7")
		c.Assert(sign.storage.Set(item), IsNil)
		listed := sign.storage.List()
		c.Assert(listed, HasLen, 1)
		sign.dropStaleHalted(listed[0], tc.now, signingClock{period: 300}, true, true)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, tc.wantKept, Commentf("now %d", tc.now))
		if tc.wantCleared {
			c.Check(stored[0].FailedHeight, Equals, int64(0), Commentf("now %d", tc.now))
			c.Check(stored[0].Checkpoint, DeepEquals, []byte("nonce-7"), Commentf("now %d", tc.now))
		}
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The MR's headline case with an early failure: a MIGRATE whose keysign fails
// at age 20 and is then held by a 2,100-block halt still signs when the halt
// lifts, instead of being pruned one base window after the failure.
func (s *SignCoverageSuite) TestProcessTransaction_FailureBeforeLongHaltStillSigns(c *C) {
	const itemHeight = 1000
	sign, bridge, _ := haltRetainSigner(c, itemHeight+20, map[string]int64{})
	failing := &failSignChainClient{MockChainClient: &MockChainClient{}, err: errBuildFailed}
	sign.chains[common.ETHChain] = failing
	item := haltRetainItem(c, itemHeight, mem.NewMigrateMemo(itemHeight).String())
	c.Assert(sign.storage.Set(item), IsNil)
	listed := sign.storage.List()
	sign.processTransaction(listed[0])
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Assert(stored[0].FailedHeight, Equals, int64(itemHeight+20))

	// the halt, from age 30 to 2,130: the prune keeps the item each pass
	for age := int64(30); age <= 2130; age += 100 {
		bridge.blockHeight = itemHeight + age
		listed = sign.storage.List()
		c.Assert(listed, HasLen, 1, Commentf("age %d", age))
		sign.dropStaleHalted(listed[0], itemHeight+age, signingClock{period: 300}, true, true)
	}
	stored = sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].FailedHeight, Equals, int64(0))

	// the halt lifts: the MIGRATE signs
	client := &signCountChainClient{MockChainClient: &MockChainClient{}}
	sign.chains[common.ETHChain] = client
	bridge.blockHeight = itemHeight + 2140
	sign.processTransaction(stored[0])
	c.Check(client.signs, Equals, 1)
	c.Assert(sign.storage.Close(), IsNil)
}

// haltMimirErrBridge fails only the signing halt mimir reads.
type haltMimirErrBridge struct {
	*mockSignBridge
}

func (b *haltMimirErrBridge) GetMimir(key string) (int64, error) {
	if strings.HasPrefix(strings.ToUpper(key), "HALTSIGNING") {
		return 0, errors.New("mimir unavailable")
	}
	return b.mockSignBridge.GetMimir(key)
}

func (b *haltMimirErrBridge) GetMimirWithRef(template, ref string) (int64, error) {
	return b.mockSignBridge.GetMimirWithRef(template, ref)
}

// When an item past only its failure window reaches signAndBroadcast under a
// signing halt (the pipeline's halt read failed, say), it is retained as
// halted and its failure clock restarts; without the halt it is dropped. If
// the halt cannot be read there either, it is retained with its clock as is.
func (s *SignCoverageSuite) TestProcessTransaction_HaltRestartsFailureClock(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		name       string
		mimirs     map[string]int64
		haltErr    bool
		wantKept   int
		wantFailed int64
	}{
		{"halted", map[string]int64{"HALTSIGNING": 1}, false, 1, 0},
		{"not halted", map[string]int64{}, false, 0, 0},
		{"halt unreadable", map[string]int64{}, true, 1, 160},
	} {
		sign, bridge, client := haltRetainSigner(c, 400, tc.mimirs)
		if tc.haltErr {
			// only the halt keys fail: the period mimir, read first, still
			// answers, so the item reaches the halt read
			sign.thorchainBridge = &haltMimirErrBridge{mockSignBridge: bridge}
		}
		item := haltRetainItem(c, 150, outboundHaltOutMemo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		item.FailedHeight = 160
		c.Assert(sign.storage.Set(item), IsNil)
		listed := sign.storage.List()
		if tc.haltErr {
			_, _, signErr := sign.signAndBroadcast(listed[0])
			c.Check(errors.Is(signErr, errSigningHaltUnknown), Equals, true, Commentf("%v", signErr))
		}
		sign.processTransaction(listed[0])
		stored := sign.storage.List()
		c.Assert(stored, HasLen, tc.wantKept, Commentf(tc.name))
		if tc.wantKept == 1 {
			c.Check(stored[0].FailedHeight, Equals, tc.wantFailed, Commentf(tc.name))
		}
		c.Check(client.signs, Equals, 0, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// processTransaction records the height of the first attempt that fails on
// the item's own account, and nothing for a retain (pending, not selected, a
// durable-nonce wait, a signing halt). A later failure keeps the first height.
func (s *SignCoverageSuite) TestProcessTransaction_RecordsFailedHeight(c *C) {
	for _, tc := range []struct {
		name     string
		err      error
		mimirs   map[string]int64
		previous int64
		want     int64
	}{
		{"keysign or build failure", errBuildFailed, nil, 0, 400},
		{"later failure keeps the first", errBuildFailed, nil, 380, 380},
		{"pending", fmt.Errorf("%w: test", chainclienttypes.ErrTxPending), nil, 0, 0},
		{"not selected", tss.ErrNotSelectedForKeysign, nil, 0, 0},
		{"durable-nonce wait", fmt.Errorf("%w: test", chainclienttypes.ErrDurableSerializeWait), nil, 0, 0},
		{"prerequisite read failed", fmt.Errorf("%w: test: %w", chainclienttypes.ErrPrerequisiteUnreadable, errBuildFailed), nil, 0, 0},
		{"signing halt", errBuildFailed, map[string]int64{"HALTSIGNING": 1}, 0, 0},
	} {
		mimirs := tc.mimirs
		if mimirs == nil {
			mimirs = map[string]int64{}
		}
		sign, _, _ := haltRetainSigner(c, 400, mimirs)
		client := &failSignChainClient{MockChainClient: &MockChainClient{}, err: tc.err}
		sign.chains[common.ETHChain] = client
		item := haltRetainItem(c, 350, outboundHaltOutMemo)
		item.FailedHeight = tc.previous
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		c.Check(stored[0].FailedHeight, Equals, tc.want, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// Recording the failure keeps the gas that signAndBroadcast refreshed from
// the latest keysign and persisted before signing.
func (s *SignCoverageSuite) TestProcessTransaction_FailedHeightKeepsRefreshedGas(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
	sign.chains[common.ETHChain] = &failSignChainClient{MockChainClient: &MockChainClient{}, err: errBuildFailed}
	item := haltRetainItem(c, 350, outboundHaltOutMemo)
	item.TxOutItem.Height = 350
	item.TxOutItem.GasRate = 10
	item.TxOutItem.MaxGas = common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10))}
	newGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(20))}
	bridge.keysign = types.TxOut{Height: 350, TxArray: []types.TxArrayItem{{
		Chain: common.ETHChain, VaultPubKey: item.TxOutItem.VaultPubKey, ToAddress: item.TxOutItem.ToAddress,
		Coin: item.TxOutItem.Coins[0], Memo: item.TxOutItem.Memo, MaxGas: newGas, GasRate: 20,
	}}}
	c.Assert(sign.storage.Set(item), IsNil)
	// as the pipeline does, sign the stored record, whose key is fixed
	listed := sign.storage.List()
	c.Assert(listed, HasLen, 1)
	sign.processTransaction(listed[0])
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].FailedHeight, Equals, int64(400))
	c.Check(stored[0].TxOutItem.GasRate, Equals, int64(20))
	c.Check(stored[0].TxOutItem.MaxGas, DeepEquals, newGas)
	c.Assert(sign.storage.Close(), IsNil)
}

// An EVM token outbound that keeps failing frees its lane one base window
// after its first failure, as before the extended window, instead of holding
// it for 3x. A MIGRATE whose keysign first fails at resume after a long halt
// still gets a base window from that failure.
func (s *SignCoverageSuite) TestProcessTransaction_FailingItemFreesLane(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		name     string
		memo     string
		asset    common.Asset
		failAt   int64 // age of the first, failing attempt
		laterAge int64 // age of the next attempt
		wantKept int
	}{
		// buffer 100: a base window from the failure ends 200 blocks after it
		{"token, inside a base window of the failure", outboundHaltOutMemo, usdc, 10, 210, 1},
		{"token, past a base window of the failure", outboundHaltOutMemo, usdc, 10, 211, 0},
		{"migrate, inside a base window of the failure", mem.NewMigrateMemo(1000).String(), common.ETHAsset, 2000, 2200, 1},
		{"migrate, past a base window of the failure", mem.NewMigrateMemo(1000).String(), common.ETHAsset, 2000, 2201, 0},
	} {
		sign, bridge, _ := haltRetainSigner(c, 1000+tc.failAt, map[string]int64{})
		client := &failSignChainClient{MockChainClient: &MockChainClient{}, err: errBuildFailed}
		sign.chains[common.ETHChain] = client
		item := haltRetainItem(c, 1000, tc.memo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(tc.asset, cosmos.NewUint(1000))}
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		bridge.blockHeight = 1000 + tc.laterAge
		sign.processTransaction(stored[0])
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Check(client.signs, Equals, 1+tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// Recording the failure keeps a checkpoint stored by an earlier attempt when
// the failing attempt returns none, so the item keeps its nonce pin.
func (s *SignCoverageSuite) TestProcessTransaction_FailedHeightKeepsStoredCheckpoint(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	sign.chains[common.ETHChain] = &failSignChainClient{MockChainClient: &MockChainClient{}, err: errBuildFailed}
	item := haltRetainItem(c, 350, outboundHaltOutMemo)
	item.Checkpoint = []byte("nonce-7")
	c.Assert(sign.storage.Set(item), IsNil)
	listed := sign.storage.List()
	c.Assert(listed, HasLen, 1)
	sign.processTransaction(listed[0])
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].FailedHeight, Equals, int64(400))
	c.Check(stored[0].Checkpoint, DeepEquals, []byte("nonce-7"))
	c.Assert(sign.storage.Close(), IsNil)
}

// A MIGRATE whose keysign fails after its party formed (the blame names a
// round) keeps its window: the failure belongs to the party, not the item, so
// it records no FailedHeight. A failure with no round (a join-party failure, or
// a timeout with no evidence the party formed) still records one, as does a
// party failure on any other item or with the MIGRATE window gate closed. The
// errors are wrapped as the chain clients return them, the UTXO one in the
// multierror of a tx's inputs, which can span several TSS requests: one input
// whose party never formed starts the clock, whatever the order.
func (s *SignCoverageSuite) TestProcessTransaction_MigratePartyFailureKeepsWindow(c *C) {
	afterJoin := tss.NewKeysignError(ttypes.Blame{FailReason: blame.TssTimeout, Round: tssMessages.KEYSIGN2Unicast})
	joinParty := tss.NewKeysignError(ttypes.Blame{FailReason: blame.TssSyncFail})
	noRound := tss.NewKeysignError(ttypes.Blame{FailReason: blame.TssTimeout})
	evm := func(err error) error { return fmt.Errorf("fail to sign tx: %w", err) }
	// a tx's inputs, as the UTXO client returns their errors
	utxo := func(errs ...error) error {
		return fmt.Errorf("fail to sign the message: %w", multierror.Append(nil, errs...))
	}
	migrate := mem.NewMigrateMemo(350).String()
	for _, tc := range []struct {
		name   string
		memo   string
		err    error
		closed bool
		want   int64
	}{
		{"migrate, party failure", migrate, evm(afterJoin), false, 0},
		{"migrate, party failure on UTXO inputs", migrate, utxo(afterJoin, afterJoin), false, 0},
		{"migrate, join-party failure", migrate, evm(joinParty), false, 400},
		{"migrate, join-party failure on UTXO inputs", migrate, utxo(joinParty, joinParty), false, 400},
		// inputs split across TSS requests, in either completion order
		{"migrate, one UTXO input's party never formed", migrate, utxo(afterJoin, joinParty), false, 400},
		{"migrate, one UTXO input's party never formed, listed first", migrate, utxo(joinParty, afterJoin), false, 400},
		{"migrate, party failure beside a plain error", migrate, utxo(afterJoin, errBuildFailed), false, 0},
		{"migrate, failure with no round", migrate, evm(noRound), false, 400},
		{"migrate, build failure", migrate, errBuildFailed, false, 400},
		{"migrate, party failure, gate closed", migrate, evm(afterJoin), true, 400},
		{"outbound, party failure", outboundHaltOutMemo, evm(afterJoin), false, 400},
	} {
		sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
		bridge.gateClosed = tc.closed
		sign.chains[common.ETHChain] = &failSignChainClient{MockChainClient: &MockChainClient{}, err: tc.err}
		item := haltRetainItem(c, 350, tc.memo)
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		c.Check(stored[0].FailedHeight, Equals, tc.want, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A MIGRATE whose keysign keeps failing after its party formed keeps signing
// past a base window from its first failure, up to its extended window, where
// a build failure frees the lane after that base window.
func (s *SignCoverageSuite) TestProcessTransaction_MigratePartyFailureKeepsLane(c *C) {
	afterJoin := fmt.Errorf("fail to sign tx: %w",
		tss.NewKeysignError(ttypes.Blame{FailReason: blame.TssTimeout, Round: tssMessages.KEYSIGN2Unicast}))
	for _, tc := range []struct {
		name     string
		err      error
		laterAge int64
		wantKept int
	}{
		// buffer 100: a base window from the failure at age 2000 ends at 2200
		{"party failure, past a base window of the failure", afterJoin, 2201, 1},
		{"build failure, past a base window of the failure", errBuildFailed, 2201, 0},
	} {
		sign, bridge, _ := haltRetainSigner(c, 3000, map[string]int64{})
		client := &failSignChainClient{MockChainClient: &MockChainClient{}, err: tc.err}
		sign.chains[common.ETHChain] = client
		item := haltRetainItem(c, 1000, mem.NewMigrateMemo(1000).String())
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		bridge.blockHeight = 1000 + tc.laterAge
		sign.processTransaction(stored[0])
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Check(client.signs, Equals, 1+tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A retry that loaded its copy before a routine which outlived its timeout
// saved signed bytes, and then fails, writes nothing over them, with or
// without a checkpoint of its own: both writes are a compare-and-set on the
// stored record. The next pass rebroadcasts the saved bytes without signing
// again. The terminal-round marker rows exercise the guard: a timed-out
// routine cannot save that marker today.
func (s *SignCoverageSuite) TestProcessTransaction_FailureKeepsLaterSignedTx(c *C) {
	for _, tc := range []struct {
		name       string
		signed     bool
		round7     bool
		checkpoint []byte
	}{
		{"signed bytes saved after the copy", true, false, nil},
		{"terminal-round marker saved after the copy", false, true, nil},
		{"signed bytes saved after the copy, retry returns a checkpoint", true, false, []byte("nonce-8")},
		{"terminal-round marker saved after the copy, retry returns a checkpoint", false, true, []byte("nonce-8")},
	} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		client := &failSignChainClient{MockChainClient: &MockChainClient{}, err: errBuildFailed, checkpoint: tc.checkpoint}
		sign.chains[common.ETHChain] = client
		sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
		stale := haltRetainItem(c, 350, outboundHaltOutMemo)
		saved := stale
		if tc.signed {
			saved.SignedTx = []byte("signed")
			saved.SignedHeight = 390
		}
		saved.Round7Retry = tc.round7
		saved.Checkpoint = []byte("nonce-7")
		c.Assert(sign.storage.Set(saved), IsNil)
		sign.processTransaction(stale)
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		c.Check(stored[0].SignedTx, DeepEquals, saved.SignedTx, Commentf(tc.name))
		c.Check(stored[0].Round7Retry, Equals, tc.round7, Commentf(tc.name))
		c.Check(stored[0].Checkpoint, DeepEquals, saved.Checkpoint, Commentf(tc.name))
		c.Check(stored[0].FailedHeight, Equals, int64(0), Commentf(tc.name))
		if tc.signed {
			sign.processTransaction(stored[0])
			c.Check(client.signs, Equals, 1, Commentf(tc.name))
			c.Check(client.broadcastCount, Equals, 1, Commentf(tc.name))
			c.Check(sign.storage.List(), HasLen, 0, Commentf(tc.name))
		}
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A stale unsigned copy past its failure window does not delete a record that
// a timed-out routine signed since: an EVM token's signed retry keeps the 3x
// window, so the next pass rebroadcasts those bytes without another keysign.
// With nothing signed since, the record is removed as before.
func (s *SignCoverageSuite) TestProcessTransaction_ExpiredCopyKeepsLaterSignedTx(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	for _, signedSince := range []bool{true, false} {
		sign, _, _ := haltRetainSigner(c, 330, map[string]int64{})
		sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
		client := &signedBytesChainClient{MockChainClient: &MockChainClient{}}
		sign.chains[common.ETHChain] = client
		stale := haltRetainItem(c, 100, outboundHaltOutMemo)
		stale.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		stale.FailedHeight = 120 // buffer 100: its failure window ends at 320
		saved := stale
		if signedSince {
			saved.SignedTx = []byte("signed")
			saved.SignedHeight = 325
		}
		c.Assert(sign.storage.Set(saved), IsNil)
		sign.processTransaction(stale)
		c.Check(client.signs, Equals, 0, Commentf("signed since: %v", signedSince))
		stored := sign.storage.List()
		if !signedSince {
			c.Check(stored, HasLen, 0)
			c.Assert(sign.storage.Close(), IsNil)
			continue
		}
		c.Assert(stored, HasLen, 1)
		c.Check(stored[0].SignedTx, DeepEquals, saved.SignedTx)
		sign.processTransaction(stored[0])
		c.Check(client.signs, Equals, 0)
		c.Check(client.broadcastCount, Equals, 1)
		c.Check(sign.storage.List(), HasLen, 0)
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A signed MIGRATE copy loaded before a timed-out routine raised SignedHeight
// after its failed first broadcast is past its span from the old height, but
// the stored record's span from the raised height is still open: the copy's
// drop leaves the record, and the next pass rebroadcasts the same bytes
// without another keysign.
func (s *SignCoverageSuite) TestProcessTransaction_ExpiredSignedCopyKeepsRaisedSignedHeight(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client := &signedBytesChainClient{MockChainClient: &MockChainClient{}}
	sign.chains[common.ETHChain] = client
	stale := haltRetainItem(c, 100, mem.NewMigrateMemo(100).String())
	stale.SignedTx = []byte("signed")
	stale.SignedHeight = 150 // buffer 100: its span ends at 350
	saved := stale
	saved.SignedHeight = 300 // raised after the failed first broadcast: open until 500
	c.Assert(sign.storage.Set(saved), IsNil)
	sign.processTransaction(stale)
	c.Check(client.broadcastCount, Equals, 0)
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].SignedHeight, Equals, int64(300))
	sign.processTransaction(stored[0])
	c.Check(client.signs, Equals, 0)
	c.Check(client.broadcastCount, Equals, 1)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// RemoveIfUnchanged deletes only while the stored record's signed bytes,
// SignedHeight and terminal-round marker still equal the item's.
func (s *SignCoverageSuite) TestSignerStore_RemoveIfUnchanged(c *C) {
	signed := func(it *TxOutStoreItem) { it.SignedTx, it.SignedHeight = []byte("a"), 150 }
	for _, tc := range []struct {
		name    string
		stored  func(*TxOutStoreItem)
		item    func(*TxOutStoreItem)
		present bool
		removed bool
	}{
		{"unsigned, unchanged", func(*TxOutStoreItem) {}, func(*TxOutStoreItem) {}, true, true},
		{"record gone", func(*TxOutStoreItem) {}, func(*TxOutStoreItem) {}, false, false},
		{"signed since", signed, func(*TxOutStoreItem) {}, true, false},
		{"signed, unchanged", signed, signed, true, true},
		{"SignedHeight raised since", func(it *TxOutStoreItem) { signed(it); it.SignedHeight = 300 }, signed, true, false},
		{"other bytes", func(it *TxOutStoreItem) { signed(it); it.SignedTx = []byte("b") }, signed, true, false},
		{"marked since", func(it *TxOutStoreItem) { it.Round7Retry = true }, func(*TxOutStoreItem) {}, true, false},
		{"marked, unchanged", func(it *TxOutStoreItem) { it.Round7Retry = true }, func(it *TxOutStoreItem) { it.Round7Retry = true }, true, true},
		{"only the checkpoint and failure height differ", func(it *TxOutStoreItem) { it.Checkpoint, it.FailedHeight = []byte("nonce-7"), 380 }, func(*TxOutStoreItem) {}, true, true},
	} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		item := haltRetainItem(c, 100, outboundHaltOutMemo)
		stored := item
		tc.stored(&stored)
		if tc.present {
			c.Assert(sign.storage.Set(stored), IsNil)
		}
		tc.item(&item)
		removed, err := sign.storage.RemoveIfUnchanged(item)
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Check(removed, Equals, tc.removed, Commentf(tc.name))
		want := 0
		if tc.present && !tc.removed {
			want = 1
		}
		c.Check(sign.storage.List(), HasLen, want, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// RecordCheckpoint writes over the stored record unless it now holds signed
// bytes other than the item's or a terminal-round marker the item lacks. A
// record that is gone is written.
func (s *SignCoverageSuite) TestSignerStore_RecordCheckpoint(c *C) {
	for _, tc := range []struct {
		name    string
		stored  func(TxOutStoreItem) (TxOutStoreItem, bool)
		item    func(*TxOutStoreItem)
		written bool
	}{
		{"unexposed record", func(it TxOutStoreItem) (TxOutStoreItem, bool) { return it, true }, func(*TxOutStoreItem) {}, true},
		{"record gone", func(it TxOutStoreItem) (TxOutStoreItem, bool) { return it, false }, func(*TxOutStoreItem) {}, true},
		{"signed bytes, item unsigned", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.SignedTx = []byte("a"); return it, true }, func(*TxOutStoreItem) {}, false},
		{"signed bytes, item signed other bytes", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.SignedTx = []byte("a"); return it, true }, func(i *TxOutStoreItem) { i.SignedTx = []byte("b") }, false},
		{"signed bytes, item carries them", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.SignedTx = []byte("a"); return it, true }, func(i *TxOutStoreItem) { i.SignedTx = []byte("a") }, true},
		{"unsigned record, item signed", func(it TxOutStoreItem) (TxOutStoreItem, bool) { return it, true }, func(i *TxOutStoreItem) { i.SignedTx = []byte("b") }, true},
		{"terminal-round marker, item lacks it", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.Round7Retry = true; return it, true }, func(*TxOutStoreItem) {}, false},
		{"terminal-round marker, item carries it", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.Round7Retry = true; return it, true }, func(i *TxOutStoreItem) { i.Round7Retry = true }, true},
		{"unmarked record, item marked", func(it TxOutStoreItem) (TxOutStoreItem, bool) { return it, true }, func(i *TxOutStoreItem) { i.Round7Retry = true }, true},
		// the marker guard: a copy without the stored marker never replaces it,
		// even with unsaved bytes (nothing in signAndBroadcast clears the marker)
		{"terminal-round marker, item signed without it", func(it TxOutStoreItem) (TxOutStoreItem, bool) { it.Round7Retry = true; return it, true }, func(i *TxOutStoreItem) { i.SignedTx = []byte("b") }, false},
	} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		item := haltRetainItem(c, 350, outboundHaltOutMemo)
		stored, present := tc.stored(item)
		stored.Checkpoint = []byte("nonce-7")
		if present {
			c.Assert(sign.storage.Set(stored), IsNil)
		}
		tc.item(&item)
		item.Checkpoint = []byte("nonce-8")
		written, err := sign.storage.RecordCheckpoint(item)
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Check(written, Equals, tc.written, Commentf(tc.name))
		list := sign.storage.List()
		c.Assert(list, HasLen, 1, Commentf(tc.name))
		want := stored
		if tc.written {
			want = item
		}
		c.Check(list[0].Checkpoint, DeepEquals, want.Checkpoint, Commentf(tc.name))
		c.Check(list[0].SignedTx, DeepEquals, want.SignedTx, Commentf(tc.name))
		c.Check(list[0].Round7Retry, Equals, want.Round7Retry, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// The compare-and-set writes keep a tracked submission's repair guard in step
// with its record, as Set and Remove do: a copy that predates the submission
// neither overwrites nor removes it, the past-window drop takes the guard with
// the record, and a rejection's signed retry clears it.
func (s *SignCoverageSuite) TestSignerStore_CompareAndSetKeepsRepairGuard(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	item := haltRetainItem(c, 100, outboundHaltOutMemo)
	item.TxOutItem.Chain = common.XRPChain
	guarded := func() bool {
		pending, err := sign.storage.CacheRepairPending(item.TxOutItem.CacheHash())
		c.Assert(err, IsNil)
		return pending
	}
	pending := item
	pending.SignedTx, pending.SignedHeight, pending.PendingTxID = []byte("a"), 150, "accepted"
	c.Assert(sign.storage.Set(pending), IsNil)
	c.Assert(guarded(), Equals, true)

	stale := pending
	stale.PendingTxID = ""
	stale.Checkpoint = []byte("nonce-8")
	written, err := sign.storage.RecordCheckpoint(stale)
	c.Assert(err, IsNil)
	c.Check(written, Equals, false)
	removed, err := sign.storage.RemoveIfUnchanged(stale)
	c.Assert(err, IsNil)
	c.Check(removed, Equals, false)
	c.Check(guarded(), Equals, true)
	c.Assert(sign.storage.List(), HasLen, 1)

	removed, err = sign.storage.RemoveIfUnchanged(pending)
	c.Assert(err, IsNil)
	c.Check(removed, Equals, true)
	c.Check(guarded(), Equals, false)
	c.Check(sign.storage.List(), HasLen, 0)

	c.Assert(sign.storage.Set(pending), IsNil)
	retry := pending
	retry.PendingTxID = ""
	written, err = sign.storage.RecordSignedRetry(retry)
	c.Assert(err, IsNil)
	c.Check(written, Equals, true)
	c.Check(guarded(), Equals, false)
	list := sign.storage.List()
	c.Assert(list, HasLen, 1)
	c.Check(list[0].PendingTxID, Equals, "")
	c.Check(list[0].SignedTx, DeepEquals, pending.SignedTx)
	c.Assert(sign.storage.Close(), IsNil)
}

// A write made from the stored record goes back under the key the record was
// read from, not one derived from its fields (see RetrievalKey).
func (s *SignCoverageSuite) TestSignerStore_StoredWriteKeepsRetrievalKey(c *C) {
	sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
	item := haltRetainItem(c, 100, outboundHaltOutMemo)
	item.RetrievalKey = txOutPrefix + "retrieved"
	c.Assert(sign.storage.Set(item), IsNil)
	marked, err := sign.storage.MarkFailedAt(item, 380)
	c.Assert(err, IsNil)
	c.Check(marked, Equals, true)
	list := sign.storage.List()
	c.Assert(list, HasLen, 1)
	c.Check(list[0].RetrievalKey, Equals, item.RetrievalKey)
	c.Check(list[0].FailedHeight, Equals, int64(380))
	cleared, err := sign.storage.ClearFailedHeight(item)
	c.Assert(err, IsNil)
	c.Check(cleared, Equals, true)
	list = sign.storage.List()
	c.Assert(list, HasLen, 1)
	c.Check(list[0].FailedHeight, Equals, int64(0))
	c.Assert(sign.storage.Close(), IsNil)
}
