package tss

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p-core/crypto"
	"github.com/libp2p/go-libp2p-core/peer"
	tnet "github.com/libp2p/go-libp2p-testing/net"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/p2p"
	"gitlab.com/thorchain/thornode/v3/bifrost/p2p/conversion"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/monitor"
)

func TestKeysignJoinSession(t *testing.T) {
	assert.Equal(t, "abc/42", keysignJoinSession("abc", 42))
	assert.NotEqual(t, keysignJoinSession("abc", 42), keysignJoinSession("abc", 43))
}

func TestPeerPubKeys(t *testing.T) {
	ensureBech32Prefix()
	a, err := conversion.GetPeerIDFromPubKey(testPubKeys[0])
	require.NoError(t, err)
	b, err := conversion.GetPeerIDFromPubKey(testPubKeys[1])
	require.NoError(t, err)
	got := peerPubKeys([]peer.ID{b, a})
	want := []string{testPubKeys[0], testPubKeys[1]}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	assert.Equal(t, want, got, "node pubkeys, sorted")
	assert.Equal(t, peer.ID("not-a-key").String(), peerPubKey("not-a-key"), "falls back to the peer id")
}

// privateMetrics returns enabled metrics registered on a registry of their
// own, to read back.
func privateMetrics(t *testing.T) (*monitor.Metric, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	orig := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = reg
	t.Cleanup(func() { prometheus.DefaultRegisterer = orig })
	metrics := monitor.NewMetric()
	metrics.Enable()
	return metrics, reg
}

// counterValues reads the counter family name from reg, by the value of its
// outcome label ("" for none).
func counterValues(t *testing.T, reg *prometheus.Registry, name string) map[string]float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			outcome := ""
			for _, l := range m.GetLabel() {
				if l.GetName() == "outcome" {
					outcome = l.GetValue()
				}
			}
			got[outcome] += m.GetCounter().GetValue()
		}
	}
	return got
}

// TestReportKeysignJoinsCounts checks the counters a closed window adds to:
// each eligible member in exactly one outcome.
func TestReportKeysignJoinsCounts(t *testing.T) {
	metrics, reg := privateMetrics(t)
	server := &TssServer{logger: zerolog.Nop(), tssMetrics: metrics, stopChan: make(chan struct{})}
	server.reportKeysignJoins("msg", 0)(p2p.JoinWatchReport{
		Party:         []peer.ID{"a", "b", "c"},
		NotPicked:     []peer.ID{"d"},
		Late:          map[peer.ID]time.Duration{"e": time.Second, "f": 2 * time.Second},
		AbsentOnline:  []peer.ID{"g"},
		AbsentOffline: []peer.ID{"h", "i", "j", "k"},
		Unconfirmed:   []peer.ID{"l", "m"},
		EarlyDropped:  true,
	})

	assert.Equal(t, map[string]float64{
		"party":          3,
		"not_picked":     1,
		"late":           2,
		"absent_online":  1,
		"absent_offline": 4,
		"unconfirmed":    2,
	}, counterValues(t, reg, "Tss_Tss_keysign_join"))
}

