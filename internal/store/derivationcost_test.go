package store

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
)

// reachedNode is a node and repos repositories that can reach it.
func reachedNode(t *testing.T, s *Store, repos int) (int64, []int64) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO abom_node (node_key, node_kind) VALUES ('octo-org/action', 'action')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO repository (repository_full_name, repository_url) SELECT 'octo-org/repository-' || i, '' FROM n`,
		repos-1); err != nil {
		t.Fatal(err)
	}
	var node int64
	if err := s.db.QueryRow(`SELECT row_id FROM abom_node WHERE node_key = 'octo-org/action'`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	ids, err := queryAll(s, "reading repositories", func(r *sql.Rows) (int64, error) {
		var id int64
		return id, r.Scan(&id)
	}, `SELECT row_id FROM repository ORDER BY row_id`)
	if err != nil {
		t.Fatal(err)
	}
	return node, ids
}

// reachRowsOf is what storing w should leave, in storedReachRows' form.
func reachRowsOf(w ReachWrite) []string {
	var out []string
	steps, jobs, workflows := 0, 0, 0
	for id, c := range w.Repositories {
		out = append(out, fmt.Sprintf("reach %d %d %d %d %d", id, c.Hops, c.Steps, c.Jobs, c.Workflows))
		steps, jobs, workflows = steps+c.Steps, jobs+c.Jobs, workflows+c.Workflows
	}
	for commit, at := range w.Versions {
		for id, hops := range at {
			out = append(out, fmt.Sprintf("version %s %d %d", commit, id, hops))
		}
	}
	return append(out, fmt.Sprintf("rollup %d %d %d %d %d %d", len(w.Repositories), steps, jobs, workflows,
		w.MaxDepth, w.RefsInUse))
}

// storedReachRows reads back node's reach, by repository, by version and rolled up.
func storedReachRows(t *testing.T, s *Store, node int64) []string {
	t.Helper()
	var got []string
	for _, q := range []string{
		`SELECT 'reach ' || repository_row_id || ' ' || hops || ' ' || steps || ' ' || jobs || ' ' || workflows
		   FROM abom_node_reach WHERE node_row_id = ?`,
		`SELECT 'version ' || commit_sha || ' ' || repository_row_id || ' ' || hops
		   FROM abom_node_version_reach WHERE node_row_id = ?`,
		`SELECT 'rollup ' || dependent_repos || ' ' || dependent_steps || ' ' || dependent_jobs || ' ' ||
		        dependent_workflows || ' ' || max_depth || ' ' || refs_in_use
		   FROM abom_blast_radius WHERE node_row_id = ?`,
	} {
		rows, err := queryAll(s, "reading back", func(r *sql.Rows) (string, error) {
			var row string
			return row, r.Scan(&row)
		}, q, node)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, rows...)
	}
	return got
}

func sameRows(t *testing.T, got, want []string) {
	t.Helper()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("stored %d rows that differ from the %d written", len(got), len(want))
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("first difference: stored %q, wrote %q", got[i], want[i])
			}
		}
	}
}
