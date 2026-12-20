package tss

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/libp2p/go-libp2p-core/peer"

	"gitlab.com/thorchain/thornode/v3/bifrost/p2p"
	"gitlab.com/thorchain/thornode/v3/bifrost/p2p/conversion"
)

// Keysign join telemetry measures who joins keysign parties late and who never
// joins, before anything is charged for it. The leader of each join attempt
// keeps listening, and only listening, for a fixed window after its party
// formed (p2p.PartyCoordinator.JoinPartyWithWatch), then logs one line and
// counts each member's outcome in Tss_Tss_keysign_join.
//
// A member whose keysign ended because the party's signature reached it while
// it was joining counts that itself, in Tss_Tss_keysign_signature_first. It is
// a member-side count, not part of the leader's outcomes: such a member may
// also be counted by the leader, as not picked or late by when its first
// request reached the leader, as absent if none did in time, or as unconfirmed
// if its first request may have been turned away.

// keysignJoinSession names what a keysign join attempt signs, for the join
// watch: a join id does not name the keysign height.
func keysignJoinSession(msgID string, height int64) string {
	return msgID + "/" + strconv.FormatInt(height, 10)
}

// reportKeysignJoins returns the callback that logs and counts what this node,
// as the leader of keysign join attempt attempt (from 0), saw of its members'
// requests. Logs number attempts from 1, as the rotation warning does. Each
// eligible member is counted in exactly one outcome of Tss_Tss_keysign_join.
func (t *TssServer) reportKeysignJoins(msgID string, attempt int) func(p2p.JoinWatchReport) {
	return func(r p2p.JoinWatchReport) {
		select {
		case <-t.stopChan:
			return // shutting down
		default:
		}
		late := make([]string, 0, len(r.Late))
		for p, d := range r.Late {
			late = append(late, fmt.Sprintf("%s:%dms", peerPubKey(p), d.Milliseconds()))
		}
		sort.Strings(late)
		t.logger.Info().
			Str("msg_id", msgID).
			Str("join_id", r.JoinID).
			Int("attempt", attempt+1).
			Time("formed_at", r.FormedAt).
			Int("party", len(r.Party)).
			Strs("not_picked", peerPubKeys(r.NotPicked)).
			Strs("late", late).
			Strs("absent_online", peerPubKeys(r.AbsentOnline)).
			Strs("absent_offline", peerPubKeys(r.AbsentOffline)).
			Strs("unconfirmed", peerPubKeys(r.Unconfirmed)).
			Bool("early_dropped", r.EarlyDropped).
			Msg("keysign join window closed")
		m := t.tssMetrics
		m.KeysignJoin("party", len(r.Party))
		m.KeysignJoin("not_picked", len(r.NotPicked))
		m.KeysignJoin("late", len(r.Late))
		m.KeysignJoin("absent_online", len(r.AbsentOnline))
		m.KeysignJoin("absent_offline", len(r.AbsentOffline))
		m.KeysignJoin("unconfirmed", len(r.Unconfirmed))
	}
}

// countSignatureFirst records that our keysign ended because the party's
// signature reached us while we were joining attempt attempt (from 0), led
// by leader.
func (t *TssServer) countSignatureFirst(msgID, leader string, attempt int) {
	t.logger.Info().
		Str("msg_id", msgID).
		Int("attempt", attempt+1).
		Str("leader", leader).
		Msg("keysign signature arrived while we were joining")
	t.tssMetrics.KeysignSignatureFirst()
}

// peerPubKey is the node pubkey of p, or its peer id if that cannot be read.
func peerPubKey(p peer.ID) string {
	pk, err := conversion.GetPubKeyFromPeerID(p.String())
	if err != nil {
		return p.String()
	}
	return pk
}

func peerPubKeys(ids []peer.ID) []string {
	out := make([]string, 0, len(ids))
	for _, p := range ids {
		out = append(out, peerPubKey(p))
	}
	sort.Strings(out)
	return out
}
