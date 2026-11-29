package store

import "testing"

// The default branch is a current fact and must be absent until somebody observes it. A gate that
// reads "main" from a repository nobody enumerated is acting on a guess.
func TestARepositoryNobodyEnumeratedHasNoDefaultBranch(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	branch, known, err := s.DefaultBranch("acme/service")
	if err != nil {
		t.Fatalf("DefaultBranch: %v", err)
	}
	if known || branch != "" {
		t.Errorf("DefaultBranch = %q (known=%v), want nothing on record", branch, known)
	}
}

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

	if want := []string{"", OriginUpstream, OriginSeed}; len(before) != 3 || before[0] != want[0] || before[1] != want[1] || before[2] != want[2] {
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
	if values, err := s.PropertyValues("acme/service"); err != nil || len(values) != 1 || values[0].Value != "red" {
		t.Errorf("acme/service carries %+v (%v); want red kept, the listing did not carry its values", values, err)
	}
	if values, err := s.PropertyValues("acme/new"); err != nil || len(values) != 1 || values[0].Value != "blue" {
		t.Errorf("acme/new carries %+v (%v); want blue", values, err)
	}
}

func TestTheDefaultBranchIsReadBackAsRecorded(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	if err := s.SetDefaultBranch("acme/service", "trunk"); err != nil {
		t.Fatalf("SetDefaultBranch: %v", err)
	}

	branch, known, err := s.DefaultBranch("acme/service")
	if err != nil {
		t.Fatalf("DefaultBranch: %v", err)
	}
	if !known || branch != "trunk" {
		t.Errorf("DefaultBranch = %q (known=%v), want trunk", branch, known)
	}
}

// Absent is not unprotected. A repository nobody asked about and one that protects nothing are a
// coverage gap and a finding respectively, and a gate that reads the first as the second reports a
// policy as satisfied because it was never evaluated.
func TestARepositoryNobodyAskedAboutIsNotReportedAsUnprotected(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	branches, asked, err := s.ProtectedBranches("acme/service")
	if err != nil {
		t.Fatalf("ProtectedBranches: %v", err)
	}
	if asked {
		t.Errorf("reported as asked with %v, want the question recorded as unasked", branches)
	}
}

func TestARepositoryThatProtectsNothingIsDistinguishableFromOneNobodyAsked(t *testing.T) {
	s := newTestStore(t)
	seedOwnedRepo(t, s, "acme/service")

	if _, err := s.SetProtectedBranches("acme/service", nil); err != nil {
		t.Fatalf("SetProtectedBranches: %v", err)
	}

	branches, asked, err := s.ProtectedBranches("acme/service")
	if err != nil {
		t.Fatalf("ProtectedBranches: %v", err)
	}
	if !asked {
		t.Error("a repository that was asked about reports as unasked")
	}
	if len(branches) != 0 {
		t.Errorf("branches = %v, want none", branches)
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
