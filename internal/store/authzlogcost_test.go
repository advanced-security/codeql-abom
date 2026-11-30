package store

import (
	"strings"
	"testing"
)

// Every decision is chained from the log's head, so the head is read from the key rather than by
// sorting a log that grows with every decision.
func TestTheAuthorizationLogsHeadIsReadFromItsKey(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite reads an INTEGER PRIMARY KEY backwards from its end")
	}
	if _, err := s.db.raw.Exec(`INSERT INTO abom_authz_log (seq, predicate_type, digest, chain, envelope, recorded_at)
		SELECT i, 'decision', 'd' || i, 'c' || i, '{}', '2026-11-28T00:00:00Z' FROM generate_series(1, 5000) i;
		ANALYZE abom_authz_log`); err != nil {
		t.Fatal(err)
	}
	head, found, err := s.Head()
	if err != nil || !found || head.Seq != 5000 {
		t.Fatalf("head is %d (found=%v, %v); want 5000", head.Seq, found, err)
	}

	for _, query := range []string{`SELECT seq, chain FROM abom_authz_log WHERE ` + authzHead,
		`SELECT ` + authzEntryColumns + ` FROM abom_authz_log WHERE ` + authzHead} {
		if text := strings.Join(postgresPlan(t, s, query, nil), "\n"); strings.Contains(text, "Seq Scan") || strings.Contains(text, "Sort") {
			t.Errorf("the log's head is read by sorting the log:\n%s", text)
		}
	}
}

// The events page reads the newest delivery from the key, of a log that keeps every one.
func TestTheNewestDeliveryIsReadFromItsKey(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite reads an INTEGER PRIMARY KEY backwards from its end")
	}
	if _, err := s.db.raw.Exec(`INSERT INTO abom_event_delivery (row_id, delivery_id, event, received_at, payload, status)
		SELECT i, 'd' || i, 'push', '2026-11-28T00:00:00Z', convert_to('{}', 'UTF8'), 'done' FROM generate_series(1, 5000) i;
		ANALYZE abom_event_delivery`); err != nil {
		t.Fatal(err)
	}
	query := `SELECT ` + deliveryColumns + ` FROM abom_event_delivery WHERE ` + lastDelivery
	if text := strings.Join(postgresPlan(t, s, query, nil), "\n"); strings.Contains(text, "Seq Scan") || strings.Contains(text, "Sort") {
		t.Errorf("the newest delivery is read by sorting every delivery:\n%s", text)
	}
}
