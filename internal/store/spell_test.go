package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
)

// spellOf reads when a row's current or last spell began and what began it.
func spellOf(t *testing.T, s *Store, k Key) (time.Time, string) {
	t.Helper()
	var since, via sql.NullString
	if err := s.DB().QueryRow(`SELECT pending_since, pending_via FROM abom_frontier WHERE node_key = ? AND ref = ?`,
		k.NodeKey, k.Ref).Scan(&since, &via); err != nil {
		t.Fatalf("reading the spell of %s@%s: %v", k.NodeKey, k.Ref, err)
	}
	if !since.Valid {
		return time.Time{}, via.String
	}
	at, err := time.Parse(time.RFC3339Nano, since.String)
	if err != nil {
		t.Fatalf("the spell of %s@%s began at %q: %v", k.NodeKey, k.Ref, since.String, err)
	}
	return at, via.String
}

func family(t *testing.T, name string, labels ...string) (count, sum float64) {
	s := telemetrytest.Read(t, name, labels...)
	return s.Value, s.Sum
}

type clock struct{ now time.Time }

// declareOcto declares the octo account owned, which is what puts a repository's protected branches
// in the queue.
func declareOcto(t *testing.T, s *Store) {
	t.Helper()
	if err := s.DeclareOwnedScope(context.Background(), []DeclaredAccount{{Owner: "octo", Kind: AccountOrganization, Enabled: true}},
		DeclaredByInterface); err != nil {
		t.Fatal(err)
	}
}

func (c *clock) tick(d time.Duration) { c.now = c.now.Add(d) }

// How long a change waits to be analyzed is the time from when ABOM learned of it to when its row
// settled, through every claim and retry in between. A retry that restarted the clock would make a
// crawl failing half its attempts look as current as one failing none.
func TestASpellRunsFromWhatBeganItToTheSettleThatEndedIt(t *testing.T) {
	s := newTestStore(t)
	c := &clock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	q := s.Frontier(FrontierOptions{Now: func() time.Time { return c.now }})
	k := Key{NodeKey: "octo/lib", Ref: "v1"}
	arrived, _ := family(t, "abom_changes_arrived_total", "via", ViaNew)
	settled, lag := family(t, "abom_change_lag_seconds", "tier", TierDirect, "via", ViaNew, "outcome", OutcomeAnalyzed)

	began := c.now
	if _, err := q.Enqueue([]Item{{NodeKey: k.NodeKey, Ref: k.Ref, Owner: "octo", Repo: "lib", Depth: 1}}); err != nil {
		t.Fatal(err)
	}
	if since, via := spellOf(t, s, k); !since.Equal(began) || via != ViaNew {
		t.Fatalf("a new row's spell began at %v by %q, want %v by %q", since, via, began, ViaNew)
	}
	c.tick(time.Minute)
	if _, err := q.Claim(1); err != nil {
		t.Fatal(err)
	}
	c.tick(time.Minute)
	if err := q.Fail(k, "the clone timed out"); err != nil {
		t.Fatal(err)
	}
	c.tick(10 * time.Minute)
	if got, err := q.Claim(1); err != nil || len(got) != 1 {
		t.Fatalf("claiming the retry: %v, %v", got, err)
	}
	if since, _ := spellOf(t, s, k); !since.Equal(began) {
		t.Fatalf("a retry moved the spell's start to %v, want %v", since, began)
	}
	c.tick(time.Minute)
	if err := q.Complete(k, Resolution{Ref: "v1", SHA: "abc"}); err != nil {
		t.Fatal(err)
	}

	if got, _ := family(t, "abom_changes_arrived_total", "via", ViaNew); got-arrived != 1 {
		t.Errorf("new spells begun rose by %v, want 1", got-arrived)
	}
	n, sum := family(t, "abom_change_lag_seconds", "tier", TierDirect, "via", ViaNew, "outcome", OutcomeAnalyzed)
	if n-settled != 1 || sum-lag != (13*time.Minute).Seconds() {
		t.Errorf("settled %v spells taking %vs, want 1 taking the 780s from queueing to settling", n-settled, sum-lag)
	}

	c.tick(time.Hour)
	moved := c.now
	polled, _ := family(t, "abom_changes_arrived_total", "via", ViaPoll)
	if err := q.MarkStale(k, "def", Cause{Via: ViaPoll}); err != nil {
		t.Fatal(err)
	}
	if since, via := spellOf(t, s, k); !since.Equal(moved) || via != ViaPoll {
		t.Fatalf("a polled move began a spell at %v by %q, want %v by %q", since, via, moved, ViaPoll)
	}
	if got, _ := family(t, "abom_changes_arrived_total", "via", ViaPoll); got-polled != 1 {
		t.Errorf("polled spells begun rose by %v, want 1", got-polled)
	}
	c.tick(5 * time.Minute)
	if _, err := q.Claim(1); err != nil {
		t.Fatal(err)
	}
	pollSettled, pollLag := family(t, "abom_change_lag_seconds", "tier", TierDirect, "via", ViaPoll, "outcome", OutcomeAnalyzed)
	if err := q.Complete(k, Resolution{Ref: "v1", SHA: "def"}); err != nil {
		t.Fatal(err)
	}
	if n, sum := family(t, "abom_change_lag_seconds", "tier", TierDirect, "via", ViaPoll, "outcome", OutcomeAnalyzed); n-pollSettled != 1 || sum-pollLag != 300 {
		t.Errorf("the polled spell settled %v times taking %vs, want once taking 300s", n-pollSettled, sum-pollLag)
	}
}

