package p2p

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p-core/network"
	"github.com/libp2p/go-libp2p-core/peer"
	tnet "github.com/libp2p/go-libp2p-testing/net"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testJoinID returns a join attempt id of the form the keysign rotation
// builds, so a node holds early requests for it.
func testJoinID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return FrostJoinAttemptIDPrefix + hex.EncodeToString(sum[:])
}

func setupJoinWatchCoordinators(t *testing.T, n int, timeout time.Duration) ([]*PartyCoordinator, []string) {
	// mocknet pipes do not support deadlines; another test in the package may
	// have left them on
	originalApplyDeadline := ApplyDeadline.Load()
	ApplyDeadline.Store(false)
	t.Cleanup(func() { ApplyDeadline.Store(originalApplyDeadline) })
	hosts := setupHosts(t, n)
	pcs := make([]*PartyCoordinator, 0, n)
	peers := make([]string, 0, n)
	for _, h := range hosts {
		pcs = append(pcs, NewPartyCoordinator(h, timeout))
		peers = append(peers, h.ID().String())
	}
	t.Cleanup(func() {
		for _, pc := range pcs {
			pc.Stop()
		}
	})
	return pcs, peers
}

// testWatch watches a join attempt in session "s".
func testWatch(onClose func(JoinWatchReport)) *JoinWatch {
	return &JoinWatch{Session: "s", OnClose: onClose}
}

