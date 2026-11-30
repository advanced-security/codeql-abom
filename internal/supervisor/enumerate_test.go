package supervisor

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// The hole this closes: nothing in the loop re-reads the organization, so a repository created
// after the last enumeration is invisible to it however long it runs.
func TestTheFirstCycleReadsTheOrganization(t *testing.T) {
	sup, _ := newSupervisor(t)
	var calls int
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { calls++; return 0, nil }

	sup.cycle(context.Background())

	if calls != 1 {
		t.Errorf("nothing has been read yet, so the cycle must read; got %d calls", calls)
	}
}

// Re-reading every thirty seconds would spend an organization's budget on a listing that almost
// never changes between cycles.
func TestTheOrganizationIsNotReReadWithinItsPeriod(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.EnumerateEvery = time.Hour
	var calls int
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { calls++; return 0, nil }

	sup.cycle(context.Background())
	sup.cycle(context.Background())

	if calls != 1 {
		t.Errorf("the period has not elapsed, so one read; got %d", calls)
	}
}

func TestTheOrganizationIsReadAgainOnceThePeriodElapses(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.EnumerateEvery = time.Hour
	var calls int
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { calls++; return 0, nil }

	sup.cycle(context.Background())
	sup.LastEnumeratedAt = sup.now().Add(-2 * time.Hour)
	sup.cycle(context.Background())

	if calls != 2 {
		t.Errorf("the period has elapsed, so a second read; got %d", calls)
	}
}

// A build with no enumerator is every build before this one, and it has to keep expanding.
func TestACycleWithNoEnumeratorStillRuns(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.Enumerate = nil

	sup.cycle(context.Background())

	if got := sup.Status().LastError; got != "" {
		t.Errorf("a build that cannot enumerate is not a failure; got %q", got)
	}
}

// An organization that could not be read is a coverage gap, and a cycle that hid it would report
// a stale graph as current. It must be visible, and it must not stop the analysis already queued.
func TestAFailedReadIsReportedAndDoesNotStopTheCycle(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) {
		return 0, errors.New("github said no")
	}

	sup.cycle(context.Background())

	if got := sup.Status().LastError; got == "" {
		t.Error("a read that failed has to reach the reader")
	}
	// The period is still consumed, or a failing account is retried every thirty seconds forever.
	if sup.LastEnumeratedAt.IsZero() {
		t.Error("a failed attempt still counts as an attempt, or it repeats every cycle")
	}
}

// An event naming a repository no listing has named asks for its account, and waiting out the
// period left has-ghas's new repositories invisible to their own pushes. The full listing keeps
// its period, so asking for one account cannot postpone the others.
func TestAnAccountAnEventAsksForIsListedOnTheNextCycle(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.EnumerateEvery = time.Hour
	var calls []enumerate.Ask
	sup.Enumerate = func(_ context.Context, ask enumerate.Ask) (int, error) {
		calls = append(calls, ask)
		return 0, nil
	}

	sup.cycle(context.Background())
	listedAt := sup.LastEnumeratedAt
	sup.Ask(List, "has-ghas")
	sup.Ask(List, "Has-GHAS")
	sup.cycle(context.Background())
	sup.cycle(context.Background())

	if len(calls) != 2 || !calls[0].Empty() || !slices.Equal(calls[1].Owners, []string{"has-ghas"}) ||
		len(calls[1].Full)+len(calls[1].Repositories) != 0 {
		t.Errorf("reads = %+v, want every account, then has-ghas once", calls)
	}
	if !sup.LastEnumeratedAt.Equal(listedAt) {
		t.Error("listing the account an event asked for moved the period of the full listing")
	}
}

// A due listing reads every account as its marks allow, which answers an ask to list one, but not
// an ask to list one whole or to read one repository: a sweep names neither.
func TestWhatADueListingCannotAnswerIsAskedBesideIt(t *testing.T) {
	sup, _ := newSupervisor(t)
	var calls []enumerate.Ask
	sup.Enumerate = func(_ context.Context, ask enumerate.Ask) (int, error) {
		calls = append(calls, ask)
		return 0, nil
	}
	sup.Ask(List, "has-ghas")
	sup.Ask(ListWhole, "acme")
	sup.Ask(Read, "has-ghas/Test-Repo-3")
	sup.Ask(Read, "has-ghas/test-repo-3")

	sup.cycle(context.Background())
	sup.cycle(context.Background())

	want := enumerate.Ask{Full: []string{"acme"}, Repositories: []string{"has-ghas/Test-Repo-3"}}
	if len(calls) != 2 || !calls[0].Empty() || !reflect.DeepEqual(calls[1], want) {
		t.Errorf("reads = %+v, want every account, then %+v once", calls, want)
	}
}

