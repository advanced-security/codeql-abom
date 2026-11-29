// Package work runs ABOM's post-processing across many repositories.
//
// mrva-system and mrvahepc cover listing databases, fetching them, running queries and
// returning results. What remains is ABOM's own work: decoding BQRS and SARIF, classifying
// references, and aggregating them into the graph. That still needs a pool, because it has to
// run over tens of thousands of repositories without processing them as one batch.
package work

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// ErrSkip marks a job that had nothing to do, such as a repository with no CodeQL database or
// one the ingest ledger has already recorded as complete. Skips are an expected outcome at
// organization scale and are counted separately from failures.
var ErrSkip = errors.New("skip")

// Job identifies one repository to process.
type Job struct {
	Repository string
	// Claim tells apart two jobs for one repository claimed at different times in one run.
	Claim int
}

// Prepared is the output of the parallel phase, ready for serialized persistence.
type Prepared struct {
	Job Job
	// ResultPath is the decoded query output awaiting ingestion.
	ResultPath string
	// ResultQueryID identifies the query that produced ResultPath. A suite decides which query
	// that is, so it cannot come from a flag.
	ResultQueryID string
	// Extra carries any further decoded results the parallel phase produced, keyed by the query
	// that produced each. A suite grows over time, so the number of results per repository is
	// not fixed and cannot be a field per query.
	Extra map[string]string
	// SarifPath is the findings lane's output. It is a field of its own rather than an Extra
	// entry because SARIF is read by a different ingester than everything in Extra.
	SarifPath string
	// Kept is where SarifPath's document, and the attestation that signed it, are kept in the object
	// store, recorded with the findings run.
	Kept []store.KeptObject
	// TakenSarifPath is code scanning's document holding only the findings lane rules its analysis of
	// the commit answered, and TakenFrom that analysis; both are empty where ABOM evaluated every rule.
	TakenSarifPath string
	TakenFrom      string
	// Commit is the database revision the result came from, for ledger bookkeeping.
	Commit string
	// AnalyzedRef is the reference that revision was checked out at, alongside Commit for the
	// same reason: a finding whose provenance stops at a commit cannot name its branch.
	AnalyzedRef string
	// AlreadyRecorded means the ledger has this exact work on record and nothing was run. It
	// travels as a result rather than as ErrSkip because the job still has to be settled, and
	// only Consume may write.
	AlreadyRecorded bool
	// DatabasePath is where the CodeQL database was retained, empty when none was kept. It
	// travels rather than being recorded on the spot because only Consume may write, and it is
	// set after the directory was promoted so a row never names an unfinished build.
	DatabasePath string
	// DatabaseBytes is what that database occupies, measured when it was promoted.
	DatabaseBytes int64
	// DatabaseReused means the database was already on disk and nothing extracted it again.
	// Recorded apart from the size, which is only measured by the build that produced it.
	DatabaseReused bool
}

// Event kinds reported through Pool.OnEvent.
const (
	EventDone    = "done"
	EventSkipped = "skipped"
	EventFailed  = "failed"
)

// Event reports the outcome of one job.
type Event struct {
	Kind string
	Job  Job
	Rows int
	Err  error
}

// Stats summarizes a run.
type Stats struct {
	Processed int
	Skipped   int
	Failed    int
	Rows      int
}

// Pool runs Prepare concurrently and Consume serially.
//
// The split is deliberate: the expensive work (network, CodeQL evaluation, decoding)
// parallelises freely, while persistence goes through a single goroutine because the SQLite
// store admits exactly one writer.
type Pool struct {
	// Name labels what the pool measures, such as "analysis". Empty is "work".
	Name string

	// Concurrency bounds simultaneous Prepare calls. Zero means serial.
	Concurrency int

	// Prepare does the parallelizable work. Returning an error wrapping ErrSkip records a
	// skip rather than a failure.
	Prepare func(context.Context, Job) (Prepared, error)

	// Consume persists one prepared result and reports how many rows it contributed. It is
	// never called concurrently.
	Consume func(context.Context, Prepared) (int, error)

	// OnEvent, when set, is called from the serialized phase, so implementations need no
	// locking of their own.
	OnEvent func(Event)

	// Capacity is the pool each Prepare spends its worker-seconds from. Nil spends without limit.
	Capacity *TokenPool
	now      func() time.Time
}

type poolOutcome struct {
	prepared Prepared
	job      Job
	err      error
	// ready is when the work finished and the result began waiting for the consumer.
	ready time.Time
	// timeline keeps the job's stages for the trace of what it settles.
	timeline *telemetry.Timeline
}

var (
	poolSlots = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{
		Name: "abom_pool_slots", Help: "Jobs a pool works on at once, as last run.",
	}, []string{"pool"})
	poolBusy = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{
		Name: "abom_pool_busy",
		Help: "Slots working on a job or holding its result for the consumer, which persists one at a time.",
	}, []string{"pool"})
	poolPrepare = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_pool_prepare_seconds", Help: "Time a job's parallel work took, waits for capacity included.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
	poolConsumeWait = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name:    "abom_pool_consume_wait_seconds",
		Help:    "Time a finished job's result waited for the single consumer to take it.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
	poolConsume = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{
		Name: "abom_pool_consume_seconds", Help: "Time the single consumer took to persist one result.",
		Buckets: telemetry.StageBuckets,
	}, []string{"pool"})
)