// testIDs decodes peer id strings.
func testIDs(t *testing.T, peers []string) []peer.ID {
	t.Helper()
	ids := make([]peer.ID, 0, len(peers))
	for _, p := range peers {
		id, err := peer.Decode(p)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	return ids
}

func sortedIDs(ids []peer.ID) []peer.ID {
	out := append([]peer.ID(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// TestJoinWatchReportSortsMembers checks how a closed window sorts the
// eligible members.
func TestJoinWatchReportSortsMembers(t *testing.T) {
	formed := time.Now()
	ids := []peer.ID{"leader", "picked", "notpicked", "late", "toolate", "online", "offline", "dropped", "droppedlate", "droppedontime"}
	w := &joinWatch{eligible: map[peer.ID]bool{}, firstSeen: map[peer.ID]time.Time{}}
	for _, p := range ids {
		w.eligible[p] = true
	}
	// an early request of each of these may have been turned away for lack of
	// room: seen on time, one asked on time; otherwise its timing is unknown
	w.unconfirmed = map[peer.ID]bool{"dropped": true, "droppedlate": true, "droppedontime": true}
	w.firstSeen["droppedlate"] = formed.Add(500 * time.Millisecond)
	w.firstSeen["droppedontime"] = formed.Add(-500 * time.Millisecond)
	w.formedAt = formed
	w.deadline = formed.Add(2 * time.Second)
	w.party = []peer.ID{"leader", "picked"}
	w.firstSeen["picked"] = formed.Add(-time.Second)
	w.firstSeen["notpicked"] = formed
	w.firstSeen["late"] = formed.Add(1500 * time.Millisecond)
	// noted while the leader was still sending its responses, after the window
	w.firstSeen["toolate"] = formed.Add(3 * time.Second)
	r := w.report("id", func(p peer.ID) bool { return p == "online" || p == "toolate" || p == "dropped" })

	assert.Equal(t, "id", r.JoinID)
	assert.Equal(t, formed, r.FormedAt)
	assert.Equal(t, []peer.ID{"leader", "picked"}, r.Party)
	assert.ElementsMatch(t, []peer.ID{"notpicked", "droppedontime"}, r.NotPicked)
	assert.Equal(t, map[peer.ID]time.Duration{"late": 1500 * time.Millisecond}, r.Late)
	assert.ElementsMatch(t, []peer.ID{"online", "toolate"}, r.AbsentOnline)
	assert.Equal(t, []peer.ID{"offline"}, r.AbsentOffline)
	assert.ElementsMatch(t, []peer.ID{"dropped", "droppedlate"}, r.Unconfirmed,
		"connected, or asking late, but either may have asked on time")
	assert.True(t, r.EarlyDropped)

	// closed: nothing more is noted
	w.note("offline", formed)
	_, ok := w.firstSeen["offline"]
	assert.False(t, ok)
}

// TestJoinWatchNotesFirstRequestOfEligibleMembers checks that a watch keeps
// each eligible member's earliest request, ignores everyone else, and stops at
// its deadline.
func TestJoinWatchNotesFirstRequestOfEligibleMembers(t *testing.T) {
	now := time.Now()
	w := &joinWatch{eligible: map[peer.ID]bool{"a": true}, firstSeen: map[peer.ID]time.Time{}}
	w.note("a", now)
	w.note("a", now.Add(time.Second))
	w.note("a", now.Add(-time.Second))
	w.note("stranger", now)
	assert.Equal(t, map[peer.ID]time.Time{"a": now.Add(-time.Second)}, w.firstSeen)

	w.deadline = now
	w.eligible["b"] = true
	w.note("b", now.Add(time.Millisecond))
	_, ok := w.firstSeen["b"]
	assert.False(t, ok, "noted after the deadline")
}

// TestJoinWatchEndToEnd runs a real join with in-process hosts: two members
// join in time and form the party, one asks after it formed, one is online
// but never asks, and one eligible peer is not connected at all.
func TestJoinWatchEndToEnd(t *testing.T) {
	timeout := 1500 * time.Millisecond
	pcs, peers := setupJoinWatchCoordinators(t, 5, timeout)
	// a real identity that is not on the network
	offline := tnet.RandIdentityOrFatal(t).ID()
	eligible := append(append([]string(nil), peers...), offline.String())
	joinID := testJoinID("end-to-end")
	leader := pcs[0]
	reports := make(chan JoinWatchReport, 2)
	watch := testWatch(func(r JoinWatchReport) { reports <- r })

	var wg sync.WaitGroup
	join := func(pc *PartyCoordinator, wait time.Duration) {
		defer wg.Done()
		time.Sleep(wait)
		if pc == leader {
			_, _, _ = pc.JoinPartyWithWatch(joinID, peers[0], eligible, 2, make(chan string), watch)
		} else {
			_, _, _ = pc.JoinPartyWithSelectedLeader(joinID, peers[0], eligible, 2, make(chan string))
		}
		pc.ReleaseStream(joinID)
	}
	wg.Add(4)
	go join(leader, 0)
	go join(pcs[1], 0)
	go join(pcs[2], 0)
	go join(pcs[3], 700*time.Millisecond) // after the party formed, inside the window
	wg.Wait()
	// pcs[4] never asks

	select {
	case r := <-reports:
		assert.Equal(t, sortedIDs([]peer.ID{pcs[0].host.ID(), pcs[1].host.ID(), pcs[2].host.ID()}), sortedIDs(r.Party))
		assert.Empty(t, r.NotPicked)
		require.Contains(t, r.Late, pcs[3].host.ID())
		assert.Greater(t, r.Late[pcs[3].host.ID()], time.Duration(0))
		assert.Equal(t, []peer.ID{pcs[4].host.ID()}, r.AbsentOnline)
		assert.Equal(t, []peer.ID{offline}, r.AbsentOffline)
		assert.Empty(t, r.Unconfirmed)
		assert.False(t, r.EarlyDropped)
	case <-time.After(3 * timeout):
		t.Fatal("no report")
	}
	select {
	case <-reports:
		t.Fatal("reported twice")
	case <-time.After(200 * time.Millisecond):
	}
	assert.Nil(t, leader.getJoinWatch(joinID), "the watch outlived its window")
	for _, pc := range pcs[1:] {
		assert.Nil(t, pc.getJoinWatch(joinID))
	}
}

// slowResponder makes pc's host take hold to acknowledge the leader's
// response, and never ask to join: the leader waits for it before its join
// call returns.
func slowResponder(pc *PartyCoordinator, hold time.Duration) {
	pc.host.SetStreamHandler(joinPartyProtocolWithLeader, func(s network.Stream) {
		_, _ = ReadStreamWithBuffer(s)
		time.Sleep(hold)
		_ = WriteStreamWithBuffer([]byte(StreamMsgDone), s)
		_ = s.Close()
	})
}

// runSlowResponseJoin has members 1 and 2 form a party with leader 0 while
// member 4 holds the leader's response for hold, and member 3 first asks at
// lateAt. It returns the leader's report.
func runSlowResponseJoin(t *testing.T, name string, timeout, hold, lateAt time.Duration) (JoinWatchReport, []*PartyCoordinator) {
	pcs, peers := setupJoinWatchCoordinators(t, 5, timeout)
	joinID := testJoinID(name)
	slowResponder(pcs[4], hold)
	reports := make(chan JoinWatchReport, 1)
	watch := testWatch(func(r JoinWatchReport) { reports <- r })
	var wg sync.WaitGroup
	join := func(i int, wait time.Duration) {
		defer wg.Done()
		time.Sleep(wait)
		if i == 0 {
			_, _, _ = pcs[i].JoinPartyWithWatch(joinID, peers[0], peers, 2, make(chan string), watch)
		} else {
			_, _, _ = pcs[i].JoinPartyWithSelectedLeader(joinID, peers[0], peers, 2, make(chan string))
		}
		pcs[i].ReleaseStream(joinID)
	}
	wg.Add(4)
	go join(0, 0)
	go join(1, 0)
	go join(2, 0)
	go join(3, lateAt)
	wg.Wait()
	select {
	case r := <-reports:
		return r, pcs
	case <-time.After(3*timeout + hold):
		t.Fatal("no report")
		return JoinWatchReport{}, nil
	}
}

// TestJoinWatchCountsFromFormation checks that the window counts from when the
// party reached the threshold, not from when the leader had told every
// member: a member holding the leader's response for two seconds must not turn
// a request that came after the party formed into not_picked.
func TestJoinWatchCountsFromFormation(t *testing.T) {
	hold := 2 * time.Second
	r, pcs := runSlowResponseJoin(t, "slow-response", 3*time.Second, hold, 900*time.Millisecond)
	assert.Empty(t, r.NotPicked)
	require.Contains(t, r.Late, pcs[3].host.ID(), "%+v", r)
	assert.Less(t, r.Late[pcs[3].host.ID()], hold)
}

// TestJoinWatchWindowEndsAtDeadline checks that the window ends at the party
// timeout after formation even while the leader is still waiting for a
// member's acknowledgement: a first request after that is not late.
func TestJoinWatchWindowEndsAtDeadline(t *testing.T) {
	timeout := time.Second
	// the late request comes well after the window closes, even with a slow
	// formation, and while the leader is still held
	r, pcs := runSlowResponseJoin(t, "slow-response-past-window", timeout, 4*time.Second, 3*time.Second)
	assert.NotContains(t, r.Late, pcs[3].host.ID(), "%+v", r)
	assert.Contains(t, r.AbsentOnline, pcs[3].host.ID(), "%+v", r)
	for p, d := range r.Late {
		assert.LessOrEqual(t, d, timeout, "%s late beyond the window", p)
	}
}

// TestJoinWatchListenOnly checks that the party a leader forms is the same
// with and without a watch, and that a member watching an attempt it does not
// lead reports nothing.
func TestJoinWatchListenOnly(t *testing.T) {
	timeout := 1500 * time.Millisecond
	pcs, peers := setupJoinWatchCoordinators(t, 4, timeout)
	reports := make(chan JoinWatchReport, 8)
	round := func(joinID string, watched bool) []peer.ID {
		var party []peer.ID
		var wg sync.WaitGroup
		for i, pc := range pcs {
			var watch *JoinWatch
			if watched {
				watch = testWatch(func(r JoinWatchReport) { reports <- r })
			}
			wg.Add(1)
			go func(i int, pc *PartyCoordinator) {
				defer wg.Done()
				// a fixed order: members 1 and 2 form the party, 3 comes late
				time.Sleep(time.Duration(i) * 150 * time.Millisecond)
				online, _, err := pc.JoinPartyWithWatch(joinID, peers[0], peers, 2, make(chan string), watch)
				pc.ReleaseStream(joinID)
				if i == 0 {
					assert.NoError(t, err)
					party = online
				}
			}(i, pc)
		}
		wg.Wait()
		return sortedIDs(party)
	}
	without := round(testJoinID("listen-only-off"), false)
	with := round(testJoinID("listen-only-on"), true)
	require.Len(t, without, 3)
	assert.Equal(t, without, with)

	select {
	case r := <-reports:
		assert.Equal(t, with, sortedIDs(r.Party))
	case <-time.After(3 * timeout):
		t.Fatal("the leader did not report")
	}
	select {
	case r := <-reports:
		t.Fatalf("a member reported an attempt it did not lead: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestJoinWatchEarlyRequestKeepsArrivalTime checks that a request that reached
// the leader before it registered the attempt counts, at the time it arrived.
func TestJoinWatchEarlyRequestKeepsArrivalTime(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 2, time.Minute)
	pc := pcs[0]
	member := pcs[1].host.ID()
	joinID := testJoinID("early")
	before := time.Now()
	pc.observeJoin(joinID, member)
	time.Sleep(20 * time.Millisecond)
	pc.observeJoin(joinID, member) // a retry keeps the first arrival
	w := pc.watchJoins(joinID, testWatch(func(JoinWatchReport) {}), testIDs(t, peers))
	require.NotNil(t, w)
	w.mu.Lock()
	seen := w.firstSeen[member]
	w.mu.Unlock()
	assert.False(t, seen.Before(before))
	assert.Less(t, seen.Sub(before), 20*time.Millisecond)
	pc.joinWatches.mu.Lock()
	_, held := pc.joinWatches.early[joinID]
	records := pc.joinWatches.records
	pc.joinWatches.mu.Unlock()
	assert.False(t, held, "registration consumes the early requests")
	assert.Zero(t, records)
}

// TestJoinWatchEarlyRetryKeepsMemberHeld checks a member whose first early
// request has expired but whose retry has not: it still counts when the
// leader registers, from its first request.
func TestJoinWatchEarlyRetryKeepsMemberHeld(t *testing.T) {
	timeout := time.Second
	pcs, peers := setupJoinWatchCoordinators(t, 2, timeout)
	pc := pcs[0]
	member := pcs[1].host.ID()
	joinID := testJoinID("early-retry")
	first := time.Now()
	pc.observeJoin(joinID, member)
	time.Sleep(700 * time.Millisecond)
	pc.observeJoin(joinID, member) // the retry
	time.Sleep(600 * time.Millisecond)
	require.Greater(t, time.Since(first), timeout, "the first request has expired")

	w := pc.watchJoins(joinID, testWatch(func(JoinWatchReport) {}), testIDs(t, peers))
	w.mu.Lock()
	seen, ok := w.firstSeen[member]
	w.mu.Unlock()
	require.True(t, ok, "a member that asked within the window was dropped")
	assert.Less(t, seen.Sub(first), 50*time.Millisecond, "classified from its first request")
}

// TestJoinWatchNoEarlyHoldForUnwatchedParty checks that requests for an
// attempt this node is already joining without a watch, such as a FROST
// attempt, are not held: nothing will ever watch them.
func TestJoinWatchNoEarlyHoldForUnwatchedParty(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 2, time.Minute)
	pc := pcs[0]
	joinID := testJoinID("frost")
	ids, err := pc.getPeerIDs(peers)
	require.NoError(t, err)
	_, err = pc.createJoinPartyGroups(joinID, ids[0], ids, 1)
	require.NoError(t, err)
	pc.observeJoin(joinID, pcs[1].host.ID())
	n, _ := heldEarlyJoins(pc)
	assert.Zero(t, n)

	pc.removePeerGroup(joinID)
	pc.observeJoin(joinID, pcs[1].host.ID())
	n, _ = heldEarlyJoins(pc)
	assert.Equal(t, 1, n, "held again once no join call is running")
}

func heldEarlyJoins(pc *PartyCoordinator) (ids int, perPeer map[peer.ID]int) {
	pc.joinWatches.mu.Lock()
	defer pc.joinWatches.mu.Unlock()
	perPeer = make(map[peer.ID]int)
	records := 0
	for _, entries := range pc.joinWatches.early {
		for p := range entries {
			perPeer[p]++
			records++
		}
	}
	if records != pc.joinWatches.records {
		panic(fmt.Sprintf("early join records: counted %d, tracked %d", records, pc.joinWatches.records))
	}
	return len(pc.joinWatches.early), perPeer
}

// ageEarlyJoins makes every held early request look an hour old.
func ageEarlyJoins(pc *PartyCoordinator) {
	pc.joinWatches.mu.Lock()
	defer pc.joinWatches.mu.Unlock()
	for _, entries := range pc.joinWatches.early {
		for p, e := range entries {
			e.first = e.first.Add(-time.Hour)
			e.last = e.last.Add(-time.Hour)
			entries[p] = e
		}
	}
	pc.joinWatches.nextSweep = pc.joinWatches.nextSweep.Add(-time.Hour)
	for p, at := range pc.joinWatches.drops {
		pc.joinWatches.drops[p] = at.Add(-time.Hour)
	}
	if !pc.joinWatches.dropAll.IsZero() {
		pc.joinWatches.dropAll = pc.joinWatches.dropAll.Add(-time.Hour)
	}
}

// droppedSenders returns the senders noted as turned away, and whether one
// was noted for everyone.
func droppedSenders(pc *PartyCoordinator) (map[peer.ID]bool, bool) {
	pc.joinWatches.mu.Lock()
	defer pc.joinWatches.mu.Unlock()
	out := make(map[peer.ID]bool, len(pc.joinWatches.drops))
	for p := range pc.joinWatches.drops {
		out[p] = true
	}
	return out, !pc.joinWatches.dropAll.IsZero()
}

func TestJoinWatchEarlyBufferBounded(t *testing.T) {
	// a long timeout, so nothing expires until the test ages it
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]

	// only well-formed attempt ids are held
	valid := testJoinID("ok")
	for _, id := range []string{
		"legacy-msg-id",
		FrostJoinAttemptIDPrefix + "abc",
		FrostJoinAttemptIDPrefix + strings.Repeat("a", 65),
		FrostJoinAttemptIDPrefix + strings.ToUpper(valid[len(FrostJoinAttemptIDPrefix):]),
		valid + strings.Repeat("x", 1<<20),
	} {
		pc.observeJoin(id, "p")
	}
	ids, _ := heldEarlyJoins(pc)
	assert.Equal(t, 0, ids)

	// one peer cannot hold more than its share
	for i := 0; i < maxEarlyJoinsPerPeer+20; i++ {
		pc.observeJoin(testJoinID(fmt.Sprintf("hog-%d", i)), "hog")
	}
	_, perPeer := heldEarlyJoins(pc)
	assert.Equal(t, maxEarlyJoinsPerPeer, perPeer["hog"])
	dropped, all := droppedSenders(pc)
	assert.Equal(t, map[peer.ID]bool{"hog": true}, dropped, "the turned-away sender is noted")
	assert.False(t, all)

	// many peers together stop at the bound on attempts; the last 64 requests
	// are turned away, from each of the 20 senders
	for i := 0; i < maxEarlyJoinIDs; i++ {
		pc.observeJoin(testJoinID(fmt.Sprintf("early-%d", i)), peer.ID(fmt.Sprintf("peer-%d", i%20)))
	}
	ids, _ = heldEarlyJoins(pc)
	assert.Equal(t, maxEarlyJoinIDs, ids)
	dropped, _ = droppedSenders(pc)
	assert.Len(t, dropped, 21)

	// once the held entries expire they make room again, and are dropped,
	// with the noted drops
	ageEarlyJoins(pc)
	pc.observeJoin(testJoinID("early-new"), "p")
	ids, _ = heldEarlyJoins(pc)
	assert.Equal(t, 1, ids)
	dropped, _ = droppedSenders(pc)
	assert.Empty(t, dropped)
}

// TestJoinWatchEarlyBufferBoundsSenders checks the bound on records in all:
// many senders under one attempt stop at it, a full buffer refuses without
// sweeping before anything can have expired, and expired senders are
// reclaimed for new ones.
func TestJoinWatchEarlyBufferBoundsSenders(t *testing.T) {
	// a long timeout, so nothing expires until the test ages it
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	joinID := testJoinID("crowded")
	start := time.Now()
	for i := 0; i < maxEarlyJoinRecords+100; i++ {
		pc.observeJoin(joinID, peer.ID(fmt.Sprintf("sender-%d", i)))
	}
	_, perPeer := heldEarlyJoins(pc)
	assert.Len(t, perPeer, maxEarlyJoinRecords)
	pc.joinWatches.mu.Lock()
	nextSweep := pc.joinWatches.nextSweep
	pc.joinWatches.mu.Unlock()
	assert.False(t, nextSweep.Before(start.Add(time.Minute)), "no sweep is due before the first request can expire")
	dropped, _ := droppedSenders(pc)
	assert.Len(t, dropped, 100, "each turned-away sender is noted")
	assert.True(t, dropped[peer.ID(fmt.Sprintf("sender-%d", maxEarlyJoinRecords))])

	ageEarlyJoins(pc)
	pc.observeJoin(joinID, "fresh")
	_, perPeer = heldEarlyJoins(pc)
	assert.Equal(t, map[peer.ID]int{"fresh": 1}, perPeer, "expired senders reclaimed")
	dropped, _ = droppedSenders(pc)
	assert.Empty(t, dropped)
}

// TestJoinWatchTurnedAwayMemberIsUnconfirmed checks that a member whose
// early request was turned away for lack of room within the party timeout
// before registration is not counted as absent if it does not ask, while the
// other members are; that it is no longer marked once the drop is older than
// the timeout; and that past maxEarlyJoinDropPeers senders, a drop marks
// everyone.
func TestJoinWatchTurnedAwayMemberIsUnconfirmed(t *testing.T) {
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	spec := testWatch(func(JoinWatchReport) {})
	members := []peer.ID{"hog", "other"}
	for i := 0; i <= maxEarlyJoinsPerPeer; i++ {
		pc.observeJoin(testJoinID(fmt.Sprintf("hog-%d", i)), "hog") // the last is turned away
	}
	report := func(w *joinWatch) JoinWatchReport {
		w.mu.Lock()
		w.formedAt = time.Now()
		w.party = nil
		w.mu.Unlock()
		return w.report("id", func(peer.ID) bool { return true })
	}

	r := report(pc.watchJoins(testJoinID("marked"), spec, members))
	assert.Equal(t, []peer.ID{"hog"}, r.Unconfirmed)
	assert.Equal(t, []peer.ID{"other"}, r.AbsentOnline, "only the turned-away sender is marked")
	assert.True(t, r.EarlyDropped)

	ageEarlyJoins(pc)
	r = report(pc.watchJoins(testJoinID("after"), spec, members))
	assert.Empty(t, r.Unconfirmed)
	assert.ElementsMatch(t, []peer.ID{"hog", "other"}, r.AbsentOnline)
	assert.False(t, r.EarlyDropped)

	// too many senders to note one by one: a drop marks everyone
	now := time.Now()
	pc.joinWatches.mu.Lock()
	for i := 0; i < maxEarlyJoinDropPeers; i++ {
		pc.joinWatches.drops[peer.ID(fmt.Sprintf("sender-%d", i))] = now
	}
	pc.joinWatches.noteDrop("one-more", now, pc.timeout)
	pc.joinWatches.mu.Unlock()
	_, all := droppedSenders(pc)
	assert.True(t, all)
	r = report(pc.watchJoins(testJoinID("everyone"), spec, members))
	assert.ElementsMatch(t, []peer.ID{"hog", "other"}, r.Unconfirmed)
	assert.Empty(t, r.AbsentOnline)
}

// TestJoinWatchDropTableForgetsStaleSenders checks that a full table of
// turned-away senders noted longer than the party timeout ago is cleared
// before a drop is noted for everyone, also when the drop comes from the
// per-peer share, which returns before any sweep of the buffer; and that a
// full table of live senders still notes it for everyone.
func TestJoinWatchDropTableForgetsStaleSenders(t *testing.T) {
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	jw := pc.joinWatches
	fill := func(at time.Time) {
		jw.mu.Lock()
		defer jw.mu.Unlock()
		for i := 0; i < maxEarlyJoinDropPeers; i++ {
			jw.drops[peer.ID(fmt.Sprintf("sender-%d", i))] = at
		}
		// as if something were held: no sweep of the buffer runs meanwhile
		jw.nextSweep = time.Now().Add(time.Minute)
	}

	fill(time.Now().Add(-2 * time.Minute))
	for i := 0; i <= maxEarlyJoinsPerPeer; i++ {
		pc.observeJoin(testJoinID(fmt.Sprintf("hog-%d", i)), "hog") // the last is turned away
	}
	senders, all := droppedSenders(pc)
	assert.False(t, all, "stale senders filled the table, and the drop was noted for everyone")
	assert.Equal(t, map[peer.ID]bool{"hog": true}, senders)

	fill(time.Now())
	pc.observeJoin(testJoinID("hog-again"), "hog") // noted already: one map write
	_, all = droppedSenders(pc)
	assert.False(t, all)
	jw.mu.Lock()
	jw.noteDrop("one-more", time.Now(), pc.timeout)
	jw.mu.Unlock()
	_, all = droppedSenders(pc)
	assert.True(t, all, "a table of live senders did not note the drop for everyone")
}

// TestJoinWatchTimesOnlyMoveForward checks held and noted times against a
// handler that read the clock before another but took the lock after it: a
// held request's latest arrival and a noted drop never move back, and a held
// request's first arrival never moves forward.
func TestJoinWatchTimesOnlyMoveForward(t *testing.T) {
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	jw := pc.joinWatches
	joinID := testJoinID("out-of-order")
	t0 := time.Now()
	early, later := t0.Add(-time.Second), t0.Add(time.Second)

	jw.mu.Lock()
	pc.holdEarlyJoin(joinID, "member", t0)
	pc.holdEarlyJoin(joinID, "member", later)
	pc.holdEarlyJoin(joinID, "member", early) // read its clock first, locked last
	e := jw.early[joinID]["member"]
	jw.mu.Unlock()
	assert.Equal(t, later, e.last, "the latest arrival moved back")
	assert.Equal(t, early, e.first, "the first arrival is not the earliest")

	jw.mu.Lock()
	jw.noteDrop("sender", later, pc.timeout)
	jw.noteDrop("sender", early, pc.timeout)
	at := jw.drops["sender"]
	for i := 0; i < maxEarlyJoinDropPeers; i++ {
		jw.drops[peer.ID(fmt.Sprintf("live-%d", i))] = t0
	}
	jw.noteDrop("one-more", later, pc.timeout)
	jw.noteDrop("another", early, pc.timeout)
	all := jw.dropAll
	jw.mu.Unlock()
	assert.Equal(t, later, at, "a noted drop moved back")
	assert.Equal(t, later, all, "the drop noted for everyone moved back")
}

// TestJoinWatchFailedJoinLeavesHeldRequests checks that a join call that
// fails its input checks registers no watch, so the requests held for its
// attempt stay held for the join that follows.
func TestJoinWatchFailedJoinLeavesHeldRequests(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 2, time.Minute)
	pc := pcs[0]
	member := pcs[1].host.ID()
	joinID := testJoinID("bad-input")
	pc.observeJoin(joinID, member)
	stranger := tnet.RandIdentityOrFatal(t).ID().String()
	_, _, err := pc.JoinPartyWithWatch(joinID, stranger, peers, 1, make(chan string), testWatch(func(JoinWatchReport) {}))
	require.ErrorContains(t, err, "selected leader is not a party member")
	assert.Nil(t, pc.getJoinWatch(joinID))
	ids, perPeer := heldEarlyJoins(pc)
	assert.Equal(t, 1, ids, "the failed join took the held request")
	assert.Equal(t, 1, perPeer[member])
}

// TestJoinWatchSweepKeepsLiveEntries checks a sweep that finds some held
// requests live: it keeps them and schedules the next sweep for when the
// oldest of them can expire. And that a sender whose expired request was the
// last of its attempt comes back as a new one, from its new request.
func TestJoinWatchSweepKeepsLiveEntries(t *testing.T) {
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	now := time.Now()
	expired, live := now.Add(-time.Hour), now.Add(-10*time.Second)
	gone, kept, alone := testJoinID("gone"), testJoinID("kept"), testJoinID("alone")
	pc.joinWatches.mu.Lock()
	pc.joinWatches.early[gone] = map[peer.ID]earlyJoin{"old": {first: expired, last: expired}}
	pc.joinWatches.early[kept] = map[peer.ID]earlyJoin{"live": {first: live, last: live}}
	pc.joinWatches.early[alone] = map[peer.ID]earlyJoin{"back": {first: expired, last: expired}}
	pc.joinWatches.records = 3
	pc.joinWatches.mu.Unlock()

	// its expired request was the last of its attempt: the attempt goes, and
	// the request is a new one, with a sweep for the new attempt
	pc.observeJoin(alone, "back")
	pc.joinWatches.mu.Lock()
	_, goneHeld := pc.joinWatches.early[gone]
	_, keptHeld := pc.joinWatches.early[kept]
	back := pc.joinWatches.early[alone]["back"]
	nextSweep := pc.joinWatches.nextSweep
	pc.joinWatches.mu.Unlock()
	assert.False(t, goneHeld, "the expired request was not swept")
	assert.True(t, keptHeld, "the live request was swept")
	assert.False(t, back.first.Before(now), "held from its new request")
	assert.Equal(t, live.Add(time.Minute), nextSweep, "the next sweep is when the oldest live request can expire")
	ids, _ := heldEarlyJoins(pc)
	assert.Equal(t, 2, ids)
}

// TestJoinWatchRemovedBeforeOnClose checks that a closed watch is gone before
// its callback runs: a request for the attempt while OnClose is still running
// is held early, for a retry of the attempt, not lost to the closed watch.
func TestJoinWatchRemovedBeforeOnClose(t *testing.T) {
	timeout := time.Minute
	pcs, peers := setupJoinWatchCoordinators(t, 2, timeout)
	pc := pcs[0]
	member := pcs[1].host.ID()
	joinID := testJoinID("slow-callback")
	entered, release := make(chan struct{}), make(chan struct{})
	w := pc.watchJoins(joinID, testWatch(func(JoinWatchReport) {
		close(entered)
		<-release
	}), testIDs(t, peers))
	// led a party that formed a whole window ago, so it reports at once
	pc.finishJoinWatch(joinID, w, true, time.Now().Add(-timeout), []peer.ID{pc.host.ID()})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no report")
	}
	defer close(release)
	assert.Nil(t, pc.getJoinWatch(joinID), "the closed watch is still registered while OnClose runs")
	pc.observeJoin(joinID, member)
	ids, _ := heldEarlyJoins(pc)
	assert.Equal(t, 1, ids, "a request while OnClose runs was not held")
}

// TestJoinWatchRequestDuringRegistration races a member's request against
// the leader registering its watch and then creating its group, as
// JoinPartyWithWatch does: whichever comes first, the request is noted.
func TestJoinWatchRequestDuringRegistration(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 2, time.Minute)
	pc := pcs[0]
	member := pcs[1].host.ID()
	ids, err := pc.getPeerIDs(peers)
	require.NoError(t, err)
	for i := 0; i < 200; i++ {
		joinID := testJoinID(fmt.Sprintf("race-%d", i))
		spec := testWatch(func(JoinWatchReport) {})
		var w *joinWatch
		var groupErr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			w = pc.watchJoins(joinID, spec, ids)
			_, groupErr = pc.createJoinPartyGroups(joinID, ids[0], ids, 1)
		}()
		go func() {
			defer wg.Done()
			<-start
			pc.observeJoin(joinID, member)
		}()
		close(start)
		wg.Wait()
		require.NoError(t, groupErr)
		w.mu.Lock()
		_, noted := w.firstSeen[member]
		w.mu.Unlock()
		require.True(t, noted, "round %d: the request was lost", i)
		pc.removePeerGroup(joinID)
		pc.finishJoinWatch(joinID, w, false, time.Time{}, nil)
	}
}

