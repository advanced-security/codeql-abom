package graph

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// countingStore counts the reads of every dependency edge in the organization the walks are taken from.
type countingStore struct {
	store.Backend
	whole atomic.Int32
}

func (c *countingStore) RepositoryDependencies() ([]store.RepositoryDependency, error) {
	c.whole.Add(1)
	return c.Backend.RepositoryDependencies()
}

func (c *countingStore) DependencyCalls() ([]store.DependencyCall, error) {
	c.whole.Add(1)
	return c.Backend.DependencyCalls()
}

func walksOf(t *testing.T, s store.Backend) *Walks {
	t.Helper()
	w := &Walks{Store: s}
	if err := w.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return w
}

// inClosure reports whether the walks' closure names repository, however it is spelled.
func inClosure(t *testing.T, w *Walks, repository string) bool {
	t.Helper()
	names, err := w.Names()
	if err != nil {
		t.Fatalf("Names: %v", err)
	}
	return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, repository) })
}

// dependsNow has repository's ci.yml name a dependency, as analyzing it again would write.
func dependsNow(t *testing.T, s *store.Store, repository, owner, repo string) {
	t.Helper()
	var id int64
	if err := s.DB().QueryRow(`SELECT row_id FROM repository WHERE repository_full_name = ?`, repository).Scan(&id); err != nil {
		t.Fatal(err)
	}
	key := owner + "/" + repo
	w := store.NewWriter(s, 0)
	for _, n := range []store.Node{{Key: repository + "/.github/workflows/ci.yml", Kind: "workflow", RepositoryID: id},
		{Key: key, Kind: "action", Owner: owner, Repo: repo, IsExternal: true}} {
		if err := w.AddNode(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.AddEdge(store.Edge{Key: repository + "->" + key, SrcKey: repository + "/.github/workflows/ci.yml",
		DstKey: key, Kind: "step-uses-action", RepositoryID: id, FilePath: ".github/workflows/ci.yml", StartLine: 9}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// What a settle writes is in the round's walks at once, read from the settled repository alone: taken
// whole, the closure and the chain read every dependency edge in the organization.
func TestASettleExtendsTheRoundsWalksFromItsOwnRepository(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	counted := &countingStore{Backend: s}
	walks := walksOf(t, counted)
	taken := counted.whole.Load()
	dependsNow(t, s, "octo-org/app", "brand", "new")

	inside, err := walks.Settled("octo-org/app")

	if err != nil || !inside {
		t.Fatalf("settling octo-org/app answered inside=%v, %v; want it inside", inside, err)
	}
	if !inClosure(t, walks, "brand/new") {
		t.Error("brand/new, which octo-org/app was just analyzed naming, is outside the closure; want it inside at once")
	}
	if runtime, known := walks.Of("brand/new"); !runtime || !known {
		t.Errorf("brand/new is classified runtime=%v known=%v; want it what something under review runs", runtime, known)
	}
	if n := counted.whole.Load() - taken; n != 0 {
		t.Errorf("a settle read the organization's dependency edges %d times; want none", n)
	}
}

// A claim reads the closure again only when its version moved, so the version moves whenever the
// closure may have: a settle that grew it and a walk taken whole, never a settle that admitted nothing.
func TestTheClosuresVersionMovesWhenTheClosureMayHave(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	walks := walksOf(t, s)
	taken := walks.Version()

	if _, err := walks.Settled("octo-org/app"); err != nil {
		t.Fatal(err)
	}
	unchanged := walks.Version()
	dependsNow(t, s, "octo-org/app", "brand", "new")
	if _, err := walks.Settled("octo-org/app"); err != nil {
		t.Fatal(err)
	}
	grown := walks.Version()
	if err := walks.Refresh(); err != nil {
		t.Fatal(err)
	}

	if unchanged != taken {
		t.Errorf("a settle that admitted nothing moved the version from %d to %d; want it unmoved", taken, unchanged)
	}
	if grown == unchanged {
		t.Error("a settle that admitted brand/new left the version where it was; want it moved")
	}
	if walks.Version() == grown {
		t.Error("taking the walks whole left the version where it was; want it moved")
	}
}

// failingStore refuses to read the organization's dependency edges once told to.
type failingStore struct {
	store.Backend
	fail bool
}

func (f *failingStore) RepositoryDependencies() ([]store.RepositoryDependency, error) {
	if f.fail {
		return nil, errors.New("the database went away")
	}
	return f.Backend.RepositoryDependencies()
}

// A walk too old to keep that cannot be taken again must not leave a claim bounded by the old one
// without a word: the version moves, so the claim reads the closure and meets the error.
func TestAWalkThatCannotBeTakenAgainMovesTheVersion(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	failing := &failingStore{Backend: s}
	now := time.Now()
	walks := &Walks{Store: failing, MaxAge: time.Minute, now: func() time.Time { return now }}
	before := walks.Version()
	failing.fail = true
	now = now.Add(time.Hour)

	if walks.Version() == before {
		t.Error("a walk that could not be taken again left the version where it was")
	}
	if _, err := walks.Names(); err == nil {
		t.Error("the closure of a walk that could not be taken was read without an error")
	}
}

// What leaves the closure leaves at the next round's walk, taken whole: a settle only adds, since a
// dependency one repository dropped can still be reached through another.
func TestWhatLeavesTheClosureLeavesAtTheNextRoundsWalk(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	walks := walksOf(t, s)
	if _, err := s.DB().Exec(`UPDATE abom_edge SET removed_at = '2026-01-01T00:00:00Z' WHERE edge_key = 'e1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := walks.Settled("octo-org/tool"); err != nil {
		t.Fatal(err)
	}
	held := inClosure(t, walks, "actions/checkout")

	if err := walks.Refresh(); err != nil {
		t.Fatal(err)
	}

	if after := inClosure(t, walks, "actions/checkout"); !held || after {
		t.Errorf("actions/checkout, which nothing owned names any more, was inside until the next walk: %v, and after it: %v; want inside, then outside",
			held, after)
	}
}

// A claim reads the round's walk, not the graph, however often it asks within the walk's age.
func TestAClaimReadsTheRoundsClosureNotTheGraph(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	counted := &countingStore{Backend: s}
	walks := &Walks{Store: counted, MaxAge: time.Hour}
	if err := walks.Refresh(); err != nil {
		t.Fatal(err)
	}
	taken := counted.whole.Load()

	if _, err := walks.Names(); err != nil {
		t.Fatal(err)
	}
	names, err := walks.Names()

	if err != nil || len(names) == 0 {
		t.Fatalf("the round's closure named %v, %v", names, err)
	}
	if n := counted.whole.Load() - taken; n != 0 {
		t.Errorf("naming the closure read the organization's dependency edges %d times; want none", n)
	}
}

// Walks a round extends settle by settle answer as walks taken whole after the same writes: a settle
// reads only its own repository, so whatever it missed would be outside the closure, or classified
// wrongly, until the next round. Among the writes is a call a container already reached gains, which
// runs in everything that calls the container.
func TestWalksExtendedBySettlesAnswerAsWalksTakenWhole(t *testing.T) {
	s := supplyChainFixture(t)
	declareOwned(t, s, "octo-org")
	walks := walksOf(t, s)
	var widget int64
	if err := s.DB().QueryRow(`SELECT row_id FROM repository WHERE repository_full_name = 'third-party/widget'`).Scan(&widget); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertUpstreamRepository("brand/new"); err != nil {
		t.Fatal(err)
	}

	dependsNow(t, s, "octo-org/app", "brand", "new")
	settled(t, walks, "octo-org/app")
	dependsNow(t, s, "brand/new", "deep", "dep")
	settled(t, walks, "brand/new")
	w := store.NewWriter(s, 0)
	for _, n := range []store.Node{
		{Key: "third-party/widget", Kind: "action", IsExternal: true},
		{Key: "actions/new-thing", Kind: "action", IsExternal: true},
		{Key: "widget-runs-new", Kind: "step", RepositoryID: widget, ContainerKey: "third-party/widget"},
	} {
		if err := w.AddNode(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.AddEdge(store.Edge{Key: "widget-runs-new->actions/new-thing", SrcKey: "widget-runs-new", DstKey: "actions/new-thing",
		Kind: "composite-step-uses-action", FilePath: "action.yml", StartLine: 40, RepositoryID: widget}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	settled(t, walks, "third-party/widget")

	whole := walksOf(t, s)
	got, want := lowered(t, walks), lowered(t, whole)
	if !slices.Equal(got, want) {
		t.Errorf("the closure extended by settles is %v; taken whole it is %v", got, want)
	}
	if !slices.Contains(got, "deep/dep") {
		t.Errorf("the closure %v lacks deep/dep, which brand/new, reached from octo-org/app, names", got)
	}
	keys, err := s.DB().Query(`SELECT node_key FROM abom_node_live`)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	for keys.Next() {
		var key string
		if err := keys.Scan(&key); err != nil {
			t.Fatal(err)
		}
		runtime, known := walks.Of(key)
		wholeRuntime, wholeKnown := whole.Of(key)
		if runtime != wholeRuntime || known != wholeKnown {
			t.Errorf("%s is classified runtime=%v known=%v after settles; taken whole runtime=%v known=%v",
				key, runtime, known, wholeRuntime, wholeKnown)
		}
	}
	if err := keys.Err(); err != nil {
		t.Fatal(err)
	}
	if runtime, _ := walks.Of("actions/new-thing"); !runtime {
		t.Error("a dependency the widget's runs: gained is not run, though the widget is")
	}
}

func settled(t *testing.T, w *Walks, repository string) {
	t.Helper()
	if _, err := w.Settled(repository); err != nil {
		t.Fatalf("Settled(%s): %v", repository, err)
	}
}

// lowered is the walks' closure in lower case and in order, as a comparison wants it.
func lowered(t *testing.T, w *Walks) []string {
	t.Helper()
	names, err := w.Names()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, strings.ToLower(n))
	}
	slices.Sort(out)
	return out
}

// A walk older than its age is taken whole again by whatever asks next, so a declaration reaches the
// queue's bound while nothing is crawling.
func TestAWalkOlderThanItsAgeIsTakenAgainByWhateverAsksNext(t *testing.T) {
	s := closureFixture(t)
	declareOwned(t, s, "octo-org")
	now := time.Now()
	walks := &Walks{Store: s, MaxAge: time.Minute, now: func() time.Time { return now }}
	if err := walks.Refresh(); err != nil {
		t.Fatal(err)
	}
	declareOwned(t, s, "octo-org", "stranger")
	now = now.Add(time.Hour)

	if !inClosure(t, walks, "stranger/isolated") {
		t.Error("a repository declared since a walk older than its age is outside the closure; want the walk taken again")
	}
}
