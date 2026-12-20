package p2p

import (
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p-core/network"
	"github.com/libp2p/go-libp2p-core/peer"
)

// A join watch is listen-only telemetry for one keysign join attempt. The
// leader already receives every member's request to join the attempt, and
// drops the ones that come after the party forms. A watch only notes when each
// eligible member first asked, until a fixed window after the party formed,
// and then reports who was in the party, who asked in time but was not picked,
// who asked late and who never asked. It sends nothing, never touches the
// party, and is gone when its window closes.

const (
	// maxEarlyJoinIDs bounds the join attempts whose requests a node holds
	// before it registers them, in case it is their leader and registers late.
	maxEarlyJoinIDs = 512
	// maxEarlyJoinsPerPeer bounds how many of those one peer can hold, so one
	// peer cannot crowd out the others.
	maxEarlyJoinsPerPeer = 64
	// maxEarlyJoinRecords bounds the early requests held in all, so many
	// senders under one attempt cannot grow the buffer either.
	maxEarlyJoinRecords = 4096
	// maxEarlyJoinDropPeers bounds the senders whose turned-away early
	// requests are remembered one by one; past it, one is remembered for
	// everyone.
	maxEarlyJoinDropPeers = 256
	// joinAttemptDigestLength is the hex sha256 that follows
	// FrostJoinAttemptIDPrefix in a join attempt id.
	joinAttemptDigestLength = 64
)

// JoinWatch asks for listen-only telemetry of one keysign join attempt (see
// PartyCoordinator.JoinPartyWithWatch). The attempt's eligible members are the
// join's peers.
type JoinWatch struct {
	// Session names what is signed. Join ids do not name the keysign height,
	// so a retry shares an open watch only for the same session.
	Session string
	// OnClose gets the report, if this node leads the attempt and the party
	// forms, once the window has closed. It runs on its own goroutine.
	OnClose func(JoinWatchReport)
}

// JoinWatchReport is what the leader of a join attempt saw of its members'
// requests to join, up to the party timeout after the party formed.
type JoinWatchReport struct {
	JoinID string
	// FormedAt is when the party reached the threshold.
	FormedAt time.Time
	// Party is the members picked for the party, the leader included.
	Party []peer.ID
	// NotPicked asked before the party formed but were not picked.
	NotPicked []peer.ID
	// Late first asked after the party formed and before the window closed,
	// by how long after.
	Late map[peer.ID]time.Duration
	// AbsentOnline did not ask before the window closed, but were connected
	// when the report was made: online, so they most likely were not at this
	// attempt (another msg id, a keysign that ended for them first, or a slow
	// start).
	AbsentOnline []peer.ID
	// AbsentOffline did not ask before the window closed and were not
	// connected when the report was made.
	AbsentOffline []peer.ID
	// Unconfirmed were marked (EarlyDropped) and were not seen asking before
	// the party formed: they asked late as far as the watch knows, or not
	// before the window closed, but the request that would have shown them
	// on time may have been turned away. They are in none of Late,
	// AbsentOnline and AbsentOffline.
	Unconfirmed []peer.ID
	// EarlyDropped tells that the watch marked at least one eligible member
	// whose early request may have been turned away for lack of room: an
	// early request from it, for this attempt or another, was turned away
	// within the party timeout before the watch was registered, or so many
	// senders' were that every member was marked.
	EarlyDropped bool
}

// joinWatch collects the first request of each eligible member of one join
// attempt.
type joinWatch struct {
	session  string
	eligible map[peer.ID]bool
	onClose  func(JoinWatchReport)
	// unconfirmed are the eligible members marked when the watch was
	// registered, whose early request may have been turned away
	unconfirmed map[peer.ID]bool

	mu        sync.Mutex
	firstSeen map[peer.ID]time.Time
	// deadline is zero until the leader's join call returns with a formed
	// party; requests are noted until then, and report leaves out those that
	// came after it
	deadline  time.Time
	formedAt  time.Time
	party     []peer.ID
	closed    bool
	users     int
	reporting bool
}

