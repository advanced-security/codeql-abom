package store

import (
	"database/sql"
	"testing"
)

// sqlitePlan is SQLite's plan for query, a step a line.
func sqlitePlan(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explaining %s: %v", query, err)
	}
	return planLines(t, rows, func(r *sql.Rows) (string, error) {
		var id, parent, notUsed int
		var detail string
		return detail, r.Scan(&id, &parent, &notUsed, &detail)
	})
}

// postgresPlan is PostgreSQL's plan for query as it would run it, after settings in its transaction.
func postgresPlan(t *testing.T, s *Store, query string, args []any, settings ...string) []string {
	t.Helper()
	tx, err := s.db.raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, setting := range settings {
		if _, err := tx.Exec(setting); err != nil {
			t.Fatal(err)
		}
	}
	translated, err := postgresSQL(query)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("EXPLAIN "+translated, dbArgs(true, args)...)
	if err != nil {
		t.Fatalf("explaining %s: %v", query, err)
	}
	return planLines(t, rows, func(r *sql.Rows) (string, error) {
		var line string
		return line, r.Scan(&line)
	})
}

func planLines(t *testing.T, rows *sql.Rows, scan func(*sql.Rows) (string, error)) []string {
	t.Helper()
	plan, err := collectRows(rows, scan)
	if err != nil {
		t.Fatalf("reading the query plan: %v", err)
	}
	return plan
}
