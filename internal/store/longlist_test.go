package store

import (
	"fmt"
	"reflect"
	"testing"
)

// organizationOf names n repositories, as a closure, a grouping or a filter over an organization of
// that size does, with the one real repository among them.
func organizationOf(n int, real string) []string {
	names := make([]string, 0, n)
	for i := range n - 1 {
		names = append(names, fmt.Sprintf("octo-org/repository-%06d", i))
	}
	return append(names, real)
}

// A list of repositories as long as an organization is read whole, bound as one parameter: bound one a
// name, SQLite refuses a statement past 32,766 and PostgreSQL past 65,535.
func TestAListAsLongAsAnOrganizationIsReadWhole(t *testing.T) {
	s := pruneFixture(t)
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO repository (repository_full_name, repository_url) SELECT 'octo-org/stored-' || i, '' FROM n`,
		listLimit); err != nil {
		t.Fatal(err)
	}
	names := organizationOf(listLimit+1, "octo-org/app")
	stored := make([]string, 0, listLimit+1)
	for i := range listLimit + 1 {
		stored = append(stored, fmt.Sprintf("octo-org/stored-%d", i))
	}
	one := []string{"octo-org/app"}
	sent := sentStatements(t, s)
	agrees := func(what string, long, short func() (any, error)) {
		t.Helper()
		sent.widest.Store(0)
		got, err := long()
		if err != nil {
			t.Errorf("reading %s of %d repositories: %v", what, len(names), err)
			return
		}
		if widest := sent.widest.Load(); widest >= listLimit {
			t.Errorf("reading %s of %d repositories bound %d arguments in one statement; want the list as one",
				what, len(names), widest)
		}
		if want, err := short(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s of %d repositories naming octo-org/app read %v; want what octo-org/app alone reads, %v (%v)", what, len(names), got, want, err)
		}
	}
	agrees("the prune", func() (any, error) { return s.ExplainOutsideClosure(names) },
		func() (any, error) { return s.ExplainOutsideClosure(one) })
	agrees("the setup", func() (any, error) { return s.SetupClasses(names...) }, func() (any, error) { return s.SetupClasses(one...) })
	// What a listing with no limit reads for every repository and action it lists.
	agrees("the findings", func() (any, error) { return s.severityByRepository(names) },
		func() (any, error) { return s.severityByRepository(one) })
	agrees("the action findings", func() (any, error) { return s.severityByNode(AnalysisModeRegular, names) },
		func() (any, error) { return s.severityByNode(AnalysisModeRegular, one) })
	agrees("the properties", func() (any, error) { return s.propertiesByRepository(names) },
		func() (any, error) { return s.propertiesByRepository(one) })
	// What it reads by is the names the organization's repositories are stored under, all of them.
	if classes, err := s.SetupClasses(stored...); err != nil || len(classes) != len(stored) {
		t.Errorf("reading the setup of %d repositories answered %d, %v; want one each", len(stored), len(classes), err)
	}
}

// Naming more repositories than a statement can bind still works: bound a parameter a name, SQLite
// refuses a statement past 32,766 and PostgreSQL past 65,535, so reading the rest of a large account
// failed every cycle, and so did putting back or expediting that many rows.
func TestNamingMoreThanAStatementCanBindIsAnswered(t *testing.T) {
	s := newTestStore(t)
	declare(t, s, DeclaredAccount{Owner: "octo-org", Kind: AccountOrganization, Enabled: true})
	names := organizationOf(1<<15, "octo-org/app")
	refs := make([]NodeRef, 0, len(names))
	for _, name := range names {
		refs = append(refs, NodeRef{NodeKey: name, Ref: "v1"})
	}
	q := &Queue{Store: s, FrontierOptions: FrontierOptions{MaxDepth: 5}}

	owned, err := s.OwnedAmong(names)
	if err != nil || len(owned) != len(names) {
		t.Errorf("OwnedAmong naming %d answered %d owned, %v; want every one", len(names), len(owned), err)
	}
	if got, err := s.ResyncRows(refs, nil); err != nil || got.NotFound != len(refs) {
		t.Errorf("ResyncRows naming %d answered %+v, %v; want each not found", len(refs), got.NotFound, err)
	}
	if _, err := q.ExpediteRefs(refs); err != nil {
		t.Errorf("ExpediteRefs naming %d: %v", len(refs), err)
	}
}