// note records p's first request, if p is eligible and the window is open.
func (w *joinWatch) note(p peer.ID, at time.Time) {
	if !w.eligible[p] {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || (!w.deadline.IsZero() && at.After(w.deadline)) {
		return
	}
	if seen, ok := w.firstSeen[p]; !ok || at.Before(seen) {
		w.firstSeen[p] = at
	}
}

// join adds a join call to a watch that is still open for the same session.
// formed is when the party of a join call still running for the attempt
// formed, zero if none has: once the party timeout from then has passed, the
// window has ended, though the deadline is set only when that call returns.
func (w *joinWatch) join(session string, now, formed time.Time, timeout time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.session != session || (!w.deadline.IsZero() && now.After(w.deadline)) {
		return false
	}
	if !formed.IsZero() && now.After(formed.Add(timeout)) {
		return false
	}
	w.users++
	return true
}

// report closes the watch and sorts its members. A first request after the
// deadline does not count: the window ends at the party timeout after
// formation, even when the leader was still sending its responses then. A
// marked member seen before formation asked on time; one that was not is
// unconfirmed rather than late or absent. connected tells whether a member
// that did not ask in time is connected.
func (w *joinWatch) report(joinID string, connected func(peer.ID) bool) JoinWatchReport {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	r := JoinWatchReport{
		JoinID:       joinID,
		FormedAt:     w.formedAt,
		Party:        w.party,
		Late:         map[peer.ID]time.Duration{},
		EarlyDropped: len(w.unconfirmed) > 0,
	}
	inParty := make(map[peer.ID]bool, len(w.party))
	for _, p := range w.party {
		inParty[p] = true
	}
	for p := range w.eligible {
		if inParty[p] {
			continue
		}
		seen, ok := w.firstSeen[p]
		if ok && !w.deadline.IsZero() && seen.After(w.deadline) {
			ok = false
		}
		switch {
		case ok && !seen.After(w.formedAt):
			r.NotPicked = append(r.NotPicked, p)
		case w.unconfirmed[p]:
			r.Unconfirmed = append(r.Unconfirmed, p)
		case ok:
			r.Late[p] = seen.Sub(w.formedAt)
		case connected(p):
			r.AbsentOnline = append(r.AbsentOnline, p)
		default:
			r.AbsentOffline = append(r.AbsentOffline, p)
		}
	}
	return r
}

// earlyJoin is a member's request that reached us before we registered its
// attempt: first is when it first asked, which classifies it, and last is
// when it last asked, which keeps it held.
type earlyJoin struct {
	first, last time.Time
}

// joinWatches holds a node's open join watches and the requests that reached
// it before it registered their attempt.
type joinWatches struct {
	mu      sync.Mutex
	watches map[string]*joinWatch
	early   map[string]map[peer.ID]earlyJoin
	// records counts the entries in early
	records int
	// nextSweep is no later than the earliest time a held request can
	// expire, zero when nothing is held: a sweep before then finds nothing
	nextSweep time.Time
	// drops is when an early request from each sender was last turned away
	// for lack of room, and dropAll when one was while drops was full: a
	// watch registered within the party timeout after may have missed that
	// sender, or anyone
	drops   map[peer.ID]time.Time
	dropAll time.Time
}

func newJoinWatches() *joinWatches {
	return &joinWatches{
		watches: make(map[string]*joinWatch),
		early:   make(map[string]map[peer.ID]earlyJoin),
		drops:   make(map[peer.ID]time.Time),
	}
}

// noteDrop notes that an early request from p was turned away for lack of
// room. A sender already noted, or one with room left, costs a map write. A
// new sender when maxEarlyJoinDropPeers are noted first forgets the ones
// noted longer than timeout ago, one pass over at most that many; only if
// none can be forgotten is the drop noted for everyone. A noted time only
// moves forward: handlers read the clock before they take mu, so now can be
// older than what is noted. The caller holds mu.
func (jw *joinWatches) noteDrop(p peer.ID, now time.Time, timeout time.Duration) {
	if at, ok := jw.drops[p]; ok {
		if now.After(at) {
			jw.drops[p] = now
		}
		return
	}
	if len(jw.drops) >= maxEarlyJoinDropPeers {
		jw.forgetDrops(now, timeout)
	}
	if len(jw.drops) < maxEarlyJoinDropPeers {
		jw.drops[p] = now
		return
	}
	if now.After(jw.dropAll) {
		jw.dropAll = now
	}
}

// forgetDrops deletes the drops noted longer than timeout before now. The
// caller holds mu.
func (jw *joinWatches) forgetDrops(now time.Time, timeout time.Duration) {
	for p, at := range jw.drops {
		if now.Sub(at) > timeout {
			delete(jw.drops, p)
		}
	}
}

// mayHaveDropped reports whether an early request from p was turned away
// within timeout before now. The caller holds mu.
func (jw *joinWatches) mayHaveDropped(p peer.ID, now time.Time, timeout time.Duration) bool {
	if !jw.dropAll.IsZero() && now.Sub(jw.dropAll) <= timeout {
		return true
	}
	at, ok := jw.drops[p]
	return ok && now.Sub(at) <= timeout
}

// validJoinAttemptID reports whether id has the form of a keysign join attempt
// id, FrostJoinAttemptIDPrefix and a lowercase hex sha256. Only those attempts
// can be watched, so a request for any other id is not held early: the id is
// the peer's to choose.
func validJoinAttemptID(id string) bool {
	digest, ok := strings.CutPrefix(id, FrostJoinAttemptIDPrefix)
	if !ok || len(digest) != joinAttemptDigestLength {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// watchJoins registers spec for the join attempt joinID, whose eligible
// members are peers, and returns the watch, or nil for a nil spec or one
// without OnClose. A watch still open for the same session is shared instead,
// unless the party of a join call still running for joinID formed more than
// the party timeout ago: its leader may still be sending responses, but the
// window has ended. A member whose early request may have been turned away
// for lack of room within the party timeout (mayHaveDropped) is marked: if it
// is not seen asking before the party forms, it is unconfirmed.
func (pc *PartyCoordinator) watchJoins(joinID string, spec *JoinWatch, peers []peer.ID) *joinWatch {
	if spec == nil || spec.OnClose == nil {
		return nil
	}
	now := time.Now()
	// read before mu, which is never held with joinPartyGroupLock
	formed := pc.groupFormedAt(joinID)
	jw := pc.joinWatches
	jw.mu.Lock()
	if live := jw.watches[joinID]; live != nil && live.join(spec.Session, now, formed, pc.timeout) {
		jw.mu.Unlock()
		return live
	}
	w := &joinWatch{
		session:   spec.Session,
		eligible:  make(map[peer.ID]bool, len(peers)),
		onClose:   spec.OnClose,
		firstSeen: make(map[peer.ID]time.Time),
		users:     1,
	}
	for _, p := range peers {
		w.eligible[p] = true
		if jw.mayHaveDropped(p, now, pc.timeout) {
			if w.unconfirmed == nil {
				w.unconfirmed = make(map[peer.ID]bool)
			}
			w.unconfirmed[p] = true
		}
	}
	jw.watches[joinID] = w
	early := jw.early[joinID]
	delete(jw.early, joinID)
	jw.records -= len(early)
	jw.mu.Unlock()
	// members start asking before a slow leader registers the attempt; one
	// whose latest request is within the party timeout counts, from its first
	for p, e := range early {
		if now.Sub(e.last) <= pc.timeout {
			w.note(p, e.first)
		}
	}
	return w
}

func (pc *PartyCoordinator) getJoinWatch(joinID string) *joinWatch {
	pc.joinWatches.mu.Lock()
	defer pc.joinWatches.mu.Unlock()
	return pc.joinWatches.watches[joinID]
}

// removeJoinWatch removes w from joinID, unless another watch has taken its
// place since.
func (pc *PartyCoordinator) removeJoinWatch(joinID string, w *joinWatch) {
	pc.joinWatches.mu.Lock()
	defer pc.joinWatches.mu.Unlock()
	if pc.joinWatches.watches[joinID] == w {
		delete(pc.joinWatches.watches, joinID)
	}
}

// hasPeerGroup reports whether a join call for joinID is running here.
func (pc *PartyCoordinator) hasPeerGroup(joinID string) bool {
	pc.joinPartyGroupLock.Lock()
	defer pc.joinPartyGroupLock.Unlock()
	_, ok := pc.peersGroup[joinID]
	return ok
}

// groupFormedAt is when the party of the join call for joinID running here
// formed, or zero if none is running or its party has not formed.
func (pc *PartyCoordinator) groupFormedAt(joinID string) time.Time {
	pc.joinPartyGroupLock.Lock()
	group := pc.peersGroup[joinID]
	pc.joinPartyGroupLock.Unlock()
	if group == nil {
		return time.Time{}
	}
	return group.getFormedAt()
}

// observeJoin notes a request to join joinID from p. A request for an attempt
// this node has not registered is held for up to the party timeout after the
// member's latest request, unless a join call for the attempt is already
// running here without a watch (a FROST attempt, for one): nothing will ever
// watch it.
//
// The peer group is read before the watch. A watched join registers its watch
// before it creates its group and removes the group before it finishes the
// watch (JoinPartyWithWatch), so a watch registered after the group was read
// is still found. A group read with no watch found is a join without a watch,
// or a watched one that finished in between; that request is not held
// either, since only a retry of the same attempt could use it, and by then it
// would be stale. The two locks are taken one after the other, never nested.
func (pc *PartyCoordinator) observeJoin(joinID string, p peer.ID) {
	now := time.Now()
	group := pc.hasPeerGroup(joinID)
	jw := pc.joinWatches
	jw.mu.Lock()
	w := jw.watches[joinID]
	if w == nil && !group && validJoinAttemptID(joinID) {
		pc.holdEarlyJoin(joinID, p, now)
	}
	jw.mu.Unlock()
	if w != nil {
		w.note(p, now)
	}
}

// holdEarlyJoin holds an early request from p for joinID, keeping its first
// arrival and refreshing its latest. A refresh costs two map lookups. A new
// entry also counts p's share, one lookup in each held attempt (at most
// maxEarlyJoinIDs). The sweep of every held request runs only for a new
// attempt or when the buffer is full, and only once one can have expired. A
// request turned away for lack of room is noted (noteDrop, for its cost).
// Handlers read the clock before they take the lock, so now can be older than
// a held time: a held request's latest arrival only moves forward and its
// first only back. The caller holds joinWatches.mu.
func (pc *PartyCoordinator) holdEarlyJoin(joinID string, p peer.ID, now time.Time) {
	jw := pc.joinWatches
	if held, ok := jw.early[joinID]; ok {
		if e, already := held[p]; already {
			if now.Sub(e.last) <= pc.timeout {
				if now.After(e.last) {
					e.last = now
				}
				if now.Before(e.first) {
					e.first = now
				}
				held[p] = e
				return
			}
			// expired: it comes back as a new admission, within the shares
			// below
			delete(held, p)
			jw.records--
			if len(held) == 0 {
				delete(jw.early, joinID)
			}
		}
	}
	perPeer := 0
	for _, entries := range jw.early {
		if e, has := entries[p]; has && now.Sub(e.last) <= pc.timeout {
			perPeer++
		}
	}
	if perPeer >= maxEarlyJoinsPerPeer {
		jw.noteDrop(p, now, pc.timeout)
		return
	}
	held, ok := jw.early[joinID]
	if (!ok || jw.records >= maxEarlyJoinRecords) && !now.Before(jw.nextSweep) {
		// a new attempt, or no room: reclaim what has expired first
		pc.dropExpiredEarlyJoins(now)
		held, ok = jw.early[joinID]
	}
	if jw.records >= maxEarlyJoinRecords {
		jw.noteDrop(p, now, pc.timeout)
		return
	}
	if !ok {
		if len(jw.early) >= maxEarlyJoinIDs {
			jw.noteDrop(p, now, pc.timeout)
			return
		}
		held = make(map[peer.ID]earlyJoin)
		jw.early[joinID] = held
	}
	held[p] = earlyJoin{first: now, last: now}
	jw.records++
	if jw.nextSweep.IsZero() {
		jw.nextSweep = now.Add(pc.timeout)
	}
}

// dropExpiredEarlyJoins deletes the early requests whose latest arrival is
// older than the party timeout, the attempts left with none and the noted
// drops that old, and notes when the next held request can expire. The
// caller holds joinWatches.mu.
func (pc *PartyCoordinator) dropExpiredEarlyJoins(now time.Time) {
	jw := pc.joinWatches
	jw.forgetDrops(now, pc.timeout)
	var oldest time.Time
	for id, entries := range jw.early {
		for p, e := range entries {
			if now.Sub(e.last) > pc.timeout {
				delete(entries, p)
				jw.records--
				continue
			}
			if oldest.IsZero() || e.last.Before(oldest) {
				oldest = e.last
			}
		}
		if len(entries) == 0 {
			delete(jw.early, id)
		}
	}
	jw.nextSweep = time.Time{}
	if !oldest.IsZero() {
		jw.nextSweep = oldest.Add(pc.timeout)
	}
}

// finishJoinWatch ends a join call's use of w, the watch it registered or
// shares for joinID. If the call led a party that formed at formedAt (zero for
// now), the watch reports once the party timeout from then has passed, or at
// once if it already has; otherwise the last call to finish drops it.
func (pc *PartyCoordinator) finishJoinWatch(joinID string, w *joinWatch, ledFormedParty bool, formedAt time.Time, party []peer.ID) {
	if w == nil {
		return
	}
	if formedAt.IsZero() {
		formedAt = time.Now()
	}
	deadline := formedAt.Add(pc.timeout)
	w.mu.Lock()
	w.users--
	schedule := false
	if ledFormedParty && !w.reporting {
		w.reporting = true
		schedule = true
		w.formedAt = formedAt
		w.deadline = deadline
		w.party = append([]peer.ID(nil), party...)
	}
	release := !w.reporting && w.users <= 0
	if release {
		w.closed = true
	}
	w.mu.Unlock()
	if release {
		pc.removeJoinWatch(joinID, w)
		return
	}
	if !schedule {
		return
	}
	time.AfterFunc(time.Until(deadline), func() {
		// removed first, on shutdown too: a request for joinID from here on
		// is held early, for a retry of the attempt, rather than lost to a
		// closed watch while OnClose runs
		pc.removeJoinWatch(joinID, w)
		select {
		case <-pc.stopChan:
			// shutting down: our own connections are closing, so the report
			// would count members as offline that are not
			return
		default:
		}
		// connectedness is read now: at the deadline, or later if the leader
		// was still sending its responses then
		r := w.report(joinID, func(p peer.ID) bool {
			return pc.host.Network().Connectedness(p) == network.Connected
		})
		w.onClose(r)
	})
}
