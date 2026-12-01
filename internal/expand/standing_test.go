package expand

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
	"github.com/advanced-security/codeql-abom/internal/waittest"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// modes are where a round's work runs: here, in a pool retired at the round's end, or handed to
// workers, in a pool standing between rounds. Both claim through the one feeder.
var modes = []struct {
	name   string
	remote bool
}{{"here", false}, {"in workers", true}}

func modeHarness(t *testing.T, remote bool) *harness {
	if remote {
		h, _ := remoteHarness(t)
		return h
	}
	return newHarness(t)
}

type roundEnded struct {
	stats Stats
	err   error
}

// roundClaiming runs a round in the background that holds at most limit claimed, answering when it
// ends. Every round works in the one directory, as the supervisor's do.
func (h *harness) roundClaiming(concurrency, limit int, budget time.Duration) <-chan roundEnded {
	return h.roundWith(Options{QueryPath: "AbomEdges.ql", QueryID: "abom/edges",
		Limit: limit, Concurrency: concurrency, Round: budget})
}

func (h *harness) roundInBackground(concurrency int, budget time.Duration) <-chan roundEnded {
	return h.roundClaiming(concurrency, concurrency, budget)
}

func (h *harness) roundWith(opts Options) <-chan roundEnded {
	if h.workDir == "" {
		h.workDir = h.t.TempDir()
	}
	opts.WorkDir = h.workDir
	ended := make(chan roundEnded, 1)
	go func() {
		stats, err := h.expander.Run(context.Background(), opts)
		ended <- roundEnded{stats, err}
	}()
	return ended
}

func (h *harness) roundEnds(ended <-chan roundEnded) roundEnded {
	h.t.Helper()
	select {
	case r := <-ended:
		if r.err != nil {
			h.t.Fatal(r.err)
		}
		return r
	case <-time.After(30 * time.Second):
		h.t.Fatal("the round never ended")
		return roundEnded{}
	}
}

// spendBudgets has each round's budget spent when the test sends on the channel answered, rather
// than when a clock says.
func (h *harness) spendBudgets() chan<- time.Time {
	spend := make(chan time.Time)
	h.expander.budget = func(time.Duration) <-chan time.Time { return spend }
	return spend
}

// holdTheFirst holds the first repository fetched until the release answered is closed, letting it go
// when the test ends if nothing did.
func (h *harness) holdTheFirst() chan struct{} {
	release := make(chan struct{})
	h.holdFirst = release
	h.t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	return release
}

func (h *harness) statuses(keys ...string) map[string]string {
	h.t.Helper()
	out := map[string]string{}
	for _, key := range keys {
		status, _, _ := statusOf(h.t, h.store, key)
		out[key] = status
	}
	return out
}

func (h *harness) status(key string) string {
	h.t.Helper()
	status, _, _ := statusOf(h.t, h.store, key)
	return status
}

func (h *harness) fetchedAll(names ...string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range names {
		if !slices.Contains(h.fetched, n) {
			return false
		}
	}
	return true
}

