package execution

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Cost is what one attempt spent, as the worker that ran it measured it. A result carrying none was
// not measured, which is not an attempt that cost nothing.
type Cost struct {
	WallSeconds float64 `json:"wallSeconds"`
	// CPUSeconds and PeakRSSBytes are of everything in the worker's container: git, CodeQL and itself.
	CPUSeconds   float64 `json:"cpuSeconds"`
	PeakRSSBytes int64   `json:"peakRssBytes"`
}

// peakBuckets are fine where a pool's memory is sized and coarse past what any worker is given.
var peakBuckets = []float64{128 << 20, 256 << 20, 512 << 20, 768 << 20, 1 << 30, 1536 << 20, 2 << 30,
	3 << 30, 4 << 30, 6 << 30, 8 << 30, 12 << 30, 16 << 30}

var (
	attemptsVerified = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: "abom_attempts_total",
		Help: "Attempts whose result verified, by pool and whether the worker measured them.",
	}, []string{"pool", "measured"})
	attemptWall = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_attempt_wall_seconds", Help: "Time a measured attempt took inside its worker.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
	attemptCPU = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_attempt_cpu_seconds", Help: "CPU everything in a measured attempt's worker container used.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
	attemptTurnaround = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name:    "abom_attempt_turnaround_seconds",
		Help:    "Time from launching an attempt to its result verifying: its wall time and every wait for a node, an image and a pod.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
	attemptPeak = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_attempt_peak_rss_bytes", Help: "The most memory a measured attempt's worker container held at once.",
		Buckets: peakBuckets,
	}, []string{"pool"})
	attemptPeakMax = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{
		Name: "abom_attempt_peak_rss_bytes_max",
		Help: "The most memory any measured attempt's worker container held since this coordinator started; absent until one is measured.",
	}, []string{"pool"})
)

// peaks guards the largest peak each pool has reported, which the gauge only ever raises.
var peaks struct {
	sync.Mutex
	most map[string]int64
}

// Costs keeps what every pool's attempts cost, on the process's registry. A nil Costs keeps nothing.
type Costs struct {
	// Log receives a line for each attempt that verified; nil writes none.
	Log io.Writer

	mu       sync.Mutex
	launched map[string]time.Time
}

func (c *Costs) launch(attempt string, at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.launched == nil {
		c.launched = map[string]time.Time{}
	}
	c.launched[attempt] = at
}

// settle keeps what attempt cost, once its result verified.
func (c *Costs) settle(pool, attempt string, cost *Cost, at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	started, launched := c.launched[attempt]
	delete(c.launched, attempt)
	c.mu.Unlock()

	attemptsVerified.WithLabelValues(pool, strconv.FormatBool(cost != nil)).Inc()
	line := fmt.Sprintf("attempt %s (%s)", attempt, pool)
	if launched {
		turnaround := at.Sub(started).Seconds()
		attemptTurnaround.WithLabelValues(pool).Observe(turnaround)
		line += fmt.Sprintf(": turnaround %.1fs", turnaround)
	}
	if cost == nil {
		line += ", not measured"
	} else {
		attemptWall.WithLabelValues(pool).Observe(cost.WallSeconds)
		attemptCPU.WithLabelValues(pool).Observe(cost.CPUSeconds)
		attemptPeak.WithLabelValues(pool).Observe(float64(cost.PeakRSSBytes))
		peaks.Lock()
		if peaks.most == nil {
			peaks.most = map[string]int64{}
		}
		if most, ok := peaks.most[pool]; !ok || cost.PeakRSSBytes > most {
			peaks.most[pool] = cost.PeakRSSBytes
			attemptPeakMax.WithLabelValues(pool).Set(float64(cost.PeakRSSBytes))
		}
		peaks.Unlock()
		line += fmt.Sprintf(", wall %.1fs, cpu %.1fs, peak %d MiB", cost.WallSeconds, cost.CPUSeconds, cost.PeakRSSBytes>>20)
	}
	if c.Log != nil {
		fmt.Fprintf(c.Log, "%s execution: %s\n", at.UTC().Format(time.RFC3339), line)
	}
}

// forget drops an attempt whose result never verified.
func (c *Costs) forget(attempt string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.launched, attempt)
}

// cgroupPeak reads the most memory a cgroup v2 group has held, from its memory.peak.
func cgroupPeak(path string) (int64, bool) {
	body, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(body)), 10, 64)
	return n, err == nil && n >= 0
}
