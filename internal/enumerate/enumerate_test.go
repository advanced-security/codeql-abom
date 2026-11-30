package enumerate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/graph"
	"github.com/advanced-security/codeql-abom/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{BulkLoad: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	declare(t, s, org("has-ghas"))
	return s
}

func org(owner string) store.DeclaredAccount {
	return store.DeclaredAccount{Owner: owner, Kind: store.AccountOrganization, Enabled: true}
}

func declare(t *testing.T, s *store.Store, accounts ...store.DeclaredAccount) {
	t.Helper()
	if err := s.DeclareOwnedScope(context.Background(), accounts, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
}

// scopedTo is has-ghas declared as the repositories carrying a property value.
func scopedTo(name, value string) store.DeclaredAccount {
	a := org("has-ghas")
	a.IncludesOnly = true
	a.Properties = []store.PropertyClause{{Terms: []store.PropertyTerm{{Name: name, Value: value}}}}
	return a
}

func mustRun(t *testing.T, o Options) Report {
	t.Helper()
	report, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// listedFully records has-ghas as last listed whole, pages long, and returns the marks it left.
func listedFully(t *testing.T, s *store.Store, pages int) time.Time {
	t.Helper()
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, pages, pushed, pushed); err != nil {
		t.Fatal(err)
	}
	return pushed
}

// reader records what it was asked for: the cost of a read is decided by the marks handed to it.
type reader struct {
	asked    []catalog.Marks
	listings []catalog.Listing
}

func (r *reader) read(_ context.Context, _ string, since catalog.Marks) (catalog.Listing, error) {
	r.asked = append(r.asked, since)
	if len(r.listings) == 0 {
		return catalog.Listing{Route: catalog.RouteGraphQL, Full: since.Empty()}, nil
	}
	next := r.listings[0]
	if len(r.listings) > 1 {
		r.listings = r.listings[1:]
	}
	return next, nil
}

func repo(name string, pushed time.Time) catalog.Repository {
	return catalog.Repository{FullName: name, PushedAt: pushed, CreatedAt: pushed}
}

// An account with no listing behind it has an unknown shape. Reading it as "no marks, so nothing is
// newer than the marks" would call one page of a sorted order a complete read of the account.
func TestAnAccountNobodyHasReadIsListedInFull(t *testing.T) {
	s := newStore(t)
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	r := &reader{listings: []catalog.Listing{{
		Repositories: []catalog.Repository{repo("has-ghas/one", pushed)},
		Route:        catalog.RouteGraphQL,
		Full:         true,
		Marks:        catalog.Marks{HighCreated: pushed, HighPushed: pushed},
	}}}

	report := mustRun(t, Options{Store: s, Read: r.read})

	if len(r.asked) != 1 || !r.asked[0].Empty() {
		t.Errorf("asked with %+v, want no marks so the read is a full listing", r.asked)
	}
	if report.Added != 1 {
		t.Errorf("Added = %d, want the one repository the listing found", report.Added)
	}
	marks, known, err := s.EnumerationState("has-ghas")
	if err != nil {
		t.Fatal(err)
	}
	if !known || !marks.HighPushed.Equal(pushed) || marks.ListedAt.IsZero() {
		t.Errorf("state %+v (known=%v), want the full listing and its marks recorded", marks, known)
	}
}

// The marks bound the next read by what moved rather than by how big the account is, so a run that
// could sweep and asks with no marks has spent a second full listing; only a full listing sees what
// is gone, so the period, a request, or an account small enough to read whole in a page force one.
func TestTheMarksDecideHowMuchOfAnAccountIsRead(t *testing.T) {
	for _, c := range []struct {
		name  string
		pages int
		o     Options
		whole bool
	}{
		{"a second run sweeps from the marks the first left", 3, Options{}, false},
		{"the full listing comes round again on its period", 3, Options{FullListingEvery: time.Nanosecond}, true},
		{"an account on one page is read whole: sweeping it costs more", 1, Options{}, true},
		{"an account asked for in full is listed whole despite its marks", 3,
			Options{Ask: Ask{Full: []string{"Has-GHAS"}}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			pushed := listedFully(t, s, c.pages)
			r := &reader{}
			c.o.Store, c.o.Read = s, r.read
			mustRun(t, c.o)

			if len(r.asked) != 1 || r.asked[0].Empty() != c.whole {
				t.Fatalf("asked with %+v, want a full listing: %v", r.asked, c.whole)
			}
			if !c.whole && !r.asked[0].HighPushed.Equal(pushed) {
				t.Errorf("swept from %v, want the mark the full listing left at %v", r.asked[0].HighPushed, pushed)
			}
		})
	}
}

// A repository that no longer exists appears in no listing, so a sorted prefix can never mention
// it. Reporting zero missing after a sweep would say "nothing is gone" when nobody looked.
func TestOnlyAFullListingCanSayARepositoryIsGone(t *testing.T) {
	s := newStore(t)
	if _, err := s.InsertOwnedRepository("has-ghas/vanished"); err != nil {
		t.Fatal(err)
	}
	listedFully(t, s, 3)

	swept := &reader{listings: []catalog.Listing{{Route: catalog.RouteGraphQL, Full: false}}}
	if mustRun(t, Options{Store: s, Read: swept.read}).Accounts[0].MissingKnown {
		t.Error("a sweep read a prefix; it cannot know what is absent from the whole account")
	}

	listed := &reader{listings: []catalog.Listing{{Route: catalog.RouteGraphQL, Full: true}}}
	got := mustRun(t, Options{Store: s, Read: listed.read, FullListingEvery: time.Nanosecond}).Accounts[0]
	if !got.MissingKnown || got.Missing != 1 {
		t.Errorf("full listing reported missing=%d known=%v, want 1 and known", got.Missing, got.MissingKnown)
	}

	owned, err := s.OwnedRepositories()
	if err != nil {
		t.Fatal(err)
	}
	if len(owned) != 0 {
		t.Errorf("active owned roots = %v, want the absent repository excluded", owned)
	}
	origin, err := s.RepositoryOrigin("has-ghas/vanished")
	if err != nil || origin != store.OriginSeed {
		t.Errorf("stored provenance = %q, error = %v; want the seed evidence retained", origin, err)
	}
}

// A full listing that no longer names a repository removes nothing: the prune in Settings says what
// it would remove before anybody accepts it, and removing it here would take out real evidence
// whenever a listing under-reports without failing.
func TestAFullListingRemovesNothingAndLeavesWhatItLostToThePrune(t *testing.T) {
	s := newStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const workflow = ".github/workflows/ci.yml"
	ids := map[string]int64{}
	nodes := []store.Node{
		{Key: "has-ghas/shared", Kind: "action", Owner: "has-ghas", Repo: "shared", IsExternal: true},
		{Key: "upstream/only-vanished-uses", Kind: "action", Owner: "upstream", Repo: "only-vanished-uses", IsExternal: true},
	}
	for _, name := range []string{"has-ghas/app", "has-ghas/shared", "has-ghas/vanished", "stranger/unrelated"} {
		id, err := s.InsertOwnedRepository(name)
		must(err)
		ids[name] = id
		nodes = append(nodes, store.Node{Key: name + "/" + workflow, Kind: "workflow", RepositoryID: id, Repo: name, Path: workflow})
	}
	writer := store.NewWriter(s, 0)
	for _, node := range nodes {
		must(writer.AddNode(node))
	}
	for _, edge := range []store.Edge{
		{Key: "app-shared", SrcKey: "has-ghas/app/" + workflow, DstKey: "has-ghas/shared",
			Kind: "step-uses-action", RepositoryID: ids["has-ghas/app"], FilePath: workflow, StartLine: 4},
		{Key: "vanished-only", SrcKey: "has-ghas/vanished/" + workflow, DstKey: "upstream/only-vanished-uses",
			Kind: "step-uses-action", RepositoryID: ids["has-ghas/vanished"], FilePath: workflow, StartLine: 4},
	} {
		must(writer.AddEdge(edge))
	}
	must(writer.Flush())
	live := func() (n int) {
		must(s.DB().QueryRow(`SELECT COUNT(*) FROM abom_node_live`).Scan(&n))
		return n
	}
	explained := func() store.PruneReport {
		keep, _, err := (&graph.Builder{Store: s}).KeepList()
		must(err)
		report, err := s.ExplainOutsideClosure(keep)
		must(err)
		return report
	}
	before, beforeLive := explained(), live()

	listed := &reader{listings: []catalog.Listing{{Full: true, Route: catalog.RouteGraphQL,
		Repositories: []catalog.Repository{{FullName: "has-ghas/app"}, {FullName: "has-ghas/shared"}}}}}
	if got := mustRun(t, Options{Store: s, Read: listed.read}).Accounts[0]; got.Missing != 1 || !got.MissingKnown {
		t.Fatalf("the listing reported missing=%d known=%v, want 1 known", got.Missing, got.MissingKnown)
	}
	if got := live(); got != beforeLive {
		t.Errorf("the listing left %d live nodes of %d; an enumeration removes nothing", got, beforeLive)
	}
	after := explained()
	if after.Nodes-before.Nodes != 2 || after.Edges-before.Edges != 1 {
		t.Errorf("the prune would remove %+v after the listing and %+v before, want exactly the missing "+
			"repository's workflow and the dependency only it used on top", after, before)
	}
}

func TestFailedReadsAndSweepsPreserveActiveRepositories(t *testing.T) {
	for _, fail := range []bool{false, true} {
		s := newStore(t)
		if _, err := s.InsertOwnedRepository("has-ghas/kept"); err != nil {
			t.Fatal(err)
		}
		read := func(context.Context, string, catalog.Marks) (catalog.Listing, error) {
			if fail {
				return catalog.Listing{}, errors.New("access refused")
			}
			return catalog.Listing{Full: false}, nil
		}
		mustRun(t, Options{Store: s, Read: read})
		owned, err := s.OwnedRepositories()
		if err != nil || len(owned) != 1 {
			t.Fatalf("failed=%v: active roots=%v, error=%v", fail, owned, err)
		}
	}
}

// Which route answered is a fact about the read, not an inference from the build. Two routes that
// disagree are only diagnosable if each figure can be attributed to the one that produced it.
func TestTheRouteThatAnsweredIsCarriedToTheReport(t *testing.T) {
	s := newStore(t)
	r := &reader{listings: []catalog.Listing{{
		Route: catalog.RouteREST, Full: true, Fallback: "no graphql here"}}}

	got := mustRun(t, Options{Store: s, Read: r.read}).Accounts[0]
	if got.Route != catalog.RouteREST {
		t.Errorf("route %q, want %q", got.Route, catalog.RouteREST)
	}
	if got.Fallback == "" {
		t.Error("why the preferred route did not answer has to reach the reader")
	}

	marks, _, err := s.EnumerationState("has-ghas")
	if err != nil {
		t.Fatal(err)
	}
	if marks.Route != catalog.RouteREST {
		t.Errorf("stored route %q, want %q", marks.Route, catalog.RouteREST)
	}
}

// An event asks for the account it names, and a listing of every other declared account on its
// behalf would spend their budgets and move their marks for nothing.
func TestARunNamingAnAccountReadsOnlyThatAccount(t *testing.T) {
	s := newStore(t)
	declare(t, s, org("has-ghas"), org("advanced-security"))
	var asked []string
	read := func(_ context.Context, account string, since catalog.Marks) (catalog.Listing, error) {
		asked = append(asked, account)
		return catalog.Listing{Route: catalog.RouteGraphQL, Full: since.Empty()}, nil
	}

	report := mustRun(t, Options{Store: s, Read: read, Ask: Ask{Owners: []string{"Has-GHAS"}}})

	if len(asked) != 1 || asked[0] != "has-ghas" || len(report.Accounts) != 1 {
		t.Errorf("read %v and reported %d accounts, want has-ghas alone", asked, len(report.Accounts))
	}
}

// An event names one repository, and a sweep of a large account names only what was pushed or
// created since its marks: a property or visibility change waits a day for the full listing.
func TestARunNamingARepositoryReadsItAloneAndMovesNoMarks(t *testing.T) {
	s := newStore(t)
	if _, err := s.InsertOwnedRepository("has-ghas/other"); err != nil {
		t.Fatal(err)
	}
	listedFully(t, s, 3)
	before, _, err := s.EnumerationState("has-ghas")
	if err != nil {
		t.Fatal(err)
	}
	listed := func(context.Context, string, catalog.Marks) (catalog.Listing, error) {
		t.Error("a run naming only a repository listed its account")
		return catalog.Listing{}, nil
	}
	var asked []string
	readOne := func(_ context.Context, fullName string) (catalog.Listing, error) {
		asked = append(asked, fullName)
		return catalog.Listing{Route: catalog.RouteREST, Pages: 1, PropertiesRead: true,
			Repositories: []catalog.Repository{{FullName: "has-ghas/new", DefaultBranch: "main",
				Properties: []catalog.PropertyValue{{Name: "team", Value: "red"}}}}}, nil
	}

	report := mustRun(t, Options{Store: s, Read: listed, ReadRepository: readOne,
		Ask: Ask{Repositories: []string{"has-ghas/new", "someone-else/repo"}}})

	if !slices.Equal(asked, []string{"has-ghas/new"}) {
		t.Errorf("read %v, want has-ghas/new alone: someone-else is not declared", asked)
	}
	if origin, err := s.RepositoryOrigin("has-ghas/new"); err != nil || origin != store.OriginSeed {
		t.Errorf("has-ghas/new origin = %q (%v), want it recorded as owned", origin, err)
	}
	if branch, known, err := s.DefaultBranch("has-ghas/new"); err != nil || !known || branch != "main" {
		t.Errorf("default branch = %q (known=%v, %v), want main", branch, known, err)
	}
	if report.Added != 1 || len(report.Accounts) != 1 || report.Accounts[0].MissingKnown {
		t.Errorf("report = %+v, want one repository added and nothing said to be missing", report)
	}
	owned, err := s.OwnedRepositories()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(owned, "has-ghas/other") {
		t.Errorf("owned = %v; reading one repository called another missing", owned)
	}
	after, _, err := s.EnumerationState("has-ghas")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("marks moved from %+v to %+v; one repository says nothing about its account", before, after)
	}
}

