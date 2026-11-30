// Package storetest opens the store a test outside package store works against, on PostgreSQL when the
// harness started one, and reads its rows back.
package storetest

import (
	"cmp"
	"path/filepath"
	"sync"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/store/postgrestest"
)

// paths are where each store Open made lives, so Reopen can open it again.
var paths sync.Map

// Open is a migrated store of the test's own, closed when the test ends.
func Open(t testing.TB) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "abom.db")
	s := openAt(t, path, store.Options{BulkLoad: true})
	if err := s.Migrate(); err != nil {
		t.Fatalf("migrating the test store: %v", err)
	}
	paths.Store(s, path)
	t.Cleanup(func() { paths.Delete(s) })
	return s
}

// Reopen opens the database s, which Open made, again on a connection of its own.
func Reopen(t testing.TB, s *store.Store) *store.Store {
	t.Helper()
	path, ok := paths.Load(s)
	if !ok {
		t.Fatal("reopening a store storetest.Open did not make")
	}
	return openAt(t, path.(string), store.Options{})
}

// openAt opens the store at path, or the PostgreSQL schema standing for it, closed when the test ends.
func openAt(t testing.TB, path string, opts store.Options) *store.Store {
	t.Helper()
	target := path
	if dsn := postgrestest.Target(t, path); dsn != "" {
		// Beside the path, as SQLite would put it, so a reopened target keeps its key.
		opts.AuthzDir, target = cmp.Or(opts.AuthzDir, store.DefaultAuthzDir(path)), dsn
	}
	b, err := store.OpenBackend(target, opts)
	if err != nil {
		t.Fatalf("opening the test store: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b.(*store.Store)
}

// Exec runs a fixture's statement, failing the test at an error.
func Exec(t testing.TB, s *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := s.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// Int reads the one integer query answers, such as a row id, failing the test at an error.
func Int(t testing.TB, s *store.Store, query string, args ...any) int64 {
	t.Helper()
	var out int64
	if err := s.DB().QueryRow(query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}