func (p *Pool) name() string { return cmp.Or(p.Name, "work") }

func (p *Pool) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Run processes every job, returning aggregate statistics.
//
// A failing job is recorded and the run continues; only cancellation stops the pool, so one
// unreachable repository cannot abandon the rest of the organization.
func (p *Pool) Run(ctx context.Context, jobs []Job) (Stats, error) {
	if err := p.validate(); err != nil {
		return Stats{}, err
	}
	if len(jobs) == 0 {
		return Stats{}, nil
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fed := make(chan Job)
	go func() {
		defer close(fed)
		for _, job := range jobs {
			select {
			case fed <- job:
			case <-ctx.Done():
				return
			}
		}
	}()
	return p.collect(ctx, cancel, p.start(ctx, fed, p.concurrency()))
}

// RunFed is Run over jobs sent as they are known, until the sender closes jobs: a worker takes the
// next one the moment it is free, so the sender can claim work as slots free rather than all at once.
func (p *Pool) RunFed(ctx context.Context, jobs <-chan Job) (Stats, error) {
	if err := p.validate(); err != nil {
		return Stats{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return p.collect(ctx, cancel, p.start(ctx, jobs, p.concurrency()))
}

func (p *Pool) validate() error {
	if p.Prepare == nil {
		return errors.New("work: Pool.Prepare is required")
	}
	if p.Consume == nil {
		return errors.New("work: Pool.Consume is required")
	}
	return nil
}

func (p *Pool) concurrency() int {
	if p.Concurrency < 1 {
		return 1
	}
	return p.Concurrency
}

func (p *Pool) start(ctx context.Context, jobCh <-chan Job, concurrency int) <-chan poolOutcome {
	outCh := make(chan poolOutcome, concurrency)
	poolSlots.WithLabelValues(p.name()).Set(float64(concurrency))
	busy := poolBusy.WithLabelValues(p.name())

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				var job Job
				select {
				case next, ok := <-jobCh:
					if !ok {
						return
					}
					job = next
				case <-ctx.Done():
					return
				}
				busy.Inc()
				timeline := &telemetry.Timeline{}
				prepared, err := p.prepare(telemetry.WithTimeline(ctx, timeline), job)
				select {
				case outCh <- poolOutcome{prepared: prepared, job: job, err: err, ready: p.clock(), timeline: timeline}:
					busy.Dec()
				case <-ctx.Done():
					busy.Dec()
					return
				}
			}
		}()
	}

	go func() {
		wg.Wait()
		close(outCh)
	}()
	return outCh
}

// prepare runs one job, spending the worker-seconds it held from the capacity pool.
func (p *Pool) prepare(ctx context.Context, job Job) (Prepared, error) {
	asked := p.clock()
	defer func() { poolPrepare.WithLabelValues(p.name()).Observe(p.clock().Sub(asked).Seconds()) }()
	if err := p.Capacity.Wait(ctx); err != nil {
		return Prepared{}, err
	}
	start := p.clock()
	prepared, err := p.Prepare(ctx, job)
	p.Capacity.Spend(1, int(p.clock().Sub(start).Round(time.Second)/time.Second))
	return prepared, err
}

func (p *Pool) collect(
	ctx context.Context, cancel context.CancelFunc, outCh <-chan poolOutcome,
) (Stats, error) {
	var stats Stats
	for out := range outCh {
		p.record(ctx, &stats, out)

		if err := ctx.Err(); err != nil {
			cancel()
			// Drain so producers observing cancellation can exit without blocking on send.
			for range outCh {
			}
			return stats, fmt.Errorf("work: run canceled: %w", err)
		}
	}

	return stats, nil
}

func (p *Pool) record(ctx context.Context, stats *Stats, out poolOutcome) {
	switch {
	case out.err != nil && errors.Is(out.err, ErrSkip):
		stats.Skipped++
		p.emit(Event{Kind: EventSkipped, Job: out.job, Err: out.err})

	case out.err != nil:
		stats.Failed++
		p.emit(Event{Kind: EventFailed, Job: out.job, Err: out.err})

	default:
		taken := p.clock()
		poolConsumeWait.WithLabelValues(p.name()).Observe(taken.Sub(out.ready).Seconds())
		telemetry.Stage(telemetry.WithTimeline(ctx, out.timeline), p.name(), telemetry.StageConsumeWait, out.ready, taken)
		out.timeline.Open(p.name(), telemetry.StageConsume, taken)
		rows, err := p.Consume(ctx, out.prepared)
		poolConsume.WithLabelValues(p.name()).Observe(p.clock().Sub(taken).Seconds())
		if err != nil {
			stats.Failed++
			p.emit(Event{Kind: EventFailed, Job: out.job, Err: err})
			return
		}
		stats.Processed++
		stats.Rows += rows
		p.emit(Event{Kind: EventDone, Job: out.job, Rows: rows})
	}
}

func (p *Pool) emit(e Event) {
	if p.OnEvent != nil {
		p.OnEvent(e)
	}
}