// What could not be read stays on record beside the account until a read answers, whichever path
// asked, and a failed repository read is reported rather than discarding what the rest read.
func TestWhatCouldNotBeReadIsKeptUntilAReadAnswers(t *testing.T) {
	s := newStore(t)
	refuse := true
	read := func(context.Context, string, catalog.Marks) (catalog.Listing, error) {
		if refuse {
			return catalog.Listing{}, errors.New("the GitHub App is not installed on this account: has-ghas")
		}
		return catalog.Listing{Route: catalog.RouteGraphQL, Full: true}, nil
	}
	readOne := func(context.Context, string) (catalog.Listing, error) {
		if refuse {
			return catalog.Listing{}, errors.New("Not Found")
		}
		return catalog.Listing{Route: catalog.RouteREST, Repositories: []catalog.Repository{
			repo("has-ghas/new", time.Now())}}, nil
	}
	failures := func() []string {
		t.Helper()
		marks, _, err := s.EnumerationState("has-ghas")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range marks.Failures {
			out = append(out, f.Subject+": "+f.Reason)
		}
		return out
	}

	// The cycle over the account, then a run naming one repository; the latter's report is returned.
	both := func() []AccountFailure {
		var failed []AccountFailure
		for _, ask := range []Options{{}, {Ask: Ask{Repositories: []string{"has-ghas/new"}}}} {
			ask.Store, ask.Read, ask.ReadRepository = s, read, readOne
			failed = mustRun(t, ask).Failed
		}
		return failed
	}

	if failed := both(); len(failed) != 1 || failed[0].Owner != "has-ghas/new" {
		t.Errorf("failed = %+v, want has-ghas/new named", failed)
	}
	want := []string{"has-ghas: the GitHub App is not installed on this account: has-ghas", "has-ghas/new: Not Found"}
	if got := failures(); !slices.Equal(got, want) {
		t.Errorf("after reads that failed, recorded %q, want %q", got, want)
	}

	refuse = false
	both()
	if got := failures(); len(got) != 0 {
		t.Errorf("after reads that answered, still recorded %q", got)
	}
}

