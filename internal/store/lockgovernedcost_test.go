package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// skewedLockCorpus is locked repositories locking the one action every repository runs, beside
// repositories that run it unlocked: the shape of an organization, where actions/checkout is
// everybody's dependency.
func skewedLockCorpus(t *testing.T, locked, unlocked int) *Store {
	t.Helper()
	s := newTestStore(t)
	w := NewWriter(s, 0)
	add := adder(t, w)
	add(Node{Key: "actions/checkout", Kind: "action", Owner: "actions", Repo: "checkout", IsExternal: true})
	for i := range locked + unlocked {
		repo := fmt.Sprintf("octo/r%04d", i)
		id, err := s.UpsertRepository(repo, "")
		if err != nil {
			t.Fatal(err)
		}
		workflow, step := repo+"/.github/workflows/ci.yml", "step:"+repo+":.github/workflows/ci.yml:build:0"
		add(Node{Key: workflow, Kind: "workflow", RepositoryID: id})
		add(Node{Key: step, Kind: "step", RepositoryID: id, ContainerKey: workflow})
		if err := w.AddEdge(Edge{Key: repo + ":ci:5", SrcKey: step, DstKey: "actions/checkout",
			Kind: "step-uses-action", RefRaw: "actions/checkout@v4", RefValue: "v4",
			FilePath: ".github/workflows/ci.yml", StartLine: 5, RepositoryID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	for i := range locked {
		repo, commit := fmt.Sprintf("octo/r%04d", i), fmt.Sprintf("c%039d", i)
		if err := s.RecordLockReading(repo, commit, testReader,
			[]LockCoverage{{Coverage: "covered", Schema: "v0.0.2"}}, LockGraph{
				Dependencies: []LockDependency{{Pin: "actions/checkout@v4", Owner: "actions", Repo: "checkout",
					Ref: "v4", Algorithm: "sha1", Digest: fmt.Sprintf("%040d", i)}},
				WorkflowPins: []LockWorkflowPin{{WorkflowPath: ".github/workflows/ci.yml", Pin: "actions/checkout@v4"}},
			}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, ref, owner, repo, depth, status, enqueued_at, resolved_sha)
			VALUES (?, '', 'octo', ?, 0, 'done', '2026-11-28T00:00:00Z', ?)`, repo, repo[5:], commit); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// Which locks govern which edges is asked of every repository at once on every derivation, and reached
// from the dependency's end an action every repository runs is every repository's edge. Whatever order
// it joins in, PostgreSQL reads edges only through the repositories the locks are about.
func TestWhatLocksGovernIsReadThroughEachRepositoryNotEachDependency(t *testing.T) {
	s := skewedLockCorpus(t, 3, 5)
	governed, err := s.LockGovernedEdges()
	if err != nil {
		t.Fatal(err)
	}
	if len(governed) != 3 {
		t.Fatalf("%d edges governed; want each locked repository's one", len(governed))
	}
	if !s.db.postgres {
		t.Skip("SQLite joins in the written order")
	}

	translated, err := postgresSQL(lockGovernedQuery(everyRepository))
	if err != nil {
		t.Fatal(err)
	}
	var document string
	if err := s.db.raw.QueryRow("EXPLAIN (FORMAT JSON) " + translated).Scan(&document); err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan planNode }
	if err := json.Unmarshal([]byte(document), &plans); err != nil {
		t.Fatal(err)
	}
	// The one read left is the walk outward, by source, from the composites a repository reached.
	outside := 0
	for _, where := range plans[0].Plan.reads("abom_edge", "") {
		if where != "CTE scoped_edge" && where != "CTE reach" {
			outside++
		}
	}
	if outside > 1 {
		t.Errorf("edges are read %d times beside the locked repositories' own; want only the walk out of their composites:\n%s", outside, document)
	}
}

// planNode is one node of PostgreSQL's JSON plan.
type planNode struct {
	Type     string     `json:"Node Type"`
	Rows     float64    `json:"Plan Rows"`
	Relation string     `json:"Relation Name"`
	Subplan  string     `json:"Subplan Name"`
	Plans    []planNode `json:"Plans"`
}

// reads names the common table expression, or "" for the query itself, of each place the plan reads relation.
func (n planNode) reads(relation, within string) []string {
	if n.Subplan != "" && strings.HasPrefix(n.Subplan, "CTE ") {
		within = n.Subplan
	}
	var out []string
	if n.Relation == relation {
		out = append(out, within)
	}
	for _, child := range n.Plans {
		out = append(out, child.reads(relation, within)...)
	}
	return out
}

// groupsOf is how many groups PostgreSQL expects from every aggregate that reads relation.
func (n planNode) groupsOf(relation string) float64 {
	if n.Type == "Aggregate" && len(n.reads(relation, "")) > 0 {
		return n.Rows
	}
	var total float64
	for _, child := range n.Plans {
		total += child.groupsOf(relation)
	}
	return total
}
