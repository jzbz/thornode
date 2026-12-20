package signer

import (
	"errors"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// periodMimirErrBridge fails only the SIGNINGTRANSACTIONPERIOD mimir read.
type periodMimirErrBridge struct {
	*mockSignBridge
}

func (b *periodMimirErrBridge) GetMimir(key string) (int64, error) {
	if key == constants.SigningTransactionPeriod.String() {
		return 0, errors.New("mimir unavailable")
	}
	return b.mockSignBridge.GetMimir(key)
}

func (b *periodMimirErrBridge) GetMimirWithRef(template, ref string) (int64, error) {
	return b.mockSignBridge.GetMimirWithRef(template, ref)
}

// signingClockAt reads the period LackSigning reschedules by: a positive
// SIGNINGTRANSACTIONPERIOD mimir. An unset mimir (-1) leaves the constant, as
// does 0, under which LackSigning reschedules nothing. A failed read is an
// error, not the constant.
func (s *SignCoverageSuite) TestSigningClockAt_ReschedulePeriod(c *C) {
	for _, tc := range []struct {
		mimirs map[string]int64
		want   int64
	}{
		{map[string]int64{}, 0},
		{map[string]int64{constants.SigningTransactionPeriod.String(): -1}, 0},
		{map[string]int64{constants.SigningTransactionPeriod.String(): 0}, 0},
		{map[string]int64{constants.SigningTransactionPeriod.String(): 200}, 200},
		{map[string]int64{constants.SigningTransactionPeriod.String(): 600}, 600},
	} {
		sign, _, _ := haltRetainSigner(c, 1000, tc.mimirs)
		clock, err := sign.signingClockAt(1000)
		c.Assert(err, IsNil)
		c.Check(clock.period, Equals, int64(300))
		c.Check(clock.reschedulePeriod, Equals, tc.want, Commentf("%v", tc.mimirs))
		c.Assert(sign.storage.Close(), IsNil)
	}

	sign, bridge, _ := haltRetainSigner(c, 1000, map[string]int64{})
	sign.thorchainBridge = &periodMimirErrBridge{bridge}
	_, err := sign.signingClockAt(1000)
	c.Check(err, ErrorMatches, ".*mimir unavailable.*")
	c.Assert(sign.storage.Close(), IsNil)
}

// periodFor gives an outbound LackSigning can reschedule the mimir period, and
// a MIGRATE the constant, which migrateFunds marks it stale on. With the gate
// closed a mimir longer than the constant does not apply.
func (s *SignCoverageSuite) TestSigningClockPeriodFor(c *C) {
	out := haltRetainItem(c, 150, outboundHaltOutMemo).TxOutItem
	migrate := haltRetainItem(c, 150, mem.NewMigrateMemo(150).String()).TxOutItem
	for _, extended := range []bool{true, false} {
		longer := int64(600)
		if !extended {
			longer = 300
		}
		comment := Commentf("extended %t", extended)
		c.Check(signingClock{period: 300}.periodFor(out, extended), Equals, int64(300), comment)
		c.Check(signingClock{period: 300, reschedulePeriod: 200}.periodFor(out, extended), Equals, int64(200), comment)
		c.Check(signingClock{period: 300, reschedulePeriod: 600}.periodFor(out, extended), Equals, longer, comment)
		c.Check(signingClock{period: 300, reschedulePeriod: 200}.periodFor(migrate, extended), Equals, int64(300), comment)
	}
}

// With SIGNINGTRANSACTIONPERIOD at 200, LackSigning reschedules an EVM token
// outbound at age 3 × 200 = 600. The signer must stop the reschedule buffer
// (100 here) before that: the last signing is at age 500, where the constant
// alone would have allowed signing until age 800, across the reschedule.
func (s *SignCoverageSuite) TestProcessTransaction_EVMTokenStopsBeforeMimirReschedule(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	const scheduled = int64(1000)
	reschedule := ttypes.TxOutItem{Chain: common.ETHChain, Coin: common.NewCoin(usdc, cosmos.NewUint(1000))}.SigningTransactionPeriod(200)
	c.Assert(reschedule, Equals, int64(600))

	for _, tc := range []struct {
		mimir     int64
		age       int64
		wantSigns int
	}{
		{200, 500, 1}, // last height before the buffer
		{200, 501, 0}, // inside the buffer before LackSigning's reschedule
		{200, 700, 0}, // past the reschedule
		{-1, 700, 1},  // no mimir: the constant's 3 × 300 less the buffer
		{0, 700, 1},   // 0: LackSigning reschedules nothing; the constant applies
		{600, 1600, 1},
		{600, 1701, 0},
	} {
		mimirs := map[string]int64{constants.SigningTransactionPeriod.String(): tc.mimir}
		sign, _, client := haltRetainSigner(c, scheduled+tc.age, mimirs)
		item := haltRetainItem(c, scheduled, outboundHaltOutMemo)
		item.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		comment := Commentf("mimir %d, age %d", tc.mimir, tc.age)
		c.Check(client.signs, Equals, tc.wantSigns, comment)
		c.Check(sign.storage.List(), HasLen, 0, comment)
		c.Assert(sign.storage.Close(), IsNil)
	}
}

// A failed SIGNINGTRANSACTIONPERIOD read keeps the item unsigned for the next
// pass: the window may be shorter than the constant says.
func (s *SignCoverageSuite) TestProcessTransaction_PeriodMimirReadErrorKeepsItem(c *C) {
	sign, bridge, client := haltRetainSigner(c, 1100, map[string]int64{})
	sign.thorchainBridge = &periodMimirErrBridge{bridge}
	item := haltRetainItem(c, 1000, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Check(client.signs, Equals, 0)
	c.Check(sign.storage.List(), HasLen, 1)
	c.Assert(sign.storage.Close(), IsNil)
}

// The halt prune measures an outbound on the mimir period too, and a MIGRATE
// on the constant.
func (s *SignCoverageSuite) TestDropStaleHalted_UsesReschedulePeriod(c *C) {
	clock := signingClock{period: 300, reschedulePeriod: 200}
	sign, _, _ := haltRetainSigner(c, 1150, map[string]int64{})
	out := haltRetainItem(c, 1000, outboundHaltOutMemo)
	migrate := haltRetainItem(c, 1000, mem.NewMigrateMemo(1000).String())
	c.Assert(sign.storage.Set(out), IsNil)
	c.Assert(sign.storage.Set(migrate), IsNil)
	// age 150: past 200 less the buffer of 100, inside 300 less the buffer
	sign.dropStaleHalted(out, 1150, clock, false, true)
	sign.dropStaleHalted(migrate, 1150, clock, false, true)
	items := sign.storage.List()
	c.Assert(items, HasLen, 1)
	c.Check(items[0].TxOutItem.Memo, Equals, migrate.TxOutItem.Memo)
	c.Assert(sign.storage.Close(), IsNil)
}

// halfBlockTimeBridge reports half the reference block time.
type halfBlockTimeBridge struct {
	*mockSignBridge
}

func (b *halfBlockTimeBridge) GetBlockTime() (int64, constants.BlockTimeHistory, error) {
	ms := constants.ThorchainBlockTime.Milliseconds() / 2
	return ms, constants.BlockTimeHistory{{Height: 1, Ms: ms}}, nil
}

func (b *halfBlockTimeBridge) GetMimirWithRef(template, ref string) (int64, error) {
	return b.mockSignBridge.GetMimirWithRef(template, ref)
}

// The mimir is in reference blocks, as LackSigning reads it: at half the
// block time, 200 reference blocks are 400 blocks.
func (s *SignCoverageSuite) TestSigningClockAt_ScalesMimirToBlockTime(c *C) {
	sign, bridge, _ := haltRetainSigner(c, 1000, map[string]int64{constants.SigningTransactionPeriod.String(): 200})
	half := &halfBlockTimeBridge{bridge}
	sign.thorchainBridge = half
	sign.constantsProvider = NewConstantsProvider(half)
	clock, err := sign.signingClockAt(1000)
	c.Assert(err, IsNil)
	c.Check(clock.blockTimeMs, Equals, constants.ThorchainBlockTime.Milliseconds()/2)
	c.Check(clock.reschedulePeriod, Equals, int64(400))
	c.Assert(sign.storage.Close(), IsNil)
}

// A mimir at or below the reschedule buffer leaves an outbound no window: the
// signer drops it unsigned rather than sign inside the buffer before
// LackSigning's reschedule.
func (s *SignCoverageSuite) TestProcessTransaction_MimirWithinBufferSignsNothing(c *C) {
	sign, _, client := haltRetainSigner(c, 1001, map[string]int64{constants.SigningTransactionPeriod.String(): 100})
	item := haltRetainItem(c, 1000, outboundHaltOutMemo)
	c.Assert(sign.storage.Set(item), IsNil)
	sign.processTransaction(item)
	c.Check(client.signs, Equals, 0)
	c.Check(sign.storage.List(), HasLen, 0)
	c.Assert(sign.storage.Close(), IsNil)
}

// Before THORNode lists MigrateSigningWindow, its migrateFunds reserves an
// ordinary outbound's funds from a retiring vault's migration for one constant
// period only, so the signer keeps the window it had before the gate: an EVM
// token outbound does not get its 3x lifetime, and a mimir longer than the
// constant does not apply. Past that window and inside the extended one, an
// unreadable gate keeps the item unsigned; past both, it is dropped.
func (s *SignCoverageSuite) TestProcessTransaction_ExtendedWindowsWaitForGate(c *C) {
	usdc, err := common.NewAsset(usdcAsset)
	c.Assert(err, IsNil)
	const scheduled = int64(1000)
	for _, tc := range []struct {
		name      string
		token     bool
		mimir     int64
		gate      string // open, closed or unknown
		age       int64
		wantSigns int
		wantKept  int
	}{
		{"token, gate open", true, -1, "open", 500, 1, 0},
		{"token, gate closed", true, -1, "closed", 500, 0, 0},
		{"token, gate closed, inside the constant", true, -1, "closed", 200, 1, 0},
		{"token, gate unknown", true, -1, "unknown", 500, 0, 1},
		{"token, gate unknown, past both", true, -1, "unknown", 801, 0, 0},
		{"longer mimir, gate open", false, 600, "open", 450, 1, 0},
		{"longer mimir, gate closed", false, 600, "closed", 450, 0, 0},
		{"longer mimir, gate unknown", false, 600, "unknown", 450, 0, 1},
		{"shorter mimir, gate closed", false, 200, "closed", 101, 0, 0},
	} {
		mimirs := map[string]int64{constants.SigningTransactionPeriod.String(): tc.mimir}
		sign, bridge, client := haltRetainSigner(c, scheduled+tc.age, mimirs)
		switch tc.gate {
		case "closed":
			bridge.gateClosed = true
		case "unknown":
			bridge.gateErr = errors.New("constants unavailable")
		}
		item := haltRetainItem(c, scheduled, outboundHaltOutMemo)
		if tc.token {
			item.TxOutItem.Coins = common.Coins{common.NewCoin(usdc, cosmos.NewUint(1000))}
		}
		c.Assert(sign.storage.Set(item), IsNil)
		sign.processTransaction(item)
		c.Check(client.signs, Equals, tc.wantSigns, Commentf(tc.name))
		c.Check(sign.storage.List(), HasLen, tc.wantKept, Commentf(tc.name))
		c.Assert(sign.storage.Close(), IsNil)
	}
}