// Enumeration is the first GitHub read a declaration causes, so it reads only what a decision it can
// verify allowed. A declaration changed since its decision lists nothing, and the report says why.
func TestADeclarationThatDoesNotVerifyIsNotListed(t *testing.T) {
	s := newStore(t)
	if _, err := s.DB().Exec(`UPDATE abom_owned_scope SET includes_only = 1`); err != nil {
		t.Fatal(err)
	}
	r := &reader{}

	report := mustRun(t, Options{Store: s, Read: r.read})
	if len(r.asked) != 0 {
		t.Errorf("GitHub was asked %d times for a declaration nobody decided", len(r.asked))
	}
	if report.Scope.State != store.ScopeUnverified || report.Scope.Reason == "" {
		t.Errorf("report.Scope = %+v; want the declaration named as not verifying", report.Scope)
	}
}

// writes counts the store calls that record a listing, each of which is a transaction on the writer.
type writes struct {
	store.Backend
	calls int
}

func (w *writes) InsertOwnedRepository(name string) (int64, error) {
	w.calls++
	return w.Backend.InsertOwnedRepository(name)
}

func (w *writes) SetDefaultBranch(name, branch string) error {
	w.calls++
	return w.Backend.SetDefaultBranch(name, branch)
}

func (w *writes) ReplacePropertyValues(name string, values []store.PropertyValue) error {
	w.calls++
	return w.Backend.ReplacePropertyValues(name, values)
}

func (w *writes) RecordListedRepositories(listed []store.ListedRepository) ([]string, error) {
	w.calls++
	return w.Backend.RecordListedRepositories(listed)
}

// Each transaction takes the single writer from the analyses waiting to be recorded, so a listing is
// recorded a batch at a time.
func TestAListingIsRecordedInBatchesNotARepositoryAtATime(t *testing.T) {
	s := newStore(t)
	listed := make([]catalog.Repository, 0, 1000)
	for i := range 1000 {
		r := withProperties(fmt.Sprintf("has-ghas/repository-%04d", i), catalog.PropertyValue{Name: "business_id", Value: "3"})
		r.DefaultBranch = "main"
		listed = append(listed, r)
	}
	r := &reader{listings: []catalog.Listing{{Route: catalog.RouteGraphQL, Full: true, PropertiesRead: true, Repositories: listed}}}
	counted := &writes{Backend: s}

	report := mustRun(t, Options{Store: counted, Read: r.read})

	if report.Added != 1000 {
		t.Fatalf("added %d; want all 1,000 repositories", report.Added)
	}
	if counted.calls > 10 {
		t.Errorf("recorded a listing of 1,000 repositories in %d writes; want a few batches", counted.calls)
	}
}
