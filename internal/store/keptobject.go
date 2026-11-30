package store

import (
	"fmt"
	"time"
)

// keptObjectDDL records where each run's kept documents are in the object store: an analysis's SARIF
// and the attestation that signed it, which outlive the attempt that made them.
const keptObjectDDL = `
CREATE TABLE IF NOT EXISTS abom_kept_object (
  query_run_id INTEGER NOT NULL REFERENCES abom_query_run(row_id),
  name         TEXT NOT NULL,
  object_key   TEXT NOT NULL,
  sha256       TEXT NOT NULL,
  bytes        INTEGER NOT NULL,
  kept_at      TEXT NOT NULL,
  PRIMARY KEY (query_run_id, name)
);`

// KeptObject is one document kept in the object store: what it is, where, and what it holds.
type KeptObject struct {
	Name   string
	Key    string
	SHA256 string
	Bytes  int64
}

// RecordKeptObjects records where run's kept documents are, each in place of one kept before under
// its name: the same work analyzed again keeps its newer documents.
func (s *Store) RecordKeptObjects(run int64, kept []KeptObject, at time.Time) error {
	if len(kept) == 0 {
		return nil
	}
	rows := make([][]any, 0, len(kept))
	for _, k := range lastByKey(kept, func(k KeptObject) string { return k.Name }) {
		rows = append(rows, []any{run, k.Name, k.Key, k.SHA256, k.Bytes, at.UTC().Format(time.RFC3339Nano)})
	}
	if err := insertRows(s.db, `
		INSERT INTO abom_kept_object (query_run_id, name, object_key, sha256, bytes, kept_at)`, rows, `
		ON CONFLICT(query_run_id, name) DO UPDATE SET
		       object_key = excluded.object_key, sha256 = excluded.sha256, bytes = excluded.bytes,
		       kept_at = excluded.kept_at`); err != nil {
		return fmt.Errorf("recording where run %d's documents are kept: %w", run, err)
	}
	return nil
}

// KeptObjects are the documents kept for run, by name.
func (s *Store) KeptObjects(run int64) ([]KeptObject, error) {
	rows, err := s.db.Query(`SELECT name, object_key, sha256, bytes FROM abom_kept_object
		WHERE query_run_id = ? ORDER BY name`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []KeptObject{}
	for rows.Next() {
		var k KeptObject
		if err := rows.Scan(&k.Name, &k.Key, &k.SHA256, &k.Bytes); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
