// Package postgrestest puts a test's store on the PostgreSQL a harness started, when it started one.
package postgrestest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lib/pq"
)

var (
	schemas atomic.Uint64
	targets sync.Map
)

// Target is the PostgreSQL connection URL a test's store at path opens, in a schema of its own that is
// dropped when the test ends, or "" where the store is SQLite: with no ABOM_TEST_POSTGRES_DSN, under
// ABOM_TEST_STORE_BACKEND=sqlite, or in a test named TestSQLite. The same path answers the same schema,
// so a store opened again finds what it wrote.
func Target(t testing.TB, path string) string {
	t.Helper()
	dsn := os.Getenv("ABOM_TEST_POSTGRES_DSN")
	backend := os.Getenv("ABOM_TEST_STORE_BACKEND")
	if backend != "" && backend != "sqlite" && backend != "postgres" {
		t.Fatalf("unknown ABOM_TEST_STORE_BACKEND %q", backend)
	}
	if strings.HasPrefix(t.Name(), "TestSQLite") || backend == "sqlite" {
		return ""
	}
	if dsn == "" {
		if backend == "postgres" {
			t.Fatal("ABOM_TEST_STORE_BACKEND=postgres requires ABOM_TEST_POSTGRES_DSN")
		}
		return ""
	}
	if prior, ok := targets.Load(path); ok {
		return prior.(string)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("store_test_%d_%d", os.Getpid(), schemas.Add(1))
	schema := pq.QuoteIdentifier(name)
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		_ = admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		targets.Delete(path)
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
		_ = admin.Close()
	})
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	targets.Store(path, u.String())
	return u.String()
}
