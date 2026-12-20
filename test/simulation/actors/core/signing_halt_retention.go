package core

import (
	"errors"
	"fmt"
	rand "math/rand/v2"
	"strings"
	"time"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/constants"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	"gitlab.com/thorchain/thornode/v3/test/simulation/pkg/thornode"
	. "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
)

////////////////////////////////////////////////////////////////////////////////////////
// SigningHaltRetentionActor
////////////////////////////////////////////////////////////////////////////////////////

// signingHaltKey is the halt the stage sets and lifts.
const signingHaltKey = "HaltSigningBTC"

// signingHaltHoldBlocks is how long the halt holds the scheduled outbound. It
// is well inside the signer's window and THORChain's reschedule period on
// mocknet, so a retained outbound signs soon after the halt lifts.
const signingHaltHoldBlocks int64 = 20

// signingHaltLiftMargin is how long before the actor's own timeout the halt is
// lifted. The framework has no cleanup hook on timeout, so without this a stuck
// op would leave signing halted for every later stage.
const signingHaltLiftMargin = 2 * time.Minute

// signingHaltClearAttempts bounds the cleanup retries when the actor ends early.
const signingHaltClearAttempts = 10

// SigningHaltRetentionActor halts BTC signing, swaps ETH to BTC, holds the halt
// while the outbound is queued, then lifts it. The outbound must not sign during
// the halt, and must be observed before LackSigning's reschedule age: Bifrost
// keeps a queued outbound through a signing halt, so it signs as soon as the
// halt lifts, while a dropped one waits for LackSigning.
//
// That age is the network's SigningTransactionPeriod (a Mimir override, else
// the constant), read when the stage starts: a dropped item is only signed once
// LackSigning reissues it, so one still pending at that age, or observed at or
// past it, may be the reissue, not the retained item. A reschedule does not
// move the height the stages endpoint reports (voter.OutboundHeight is written
// once), so the age, not a height comparison, is what catches it. LackSigning
// measures the period in reference blocks of wall-clock time over the block
// time history, so the stage measures ages the same way.
//
// The outbound must also be signed after the lift took effect: one whose
// observation reached consensus at height C was signed at C-1 or earlier, so
// if the halt still reads as set at C-1 it was signed under the halt, while
// the lift vote was pending.
type SigningHaltRetentionActor struct {
	*SwapActor

	start        time.Time
	haltSet      bool
	liftSent     bool // the lift vote was broadcast
	haltDeadline time.Time

	// reschedulePeriodMs is LackSigning's reschedule age in milliseconds of
	// reference time, read at the start.
	reschedulePeriodMs int64

	// sendMimir, readMimirs, readClock and readHaltAt are the network calls,
	// replaceable in tests.
	sendMimir  func(config *OpConfig, value int64) error
	readMimirs func() (map[string]int64, error)
	readClock  func() (haltStageClock, error)
	readHaltAt func(height int64) (int64, error)
	clearDelay time.Duration
}

// haltStageClock is what the stage needs from /thorchain/constants to measure
// ages as LackSigning does.
type haltStageClock struct {
	refMs   int64 // the reference block time (the BlockTimeMs constant)
	blockMs int64 // the current block time
	history constants.BlockTimeHistory
	// signingPeriod is the SigningTransactionPeriod constant as the endpoint
	// shows it: in blocks of the current block time
	signingPeriod int64
}

// elapsedMs is the wall-clock time from block from to block to, as THORChain
// measures it.
func (c haltStageClock) elapsedMs(from, to int64) int64 {
	return c.history.ElapsedMs(from, to, c.refMs)
}

// NewSigningHaltRetentionActor wraps an ETH => BTC swap in a HaltSigningBTC
// window: the halt is set before the swap and lifted after the outbound has
// been queued for signingHaltHoldBlocks.
func NewSigningHaltRetentionActor(rng *rand.Rand) *Actor {
	a := newSigningHaltRetentionActor(rng)
	a.Ops = a.ops()
	return &a.Actor
}

