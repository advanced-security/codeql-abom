package serve

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// A read on the interface waits behind whatever write holds the writer's connection. The read pool is
// a connection of its own to the same database, which PostgreSQL answers from what is committed while
// the write goes on.
func TestReadPoolAnswersWhileAWriteHoldsTheStore(t *testing.T) {
	target := postgresDatabase(t)
	// A PostgreSQL database has no key directory of its own, and every control is a signed decision.
	keys := t.TempDir()
	primary, err := store.OpenBackend(target, store.Options{AuthzDir: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = primary.Close() })
	if err := primary.Migrate(); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenBackend(target, store.Options{ReadOnly: true, AuthzDir: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	s := &Server{Store: primary, ReadPool: pool}
	handler := s.Handler()

	writer, ok := primary.(*store.Store)
	if !ok {
		t.Fatalf("the primary is a %T, so nothing here can hold its connection", primary)
	}
	held, err := writer.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()

	// The Discovery page polls its status as the summary is read, and both waited.
	for _, path := range []string{"/api/summary", "/api/discovery/status"} {
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, localRequest(http.MethodGet, path, nil))
			answered <- response
		}()
		select {
		case response := <-answered:
			if response.Code != http.StatusOK {
				t.Fatalf("%s answered %d: %s", path, response.Code, response.Body)
			}
			if source := response.Header().Get("X-Abom-Read-Source"); source != "read-pool" {
				t.Errorf("%s was read from %q; want the read pool", path, source)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s waited behind a write holding the store's connection", path)
		}
	}
}

// postgresDatabase is a fresh database on the harness's PostgreSQL. It skips outside the harness.
func postgresDatabase(t *testing.T) string {
	t.Helper()
	if os.Getenv("ABOM_TEST_STORE_BACKEND") == "" {
		t.Skip("needs the Docker PostgreSQL harness: run make backend-test")
	}
	target, err := url.Parse(os.Getenv("ABOM_TEST_POSTGRES_DSN"))
	container := os.Getenv("ABOM_TEST_POSTGRES_CONTAINER")
	if err != nil || target.User == nil || container == "" {
		t.Fatal("the PostgreSQL harness supplied no primary; run make backend-test")
	}
	user := target.User.Username()
	name := "abom_" + strings.ToLower(rand.Text())
	if err := psql(container, user, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := psql(container, user, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	target.Path = "/" + name
	return target.String()
}

// psql runs one statement inside a harness container, where the server and its superuser are local.
func psql(container, user, statement string) error {
	output, err := exec.Command("docker", "exec", container, "psql", "--username", user, "--dbname", "postgres",
		"--no-psqlrc", "--set", "ON_ERROR_STOP=1", "--command", statement).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", statement, err, output)
	}
	return nil
}

// Every read the interface makes is answered from the read pool where there is one, so none waits
// behind a write; only what this process holds beside the store is read where it is held.
func TestEveryInterfaceReadIsAnsweredFromTheReadPool(t *testing.T) {
	s, st := newServer(t)
	s.ReadPool = st
	handler := s.Handler()
	pooled := map[string]bool{}
	for _, rt := range s.table() {
		if !strings.HasPrefix(rt.pattern, "GET /api/") {
			continue
		}
		_, path := concrete(rt.pattern)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, localRequest(http.MethodGet, path, nil))
		pooled[rt.pattern] = w.Header().Get("X-Abom-Read-Source") == "read-pool"
		if want := rt.reads == pool; pooled[rt.pattern] != want {
			t.Errorf("%s read from the pool: %v, want %v", rt.pattern, pooled[rt.pattern], want)
		}
	}
	for _, pattern := range []string{"GET /api/frontier", "GET /api/nodes", "GET /api/pinning", "GET /api/checks",
		"GET /api/discovery/objective", "GET /api/accounts", "GET /api/runs", "GET /api/summary",
		"GET /api/discovery/status"} {
		if !pooled[pattern] {
			t.Errorf("%s waits on the writer's connection", pattern)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, controlRequest("/api/discovery/start"))
	if got := w.Header().Get("X-Abom-Read-Source"); got != "primary" {
		t.Errorf("a control was answered from %q; want the writer", got)
	}
}
