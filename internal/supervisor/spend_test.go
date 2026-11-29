package supervisor

import (
	"context"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// A loop that cannot say what it spent cannot be steered, and the spend is what makes advancing the
// depth cap a priced decision. An empty queue is recorded as having nothing outstanding, since
// recording it as depth 0 would be an absent measurement drawn as one.
func TestACycleRecordsItsSpend(t *testing.T) {
	for _, tc := range []struct {
		name            string
		queue           map[string]int
		wantOutstanding bool
		wantDepth       int
	}{
		{"outstanding work", map[string]int{"actions/checkout": 1, "actions/setup-go": 2}, true, 1},
		{"a complete closure", nil, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup, s := newSupervisor(t)
			for key, depth := range tc.queue {
				queueOne(t, sup, key, depth)
			}

			runOneCycle(sup)

			cycles, err := s.RecentCycles(1)
			if err != nil || len(cycles) == 0 {
				t.Fatalf("RecentCycles = %v, %v; a cycle ran and recorded nothing about what it cost", cycles, err)
			}
			if cycles[0].Cycle == 0 || cycles[0].StartedAt == "" {
				t.Errorf("recorded cycle %+v has no number or start time", cycles[0])
			}
			if cycles[0].HasOutstanding != tc.wantOutstanding || cycles[0].ShallowestIncomplete != tc.wantDepth {
				t.Errorf("outstanding = %v at depth %d, want %v at depth %d",
					cycles[0].HasOutstanding, cycles[0].ShallowestIncomplete, tc.wantOutstanding, tc.wantDepth)
			}
		})
	}
}

// Fetches and Builds were once the analysis count: a tree served from the cache billed as a clone,
// and a database code scanning supplied as a build. Distinct values catch either mapping.
func TestTheRecordedSpendCountsClonesBuildsAndReadsNotAnalyses(t *testing.T) {
	sup, s := newSupervisor(t)

	sup.recordSpend(expand.Stats{
		Processed: 5, Fetched: 3, Reused: 2, Built: 2, TreeReads: 4,
		CodeScanning: expand.ReuseCounts{Databases: 2, Analyses: 1, Refused: map[string]int{"database: another commit": 1}},
	}, nil, sup.now())

	cycles, err := s.RecentCycles(1)
	if err != nil || len(cycles) != 1 {
		t.Fatalf("RecentCycles = %+v, %v; want the one cycle", cycles, err)
	}
	c := cycles[0]
	if c.Fetches != 3 || c.Builds != 2 || c.Evaluations != 5 || c.TreeReads != 4 {
		t.Errorf("recorded %+v, want 3 clones, 2 builds, 5 evaluations and 4 tree reads", c)
	}
	if c.CodeScanning == nil || c.CodeScanning.Databases != 2 || c.CodeScanning.Analyses != 1 ||
		c.CodeScanning.Refused["database: another commit"] != 1 {
		t.Errorf("kept %+v, want what code scanning supplied and its one refusal", c.CodeScanning)
	}
	if total, err := s.CycleTotals(); err != nil || total.TreeReads != 4 {
		t.Errorf("totals = %+v, %v; want 4 tree reads carried", total, err)
	}
}

// Freshness is the objective's third stage, so it waits on completeness at every depth, not on a
// momentarily empty queue.
func TestFreshnessWaitsUntilCompletenessIsSatisfied(t *testing.T) {
	for name, outstanding := range map[string]bool{"unanalyzed work at depth 1": true, "nothing outstanding": false} {
		t.Run(name, func(t *testing.T) {
			sup, _ := newSupervisor(t)
			if outstanding {
				queueOne(t, sup, "actions/unfinished", 1)
			}

			progress, err := sup.Queue.Completeness()
			if err != nil {
				t.Fatalf("Completeness: %v", err)
			}
			if _, got := store.ShallowestIncomplete(progress); got != outstanding {
				t.Fatalf("outstanding = %v, want %v: the fixture proves nothing", got, outstanding)
			}
			if freshnessDue(progress) == outstanding {
				t.Errorf("freshnessDue = %v with outstanding = %v", !outstanding, outstanding)
			}
		})
	}
}

func queueOne(t *testing.T, sup *Supervisor, key string, depth int) {
	t.Helper()
	owner, repo, _ := strings.Cut(key, "/")
	if _, err := sup.Queue.Enqueue([]store.Item{{
		NodeKey: key, Owner: owner, Repo: repo, Depth: depth, Ref: "v1",
	}}); err != nil {
		t.Fatalf("Enqueue(%s): %v", key, err)
	}
}

func runOneCycle(sup *Supervisor) {
	sup.cycle(context.Background())
}
