package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A database built from a simulated GitHub holds repositories nobody owns; served against the real
// one, or the real one's data served as a simulation, either would be read as the other.
func TestAMarkedWorldOpensOnlyForTheProcessNamingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	s, err := openTestStore(t, path, Options{World: "w-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.markWorld("w-1"); err != nil {
		t.Fatalf("markWorld: %v", err)
	}
	_ = s.Close()

	t.Setenv(WorldEnv, "")
	for _, opts := range []Options{{}, {ReadOnly: true}, {World: "w-2"}} {
		if s, err := openTestStore(t, path, opts); !errors.Is(err, ErrSimulatedWorld) {
			if s != nil {
				_ = s.Close()
			}
			t.Errorf("opening world w-1 with %+v: %v, want ErrSimulatedWorld", opts, err)
		}
	}

	// A command run in the coordinator's pod names the world as the server does, from its environment.
	t.Setenv(WorldEnv, "w-1")
	s, err = openTestStore(t, path, Options{})
	if err != nil {
		t.Fatalf("opening with the world named in the environment: %v", err)
	}
	defer s.Close()
	got, marked, err := s.SimulatedWorld()
	if err != nil || !marked || got.ID != "w-1" || got.MarkedAt == "" {
		t.Fatalf("SimulatedWorld = %+v, %v, %v; want w-1 marked", got, marked, err)
	}
}

// Marking adopts a database as a simulation's, so it must hold nothing a real GitHub put there: the
// mark would otherwise relabel real repositories as synthetic ones.
func TestAWorldIsMarkedOnlyOnAnEmptyDatabaseAndOnce(t *testing.T) {
	s := newTestStore(t)
	if _, marked, err := s.SimulatedWorld(); err != nil || marked {
		t.Fatalf("an ordinary database reads as a world: %v, %v", marked, err)
	}
	if err := s.markWorld(""); err == nil {
		t.Error("a world with no identity was marked")
	}
	if err := s.markWorld("w-1"); err != nil {
		t.Fatalf("markWorld on an empty database: %v", err)
	}
	if err := s.markWorld("w-1"); err != nil {
		t.Errorf("marking the same world again: %v; want it accepted as already marked", err)
	}
	if err := s.markWorld("w-2"); !errors.Is(err, ErrSimulatedWorld) {
		t.Errorf("marking a second world: %v, want ErrSimulatedWorld", err)
	}

	held := newTestStore(t)
	if _, err := held.UpsertRepository("octo-org/app", "https://github.com/octo-org/app"); err != nil {
		t.Fatal(err)
	}
	if err := held.markWorld("w-1"); err == nil {
		t.Error("a database holding a repository was marked as a simulated world")
	}
	if _, marked, _ := held.SimulatedWorld(); marked {
		t.Error("the refused mark was written anyway")
	}
}

// Any process naming a world is building it, whichever command runs first: one that declares an
// organization before the server ever starts marks the empty database it migrates, and a database
// already holding a real GitHub's data is refused rather than read as the world.
func TestEveryProcessNamingAWorldMarksTheEmptyDatabaseItMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	t.Setenv(WorldEnv, "w-1")
	s, err := openTestStore(t, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if got, marked, err := s.SimulatedWorld(); err != nil || !marked || got.ID != "w-1" {
		t.Fatalf("migrating with world w-1 named left %+v, %v, %v; want it marked", got, marked, err)
	}
	_ = s.Close()

	t.Setenv(WorldEnv, "")
	real := filepath.Join(t.TempDir(), "abom.db")
	s, err = openTestStore(t, real, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertRepository("octo-org/app", "https://github.com/octo-org/app"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err := openTestStore(t, real, Options{World: "w-1"}); !errors.Is(err, ErrSimulatedWorld) {
		if s != nil {
			_ = s.Close()
		}
		t.Errorf("opening a database holding a real repository as world w-1: %v, want ErrSimulatedWorld", err)
	}
}

// openBeside opens the database at path as another process would, migrated, naming world or none.
func openBeside(t *testing.T, path, world string) *Store {
	t.Helper()
	s, err := openTestStore(t, path, Options{World: world})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// A database a coordinator owns is that coordinator's, empty or not: a process naming a world adopts
// it only while no coordinator holds it, or what that coordinator writes next would be relabeled.
func TestAWorldIsNotMarkedOnADatabaseAnotherCoordinatorHolds(t *testing.T) {
	t.Setenv(WorldEnv, "")
	path := filepath.Join(t.TempDir(), "abom.db")
	ordinary := openBeside(t, path, "")
	if _, acquired, err := ordinary.AcquireLease("coordinator", "ordinary", time.Minute); err != nil || !acquired {
		t.Fatalf("acquiring the lease: %v, %v", acquired, err)
	}
	if s, err := openTestStore(t, path, Options{World: "w-1"}); err == nil {
		defer s.Close()
		if err := s.Migrate(); !errors.Is(err, ErrSimulatedWorld) {
			t.Errorf("marking a database another coordinator holds: %v, want ErrSimulatedWorld", err)
		}
	}
	if _, marked, err := ordinary.SimulatedWorld(); err != nil || marked {
		t.Errorf("the database another coordinator holds was marked: %v, %v", marked, err)
	}
}

// A coordinator that opened a database before it became a simulated world writes nothing into it after:
// each write it makes under its lease is checked against the world the database holds now.
func TestACoordinatorThatOpenedBeforeAWorldWasMarkedWritesNothingAfter(t *testing.T) {
	t.Setenv(WorldEnv, "")
	path := filepath.Join(t.TempDir(), "abom.db")
	ordinary := openBeside(t, path, "")
	openBeside(t, path, "w-1")
	lease, acquired, err := ordinary.AcquireLease("coordinator", "ordinary", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquiring the lease: %v, %v", acquired, err)
	}
	fenced, err := ordinary.WithLease(lease)
	if err == nil {
		_, err = fenced.UpsertRepository("octo-org/app", "https://github.com/octo-org/app")
	}
	if !errors.Is(err, ErrSimulatedWorld) {
		t.Errorf("an ordinary coordinator wrote into world w-1: %v, want ErrSimulatedWorld", err)
	}
}

// The coordinator of a simulated world ingests through its leased store, which reads the world its
// process names: a receipt begun and completed there, and a write made there, are its own world's.
func TestTheLeasedStoreOfASimulatedWorldIngestsIntoIt(t *testing.T) {
	t.Setenv(WorldEnv, "")
	s := openBeside(t, filepath.Join(t.TempDir(), "abom.db"), "w-1")
	lease, acquired, err := s.AcquireLease("coordinator", "sim", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquiring the lease: %v, %v", acquired, err)
	}
	fenced, err := s.WithLease(lease)
	if err != nil {
		t.Fatal(err)
	}
	if began, err := fenced.BeginReceipt("attempt", "digest", lease); err != nil || !began {
		t.Fatalf("beginning a receipt in world w-1: %v, %v", began, err)
	}
	if err := fenced.CompleteReceipt("attempt", "digest", lease); err != nil {
		t.Errorf("completing a receipt in world w-1: %v", err)
	}
	if _, err := fenced.UpsertRepository("sim--org/app", "https://github.example/sim--org/app"); err != nil {
		t.Errorf("writing in world w-1 under its lease: %v", err)
	}
}
