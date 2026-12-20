package signer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// A signed EVM token retry has a 3x base window, but dead bytes hold its lane
// only one period from both its height and SignedHeight, as a failing unsigned
// item does. One signed late, after a halt, still gets that span from
// SignedHeight, up to the base window. Older records without SignedHeight, and
// items whose base window is one period, keep the base window.
func (s *SignCoverageSuite) TestSignedRetryExpired_SpanFromSignedHeight(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	clock := signingClock{period: 300}
	const buffer = 100
	token := func(height, signedHeight int64) (TxOutStoreItem, types.TxOutItem) {
		item := haltRetainItem(c, height, outboundHaltOutMemo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		item.SignedTx = []byte("signed")
		item.SignedHeight = signedHeight
		return item, item.TxOutItem
	}
	for _, tc := range []struct {
		name         string
		height       int64
		signedHeight int64
		gas          bool
		now          int64
		want         bool
	}{
		// span from SignedHeight 105: now - 300 > 105 - 100
		{"token signed early, inside its span", 100, 105, false, 305, false},
		{"token signed early, past its span", 100, 105, false, 306, true},
		// signed late: the span from SignedHeight meets the base window
		{"token signed late, inside", 100, 700, false, 900, false},
		{"token signed late, past the base window", 100, 700, false, 901, true},
		// no SignedHeight (a record from before it was saved): base window
		{"token without SignedHeight", 100, 0, false, 900, false},
		{"token without SignedHeight, past base", 100, 0, false, 901, true},
		// a gas asset's base window is one period already
		{"gas asset", 100, 105, true, 300, false},
		{"gas asset, past base", 100, 105, true, 301, true},
	} {
		item, tx := token(tc.height, tc.signedHeight)
		if tc.gas {
			item.TxOutItem.Coins = common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1000))}
			tx = item.TxOutItem
		}
		c.Check(signedRetryExpired(item, tx, clock, tc.now, buffer, true), Equals, tc.want, Commentf(tc.name))
	}
}