// TestJoinWatchExpiredEntryCountsAgainstShare checks that a peer at its share
// of live early entries cannot revive an expired one.
func TestJoinWatchExpiredEntryCountsAgainstShare(t *testing.T) {
	pcs, _ := setupJoinWatchCoordinators(t, 1, time.Second)
	pc := pcs[0]
	now := time.Now()
	held := testJoinID("held")
	expired := now.Add(-time.Hour)
	pc.joinWatches.mu.Lock()
	for i := 0; i < maxEarlyJoinsPerPeer; i++ {
		pc.joinWatches.early[testJoinID(fmt.Sprintf("live-%d", i))] = map[peer.ID]earlyJoin{"hog": {first: now, last: now}}
	}
	pc.joinWatches.early[held] = map[peer.ID]earlyJoin{"hog": {first: expired, last: expired}, "other": {first: now, last: now}}
	pc.joinWatches.records = maxEarlyJoinsPerPeer + 2
	pc.joinWatches.mu.Unlock()

	pc.observeJoin(held, "hog")
	pc.joinWatches.mu.Lock()
	_, revived := pc.joinWatches.early[held]["hog"]
	_, other := pc.joinWatches.early[held]["other"]
	pc.joinWatches.mu.Unlock()
	assert.False(t, revived)
	assert.True(t, other)
	heldEarlyJoins(pc) // the record count still matches
}

