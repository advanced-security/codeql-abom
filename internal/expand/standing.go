package expand

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// standing is the pool a round's work runs in. Handed to workers, it outlives the round that started
// it, because its Jobs need nothing this process holds and the cycle's bookkeeping can run beside
// them; run here, it is retired at the round's end, since the cache is trimmed only while nothing
// reads a cached tree. Each round takes what settled since the last.
type standing struct {
	opts  Options
	r     *round
	since expanderCounts
	// poke has the feeder claim now; idle is signaled when it found nothing to claim and holds nothing.
	poke, idle chan struct{}
	// quit, closed once, has the feeder claim no more; done is closed once the pool has run out, with
	// err why.
	quit     chan struct{}
	quitOnce sync.Once
	done     chan struct{}
	err      error
}

// signal wakes whoever waits on ch without blocking; one pending signal is as good as several.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// stand runs a round in the standing pool, starting one if none stands: it claims now, and answers
// what settled once the round's budget is spent or nothing is left to claim or running. A round
// without a budget claims once.
func (e *Expander) stand(ctx context.Context, opts Options) (Stats, error) {
	e.standingM.Lock()
	old := e.standing
	e.standingM.Unlock()
	if old != nil && !sameStanding(old.opts, opts) {
		// Started otherwise, it settles first, and this round is what it settled: the next starts anew.
		return e.Settle(ctx)
	}
	s, err := e.standingFor(ctx, opts)
	if err != nil {
		// Planned under a binding that no longer resolves, it claims no more: the refusal is what says
		// the binding is wrong.
		settled, _ := e.Settle(ctx)
		return settled, err
	}
	// A stale idle from before this round's claim would end it before the claim was made.
	select {
	case <-s.idle:
	default:
	}
	signal(s.poke)
	var budget <-chan time.Time
	switch {
	case opts.Round <= 0:
	case e.budget != nil:
		budget = e.budget(opts.Round)
	default:
		budget = time.After(opts.Round)
	}
	select {
	case <-budget:
	case <-s.idle:
	case <-s.done:
	case <-ctx.Done():
	}
	select {
	case <-s.done:
		return e.retire(s)
	default:
	}
	if e.Remote == nil || opts.Round <= 0 {
		return e.Settle(ctx)
	}
	return s.r.take(e, &s.since), nil
}

// Stand starts a standing pool claiming for opts where none stands, without waiting for a round: a
// cycle about to list an organization for minutes hands what is queued to workers first. Where work
// is not handed to workers, or a pool already stands and claims as its slots free, it does nothing.
func (e *Expander) Stand(ctx context.Context, opts Options) error {
	e.standingM.Lock()
	standing := e.standing != nil
	e.standingM.Unlock()
	// A scope not yet decided claims nothing, and the round says why.
	if e.Remote == nil || opts.Round <= 0 || standing || !e.decided() {
		return nil
	}
	if err := e.walks().Refresh(); err != nil {
		return fmt.Errorf("walking the owned closure: %w", err)
	}
	// A new pool's feeder claims as it starts.
	_, err := e.standingFor(ctx, opts)
	return err
}

func (e *Expander) decided() bool { return e.scopeDecided() == nil }

// standingFor is the standing pool to run opts in: the one standing, with the plans read now, or a new
// one where none stands.
func (e *Expander) standingFor(ctx context.Context, opts Options) (*standing, error) {
	e.standingM.Lock()
	s := e.standing
	e.standingM.Unlock()
	plans, err := e.checkedPlans(ctx, opts)
	if err != nil {
		return nil, err
	}
	if s != nil {
		s.r.mu.Lock()
		s.r.plans = plans
		s.r.mu.Unlock()
		return s, nil
	}
	// Nothing is held, so nothing is reading a cached tree.
	e.trimBetweenRounds()
	s = &standing{opts: opts, r: newRound(plans), since: e.roundCounts(), poke: make(chan struct{}, 1),
		idle: make(chan struct{}, 1), quit: make(chan struct{}), done: make(chan struct{})}
	// Its stages belong to no one cycle, whose trace would otherwise keep growing after it was sent.
	ctx = telemetry.WithTimeline(ctx, nil)
	// Standing before its feeder claims: a poke that follows the first claim would otherwise find no
	// pool, and the work it was for would wait for a slot to free.
	e.standingM.Lock()
	e.standing = s
	e.standingM.Unlock()
	jobs := make(chan work.Job)
	fed := make(chan error, 1)
	go func() { fed <- e.feed(ctx, s, jobs) }()
	go func() {
		_, err := e.pool(opts, s.r).RunFed(ctx, jobs)
		s.err = errors.Join(err, <-fed)
		close(s.done)
	}()
	return s, nil
}

