package supervisor

import (
	"fmt"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Default aggregate policy settings. The rebuild costs corpus size, so between rebuilds each cycle
// derives reach from what changed, and the rebuild is the oracle that corrects an incremental mistake.
const (
	// DefaultAfterEdges is the materiality trigger: a rebuild that would change nothing is pure cost.
	DefaultAfterEdges = 500
	// DefaultMaxAge bounds drift through a quiet period, whatever materiality says.
	DefaultMaxAge = 24 * time.Hour
	// DefaultMinInterval stops a burst of productive cycles becoming back-to-back rebuilds.
	DefaultMinInterval = 5 * time.Minute
	// rebuildShare is the most of the store's time rebuilds may take: the next waits until the last's
	// duration is this share of the time since it began.
	rebuildShare = 0.1
)

// AggregatePolicy decides when reach is worth rebuilding wholesale.
type AggregatePolicy struct {
	AfterEdges  int
	MaxAge      time.Duration
	MinInterval time.Duration
}

// orDefault is v, or def where v is unset or negative.
func orDefault[T ~int | ~int64](v, def T) T {
	if v <= 0 {
		return def
	}
	return v
}

func (p AggregatePolicy) afterEdges() int { return orDefault(p.AfterEdges, DefaultAfterEdges) }

// spacing is how long after a rebuild that took `took` the next may begin.
func spacing(took time.Duration) time.Duration {
	return time.Duration(float64(took) * (1/rebuildShare - 1))
}

// due reports whether reach should be recomputed now, and why. The reason is returned rather than
// logged because it is shown to the operator, and different causes call for different next actions.
func (p AggregatePolicy) due(st store.ReachStaleness, drained bool, now time.Time) (bool, string) {
	if st.Never {
		return true, "reach has never been measured"
	}
	if st.Incomplete {
		return true, "reach was measured before this build counted what it shows"
	}

	age := now.Sub(st.At)
	if age < orDefault(p.MinInterval, DefaultMinInterval) || age < spacing(st.RebuildTook) {
		return false, ""
	}
	// An idle crawl drains every cycle: only a drain after something changed is worth a rebuild.
	if drained && st.Generations > 0 {
		cycles := "cycles"
		if st.Generations == 1 {
			cycles = "cycle"
		}
		return true, fmt.Sprintf("the queue drained after %d %s changed the graph", st.Generations, cycles)
	}
	if drained && st.NewEdges > 0 {
		return true, fmt.Sprintf("the queue drained with %d dependencies arrived since", st.NewEdges)
	}
	if age >= orDefault(p.MaxAge, DefaultMaxAge) {
		return true, fmt.Sprintf("reach was last measured %s ago", age.Round(time.Minute))
	}

	threshold := p.afterEdges()
	// A percent of a large corpus is the more honest bar, so take whichever asks for less.
	if onePercent := st.TotalEdges / 100; onePercent > 0 && onePercent < threshold {
		threshold = onePercent
	}
	if st.NewEdges >= threshold {
		return true, fmt.Sprintf("%d dependencies arrived since", st.NewEdges)
	}
	return false, ""
}
