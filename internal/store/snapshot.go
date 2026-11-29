package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lib/pq"
)

// SnapshotStore returns an independent writable snapshot. Cleanup closes it and removes only
// the file directory or PostgreSQL schema this call created; callers must not close it separately.
// SQLite uses dir for scratch files; PostgreSQL creates no files and ignores the local directory.
func (s *Store) SnapshotStore(dir string) (Backend, func() error, error) {
	if s.db.postgres {
		return s.postgresSnapshot()
	}
	dir, err := os.MkdirTemp(dir, "abom-snapshot-")
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(dir, "abom.db")
	if err := s.SnapshotInto(path); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	snapshot, err := Open(path, Options{})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	// A copy verifies with the key of the database it copies, not one beside its scratch file.
	snapshot.decisions = s.decisions
	var once sync.Once
	var cleanupErr error
	cleanup := func() error {
		once.Do(func() {
			cleanupErr = errors.Join(snapshot.Close(), os.RemoveAll(dir))
		})
		return cleanupErr
	}
	return snapshot, cleanup, nil
}

func (s *Store) postgresSnapshot() (Backend, func() error, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, nil, err
	}
	schema := "abom_snapshot_" + hex.EncodeToString(id)
	admin, err := openPostgres(s.dsn, Options{})
	if err != nil {
		return nil, nil, err
	}
	if _, err := admin.db.raw.Exec(`CREATE SCHEMA ` + pq.QuoteIdentifier(schema)); err != nil {
		_ = admin.Close()
		return nil, nil, fmt.Errorf("creating a PostgreSQL snapshot requires CREATE SCHEMA permission: %w", err)
	}
	var snapshot *Store
	var once sync.Once
	var cleanupErr error
	cleanup := func() error {
		once.Do(func() {
			if snapshot != nil {
				cleanupErr = snapshot.Close()
			}
			_, dropErr := admin.db.raw.Exec(`DROP SCHEMA ` + pq.QuoteIdentifier(schema) + ` CASCADE`)
			cleanupErr = errors.Join(cleanupErr, dropErr, admin.Close())
		})
		return cleanupErr
	}
	fail := func(err error) (Backend, func() error, error) {
		return nil, nil, errors.Join(err, cleanup())
	}
	u, err := url.Parse(s.dsn)
	if err != nil {
		return fail(fmt.Errorf("parsing the PostgreSQL snapshot connection"))
	}
	params := u.Query()
	params.Set("search_path", schema)
	u.RawQuery = params.Encode()
	snapshot, err = openPostgres(u.String(), Options{})
	if err != nil {
		return fail(err)
	}
	if err := snapshot.Migrate(); err != nil {
		return fail(err)
	}
	if err := s.copyPostgresSnapshot(snapshot, schema); err != nil {
		return fail(err)
	}
	return snapshot, cleanup, nil
}

type snapshotConstraint struct {
	table, name          string
	deferrable, deferred bool
}

func (c snapshotConstraint) alter(db *sql.DB, mode string) error {
	_, err := db.Exec(`ALTER TABLE ` + pq.QuoteIdentifier(c.table) +
		` ALTER CONSTRAINT ` + pq.QuoteIdentifier(c.name) + ` ` + mode)
	return err
}

// original is how the source declared the constraint, which the snapshot gets back after the copy.
func (c snapshotConstraint) original() string {
	switch {
	case !c.deferrable:
		return "NOT DEFERRABLE"
	case c.deferred:
		return "DEFERRABLE INITIALLY DEFERRED"
	}
	return "DEFERRABLE INITIALLY IMMEDIATE"
}