// TestJoinKeySignPartySignatureFirst delivers the party's signature while this
// node, a participant, is joining a rotated keysign party as a member: the
// join returns ErrSignReceived from the first leader, without rotating, and
// counts Tss_Tss_keysign_signature_first once. The signature itself reaching
// the caller is TestWaitForSignaturesReceivesSignatureFromRotatedParty's.
func TestJoinKeySignPartySignatureFirst(t *testing.T) {
	ensureBech32Prefix()
	originalApplyDeadline := p2p.ApplyDeadline.Load()
	p2p.ApplyDeadline.Store(false) // mocknet pipes do not support deadlines
	t.Cleanup(func() { p2p.ApplyDeadline.Store(originalApplyDeadline) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	priv, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	require.NoError(t, err)
	h, err := mocknet.New(ctx).AddPeer(priv, tnet.RandLocalTCPAddress())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	pc := p2p.NewPartyCoordinator(h, 10*time.Second)
	t.Cleanup(pc.Stop)
	metrics, reg := privateMetrics(t)
	var logs bytes.Buffer
	server := &TssServer{
		logger:           zerolog.New(&logs),
		tssMetrics:       metrics,
		partyCoordinator: pc,
		stopChan:         make(chan struct{}),
	}
	// this node is a participant, as KeySign requires, and does not lead the
	// first attempt of the msg id picked below
	ours, err := conversion.GetPubKeyFromPeerID(h.ID().String())
	require.NoError(t, err)
	participants := append([]string{ours}, testPubKeys[:3]...)
	ids, err := conversion.GetPeerIDsFromPubKeys(participants)
	require.NoError(t, err)
	peerStrings := make([]string, len(ids))
	for i, id := range ids {
		peerStrings[i] = id.String()
	}
	const height = int64(42)
	var msgID string
	var leaders []string
	for i := 0; ; i++ {
		msgID = fmt.Sprintf("signature-first-%d", i)
		leaders, err = p2p.LeaderNodes(msgID, height, peerStrings)
		require.NoError(t, err)
		if leaders[0] != h.ID().String() {
			break
		}
	}
	// unbuffered: the send completes only inside the join's wait
	sigChan := make(chan string)
	sent := make(chan struct{})
	go func() {
		sigChan <- "signature received"
		close(sent)
	}()

	_, leader, err := server.joinKeySignParty(msgID, "3.22.0", height, participants, 2, sigChan)
	require.ErrorIs(t, err, p2p.ErrSignReceived)
	<-sent
	assert.Equal(t, leaders[0], leader, "rotated past the first leader")
	assert.Equal(t, map[string]float64{"": 1}, counterValues(t, reg, "Tss_Tss_keysign_signature_first"))
	assert.Empty(t, counterValues(t, reg, "Tss_Tss_keysign_join"), "a member reported a window")
	var first []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["message"] == "keysign signature arrived while we were joining" {
			first = append(first, entry)
		}
	}
	require.Len(t, first, 1)
	assert.Equal(t, float64(1), first[0]["attempt"])
	assert.Equal(t, leaders[0], first[0]["leader"])
}

func TestReportKeysignJoins(t *testing.T) {
	ensureBech32Prefix()
	a, err := conversion.GetPeerIDFromPubKey(testPubKeys[0])
	require.NoError(t, err)
	report := p2p.JoinWatchReport{
		JoinID:        "join",
		FormedAt:      time.Now(),
		Party:         []peer.ID{a},
		NotPicked:     []peer.ID{"x"},
		Late:          map[peer.ID]time.Duration{a: 1500 * time.Millisecond},
		AbsentOnline:  []peer.ID{"y"},
		AbsentOffline: []peer.ID{"z"},
		Unconfirmed:   []peer.ID{"u"},
		EarlyDropped:  true,
	}
	for _, metrics := range []*monitor.Metric{monitor.NewMetric(), nil} {
		var logs bytes.Buffer
		server := &TssServer{logger: zerolog.New(&logs), tssMetrics: metrics, stopChan: make(chan struct{})}
		assert.NotPanics(t, func() { server.reportKeysignJoins("msg", 1)(report) })
		assert.NotPanics(t, func() { server.countSignatureFirst("msg", a.String(), 0) })

		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		require.Len(t, lines, 2)
		var window map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &window))
		assert.Equal(t, "keysign join window closed", window["message"])
		assert.Equal(t, float64(2), window["attempt"], "attempts from 1, as the rotation warning logs them")
		assert.Contains(t, window, "formed_at")
		// not node keys, so logged by peer id
		assert.Equal(t, []any{peer.ID("y").String()}, window["absent_online"])
		assert.Equal(t, []any{peer.ID("z").String()}, window["absent_offline"])
		assert.Equal(t, []any{peer.ID("u").String()}, window["unconfirmed"])
		assert.Equal(t, true, window["early_dropped"])
		var first map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[1]), &first))
		assert.Equal(t, float64(1), first["attempt"])

		// shutting down: nothing is reported
		logs.Reset()
		close(server.stopChan)
		server.reportKeysignJoins("msg", 1)(report)
		assert.Empty(t, logs.String())
	}
}
