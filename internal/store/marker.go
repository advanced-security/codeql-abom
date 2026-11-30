package store

import (
	"database/sql"
	"errors"
	"fmt"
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

// ErrDemoDatabase is an ordinary open of a database marked as Demo practice data.
var ErrDemoDatabase = errors.New("this database holds Demo practice data; " +
	"only `codeql-abom demo serve` opens it, and an ordinary setup needs its own database")

// DemoDataset identifies the practice data a Demo instance serves.
type DemoDataset struct {
	ID       string `json:"id"`
	Scenario string `json:"scenario"`
	MarkedAt string `json:"markedAt"`
}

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
