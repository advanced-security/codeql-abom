package simgithub

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// freshnessBuckets are ABOM's own lag's, so a quantile of the two is read off the same bounds.
var freshnessBuckets = telemetry.LagBuckets

// freshness is how far ABOM's analysis stands behind the commits delivered during the run, as last
// read: each repository changed is fresh, stale or not analyzed, and each change it has caught up
// with is timed from landing to the reading that found it analyzed.
type freshness struct {
	read                     bool
	fresh, stale, unanalyzed int
	ages                     []float64
	caughtUp                 map[string]int
	buckets                  []int64
	count                    int64
	sum                      float64
}

// Freshness is one reading of how far ABOM's analysis stands behind the commits delivered during the
// run, in seconds.
type Freshness struct {
	Changed        int     `json:"changed"`
	Fresh          int     `json:"fresh"`
	Stale          int     `json:"stale"`
	Unanalyzed     int     `json:"unanalyzed"`
	StalenessP50   float64 `json:"stalenessP50"`
	StalenessP95   float64 `json:"stalenessP95"`
	StalenessMax   float64 `json:"stalenessMax"`
	CaughtUp       int64   `json:"caughtUp"`
	CaughtUpLagSum float64 `json:"caughtUpLagSum"`
}

// readFreshness takes ABOM's analyzed commit of each repository's default branch, as the harness read
// it from ABOM, and answers where it stands against what landed.
func (s *Server) readFreshness(w http.ResponseWriter, r *http.Request) {
	var read struct {
		Analyzed map[string]string `json:"analyzed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&read); err != nil {
		answer(w, http.StatusBadRequest, "post {\"analyzed\": {\"owner/repo\": \"commit\"}}")
		return
	}
	analyzed := map[string]string{}
	for repo, sha := range read.Analyzed {
		analyzed[strings.ToLower(repo)] = strings.ToLower(sha)
	}
	now := s.wall()
	s.mu.Lock()
	f := &s.fresh
	if f.caughtUp == nil {
		f.caughtUp, f.buckets = map[string]int{}, make([]int64, len(freshnessBuckets))
	}
	f.read, f.fresh, f.stale, f.unanalyzed, f.ages = true, 0, 0, 0, nil
	for repo, landed := range s.landed {
		sha, ok := analyzed[repo]
		if !ok || sha == "" {
			f.unanalyzed++
			continue
		}
		at := slices.IndexFunc(landed, func(l landing) bool { return l.sha == sha })
		// Every change up to the one analyzed is caught up, timed once, at the first reading to see it.
		for k := f.caughtUp[repo]; k <= at; k++ {
			lag := now.Sub(landed[k].at).Seconds()
			f.count++
			f.sum += lag
			for b, le := range freshnessBuckets {
				if lag <= le {
					f.buckets[b]++
				}
			}
		}
		f.caughtUp[repo] = max(f.caughtUp[repo], at+1)
		if at == len(landed)-1 {
			f.fresh++
			continue
		}
		f.stale++
		f.ages = append(f.ages, now.Sub(landed[at+1].at).Seconds())
	}
	sort.Float64s(f.ages)
	out := Freshness{Changed: len(s.landed), Fresh: f.fresh, Stale: f.stale, Unanalyzed: f.unanalyzed,
		StalenessP50: quantile(f.ages, 0.5), StalenessP95: quantile(f.ages, 0.95), StalenessMax: quantile(f.ages, 1),
		CaughtUp: f.count, CaughtUpLagSum: f.sum}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// quantile is the q-th of sorted values, or 0 when there are none.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, int(float64(len(sorted))*q))]
}

// changeMetrics are the simulator's own families about what it delivered and how far behind it ABOM
// stands, in Prometheus' text format; the caller holds s.mu.
func (s *Server) changeMetrics(b *strings.Builder) {
	segments := s.schedule()
	fmt.Fprintf(b, "# TYPE abom_sim_clock_acceleration gauge\nabom_sim_clock_acceleration %g\n", segments[len(segments)-1].Accel)
	fmt.Fprintf(b, "# TYPE abom_sim_now_timestamp_seconds gauge\nabom_sim_now_timestamp_seconds %d\n", s.Now().Unix())
	fmt.Fprintf(b, "# TYPE abom_sim_commits_total counter\n")
	for _, kind := range slices.Sorted(maps.Keys(s.commits)) {
		fmt.Fprintf(b, "abom_sim_commits_total{kind=%q} %d\n", kind, s.commits[kind])
	}
	s.relay.mu.Lock()
	fmt.Fprintf(b, "# TYPE abom_sim_events_total counter\n")
	for _, k := range slices.SortedFunc(maps.Keys(s.relay.outcomes), func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
	}) {
		fmt.Fprintf(b, "abom_sim_events_total{event=%q,outcome=%q} %d\n", k[0], k[1], s.relay.outcomes[k])
	}
	fmt.Fprintf(b, "# TYPE abom_sim_events_delayed_total counter\n")
	for _, event := range slices.Sorted(maps.Keys(s.relay.delayed)) {
		fmt.Fprintf(b, "abom_sim_events_delayed_total{event=%q} %d\n", event, s.relay.delayed[event])
	}
	fmt.Fprintf(b, "# TYPE abom_sim_relay_readers gauge\nabom_sim_relay_readers %d\n", len(s.relay.readers))
	s.relay.mu.Unlock()
	f := s.fresh
	if !f.read {
		return
	}
	fmt.Fprintf(b, "# TYPE abom_sim_changed_repositories gauge\n")
	fmt.Fprintf(b, "abom_sim_changed_repositories{state=\"fresh\"} %d\n", f.fresh)
	fmt.Fprintf(b, "abom_sim_changed_repositories{state=\"stale\"} %d\n", f.stale)
	fmt.Fprintf(b, "abom_sim_changed_repositories{state=\"unanalyzed\"} %d\n", f.unanalyzed)
	fmt.Fprintf(b, "# TYPE abom_sim_staleness_seconds gauge\n")
	for _, q := range []float64{0.5, 0.95, 1} {
		fmt.Fprintf(b, "abom_sim_staleness_seconds{quantile=\"%g\"} %g\n", q, quantile(f.ages, q))
	}
	fmt.Fprintf(b, "# TYPE abom_sim_change_lag_seconds histogram\n")
	for i, le := range freshnessBuckets {
		fmt.Fprintf(b, "abom_sim_change_lag_seconds_bucket{le=\"%g\"} %d\n", le, f.buckets[i])
	}
	fmt.Fprintf(b, "abom_sim_change_lag_seconds_bucket{le=\"+Inf\"} %d\n", f.count)
	fmt.Fprintf(b, "abom_sim_change_lag_seconds_sum %g\nabom_sim_change_lag_seconds_count %d\n", f.sum, f.count)
}
