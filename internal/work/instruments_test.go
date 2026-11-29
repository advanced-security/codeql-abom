package work

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

func series(t *testing.T, name string, labels ...string) (float64, float64) {
	s := telemetrytest.Read(t, name, labels...)
	return s.Value, s.Sum
}

// stepClock is shared by the pool's workers and its consumer.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *stepClock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

// Results are persisted one at a time, so a slot that finished its work can still be held waiting
// for the consumer. That wait is measured apart from the work and from the consuming, and as a stage
// of the job beside the others, because it is how the single writer shows up as the bottleneck while
// every slot looks busy.
func TestAPoolSaysHowLongEachResultWaitedForTheConsumer(t *testing.T) {
	const name = "test-consumer-wait"
	clock := &stepClock{now: time.Unix(1_000, 0)}
	both := make(chan struct{})
	var prepared sync.WaitGroup
	prepared.Add(2)
	busyDuringWork := 0.0
	p := &Pool{
		Name:        name,
		Concurrency: 2,
		now:         clock.Now,
		Prepare: func(_ context.Context, job Job) (Prepared, error) {
			prepared.Done()
			prepared.Wait()
			if job.Repository == "octo/a" {
				busyDuringWork, _ = series(t, "abom_pool_busy", "pool", name)
				close(both)
			} else {
				<-both
			}
			return Prepared{Job: job}, nil
		},
		Consume: func(context.Context, Prepared) (int, error) {
			// Both results are handed over, and so stamped ready, before the first is persisted.
			waittest.Until(t, "both results handed to the consumer", func() bool {
				busy, _ := series(t, "abom_pool_busy", "pool", name)
				return busy == 0
			})
			clock.Add(10 * time.Second)
			return 1, nil
		},
	}

	waited, waitedFor := series(t, "abom_pool_consume_wait_seconds", "pool", name)
	staged, stagedFor := series(t, "abom_stage_seconds", "pool", name, "stage", "consume wait")
	consumed, consumedIn := series(t, "abom_pool_consume_seconds", "pool", name)
	preparedJobs, _ := series(t, "abom_pool_prepare_seconds", "pool", name)

	if _, err := p.Run(context.Background(), []Job{{Repository: "octo/a"}, {Repository: "octo/b"}}); err != nil {
		t.Fatal(err)
	}

	if slots, _ := series(t, "abom_pool_slots", "pool", name); slots != 2 {
		t.Errorf("slots = %v, want the 2 the pool runs", slots)
	}
	if busyDuringWork != 2 {
		t.Errorf("busy slots while both jobs worked = %v, want 2", busyDuringWork)
	}
	if busy, _ := series(t, "abom_pool_busy", "pool", name); busy != 0 {
		t.Errorf("busy slots after the run = %v, want 0", busy)
	}
	if n, sum := series(t, "abom_pool_consume_wait_seconds", "pool", name); n-waited != 2 || sum-waitedFor != 10 {
		t.Errorf("results waited %v times for %vs in all, want 2 waits, the second for the first's 10s",
			n-waited, sum-waitedFor)
	}
	if n, sum := series(t, "abom_stage_seconds", "pool", name, "stage", "consume wait"); n-staged != 2 || sum-stagedFor != 10 {
		t.Errorf("the consume wait was timed as a stage %v times for %vs in all, want 2 for 10s", n-staged, sum-stagedFor)
	}
	if n, sum := series(t, "abom_pool_consume_seconds", "pool", name); n-consumed != 2 || sum-consumedIn != 20 {
		t.Errorf("consumed %v results in %vs, want 2 in 20s", n-consumed, sum-consumedIn)
	}
	if n, _ := series(t, "abom_pool_prepare_seconds", "pool", name); n-preparedJobs != 2 {
		t.Errorf("prepared %v jobs, want 2", n-preparedJobs)
	}
}

// A crawl held back by a pool's own rate, or by an allowance the provider reports spent, has slots
// that look idle while it waits. The wait is measured by pool and unit so it reads as waiting, and
// what the provider charged is counted beside it.
func TestWhatAPoolWaitsForAndSpendsIsMeasured(t *testing.T) {
	p, _ := clocked(PoolProbing, UnitGit)
	p.Configure(3600, 2)
	waits, waited := series(t, "abom_token_wait_seconds", "pool", PoolProbing, "unit", UnitGit)
	charged, _ := series(t, "abom_token_charged_total", "pool", PoolProbing, "unit", UnitGit)

	for range 3 {
		if err := p.Take(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	if n, sum := series(t, "abom_token_wait_seconds", "pool", PoolProbing, "unit", UnitGit); n-waits != 3 || sum-waited != 1 {
		t.Errorf("three takes waited %v times for %vs, want three waits holding only the third, for a second", n-waits, sum-waited)
	}
	if got, _ := series(t, "abom_token_charged_total", "pool", PoolProbing, "unit", UnitGit); got-charged != 3 {
		t.Errorf("charged %v, want the 3 units taken", got-charged)
	}
}

// What GitHub last reported left of an allowance is served per allowance, which every pool spending
// it shares; a reading nobody reported changes nothing, since an unknown budget is not one of zero.
func TestTheAllowanceAProviderReportsIsServedAndAnUnknownOneIsNot(t *testing.T) {
	pools := NewTokenPools()
	p := pools.Pool(PoolAdvisories, UnitREST)

	p.Observe(Reading{Known: true, Remaining: 4321, Limit: 5000, ResetAt: time.Now().Add(time.Hour)})
	p.Observe(Reading{Known: false})

	if got, _ := series(t, "abom_github_allowance_remaining", "resource", ResourceCore); got != 4321 {
		t.Errorf("the core allowance reads %v remaining, want the 4321 last reported", got)
	}
}