// A declaration saved in Settings or with `own` is read on the next cycle rather than the next period.
// A sweep would not name a repository it newly includes that has not moved, so the accounts are
// listed whole, and an event's ask for one of them is not listed a second time.
func TestAChangedDeclarationListsItsAccountsWholeOnTheNextCycle(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.EnumerateEvery = time.Hour
	version := "sha256:a"
	sup.Declared = func() (string, []string, error) { return version, []string{"has-ghas", "octo"}, nil }
	var calls []enumerate.Ask
	sup.Enumerate = func(_ context.Context, ask enumerate.Ask) (int, error) {
		calls = append(calls, ask)
		return 0, nil
	}

	sup.cycle(context.Background())
	sup.cycle(context.Background())
	version = "sha256:b"
	sup.Ask(ListWhole, "Has-GHAS")
	sup.Ask(Read, "has-ghas/new")
	sup.cycle(context.Background())
	sup.cycle(context.Background())

	want := []enumerate.Ask{{}, {Full: []string{"has-ghas", "octo"}}, {Repositories: []string{"has-ghas/new"}}}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("reads = %+v, want %+v", calls, want)
	}
}

// A declaration that could not be read says nothing about whether it changed, and treating it as
// changed would list every account whole each time the read fails.
func TestAnUnreadableDeclarationIsNotAChange(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.EnumerateEvery = time.Hour
	var fail bool
	sup.Declared = func() (string, []string, error) {
		if fail {
			return "", nil, errors.New("the store is busy")
		}
		return "sha256:a", []string{"has-ghas"}, nil
	}
	var calls int
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { calls++; return 0, nil }

	sup.cycle(context.Background())
	fail = true
	sup.cycle(context.Background())
	fail = false
	sup.cycle(context.Background())

	if calls != 1 {
		t.Errorf("read %d times, want only the first: the declaration never changed", calls)
	}
}

// A new Actions advisory changes exposure with no repository changing, and the next refresh is up
// to a day away. The floor still holds: an event cannot make the loop refetch every minute.
func TestAnAdvisoryEventRefreshesOnceTheFloorAllows(t *testing.T) {
	sup, _ := newSupervisor(t)
	sup.AdvisoryMaxAge = 24 * time.Hour
	sup.AdvisoryMinInterval = 15 * time.Minute
	sup.LastAdvisoryAt = time.Now().UTC().Add(-time.Minute)
	var asked int
	sup.Advisor = func(context.Context) (int, error) {
		asked++
		return 0, nil
	}

	sup.Ask(RefreshAdvisories)
	sup.cycle(context.Background())
	if asked != 0 {
		t.Fatalf("refreshed %d times inside the floor", asked)
	}
	sup.LastAdvisoryAt = time.Now().UTC().Add(-time.Hour)
	sup.cycle(context.Background())
	sup.LastAdvisoryAt = time.Now().UTC().Add(-time.Hour)
	sup.cycle(context.Background())

	if asked != 1 {
		t.Errorf("refreshed %d times, want once past the floor and not again for the same ask", asked)
	}
}

