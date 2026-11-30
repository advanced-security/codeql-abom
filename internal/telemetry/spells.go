package telemetry

import (
	"cmp"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// A spell is one queue row's wait for analysis: from the change that made it wait, or the work asked
// for again, to the settle that ended it. Claims, retries and releases happen inside a spell.

// Unrecorded is the cause of a spell begun before the queue recorded what began spells.
const Unrecorded = "unrecorded"

// Withdrawn ends a spell whose row left the queue unanalyzed, because nothing owned reaches it now.
const Withdrawn = "withdrawn"

var (
	changesArrived = promauto.With(Registry).NewCounterVec(prometheus.CounterOpts{
		Name: "abom_changes_arrived_total",
		Help: "Spells of pending work begun, by what began them: a change observed, or work asked for again.",
	}, []string{"via"})
	changesSettled = promauto.With(Registry).NewCounterVec(prometheus.CounterOpts{
		Name: "abom_changes_settled_total",
		Help: "Spells of pending work ended, by tier, what began them and what ended them.",
	}, []string{"tier", "via", "outcome"})
	changeLag = promauto.With(Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name:    "abom_change_lag_seconds",
		Help:    "Time from ABOM observing a change, or work being asked for again, to its row settling; a spell whose start was never recorded is not observed.",
		Buckets: LagBuckets,
	}, []string{"tier", "via", "outcome"})
)

// Spell is one row's wait for analysis, as it ended.
type Spell struct {
	// Subject is the row, its node@ref, which a trace of its job was followed under; Repository
	// and Ref are what a trace says it was.
	Subject, Repository, Ref string
	Tier                     string
	// Via is what began the spell; empty when it began before that was recorded.
	Via string
	// Since is when the spell began, zero when that was never recorded; Claimed is when it was last
	// claimed, zero when never; Settled is when it ended.
	Since, Claimed, Settled time.Time
	Outcome                 string
	// Attempts are those that failed in the spell, which retried it.
	Attempts int
}

// Began counts n spells begun by one cause.
func Began(via string, n int) {
	if n > 0 {
		changesArrived.WithLabelValues(via).Add(float64(n))
	}
}

// Settled counts a spell that ended and observes how long it ran, when its start is known. A spell
// withdrawn ran to no analysis, so how long it ran is no lag.
func Settled(s Spell) {
	via := cmp.Or(s.Via, Unrecorded)
	changesSettled.WithLabelValues(s.Tier, via, s.Outcome).Inc()
	if s.Since.IsZero() || s.Outcome == Withdrawn || s.Settled.Before(s.Since) {
		followed(s.Subject)
		return
	}
	lag := changeLag.WithLabelValues(s.Tier, via, s.Outcome)
	seconds := s.Settled.Sub(s.Since).Seconds()
	if id, kept := traceSpell(s); kept {
		lag.(prometheus.ExemplarObserver).ObserveWithExemplar(seconds, prometheus.Labels{"trace_id": id})
		return
	}
	lag.Observe(seconds)
}
