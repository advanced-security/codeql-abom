package telemetry

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The stages a job's time is told by, as abom_stage_seconds labels them. A worker reports its own by
// these names, so renaming one stops a series.
const (
	StageClaim       = "claim"
	StageAdmit       = "admit"
	StageUnpack      = "unpack"
	StageCheckout    = "checkout"
	StageDatabase    = "database"
	StageEvaluate    = "evaluate"
	StageFindings    = "findings"
	StageUpload      = "upload"
	StageConsumeWait = "consume wait"
	StageConsume     = "consume"
)

var stageSeconds = promauto.With(Registry).NewHistogramVec(prometheus.HistogramOpts{
	Name:    "abom_stage_seconds",
	Help:    "Time one stage of a job took, by the pool it ran in and the stage.",
	Buckets: StageBuckets,
}, []string{"pool", "stage"})

var stageCPUSeconds = promauto.With(Registry).NewHistogramVec(prometheus.HistogramOpts{
	Name:    "abom_stage_cpu_seconds",
	Help:    "CPU one stage of a job spent, by the pool it ran in and the stage, where the job measured it.",
	Buckets: StageBuckets,
}, []string{"pool", "stage"})

// StageCPU records the CPU a stage of work in pool spent.
func StageCPU(pool, stage string, seconds float64) {
	stageCPUSeconds.WithLabelValues(pool, stage).Observe(seconds)
}

// StageTime is one stage a job went through: where it ran, which stage, and when.
type StageTime struct {
	Pool, Stage string
	Start, End  time.Time
	// CPU is the CPU the stage spent, where its timeline reads CPU; nil is unmeasured.
	CPU *float64
}

// CPUReader reads the CPU spent so far by what a timeline measures, in seconds, and whether it could.
type CPUReader func() (float64, bool)

// CgroupCPU reads the CPU a cgroup v2 group has spent from its cpu.stat. Inside a container the
// group is the container's own, so it counts every process in it, children not yet reaped among
// them, where a count of exited children would not.
func CgroupCPU(path string) CPUReader {
	return func() (float64, bool) {
		body, err := os.ReadFile(path)
		if err != nil {
			return 0, false
		}
		for line := range strings.SplitSeq(string(body), "\n") {
			if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if err != nil || n < 0 {
					return 0, false
				}
				return float64(n) / 1e6, true
			}
		}
		return 0, false
	}
}

// Timeline keeps the stages of one job in the order they ended, for whoever reports the job as a
// whole: a worker signing where its time went, or the trace of the change the job settles.
type Timeline struct {
	mu     sync.Mutex
	stages []StageTime
	// open is a stage begun and not yet ended, ended by whatever reports the job, such as the
	// consuming a change settles part way through.
	open *StageTime
	// cpu, when set, reads the CPU spent so far; spent is its reading when the last stage ended, and
	// measuring stops at the first reading that fails.
	cpu       CPUReader
	spent     float64
	measuring bool
}

// NewCPUTimeline is a timeline that also keeps each stage's CPU: what read counts between the end of
// the stage before, or the timeline's start, and the stage's end. Its stages must follow one another,
// as a worker's do, or two would count the same CPU.
func NewCPUTimeline(read CPUReader) *Timeline {
	tl := &Timeline{cpu: read}
	tl.spent, tl.measuring = read()
	return tl
}

// Open marks a stage begun at start that ends when the job is reported.
func (tl *Timeline) Open(pool, stage string, start time.Time) {
	if tl == nil {
		return
	}
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.open = &StageTime{Pool: pool, Stage: stage, Start: start}
}

func (tl *Timeline) opened() (StageTime, bool) {
	if tl == nil {
		return StageTime{}, false
	}
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if tl.open == nil {
		return StageTime{}, false
	}
	return *tl.open, true
}

// Stages are the stages kept so far.
func (tl *Timeline) Stages() []StageTime {
	if tl == nil {
		return nil
	}
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return slices.Clone(tl.stages)
}

func (tl *Timeline) add(s StageTime) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if tl.measuring {
		now, ok := tl.cpu()
		if tl.measuring = ok && now >= tl.spent; tl.measuring {
			spent := now - tl.spent
			s.CPU, tl.spent = &spent, now
		}
	}
	tl.stages = append(tl.stages, s)
}

type timelineKey struct{}

// WithTimeline carries tl, so every stage recorded under the context it answers is kept in it. The
// innermost timeline is the one kept in.
func WithTimeline(ctx context.Context, tl *Timeline) context.Context {
	return context.WithValue(ctx, timelineKey{}, tl)
}

// Stage records that a stage of work in pool ran from start to end: its histogram observes how long,
// and the timeline ctx carries, if any, keeps it. A stage that ended before it began measured
// nothing.
func Stage(ctx context.Context, pool, stage string, start, end time.Time) {
	if end.Before(start) || start.IsZero() {
		return
	}
	stageSeconds.WithLabelValues(pool, stage).Observe(end.Sub(start).Seconds())
	if tl, _ := ctx.Value(timelineKey{}).(*Timeline); tl != nil {
		tl.add(StageTime{Pool: pool, Stage: stage, Start: start, End: end})
	}
}

// Since records that a stage of work in pool ran from start until now.
func Since(ctx context.Context, pool, stage string, start time.Time) {
	Stage(ctx, pool, stage, start, time.Now())
}

// Laps times stages of one pool that follow one another, each from where the last ended, so they add
// up to the whole.
type Laps struct {
	ctx  context.Context
	pool string
	now  func() time.Time
	mark time.Time
}

// NewLaps times pool's stages under ctx from now, by the clock now reads; nil reads the system's.
func NewLaps(ctx context.Context, pool string, now func() time.Time) *Laps {
	if now == nil {
		now = time.Now
	}
	return &Laps{ctx: ctx, pool: pool, now: now, mark: now()}
}

// Lap records that stage ran from the last lap, or the start, until now. Nil laps time nothing.
func (l *Laps) Lap(stage string) {
	if l == nil {
		return
	}
	now := l.now()
	Stage(l.ctx, l.pool, stage, l.mark, now)
	l.mark = now
}
