package enumerate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	return s
}

// reader records what it was asked for, which is the thing most of these tests are about: the cost
// of a read is decided by the marks handed to it.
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

	report, err := Run(context.Background(), Options{Store: s, Read: r.read})
	if err != nil {
		t.Fatal(err)
	}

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

// The whole point of the marks is that the next read is bounded by what moved rather than by how
// big the account is. A second run that asks with no marks has spent a second full listing.
func TestASecondRunSweepsFromTheMarksTheFirstLeft(t *testing.T) {
	s := newStore(t)
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}
	r := &reader{}

	if _, err := Run(context.Background(), Options{Store: s, Read: r.read}); err != nil {
		t.Fatal(err)
	}

	if len(r.asked) != 1 {
		t.Fatalf("made %d reads, want 1", len(r.asked))
	}
	if !r.asked[0].HighPushed.Equal(pushed) {
		t.Errorf("swept from %v, want the mark the full listing left at %v", r.asked[0].HighPushed, pushed)
	}
}

// A repository that no longer exists appears in no listing, so a sorted prefix can never mention
// it. Reporting zero missing after a sweep would say "nothing is gone" when nobody looked.
func TestOnlyAFullListingCanSayARepositoryIsGone(t *testing.T) {
	s := newStore(t)
	if _, err := s.InsertOwnedRepository("has-ghas/vanished"); err != nil {
		t.Fatal(err)
	}
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}

	swept := &reader{listings: []catalog.Listing{{Route: catalog.RouteGraphQL, Full: false}}}
	report, err := Run(context.Background(), Options{Store: s, Read: swept.read})
	if err != nil {
		t.Fatal(err)
	}
	if report.Accounts[0].MissingKnown {
		t.Error("a sweep read a prefix; it cannot know what is absent from the whole account")
	}

	listed := &reader{listings: []catalog.Listing{{Route: catalog.RouteGraphQL, Full: true}}}
	report, err = Run(context.Background(), Options{
		Store: s, Read: listed.read, FullListingEvery: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Accounts[0].MissingKnown || report.Accounts[0].Missing != 1 {
		t.Errorf("full listing reported missing=%d known=%v, want 1 and known",
			report.Accounts[0].Missing, report.Accounts[0].MissingKnown)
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

// A full listing that no longer names a repository removes nothing. What the repository alone
// reached is what no longer belongs, and the prune in Settings says what it would remove before
// anybody accepts it: removing it here, on a timer, would take out real evidence whenever a
// listing under-reports without failing.
func TestAFullListingRemovesNothingAndLeavesWhatItLostToThePrune(t *testing.T) {
	s := newStore(t)
	repositories := map[string]int64{}
	for _, name := range []string{"has-ghas/app", "has-ghas/shared", "has-ghas/vanished", "stranger/unrelated"} {
		id, err := s.InsertOwnedRepository(name)
		if err != nil {
			t.Fatal(err)
		}
		repositories[name] = id
	}
	writer := store.NewWriter(s, 0)
	for name, id := range repositories {
		if err := writer.AddNode(store.Node{Key: name + "/.github/workflows/ci.yml", Kind: "workflow",
			RepositoryID: id, Repo: name, Path: ".github/workflows/ci.yml"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []store.Node{
		{Key: "has-ghas/shared", Kind: "action", Owner: "has-ghas", Repo: "shared", IsExternal: true},
		{Key: "upstream/only-vanished-uses", Kind: "action", Owner: "upstream", Repo: "only-vanished-uses", IsExternal: true},
	} {
		if err := writer.AddNode(target); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range []store.Edge{
		{Key: "app-shared", SrcKey: "has-ghas/app/.github/workflows/ci.yml", DstKey: "has-ghas/shared",
			Kind: "step-uses-action", RepositoryID: repositories["has-ghas/app"], FilePath: ".github/workflows/ci.yml", StartLine: 4},
		{Key: "vanished-only", SrcKey: "has-ghas/vanished/.github/workflows/ci.yml", DstKey: "upstream/only-vanished-uses",
			Kind: "step-uses-action", RepositoryID: repositories["has-ghas/vanished"], FilePath: ".github/workflows/ci.yml", StartLine: 4},
	} {
		if err := writer.AddEdge(edge); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	live := func() int {
		var n int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM abom_node_live`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	explained := func() store.PruneReport {
		keep, _, err := (&graph.Builder{Store: s}).KeepList()
		if err != nil {
			t.Fatal(err)
		}
		report, err := s.ExplainOutsideClosure(keep)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	before, beforeLive := explained(), live()

	listed := &reader{listings: []catalog.Listing{{Full: true, Route: catalog.RouteGraphQL,
		Repositories: []catalog.Repository{{FullName: "has-ghas/app"}, {FullName: "has-ghas/shared"}}}}}
	report, err := Run(context.Background(), Options{Store: s, Read: listed.read})
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Accounts[0]; got.Missing != 1 || !got.MissingKnown {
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
		if _, err := Run(context.Background(), Options{Store: s, Read: read}); err != nil {
			t.Fatal(err)
		}
		owned, err := s.OwnedRepositories()
		if err != nil || len(owned) != 1 {
			t.Fatalf("failed=%v: active roots=%v, error=%v", fail, owned, err)
		}
	}
}

// Sweeping forever is how a corpus keeps dead repositories while looking more current than one that
// reads everything. The full listing has to come round again.
func TestTheFullListingComesRoundAgainOnItsPeriod(t *testing.T) {
	s := newStore(t)
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}

	fresh := &reader{}
	if _, err := Run(context.Background(), Options{
		Store: s, Read: fresh.read, FullListingEvery: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if fresh.asked[0].Empty() {
		t.Error("the listing ran a moment ago; this read should have been a sweep")
	}

	due := &reader{}
	if _, err := Run(context.Background(), Options{
		Store: s, Read: due.read, FullListingEvery: time.Nanosecond}); err != nil {
		t.Fatal(err)
	}
	if !due.asked[0].Empty() {
		t.Errorf("asked with %+v, want no marks so the period forces a full listing", due.asked[0])
	}
}

// A sweep is two ordered walks, so an account whose whole listing fits in one page is cheaper read
// whole. That read also answers what is gone, which a sweep cannot.
func TestAnAccountThatFitsOnOnePageIsReadWholeRatherThanSwept(t *testing.T) {
	s := newStore(t)
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 1, pushed, pushed); err != nil {
		t.Fatal(err)
	}

	small := &reader{}
	if _, err := Run(context.Background(), Options{Store: s, Read: small.read}); err != nil {
		t.Fatal(err)
	}
	if !small.asked[0].Empty() {
		t.Errorf("asked with %+v, want a full listing: sweeping one page costs more than reading it",
			small.asked[0])
	}

	// Three pages is where the saving begins, because the sweep's two walks are then fewer reads
	// than the listing they replace.
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}
	large := &reader{}
	if _, err := Run(context.Background(), Options{Store: s, Read: large.read}); err != nil {
		t.Fatal(err)
	}
	if large.asked[0].Empty() {
		t.Error("a three page account is worth sweeping, and was read in full instead")
	}
}

// Which route answered is a fact about the read, not an inference from the build. Two routes that
// disagree are only diagnosable if each figure can be attributed to the one that produced it.
func TestTheRouteThatAnsweredIsCarriedToTheReport(t *testing.T) {
	s := newStore(t)
	r := &reader{listings: []catalog.Listing{{
		Route: catalog.RouteREST, Full: true, Fallback: "no graphql here"}}}

	report, err := Run(context.Background(), Options{Store: s, Read: r.read})
	if err != nil {
		t.Fatal(err)
	}
	if report.Accounts[0].Route != catalog.RouteREST {
		t.Errorf("route %q, want %q", report.Accounts[0].Route, catalog.RouteREST)
	}
	if report.Accounts[0].Fallback == "" {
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
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true},
		{Owner: "advanced-security", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	var asked []string
	read := func(_ context.Context, account string, since catalog.Marks) (catalog.Listing, error) {
		asked = append(asked, account)
		return catalog.Listing{Route: catalog.RouteGraphQL, Full: since.Empty()}, nil
	}

	report, err := Run(context.Background(), Options{Store: s, Read: read, Ask: Ask{Owners: []string{"Has-GHAS"}}})
	if err != nil {
		t.Fatal(err)
	}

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
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}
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

	report, err := Run(context.Background(), Options{Store: s, Read: listed, ReadRepository: readOne,
		Ask: Ask{Repositories: []string{"has-ghas/new", "someone-else/repo"}}})
	if err != nil {
		t.Fatal(err)
	}

	if len(asked) != 1 || asked[0] != "has-ghas/new" {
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
	if !after.ListedAt.Equal(before.ListedAt) || !after.SweptAt.Equal(before.SweptAt) ||
		!after.HighPushed.Equal(before.HighPushed) {
		t.Errorf("marks moved from %+v to %+v; one repository says nothing about its account", before, after)
	}
}

// Only a full listing records what is gone, and a deletion, an archive or a rename is exactly
// that; a sweep from the marks would name none of them.
func TestAnAccountAskedForInFullIsListedWholeDespiteItsMarks(t *testing.T) {
	s := newStore(t)
	pushed := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := s.RecordFullListing("has-ghas", catalog.RouteGraphQL, 3, pushed, pushed); err != nil {
		t.Fatal(err)
	}
	r := &reader{}

	if _, err := Run(context.Background(), Options{Store: s, Read: r.read, Ask: Ask{Full: []string{"Has-GHAS"}}}); err != nil {
		t.Fatal(err)
	}

	if len(r.asked) != 1 || !r.asked[0].Empty() {
		t.Errorf("asked with %+v, want no marks so the account is listed whole", r.asked)
	}
}

// A repository read that fails is a coverage gap like an account that failed, not a reason to
// discard what the rest of the run read.
func TestARepositoryReadThatFailsIsReported(t *testing.T) {
	s := newStore(t)
	readOne := func(context.Context, string) (catalog.Listing, error) {
		return catalog.Listing{}, errors.New("github said no")
	}

	report, err := Run(context.Background(), Options{Store: s, Read: (&reader{}).read,
		ReadRepository: readOne, Ask: Ask{Repositories: []string{"has-ghas/new"}}})
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Failed) != 1 || report.Failed[0].Owner != "has-ghas/new" {
		t.Errorf("failed = %+v, want has-ghas/new named", report.Failed)
	}
}

// What could not be read stays on record beside the account until a read answers, whichever path
// asked: the hourly cycle reported only its first failure, and only until the next one.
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

	for _, ask := range []Options{{}, {Ask: Ask{Repositories: []string{"has-ghas/new"}}}} {
		ask.Store, ask.Read, ask.ReadRepository = s, read, readOne
		if _, err := Run(context.Background(), ask); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"has-ghas: the GitHub App is not installed on this account: has-ghas", "has-ghas/new: Not Found"}
	if got := failures(); !slices.Equal(got, want) {
		t.Errorf("after reads that failed, recorded %q, want %q", got, want)
	}

	refuse = false
	for _, ask := range []Options{{}, {Ask: Ask{Repositories: []string{"has-ghas/new"}}}} {
		ask.Store, ask.Read, ask.ReadRepository = s, read, readOne
		if _, err := Run(context.Background(), ask); err != nil {
			t.Fatal(err)
		}
	}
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

	report, err := Run(context.Background(), Options{Store: s, Read: r.read})
	if err != nil {
		t.Fatal(err)
	}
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

	report, err := Run(context.Background(), Options{Store: counted, Read: r.read})
	if err != nil {
		t.Fatal(err)
	}

	if report.Added != 1000 {
		t.Fatalf("added %d; want all 1,000 repositories", report.Added)
	}
	if counted.calls > 10 {
		t.Errorf("recorded a listing of 1,000 repositories in %d writes; want a few batches", counted.calls)
	}
}
