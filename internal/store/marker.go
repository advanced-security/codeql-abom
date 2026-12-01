package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

// demoDatasetDDL marks a database as a Demo instance's practice data. At most one row, written once.
const demoDatasetDDL = `
CREATE TABLE IF NOT EXISTS abom_demo_dataset (
  singleton  INTEGER PRIMARY KEY CHECK (singleton = 1),
  dataset_id TEXT NOT NULL CHECK (dataset_id <> ''),
  scenario   TEXT NOT NULL CHECK (scenario <> ''),
  marked_at  TEXT NOT NULL
);`

// simulatedWorldDDL marks a database as built from a simulated GitHub. At most one row, written once.
const simulatedWorldDDL = `
CREATE TABLE IF NOT EXISTS abom_simulated_world (
  singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
  world_id  TEXT NOT NULL CHECK (world_id <> ''),
  marked_at TEXT NOT NULL
);`

// ErrDemoDatabase is an ordinary open of a database marked as Demo practice data.
var ErrDemoDatabase = errors.New("this database holds Demo practice data; " +
	"only `codeql-abom demo serve` opens it, and an ordinary setup needs its own database")

// WorldEnv names the simulated world every command in a process reads, as ABOM_DB names its database.
const WorldEnv = "ABOM_SIMULATED_WORLD"

// NamedWorld is the simulated world a process reads: the one named, or $ABOM_SIMULATED_WORLD where none
// is. Every opener resolves it here, so no command checks one world while the store opens another.
func NamedWorld(world string) string { return cmp.Or(world, os.Getenv(WorldEnv)) }

// ErrSimulatedWorld is a database built from one simulated GitHub, opened by a process naming another
// world or none.
var ErrSimulatedWorld = errors.New("this database is built from a simulated GitHub")

// DemoDataset identifies the practice data a Demo instance serves.
type DemoDataset struct {
	ID       string `json:"id"`
	Scenario string `json:"scenario"`
	MarkedAt string `json:"markedAt"`
}

// SimulatedWorld identifies the simulated GitHub a database was built from.
type SimulatedWorld struct {
	ID       string `json:"id"`
	MarkedAt string `json:"markedAt"`
}

// worldHeld are the tables only something read from a GitHub fills: a database holding a row in any
// of them was built from one already.
var worldHeld = []string{"repository", "abom_node", "abom_frontier", "abom_owned_scope", "abom_account",
	"abom_listed_repository", "abom_app_installation", "abom_query_run", "abom_commit_content",
	"abom_event_delivery", "abom_advisory"}

// mark writes a marker's one row, reporting false where one is there already.
func (s *Store) mark(insert string, args ...any) (bool, error) {
	res, err := s.db.Exec(insert+` ON CONFLICT(singleton) DO NOTHING`,
		append(args, time.Now().UTC().Format(time.RFC3339Nano))...)
	if err != nil {
		return false, err
	}
	return affectedRows(res) > 0, nil
}

// readMarker reads a marker's one row into dest, false where there is none; a database migrated before
// the marker existed has no table for it.
func (s *Store) readMarker(table, columns string, dest ...any) (bool, error) {
	if ok, err := s.hasTable(table); err != nil || !ok {
		return false, err
	}
	err := s.db.QueryRow(`SELECT ` + columns + ` FROM ` + table + ` WHERE singleton = 1`).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", table, err)
	}
	return true, nil
}

// MarkDemo records that this database is Demo practice data. A database is marked once.
func (s *Store) MarkDemo(d DemoDataset) error {
	if d.ID == "" || d.Scenario == "" {
		return errors.New("a demo marker needs a dataset identity and a scenario version")
	}
	marked, err := s.mark(`INSERT INTO abom_demo_dataset (singleton, dataset_id, scenario, marked_at)
		VALUES (1, ?, ?, ?)`, d.ID, d.Scenario)
	if err != nil {
		return fmt.Errorf("marking the demo dataset: %w", err)
	}
	if !marked {
		return errors.New("this database is already marked as a demo dataset")
	}
	return nil
}

// DemoDataset reports the marker, and false for an ordinary database.
func (s *Store) DemoDataset() (DemoDataset, bool, error) {
	var d DemoDataset
	ok, err := s.readMarker("abom_demo_dataset", "dataset_id, scenario, marked_at", &d.ID, &d.Scenario, &d.MarkedAt)
	return d, ok, err
}

// SimulatedWorld reports the world this database was built from, and false for an ordinary one.
func (s *Store) SimulatedWorld() (SimulatedWorld, bool, error) {
	var w SimulatedWorld
	ok, err := s.readMarker("abom_simulated_world", "world_id, marked_at", &w.ID, &w.MarkedAt)
	return w, ok, err
}

