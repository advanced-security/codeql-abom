package store

import (
	"strings"
	"testing"
)

// A claim reads the pending queue in the order it claims rather than sorting every pending row for the
// few it takes, and a standing pool claims as each slot frees. Sorting is refused, so a plan that still
// sorts has no index that serves the order.
func TestAClaimReadsThePendingQueueInItsOrderRatherThanSortingIt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateIndexes(); err != nil {
		t.Fatal(err)
	}
	query := claimQuery(insideMirroredClosure, s.db.postgres)
	args := []any{"2026-11-28T00:00:00Z", 1}

	var lines []string
	if s.db.postgres {
		lines = postgresPlan(t, s, query, args, `SET LOCAL enable_sort = off`)
	} else {
		lines = sqlitePlan(t, s, query, args...)
	}

	text := strings.Join(lines, "\n")
	if strings.Contains(text, "Sort") || strings.Contains(text, "TEMP B-TREE FOR ORDER BY") {
		t.Errorf("a claim sorts the pending queue:\n%s", text)
	}
	if !s.db.postgres && !strings.Contains(text, "PRIMARY KEY (repository=?)") {
		t.Errorf("a claim does not look the rows it considers up in the closure by name:\n%s", text)
	}
}