// sameStanding reports whether a pool started with a runs b as it would have been started.
func sameStanding(a, b Options) bool {
	a.Round, b.Round = 0, 0
	return a == b
}

// feed claims as slots free and as rounds ask, until told to claim no more; a pool without a budget
// claims once.
func (e *Expander) feed(ctx context.Context, s *standing, jobs chan<- work.Job) error {
	defer close(jobs)
	once := s.opts.Round <= 0
	hold := max(s.opts.Limit, s.opts.Concurrency, 1)
	if once {
		hold = s.opts.Limit
	}
	claimedOnce := false
	for {
		select {
		case <-s.quit:
			return nil
		default:
		}
		free := hold - s.r.holding()
		found := 0
		if free > 0 && !(once && claimedOnce) {
			claimed, asked, err := e.claimUnlessPaused(ctx, free)
			if err != nil {
				return err
			}
			if asked {
				claimedOnce, found = true, len(claimed)
				if err := e.dispatch(ctx, s.r, claimed, jobs); err != nil {
					return err
				}
			}
		}
		if found == 0 && s.r.holding() == 0 {
			signal(s.idle)
		}
		select {
		case <-s.r.freed:
		case <-s.poke:
		case <-s.quit:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// claimUnlessPaused claims up to free unless claiming is paused, answering whether it asked. The look
// and the claim are one step under the lock a pause takes: a claim that had looked before a pause would
// otherwise take what is queued after it.
func (e *Expander) claimUnlessPaused(ctx context.Context, free int) ([]store.Item, bool, error) {
	e.claimM.Lock()
	defer e.claimM.Unlock()
	if e.claimingPaused.Load() {
		return nil, false, nil
	}
	claiming := time.Now()
	claimed, err := e.Queue.Claim(free)
	telemetry.Since(ctx, work.PoolAnalysis, telemetry.StageClaim, claiming)
	return claimed, true, err
}

// retire stops a pool that ran out standing, answering what it settled last and why.
func (e *Expander) retire(s *standing) (Stats, error) {
	e.standingM.Lock()
	if e.standing == s {
		e.standing = nil
	}
	e.standingM.Unlock()
	return s.r.take(e, &s.since), s.err
}

// Settle has a standing pool claim no more and waits for what it holds, answering what settled since
// its last round. With none standing it answers nothing.
func (e *Expander) Settle(ctx context.Context) (Stats, error) {
	e.standingM.Lock()
	s := e.standing
	e.standingM.Unlock()
	if s == nil {
		return Stats{}, nil
	}
	s.quitOnce.Do(func() { close(s.quit) })
	select {
	case <-s.done:
	case <-ctx.Done():
		return Stats{}, ctx.Err()
	}
	return e.retire(s)
}

// HeldClaims names the claims a standing pool holds.
func (e *Expander) HeldClaims() []string {
	e.standingM.Lock()
	s := e.standing
	e.standingM.Unlock()
	if s == nil {
		return nil
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	var claims []string
	for _, b := range s.r.byJob {
		for _, it := range b.items {
			claims = append(claims, it.ClaimID)
		}
	}
	return claims
}

// Holding is how many dependencies a standing pool holds claimed.
func (e *Expander) Holding() int {
	e.standingM.Lock()
	s := e.standing
	e.standingM.Unlock()
	if s == nil {
		return 0
	}
	return s.r.holding()
}

// PauseClaiming has every round claim nothing more until ResumeClaiming, while what it holds runs on. It
// returns once a claim already under way is done, so nothing queued after it is claimed.
func (e *Expander) PauseClaiming() {
	e.claimM.Lock()
	defer e.claimM.Unlock()
	e.claimingPaused.Store(true)
}

// ResumeClaiming has rounds claim again, a standing pool at once.
func (e *Expander) ResumeClaiming() {
	e.claimingPaused.Store(false)
	e.Poke()
}

// Poke has a standing pool claim now, as work arrives beside slots with nothing to do.
func (e *Expander) Poke() {
	e.standingM.Lock()
	s := e.standing
	e.standingM.Unlock()
	if s != nil {
		signal(s.poke)
	}
}