// TestJoinWatchLifecycle checks when a watch is shared, replaced and dropped.
func TestJoinWatchLifecycle(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	ids := testIDs(t, peers)
	spec := func(session string) *JoinWatch {
		s := testWatch(func(JoinWatchReport) {})
		s.Session = session
		return s
	}

	// a member's watch is dropped when its join call finishes
	id := testJoinID("member")
	w := pc.watchJoins(id, spec("s"), ids)
	pc.finishJoinWatch(id, w, false, time.Time{}, nil)
	assert.Nil(t, pc.getJoinWatch(id))
	assert.False(t, w.join("s", time.Now(), time.Time{}, time.Minute), "a dropped watch can still be joined")

	// a retry in the same session shares the watch; another session replaces it
	id = testJoinID("retry")
	first := pc.watchJoins(id, spec("s"), ids)
	assert.Same(t, first, pc.watchJoins(id, spec("s"), ids))
	second := pc.watchJoins(id, spec("other-height"), ids)
	assert.NotSame(t, first, second)
	pc.finishJoinWatch(id, first, false, time.Time{}, nil)
	pc.finishJoinWatch(id, first, false, time.Time{}, nil)
	assert.Same(t, second, pc.getJoinWatch(id), "the old watch removed the new one")

	// a watch past its deadline is not shared
	id = testJoinID("expired")
	old := pc.watchJoins(id, spec("s"), ids)
	old.mu.Lock()
	old.deadline = time.Now().Add(-time.Second)
	old.mu.Unlock()
	assert.NotSame(t, old, pc.watchJoins(id, spec("s"), ids))

	// nor one whose join call is still running, its leader still sending
	// responses, with its party formed more than the timeout ago; formed
	// within it, it is shared
	id = testJoinID("formed-long-ago")
	running := pc.watchJoins(id, spec("s"), ids)
	group, err := pc.createJoinPartyGroups(id, ids[0], ids, 0)
	require.NoError(t, err)
	group.peerStatusLock.Lock()
	group.formedAt = time.Now().Add(-time.Minute / 2)
	group.peerStatusLock.Unlock()
	assert.Same(t, running, pc.watchJoins(id, spec("s"), ids), "a watch within its window is not shared")
	group.peerStatusLock.Lock()
	group.formedAt = time.Now().Add(-2 * time.Minute)
	group.peerStatusLock.Unlock()
	assert.NotSame(t, running, pc.watchJoins(id, spec("s"), ids), "a watch past its window is shared")
	pc.removePeerGroup(id)

	// no spec or no callback, no watch
	assert.Nil(t, pc.watchJoins(testJoinID("none"), nil, ids))
	noCallback := spec("s")
	noCallback.OnClose = nil
	assert.Nil(t, pc.watchJoins(testJoinID("none"), noCallback, ids))
	assert.Nil(t, pc.getJoinWatch(testJoinID("none")))
}

