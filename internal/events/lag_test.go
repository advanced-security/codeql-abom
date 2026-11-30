package events

import (
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry/telemetrytest"
)

func histogram(t *testing.T, name string, labels ...string) (uint64, float64) {
	s := telemetrytest.Read(t, name, labels...)
	return uint64(s.Value), s.Sum
}

// A delivery's wait to be handled is a lag of its own, from when it was received, and it is part of
// the wait of the change it names: the spell the push begins is dated from the receipt, so a
// processor running behind shows in both rather than vanishing from the change's lag.
func TestADeliveryIsTimedFromItsReceiptAndDatesTheSpellItBegins(t *testing.T) {
	f := newFixture(t)
	f.owned("acme/service", "main", shaA)
	f.answers["acme/service@"] = shaB
	f.deliver("d-late", "push", pushPayload("acme/service", "refs/heads/main", shaA, shaB))
	received := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	if _, err := f.store.DB().Exec(`UPDATE abom_event_delivery SET received_at = ? WHERE delivery_id = 'd-late'`,
		received.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	handled, waited := histogram(t, "abom_event_lag_seconds", "event", "push", "outcome", store.EventDone)

	f.drain()

	f.settled("d-late", store.EventDone, ReasonRequeued)
	n, sum := histogram(t, "abom_event_lag_seconds", "event", "push", "outcome", store.EventDone)
	if n-handled != 1 || sum-waited < 120 {
		t.Errorf("handled %d pushes having waited %vs, want 1 having waited at least the 120s since its receipt",
			n-handled, sum-waited)
	}
	var since, via string
	if err := f.store.DB().QueryRow(`SELECT pending_since, pending_via FROM abom_frontier
		WHERE node_key = 'acme/service' AND ref = ''`).Scan(&since, &via); err != nil {
		t.Fatal(err)
	}
	if began, err := time.Parse(time.RFC3339Nano, since); err != nil || !began.Equal(received) || via != store.ViaEvent {
		t.Errorf("the push began a spell at %s by %q, want when its delivery was received, %s, by %q",
			since, via, received.Format(time.RFC3339Nano), store.ViaEvent)
	}
}

// An event nobody handles is named "other", so a sender of every event GitHub has cannot grow the
// series one event name at a time.
func TestAnUnhandledEventIsTimedUnderOneName(t *testing.T) {
	f := newFixture(t)
	f.deliver("d-odd", "star", []byte(`{}`))
	odd, _ := histogram(t, "abom_event_lag_seconds", "event", "other")

	f.drain()

	if n, _ := histogram(t, "abom_event_lag_seconds", "event", "other"); n-odd != 1 {
		t.Errorf("an unhandled event was timed %d times under other, want once", n-odd)
	}
	if n, _ := histogram(t, "abom_event_lag_seconds", "event", "star"); n != 0 {
		t.Errorf("an unhandled event was timed under its own name")
	}
}
