package monitor

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

type Metric struct {
	keygenCounter      *prometheus.CounterVec
	keysignCounter     *prometheus.CounterVec
	joinPartyCounter   *prometheus.CounterVec
	keySignTime        prometheus.Gauge
	keyGenTime         prometheus.Gauge
	joinPartyTime      *prometheus.GaugeVec
	keysignJoinCounter *prometheus.CounterVec
	signatureFirst     prometheus.Counter
	logger             zerolog.Logger
}

// keysignJoinHelp defines the outcomes of Tss_Tss_keysign_join.
const keysignJoinHelp = "Keysign join attempt members by outcome, as the attempt's leader saw them " +
	"once the window after its party formed had closed (listen-only telemetry): " +
	"party (picked), not_picked (asked before the party formed, not picked), " +
	"late (first asked after the party formed), " +
	"absent_online (did not ask in time, still connected), " +
	"absent_offline (did not ask in time, not connected), " +
	"unconfirmed (not seen asking before the party formed, but an early request " +
	"of theirs may have been turned away for lack of room, so they may have asked on time)"

// KeysignJoin counts n members of keysign join attempts with the given
// outcome, as the attempt's leader saw them: party, not_picked, late,
// absent_online, absent_offline or unconfirmed (see keysignJoinHelp).
func (m *Metric) KeysignJoin(outcome string, n int) {
	if m == nil || n <= 0 {
		return
	}
	m.keysignJoinCounter.WithLabelValues(outcome).Add(float64(n))
}

// KeysignSignatureFirst counts a keysign join of ours that ended because the
// party's signature reached us first. It is a member-side count, apart from
// the leader's outcomes, which may also count the same member.
func (m *Metric) KeysignSignatureFirst() {
	if m == nil {
		return
	}
	m.signatureFirst.Inc()
}

func (m *Metric) UpdateKeyGen(keygenTime time.Duration, success bool) {
	if success {
		m.keyGenTime.Set(float64(keygenTime))
		m.keygenCounter.WithLabelValues("success").Inc()
	} else {
		m.keygenCounter.WithLabelValues("failure").Inc()
	}
}

func (m *Metric) UpdateKeySign(keysignTime time.Duration, success bool) {
	if success {
		m.keySignTime.Set(float64(keysignTime))
		m.keysignCounter.WithLabelValues("success").Inc()
	} else {
		m.keysignCounter.WithLabelValues("failure").Inc()
	}
}

func (m Metric) KeygenJoinParty(joinpartyTime time.Duration, success bool) {
	if success {
		m.joinPartyTime.WithLabelValues("keygen").Set(float64(joinpartyTime))
		m.joinPartyCounter.WithLabelValues("keygen", "success").Inc()
	} else {
		m.joinPartyCounter.WithLabelValues("keygen", "failure").Inc()
	}
}

func (m *Metric) KeysignJoinParty(joinpartyTime time.Duration, success bool) {
	if success {
		m.joinPartyTime.WithLabelValues("keysign").Set(float64(joinpartyTime))
		m.joinPartyCounter.WithLabelValues("keysign", "success").Inc()
	} else {
		m.joinPartyCounter.WithLabelValues("keysign", "failure").Inc()
	}
}

func (m *Metric) Enable() {
	prometheus.MustRegister(m.keygenCounter)
	prometheus.MustRegister(m.keysignCounter)
	prometheus.MustRegister(m.joinPartyCounter)
	prometheus.MustRegister(m.keyGenTime)
	prometheus.MustRegister(m.keySignTime)
	prometheus.MustRegister(m.joinPartyTime)
	prometheus.MustRegister(m.keysignJoinCounter)
	prometheus.MustRegister(m.signatureFirst)
}

func NewMetric() *Metric {
	metrics := Metric{
		keygenCounter: prometheus.NewCounterVec(

			prometheus.CounterOpts{
				Namespace: "Tss",
				Subsystem: "Tss",
				Name:      "keygen",
				Help:      "Tss keygen success and failure counter",
			},
			[]string{"status"},
		),

		keysignCounter: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "Tss",
				Subsystem: "Tss",
				Name:      "keysign",
				Help:      "Tss keysign success and failure counter",
			},
			[]string{"status"},
		),

		joinPartyCounter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "Tss",
			Subsystem: "Tss",
			Name:      "join_party",
			Help:      "Tss keygen join party success and failure counter",
		}, []string{
			"type", "result",
		}),

		keyGenTime: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "Tss",
				Subsystem: "Tss",
				Name:      "keygen_time",
				Help:      "the time spend for the latest keygen",
			},
		),

		keySignTime: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "Tss",
				Subsystem: "Tss",
				Name:      "keysign_time",
				Help:      "the time spend for the latest keysign",
			},
		),

		joinPartyTime: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "Tss",
				Subsystem: "Tss",
				Name:      "joinparty_time",
				Help:      "the time spend for the latest keysign/keygen join party",
			}, []string{"type"},
		),

		keysignJoinCounter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "Tss",
			Subsystem: "Tss",
			Name:      "keysign_join",
			Help:      keysignJoinHelp,
		}, []string{"outcome"}),

		signatureFirst: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "Tss",
			Subsystem: "Tss",
			Name:      "keysign_signature_first",
			Help:      "Keysign joins of this node that ended because the party's signature arrived first (member side; the leader may also count the member)",
		}),

		logger: log.With().Str("module", "tssMonitor").Logger(),
	}
	return &metrics
}