// queued counts what is waiting to be claimed.
func (h *harness) queued() int {
	h.t.Helper()
	var n int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM abom_frontier WHERE status = ?`, store.StatusPending).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// toldToQuit reports whether the pool standing, if any, has been told to claim no more.
func (h *harness) toldToQuit() bool {
	h.expander.standingM.Lock()
	defer h.expander.standingM.Unlock()
	if h.expander.standing == nil {
		return true
	}
	select {
	case <-h.expander.standing.quit:
		return true
	default:
		return false
	}
}

// standsIdle reports whether the pool standing has said it found nothing and holds nothing, with no
// round yet to hear it.
func (h *harness) standsIdle() bool {
	h.expander.standingM.Lock()
	defer h.expander.standingM.Unlock()
	return h.expander.standing != nil && len(h.expander.standing.idle) == 1
}

// watchedClaims counts the claims a round makes that find nothing, so a test knows the round has
// looked and found the queue empty.
type watchedClaims struct {
	store.Frontier
	empty atomic.Int32
}

func (w *watchedClaims) Claim(limit int) ([]store.Item, error) {
	items, err := w.Frontier.Claim(limit)
	if err == nil && len(items) == 0 {
		w.empty.Add(1)
	}
	return items, err
}

func (h *harness) watchClaims() *watchedClaims {
	w := &watchedClaims{Frontier: h.queue}
	h.expander.Queue = w
	return w
}

// gatedClaims holds each claim at the queue until let through, counting those under way: a claim that
// has reached the queue has already looked at whether claiming is paused.
type gatedClaims struct {
	store.Frontier
	gate     chan struct{}
	open     sync.Once
	underWay atomic.Int32
}

func (g *gatedClaims) Claim(limit int) ([]store.Item, error) {
	g.underWay.Add(1)
	defer g.underWay.Add(-1)
	<-g.gate
	return g.Frontier.Claim(limit)
}

func (g *gatedClaims) letThrough() { g.open.Do(func() { close(g.gate) }) }

// gateClaims holds every claim until letThrough, letting them through when the test ends if nothing did.
func (h *harness) gateClaims() *gatedClaims {
	g := &gatedClaims{Frontier: h.queue, gate: make(chan struct{})}
	h.expander.Queue = g
	h.t.Cleanup(g.letThrough)
	return g
}

// One repository taking long does not hold the slots the rest of the queue could use: a round claims
// as a slot frees, rather than waiting on the slowest of what it claimed before claiming more.
func TestARoundClaimsAsASlotFreesRatherThanWaitingOnItsSlowest(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			all := []string{"a/one", "b/two", "c/three", "d/four", "e/five"}
			for _, name := range all {
				owner, repo, _ := strings.Cut(name, "/")
				h.enqueue(item(owner, repo, "", 1))
			}
			// One held at a time is no limit on slots: a round holds at least one for each.
			ended := h.roundClaiming(3, 1, time.Hour)
			waittest.Until(t, "every repository fetched while the first was held", func() bool { return h.fetchedAll(all...) })
			close(release)
			h.roundEnds(ended)
			if mode.remote {
				if _, err := h.expander.Settle(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			for _, key := range all {
				if status := h.status(key); status != store.StatusDone {
					t.Errorf("%s is %q after the round", key, status)
				}
			}
		})
	}
}

// A round's budget ends its claiming however much is queued, so what it settled is measured before
// the next claims more: here what it holds is settled before it answers, and handed to workers it is
// left running for the next round to count. The work left over waits; it is not lost.
func TestARoundStopsClaimingOnceItsBudgetIsSpent(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			spend := h.spendBudgets()
			for _, name := range []string{"a/one", "b/two", "c/three"} {
				owner, repo, _ := strings.Cut(name, "/")
				h.enqueue(item(owner, repo, "", 1))
			}
			ended := h.roundClaiming(1, 1, time.Minute)
			waittest.Until(t, "the first repository claimed", func() bool { return h.fetchCount() == 1 })

			spend <- time.Now()
			if !mode.remote {
				// Here the round settles what it holds before answering, and claims nothing more.
				waittest.Until(t, "the round to stop claiming", h.toldToQuit)
				close(release)
			}
			round := h.roundEnds(ended)

			pending := 0
			for _, status := range h.statuses("a/one", "b/two", "c/three") {
				if status == store.StatusPending {
					pending++
				}
			}
			if want := map[bool]int{false: 1, true: 0}[mode.remote]; round.stats.Processed != want || pending != 2 {
				t.Errorf("a spent round analyzed %d and left %d pending; want %d and 2", round.stats.Processed, pending, want)
			}
		})
	}
}

// A round handed to workers ends at its budget with its slowest still running, rather than leaving
// every slot that frees empty until that one is done and the cycle's bookkeeping has run. What it left
// running settles in a later round, and the slots it frees go to the next round's claims meanwhile.
func TestARoundHandedToWorkersLeavesWhatIsStillRunningToTheNext(t *testing.T) {
	h, _ := remoteHarness(t)
	release := h.holdTheFirst()
	spend := h.spendBudgets()
	h.enqueue(item("a", "one", "", 1), item("b", "two", "", 1))

	first := h.roundInBackground(2, time.Minute)
	held := h.until("one done and the other held", func(got map[string]string) (string, bool) {
		switch {
		case got["a/one"] == store.StatusDone && got["b/two"] == store.StatusRunning:
			return "b/two", true
		case got["b/two"] == store.StatusDone && got["a/one"] == store.StatusRunning:
			return "a/one", true
		}
		return "", false
	}, "a/one", "b/two")
	spend <- time.Now()
	h.roundEnds(first)
	h.enqueue(item("c", "three", "", 1))
	second := h.roundInBackground(2, time.Minute)
	h.until("c/three done in the slot left free", func(got map[string]string) (string, bool) {
		if got[held] != store.StatusRunning {
			t.Fatalf("the held repository is %q before it was let go", got[held])
		}
		return "", got["c/three"] == store.StatusDone
	}, "c/three", held)
	spend <- time.Now()
	h.roundEnds(second)
	close(release)
	third := h.roundEnds(h.roundInBackground(2, time.Minute))

	for key, status := range h.statuses("a/one", "b/two", "c/three") {
		if status != store.StatusDone {
			t.Errorf("%s is %q after the held one was let go", key, status)
		}
	}
	if third.stats.Processed == 0 || third.stats.Items == 0 {
		t.Errorf("the round %s settled in counted %+v; want its analysis", held, third.stats)
	}
}

// until waits for the statuses of keys to be what want says, answering what it found.
func (h *harness) until(what string, want func(map[string]string) (string, bool), keys ...string) string {
	h.t.Helper()
	var found string
	waittest.Until(h.t, what, func() bool {
		var ok bool
		found, ok = want(h.statuses(keys...))
		return ok
	})
	return found
}

// What the round's own work discovers is claimed in the same round while it has budget left, rather
// than a round later: a dependency's latency is the analyses before it, not the rounds.
func TestARoundAnalyzesWhatItsOwnWorkDiscovers(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			h.enqueue(item("octo", "composite", "", 1))
			h.referencedFromSeed("org/app", "octo/composite/.github/workflows/main.yml")
			h.roundEnds(h.roundInBackground(4, time.Hour))
			if status := h.status("actions/checkout"); status != store.StatusDone {
				t.Errorf("a dependency the round discovered is %q after it", status)
			}
		})
	}
}

// A round with work still running is not over when the queue is empty: what arrives before that work
// settles, as an event or as its own discovery, is claimed in the same round.
func TestARoundWaitsOnWhatIsRunningBeforeItEnds(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			claims := h.watchClaims()
			h.enqueue(item("a", "one", "", 1), item("b", "two", "", 1))
			ended := h.roundInBackground(2, time.Hour)
			waittest.Until(t, "the queue drained around the held repository", func() bool {
				return claims.empty.Load() > 0 && h.queued() == 0 && h.expander.Holding() == 1
			})

			h.enqueue(item("c", "late", "", 1))
			close(release)
			h.roundEnds(ended)
			if mode.remote {
				if _, err := h.expander.Settle(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if status := h.status("c/late"); status != store.StatusDone {
				t.Errorf("work queued while the round still ran is %q after it", status)
			}
		})
	}
}

// A paused round claims nothing more, and ends once what it holds is done rather than claiming into
// every slot that frees until its budget is spent.
func TestAPausedRoundClaimsNothingMoreAndEndsOnceWhatItHoldsIsDone(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			h.enqueue(item("a", "one", "", 1))
			ended := h.roundClaiming(2, 2, time.Hour)
			waittest.Until(t, "a/one claimed", func() bool { return h.fetchedAll("a/one") })

			h.expander.PauseClaiming()
			h.enqueue(item("b", "two", "", 1))
			h.expander.Poke()
			close(release)
			h.roundEnds(ended)

			if h.fetchedAll("b/two") || h.status("b/two") != store.StatusPending {
				t.Errorf("a paused round left b/two %q (fetched %v); want it unclaimed", h.status("b/two"), h.fetchedAll("b/two"))
			}
		})
	}
}

// A pause returns only once a claim already under way is done: that claim looked before the pause, and
// would otherwise take what is queued after it, so a paused crawl went on to start work it was told
// not to. What it took still runs.
func TestAPauseWaitsForAClaimAlreadyUnderWay(t *testing.T) {
	h := newHarness(t)
	claims := h.gateClaims()
	h.enqueue(item("a", "one", "", 1))
	ended := h.roundInBackground(1, time.Hour)
	waittest.Until(t, "a claim under way", func() bool { return claims.underWay.Load() == 1 })
	paused := make(chan struct{})
	go func() {
		h.expander.PauseClaiming()
		close(paused)
	}()

	// The claim cannot end while it is held at the queue, so a pause that returns now returned with it
	// under way. The window only bounds how long a wrong pause has to show itself: a right one never
	// returns within it.
	select {
	case <-paused:
		t.Fatalf("the pause returned with %d claims still under way, free to take what is queued after it",
			claims.underWay.Load())
	case <-time.After(250 * time.Millisecond):
	}
	claims.letThrough()

	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the pause never returned once the claim under way was done")
	}
	h.roundEnds(ended)
	if status := h.status("a/one"); status != store.StatusDone {
		t.Errorf("a/one, claimed as the pause was asked for, is %q after the round; want it done", status)
	}
}

// Resumed, a pool claims at once rather than when what it holds frees a slot: a resume otherwise
// waited on the slowest Job in flight.
func TestAResumedPoolClaimsAtOnce(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			h.enqueue(item("a", "one", "", 1))
			ended := h.roundClaiming(2, 2, time.Hour)
			waittest.Until(t, "a/one claimed", func() bool { return h.fetchedAll("a/one") })
			h.expander.PauseClaiming()
			h.enqueue(item("b", "two", "", 1))

			h.expander.ResumeClaiming()

			waittest.Until(t, "b/two claimed while a/one is held", func() bool { return h.fetchedAll("b/two") })
			close(release)
			h.roundEnds(ended)
		})
	}
}

// A crawl that is paused claims nothing more, and settles what its workers still hold rather than
// abandoning it: the rest of the queue is left as it was found.
func TestARoundHandedToWorkersSettlesWhatItHoldsWhenPausedAndClaimsNoMore(t *testing.T) {
	h, _ := remoteHarness(t)
	release := h.holdTheFirst()
	spend := h.spendBudgets()
	h.enqueue(item("a", "one", "", 1), item("b", "two", "", 1), item("c", "three", "", 1))
	ended := h.roundInBackground(1, time.Minute)
	waittest.Until(t, "a/one claimed", func() bool { return h.fetchCount() == 1 })
	spend <- time.Now()
	h.roundEnds(ended)
	h.expander.PauseClaiming()
	close(release)

	settled, err := h.expander.Settle(context.Background())

	if err != nil {
		t.Fatal(err)
	}
	pending := 0
	for _, status := range h.statuses("a/one", "b/two", "c/three") {
		if status == store.StatusPending {
			pending++
		}
	}
	if settled.Processed != 1 || pending != 2 || h.expander.Holding() != 0 {
		t.Errorf("settling analyzed %d, left %d pending and holds %d; want the held one done, two pending and nothing held",
			settled.Processed, pending, h.expander.Holding())
	}
}

// A round that begins after the queue emptied still claims what was queued before it: what told an
// earlier round there was nothing left is not this round's answer, and taken as one it would end
// before its own claim was made.
func TestARoundAfterTheQueueEmptiedClaimsWhatWasQueuedBeforeIt(t *testing.T) {
	h, _ := remoteHarness(t)
	release := h.holdTheFirst()
	spend := h.spendBudgets()
	h.enqueue(item("a", "one", "", 1))
	first := h.roundInBackground(1, time.Minute)
	waittest.Until(t, "a/one claimed", func() bool { return h.fetchCount() == 1 })
	spend <- time.Now()
	h.roundEnds(first)
	close(release)
	// The pool still standing settles what it held, then says it found nothing, with no round to hear it.
	waittest.Until(t, "the standing pool to say it is idle", h.standsIdle)
	h.enqueue(item("b", "two", "", 1))

	round := h.roundEnds(h.roundInBackground(1, time.Minute))

	if status := h.status("b/two"); status != store.StatusDone || round.stats.Processed == 0 {
		t.Errorf("a round begun with b/two queued ended with it %q, having analyzed %d", status, round.stats.Processed)
	}
}

// Pausing a crawl whose workers hold nothing settles at once, rather than waiting on a slot to free
// that never will.
func TestSettlingAStandingPoolThatHoldsNothingReturnsAtOnce(t *testing.T) {
	h, _ := remoteHarness(t)
	h.enqueue(item("a", "one", "", 1))
	h.roundEnds(h.roundInBackground(1, time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := h.expander.Settle(ctx); err != nil {
		t.Errorf("settling a pool that held nothing answered %v", err)
	}
}

// A standing pool keeps nothing of the jobs that settled: it runs for as long as the crawl does.
func TestAStandingPoolKeepsNothingOfWhatSettled(t *testing.T) {
	h, _ := remoteHarness(t)
	h.enqueue(item("a", "one", "", 1), item("b", "two", "", 1))
	h.roundEnds(h.roundInBackground(2, time.Hour))

	if claims, held := h.expander.HeldClaims(), h.expander.Holding(); len(claims) != 0 || held != 0 {
		t.Errorf("with everything settled the pool still holds %d claims %v", held, claims)
	}
}

// A round run otherwise than the pool standing was started, with more workers say, settles that pool
// and is what it settled, rather than dropping what it had analyzed since the last round.
func TestARoundRunOtherwiseSettlesThePoolStandingAndCountsWhatItDid(t *testing.T) {
	h, _ := remoteHarness(t)
	release := h.holdTheFirst()
	spend := h.spendBudgets()
	h.enqueue(item("a", "one", "", 1))
	first := h.roundClaiming(1, 2, time.Minute)
	waittest.Until(t, "a/one claimed", func() bool { return h.fetchCount() == 1 })
	spend <- time.Now()
	h.roundEnds(first)
	close(release)

	changed := h.roundEnds(h.roundClaiming(2, 2, time.Minute))

	if status := h.status("a/one"); status != store.StatusDone || changed.stats.Processed == 0 {
		t.Errorf("the round that changed the pool left a/one %q and counted %d analyses; want it done and counted",
			status, changed.stats.Processed)
	}
	h.enqueue(item("b", "two", "", 1))
	h.roundEnds(h.roundClaiming(2, 2, time.Hour))
	if slots := analysisSlots(t); slots != 2 {
		t.Errorf("after the round that asked for two workers, the pool has %v slots", slots)
	}
}

func analysisSlots(t *testing.T) float64 {
	if s := telemetrytest.Read(t, "abom_pool_slots", "pool", "analysis"); s.Found {
		return s.Value
	}
	return -1
}

// Work queued while a pool's other slots run is claimed in a free slot when the pool is woken, not when
// a running one frees: a push's change otherwise waited up to a Job's length beside a slot that had
// nothing to do.
func TestWorkQueuedBesideRunningSlotsIsClaimedWhenThePoolIsWoken(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			h := modeHarness(t, mode.remote)
			release := h.holdTheFirst()
			claims := h.watchClaims()
			h.enqueue(item("a", "one", "", 1))
			ended := h.roundInBackground(2, time.Hour)
			// Held, not just claimed: the hold takes the first fetch, and b/two's can overtake. The round
			// has looked again and found nothing, so nothing but the poke has it look before a/one is let go.
			waittest.Until(t, "a/one held and the queue found empty", func() bool {
				return h.fetchedAll("a/one") && claims.empty.Load() > 0
			})
			h.enqueue(item("b", "two", "", 1))

			h.expander.Poke()

			h.until("b/two done while a/one is held", func(got map[string]string) (string, bool) {
				return "", got["b/two"] == store.StatusDone
			}, "b/two")
			close(release)
			h.roundEnds(ended)
		})
	}
}

// failingResolver resolves the edges lane until told to fail, as a suite rebound to one that no
// longer resolves does.
type failingResolver struct {
	*fakeResolver
	fail atomic.Bool
}

func (f *failingResolver) ResolveQueries(ctx context.Context, suite string) ([]string, error) {
	if f.fail.Load() {
		return nil, errors.New("the suite no longer resolves")
	}
	return f.fakeResolver.ResolveQueries(ctx, suite)
}

// A round whose queries no longer resolve stops the standing pool claiming, rather than leaving it
// to analyze under the binding that was replaced: the refusal is what says the binding is wrong.
func TestARoundWhoseQueriesNoLongerResolveStopsThePoolClaiming(t *testing.T) {
	h, tasks := remoteHarness(t)
	bindLanes(t, h, "abom/edges", "Findings.ql")
	lanes := h.expander.Resolver.(*fakeResolver)
	resolver := &failingResolver{fakeResolver: &fakeResolver{queries: []string{h.laneEdges}, meta: lanes.meta}}
	h.expander.Resolver = resolver
	release := h.holdTheFirst()
	spend := h.spendBudgets()
	h.enqueue(item("a", "one", "", 1))
	opts := Options{Suite: "edges.qls", Limit: 2, Concurrency: 2, Round: time.Minute}
	first := h.roundWith(opts)
	waittest.Until(t, "a/one claimed", func() bool { return h.fetchCount() == 1 })
	spend <- time.Now()
	h.roundEnds(first)
	resolver.fail.Store(true)

	refused := h.roundWith(opts)
	waittest.Until(t, "the pool told to claim no more", h.toldToQuit)
	h.enqueue(item("b", "two", "", 1))
	h.expander.Poke()
	close(release)

	select {
	case r := <-refused:
		if r.err == nil {
			t.Error("a round whose queries no longer resolve answered without the refusal")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a round whose queries no longer resolve never answered")
	}
	h.mu.Lock()
	handed := len(*tasks)
	h.mu.Unlock()
	if status := h.status("b/two"); status != store.StatusPending || handed != 1 {
		t.Errorf("after the refusal b/two is %q and %d repositories were handed out; want it left pending, and only a/one",
			status, handed)
	}
}

// A settle's counts are taken together: a round taken between a job's consumption and its completion
// counted the repository a skip and none analyzed, -1 analyses, and the next round one too many.
func TestARoundTakesASettlesCountsTogether(t *testing.T) {
	h, _ := remoteHarness(t)
	h.enqueue(item("a", "one", "", 1))
	claimed, err := h.expander.Queue.Claim(1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claiming: %v %v", claimed, err)
	}
	r := newRound(map[string]tierPlan{})
	b := groupByRepository(claimed)[0]
	job := work.Job{Repository: b.key(), Claim: 1}
	r.byJob[job], r.held, r.claims = b, len(b.items), 1
	prepared := alreadyRecorded(b, "sha-one", "")
	prepared.Job = job
	pool := h.expander.pool(Options{WorkDir: t.TempDir(), Concurrency: 1}, r)

	if _, err := pool.Consume(context.Background(), prepared); err != nil {
		t.Fatal(err)
	}
	since := h.expander.roundCounts()
	stats := r.take(h.expander, &since)

	if stats.Skipped != 1 || stats.Processed != 0 {
		t.Errorf("a round taken once a skipped repository was consumed counted %d skipped and %d analyzed; want 1 and 0",
			stats.Skipped, stats.Processed)
	}
}

// The checkout cache is trimmed between rounds, when nothing reads a cached tree, and never while a
// round's work holds one: evicting a tree a unit is analyzing takes the source out from under its build.
func TestTheCheckoutCacheIsTrimmedOnlyBetweenRounds(t *testing.T) {
	h := newHarness(t)
	cache := h.retainCheckouts()
	release := h.holdTheFirst()
	h.enqueue(item("a", "one", "", 1), item("b", "two", "", 1))
	ended := h.roundInBackground(2, time.Hour)
	h.until("one settled beside the other held", func(got map[string]string) (string, bool) {
		return "", got["a/one"] == store.StatusDone || got["b/two"] == store.StatusDone
	}, "a/one", "b/two")
	cache.MaxBytes = 1
	held := cachedTrees(t, cache)

	h.expander.Poke()
	close(release)
	h.roundEnds(ended)
	if after := cachedTrees(t, cache); after < held {
		t.Errorf("the cache held %d trees mid-round and %d after it; want none evicted while the round ran", held, after)
	}
	h.roundEnds(h.roundInBackground(2, time.Hour))
	if after := cachedTrees(t, cache); after != 0 {
		t.Errorf("the cache holds %d trees over its ceiling once the next round began; want it trimmed", after)
	}
}

func cachedTrees(t *testing.T, c *CheckoutCache) int {
	t.Helper()
	entries, _, err := c.held()
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}
