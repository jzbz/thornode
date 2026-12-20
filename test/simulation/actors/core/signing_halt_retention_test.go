package core

import (
	"errors"
	rand "math/rand/v2"
	"strings"
	"testing"
	"time"

	"gitlab.com/thorchain/thornode/v3/constants"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	simtypes "gitlab.com/thorchain/thornode/v3/test/simulation/pkg/types"
)

// testReschedule is the SigningTransactionPeriod the fakes report, and
// testRefMs the reference block time.
const (
	testReschedule int64 = 120
	testRefMs      int64 = 1000
)

// testClock is the block time the fakes report: no change from the reference.
func testClock() haltStageClock {
	return haltStageClock{refMs: testRefMs, blockMs: testRefMs, signingPeriod: testReschedule}
}

// The reschedule age is the Mimir SigningTransactionPeriod when set, else the
// constant; an unreadable value is retried, and one leaving no room for the
// hold stops the stage before any halt is set.
func TestSigningHaltRetentionReadsReschedule(t *testing.T) {
	config := &simtypes.OpConfig{}
	a, m := newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	if res := a.setHalt(config); !res.Continue || a.reschedulePeriodMs != testReschedule*testRefMs || len(m.sent) != 1 {
		t.Fatalf("constant: got %+v reschedule %d sent %v", res, a.reschedulePeriodMs, m.sent)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	m.extra = map[string]int64{"SIGNINGTRANSACTIONPERIOD": 90}
	if res := a.setHalt(config); !res.Continue || a.reschedulePeriodMs != 90*testRefMs {
		t.Fatalf("mimir override: got %+v reschedule %d", res, a.reschedulePeriodMs)
	}

	// the Mimir value is in reference blocks whatever the block time; the
	// constant is shown in blocks of the current block time
	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	a.readClock = func() (haltStageClock, error) {
		return haltStageClock{refMs: testRefMs, blockMs: 2 * testRefMs, signingPeriod: testReschedule / 2}, nil
	}
	m.extra = map[string]int64{"SIGNINGTRANSACTIONPERIOD": 90}
	if res := a.setHalt(config); !res.Continue || a.reschedulePeriodMs != 90*testRefMs {
		t.Fatalf("mimir override at 2s blocks: got %+v reschedule %d", res, a.reschedulePeriodMs)
	}
	a, _ = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	a.readClock = func() (haltStageClock, error) {
		return haltStageClock{refMs: testRefMs, blockMs: 2 * testRefMs, signingPeriod: testReschedule / 2}, nil
	}
	// a constant shown as 60 blocks of 2s is 118,001 to 120,000 ms of reference
	// time, and the stage takes the shortest
	if res := a.setHalt(config); !res.Continue || a.reschedulePeriodMs != 59*2*testRefMs+1 {
		t.Fatalf("constant at 2s blocks: got %+v reschedule %d", res, a.reschedulePeriodMs)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	a.readClock = func() (haltStageClock, error) { return haltStageClock{}, errors.New("unavailable") }
	if res := a.setHalt(config); res.Continue || res.Finish || len(m.sent) != 0 {
		t.Fatalf("unreadable block time should retry before halting, got %+v sent %v", res, m.sent)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	a.readClock = func() (haltStageClock, error) {
		c := testClock()
		c.signingPeriod = 0
		return c, nil
	}
	if res := a.setHalt(config); res.Continue || res.Finish || len(m.sent) != 0 {
		t.Fatalf("unset period should retry before halting, got %+v sent %v", res, m.sent)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	m.extra = map[string]int64{"SIGNINGTRANSACTIONPERIOD": 2 * signingHaltHoldBlocks}
	res := a.setHalt(config)
	if !res.Finish || res.Error == nil || len(m.sent) != 0 {
		t.Fatalf("a period too short for the hold should stop the stage unhalted, got %+v sent %v", res, m.sent)
	}

	// an explicit 0 is kept, as GetConfigInt64 keeps it (LackSigning then has
	// no reschedule), not replaced by the constant
	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.reschedulePeriodMs = 0
	m.extra = map[string]int64{"SIGNINGTRANSACTIONPERIOD": 0}
	res = a.setHalt(config)
	if !res.Finish || res.Error == nil || len(m.sent) != 0 {
		t.Fatalf("an explicit zero period should stop the stage unhalted, got %+v sent %v", res, m.sent)
	}
}

// fakeMimir records the halt votes the actor sends and serves them back.
type fakeMimir struct {
	sent    []int64
	value   int64
	sendErr error
	stuck   bool // the vote never takes effect
	extra   map[string]int64
}

func (f *fakeMimir) send(_ *simtypes.OpConfig, value int64) error {
	f.sent = append(f.sent, value)
	if f.sendErr != nil {
		return f.sendErr
	}
	if !f.stuck {
		f.value = value
	}
	return nil
}

func (f *fakeMimir) read() (map[string]int64, error) {
	mimirs := map[string]int64{"HALTSIGNINGBTC": f.value}
	for k, v := range f.extra {
		mimirs[k] = v
	}
	return mimirs, nil
}

// newSigningHaltTestActor builds the actor with scripted tx stages and a fake
// mimir, so no op reaches the network.
func newSigningHaltTestActor(t *testing.T, stages *openapi.TxStagesResponse) (*SigningHaltRetentionActor, *fakeMimir) {
	t.Helper()
	a := newSigningHaltRetentionActor(rand.New(rand.NewPCG(1, 2)))
	m := &fakeMimir{}
	a.sendMimir, a.readMimirs, a.clearDelay = m.send, m.read, 0
	a.readClock = func() (haltStageClock, error) { return testClock(), nil }
	// the halt reads as lifted at every height unless a test says otherwise
	a.readHaltAt = func(int64) (int64, error) { return 0, nil }
	a.reschedulePeriodMs = testReschedule * testRefMs // as setHalt reads it
	a.swapTxID = "swap-inbound"
	a.getSwapStages = func(string) (openapi.TxStagesResponse, error) { return *stages, nil }
	// by default the outbound finalised soon after scheduling
	a.getSwapDetails = observedAt(100, 130)
	return a, m
}

// observedAt serves the swap's record (scheduled at the given height, with one
// outbound) and that outbound's record (observed at the given height).
func observedAt(scheduled, observed int64) func(string) (openapi.TxDetailsResponse, error) {
	return func(id string) (openapi.TxDetailsResponse, error) {
		if id == "out" {
			return openapi.TxDetailsResponse{ConsensusHeight: openapi.PtrInt64(observed)}, nil
		}
		return openapi.TxDetailsResponse{
			OutboundHeight: openapi.PtrInt64(scheduled),
			OutTxs:         []openapi.Tx{{Id: openapi.PtrString("out")}},
		}, nil
	}
}

// pending is a scheduled, unsigned outbound stage as the endpoint returns it.
func pending(since int64) *openapi.OutboundSignedStage {
	return &openapi.OutboundSignedStage{
		ScheduledOutboundHeight: openapi.PtrInt64(100),
		BlocksSinceScheduled:    openapi.PtrInt64(since),
	}
}

// completed is a signed outbound stage as the endpoint returns it: once
// Completed, the scheduled height and blocks-since fields are omitted.
func completed() *openapi.OutboundSignedStage {
	return &openapi.OutboundSignedStage{Completed: true}
}

func TestSigningHaltRetentionOps(t *testing.T) {
	config := &simtypes.OpConfig{}
	stages := &openapi.TxStagesResponse{}
	a, m := newSigningHaltTestActor(t, stages)

	if res := a.setHalt(config); !res.Continue || !a.haltSet || m.value != 1 {
		t.Fatalf("setHalt should set the halt, got %+v value %d", res, m.value)
	}
	if res := a.waitHaltActive(config); !res.Continue {
		t.Fatalf("an active halt should continue, got %+v", res)
	}

	// not scheduled yet, then inside the hold window: wait
	if res := a.holdThroughHalt(config); res.Continue || res.Finish {
		t.Fatalf("unscheduled outbound should wait, got %+v", res)
	}
	stages.OutboundSigned = pending(5)
	if res := a.holdThroughHalt(config); res.Continue || res.Finish {
		t.Fatalf("outbound inside the hold window should wait, got %+v", res)
	}
	stages.OutboundSigned = pending(signingHaltHoldBlocks)
	if res := a.holdThroughHalt(config); !res.Continue {
		t.Fatalf("outbound held for the window should continue, got %+v", res)
	}

	// lift: the vote is sent and the halt must read as lifted
	if res := a.liftHalt(config); !res.Continue || a.haltSet || m.value != 0 {
		t.Fatalf("liftHalt should lift the halt, got %+v value %d", res, m.value)
	}

	// after the lift: pending waits, signed continues
	stages.OutboundSigned = pending(25)
	if res := a.waitSignedAfterHalt(config); res.Continue || res.Finish {
		t.Fatalf("unsigned outbound should wait, got %+v", res)
	}
	stages.OutboundSigned = completed()
	if res := a.waitSignedAfterHalt(config); !res.Continue {
		t.Fatalf("signed outbound should continue, got %+v", res)
	}
}

func TestSigningHaltRetentionFailures(t *testing.T) {
	config := &simtypes.OpConfig{}
	for _, tc := range []struct {
		name    string
		hold    bool
		stage   *openapi.OutboundSignedStage
		wantErr string
	}{
		{"signed during the halt", true, completed(), "signed while HaltSigningBTC was active"},
		{"not signed before the reschedule", false, pending(testReschedule), "the signer did not keep it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages := &openapi.TxStagesResponse{OutboundSigned: tc.stage}
			a, m := newSigningHaltTestActor(t, stages)
			if tc.hold {
				a.haltSet, m.value = true, 1
			}
			op := a.waitSignedAfterHalt
			if tc.hold {
				op = a.holdThroughHalt
			}
			res := op(config)
			if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %+v", tc.wantErr, res)
			}
			if tc.hold && (a.haltSet || m.value != 0) {
				t.Fatalf("a failure during the halt must lift it, value %d", m.value)
			}
		})
	}
}

// A completed outbound is accepted only if its observation reached consensus
// before the reschedule point: polling that resumes late cannot pass an
// outbound that may be the reissue.
func TestSigningHaltRetentionCompletedAfterReschedule(t *testing.T) {
	config := &simtypes.OpConfig{}
	stages := &openapi.TxStagesResponse{OutboundSigned: completed()}
	a, _ := newSigningHaltTestActor(t, stages)

	a.getSwapDetails = func(string) (openapi.TxDetailsResponse, error) { return openapi.TxDetailsResponse{}, nil }
	if res := a.waitSignedAfterHalt(config); res.Continue || res.Finish {
		t.Fatalf("without the heights the op should wait, got %+v", res)
	}
	a.getSwapDetails = observedAt(100, 100+testReschedule-1)
	if res := a.waitSignedAfterHalt(config); !res.Continue {
		t.Fatalf("observed before the reschedule should continue, got %+v", res)
	}
	a.getSwapDetails = observedAt(100, 100+testReschedule)
	res := a.waitSignedAfterHalt(config)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "may be the reissue") {
		t.Fatalf("observed at the reschedule should fail, got %+v", res)
	}
}

// Ages are measured in reference time over the block time history, as
// LackSigning measures them: at a steady 2s block time a 120-block Mimir
// period (reference blocks of 1s) reschedules at age 60.
func TestSigningHaltRetentionReferenceTime(t *testing.T) {
	config := &simtypes.OpConfig{}
	slow := func() (haltStageClock, error) {
		return haltStageClock{
			refMs: testRefMs, blockMs: 2 * testRefMs, signingPeriod: testReschedule / 2,
			history: constants.BlockTimeHistory{{Height: 1, Ms: 2 * testRefMs}},
		}, nil
	}
	stages := &openapi.TxStagesResponse{}
	a, _ := newSigningHaltTestActor(t, stages)
	a.readClock = slow

	stages.OutboundSigned = pending(59)
	if res := a.waitSignedAfterHalt(config); res.Continue || res.Finish {
		t.Fatalf("pending at age 59 should wait, got %+v", res)
	}
	stages.OutboundSigned = pending(60)
	if res := a.waitSignedAfterHalt(config); !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "did not keep it") {
		t.Fatalf("pending at age 60 is past the reschedule, got %+v", res)
	}

	stages.OutboundSigned = completed()
	a.getSwapDetails = observedAt(100, 159)
	if res := a.waitSignedAfterHalt(config); !res.Continue {
		t.Fatalf("observed at age 59 should continue, got %+v", res)
	}
	a.getSwapDetails = observedAt(100, 160)
	if res := a.waitSignedAfterHalt(config); !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "may be the reissue") {
		t.Fatalf("observed at age 60 may be the reissue, got %+v", res)
	}
}

