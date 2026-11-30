package store

import (
	"fmt"
	"testing"
)

// rewrites is how often the open transaction has rewritten table's rows.
func rewrites(t *testing.T, tx *transaction, table string) int {
	t.Helper()
	var n int
	if err := tx.QueryRow(`SELECT COALESCE(SUM(n_tup_upd), 0) FROM pg_stat_xact_user_tables
		WHERE relname = ? AND schemaname = current_schema()`, table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A transaction rewrites the change counter and the store's revision once, not once a row or a statement:
// PostgreSQL keeps every version of a row one transaction rewrites until it commits, and each rewrite
// walks all the versions before it.
func TestATransactionMovesTheChangeCounterAndTheRevisionOnce(t *testing.T) {
	for _, c := range []struct {
		name, table string
		writes      []string
	}{
		{"many tracked rows", "abom_commit_sequence", []string{
			`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
			 INSERT INTO repository (repository_full_name, repository_url) SELECT 'octo-org/repository-' || i, '' FROM n`,
			`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
			 INSERT INTO abom_node (node_key, node_kind) SELECT 'octo-org/action-' || i, 'action' FROM n`,
			`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
			 INSERT INTO abom_containment (owner_key, held_key, edge_kind) SELECT 'octo-org/app', 'octo-org/action-' || i, 'uses' FROM n`,
			`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
			 DELETE FROM abom_containment WHERE owner_key = 'octo-org/app' AND held_key IN (SELECT 'octo-org/action-' || i FROM n)`,
		}},
		{"many statements", "abom_store_revision", func() []string {
			var out []string
			for i := range 200 {
				out = append(out, fmt.Sprintf(`INSERT INTO abom_node (node_key, node_kind) VALUES ('octo-org/action-%d', 'action')`, i))
			}
			return out
		}()},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestStore(t)
			if !s.db.postgres {
				t.Skip("SQLite rewrites a row in place")
			}
			tx, err := s.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for _, write := range c.writes {
				if _, err := tx.Exec(write); err != nil {
					t.Fatal(err)
				}
			}
			if n := rewrites(t, tx, c.table); n > 1 {
				t.Errorf("one transaction rewrote %s %d times; want once", c.table, n)
			}
		})
	}
}

// A change that has readers read afresh does so after one in the same transaction that did not: the
// transaction has its sequence by then, and a reader whose cursor predates it would otherwise go on
// merging deltas across a change to what is in scope.
func TestAScopeChangeAfterOneThatResetsNothingStillResetsTheReaders(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, depth, status, score, enqueued_at)
		VALUES ('octo-org/tool', 'octo-org', 'tool', 1, 'pending', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE abom_frontier SET status = 'running' WHERE node_key = 'octo-org/tool'`); err != nil {
		t.Fatal(err)
	}

	if _, err := tx.Exec(`INSERT INTO repository (repository_full_name, repository_url) VALUES ('octo-org/new', '')`); err != nil {
		t.Fatal(err)
	}

	var value, resetAt int64
	if err := tx.QueryRow(`SELECT value, reset_at FROM abom_commit_sequence WHERE singleton = 1`).Scan(&value, &resetAt); err != nil {
		t.Fatal(err)
	}
	if resetAt != value {
		t.Errorf("a repository added after a claim in one transaction left readers reset at %d, the transaction at %d; want them reset at it", resetAt, value)
	}
}

// A change made after a generation's watermark, in the transaction that took it, is after it: a reader
// asking for what changed since that generation would otherwise never hear of it.
func TestAChangeAfterAWatermarkInTheSameTransactionIsAfterIt(t *testing.T) {
	s := newTestStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO repository (repository_full_name, repository_url) VALUES ('octo-org/before', '')`); err != nil {
		t.Fatal(err)
	}
	watermark, err := s.nextCommitWatermark(tx, false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := tx.Exec(`INSERT INTO repository (repository_full_name, repository_url) VALUES ('octo-org/after', '')`); err != nil {
		t.Fatal(err)
	}

	var after int64
	if err := tx.QueryRow(`SELECT value FROM abom_commit_sequence WHERE singleton = 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= watermark {
		t.Errorf("a change after the watermark %d left the counter at %d; want it past the watermark", watermark, after)
	}
}