// TestJoinWatchJoinWithoutWatchLeavesOthersAlone checks that a join call with
// no watch of its own never finishes a watch another call registered under
// the same join id.
func TestJoinWatchJoinWithoutWatchLeavesOthersAlone(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 1, time.Minute)
	pc := pcs[0]
	joinID := testJoinID("no-watch")
	w := pc.watchJoins(joinID, testWatch(func(JoinWatchReport) {}), testIDs(t, peers))
	// a party of one led by us, which would report if it took the watch
	_, _, err := pc.JoinPartyWithWatch(joinID, peers[0], peers, 0, make(chan string), nil)
	require.NoError(t, err)
	w.mu.Lock()
	users, reporting := w.users, w.reporting
	w.mu.Unlock()
	assert.Equal(t, 1, users)
	assert.False(t, reporting)
	assert.Same(t, w, pc.getJoinWatch(joinID))
}

// TestJoinWatchPartyOfOne checks the party of one, which forms without a
// leader exchange, still reports.
func TestJoinWatchPartyOfOne(t *testing.T) {
	pcs, peers := setupJoinWatchCoordinators(t, 1, 300*time.Millisecond)
	pc := pcs[0]
	reports := make(chan JoinWatchReport, 1)
	joinID := testJoinID("single")
	online, _, err := pc.JoinPartyWithWatch(joinID, peers[0], peers, 0, make(chan string), testWatch(func(r JoinWatchReport) { reports <- r }))
	require.NoError(t, err)
	require.Len(t, online, 1)
	select {
	case r := <-reports:
		assert.Equal(t, []peer.ID{pc.host.ID()}, r.Party)
	case <-time.After(2 * time.Second):
		t.Fatal("no report from the party of one")
	}
}

