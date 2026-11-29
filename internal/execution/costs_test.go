package execution

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// A pool's spend is scraped as Prometheus reads it, by pool, and a measurement nobody took is no
// series at all: a peak of zero for a pool that measured nothing would read as attempts using no memory.
func TestWhatThePoolsSpentIsKeptForAScraper(t *testing.T) {
	c := &Costs{}
	c.launch("a1", time.Unix(100, 0))
	c.settle("spend-measured", "a1", &Cost{WallSeconds: 30, CPUSeconds: 12.5, PeakRSSBytes: 3 << 30}, time.Unix(140, 0))
	c.settle("spend-unmeasured", "a2", nil, time.Unix(140, 0))

	if got := counted(t, attemptsVerified, "spend-measured", "true"); got != 1 {
		t.Errorf("measured attempts of the measured pool = %v, want 1", got)
	}
	if got := counted(t, attemptsVerified, "spend-unmeasured", "false"); got != 1 {
		t.Errorf("unmeasured attempts of the unmeasured pool = %v, want 1", got)
	}
	for _, want := range []struct {
		name string
		vec  *prometheus.HistogramVec
		sum  float64
	}{
		{"cpu", attemptCPU, 12.5}, {"wall", attemptWall, 30}, {"turnaround", attemptTurnaround, 40},
		{"peak", attemptPeak, 3 << 30},
	} {
		if n, sum := observed(t, want.vec, "spend-measured"); n != 1 || sum != want.sum {
			t.Errorf("%s of the measured pool: %d observed summing to %v, want 1 summing to %v", want.name, n, sum, want.sum)
		}
	}
	if got, ok := gathered(t, "abom_attempt_peak_rss_bytes_max", "pool", "spend-measured"); !ok || got != 3<<30 {
		t.Errorf("the measured pool's largest peak = %v (present %v), want 3 GiB", got, ok)
	}
	for _, never := range []string{"abom_attempt_peak_rss_bytes_max", "abom_attempt_wall_seconds", "abom_attempt_turnaround_seconds"} {
		if _, ok := gathered(t, never, "pool", "spend-unmeasured"); ok {
			t.Errorf("%s has a series for a pool that measured nothing and launched nothing this process saw", never)
		}
	}
}
