package store

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// queueClosureDDL mirrors the owned closure a claim is bounded by, written only where it changed, so a
// claim looks each row up rather than sending every name in the closure.
const queueClosureDDL = `
CREATE TABLE IF NOT EXISTS abom_queue_closure (
  repository TEXT NOT NULL PRIMARY KEY
) WITHOUT ROWID;`

// queueClosureWriterDDL names the process that last wrote the mirror, so another can tell it is not
// what it last wrote.
const queueClosureWriterDDL = `
CREATE TABLE IF NOT EXISTS abom_queue_closure_writer (
  singleton INTEGER NOT NULL PRIMARY KEY CHECK (singleton = 1),
  writer    TEXT NOT NULL
);`

// insideMirroredClosure is the condition a frontier row meets inside the mirrored closure.
const insideMirroredClosure = `EXISTS (SELECT 1 FROM abom_queue_closure c
	WHERE c.repository = LOWER(COALESCE(owner, '') || '/' || COALESCE(repo, '')))`

// closureMirror is what this process last wrote to abom_queue_closure, shared by a store and the views
// leased from it.
type closureMirror struct {
	mu      sync.Mutex
	writer  string
	held    map[string]bool
	version uint64
	known   bool
}

func newClosureMirror() *closureMirror {
	return &closureMirror{writer: rand.Text()}
}

// errClosureReplaced is a claim finding the mirror written by another process without having read the
// closure to write it again.
var errClosureReplaced = errors.New("the queue's closure was written by another process")

// closureWrite is one claim's view of the closure: read before its transaction, since reading it can
// read the store, and written inside it. It holds the mirror until done.
type closureWrite struct {
	m       *closureMirror
	version uint64
	want    map[string]bool
	wrote   bool
}

// mirrorClosure takes the mirror and reads the closure if it changed since it was last written, or if
// reread says it must.
func (q *Queue) mirrorClosure(reread bool) (*closureWrite, error) {
	m := q.Store.closure
	m.mu.Lock()
	w := &closureWrite{m: m}
	if q.ClosureVersion != nil {
		w.version = q.ClosureVersion()
	}
	if !reread && m.known && q.ClosureVersion != nil && w.version == m.version {
		return w, nil
	}
	names, err := q.Closure()
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("reading the owned closure: %w", err)
	}
	w.want = make(map[string]bool, len(names))
	for _, name := range names {
		w.want[strings.ToLower(name)] = true
	}
	return w, nil
}

// write brings the mirror to the closure inside tx, writing only what differs from what it holds.
func (w *closureWrite) write(tx *transaction) error {
	var writer string
	if err := tx.QueryRow(`SELECT writer FROM abom_queue_closure_writer WHERE singleton = 1`).Scan(&writer); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading who wrote the queue's closure: %w", err)
	}
	m := w.m
	known := m.known && writer == m.writer
	if w.want == nil {
		if !known {
			return errClosureReplaced
		}
		return nil
	}
	held := m.held
	if !known {
		var err error
		if held, err = mirroredClosure(tx); err != nil {
			return err
		}
	}
	var add, drop []string
	for name := range w.want {
		if !held[name] {
			add = append(add, name)
		}
	}
	for name := range held {
		if !w.want[name] {
			drop = append(drop, name)
		}
	}
	added := make([][]any, len(add))
	for i, name := range add {
		added[i] = []any{name}
	}
	if err := insertRows(tx, `INSERT INTO abom_queue_closure (repository)`, added, `ON CONFLICT DO NOTHING`); err != nil {
		return fmt.Errorf("writing the queue's closure: %w", err)
	}
	if _, err := execIn(tx, `DELETE FROM abom_queue_closure WHERE repository IN `, nil, drop); err != nil {
		return fmt.Errorf("writing the queue's closure: %w", err)
	}
	if !known {
		if _, err := tx.Exec(`INSERT INTO abom_queue_closure_writer (singleton, writer) VALUES (1, ?)
			ON CONFLICT(singleton) DO UPDATE SET writer = excluded.writer`, m.writer); err != nil {
			return fmt.Errorf("naming who wrote the queue's closure: %w", err)
		}
	}
	w.wrote = true
	return nil
}

// done releases the mirror, remembering what was written once its transaction committed.
func (w *closureWrite) done(committed bool) {
	if committed && w.wrote && w.want != nil {
		w.m.held, w.m.version, w.m.known = w.want, w.version, true
	}
	w.m.mu.Unlock()
}

func mirroredClosure(tx *transaction) (map[string]bool, error) {
	rows, err := tx.Query(`SELECT repository FROM abom_queue_closure`)
	if err != nil {
		return nil, fmt.Errorf("reading the queue's closure: %w", err)
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("reading the queue's closure: %w", err)
		}
		held[name] = true
	}
	return held, rows.Err()
}
