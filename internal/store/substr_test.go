package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// substrCases are SUBSTR's forms the store writes, past either end, backwards and with NULLs.
var substrCases = []string{
	"SUBSTR('2026-01-02T03:04:05.123Z', -1)", "SUBSTR('2026-01-02T03:04:05.123Z', 1, 19)",
	"SUBSTR('2026-01-02T03:04:05.123Z', 21, 3)", "SUBSTR('abcdef', 0)", "SUBSTR('abcdef', 0, 2)",
	"SUBSTR('abcdef', -3, 2)", "SUBSTR('abcdef', -10, 4)", "SUBSTR('abcdef', 3, -2)", "SUBSTR('abcdef', -2, -3)",
	"SUBSTR('abcdef', 4, 0)", "SUBSTR('abcdef', 9)", "SUBSTR('abcdef', 2, 99)", "SUBSTR(NULL, 2)",
	"SUBSTR('abcdef', NULL)", "SUBSTR(NULL, 1, 2)", "SUBSTR('abcdef', NULL, 2)", "SUBSTR('abcdef', 2, NULL)",
}

func substrAnswers(t *testing.T, db *database) []string {
	t.Helper()
	out := make([]string, 0, len(substrCases))
	for _, expr := range substrCases {
		var got sql.NullString
		if err := db.QueryRow("SELECT " + expr).Scan(&got); err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		out = append(out, fmt.Sprintf("%s = %q (%v)", expr, got.String, got.Valid))
	}
	return out
}

// The store answers SUBSTR as SQLite does on either backend: PostgreSQL's own counts from another
// origin and refuses a negative length, and the queue sorts and the walks compare by what it answers.
func TestSubstrAnswersAsSQLiteDoesOnEitherBackend(t *testing.T) {
	s := newTestStore(t)
	sqlite, err := Open(filepath.Join(t.TempDir(), "sqlite.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()

	got, want := substrAnswers(t, s.db), substrAnswers(t, sqlite.db)

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("SUBSTR answered\n%s\nwhere SQLite answers\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// On PostgreSQL SUBSTR is inlined into the statement, not called for each row: the queue's order pads two
// timestamps with it on every claim.
func TestSubstrIsInlinedIntoTheStatementOnPostgreSQL(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite's SUBSTR is its own")
	}
	rows, err := s.db.raw.Query(`EXPLAIN (VERBOSE) SELECT abom_substr3(node_key, 2, 3), abom_substr2(node_key, -1) FROM abom_frontier`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(plan, "\n"); strings.Contains(text, "abom_substr") {
		t.Errorf("SUBSTR is called for each row:\n%s", text)
	}
}