// RecordSignedRetry keeps the larger SignedHeight for the same bytes, so a
// failed rebroadcast cannot roll back the height a routine that outlived its
// timeout raised. Other signed bytes or a terminal-round marker the item lacks
// keep the stored record; a record that is gone, removed by a broadcast that
// landed or by the prune, is not brought back.
func (s *SignCoverageSuite) TestSignerStore_RecordSignedRetry(c *C) {
	signed := func(height int64) func(*TxOutStoreItem) {
		return func(it *TxOutStoreItem) { it.SignedTx, it.SignedHeight = []byte("a"), height }
	}
	for _, tc := range []struct {
		name       string
		stored     func(*TxOutStoreItem)
		present    bool
		item       func(*TxOutStoreItem)
		written    bool
		wantHeight int64
		wantTx     string
	}{
		// the race: attempt 1 raised it to 1060 after attempt 2 loaded 1000
		{"same bytes, stored height raised", signed(1060), true, signed(1000), true, 1060, "a"},
		{"same bytes, item height higher", signed(1000), true, signed(1060), true, 1060, "a"},
		{"unsigned record", func(*TxOutStoreItem) {}, true, signed(1000), true, 1000, "a"},
		{"record gone", func(*TxOutStoreItem) {}, false, signed(1000), false, 0, ""},
		{"other bytes kept", func(it *TxOutStoreItem) { it.SignedTx, it.SignedHeight = []byte("b"), 900 }, true, signed(1000), false, 900, "b"},
		{"terminal-round marker kept", func(it *TxOutStoreItem) { signed(1000)(it); it.Round7Retry = true }, true, signed(1000), false, 1000, "a"},
	} {
		sign, _, _ := haltRetainSigner(c, 1100, map[string]int64{})
		item := haltRetainItem(c, 900, mem.NewMigrateMemo(900).String())
		stored := item
		tc.stored(&stored)
		if tc.present {
			c.Assert(sign.storage.Set(stored), IsNil)
		}
		tc.item(&item)
		written, err := sign.storage.RecordSignedRetry(item)
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Check(written, Equals, tc.written, Commentf(tc.name))
		list := sign.storage.List()
		if !tc.present {
			c.Check(list, HasLen, 0, Commentf(tc.name))
			c.Assert(sign.storage.Close(), IsNil)
			continue
		}
		c.Assert(list, HasLen, 1, Commentf(tc.name))
		c.Check(list[0].SignedHeight, Equals, tc.wantHeight, Commentf(tc.name))
		c.Check(string(list[0].SignedTx), Equals, tc.wantTx, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// MarkFailedAt sets only FailedHeight, on an existing unexposed record with
// none yet: the rest of the stored record (gas, checkpoint) is kept.
func (s *SignCoverageSuite) TestSignerStore_MarkFailedAt(c *C) {
	for _, tc := range []struct {
		name    string
		stored  func(*TxOutStoreItem)
		present bool
		height  int64
		written bool
		want    int64
	}{
		{"unexposed record", func(*TxOutStoreItem) {}, true, 400, true, 400},
		{"record gone", func(*TxOutStoreItem) {}, false, 400, false, 0},
		{"first failure kept", func(it *TxOutStoreItem) { it.FailedHeight = 380 }, true, 400, false, 380},
		{"signed since", func(it *TxOutStoreItem) { it.SignedTx = []byte("a") }, true, 400, false, 0},
		{"terminal-round marker", func(it *TxOutStoreItem) { it.Round7Retry = true }, true, 400, false, 0},
		{"no height", func(*TxOutStoreItem) {}, true, 0, false, 0},
	} {
		sign, _, _ := haltRetainSigner(c, 400, map[string]int64{})
		item := haltRetainItem(c, 350, outboundHaltOutMemo)
		stored := item
		stored.Checkpoint = []byte("nonce-7")
		tc.stored(&stored)
		if tc.present {
			c.Assert(sign.storage.Set(stored), IsNil)
		}
		written, err := sign.storage.MarkFailedAt(item, tc.height)
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Check(written, Equals, tc.written, Commentf(tc.name))
		list := sign.storage.List()
		if !tc.present {
			c.Check(list, HasLen, 0, Commentf(tc.name))
		} else {
			c.Assert(list, HasLen, 1, Commentf(tc.name))
			c.Check(list[0].FailedHeight, Equals, tc.want, Commentf(tc.name))
			c.Check(list[0].Checkpoint, DeepEquals, []byte("nonce-7"), Commentf(tc.name))
		}
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// hangingSignChainClient blocks SignTx until release is closed, or returns
// err at once when it is set.
type hangingSignChainClient struct {
	*MockChainClient
	entered chan struct{}
	release chan struct{}
	err     error
}

func (h *hangingSignChainClient) SignTx(tai types.TxOutItem, height int64) ([]byte, []byte, *types.TxInItem, error) {
	close(h.entered)
	if h.err != nil {
		return nil, nil, nil, h.err
	}
	<-h.release
	return nil, nil, nil, errMimirUnavailable
}

// An attempt that reaches SignTx and outlives processTransaction's timeout
// starts the item's failure clock at the height it started at, as a SignTx
// error does: otherwise an EVM token whose keysign hangs every time would
// hold its lane until age 3x. A MIGRATE with its window open is exempt, as
// from a failure after the party formed; with the gate closed it is not. A
// retain whose own error wraps a deadline starts nothing. The attempt's
// context ends once SignTx is entered (for a hang), not on a wall clock, so a
// slow runner cannot end it before signing starts.
func (s *SignCoverageSuite) TestProcessTransaction_TimeoutStartsFailureClock(c *C) {
	saved := signingContext
	defer func() { signingContext = saved }()
	wrappedDeadline := fmt.Errorf("%w: nonce read: %w", chainclienttypes.ErrPrerequisiteUnreadable, context.DeadlineExceeded)
	for _, tc := range []struct {
		name       string
		memo       string
		gateOpen   bool
		err        error
		wantFailed int64
	}{
		{"outbound", outboundHaltOutMemo, false, nil, 400},
		{"MIGRATE, gate closed", mem.NewMigrateMemo(380).String(), false, nil, 400},
		{"MIGRATE, gate open", mem.NewMigrateMemo(380).String(), true, nil, 0},
		{"retain wrapping a deadline", outboundHaltOutMemo, false, wrappedDeadline, 0},
	} {
		sign, bridge, _ := haltRetainSigner(c, 400, map[string]int64{})
		// the mock advertises the MIGRATE window unless told otherwise
		bridge.gateClosed = !tc.gateOpen
		client := &hangingSignChainClient{MockChainClient: &MockChainClient{}, entered: make(chan struct{}), release: make(chan struct{}), err: tc.err}
		sign.chains[common.ETHChain] = client
		hangs := tc.err == nil
		signingContext = func(common.Chain) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				// a hang times out once SignTx is entered; the bound only stops
				// a regression that never reaches SignTx from hanging the suite
				select {
				case <-client.entered:
					if hangs {
						cancel()
					}
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					cancel()
				}
			}()
			return ctx, cancel
		}
		item := haltRetainItem(c, 380, tc.memo)
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(sign.storage.List()[0])
		select {
		case <-client.entered:
		default:
			c.Fatalf("%s: the attempt never reached SignTx", tc.name)
		}
		stored := sign.storage.List()
		c.Assert(stored, HasLen, 1, Commentf(tc.name))
		c.Check(stored[0].FailedHeight, Equals, tc.wantFailed, Commentf(tc.name))
		close(client.release)
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// Two attempts rebroadcast the same signed MIGRATE: attempt 1 outlived its
// timeout and raised SignedHeight to 1060 after attempt 2 loaded the record at
// 1000. Attempt 2's broadcast then fails too, and its write keeps 1060.
func (s *SignCoverageSuite) TestSignAndBroadcast_FailedRebroadcastKeepsSignedHeight(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 1080, map[string]int64{})
	bridge.constants[constants.MigrateSigningWindow.String()] = 1
	client := &signedBytesChainClient{MockChainClient: &MockChainClient{}, broadcastErr: errMimirUnavailable}
	sign.chains[common.ETHChain] = client
	item := haltRetainItem(c, 900, mem.NewMigrateMemo(900).String())
	item.SignedTx = []byte("signed")
	item.SignedHeight = 1060
	c.Assert(sign.storage.Set(item), IsNil)
	attempt2 := item
	attempt2.SignedHeight = 1000
	_, _, err := sign.signAndBroadcast(attempt2)
	c.Assert(err, NotNil)
	c.Check(client.broadcastCount, Equals, 1)
	stored := sign.storage.List()
	c.Assert(stored, HasLen, 1)
	c.Check(stored[0].SignedHeight, Equals, int64(1060))
	c.Assert(sign.storage.Close(), IsNil)
}

var (
	laneTokenMemo = "OUT:" + strings.Repeat("A", 64)
	laneNextMemo  = "OUT:" + strings.Repeat("B", 64)
)

// laneChainClient signs every item, but the token outbound's broadcasts are
// always rejected, or with hang set its keysign blocks until release closes.
type laneChainClient struct {
	*MockChainClient
	mu      sync.Mutex
	signs   map[string]int
	hang    bool
	entered chan struct{}
	release chan struct{}
}

func (l *laneChainClient) SignTx(tai types.TxOutItem, _ int64) ([]byte, []byte, *types.TxInItem, error) {
	l.mu.Lock()
	l.signs[tai.Memo]++
	hang := l.hang && tai.Memo == laneTokenMemo
	l.mu.Unlock()
	if hang {
		l.entered <- struct{}{}
		<-l.release
		return nil, nil, nil, errMimirUnavailable
	}
	return []byte("signed " + tai.Memo), nil, nil, nil
}

func (l *laneChainClient) BroadcastTx(tx types.TxOutItem, b []byte) (string, error) {
	if tx.Memo == laneTokenMemo {
		return "", errors.New("broadcast rejected")
	}
	return l.MockChainClient.BroadcastTx(tx, b)
}

func (l *laneChainClient) signCount(memo string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.signs[memo]
}

// An EVM token outbound that keeps failing heads its vault's ETH lane, with an
// ordinary outbound behind it. Its 3x window would hold the lane until age 800
// (expiry at 901); the failure span releases it one period, less the buffer,
// after both its height and the height its signing started (or its first
// failure), and the outbound behind it then signs. Its signed bytes are only
// rebroadcast, never signed again. One signed late, after a halt, keeps that
// span from its SignedHeight.
func (s *SignCoverageSuite) TestSpawnSignings_FailingEVMTokenReleasesLane(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	saved := signingContext
	defer func() { signingContext = saved }()
	for _, tc := range []struct {
		name       string
		hang       bool  // the keysign times out instead of signing
		haltUntil  int64 // signing is halted before this height
		signAt     int64 // the first pass that can sign the token
		nextHeight int64 // the outbound behind it, stored from signAt
		lastKept   int64 // the last height the token still holds the lane
		wantSigns  int   // token SignTx calls
	}{
		{"signed, broadcasts rejected", false, 0, 150, 300, 350, 1},
		{"keysign times out", true, 0, 150, 300, 350, 2},
		{"signed late, after a halt", false, 600, 600, 700, 800, 1},
	} {
		sign, bridge, _ := haltRetainSigner(c, tc.signAt, map[string]int64{})
		bridge.vault.Status = ttypes.VaultStatus_ActiveVault
		client := &laneChainClient{
			MockChainClient: &MockChainClient{},
			signs:           map[string]int{},
			hang:            tc.hang,
			entered:         make(chan struct{}, 8),
			release:         make(chan struct{}),
		}
		sign.chains[common.ETHChain] = client
		sign.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
		// a hung keysign times out once it is entered, not on a wall clock
		signingContext = func(common.Chain) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				select {
				case <-client.entered:
					cancel()
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					cancel()
				}
			}()
			return ctx, cancel
		}
		p, err := newPipeline(10)
		c.Assert(err, IsNil)
		pass := func(height int64) {
			bridge.blockHeight = height
			p.SpawnSignings(sign, bridge)
			p.Wait()
		}
		token := haltRetainItem(c, 100, laneTokenMemo)
		token.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		c.Assert(sign.storage.Set(token), IsNil)

		if tc.haltUntil > 0 {
			bridge.mimirs = map[string]int64{"HaltSigningETH": 50}
			pass(tc.haltUntil)
			c.Assert(client.signCount(laneTokenMemo), Equals, 0, Commentf(tc.name))
			c.Assert(sign.storage.List(), HasLen, 1, Commentf("%s: halted token kept", tc.name))
			bridge.mimirs = map[string]int64{}
		}
		pass(tc.signAt)
		c.Assert(client.signCount(laneTokenMemo), Equals, 1, Commentf(tc.name))
		next := haltRetainItem(c, tc.nextHeight, laneNextMemo)
		c.Assert(sign.storage.Set(next), IsNil)

		pass(tc.lastKept)
		c.Check(client.signCount(laneNextMemo), Equals, 0, Commentf("%s: lane held at %d", tc.name, tc.lastKept))
		c.Check(sign.storage.List(), HasLen, 2, Commentf(tc.name))

		pass(tc.lastKept + 1)
		pass(tc.lastKept + 1)
		c.Check(client.signCount(laneTokenMemo), Equals, tc.wantSigns, Commentf(tc.name))
		c.Check(client.signCount(laneNextMemo), Equals, 1, Commentf("%s: lane released at %d", tc.name, tc.lastKept+1))
		c.Check(sign.storage.List(), HasLen, 0, Commentf(tc.name))
		close(client.release)
		c.Assert(sign.storage.Close(), IsNil)
	}
}
