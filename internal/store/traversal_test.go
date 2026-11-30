package store

import "testing"

// GitHub names a repository in any case and the closure compares names that way, so a walk from a
// repository reads the same dependencies whatever case it is asked in.
func TestARepositorysDependenciesAreReadInAnyCase(t *testing.T) {
	s := newTestStore(t)
	app, err := s.UpsertRepository("Octo/App", "")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(s, 0)
	add := adder(t, w)
	add(Node{Key: "Octo/App/.github/workflows/ci.yml", Kind: "workflow", RepositoryID: app, Path: ".github/workflows/ci.yml"})
	add(Node{Key: "actions/checkout", Kind: "action", Owner: "actions", Repo: "checkout", IsExternal: true})
	if err := w.AddEdge(Edge{Key: "ci->checkout", SrcKey: "Octo/App/.github/workflows/ci.yml",
		DstKey: "actions/checkout", Kind: EdgeKindStepUsesAction, RepositoryID: app}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	deps, err := s.RepositoryDependenciesOf("octo/app")
	if err != nil || len(deps) != 1 {
		t.Errorf("octo/app depends on %v, %v; want actions/checkout, which Octo/App names", deps, err)
	}
	calls, err := s.DependencyCallsOf("octo/app")
	if err != nil || len(calls) != 1 {
		t.Errorf("octo/app calls %v, %v; want actions/checkout, which Octo/App names", calls, err)
	}
}
