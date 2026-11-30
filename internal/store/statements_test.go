package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

// sent counts the statements a connection ran, the transactions it began, and the most arguments any
// one statement bound.
type sent struct{ statements, transactions, widest atomic.Int64 }

func (c *sent) Load() int64 { return c.statements.Load() }

func (c *sent) note(args int) {
	c.statements.Add(1)
	for {
		w := c.widest.Load()
		if int64(args) <= w || c.widest.CompareAndSwap(w, int64(args)) {
			return
		}
	}
}

// sentStatements has s send everything through a connection that counts the statements it runs, so a
// test asserts what an operation costs in round trips, which does not vary with the machine running it.
func sentStatements(t *testing.T, s *Store) *sent {
	t.Helper()
	name, dsn := "sqlite3", sqliteDSN(s.dsn)
	if s.db.postgres {
		var err error
		if dsn, err = postgresDSN(s.dsn, false); err != nil {
			t.Fatal(err)
		}
		name = "postgres"
	}
	probe, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	inner := probe.Driver()
	_ = probe.Close()

	counts := new(sent)
	counted := sql.OpenDB(countingConnector{inner: inner, dsn: dsn, sent: counts})
	counted.SetMaxOpenConns(1)
	prior := s.db.raw
	s.db.raw = counted
	if err := prior.Close(); err != nil {
		t.Fatal(err)
	}
	return counts
}

type countingConnector struct {
	inner driver.Driver
	dsn   string
	sent  *sent
}

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.inner.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return countingConn{Conn: conn, sent: c.sent}, nil
}

func (c countingConnector) Driver() driver.Driver { return c.inner }

// countingConn is the driver's own connection, counting each statement it runs.
type countingConn struct {
	driver.Conn
	sent *sent
}

func (c countingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	r, err := e.ExecContext(ctx, q, args)
	if !errors.Is(err, driver.ErrSkip) {
		c.sent.note(len(args))
	}
	return r, err
}

func (c countingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	e, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	r, err := e.QueryContext(ctx, q, args)
	if !errors.Is(err, driver.ErrSkip) {
		c.sent.note(len(args))
	}
	return r, err
}

func (c countingConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	p, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, errors.New("the driver's connection cannot prepare with a context")
	}
	st, err := p.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return countingStmt{Stmt: st, sent: c.sent}, nil
}

func (c countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("the driver's connection cannot begin with options")
	}
	c.sent.transactions.Add(1)
	return b.BeginTx(ctx, opts)
}

func (c countingConn) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.Conn.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c countingConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c countingConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type countingStmt struct {
	driver.Stmt
	sent *sent
}

func (s countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	e, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, errors.New("the driver's statement cannot run with a context")
	}
	s.sent.note(len(args))
	return e.ExecContext(ctx, args)
}

func (s countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, errors.New("the driver's statement cannot query with a context")
	}
	s.sent.note(len(args))
	return q.QueryContext(ctx, args)
}
