package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// publicSource reads every repository as public.
type publicSource struct{}

func (publicSource) SourceAccess(_ context.Context, repository string) (catalog.SourceAccess, error) {
	return catalog.SourceAccess{Repository: repository, Visibility: "public"}, nil
}
func (publicSource) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return catalog.DefaultSetup{}, nil
}
func (publicSource) CheckScanningAccess(context.Context, string) error { return nil }

// heldWorker holds every repository it is handed until let go, then fails it, or answers that it
// analyzed the commit when told to.
type heldWorker struct {
	release  chan struct{}
	asked    atomic.Int32
	analyzed bool
}

func (w *heldWorker) Run(ctx context.Context, _ expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	w.asked.Add(1)
	select {
	case <-w.release:
	case <-ctx.Done():
	}
	if w.analyzed {
		return expand.RemoteOutput{Commit: "0123456789abcdef0123456789abcdef01234567", Ref: "HEAD", LockTree: dir}, nil
	}
	return expand.RemoteOutput{}, errors.New("let go")
}

// withHeldWorkers has the loop hand its work to workers that hold it, a round at a time.
func withHeldWorkers(t *testing.T, sup *Supervisor) *heldWorker {
	t.Helper()
	worker := &heldWorker{release: make(chan struct{})}
	sup.Expander.Remote = worker
	sup.Expander.SourcePolicy = &sourcepolicy.Policy{Read: publicSource{}, Owned: func(string) (bool, error) { return false, nil }}
	sup.Options.Round, sup.Options.Concurrency, sup.Options.Limit = 50*time.Millisecond, 1, 1
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/tool", Owner: "octo", Repo: "tool", Depth: 1}}); err != nil {
		t.Fatal(err)
	}
	return worker
}

