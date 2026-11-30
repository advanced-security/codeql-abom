package store

import (
	"fmt"
	"strings"
	"testing"
)

// Every settle brings back the removed nodes its edges name, and almost none ever are, so it looks only
// among the removed rather than among every node.
func TestBringingBackWhatASettleNamesLooksOnlyAmongTheRemoved(t *testing.T) {
	s := newTestStore(t)
	id, err := s.UpsertRepository("octo/app", "")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(s, 0)
	add := adder(t, w)
	for i := range 1000 {
		add(Node{Key: fmt.Sprintf("octo/action-%04d", i), Kind: "action", Owner: "octo", Repo: fmt.Sprintf("action-%04d", i), IsExternal: true})
		if i > 0 {
			if err := w.AddEdge(Edge{Key: fmt.Sprintf("octo/app->octo/action-%04d", i), SrcKey: fmt.Sprintf("octo/action-%04d", i-1),
				DstKey: fmt.Sprintf("octo/action-%04d", i), Kind: "step-uses-action", RepositoryID: id,
				FilePath: ".github/workflows/ci.yml", StartLine: i}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIndexes(); err != nil {
		t.Fatal(err)
	}
	query, args := reviveStatement([]string{"octo/app->octo/action-0001"})

	var plan []string
	if s.db.postgres {
		if _, err := s.db.raw.Exec(`ANALYZE abom_node; ANALYZE abom_edge`); err != nil {
			t.Fatal(err)
		}
		plan = postgresPlan(t, s, query, args)
	} else {
		plan = sqlitePlan(t, s, query, args...)
	}
	if text := strings.Join(plan, "\n"); strings.Contains(text, "Seq Scan on abom_node") || strings.Contains(text, "SCAN abom_node") {
		t.Errorf("a settle looks for removed nodes among every node:\n%s", text)
	}
}
