// Package telemetry is what this process measures about itself: the one registry every package's
// instruments are kept on, and the buckets they share.
//
// No label may name a repository, a reference, an owner or an attempt. The series count has to stay
// flat from a hundred repositories to a hundred thousand, so which change was slow is a question for
// the queue's ledger and a trace, never for a label.
package telemetry

import (
	"net/http"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Registry holds every instrument this process keeps. Its own rather than the library's default, so
// nothing a dependency registers is served as ABOM's.
var Registry = prometheus.NewRegistry()

func init() {
	Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
}

// Handler serves the registry and whatever else is named beside it. OpenMetrics is offered because
// only it carries exemplars, which is how a slow bucket leads to the trace of a change in it.
func Handler(more ...prometheus.Gatherer) http.Handler {
	return promhttp.HandlerFor(append(prometheus.Gatherers{Registry}, more...), promhttp.HandlerOpts{
		EnableOpenMetrics: true,
		// A family that fails to gather is left out and the rest are served, so one broken
		// collector cannot silence every alert at once.
		ErrorHandling: promhttp.ContinueOnError,
	})
}

// seconds are bucket bounds from a second to an hour, none past half again the last, since a quantile is
// interpolated within the bucket it falls in.
var seconds = []float64{1, 1.5, 2, 3, 4, 6, 8, 10, 15, 20, 30, 45, 60, 90, 120, 180, 240, 300, 420, 600,
	900, 1200, 1800, 2700, 3600}

// LagBuckets span a change settled within a second to one that waited a week.
var LagBuckets = append(slices.Clone(seconds), 5400, 7200, 10800, 14400, 21600, 28800, 43200, 86400, 172800,
	345600, 604800)

// StageBuckets span a stage of microseconds to one of hours. They begin below a millisecond, since a
// quantile is interpolated within its bucket and a wide first one reads a wait of nothing as most of it.
var StageBuckets = append(append([]float64{0.0001, 0.0005, 0.001, 0.005, 0.025, 0.1, 0.25, 0.5}, seconds...), 7200)
