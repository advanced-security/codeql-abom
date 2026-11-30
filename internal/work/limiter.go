package work

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Limiter paces outbound requests across workers, evenly spaced, independently of worker count:
// concurrency should shorten queueing, not raise the rate a host sees over hours.
type Limiter struct {
	sleep func(context.Context, time.Duration) error
	now   func() time.Time

	waits  atomic.Int64
	waited atomic.Int64

	mu       sync.Mutex
	interval time.Duration // guarded because the rate follows a budget only known once an answer has come back
	burst    int           // requests that may go at once before the spacing applies; one is even spacing
	next     time.Time     // earliest time the following request may be issued
}

// NewLimiter caps requests to perHour. Zero or less means unlimited.
func NewLimiter(perHour int) *Limiter {
	l := &Limiter{now: time.Now, sleep: sleepContext}
	if perHour > 0 {
		l.interval = time.Hour / time.Duration(perHour)
	}
	return l
}

// Wait blocks until the caller may issue its request.
func (l *Limiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l == nil {
		return nil
	}

	l.mu.Lock()
	if l.interval <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := l.now()
	if l.next.Before(now) {
		l.next = now
	}
	wait := l.next.Sub(now) - time.Duration(max(l.burst-1, 0))*l.interval
	l.next = l.next.Add(l.interval)
	l.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	// Counted before the sleep: the caller was held even if the wait is cut short.
	l.waits.Add(1)
	l.waited.Add(int64(wait))
	return l.sleep(ctx, wait)
}

// SetPerHour changes the pace while the crawl runs, so a recovered budget can lift a throttle it caused.
// Zero or less means unlimited.
func (l *Limiter) SetPerHour(perHour int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if perHour > 0 {
		l.interval = time.Hour / time.Duration(perHour)
		return
	}
	l.interval = 0
}

// Configure sets the rate and how many requests may go at once. A rate of zero or less is
// unlimited, and a burst below one is one.
func (l *Limiter) Configure(perHour, burst int) {
	l.SetPerHour(perHour)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.burst = max(burst, 1)
}

// Charge adds n units to what the following requests owe, for a request that cost more than the
// one unit its wait reserved.
func (l *Limiter) Charge(n int) {
	if l == nil || n <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.interval <= 0 {
		return
	}
	if now := l.now(); l.next.Before(now) {
		l.next = now
	}
	l.next = l.next.Add(time.Duration(n) * l.interval)
}

// Interval reports the current spacing between requests. Zero is unlimited.
func (l *Limiter) Interval() time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.interval
}

// Waited reports how many callers were held, and for how long in total: the only signal of whether the rate is set right.
func (l *Limiter) Waited() (int, time.Duration) {
	if l == nil {
		return 0, 0
	}
	return int(l.waits.Load()), time.Duration(l.waited.Load())
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