func newSigningHaltRetentionActor(rng *rand.Rand) *SigningHaltRetentionActor {
	swap := newSwapActor(common.ETHAsset, common.BTCAsset, rng)
	// an unfunded swap must fail the stage, not pass without testing anything
	swap.requireOutbound = true
	swap.Name = fmt.Sprintf("Signing halt retains outbound (%s => %s)", swap.from, swap.to)
	swap.Timeout += 10 * time.Minute
	a := &SigningHaltRetentionActor{
		SwapActor:  swap,
		readMimirs: thornode.GetMimirs,
		readClock:  readHaltStageClock,
		readHaltAt: func(height int64) (int64, error) { return thornode.GetMimirAt(signingHaltKey, height) },
		clearDelay: 2 * time.Second,
	}
	a.sendMimir = a.broadcastMimir
	return a
}

// ops lists the stage's ops in order: the halt, the swap's send ops, the
// hold, the lift, the resume check, then the swap's own outbound verification.
// Every op that runs while the halt is set lifts it if the actor ends early or
// runs past the halt deadline.
func (a *SigningHaltRetentionActor) ops() []Op {
	swapOps := a.SwapActor.Ops
	send, verify := swapOps[:len(swapOps)-1], swapOps[len(swapOps)-1]
	ops := []Op{a.setHalt, a.whileHalted(a.waitHaltActive)}
	for _, op := range send {
		ops = append(ops, a.whileHalted(op))
	}
	return append(ops,
		a.whileHalted(a.holdThroughHalt),
		a.whileHalted(a.liftHalt),
		a.waitSignedAfterHalt,
		verify,
	)
}

////////////////////////////////////////////////////////////////////////////////////////
// Ops
////////////////////////////////////////////////////////////////////////////////////////

func (a *SigningHaltRetentionActor) setHalt(config *OpConfig) OpResult {
	// The framework's timeout counts from the actor's first op, so the
	// cleanup deadline does too.
	if a.start.IsZero() {
		a.start = time.Now()
		a.haltDeadline = a.start.Add(a.Timeout - signingHaltLiftMargin)
	}
	if a.reschedulePeriodMs == 0 {
		clock, err := a.readClock()
		if err != nil {
			a.Log().Warn().Err(err).Msg("failed to read the block time; retrying")
			return OpResult{Continue: false}
		}
		periodMs, err := a.signingPeriodMs(clock)
		if err != nil {
			a.Log().Warn().Err(err).Msg("failed to read SigningTransactionPeriod; retrying")
			return OpResult{Continue: false}
		}
		// the hold, the lift and the signing must fit before the reschedule
		if periodMs <= 2*signingHaltHoldBlocks*clock.blockMs {
			return OpResult{
				Error: fmt.Errorf("SigningTransactionPeriod (%d ms) leaves no room for a %d-block hold at %d ms blocks before the reschedule",
					periodMs, signingHaltHoldBlocks, clock.blockMs),
				Finish: true,
			}
		}
		a.reschedulePeriodMs = periodMs
	}
	if err := a.sendMimir(config, 1); err != nil {
		a.Log().Warn().Err(err).Str("key", signingHaltKey).Msg("failed to set signing halt; retrying")
		return OpResult{Continue: false}
	}
	a.haltSet = true
	return OpResult{Continue: true}
}

// waitHaltActive waits until the halt is readable, so the outbound is
// scheduled under it.
func (a *SigningHaltRetentionActor) waitHaltActive(_ *OpConfig) OpResult {
	mimirs, err := a.readMimirs()
	if err != nil {
		a.Log().Warn().Err(err).Msg("failed to read mimirs")
		return OpResult{Continue: false}
	}
	if v, _ := GetMimirCaseInsensitive(mimirs, signingHaltKey); v <= 0 {
		return OpResult{Continue: false}
	}
	a.Log().Info().Str("key", signingHaltKey).Msg("signing halt active")
	return OpResult{Continue: true}
}