func statusOfTool(t *testing.T, s *store.Store) string {
	t.Helper()
	var status string
	if err := s.DB().QueryRow(`SELECT status FROM abom_frontier WHERE node_key='octo/tool'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// stale moves the queue's clock past every lease, so a claim made before reads as abandoned.
func stale(sup *Supervisor) {
	sup.Lease = time.Minute
	sup.Queue.(*store.Queue).Now = func() time.Time { return time.Now().UTC().Add(time.Hour) }
}

// counted counts the claims the loop's pool makes, so a test knows it has looked at the queue.
type counted struct {
	store.Frontier
	claims atomic.Int32
}

func (c *counted) Claim(limit int) ([]store.Item, error) {
	defer c.claims.Add(1)
	return c.Frontier.Claim(limit)
}

// What the loop's workers still hold is in flight however long ago it was claimed, so no later cycle
// takes it back: a Job running toward its deadline would be claimed again and analyzed twice.
func TestACycleLeavesWhatItsWorkersStillHoldAlone(t *testing.T) {
	sup, s := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	ctx := context.Background()
	sup.cycle(ctx)
	stale(sup)

	sup.cycle(ctx)

	if status := statusOfTool(t, s); status != store.StatusRunning || worker.asked.Load() != 1 {
		t.Errorf("a claim a worker still held is %q after the next cycle, handed out %d times; want it left running, once",
			status, worker.asked.Load())
	}
	close(worker.release)
	if _, err := sup.Expander.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

// A paused crawl claims nothing more and settles what its workers held, rather than leaving them
// claimed for a crawl that is not running: the pause is complete once they are done.
func TestPausingSettlesWhatTheWorkersHold(t *testing.T) {
	sup, s := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() { cancel(); <-stopped })
	sup.Start()
	go func() { defer close(stopped); _ = sup.Run(ctx) }()
	waittest.Until(t, "work handed to the workers", func() bool { return worker.asked.Load() == 1 })
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/later", Owner: "octo", Repo: "later", Depth: 1}}); err != nil {
		t.Fatal(err)
	}

	sup.Pause()
	close(worker.release)

	waittest.Until(t, "the crawl paused", func() bool { return sup.Status().State == StatePaused })
	var later string
	if err := s.DB().QueryRow(`SELECT status FROM abom_frontier WHERE node_key='octo/later'`).Scan(&later); err != nil {
		t.Fatal(err)
	}
	if statusOfTool(t, s) == store.StatusRunning || sup.Expander.Holding() > 0 || later != store.StatusPending || worker.asked.Load() != 1 {
		t.Errorf("a paused crawl left octo/tool %q, holds %d, left octo/later %q and handed out %d; want the held one settled and nothing more claimed",
			statusOfTool(t, s), sup.Expander.Holding(), later, worker.asked.Load())
	}
}

// What the workers settled after the last round took its count is counted when the crawl pauses,
// rather than lost with the pool: no round is left to take it.
func TestWhatSettledAfterTheLastRoundIsCountedWhenPaused(t *testing.T) {
	sup, _ := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	ctx := context.Background()
	sup.cycle(ctx)
	close(worker.release)
	waittest.Until(t, "the worker to let go", func() bool { return sup.Expander.Holding() == 0 })
	before := sup.Status().Failed

	sup.settle(ctx)

	if got := sup.Status().Failed - before; got != 1 {
		t.Errorf("pausing counted %d failures the workers settled since the last round; want 1", got)
	}
}

// Waking the loop has its workers claim what woke it in a slot with nothing to do, rather than when
// one still running frees or the next round begins: a push's change waited otherwise.
func TestWakingTheLoopHasFreeSlotsClaimWhatWokeIt(t *testing.T) {
	sup, _ := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	sup.Options.Concurrency, sup.Options.Limit = 2, 2
	ctx := context.Background()
	sup.cycle(ctx)
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/second", Owner: "octo", Repo: "second", Depth: 1}}); err != nil {
		t.Fatal(err)
	}

	sup.Wake()

	waittest.Until(t, "what woke the loop handed to the free slot", func() bool { return worker.asked.Load() == 2 })
	close(worker.release)
	if _, err := sup.Expander.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

// A stale claim the workers do not hold is taken back while they hold others, rather than stranded
// until the crawl next has nothing in flight, which a busy crawl never does.
func TestACycleReclaimsAStaleClaimItsWorkersDoNotHold(t *testing.T) {
	sup, s := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	ctx := context.Background()
	sup.cycle(ctx)
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/dropped", Owner: "octo", Repo: "dropped", Depth: 1}}); err != nil {
		t.Fatal(err)
	}
	if dropped, err := sup.Queue.Claim(1); err != nil || len(dropped) != 1 {
		t.Fatalf("claiming what is dropped: %v %v", dropped, err)
	}
	stale(sup)

	sup.cycle(ctx)

	var dropped string
	if err := s.DB().QueryRow(`SELECT status FROM abom_frontier WHERE node_key='octo/dropped'`).Scan(&dropped); err != nil {
		t.Fatal(err)
	}
	if held := statusOfTool(t, s); held != store.StatusRunning || dropped == store.StatusRunning {
		t.Errorf("after the next cycle the held claim is %q and the dropped one %q; want the held one running and the dropped one taken back",
			held, dropped)
	}
	close(worker.release)
	if _, err := sup.Expander.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

// A pause stops the workers claiming at once, not when the round in progress has spent its budget,
// or every slot freed meanwhile takes more of the work the crawl was paused on. Started again, they
// claim again.
func TestPausingStopsTheWorkersClaimingAtOnceUntilStartedAgain(t *testing.T) {
	sup, s := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	sup.Options.Round = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() { cancel(); <-stopped })
	sup.Start()
	go func() { defer close(stopped); _ = sup.Run(ctx) }()
	waittest.Until(t, "work handed to the workers", func() bool { return worker.asked.Load() == 1 })
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/later", Owner: "octo", Repo: "later", Depth: 1}}); err != nil {
		t.Fatal(err)
	}

	sup.Pause()
	close(worker.release)

	waittest.Until(t, "the crawl paused mid-round", func() bool { return sup.Status().State == StatePaused })
	var later string
	if err := s.DB().QueryRow(`SELECT status FROM abom_frontier WHERE node_key='octo/later'`).Scan(&later); err != nil {
		t.Fatal(err)
	}
	if worker.asked.Load() != 1 || later != store.StatusPending {
		t.Errorf("after a pause mid-round the workers were handed %d and octo/later is %q; want nothing more claimed", worker.asked.Load(), later)
	}

	sup.Start()

	waittest.Until(t, "octo/later claimed once started again", func() bool { return worker.asked.Load() == 2 })
}

// A large listing takes minutes, so the workers are handed the work already queued first, and the
// listing runs while they analyze it.
func TestQueuedWorkGoesToWorkersBeforeAListingIsDone(t *testing.T) {
	sup, _ := newSupervisor(t)
	worker := withHeldWorkers(t, sup)
	t.Cleanup(func() {
		close(worker.release)
		_, _ = sup.Expander.Settle(context.Background())
	})
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) {
		waittest.Until(t, "the queued repository handed to a worker while the listing runs",
			func() bool { return worker.asked.Load() == 1 })
		return 0, nil
	}

	sup.cycle(context.Background())
}

// A listing queues each account as it goes, while the standing pool waits for a slot to free or a
// round to begin, neither of which comes while the cycle is still listing: asked to, or as an account
// is queued, it claims what was queued at once.
func TestAPoolClaimsWhatAListingQueuedAtOnce(t *testing.T) {
	for name, queue := range map[string]func(*Supervisor) error{
		"when asked": func(sup *Supervisor) error {
			_, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/tool", Owner: "octo", Repo: "tool", Depth: 1}})
			sup.Expander.Poke()
			return err
		},
		"as its account is queued": func(sup *Supervisor) error {
			if queued, err := sup.QueueOwned("octo"); err != nil || queued != 1 {
				return fmt.Errorf("queued %d (%v), want octo/tool", queued, err)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			sup, s := newSupervisor(t)
			claims := &counted{Frontier: sup.Expander.Queue}
			sup.Expander.Queue = claims
			worker := &heldWorker{release: make(chan struct{})}
			sup.Expander.Remote = worker
			sup.Expander.SourcePolicy = &sourcepolicy.Policy{Read: publicSource{}, Owned: func(string) (bool, error) { return true, nil }}
			sup.Options.Round, sup.Options.Concurrency, sup.Options.Limit = time.Hour, 1, 1
			t.Cleanup(func() {
				close(worker.release)
				_, _ = sup.Expander.Settle(context.Background())
			})
			declareOwned(t, s, "octo")
			if _, err := s.InsertOwnedRepository("octo/tool"); err != nil {
				t.Fatal(err)
			}
			if err := sup.Expander.Stand(context.Background(), sup.Options); err != nil {
				t.Fatal(err)
			}
			// The pool's first look has found nothing, so nothing but what follows has it look again.
			waittest.Until(t, "the standing pool's first claim", func() bool { return claims.claims.Load() > 0 })

			if err := queue(sup); err != nil {
				t.Fatal(err)
			}

			waittest.Until(t, "the queued repository handed to a worker", func() bool { return worker.asked.Load() == 1 })
		})
	}
}
