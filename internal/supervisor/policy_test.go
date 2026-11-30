package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// The age is how long ago reach was last measured; the staleness's At is derived from it.
func TestWhenReachIsRebuilt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		st      store.ReachStaleness
		age     time.Duration
		drained bool
		due     bool
		why     string // a substring the operator-facing reason must hold; any non-empty reason when due and ""
	}{
		{"never measured", store.ReachStaleness{Never: true}, 0, false, true, ""},
		// Its cost tracks corpus size, so a rebuild that would change nothing is pure cost.
		{"a trivial change", store.ReachStaleness{NewEdges: 4, TotalEdges: 15000}, time.Hour, false, false, ""},
		{"enough dependencies arrived", store.ReachStaleness{NewEdges: 600, TotalEdges: 15000}, time.Hour, false, true, "600"},
		// A fixed count is the wrong bar at either scale: 12 edges matter in 900 and say nothing in a million.
		{"a small corpus lowers the bar", store.ReachStaleness{NewEdges: 12, TotalEdges: 900}, time.Hour, false, true, ""},
		{"a large corpus ignores a handful of edges", store.ReachStaleness{NewEdges: 12, TotalEdges: 1_000_000}, time.Hour, false, false, ""},
		{"past the age ceiling", store.ReachStaleness{NewEdges: 1, TotalEdges: 15000}, 25 * time.Hour, false, true, ""},
		{"a drain after an arrival", store.ReachStaleness{NewEdges: 1, TotalEdges: 15000}, time.Hour, true, true, ""},
		// An idle crawl drains every cycle: rebuilding each time was 59 of 65 rebuilds with nothing new.
		{"a drain with nothing changed", store.ReachStaleness{TotalEdges: 15000}, time.Hour, true, false, ""},
		// A cycle can change the graph without adding an edge: a finding, a commit that moved, a prune.
		{"a drain after cycles changed the graph", store.ReachStaleness{Generations: 3, TotalEdges: 15000}, time.Hour, true, true, "3 cycles"},
		{"the floor holds when the queue drains", store.ReachStaleness{NewEdges: 9000, TotalEdges: 15000}, time.Second, true, false, ""},
		// Only a rebuild fills figures this build counts and the derived reach lacks, so no floor applies.
		{"reach derived before its figures existed", store.ReachStaleness{Incomplete: true, TotalEdges: 15000}, time.Minute, false, true, ""},
		// Waiting nine times as long as the last rebuild took keeps rebuilds to a tenth of the store's time.
		{"inside the share a slow rebuild may take", store.ReachStaleness{RebuildTook: 100 * time.Second, NewEdges: 9000, TotalEdges: 150000}, 6 * time.Minute, false, false, ""},
		{"inside the share on a drain", store.ReachStaleness{RebuildTook: 100 * time.Second, NewEdges: 9000, TotalEdges: 150000}, 6 * time.Minute, true, false, ""},
		{"past the share", store.ReachStaleness{RebuildTook: 100 * time.Second, NewEdges: 9000, TotalEdges: 150000}, 16 * time.Minute, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			tc.st.At = now.Add(-tc.age)

			due, why := AggregatePolicy{}.due(tc.st, tc.drained, now)

			if due != tc.due {
				t.Fatalf("due = %v (%q), want %v", due, why, tc.due)
			}
			if due && (why == "" || !strings.Contains(why, tc.why)) {
				t.Errorf("reason %q, want one holding %q: it is what the operator is shown", why, tc.why)
			}
		})
	}
}