// ABOM learned of a push when the delivery arrived, however long the delivery then waited behind
// others or behind an analysis already running. A spell dated from when it was handled would hide
// exactly the backlog a saturated crawl builds.
func TestAnEventsSpellBeginsWhenItsDeliveryWasReceived(t *testing.T) {
	s := newTestStore(t)
	c := &clock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	q := s.Frontier(FrontierOptions{Now: func() time.Time { return c.now }})
	k := Key{NodeKey: "octo/app", Ref: ""}
	queueRow(t, s, k.NodeKey, StatusDone, 0)
	received := c.now.Add(-90 * time.Second)

	if err := q.MarkStale(k, "abc", Cause{Via: ViaEvent, At: received}); err != nil {
		t.Fatal(err)
	}

	if since, via := spellOf(t, s, k); !since.Equal(received) || via != ViaEvent {
		t.Errorf("the push's spell began at %v by %q, want when its delivery was received, %v, by %q",
			since, via, received, ViaEvent)
	}
}

// A second change to a row already waiting is analyzed by the same claim, since the claim reads the
// reference when it runs. It joins the spell rather than restarting it, or the oldest wait would vanish
// behind every push that followed it.
func TestAChangeToARowAlreadyWaitingJoinsItsSpell(t *testing.T) {
	s := newTestStore(t)
	c := &clock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	q := s.Frontier(FrontierOptions{Now: func() time.Time { return c.now }})
	waiting, running := Key{NodeKey: "octo/waiting"}, Key{NodeKey: "octo/running"}
	began := c.now
	if _, err := q.Enqueue([]Item{
		{NodeKey: waiting.NodeKey, Owner: "octo", Repo: "waiting", Depth: 1},
		{NodeKey: running.NodeKey, Owner: "octo", Repo: "running", Depth: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE abom_frontier SET status = 'running' WHERE node_key = ?`, running.NodeKey); err != nil {
		t.Fatal(err)
	}
	events, _ := family(t, "abom_changes_arrived_total", "via", ViaEvent)
	c.tick(time.Minute)

	for _, k := range []Key{waiting, running} {
		if err := q.MarkStale(k, "abc", Cause{Via: ViaEvent, At: c.now}); err != nil {
			t.Fatal(err)
		}
		if since, via := spellOf(t, s, k); !since.Equal(began) || via != ViaNew {
			t.Errorf("a push to %s, already in a spell, moved it to %v by %q; want it kept at %v by %q",
				k.NodeKey, since, via, began, ViaNew)
		}
	}
	if got, _ := family(t, "abom_changes_arrived_total", "via", ViaEvent); got != events {
		t.Errorf("pushes to rows already waiting began %v spells, want none", got-events)
	}
}

// Reobserve chooses its rows before it puts any back, so a delivery can queue one of them in between.
// That row waits once, in the spell the delivery began: the reobserve finds it no longer analyzed and
// counts no arrival for it, or arrivals would outrun settles and the backlog read as growing.
func TestARowADeliveryQueuedWhileReobserveChoseItArrivesOnce(t *testing.T) {
	s := newTestStore(t)
	analyzedBeforeContent(t, s, "octo/g", 3, 1, "aaaa", "bbbb")
	q := s.Frontier(FrontierOptions{})
	reobserved, _ := family(t, "abom_changes_arrived_total", "via", ViaReobserve)
	delivered, _ := family(t, "abom_changes_arrived_total", "via", ViaEvent)
	raced := Key{NodeKey: "octo/g", Ref: "v1"}
	queued := false

	got, err := s.ReobserveInside(100, func(string) bool {
		if !queued {
			queued = true
			if err := q.MarkStale(raced, "cccc", Cause{Via: ViaEvent}); err != nil {
				t.Fatal(err)
			}
		}
		return true
	})

	if err != nil {
		t.Fatal(err)
	}
	if got.Requeued != 1 {
		t.Errorf("Reobserve put back %d rows, want the 1 nothing else had queued", got.Requeued)
	}
	if n, _ := family(t, "abom_changes_arrived_total", "via", ViaReobserve); n-reobserved != 1 {
		t.Errorf("%v arrivals counted for reobserving, want 1", n-reobserved)
	}
	if n, _ := family(t, "abom_changes_arrived_total", "via", ViaEvent); n-delivered != 1 {
		t.Errorf("%v arrivals counted for the delivery, want 1", n-delivered)
	}
	if _, via := spellOf(t, s, raced); via != ViaEvent {
		t.Errorf("the row the delivery queued waits in a spell begun by %q, want %q", via, ViaEvent)
	}
}

// Every way a row goes back into the queue names what sent it there and when, so no row waits with a
// start nobody recorded: a requeue that forgot would read as work that has waited since the epoch, or
// as no wait at all.
func TestEveryWayBackIntoTheQueueNamesWhatBeganTheSpell(t *testing.T) {
	s := newTestStore(t)
	row := func(key, owner, repo, status string, depth int, sha string) Key {
		t.Helper()
		if _, err := s.DB().Exec(`INSERT INTO abom_frontier
			(node_key, ref, owner, repo, depth, status, score, enqueued_at, completed_at, resolved_sha, analyzed_ref, reason)
			VALUES (?, '', ?, ?, ?, ?, 1, '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z', NULLIF(?, ''), 'main',
			        CASE WHEN ? = 'unavailable' THEN 'remote: Repository not found.' END)`,
			key, owner, repo, depth, status, sha, status); err != nil {
			t.Fatal(err)
		}
		return Key{NodeKey: key}
	}
	// Each path puts rows back on the wall clock, so a spell must begin between the call and its return.
	var before time.Time
	arrivals := map[string]float64{}
	for _, via := range []string{ViaResync, ViaReanalyze, ViaReconsider, ViaReobserve, ViaNew} {
		arrivals[via], _ = family(t, "abom_changes_arrived_total", "via", via)
	}
	expect := func(what string, want string, keys ...Key) {
		t.Helper()
		after := time.Now().UTC()
		if got, _ := family(t, "abom_changes_arrived_total", "via", want); got-arrivals[want] != float64(len(keys)) {
			t.Errorf("%s counted %v spells begun by %q, want %d", what, got-arrivals[want], want, len(keys))
		}
		arrivals[want], _ = family(t, "abom_changes_arrived_total", "via", want)
		for _, k := range keys {
			since, via := spellOf(t, s, k)
			if via != want || since.Before(before) || since.After(after) {
				t.Errorf("%s left %s in a spell begun at %v by %q, want between %v and %v by %q",
					what, k.NodeKey, since, via, before, after, want)
			}
		}
	}

	byRepository := row("octo/a", "octo", "a", StatusDone, 1, "")
	nothing := row("octo/a/sub", "octo", "a", StatusNothing, 1, "")
	gone := row("octo/a/gone", "octo", "a", StatusUnavailable, 1, "")
	before = time.Now().UTC()
	if _, err := s.RequeueRepository("octo/a"); err != nil {
		t.Fatal(err)
	}
	expect("requeueing a repository", ViaResync, byRepository, nothing, gone)

	tiered := row("octo/b", "octo", "b", StatusDone, 1, "")
	before = time.Now().UTC()
	if _, err := s.RequeueTier(TierDirect); err != nil {
		t.Fatal(err)
	}
	expect("requeueing a tier", ViaResync, tiered)

	stale := row("octo/c", "octo", "c", StatusDone, 3, "")
	before = time.Now().UTC()
	if _, err := s.RequeueStale("2.99.0", []string{"sha256:new"}); err != nil {
		t.Fatal(err)
	}
	expect("requeueing what newer queries have not analyzed", ViaReanalyze, stale)

	chosen := row("octo/d", "octo", "d", StatusDone, 3, "")
	before = time.Now().UTC()
	if _, err := s.ResyncRows([]NodeRef{{NodeKey: chosen.NodeKey}}); err != nil {
		t.Fatal(err)
	}
	expect("resyncing chosen rows", ViaResync, chosen)

	retried := row("octo/e", "octo", "e", StatusUnavailable, 3, "")
	before = time.Now().UTC()
	if _, err := s.RetryUnavailable(); err != nil {
		t.Fatal(err)
	}
	expect("retrying what was unavailable", ViaResync, retried)

	reconsidered := row("octo/f", "octo", "f", StatusUnavailable, 3, "")
	before = time.Now().UTC()
	if _, err := s.ReconsiderUnavailable(func(u UnavailableRow) bool { return u.NodeKey == reconsidered.NodeKey }); err != nil {
		t.Fatal(err)
	}
	expect("reconsidering an unavailable answer", ViaReconsider, reconsidered)

	analyzedBeforeContent(t, s, "octo/g", 3, 1, "aaaa", "bbbb")
	before = time.Now().UTC()
	if got, err := s.Reobserve(100); err != nil || got.Requeued != 2 {
		t.Fatalf("Reobserve = %+v, %v; want both commits nothing recorded the declarations of put back", got, err)
	}
	expect("reobserving a commit", ViaReobserve, Key{NodeKey: "octo/g", Ref: "v1"}, Key{NodeKey: "octo/g", Ref: "v2"})

	declareOcto(t, s)
	if _, err := s.DB().Exec(`INSERT INTO repository (repository_full_name, origin, default_branch) VALUES ('octo/h', 'seed', 'main')`); err != nil {
		t.Fatal(err)
	}
	before = time.Now().UTC()
	if _, err := s.SetProtectedBranches("octo/h", []string{"release"}); err != nil {
		t.Fatal(err)
	}
	expect("queueing a protected branch", ViaNew, Key{NodeKey: "octo/h", Ref: "release"})

	var unstarted int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM abom_frontier
		WHERE status IN ('pending', 'running') AND (pending_since IS NULL OR pending_via IS NULL)`).Scan(&unstarted); err != nil {
		t.Fatal(err)
	}
	if unstarted != 0 {
		t.Errorf("%d rows wait in the queue with no recorded start", unstarted)
	}
}

// A row taken out of the queue while it waited ends its spell as withdrawn, so arrivals less
// settles still counts what is waiting rather than drifting by every row a prune removed.
func TestARowWithdrawnWhileWaitingEndsItsSpell(t *testing.T) {
	s := newTestStore(t)
	declareOcto(t, s)
	if _, err := s.DB().Exec(`INSERT INTO repository (repository_full_name, origin, default_branch) VALUES ('octo/h', 'seed', 'main')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProtectedBranches("octo/h", []string{"release"}); err != nil {
		t.Fatal(err)
	}
	withdrawn, _ := family(t, "abom_changes_settled_total", "via", ViaNew, "outcome", telemetry.Withdrawn)
	timed, _ := family(t, "abom_change_lag_seconds", "via", ViaNew, "outcome", telemetry.Withdrawn)

	if _, err := s.SetProtectedBranches("octo/h", nil); err != nil {
		t.Fatal(err)
	}

	if got, _ := family(t, "abom_changes_settled_total", "via", ViaNew, "outcome", telemetry.Withdrawn); got-withdrawn != 1 {
		t.Errorf("withdrawing a waiting branch ended %v spells, want 1", got-withdrawn)
	}
	// It ran to no analysis, so how long it waited is no lag to report.
	if got, _ := family(t, "abom_change_lag_seconds", "via", ViaNew, "outcome", telemetry.Withdrawn); got != timed {
		t.Errorf("a withdrawn spell was timed as lag %v times", got-timed)
	}
}

// A settle ends a spell only when the row was waiting in one. The sweep finding an analyzed reference
// gone settles a row that was not waiting, and counting that as a spell ended would let settles run
// ahead of arrivals, so the backlog they imply would fall below what is queued.
func TestSettlingARowThatWasNotWaitingEndsNoSpell(t *testing.T) {
	s := newTestStore(t)
	q := s.Frontier(FrontierOptions{})
	queueRow(t, s, "octo/done", StatusDone, 0)
	ended, _ := family(t, "abom_changes_settled_total", "outcome", OutcomeUnavailable)

	if err := q.Unavailable(Key{NodeKey: "octo/done"}, "remote: Repository not found."); err != nil {
		t.Fatal(err)
	}

	if got, _ := family(t, "abom_changes_settled_total", "outcome", OutcomeUnavailable); got != ended {
		t.Errorf("settling a row nothing waited on ended %v spells, want none", got-ended)
	}
}

// A reference that names no repository is settled the moment it is queued: nothing waits on it, so it
// begins no spell and counts as no arrival.
func TestAReferenceNamingNoRepositoryBeginsNoSpell(t *testing.T) {
	s := newTestStore(t)
	q := s.Frontier(FrontierOptions{})
	arrived, _ := family(t, "abom_changes_arrived_total", "via", ViaNew)

	if _, err := q.Enqueue([]Item{{NodeKey: "${{ github.repository }}/setup", Owner: "${{ github.repository }}", Repo: "setup", Depth: 1}}); err != nil {
		t.Fatal(err)
	}

	if got, _ := family(t, "abom_changes_arrived_total", "via", ViaNew); got != arrived {
		t.Errorf("queueing a reference that names no repository began %v spells, want none", got-arrived)
	}
	if since, via := spellOf(t, s, Key{NodeKey: "${{ github.repository }}/setup"}); !since.IsZero() || via != "" {
		t.Errorf("it carries a spell begun at %v by %q, want none", since, via)
	}
}

// The store has one connection, so work waiting for it is the single writer showing as the
// bottleneck. A store opened to be measured serves its connection pool's waits under the name given;
// one opened for anything else serves nothing.
func TestAMeasuredStoreServesWhatWaitsForItsConnection(t *testing.T) {
	dir := t.TempDir()
	measured, err := OpenBackend(dir+"/measured.db", Options{Measured: "test-measured"})
	if err != nil {
		t.Fatal(err)
	}
	defer measured.Close()
	quiet, err := OpenBackend(dir+"/quiet.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer quiet.Close()

	served := map[string]bool{}
	families, err := telemetry.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "go_sql_wait_count_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, p := range m.GetLabel() {
				if p.GetName() == "db_name" {
					served[p.GetValue()] = true
				}
			}
		}
	}
	if !served["test-measured"] || len(served) != 1 {
		t.Errorf("connection waits are served for %v, want only the store opened to be measured", served)
	}
}