// An outbound whose observation reached consensus while the lift vote was
// still pending was signed under the halt: the halt must read as lifted the
// block before its consensus. An unreadable halt is retried, not passed.
func TestSigningHaltRetentionObservedBeforeLift(t *testing.T) {
	config := &simtypes.OpConfig{}
	stages := &openapi.TxStagesResponse{OutboundSigned: completed()}
	a, _ := newSigningHaltTestActor(t, stages)
	a.getSwapDetails = observedAt(100, 121)
	liftedAt := int64(122) // the lift vote took effect in this block
	var read []int64
	a.readHaltAt = func(h int64) (int64, error) {
		read = append(read, h)
		if h < liftedAt {
			return 1, nil
		}
		return 0, nil
	}
	res := a.waitSignedAfterHalt(config)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "before the lift took effect") {
		t.Fatalf("observed at 121 with the lift at 122 should fail, got %+v", res)
	}
	if len(read) != 1 || read[0] != 120 {
		t.Fatalf("the halt should be read the block before consensus, read %v", read)
	}

	// signed in the lift's block at the earliest, observed the block after
	a.getSwapDetails = observedAt(100, liftedAt+1)
	if res := a.waitSignedAfterHalt(config); !res.Continue {
		t.Fatalf("observed after the lift should continue, got %+v", res)
	}

	a.readHaltAt = func(int64) (int64, error) { return 0, errors.New("height not served") }
	if res := a.waitSignedAfterHalt(config); res.Continue || res.Finish {
		t.Fatalf("an unreadable halt should be retried, got %+v", res)
	}
}