func (s *Store) copyPostgresSnapshot(snapshot *Store, target string) error {
	rows, err := snapshot.db.raw.Query(`SELECT r.relname, c.conname, c.condeferrable, c.condeferred
		FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE c.contype = 'f' AND n.nspname = current_schema()`)
	if err != nil {
		return err
	}
	constraints, err := collectRows(rows, func(r *sql.Rows) (c snapshotConstraint, err error) {
		return c, r.Scan(&c.table, &c.name, &c.deferrable, &c.deferred)
	})
	if err != nil {
		return err
	}
	// Deferral lets rows retain their original IDs even when foreign keys form cycles.
	for _, c := range constraints {
		if err := c.alter(snapshot.db.raw, "DEFERRABLE INITIALLY DEFERRED"); err != nil {
			return err
		}
	}
	if err := s.copyPostgresTables(target); err != nil {
		return err
	}
	for _, c := range constraints {
		if err := c.alter(snapshot.db.raw, c.original()); err != nil {
			return err
		}
	}
	return nil
}

// qualified names a table in a schema.
func qualified(schema, table string) string {
	return pq.QuoteIdentifier(schema) + "." + pq.QuoteIdentifier(table)
}

// copyPostgresTables copies every store table into the snapshot's schema as of one repeatable-read view.
func (s *Store) copyPostgresTables(target string) error {
	tx, err := s.db.raw.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var source string
	if err := tx.QueryRow(`SELECT current_schema()`).Scan(&source); err != nil {
		return err
	}
	tables, err := postgresSnapshotTables(tx, source)
	if err != nil {
		return err
	}
	if len(tables) == 0 {
		return fmt.Errorf("PostgreSQL source has no store tables to snapshot")
	}
	targets := make([]string, len(tables))
	for i, table := range tables {
		targets[i] = qualified(target, table)
	}
	// Copy the authoritative change log too; replaying triggers would invent new changes.
	if err := userTriggers(tx, targets, "DISABLE", "suspending snapshot-local derived writes"); err != nil {
		return err
	}
	if _, err := tx.Exec(`TRUNCATE ` + strings.Join(targets, ", ")); err != nil {
		return fmt.Errorf("preparing empty PostgreSQL snapshot tables: %w", err)
	}
	for i, table := range tables {
		columns, identity, err := postgresSnapshotColumns(tx, source, table)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO ` + targets[i] + ` (` + columns + `) OVERRIDING SYSTEM VALUE SELECT ` +
			columns + ` FROM ` + qualified(source, table)); err != nil {
			return fmt.Errorf("copying PostgreSQL snapshot table %s: %w", table, err)
		}
		for _, column := range identity {
			q := pq.QuoteIdentifier(column)
			if _, err := tx.Exec(`SELECT setval(pg_get_serial_sequence($1, $2),
				COALESCE(MAX(`+q+`), 1), MAX(`+q+`) IS NOT NULL) FROM `+targets[i],
				targets[i], column); err != nil {
				return fmt.Errorf("positioning snapshot identity %s.%s: %w", table, column, err)
			}
		}
	}
	if _, err := tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("validating PostgreSQL snapshot references: %w", err)
	}
	if err := userTriggers(tx, targets, "ENABLE", "restoring snapshot-local derived writes"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing PostgreSQL snapshot: %w", err)
	}
	return nil
}

func userTriggers(tx *sql.Tx, tables []string, action, what string) error {
	for _, table := range tables {
		if _, err := tx.Exec(`ALTER TABLE ` + table + ` ` + action + ` TRIGGER USER`); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

func postgresSnapshotTables(tx *sql.Tx, schema string) ([]string, error) {
	rows, err := tx.Query(`SELECT tablename FROM pg_tables WHERE schemaname = $1
		AND (tablename = 'repository' OR starts_with(tablename, 'abom_'))
		ORDER BY tablename`, schema)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(r *sql.Rows) (table string, err error) { return table, r.Scan(&table) })
}

func postgresSnapshotColumns(tx *sql.Tx, schema, table string) (string, []string, error) {
	rows, err := tx.Query(`SELECT column_name, is_identity FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position`, schema, table)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var columns, identity []string
	for rows.Next() {
		var name, generated string
		if err := rows.Scan(&name, &generated); err != nil {
			return "", nil, err
		}
		columns = append(columns, pq.QuoteIdentifier(name))
		if generated == "YES" {
			identity = append(identity, name)
		}
	}
	return strings.Join(columns, ", "), identity, rows.Err()
}
