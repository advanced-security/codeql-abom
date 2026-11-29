package store

import (
	"slices"
	"testing"
)

// A listing batch says what each repository was before it, promotes one first seen as a dependency, and
// leaves alone what this listing did not say: a branch it did not name, values it did not carry.
func TestABatchOfListedRepositoriesChangesOnlyWhatTheListingSaid(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.InsertUpstreamRepository("acme/dependency"); err != nil {
		t.Fatal(err)
	}
	seedOwnedRepo(t, s, "acme/service")
	if err := s.SetDefaultBranch("acme/service", "trunk"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplacePropertyValues("acme/service", []PropertyValue{{Name: "team", Value: "red"}}); err != nil {
		t.Fatal(err)
	}

	before, err := s.RecordListedRepositories([]ListedRepository{
		{Repository: "acme/new", DefaultBranch: "main", ReplaceProperties: true, Properties: []PropertyValue{{Name: "team", Value: "blue"}}},
		{Repository: "acme/dependency"},
		{Repository: "acme/service", Properties: []PropertyValue{{Name: "team", Value: "green"}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"", OriginUpstream, OriginSeed}; !slices.Equal(before, want) {
		t.Errorf("before = %q; want %q", before, want)
	}
	if origin, err := s.RepositoryOrigin("acme/dependency"); err != nil || origin != OriginSeed {
		t.Errorf("acme/dependency is %q (%v); want promoted to %q", origin, err, OriginSeed)
	}
	if branch, known, err := s.DefaultBranch("acme/service"); err != nil || !known || branch != "trunk" {
		t.Errorf("acme/service builds from %q (known=%v, %v); want trunk kept, the listing named none", branch, known, err)
	}
	if branch, _, err := s.DefaultBranch("acme/new"); err != nil || branch != "main" {
		t.Errorf("acme/new builds from %q (%v); want main", branch, err)
	}
	// red is kept because the listing did not carry the repository's values; blue is new.
	for repo, team := range map[string]string{"acme/service": "red", "acme/new": "blue"} {
		if values, err := s.PropertyValues(repo); err != nil || len(values) != 1 || values[0].Value != team {
			t.Errorf("%s carries %+v (%v); want %s", repo, values, err, team)
		}
	}
}

// The default branch is read back as recorded, and a repository nobody enumerated has none: a gate
// that reads "main" from it is acting on a guess.
func TestARepositoryNobodyEnumeratedHasNoDefaultBranch(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	if branch, known, err := s.DefaultBranch("acme/service"); err != nil || known || branch != "" {
		t.Errorf("DefaultBranch = %q (known=%v, %v), want nothing on record", branch, known, err)
	}
	if err := s.SetDefaultBranch("acme/service", "trunk"); err != nil {
		t.Fatalf("SetDefaultBranch: %v", err)
	}
	if branch, known, err := s.DefaultBranch("acme/service"); err != nil || !known || branch != "trunk" {
		t.Errorf("DefaultBranch = %q (known=%v, %v), want trunk", branch, known, err)
	}
}

// Absent is not unprotected. A repository nobody asked about and one that protects nothing are a
// coverage gap and a finding respectively, and a gate that reads the first as the second reports a
// policy as satisfied because it was never evaluated.
func TestARepositoryNobodyAskedAboutIsNotReportedAsUnprotected(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	if branches, asked, err := s.ProtectedBranches("acme/service"); err != nil || asked {
		t.Errorf("reported as asked (%v) with %v, want the question recorded as unasked", err, branches)
	}
	if _, err := s.SetProtectedBranches("acme/service", nil); err != nil {
		t.Fatalf("SetProtectedBranches: %v", err)
	}
	if branches, asked, err := s.ProtectedBranches("acme/service"); err != nil || !asked || len(branches) != 0 {
		t.Errorf("a repository asked about and found unprotected reads asked=%v with %v (%v)", asked, branches, err)
	}
}

// Protection is removed as well as granted, so the whole answer replaces the previous one. Merging
// would leave a branch reported as protected long after it stopped being.
func TestUnprotectingABranchRemovesIt(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	if _, err := s.SetProtectedBranches("acme/service", []string{"main", "release"}); err != nil {
		t.Fatalf("SetProtectedBranches: %v", err)
	}
	if _, err := s.SetProtectedBranches("acme/service", []string{"main"}); err != nil {
		t.Fatalf("SetProtectedBranches (second): %v", err)
	}

	branches, _, err := s.ProtectedBranches("acme/service")
	if err != nil {
		t.Fatalf("ProtectedBranches: %v", err)
	}
	if len(branches) != 1 || branches[0] != "main" {
		t.Errorf("branches = %v, want only main", branches)
	}
}
