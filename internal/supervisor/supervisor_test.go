package supervisor

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/graph"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// newSupervisor builds a loop whose expansion claims nothing, so a cycle exercises everything
// around the analysis without a clone, a database build or a network call.
func newSupervisor(t *testing.T) (*Supervisor, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	q := &store.Queue{Store: s, FrontierOptions: store.FrontierOptions{MaxDepth: 5}}
	return &Supervisor{
		Store:    s,
		Queue:    q,
		Expander: &expand.Expander{Queue: q, Store: s},
		Builder:  &graph.Builder{Store: s},
		Options:  expand.Options{QueryPath: "unused.ql", WorkDir: t.TempDir(), Limit: 0},
	}, s
}

// A crawl nobody started is no reason to read as paused (an interruption) or to keep showing reach
// nobody measured.
func TestALoopNobodyStartedStaysStoppedButStillMeasuresReach(t *testing.T) {
	sup, s := newSupervisor(t)
	if got := sup.Status().State; got != StateStopped {
		t.Errorf("state = %q before Run, want %q", got, StateStopped)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = sup.Run(ctx) }()

	waittest.Until(t, "reach measured while the crawl was stopped", func() bool {
		version, err := s.GraphVersion()
		return err == nil && version.ReachRecomputedAt != ""
	})
	if got := sup.Status().State; got != StateStopped {
		t.Errorf("state = %q; measuring reach is not starting the crawl", got)
	}
}

// What Start will spend, and why code scanning is not asked, are readable before it is spent.
func TestStatusSaysWhatStartingWillSpend(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.Options.Concurrency = 4
	sup.Options.Limit = 20
	sup.Expander.CodeScanningOff = "this server was started with --code-scanning-reuse=false"

	got := sup.Status()
	if got.Concurrency != 4 || got.ClaimsPerCycle != 20 || got.WorkDir == "" {
		t.Errorf("status = %+v, want the concurrency, claim budget and scratch directory", got)
	}
	if got.CodeScanningUnasked != sup.Expander.CodeScanningOff {
		t.Errorf("status says %q about code scanning, want %q", got.CodeScanningUnasked, sup.Expander.CodeScanningOff)
	}
}

// A missing CodeQL CLI is answered with the command that installs it, and the answer clears once fixed.
func TestStartRefusesAndExplainsWhenPreflightFailsUntilItIsFixed(t *testing.T) {
	sup, _ := newSupervisor(t)
	failing := true
	sup.Preflight = func() *Problem {
		if failing {
			return &Problem{Reason: "codeql is not on PATH", Remedy: "install the CodeQL CLI"}
		}
		return nil
	}

	problem := sup.Start()
	if problem == nil || problem.Remedy == "" {
		t.Fatalf("Start = %+v, want a refusal with a remedy", problem)
	}
	if sup.Status().Problem == nil {
		t.Error("the problem is not visible in the status the interface reads")
	}
	if sup.isRunning() {
		t.Error("marked itself running despite refusing to start")
	}

	failing = false
	if problem := sup.Start(); problem != nil {
		t.Fatalf("still refusing after the problem was fixed: %+v", problem)
	}
	if sup.Status().Problem != nil {
		t.Error("status still reports a problem that no longer applies")
	}
}

// Reach that has never been measured is the one case no threshold should defer.
func TestACycleMeasuresReachThatWasNeverMeasured(t *testing.T) {
	sup, s := newSupervisor(t)

	sup.cycle(context.Background())

	version, err := s.GraphVersion()
	if err != nil {
		t.Fatalf("GraphVersion: %v", err)
	}
	if version.Generation == 0 {
		t.Fatal("a cycle recorded no generation, so no client can tell the graph moved")
	}
	if version.ReachRecomputedAt == "" {
		t.Error("reach was never measured and the cycle did not measure it")
	}
}