// markWorld records that this database is built from world id, once, and only while it holds nothing
// read from any GitHub and no coordinator holds it: marking would otherwise relabel real repositories,
// or what that coordinator writes next, as simulated ones. One transaction writes the mark first, so it
// holds the database's write lock while it looks, and nothing can land between the look and the mark.
func (s *Store) markWorld(id string) error {
	if id == "" {
		return errors.New("a simulated world needs an identity")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO abom_simulated_world (singleton, world_id, marked_at) VALUES (1, ?, ?)
		ON CONFLICT(singleton) DO NOTHING`, id, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("marking the simulated world: %w", err)
	}
	if affectedRows(res) == 0 {
		var current string
		if err := tx.QueryRow(`SELECT world_id FROM abom_simulated_world WHERE singleton = 1`).Scan(&current); err != nil {
			return fmt.Errorf("reading abom_simulated_world: %w", err)
		}
		if current != id {
			return fmt.Errorf("%w: it holds world %s, not %s", ErrSimulatedWorld, current, id)
		}
		return nil
	}
	for _, table := range worldHeld {
		var held bool
		if err := tx.QueryRow(`SELECT COUNT(*) > 0 FROM (SELECT 1 FROM ` + table + ` LIMIT 1) AS held`).Scan(&held); err != nil {
			return fmt.Errorf("checking %s before marking a simulated world: %w", table, err)
		}
		if held {
			return fmt.Errorf("%w: this database already holds %s read from a GitHub, so it cannot become "+
				"simulated world %s; a simulated world needs a database of its own", ErrSimulatedWorld, table, id)
		}
	}
	now, err := s.leaseNow(tx)
	if err != nil {
		return err
	}
	var holder string
	err = tx.QueryRow(`SELECT owner FROM abom_coordination_lease WHERE owner <> '' AND expires_ms > ? LIMIT 1`, now).Scan(&holder)
	switch {
	case err == nil:
		return fmt.Errorf("%w: coordinator %s holds this database, so it cannot become simulated world %s; "+
			"a simulated world needs a database of its own", ErrSimulatedWorld, holder, id)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("checking for a coordinator before marking a simulated world: %w", err)
	}
	return tx.Commit()
}

// checkWorld refuses a write by a process that does not name the world this database holds now.
func (s *Store) checkWorld(tx *transaction) error {
	var current string
	err := tx.QueryRow(`SELECT world_id FROM abom_simulated_world WHERE singleton = 1`).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading abom_simulated_world: %w", err)
	}
	if current == s.world {
		return nil
	}
	if s.world == "" {
		return fmt.Errorf("%w, world %s, since this process opened it; only a process naming it with $%s writes to it",
			ErrSimulatedWorld, current, WorldEnv)
	}
	return fmt.Errorf("%w, world %s, and this process reads world %s", ErrSimulatedWorld, cmp.Or(current, "none"), s.world)
}

// markNamed marks a migrated database with the world its process names, where it is not marked yet.
func (s *Store) markNamed() error {
	if s.world == "" || s.db.readOnly {
		return nil
	}
	return s.markWorld(s.world)
}

// refuseHeld refuses to make a database holding anything read from a GitHub into world id: the mark
// would relabel real repositories as simulated ones. A table not yet made holds nothing.
func (s *Store) refuseHeld(id string) error {
	for _, table := range worldHeld {
		if ok, err := s.hasTable(table); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		var held bool
		if err := s.db.raw.QueryRow(`SELECT COUNT(*) > 0 FROM (SELECT 1 FROM ` + table + ` LIMIT 1) AS held`).Scan(&held); err != nil {
			return fmt.Errorf("checking %s before marking a simulated world: %w", table, err)
		}
		if held {
			return fmt.Errorf("%w: this database already holds %s read from a GitHub, so it cannot become "+
				"simulated world %s; a simulated world needs a database of its own", ErrSimulatedWorld, table, id)
		}
	}
	return nil
}

// refuseDemo keeps every ordinary command away from practice data, whichever subcommand opened it.
func (s *Store) refuseDemo(opts Options) error {
	if opts.Demo {
		return nil
	}
	_, marked, err := s.DemoDataset()
	if err != nil {
		return err
	}
	if marked {
		return ErrDemoDatabase
	}
	return nil
}

// refuseWorld opens a database built from a simulated world only for a process naming that world, so
// neither a simulated world's data nor a real GitHub's is ever read as the other's.
func (s *Store) refuseWorld(opts Options) error {
	world := NamedWorld(opts.World)
	s.world = world
	marked, ok, err := s.SimulatedWorld()
	if err != nil {
		return err
	}
	if !ok {
		if world == "" {
			return nil
		}
		return s.refuseHeld(world)
	}
	if marked.ID == world {
		return nil
	}
	if world == "" {
		return fmt.Errorf("%w, world %s; only a process naming it with $%s opens it", ErrSimulatedWorld, marked.ID, WorldEnv)
	}
	return fmt.Errorf("%w, world %s, and this process reads world %s", ErrSimulatedWorld, marked.ID, world)
}

// hasTable is asked before migrating, when an older database has no such table.
func (s *Store) hasTable(name string) (bool, error) {
	var ok bool
	q := `SELECT COUNT(*) > 0 FROM sqlite_master WHERE type = 'table' AND name = ?`
	if s.db.postgres {
		q = `SELECT to_regclass($1) IS NOT NULL`
	}
	if err := s.db.raw.QueryRow(q, name).Scan(&ok); err != nil {
		return false, fmt.Errorf("checking for %s: %w", name, err)
	}
	return ok, nil
}

// hasColumn is asked before migrating, when an older database has no such column.
func (s *Store) hasColumn(table, column string) (bool, error) {
	var ok bool
	q := `SELECT COUNT(*) > 0 FROM pragma_table_info(?) WHERE name = ?`
	if s.db.postgres {
		q = `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2)`
	}
	if err := s.db.raw.QueryRow(q, table, column).Scan(&ok); err != nil {
		return false, fmt.Errorf("inspecting %s: %w", table, err)
	}
	return ok, nil
}