// TestJoinWatchNoReportAfterStop checks that a window closing after the
// coordinator stopped reports nothing: its connections are closing, so every
// member would look offline.
func TestJoinWatchNoReportAfterStop(t *testing.T) {
	originalApplyDeadline := ApplyDeadline.Load()
	ApplyDeadline.Store(false)
	t.Cleanup(func() { ApplyDeadline.Store(originalApplyDeadline) })
	h := setupHosts(t, 1)[0]
	pc := NewPartyCoordinator(h, 300*time.Millisecond)
	peers := []string{h.ID().String()}
	reports := make(chan JoinWatchReport, 1)
	joinID := testJoinID("stopped")
	_, _, err := pc.JoinPartyWithWatch(joinID, peers[0], peers, 0, make(chan string), testWatch(func(r JoinWatchReport) { reports <- r }))
	require.NoError(t, err)
	pc.Stop()
	select {
	case r := <-reports:
		t.Fatalf("reported after stop: %+v", r)
	case <-time.After(time.Second):
	}
	assert.Nil(t, pc.getJoinWatch(joinID))
}

// TestJoinWatchLateLeaderCountsEveryOnlineMember is the false-never guard:
// with the leader registering after every member has started asking, and the
// party forming within a retry interval of that, every online member still
// shows as in the party, not picked or late, never as absent. Members stop
// asking once the party forms, so their early requests can be their only ones.
func TestJoinWatchLateLeaderCountsEveryOnlineMember(t *testing.T) {
	const n, rounds = 7, 6
	timeout := 2 * time.Second
	pcs, peers := setupJoinWatchCoordinators(t, n, timeout)
	var mu sync.Mutex
	var reports []JoinWatchReport
	var wg sync.WaitGroup
	for round := 0; round < rounds; round++ {
		joinID := testJoinID(fmt.Sprintf("late-leader-%d", round))
		leader := round % n
		for i, pc := range pcs {
			watch := testWatch(func(r JoinWatchReport) {
				mu.Lock()
				reports = append(reports, r)
				mu.Unlock()
			})
			wg.Add(1)
			go func(i int, pc *PartyCoordinator) {
				defer wg.Done()
				wait := time.Duration((i*37+round*11)%150) * time.Millisecond
				if i == leader {
					wait = 600 * time.Millisecond
				}
				time.Sleep(wait)
				_, _, _ = pc.JoinPartyWithWatch(joinID, peers[leader], peers, 3, make(chan string), watch)
				pc.ReleaseStream(joinID)
			}(i, pc)
		}
	}
	wg.Wait()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) == rounds
	}, 3*timeout, 50*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, r := range reports {
		assert.Empty(t, r.AbsentOnline, "%s: online members counted absent", r.JoinID)
		assert.Empty(t, r.AbsentOffline, r.JoinID)
		assert.Equal(t, n, len(r.Party)+len(r.NotPicked)+len(r.Late), r.JoinID)
	}
}