// claimOne queues and claims octo/tool, as a process that then died would leave it.
func claimOne(t *testing.T, sup *Supervisor) {
	t.Helper()
	if _, err := sup.Queue.Enqueue([]store.Item{{NodeKey: "octo/tool", Owner: "octo", Repo: "tool", Depth: 1}}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := sup.Queue.Claim(1); err != nil {
		t.Fatalf("Claim: %v", err)
	}
}

// The loop is the only thing that can hand back work an interrupted run left claimed.
func TestACycleReturnsAbandonedClaimsToTheQueue(t *testing.T) {
	sup, s := newSupervisor(t)
	claimOne(t, sup)

	sup.Lease = time.Hour
	sup.Now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	sup.Queue.(*store.Queue).Now = sup.Now
	sup.cycle(context.Background())

	if got := statusOfTool(t, s); got != store.StatusPending {
		t.Errorf("status = %q, want the abandoned claim back in the queue", got)
	}
	if sup.Status().Reclaimed != 1 {
		t.Errorf("Reclaimed = %d, want 1", sup.Status().Reclaimed)
	}
}

// A claim surviving process start cannot belong to a live worker (the store admits one writer), so
// waiting out the lease would leave the interface reporting work in flight that nothing is doing.
func TestTheFirstCycleReclaimsClaimsLeftByAPreviousProcess(t *testing.T) {
	sup, s := newSupervisor(t)
	claimOne(t, sup)

	sup.Lease = time.Hour
	sup.cycle(context.Background())

	if got := statusOfTool(t, s); got != store.StatusPending {
		t.Errorf("status = %q, want a claim from a previous process handed straight back", got)
	}
}

// The startup sweep must not then confiscate the work this process is doing itself.
func TestLaterCyclesLeaveFreshClaimsAlone(t *testing.T) {
	sup, s := newSupervisor(t)
	sup.Lease = time.Hour
	sup.cycle(context.Background())

	claimOne(t, sup)
	sup.cycle(context.Background())

	if got := statusOfTool(t, s); got != store.StatusRunning {
		t.Errorf("status = %q, want a claim inside the lease left in flight", got)
	}
}

// A queue whose only work is waiting on a retry is neither polled tighter than the interval nor
// treated as empty.
func TestTheLoopWaitsForWorkRatherThanSpinning(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.Interval = time.Minute
	now := time.Now().UTC()
	sup.Now = func() time.Time { return now }

	if wait := sup.waitFor(now.Add(10*time.Second), true); wait != 10*time.Second {
		t.Errorf("wait = %v, want the time until the next retry", wait)
	}
	if wait := sup.waitFor(now.Add(time.Hour), true); wait != time.Minute {
		t.Errorf("wait = %v, want the interval to cap a distant retry", wait)
	}
	if wait := sup.waitFor(time.Time{}, false); wait != time.Minute {
		t.Errorf("wait = %v, want the interval when nothing is pending", wait)
	}
}

// Status holds only the latest error, so a failure that resolves itself is lost unless logged when it happened.
func TestFailuresAreWrittenDownAndNotOnlyHeld(t *testing.T) {
	sup, _ := newSupervisor(t)
	var log bytes.Buffer
	sup.Log = &log

	sup.fail("cloning a dependency", errors.New("network unreachable"))

	if !strings.Contains(log.String(), "network unreachable") {
		t.Errorf("log = %q, want the failure recorded", log.String())
	}
	if !strings.Contains(log.String(), "cloning a dependency") {
		t.Errorf("log = %q, want what was being attempted", log.String())
	}
}

// A dependency discovered today is checked against a set fetched before it existed unless refreshed.
func TestRefreshingAdvisoriesRecordsWhatItFound(t *testing.T) {
	sup, _ := newSupervisor(t)
	var log bytes.Buffer
	sup.Log = &log
	var asked int
	sup.Advisor = func(context.Context) (int, error) {
		asked++
		return 3, nil
	}

	sup.refreshAdvisories(context.Background())

	if asked != 1 {
		t.Errorf("advisor asked %d times, want once", asked)
	}
	if !strings.Contains(log.String(), "3 advisories") {
		t.Errorf("log = %q, want what the refresh found", log.String())
	}
}

// A drained queue never re-enqueues, so the pass allowed to lower a classification has to be
// reached from the loop; and an unchanged pass stays silent or a settled corpus logs a line a minute.
func TestADrainedCycleReclassifiesWhatIsAlreadyQueued(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed int
		want    string
	}{{"changed", 7, "reclassified 7 dependencies"}, {"unchanged", 0, ""}} {
		t.Run(tc.name, func(t *testing.T) {
			sup, _ := newSupervisor(t)
			var log bytes.Buffer
			sup.Log = &log
			sup.Reclassifier = func() (int, error) { return tc.changed, nil }

			sup.cycle(context.Background())

			if tc.want == "" && strings.Contains(log.String(), "reclassified") {
				t.Errorf("log = %q, want nothing said about an unchanged classification", log.String())
			}
			if !strings.Contains(log.String(), tc.want) {
				t.Errorf("log = %q, want %q", log.String(), tc.want)
			}
		})
	}
}

