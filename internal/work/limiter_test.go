package work

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeClock records what a limiter asked to sleep for, without any real waiting.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	slept  []time.Duration
	cancel error
	// overlap models concurrent waiters, whose sleeps share one stretch of wall clock instead of
	// accumulating, so no total depends on the order goroutines were scheduled in.
	overlap bool
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return c.cancel
	}
	c.slept = append(c.slept, d)
	if !c.overlap {
		c.now = c.now.Add(d)
	}
	return nil
}

func (c *fakeClock) waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.slept))
	copy(out, c.slept)
	return out
}

func paced(perHour int) (*Limiter, *fakeClock) {
	c := newClock()
	l := NewLimiter(perHour)
	l.now, l.sleep = c.Now, c.Sleep
	return l, c
}

// pacedConcurrently is paced with overlapping sleeps, for callers that wait at the same time.
func pacedConcurrently(perHour int) (*Limiter, *fakeClock) {
	l, c := paced(perHour)
	c.overlap = true
	return l, c
}

func TestLimiterSpacesRequestsEvenly(t *testing.T) {
	l, c := paced(3600) // one per second
	for i := 0; i < 4; i++ {
		if err := l.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	}

	if got := c.waits(); !slices.Equal(got, []time.Duration{time.Second, time.Second, time.Second}) {
		t.Errorf("waits = %v, want 1s for every request after the first", got)
	}
}

// Capping the rate is the point; adding workers must shorten queueing, not raise the rate.
func TestLimiterHoldsRateUnderConcurrency(t *testing.T) {
	l, c := pacedConcurrently(3600)
	start := c.Now()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Wait(context.Background()); err != nil {
				t.Errorf("Wait: %v", err)
			}
		}()
	}
	wg.Wait()

	// Eight requests reserve eight intervals however many goroutines asked: without reserving,
	// concurrent callers would share a slot and the rate would rise with the worker count.
	l.mu.Lock()
	reserved := l.next.Sub(start)
	l.mu.Unlock()
	if reserved != 8*time.Second {
		t.Errorf("eight requests reserved %v of schedule, want 8s: concurrency must shorten "+
			"queueing, not raise the rate", reserved)
	}

	// One caller issues at once and the other seven are an interval apart; sorted, as which goroutine
	// took which slot is not decided.
	waits := c.waits()
	slices.Sort(waits)
	want := []time.Duration{}
	for i := range 7 {
		want = append(want, time.Duration(i+1)*time.Second)
	}
	if !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v: exactly one request should not wait", waits, want)
	}
}

// Time already spent working counts against the interval, or a slow job would be charged twice.
func TestLimiterDoesNotWaitWhenTheIntervalHasPassed(t *testing.T) {
	l, c := paced(3600)
	if err := l.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	c.mu.Lock()
	c.now = c.now.Add(5 * time.Second)
	c.mu.Unlock()

	if err := l.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(c.waits()) != 0 {
		t.Errorf("waited %v despite the interval having elapsed", c.waits())
	}
}

func TestLimiterStopsOnCancellation(t *testing.T) {
	l, _ := paced(1) // one per hour, so the second request would wait a long time
	ctx, cancel := context.WithCancel(context.Background())

	if err := l.Wait(ctx); err != nil {
		t.Fatalf("first Wait: %v", err)
	}
	cancel()
	if err := l.Wait(ctx); err == nil {
		t.Error("Wait returned nil after cancellation")
	}
}

// The real sleep, not just the fake, has to abandon a wait when the run is interrupted.
func TestLimiterRealSleepStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(ctx, time.Hour); err == nil {
		t.Error("sleepContext returned nil for a canceled context")
	}
}
