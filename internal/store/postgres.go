package store

import (
	"cmp"
	"database/sql"
	"fmt"
	"net/url"

	_ "github.com/lib/pq"
)

func openPostgres(dsn string, opts Options) (*Store, error) {
	openDSN, err := postgresDSN(dsn, opts.ReadOnly)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("postgres", openDSN)
	if err != nil {
		return nil, fmt.Errorf("opening PostgreSQL: %w", err)
	}
	// Temporary declaration tables are connection-local. Multi-writer scheduling is separate.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connecting to PostgreSQL: %w", err)
	}
	s := &Store{db: &database{raw: db, postgres: true, readOnly: opts.ReadOnly, clock: opts.Now}, bulkMode: opts.BulkLoad, dsn: dsn,
		decisions: &decisionKeys{dir: cmp.Or(opts.AuthzDir, DefaultAuthzDir(dsn))}, closure: newClosureMirror()}
	if err := s.refuseDemo(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.refuseWorld(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// postgresDSN is the connection URL a store opens dsn with.
func postgresDSN(dsn string, readOnly bool) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("opening PostgreSQL: invalid connection URL")
	}
	q := u.Query()
	if readOnly {
		q.Set("default_transaction_read_only", "on")
	}
	// JIT compiles ABOM's small reads, over views PostgreSQL overestimates, for longer than they run.
	if !q.Has("jit") {
		q.Set("jit", "off")
	}
	// Otherwise a query runs to its end after its client is gone, holding its locks from the next one.
	if !q.Has("client_connection_check_interval") {
		q.Set("client_connection_check_interval", "10s")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