// An op still retrying past the halt deadline lifts the halt and ends the
// actor, instead of running into the framework timeout with the halt set.
func TestSigningHaltRetentionDeadline(t *testing.T) {
	config := &simtypes.OpConfig{}
	a, m := newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	if res := a.setHalt(config); !res.Continue {
		t.Fatalf("setHalt: %+v", res)
	}
	waiting := func(*simtypes.OpConfig) simtypes.OpResult { return simtypes.OpResult{} }

	if res := a.whileHalted(waiting)(config); res.Continue || res.Finish {
		t.Fatalf("before the deadline the op should keep retrying, got %+v", res)
	}
	a.haltDeadline = time.Now().Add(-time.Second)
	res := a.whileHalted(waiting)(config)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "before the actor timeout") {
		t.Fatalf("past the deadline the op should stop the actor, got %+v", res)
	}
	if a.haltSet || m.value != 0 || m.sent[len(m.sent)-1] != 0 {
		t.Fatalf("the deadline must lift the halt: sent %v value %d", m.sent, m.value)
	}
}

// A swap op that ends the actor lifts the halt; a halt that will not clear is
// reported, not swallowed.
func TestSigningHaltRetentionEarlyExitCleanup(t *testing.T) {
	config := &simtypes.OpConfig{}
	finish := func(*simtypes.OpConfig) simtypes.OpResult { return simtypes.OpResult{Finish: true} }

	a, m := newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.setHalt(config)
	if res := a.whileHalted(finish)(config); !res.Finish || res.Error != nil || a.haltSet || m.value != 0 {
		t.Fatalf("early finish should lift the halt cleanly, got %+v value %d", res, m.value)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.setHalt(config)
	m.stuck = true
	res := a.whileHalted(finish)(config)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "could not lift HaltSigningBTC") {
		t.Fatalf("a halt that will not clear must be reported, got %+v", res)
	}
	if len(m.sent) != 1+signingHaltClearAttempts {
		t.Fatalf("cleanup should retry %d times, sent %v", signingHaltClearAttempts, m.sent)
	}

	a, m = newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.setHalt(config)
	m.sendErr = errors.New("broadcast failed")
	if res := a.whileHalted(finish)(config); res.Error == nil {
		t.Fatalf("a failed cleanup broadcast must be reported, got %+v", res)
	}
}

