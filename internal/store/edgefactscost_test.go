package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A recursive step that cannot reach a unit's nodes by an index reads every edge for every unit it
// takes: on the crawled organization that was 16.6 s for 759 units with a finding behind them, all
// of it holding the store's one connection, and webhook deliveries waited 21 s to be recorded.
func TestSQLiteEdgeFactClosuresReachAUnitsNodesByIndex(t *testing.T) {
	s := newTestStore(t)
	// As a serving database has them: the test store defers indexes as a bulk load does.
	if err := s.CreateIndexes(); err != nil {
		t.Fatalf("CreateIndexes: %v", err)
	}
	query, args := edgeFactsQuery()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explaining the edge facts: %v", err)
	}
	defer rows.Close()
	type step struct {
		id, parent int
		detail     string
	}
	var plan []step
	for rows.Next() {
		var p step
		var notused int
		if err := rows.Scan(&p.id, &p.parent, &notused, &p.detail); err != nil {
			t.Fatalf("scanning the query plan: %v", err)
		}
		plan = append(plan, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the query plan: %v", err)
	}

	// Parents precede their children, so one forward walk finds everything under a recursive step.
	recursive := map[int]bool{}
	steps := 0
	for _, p := range plan {
		if p.detail == "RECURSIVE STEP" {
			recursive[p.id] = true
			steps++
			continue
		}
		if !recursive[p.parent] {
			continue
		}
		recursive[p.id] = true
		if strings.HasPrefix(p.detail, "SCAN abom_edge") || strings.HasPrefix(p.detail, "SCAN abom_node") {
			t.Errorf("a recursive step reads a whole table for each unit it takes: %s", p.detail)
		}
	}
	if steps != 2 {
		t.Fatalf("found %d recursive steps, want the finding and ownership closures' 2", steps)
	}
}

// Each edge's route to a finding and its depth from an owned repository are joined from the sets the
// closures build, each read once: looked up per edge, PostgreSQL scanned both closures for every edge.
func TestPostgresReadsEachEdgeFactClosureOnceRatherThanPerEdge(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite builds an index for a CTE it searches per row")
	}
	query, args := edgeFactsQuery()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var explained string
	if err := tx.QueryRow("EXPLAIN (FORMAT JSON) "+query, args...).Scan(&explained); err != nil {
		t.Fatalf("explaining the edge facts: %v", err)
	}
	var plans []struct{ Plan map[string]any }
	if err := json.Unmarshal([]byte(explained), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("reading the plan: %v", err)
	}
	var walk func(node map[string]any, under string)
	walk = func(node map[string]any, under string) {
		// A hashed subplan or an init plan runs once; any other subplan runs for each row it filters.
		if name := fmt.Sprint(node["Subplan Name"]); node["Parent Relationship"] == "SubPlan" &&
			!strings.HasPrefix(name, "hashed") {
			under = name
		}
		if name := node["CTE Name"]; under != "" && node["Node Type"] == "CTE Scan" && (name == "flagged" || name == "owned") {
			t.Errorf("the %s closure is scanned again for each edge, under %s", name, under)
		}
		children, _ := node["Plans"].([]any)
		for _, c := range children {
			if child, ok := c.(map[string]any); ok {
				walk(child, under)
			}
		}
	}
	walk(plans[0].Plan, "")
}
