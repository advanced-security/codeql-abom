package store

import (
	"encoding/json"
	"strings"
	"testing"
)

// The graph node query must not re-read the frontier once per node.
// The guard asserts the plan shape, not elapsed time, so corpus size cannot hide the cost.
// Correlation inside a materialized CTE is allowed because it runs before the per-node pass.
func TestSQLiteGraphNodeQueryDoesNotRereadTheFrontierPerNode(t *testing.T) {
	for _, shape := range []struct {
		name string
		opts FullGraphOptions
	}{
		{"unfiltered", FullGraphOptions{}},
		// Each scope brings a CTE of its own, and both must be computed before the per-node pass
		// rather than consulted from inside it. Asked for together because a graph narrowed to one
		// group *and* to what the operator owns intersects them, which is when there are two.
		{"scoped and filtered", FullGraphOptions{
			Scope:        ScopeOwned,
			GroupSources: []string{"octo-org/app"},
		}},
		{"supply chain and filtered", FullGraphOptions{
			Scope:        ScopeSupplyChain,
			GroupSources: []string{"octo-org/app"},
		}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			assertNoPerNodeCorrelation(t, shape.opts)
		})
	}
}

// PostgreSQL cannot estimate the groups of a rollup grouped over a UNION ALL, and joins it to every node
// in a nested loop. Which join it picks depends on the organization's statistics; the estimate that made
// it pick that one is what a test can hold.
func TestPostgresKnowsHowManyRowsTheFrontierRollupHas(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("TestSQLiteGraphNodeQueryDoesNotRereadTheFrontierPerNode guards SQLite")
	}
	if _, err := s.db.raw.Exec(`
		INSERT INTO abom_node (node_key, node_kind, owner, repo, is_external)
		SELECT 'octo/action-' || i, 'action', 'octo', 'action-' || i, 1 FROM generate_series(1, 3000) i;
		INSERT INTO abom_frontier (node_key, ref, owner, repo, depth, status, score, enqueued_at)
		SELECT 'octo/action-' || i, 'v1', 'octo', 'action-' || i, 1, 'pending', 0, '2026-11-28T00:00:00Z'
		  FROM generate_series(1, 3000) i;
		INSERT INTO abom_frontier (node_key, ref, owner, repo, depth, status, score, enqueued_at)
		SELECT 'octo/repository-' || i, '', 'octo', 'repository-' || i, 0, 'done', 0, '2026-11-28T00:00:00Z'
		  FROM generate_series(1, 3000) i;
		ANALYZE`); err != nil {
		t.Fatal(err)
	}
	query, args := graphNodesQuery(collapsedDisplay, 0, FullGraphOptions{})
	translated, err := postgresSQL(query)
	if err != nil {
		t.Fatal(err)
	}
	var document string
	if err := s.db.raw.QueryRow("EXPLAIN (FORMAT JSON) "+translated, dbArgs(true, args)...).Scan(&document); err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan planNode }
	if err := json.Unmarshal([]byte(document), &plans); err != nil {
		t.Fatal(err)
	}
	// A group for each of 6,000 queue keys, and again for each of the 3,000 repositories among them.
	if groups := plans[0].Plan.groupsOf("abom_frontier"); groups < 9000 {
		t.Errorf("PostgreSQL expects %.0f groups of the frontier where there are 9,000:\n%s", groups, document)
	}
}

func assertNoPerNodeCorrelation(t *testing.T, opts FullGraphOptions) {
	t.Helper()
	s := newTestStore(t)
	if _, err := s.declaredEdgeTable(opts.Mode); err != nil {
		t.Fatal(err)
	}

	query, args := graphNodesQuery(collapsedDisplay, 0, opts)

	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explaining the graph node query: %v", err)
	}
	defer rows.Close()

	type step struct {
		id, parent int
		detail     string
	}
	var plan []step
	for rows.Next() {
		var s step
		var notused int
		if err := rows.Scan(&s.id, &s.parent, &notused, &s.detail); err != nil {
			t.Fatalf("scanning the query plan: %v", err)
		}
		plan = append(plan, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the query plan: %v", err)
	}

	// A materialized CTE is computed once, before the per-node pass reads it, so a correlation
	// inside one costs a pass over that CTE's own rows rather than a pass per node. Parents
	// precede their children in this output, so one forward walk marks every descendant.
	//
	// A closure reaches the plan as an uncorrelated LIST SUBQUERY rather than a MATERIALIZE —
	// SQLite builds it once and hangs a bloom filter off it, which it would not do for something
	// re-evaluated per row. It writes "CORRELATED" on any subquery that depends on the outer row,
	// so the absence of that word is the evidence, not an assumption about the shape.
	precomputed := map[int]bool{}
	var details []string
	for _, s := range plan {
		details = append(details, s.detail)
		if strings.HasPrefix(s.detail, "MATERIALIZE") || strings.HasPrefix(s.detail, "CO-ROUTINE") ||
			strings.HasPrefix(s.detail, "LIST SUBQUERY") || precomputed[s.parent] {
			precomputed[s.id] = true
		}
	}

	for _, s := range plan {
		// A correlated scan in the per-node pass is the re-read. A single ungrouped pass over the
		// frontier to build an aggregate is a scan too, and is the fix rather than the defect, so
		// the correlation is what this looks for.
		if strings.Contains(s.detail, "CORRELATED") && !precomputed[s.id] && !precomputed[s.parent] {
			t.Errorf("the query plan still runs a correlated subquery per node:\n\t%s",
				strings.Join(details, "\n\t"))
			break
		}
	}
}
