package telemetry

import (
	"context"
	"slices"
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

// StageTime is one stage a job went through: where it ran, which stage, and when.
type StageTime struct {
	Pool, Stage string
	Start, End  time.Time
}

// Timeline keeps the stages of one job in the order they ended, for whoever reports the job as a
// whole: a worker signing where its time went, or the trace of the change the job settles.
type Timeline struct {
	mu     sync.Mutex
	stages []StageTime
	// open is a stage begun and not yet ended, ended by whatever reports the job, such as the
	// consuming a change settles part way through.
	open *StageTime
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
