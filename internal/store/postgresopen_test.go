package store

import (
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestMalformedPostgresURLsDoNotLeakCredentialsThroughDriverErrors(t *testing.T) {
	backend, err := OpenBackend("postgres://operator:top-secret@localhost/%zz", Options{})
	if backend != nil {
		_ = backend.Close()
		t.Fatal("malformed connection returned a backend")
	}
	if err == nil {
		t.Fatal("malformed connection succeeded")
	}
	for _, credential := range []string{"operator", "top-secret"} {
		if strings.Contains(err.Error(), credential) {
			t.Fatalf("driver error exposed connection credentials: %v", err)
		}
	}
}

// ABOM's reads are small queries over views PostgreSQL overestimates, which JIT compiles for longer than
// they run, so a store's sessions run without it unless the connection URL says otherwise.
func TestAStoresSessionsDoNotCompileTheirQueries(t *testing.T) {
	dsn := os.Getenv("ABOM_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("needs ABOM_TEST_POSTGRES_DSN, as make test-postgres sets it")
	}
	asked, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := asked.Query()
	q.Set("jit", "on")
	asked.RawQuery = q.Encode()
	for _, c := range []struct{ dsn, want string }{{dsn, "off"}, {asked.String(), "on"}} {
		for _, readOnly := range []bool{false, true} {
			s, err := openPostgres(c.dsn, Options{AuthzDir: t.TempDir(), ReadOnly: readOnly})
			if err != nil {
				t.Fatal(err)
			}
			var got string
			err = s.db.raw.QueryRow(`SELECT current_setting('jit')`).Scan(&got)
			_ = s.Close()
			if err != nil || got != c.want {
				t.Errorf("a session opened read-only %v from a URL asking jit %q compiles with jit %q (%v)",
					readOnly, c.want, got, err)
			}
		}
	}
}

// PostgreSQL runs a query to its end whoever is left to read it. A whole-graph read a coordinator left
// when it was replaced ran on for half an hour, and the next coordinator's start waited behind it for
// a lock the whole time. A store's sessions have the server look for their client while they run.
func TestAQueryOutlivesNoCoordinator(t *testing.T) {
	dsn := os.Getenv("ABOM_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("needs ABOM_TEST_POSTGRES_DSN, as make test-postgres sets it")
	}
	for _, readOnly := range []bool{false, true} {
		s, err := openPostgres(dsn, Options{AuthzDir: t.TempDir(), ReadOnly: readOnly})
		if err != nil {
			t.Fatal(err)
		}
		var got string
		err = s.db.raw.QueryRow(`SELECT current_setting('client_connection_check_interval')`).Scan(&got)
		_ = s.Close()
		if err != nil || got == "0" {
			t.Errorf("a session opened read-only %v never looks for its client (%q, %v)", readOnly, got, err)
		}
	}
}
