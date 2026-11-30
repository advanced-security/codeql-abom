package store

import (
	"fmt"
	"testing"
)

// lockedOrganization is n repositories, each a workflow that uses one action its own lock pins, read
// at the commit the queue holds it at: an organization where every repository is locked, as the
// simulated enterprise's are and a locked enterprise's would be.
func lockedOrganization(t *testing.T, n int) *Store {
	t.Helper()
	s := newTestStore(t)
	if err := s.CreateIndexes(); err != nil {
		t.Fatal(err)
	}
	w := NewWriter(s, 0)
	if err := w.AddNode(Node{Key: "actions/checkout", Kind: "action", Owner: "actions", Repo: "checkout", IsExternal: true}); err != nil {
		t.Fatal(err)
	}
	const workflow = ".github/workflows/ci.yml"
	for i := range n {
		name := fmt.Sprintf("org/repo-%03d", i)
		id, err := s.UpsertRepository(name, "https://github.com/"+name)
		if err != nil {
			t.Fatal(err)
		}
		holder := name + "/" + workflow
		step := "step:" + name + ":" + workflow + ":build:0"
		for _, node := range []Node{
			{Key: holder, Kind: "workflow", RepositoryID: id, Path: workflow},
			{Key: step, Kind: "step", RepositoryID: id, Path: workflow, ContainerKey: holder},
		} {
			if err := w.AddNode(node); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.AddEdge(Edge{Key: name + ":" + workflow + ":9:15", SrcKey: step, DstKey: "actions/checkout",
			Kind: "step-uses-action", RefRaw: "actions/checkout@v4", RefValue: "v4", FilePath: workflow,
			StartLine: 9, StartColumn: 15, RepositoryID: id}); err != nil {
			t.Fatal(err)
		}
		commit := lockedCommit(i)
		if err := s.RecordLockReading(name, commit, testReader, []LockCoverage{{Coverage: "covered"}}, LockGraph{
			Dependencies: []LockDependency{{Pin: "actions/checkout@v4", Owner: "actions", Repo: "checkout", Ref: "v4",
				ResolvedFrom: "v4", Algorithm: "sha1", Digest: "11d5960a326750d5838078e36cf38b85af677262"}},
			WorkflowPins: []LockWorkflowPin{{WorkflowPath: workflow, Pin: "actions/checkout@v4"}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, depth, status, enqueued_at, resolved_sha)
			VALUES (?, 'org', ?, 0, 'done', '2026-11-01T00:00:00Z', ?)`, name, fmt.Sprintf("repo-%03d", i), commit); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if s.db.postgres {
		// The statistics a crawled organization's tables have, which the planner chooses by.
		if _, err := s.db.raw.Exec(`ANALYZE`); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func lockedCommit(i int) string { return fmt.Sprintf("%040x", i+1) }

// What a lock selects is read the same in the written order as in any other: one repository among
// several locked ones, at the commit being settled.
func TestALockSelectsWhatItPinsAmongOtherLockedRepositories(t *testing.T) {
	s := lockedOrganization(t, 3)

	selected, err := s.LockSelectedDependencies("org/repo-001", lockedCommit(1))

	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || selected[0].NodeKey != "actions/checkout" ||
		selected[0].Commit != "11d5960a326750d5838078e36cf38b85af677262" {
		t.Errorf("the lock selects %+v; want actions/checkout at the commit it pins", selected)
	}
}