// A lift that has not read back yet keeps the halt marked as set, so the
// deadline still clears it and stops the actor.
func TestSigningHaltRetentionLiftNotConfirmed(t *testing.T) {
	config := &simtypes.OpConfig{}
	a, m := newSigningHaltTestActor(t, &openapi.TxStagesResponse{})
	a.setHalt(config)
	m.stuck = true
	lift := a.whileHalted(a.liftHalt)
	if res := lift(config); res.Continue || res.Finish || !a.haltSet {
		t.Fatalf("an unconfirmed lift should retry with the halt still set, got %+v", res)
	}
	if res := lift(config); res.Continue || len(m.sent) != 2 {
		t.Fatalf("the lift vote should be sent once, sent %v", m.sent)
	}
	m.stuck = false
	a.haltDeadline = time.Now().Add(-time.Second)
	m.value = 1 // the lift vote never landed
	res := lift(config)
	if !res.Finish || res.Error == nil || !strings.Contains(res.Error.Error(), "before the actor timeout") {
		t.Fatalf("past the deadline the lift should stop the actor, got %+v", res)
	}
	if a.haltSet || m.value != 0 {
		t.Fatalf("the deadline must clear the halt, value %d", m.value)
	}
}

// The ops run in this order: halt, wait for it, the swap's send ops, hold,
// lift, the resume check, then the swap's own verification. Each op is called
// by index against fakes and its effect checked.
func TestSigningHaltRetentionOpOrder(t *testing.T) {
	config := &simtypes.OpConfig{}
	stages := &openapi.TxStagesResponse{}
	a, m := newSigningHaltTestActor(t, stages)
	var calls []string
	fake := func(name string, res simtypes.OpResult) simtypes.Op {
		return func(*simtypes.OpConfig) simtypes.OpResult {
			calls = append(calls, name)
			return res
		}
	}
	a.SwapActor.Ops = []simtypes.Op{
		fake("send1", simtypes.OpResult{Continue: true}),
		fake("send2", simtypes.OpResult{Continue: true}),
		fake("verify", simtypes.OpResult{Finish: true}),
	}
	ops := a.ops()
	if len(ops) != 8 {
		t.Fatalf("want 8 ops, got %d", len(ops))
	}
	if res := ops[0](config); !res.Continue || !a.haltSet || m.value != 1 {
		t.Fatalf("op 0 should set the halt, got %+v value %d", res, m.value)
	}
	if res := ops[1](config); !res.Continue {
		t.Fatalf("op 1 should see the halt active, got %+v", res)
	}
	ops[2](config)
	ops[3](config)
	stages.OutboundSigned = pending(signingHaltHoldBlocks)
	if res := ops[4](config); !res.Continue {
		t.Fatalf("op 4 should hold through the halt, got %+v", res)
	}
	if res := ops[5](config); !res.Continue || a.haltSet || m.value != 0 {
		t.Fatalf("op 5 should lift the halt, got %+v value %d", res, m.value)
	}
	stages.OutboundSigned = completed()
	if res := ops[6](config); !res.Continue {
		t.Fatalf("op 6 should see the outbound signed, got %+v", res)
	}
	if res := ops[7](config); !res.Finish {
		t.Fatalf("op 7 should be the swap's verification, got %+v", res)
	}
	if got := strings.Join(calls, ","); got != "send1,send2,verify" {
		t.Fatalf("swap ops ran as %s", got)
	}

	// the swap's send ops run while halted: an early finish lifts the halt
	a, m = newSigningHaltTestActor(t, stages)
	a.SwapActor.Ops = []simtypes.Op{fake("send", simtypes.OpResult{Finish: true}), fake("verify", simtypes.OpResult{Finish: true})}
	ops = a.ops()
	ops[0](config)
	if res := ops[2](config); !res.Finish || a.haltSet || m.value != 0 {
		t.Fatalf("a send op ending the actor should lift the halt, got %+v value %d", res, m.value)
	}
	if !newSigningHaltRetentionActor(rand.New(rand.NewPCG(1, 2))).requireOutbound {
		t.Fatal("an unfunded swap must fail the stage")
	}
}

func TestGetMimirCaseInsensitive(t *testing.T) {
	mimirs := map[string]int64{"HALTSIGNINGBTC": 7}
	if got, ok := GetMimirCaseInsensitive(mimirs, "HaltSigningBTC"); !ok || got != 7 {
		t.Fatalf("got %d %v", got, ok)
	}
	if got, ok := GetMimirCaseInsensitive(mimirs, "HaltSigningETH"); ok || got != 0 {
		t.Fatalf("absent key should read 0, false; got %d %v", got, ok)
	}
}
