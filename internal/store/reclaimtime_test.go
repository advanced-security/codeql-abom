package store

import (
	"testing"
	"time"
)

func TestReclaimComparesInstantsRatherThanTrimmedTimestampStrings(t *testing.T) {
	s := newTestStore(t)
	instant := time.Date(2026, 10, 9, 0, 0, 0, 120000000, time.UTC)
	q := s.Frontier(FrontierOptions{Now: func() time.Time { return instant }})
	if _, err := q.Enqueue([]Item{{NodeKey: "vendor/action", Owner: "vendor", Repo: "action", Depth: 1}}); err != nil {
		t.Fatal(err)
	}
	if items, err := q.Claim(1); err != nil || len(items) != 1 {
		t.Fatalf("claim: %+v %v", items, err)
	}
	instant = instant.Add(3400 * time.Microsecond)
	if n, err := q.ReclaimStale(0); err != nil || n != 1 {
		t.Fatalf("the older claim was not reclaimed: %d %v", n, err)
	}
}

// A claim its holder still holds is not taken back however old it is: a worker's Job runs toward a
// deadline as long as the lease, and taken back it would be claimed again and analyzed twice. One
// nobody holds is, so a claim dropped in flight is not stranded while the rest of the crawl runs.
func TestAClaimStillHeldIsNotReclaimedAndOneDroppedIs(t *testing.T) {
	s := newTestStore(t)
	q := s.Frontier(FrontierOptions{})
	if _, err := q.Enqueue([]Item{{NodeKey: "vendor/held", Owner: "vendor", Repo: "held", Depth: 1},
		{NodeKey: "vendor/dropped", Owner: "vendor", Repo: "dropped", Depth: 1}}); err != nil {
		t.Fatal(err)
	}
	claimed, err := q.Claim(2)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	held := claimed[0]
	if held.NodeKey != "vendor/held" {
		held = claimed[1]
	}

	n, err := q.ReclaimStale(0, held.ClaimID)

	if err != nil || n != 1 {
		t.Fatalf("reclaimed %d, %v; want the one claim nobody holds", n, err)
	}
	if got := statusOfKey(t, s, "vendor/held"); got != StatusRunning {
		t.Errorf("the held claim is %q after reclaiming; want it still running", got)
	}
	if got := statusOfKey(t, s, "vendor/dropped"); got != StatusPending {
		t.Errorf("the dropped claim is %q after reclaiming; want it back in the queue", got)
	}
}
