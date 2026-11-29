package work

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func jobs(n int) []Job {
	out := make([]Job, n)
	for i := range out {
		out[i] = Job{Repository: fmt.Sprintf("octo-org/repo-%d", i)}
	}
	return out
}

func prepareJob(_ context.Context, j Job) (Prepared, error) { return Prepared{Job: j}, nil }

// peak counts callers inside a section and the most that were ever inside at once.
type peak struct{ inside, most atomic.Int32 }

func (p *peak) enter() int32 {
	n := p.inside.Add(1)
	for old := p.most.Load(); n > old && !p.most.CompareAndSwap(old, n); old = p.most.Load() {
	}
	return n
}

func (p *peak) leave() { p.inside.Add(-1) }

func TestRunSettlesEveryJobOnceAsDoneSkippedOrFailed(t *testing.T) {
	const skipped, prepareFails, consumeFails = "octo-org/repo-1", "octo-org/repo-3", "octo-org/repo-0"
	tests := []struct {
		name        string
		concurrency int
		jobs        int
		skip, fail  string
		consumeFail string
		want        Stats
	}{
		{name: "all done", concurrency: 4, jobs: 50, want: Stats{Processed: 50, Rows: 50}},
		{name: "a failure does not abort the run", concurrency: 4, jobs: 10, fail: prepareFails,
			want: Stats{Processed: 9, Failed: 1, Rows: 9}},
		{name: "a skip is counted, not failed", concurrency: 4, jobs: 5, skip: skipped,
			want: Stats{Processed: 4, Skipped: 1, Rows: 4}},
		{name: "a consume failure is recorded", concurrency: 2, jobs: 3, consumeFail: consumeFails,
			want: Stats{Processed: 2, Failed: 1, Rows: 2}},
		{name: "zero concurrency is serial", jobs: 3, want: Stats{Processed: 3, Rows: 3}},
		{name: "no jobs is not an error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			consumed := map[string]int{}
			kinds := map[string]string{}
			p := &Pool{
				Concurrency: tt.concurrency,
				Prepare: func(ctx context.Context, j Job) (Prepared, error) {
					switch j.Repository {
					case tt.skip:
						return Prepared{}, fmt.Errorf("no database: %w", ErrSkip)
					case tt.fail:
						return Prepared{}, errors.New("boom")
					}
					return prepareJob(ctx, j)
				},
				// Consume and OnEvent run serialized, so neither map needs a lock.
				Consume: func(_ context.Context, pr Prepared) (int, error) {
					consumed[pr.Job.Repository]++
					if pr.Job.Repository == tt.consumeFail {
						return 0, errors.New("write failed")
					}
					return 1, nil
				},
				OnEvent: func(e Event) { kinds[e.Job.Repository] = e.Kind },
			}

			stats, err := p.Run(context.Background(), jobs(tt.jobs))

			if err != nil || stats != tt.want {
				t.Errorf("Run = %+v, %v; want %+v", stats, err, tt.want)
			}
			for repo, n := range consumed {
				if n != 1 {
					t.Errorf("%s consumed %d times, want 1", repo, n)
				}
			}
			for repo, want := range map[string]string{tt.skip: EventSkipped, tt.fail: EventFailed, tt.consumeFail: EventFailed} {
				if repo != "" && kinds[repo] != want {
					t.Errorf("%s reported %q, want %q", repo, kinds[repo], want)
				}
			}
		})
	}
}

// The store is a single writer, so Consume must never run concurrently; everything expensive
// belongs in Prepare instead.
func TestConsumeIsNeverConcurrent(t *testing.T) {
	const concurrency = 8
	var prepared atomic.Int32
	var inConsume peak
	// While the first job is consumed every worker can still prepare one, and would consume it if
	// consuming were not serial.
	everyWorkerPrepared := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	p := &Pool{
		Concurrency: concurrency,
		Prepare: func(ctx context.Context, j Job) (Prepared, error) {
			if prepared.Add(1) == concurrency+1 {
				close(everyWorkerPrepared)
			}
			return prepareJob(ctx, j)
		},
		Consume: func(context.Context, Prepared) (int, error) {
			n := inConsume.enter()
			defer inConsume.leave()
			if n == 1 {
				select {
				case <-everyWorkerPrepared:
				case <-ctx.Done():
				}
			}
			return 0, nil
		},
	}

	if _, err := p.Run(ctx, jobs(40)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("the workers never each prepared a job while the first was consumed")
	}
	if got := inConsume.most.Load(); got != 1 {
		t.Errorf("Consume ran with %d concurrent callers, want 1", got)
	}
}

// 20,000 repositories must never be processed as one batch.
func TestPrepareConcurrencyIsBounded(t *testing.T) {
	const limit, total = 4, 60
	var started atomic.Int32
	var inPrepare peak
	// Each job holds its slot until the job limit-1 after it has started, which keeps the pool as
	// full as its limit allows without ever needing a slot beyond it.
	begun := make([]chan struct{}, total+1)
	for i := range begun {
		begun[i] = make(chan struct{})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	p := &Pool{
		Concurrency: limit,
		Prepare: func(ctx context.Context, j Job) (Prepared, error) {
			inPrepare.enter()
			defer inPrepare.leave()
			k := started.Add(1)
			close(begun[k])
			if k+limit-1 <= total {
				select {
				case <-begun[k+limit-1]:
				case <-ctx.Done():
				}
			}
			return prepareJob(ctx, j)
		},
		Consume: func(context.Context, Prepared) (int, error) { return 0, nil },
	}

	if _, err := p.Run(ctx, jobs(total)); err != nil && ctx.Err() == nil {
		t.Fatalf("Run: %v", err)
	}
	if got := inPrepare.most.Load(); got != limit {
		t.Errorf("peak concurrency %d, want exactly the limit %d", got, limit)
	}
}

func TestCancellationStopsTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var consumed int32

	p := &Pool{
		Concurrency: 2,
		Prepare: func(c context.Context, j Job) (Prepared, error) {
			return Prepared{Job: j}, c.Err()
		},
		Consume: func(context.Context, Prepared) (int, error) {
			if atomic.AddInt32(&consumed, 1) == 5 {
				cancel()
			}
			return 1, nil
		},
	}

	_, err := p.Run(ctx, jobs(1000))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if n := atomic.LoadInt32(&consumed); n > 200 {
		t.Errorf("consumed %d jobs after cancellation, expected an early stop", n)
	}
}

func TestMissingPrepareOrConsumeIsRejected(t *testing.T) {
	consume := func(context.Context, Prepared) (int, error) { return 0, nil }
	for name, p := range map[string]*Pool{"Prepare": {Consume: consume}, "Consume": {Prepare: prepareJob}} {
		if _, err := p.Run(context.Background(), jobs(1)); err == nil {
			t.Errorf("expected an error when %s is nil", name)
		}
	}
}
