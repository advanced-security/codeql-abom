package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// simulatorServing answers which simulated world it serves, and nothing a GitHub would.
func simulatorServing(t *testing.T, world string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_sim/identity" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"world":"` + world + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// simulatedApp is an App directory as a simulator issues one, reading from apiURL.
func simulatedApp(t *testing.T, apiURL string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secret := "whsec-simulated"
	dir := filepath.Join(t.TempDir(), "github-app")
	c := ghapp.Conversion{ID: 7, Slug: "abom-sim", ClientID: "Iv-sim", WebhookSecret: &secret,
		PEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	if _, err := ghapp.Save(dir, c, "", apiURL); err != nil {
		t.Fatal(err)
	}
	return dir
}

func serveWorld(t *testing.T, db string, args ...string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := &lockedWriter{}
	err := runServe(ctx, append([]string{"--db", db, "--addr", "127.0.0.1:0"}, args...), out, out)
	if err != nil {
		return errors.Join(err, errors.New(out.String()))
	}
	return nil
}

// A world's database read from another simulator, or from GitHub itself, would mix two worlds'
// repositories under one set of names, so a server reads a world only from the simulator serving it.
func TestServeReadsASimulatedWorldOnlyFromTheSimulatorServingIt(t *testing.T) {
	sim := simulatorServing(t, "w-2")
	db := filepath.Join(t.TempDir(), "abom.db")

	err := serveWorld(t, db, "--simulated-world", "w-1", "--api-url", sim.URL+"/api/v3",
		"--app-dir", simulatedApp(t, sim.URL+"/api/v3"))

	if err == nil || !strings.Contains(err.Error(), "w-2") {
		t.Fatalf("serve = %v; want world w-1 refused from a simulator serving w-2", err)
	}
}

// A simulated world is read with the credential its simulator issued. Any other would be looked up
// from wherever the server runs, which is a person's own gh session on a workstation.
func TestServeReadsASimulatedWorldOnlyThroughItsApp(t *testing.T) {
	sim := simulatorServing(t, "w-1")
	db := filepath.Join(t.TempDir(), "abom.db")

	err := serveWorld(t, db, "--simulated-world", "w-1", "--api-url", sim.URL+"/api/v3",
		"--app-dir", filepath.Join(t.TempDir(), "none"))

	if err == nil || !strings.Contains(err.Error(), "App") {
		t.Fatalf("serve = %v; want a simulated world refused without the simulator's App", err)
	}
	if s, err := store.Open(db, store.Options{World: "w-1"}); err == nil {
		defer s.Close()
		if _, marked, _ := s.SimulatedWorld(); marked {
			t.Error("the refused start marked the database anyway")
		}
	}
}

// Started on an empty database, the server marks it with its world, after which nothing that does not
// name the world opens it.
func TestServeMarksAnEmptyDatabaseWithTheWorldItReads(t *testing.T) {
	sim := simulatorServing(t, "w-1")
	db := filepath.Join(t.TempDir(), "abom.db")
	t.Setenv(store.WorldEnv, "")

	if err := serveWorld(t, db, "--simulated-world", "w-1", "--api-url", sim.URL+"/api/v3",
		"--app-dir", simulatedApp(t, sim.URL+"/api/v3")); err != nil {
		t.Fatalf("serve: %v", err)
	}
	// A restart reads the world it marked: the flag names it as the environment would.
	if err := serveWorld(t, db, "--simulated-world", "w-1", "--api-url", sim.URL+"/api/v3",
		"--app-dir", simulatedApp(t, sim.URL+"/api/v3")); err != nil {
		t.Fatalf("serving the marked world again: %v", err)
	}

	if s, err := store.Open(db, store.Options{}); !errors.Is(err, store.ErrSimulatedWorld) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("an ordinary open of the served database = %v, want ErrSimulatedWorld", err)
	}
	s, err := store.Open(db, store.Options{World: "w-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, marked, err := s.SimulatedWorld(); err != nil || !marked || got.ID != "w-1" {
		t.Errorf("SimulatedWorld = %+v, %v, %v; want w-1", got, marked, err)
	}
}

// Every command in a process reads the world $ABOM_SIMULATED_WORLD names, the store among them, so an
// empty flag cannot leave the server checking no simulator while the store opens that world's
// database: served against a GitHub, it would read the world's repositories as that GitHub's.
func TestAnEmptyFlagStillServesTheWorldTheEnvironmentNamesFromItsSimulator(t *testing.T) {
	sim := simulatorServing(t, "w-1")
	db := filepath.Join(t.TempDir(), "abom.db")
	t.Setenv(store.WorldEnv, "w-1")
	if err := serveWorld(t, db, "--api-url", sim.URL+"/api/v3", "--app-dir", simulatedApp(t, sim.URL+"/api/v3")); err != nil {
		t.Fatalf("serving world w-1: %v", err)
	}
	github := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(github.Close)

	err := serveWorld(t, db, "--simulated-world=", "--api-url", github.URL+"/api/v3",
		"--app-dir", simulatedApp(t, github.URL+"/api/v3"))

	if err == nil || !strings.Contains(err.Error(), "serves no simulated world") {
		t.Fatalf("serve = %v; want world w-1 refused from a GitHub that serves none", err)
	}
}

// The interface's reads open the database as the server's writes do, so a world named only by the
// flag is the read pool's world too, with nothing in the environment.
func TestTheReadPoolOpensTheWorldTheServerReads(t *testing.T) {
	t.Setenv(store.WorldEnv, "")
	db := filepath.Join(t.TempDir(), "abom.db")
	s, err := store.Open(db, store.Options{World: "w-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	pool, err := openReadPool(serveConfig{dbPath: db, authzDir: store.DefaultAuthzDir(db), world: "w-1"})

	if err != nil {
		t.Fatalf("the read pool of world w-1, named by the flag alone: %v", err)
	}
	_ = pool.Close()
}