// holdThroughHalt keeps the halt while the outbound is queued, and fails if it
// signs. A completed stage carries no scheduled height, so Completed is checked
// first.
func (a *SigningHaltRetentionActor) holdThroughHalt(config *OpConfig) OpResult {
	signed, ok := a.outboundSignedStage()
	if !ok {
		return OpResult{Continue: false}
	}
	if signed.Completed {
		return a.fail(config, fmt.Errorf("outbound signed while %s was active", signingHaltKey))
	}
	if signed.BlocksSinceScheduled == nil || *signed.BlocksSinceScheduled < signingHaltHoldBlocks {
		return OpResult{Continue: false}
	}
	return OpResult{Continue: true}
}

// liftHalt lifts the halt and waits until it reads as lifted, so the resume
// check measures signing, not mimir propagation.
func (a *SigningHaltRetentionActor) liftHalt(config *OpConfig) OpResult {
	if !a.liftSent {
		if err := a.sendMimir(config, 0); err != nil {
			a.Log().Warn().Err(err).Str("key", signingHaltKey).Msg("failed to lift signing halt; retrying")
			return OpResult{Continue: false}
		}
		a.liftSent = true
	}
	// haltSet stays true until the lift reads back, so the deadline and an
	// early exit still clear a halt whose lift has not taken effect.
	mimirs, err := a.readMimirs()
	if err != nil {
		return OpResult{Continue: false}
	}
	if v, _ := GetMimirCaseInsensitive(mimirs, signingHaltKey); v > 0 {
		return OpResult{Continue: false}
	}
	a.haltSet = false
	a.Log().Info().Str("key", signingHaltKey).Msg("signing halt lifted")
	return OpResult{Continue: true}
}

// waitSignedAfterHalt waits for the outbound to be observed, after the lift
// took effect and before reschedulePeriodMs of reference time after it was
// scheduled. A dropped item is only signed after LackSigning reschedules it,
// at that age. The same age bounds both branches, so the result does not
// depend on when the stage polls.
func (a *SigningHaltRetentionActor) waitSignedAfterHalt(_ *OpConfig) OpResult {
	signed, ok := a.outboundSignedStage()
	if !ok {
		return OpResult{Continue: false}
	}
	clock, err := a.readClock()
	if err != nil {
		a.Log().Warn().Err(err).Msg("failed to read the block time")
		return OpResult{Continue: false}
	}
	if signed.Completed {
		// A completed stage omits its timing fields, and polling may resume
		// late, so read the heights from the records: the swap's scheduled
		// height, and the height its outbound's observation reached consensus.
		scheduled, observed, ok := a.outboundObservedHeights()
		if !ok {
			return OpResult{Continue: false}
		}
		// signed at observed-1 or earlier: the halt must read as lifted there
		halt, err := a.readHaltAt(observed - 1)
		if err != nil {
			a.Log().Warn().Err(err).Int64("height", observed-1).Msg("failed to read the halt before the outbound's consensus")
			return OpResult{Continue: false}
		}
		if halt > 0 {
			return OpResult{
				Error: fmt.Errorf("outbound observed at %d while %s still read %d at %d: it was signed before the lift took effect",
					observed, signingHaltKey, halt, observed-1),
				Finish: true,
			}
		}
		// One that reached consensus at or past the reschedule may be the reissue.
		age := clock.elapsedMs(scheduled, observed)
		if age >= a.reschedulePeriodMs {
			return OpResult{
				Error: fmt.Errorf("outbound observed %d ms after scheduling, at or past the %d ms reschedule: it may be the reissue, not the retained item",
					age, a.reschedulePeriodMs),
				Finish: true,
			}
		}
		a.Log().Info().Int64("observed_age_ms", age).Int64("reschedule_ms", a.reschedulePeriodMs).Msg("outbound signed after the halt, before the reschedule")
		return OpResult{Continue: true}
	}
	if signed.ScheduledOutboundHeight != nil && signed.BlocksSinceScheduled != nil {
		scheduled := *signed.ScheduledOutboundHeight
		if clock.elapsedMs(scheduled, scheduled+*signed.BlocksSinceScheduled) >= a.reschedulePeriodMs {
			return OpResult{
				Error: fmt.Errorf("outbound not signed within %d ms of scheduling after the halt lifted: the signer did not keep it",
					a.reschedulePeriodMs),
				Finish: true,
			}
		}
	}
	return OpResult{Continue: false}
}