// A resync follows a fix to whatever failed the rows chosen, and for a repository the operator owns
// that may be the declaration, the App or the token: the next cycle reads each owned repository again
// before analyzing it, and lists each chosen account whole. Where nothing enumerates, nothing is
// promised.
func TestResyncHasTheNextCycleReadWhatDecidesTheChosenRowsFirst(t *testing.T) {
	sup, s := newSupervisor(t)
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{{Owner: "octo", Kind: store.AccountOrganization, Enabled: true}},
		store.DeclaredByInterface); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"octo/mine", "other/dep"} {
		owner, repo, _ := strings.Cut(key, "/")
		if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, depth, status, score, enqueued_at)
			VALUES (?, ?, ?, 1, 'done', 1, '2026-01-01')`, key, owner, repo); err != nil {
			t.Fatal(err)
		}
	}
	chosen := []store.NodeRef{{NodeKey: "octo/mine"}, {NodeKey: "other/dep"}}

	sup.Enumerate = nil
	got, err := sup.Resync(chosen[:1], []string{"octo"})
	if err != nil {
		t.Fatalf("Resync: %v", err)
	}
	if len(got.Reread)+len(got.Relisted) != 0 || !askedToRead(sup).Empty() {
		t.Errorf("with nothing to enumerate, resync promised reads: %+v", got)
	}

	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { return 0, nil }
	got, err = sup.Resync(chosen, []string{"octo"})
	if err != nil {
		t.Fatalf("Resync: %v", err)
	}
	if got.Requeued != 1 || got.Queued != 1 || got.Expedited != 2 {
		t.Errorf("resync = %+v, want other/dep put back and both run next", got)
	}
	want := enumerate.Ask{Full: []string{"octo"}, Repositories: []string{"octo/mine"}}
	if !slices.Equal(got.Reread, want.Repositories) || !slices.Equal(got.Relisted, want.Full) {
		t.Errorf("resync says it rereads %v and relists %v, want %+v", got.Reread, got.Relisted, want)
	}
	if ask := askedToRead(sup); !reflect.DeepEqual(ask, want) {
		t.Errorf("the next cycle reads %+v, want %+v", ask, want)
	}
}

// A resync follows a fix the next cycle reads first, so a row waiting on that read is claimed by no
// worker, a standing pool's or the cycle's own, until it has been read; a row nothing reads runs at
// once.
func TestAResyncedRowWaitingOnAReadIsClaimedOnlyOnceItHasBeenRead(t *testing.T) {
	sup, s := newSupervisor(t)
	resyncFixture(t, s)
	sup.LastEnumeratedAt = time.Now()
	var claimedDuringRead []string
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) {
		claimedDuringRead = claimedKeys(t, sup)
		return 0, nil
	}

	if _, err := sup.Resync([]store.NodeRef{{NodeKey: "octo/mine"}, {NodeKey: "other/dep"}}, nil); err != nil {
		t.Fatalf("Resync: %v", err)
	}
	if got := claimedKeys(t, sup); !slices.Equal(got, []string{"other/dep"}) {
		t.Errorf("claimed %v before the cycle read octo/mine, want only other/dep", got)
	}
	sup.readOrganization(context.Background())
	if len(claimedDuringRead) != 0 {
		t.Errorf("claimed %v while octo/mine was being read", claimedDuringRead)
	}
	if got := claimedKeys(t, sup); !slices.Equal(got, []string{"octo/mine"}) {
		t.Errorf("claimed %v once octo/mine was read, want it", got)
	}
}

// A hold has a ceiling, so a resync whose reads were never asked, as after a restart, does not hold
// its rows for ever. Paused past it, the next cycle renews the hold before its pool claims anything.
func TestAResyncHoldThatLapsedWhilePausedIsRenewedBeforeTheNextCycleClaims(t *testing.T) {
	sup, s := newSupervisor(t)
	resyncFixture(t, s)
	sup.LastEnumeratedAt = time.Now()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sup.Now = func() time.Time { return now }
	sup.Queue.(*store.Queue).Now = func() time.Time { return now }
	sup.Enumerate = func(context.Context, enumerate.Ask) (int, error) { return 0, nil }

	if _, err := sup.Resync([]store.NodeRef{{NodeKey: "octo/mine"}}, nil); err != nil {
		t.Fatalf("Resync: %v", err)
	}
	now = now.Add(ResyncHoldFor + time.Minute)
	sup.holdResynced()
	if got := claimedKeys(t, sup); len(got) != 0 {
		t.Errorf("claimed %v at the next cycle's start, before octo/mine was read", got)
	}
	sup.readOrganization(context.Background())
	if got := claimedKeys(t, sup); !slices.Equal(got, []string{"octo/mine"}) {
		t.Errorf("claimed %v once octo/mine was read, want it", got)
	}
}

// resyncFixture declares octo and settles one row it owns and one dependency nothing declares.
func resyncFixture(t *testing.T, s *store.Store) {
	t.Helper()
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{{Owner: "octo", Kind: store.AccountOrganization, Enabled: true}},
		store.DeclaredByInterface); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"octo/mine", "other/dep"} {
		owner, repo, _ := strings.Cut(key, "/")
		if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, depth, status, score, enqueued_at)
			VALUES (?, ?, ?, 1, 'done', 1, '2026-01-01')`, key, owner, repo); err != nil {
			t.Fatal(err)
		}
	}
}

// claimedKeys claims what a worker could now, and names it.
func claimedKeys(t *testing.T, sup *Supervisor) []string {
	t.Helper()
	items, err := sup.Queue.Claim(10)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	keys := []string{}
	for _, it := range items {
		keys = append(keys, it.NodeKey)
	}
	slices.Sort(keys)
	return keys
}

// What each listed repository protects is read beside the loop rather than before its queue, so
// the loop runs the reader, and the status says how many wait: a crawl analyzing while they are
// read must not read as one that has read them.
func TestTheLoopReadsWhatAListingHandedOverWhileItRuns(t *testing.T) {
	sup, s := newSupervisor(t)
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "octo", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"octo/app", "octo/lib"} {
		if _, err := s.InsertOwnedRepository(name); err != nil {
			t.Fatal(err)
		}
	}
	reading, release := make(chan string, 2), make(chan struct{})
	sup.Readings = &enumerate.Readings{Store: s,
		Branches: func(_ context.Context, repository string) ([]string, error) {
			reading <- repository
			<-release
			return nil, nil
		}}
	sup.Readings.Add([]string{"octo/app"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sup.Run(ctx) }()

	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		t.Fatal("a running loop never read what a listing handed over")
	}
	sup.Readings.Add([]string{"octo/lib"})
	if got := sup.Status().Readings; got == nil || got.Pending != 1 {
		t.Errorf("status reports readings %+v while octo/lib waits; want 1 pending", got)
	}
	close(release)
}

// askedToRead takes what the next cycle was asked to list and read.
func askedToRead(sup *Supervisor) enumerate.Ask {
	return enumerate.Ask{Owners: sup.taken(List), Full: sup.taken(ListWhole), Repositories: sup.taken(Read)}
}
