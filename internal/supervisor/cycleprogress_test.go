package supervisor

import (
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/expand"
)

// A cycle logs only when something happened, so a loop waiting on a retry hours away stays quiet; but
// a re-analysis that finds everything on record settles every repository it claimed, and silence
// through that reads as a hung crawl. Skipping ingests nothing, so the work after ingestion (a full
// findings-to-node relink) has nothing to chew on.
func TestACycleIsReportedAndIngestedByWhatItDid(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		stats                expand.Stats
		progressed, ingested bool
	}{
		{"idle", expand.Stats{}, false, false},
		{"only skipped", expand.Stats{Skipped: 40, Items: 96}, true, false},
		{"analyzed", expand.Stats{Processed: 1, Edges: 12}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cycleProgressed(tc.stats); got != tc.progressed {
				t.Errorf("cycleProgressed = %v, want %v", got, tc.progressed)
			}
			if got := cycleIngested(tc.stats); got != tc.ingested {
				t.Errorf("cycleIngested = %v, want %v", got, tc.ingested)
			}
		})
	}
}

// The status needs somewhere for what the cycle log says: a re-analysis of work on record moves no
// number otherwise (Processed excludes skips), a reused checkout is not a skip, and a starting point
// with nothing to analyze is neither a failure nor unavailable. Distinct values catch a swapped field.
func TestRecordCycleCountsEachKindOfWorkApart(t *testing.T) {
	var st Status

	recordCycle(&st, expand.Stats{
		Processed: 12, Skipped: 40, Reused: 9, Fetched: 3, Items: 96, Failed: 5, Unavailable: 1, Nothing: 2, Discovered: 7, Edges: 30,
	})

	want := Status{Analyzed: 12, Skipped: 40, Reused: 9, Settled: 96, Failed: 5, Unavailable: 1, Nothing: 2, Discovered: 7, Edges: 30}
	if st != want {
		t.Errorf("status = %+v, want %+v", st, want)
	}
}

// A database or an analysis taken from code scanning is work the cycle did not pay for, a refusal
// says why it paid, and nothing is said when nothing was asked; nothing to analyze is its own count.
func TestACycleLineSaysWhatCodeScanningSuppliedAndWhatHadNothingToAnalyze(t *testing.T) {
	took := cycleLine(3, expand.Stats{Processed: 2, Nothing: 2, CodeScanning: expand.ReuseCounts{
		Databases: 1, Refused: map[string]int{"analysis: another configuration": 1}}})
	for _, want := range []string{
		"code scanning took 1 database and 0 analyses; refused analysis: another configuration",
		"2 with nothing to analyze",
	} {
		if !strings.Contains(took, want) {
			t.Errorf("line %q does not say %q", took, want)
		}
	}
	if quiet := cycleLine(3, expand.Stats{Processed: 2}); strings.Contains(quiet, "code scanning") {
		t.Errorf("line %q mentions code scanning, which nothing asked", quiet)
	}
}