////////////////////////////////////////////////////////////////////////////////////////
// Helpers
////////////////////////////////////////////////////////////////////////////////////////

// signingPeriodMs is LackSigning's SigningTransactionPeriod in milliseconds of
// reference time, read as GetConfigInt64Ref does: a non-negative Mimir value
// when one is set (an explicit 0 included, which leaves no reschedule to beat
// and fails the stage in setHalt), stored in reference blocks; else the
// constant. The endpoint shows the constant rounded up to blocks of the
// current block time, so off the reference block time the stage takes the
// shortest period that rounds to it, which can only fail a retained item
// observed in the last block before the reschedule, never pass a reissue.
func (a *SigningHaltRetentionActor) signingPeriodMs(clock haltStageClock) (int64, error) {
	mimirs, err := a.readMimirs()
	if err != nil {
		return 0, err
	}
	if v, ok := GetMimirCaseInsensitive(mimirs, "SigningTransactionPeriod"); ok && v >= 0 {
		return v * clock.refMs, nil
	}
	period := clock.signingPeriod
	if period <= 0 {
		return 0, fmt.Errorf("SigningTransactionPeriod is unset")
	}
	if clock.blockMs == clock.refMs {
		return period * clock.refMs, nil
	}
	return (period-1)*clock.blockMs + 1, nil
}

// readHaltStageClock reads the block time and the SigningTransactionPeriod
// constant from /thorchain/constants. Every field must be readable: the
// reference block time is the BlockTimeMs constant, which is not scaled.
func readHaltStageClock() (haltStageClock, error) {
	resp, err := thornode.GetConstants()
	if err != nil {
		return haltStageClock{}, err
	}
	clock := haltStageClock{
		refMs:         resp.Int64Values["BlockTimeMs"],
		blockMs:       resp.BlockTimeMs,
		history:       resp.BlockTimeHistory,
		signingPeriod: resp.Int64Values["SigningTransactionPeriod"],
	}
	if clock.refMs <= 0 || clock.blockMs <= 0 {
		return haltStageClock{}, fmt.Errorf("block time unreadable: reference %d ms, current %d ms", clock.refMs, clock.blockMs)
	}
	return clock, nil
}

// outboundObservedHeights returns the swap's outbound scheduling height and the
// height its observation reached consensus.
func (a *SigningHaltRetentionActor) outboundObservedHeights() (scheduled, observed int64, ok bool) {
	getDetails := a.getSwapDetails
	if getDetails == nil {
		getDetails = thornode.GetTxDetails
	}
	swap, err := getDetails(a.swapTxID)
	if err != nil {
		a.Log().Warn().Err(err).Msg("failed to get swap tx details")
		return 0, 0, false
	}
	if swap.OutboundHeight == nil || len(swap.OutTxs) == 0 || swap.OutTxs[0].Id == nil {
		return 0, 0, false
	}
	out, err := getDetails(*swap.OutTxs[0].Id)
	if err != nil {
		a.Log().Warn().Err(err).Msg("failed to get outbound tx details")
		return 0, 0, false
	}
	if out.ConsensusHeight == nil || *out.ConsensusHeight <= 0 {
		return 0, 0, false
	}
	return *swap.OutboundHeight, *out.ConsensusHeight, true
}