// A failure must not stop dependencies being analyzed, and is written down for whoever looks later.
func TestAFailedAdvisoryRefreshDoesNotStopTheCycle(t *testing.T) {
	sup, _ := newSupervisor(t)
	var log bytes.Buffer
	sup.Log = &log
	sup.Advisor = func(context.Context) (int, error) {
		return 0, errors.New("rate limit exhausted")
	}

	sup.refreshAdvisories(context.Background())

	if sup.Status().LastError == "" {
		t.Error("a failed refresh left no trace at all")
	}
	if !strings.Contains(log.String(), "rate limit exhausted") {
		t.Errorf("log does not say why the refresh failed: %q", log.String())
	}
}

// The advisory question is re-asked only when it changed: unauthenticated, GitHub allows 60 an hour.
func TestAdvisoryRefreshIsDueOnlyWhenTheQuestionChanged(t *testing.T) {
	const floor, ceiling = 15 * time.Minute, 6 * time.Hour
	for _, tc := range []struct {
		name     string
		ingested bool
		age      time.Duration
		want     bool
	}{
		{"idle and fresh", false, time.Minute, false},
		{"idle and inside the ceiling", false, ceiling - time.Minute, false},
		{"idle and past the ceiling", false, ceiling, true},
		{"arrival inside the floor", true, time.Minute, false},
		{"arrival past the floor", true, time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup, _ := newSupervisor(t)
			sup.Advisor = func(context.Context) (int, error) { return 0, nil }
			sup.AdvisoryMinInterval, sup.AdvisoryMaxAge = floor, ceiling
			sup.LastAdvisoryAt = time.Now().UTC().Add(-tc.age)

			if got := sup.advisoryRefreshDue(tc.ingested); got != tc.want {
				t.Errorf("advisoryRefreshDue(ingested=%v) at age %v = %v, want %v", tc.ingested, tc.age, got, tc.want)
			}
		})
	}
}

// Advisories are matched against packages by name, so on a drained queue a stale set is refreshed
// by the cycle itself, and a fresh one is left alone.
func TestACycleRefreshesAStaleAdvisorySetOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		age  time.Duration
		want int
	}{"stale": {24 * time.Hour, 1}, "fresh": {time.Minute, 0}} {
		t.Run(name, func(t *testing.T) {
			sup, _ := newSupervisor(t)
			sup.AdvisoryMaxAge = 6 * time.Hour
			sup.LastAdvisoryAt = time.Now().UTC().Add(-tc.age)
			var asked int
			sup.Advisor = func(context.Context) (int, error) {
				asked++
				return 0, nil
			}

			sup.cycle(context.Background())

			if asked != tc.want {
				t.Errorf("advisor asked %d times with the set %v old, want %d", asked, tc.age, tc.want)
			}
		})
	}
}

// A loop waiting on a retry hours away would otherwise bury the one line that matters.
func TestAnIdleCycleIsNotLogged(t *testing.T) {
	sup, _ := newSupervisor(t)
	var log bytes.Buffer
	sup.Log = &log

	sup.cycle(context.Background())
	// The first cycle measures reach, which is worth a line; nothing after it is.
	before := log.Len()
	sup.cycle(context.Background())

	if log.Len() != before {
		t.Errorf("a cycle with nothing to do logged %q", log.String()[before:])
	}
}

// A pause lands between cycles, so work in flight finishes: that reads as "pausing", and as
// "paused" only once the cycle ends.
func TestPausingIsVisibleWhileWorkInFlightFinishes(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.mu.Lock()
	sup.started, sup.running, sup.status.State = true, true, StateWorking
	sup.mu.Unlock()

	sup.Pause()

	if got := sup.Status().State; got != StatePausing {
		t.Errorf("state = %q while a cycle is still running, want %q", got, StatePausing)
	}

	sup.mu.Lock()
	sup.running, sup.everStarted = false, true
	sup.mu.Unlock()
	if got := sup.restingState(); got != StatePaused {
		t.Errorf("resting state = %q once the cycle ended, want %q", got, StatePaused)
	}
}

func TestStartingAndPausingAreRecorded(t *testing.T) {
	sup, _ := newSupervisor(t)
	var log bytes.Buffer
	sup.Log = &log

	sup.Start()
	sup.Pause()

	if !strings.Contains(log.String(), "started") || !strings.Contains(log.String(), "paused") {
		t.Errorf("log = %q, want both transitions", log.String())
	}
}

// Cancellation is how this ends, so it must not be reported as a failure.
func TestRunReturnsCleanlyWhenCanceled(t *testing.T) {
	sup, _ := newSupervisor(t)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()
	sup.Start()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v on cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was canceled")
	}
	if got := sup.Status().State; got != StateStopped {
		t.Errorf("state = %q after stopping, want %q", got, StateStopped)
	}
}