func (a *SigningHaltRetentionActor) outboundSignedStage() (openapi.OutboundSignedStage, bool) {
	if a.swapTxID == "" {
		return openapi.OutboundSignedStage{}, false
	}
	getStages := a.getSwapStages
	if getStages == nil {
		getStages = thornode.GetTxStages
	}
	stages, err := getStages(a.swapTxID)
	if err != nil {
		a.Log().Warn().Err(err).Msg("failed to get tx stages")
		return openapi.OutboundSignedStage{}, false
	}
	if stages.OutboundSigned == nil {
		return openapi.OutboundSignedStage{}, false
	}
	return *stages.OutboundSigned, true
}

// whileHalted wraps an op that runs while the halt is set. If the op ends the
// actor, or keeps retrying past haltDeadline, the halt is lifted first, so a
// failed, skipped or stuck swap never leaves signing halted for later stages.
func (a *SigningHaltRetentionActor) whileHalted(op Op) Op {
	return func(config *OpConfig) OpResult {
		res := op(config)
		if res.Finish {
			if err := a.clearHalt(config); err != nil {
				res.Error = errors.Join(res.Error, err)
			}
			return res
		}
		if !res.Continue && !a.haltDeadline.IsZero() && time.Now().After(a.haltDeadline) {
			return a.fail(config, fmt.Errorf("%s still set %s before the actor timeout; stopped", signingHaltKey, signingHaltLiftMargin))
		}
		return res
	}
}

func (a *SigningHaltRetentionActor) fail(config *OpConfig, err error) OpResult {
	if clearErr := a.clearHalt(config); clearErr != nil {
		err = errors.Join(err, clearErr)
	}
	return OpResult{Error: err, Finish: true}
}

// clearHalt lifts the halt and confirms it reads as lifted, retrying a bounded
// number of times. A broadcast only submits the vote, so the read is the proof.
func (a *SigningHaltRetentionActor) clearHalt(config *OpConfig) error {
	if !a.haltSet {
		return nil
	}
	var lastErr error
	for i := 0; i < signingHaltClearAttempts; i++ {
		if i > 0 {
			time.Sleep(a.clearDelay)
		}
		if err := a.sendMimir(config, 0); err != nil {
			lastErr = err
			continue
		}
		mimirs, err := a.readMimirs()
		if err != nil {
			lastErr = err
			continue
		}
		if v, _ := GetMimirCaseInsensitive(mimirs, signingHaltKey); v > 0 {
			lastErr = fmt.Errorf("%s still reads %d", signingHaltKey, v)
			continue
		}
		a.haltSet = false
		a.Log().Info().Str("key", signingHaltKey).Msg("signing halt lifted on early exit")
		return nil
	}
	a.Log().Error().Err(lastErr).Str("key", signingHaltKey).Msg("failed to lift signing halt")
	return fmt.Errorf("could not lift %s: %w", signingHaltKey, lastErr)
}

func (a *SigningHaltRetentionActor) broadcastMimir(config *OpConfig, value int64) error {
	if len(config.NodeUsers) == 0 {
		return fmt.Errorf("no node users")
	}
	node := config.NodeUsers[0]
	if !node.Acquire() {
		return fmt.Errorf("failed to acquire node lock")
	}
	defer node.Release()
	accAddr, err := node.PubKey(common.THORChain).GetThorAddress()
	if err != nil {
		return fmt.Errorf("failed to get thor address: %w", err)
	}
	txid, err := node.Thorchain.Broadcast(thorchain.NewMsgMimir(signingHaltKey, value, accAddr))
	if err != nil {
		return fmt.Errorf("broadcast %s=%d: %w", signingHaltKey, value, err)
	}
	a.Log().Info().Str("txid", txid.String()).Str("key", signingHaltKey).Int64("value", value).Msg("broadcasted mimir")
	return nil
}

// GetMimirCaseInsensitive finds a Mimir regardless of response key casing.
func GetMimirCaseInsensitive(mimirs map[string]int64, key string) (int64, bool) {
	for k, v := range mimirs {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return 0, false
}
