package store

import (
	"slices"
	"testing"
	"time"
)

var exportOpened = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// recordedExport keeps export #7 of abom/actions/unpinned v1, nothing yet known of it.
func recordedExport(t *testing.T, s *Store) QueryExport {
	t.Helper()
	e := QueryExport{Query: "abom/actions/unpinned", Version: "v1", Bundle: "sha-1", Repository: "acme/queries",
		Number: 7, URL: "https://github.com/acme/queries/pull/7", Branch: "abom/export/unpinned-v1", Decision: "d-1",
		OpenedAt: exportOpened}
	if err := s.RecordExport(e); err != nil {
		t.Fatal(err)
	}
	return e
}

func unsettledNumbers(t *testing.T, s *Store) []int {
	t.Helper()
	exports, err := s.UnsettledExports()
	if err != nil {
		t.Fatal(err)
	}
	numbers := []int{}
	for _, e := range exports {
		numbers = append(numbers, e.Number)
	}
	return numbers
}

// An export is kept with what became of its pull request, unknown until read. One never read, open, or
// merged into no release yet is unsettled and read again; one a release holds is settled.
func TestAnExportIsUnsettledUntilAReleaseHoldsIt(t *testing.T) {
	s := newTestStore(t)
	first := recordedExport(t, s)
	exports, err := s.QueryExports(first.Query)
	if err != nil || len(exports) != 1 || exports[0] != first {
		t.Fatalf("QueryExports = %+v, %v; want the export as recorded, nothing yet known of it", exports, err)
	}
	if got := unsettledNumbers(t, s); !slices.Equal(got, []int{7}) {
		t.Errorf("unsettled = %v; want #7, never read", got)
	}

	merged := exportOpened.Add(2 * time.Hour)
	status := ExportStatus{State: "merged", Head: "head-sha", MergeSHA: "merge-sha", MergedAt: merged,
		TestConclusion: "success", TestURL: "https://github.com/acme/queries/actions/runs/3", CheckedAt: merged.Add(time.Minute)}
	if err := s.SettleExport("acme/queries", 7, status); err != nil {
		t.Fatal(err)
	}
	if got := unsettledNumbers(t, s); !slices.Equal(got, []int{7}) {
		t.Errorf("unsettled = %v; want #7, merged into no release yet", got)
	}
	status.ReleaseTag, status.ReleaseURL = "v0.2.0", "https://github.com/acme/queries/releases/tag/v0.2.0"
	status.ReleasedAt, status.CheckedAt = merged.Add(24*time.Hour), merged.Add(25*time.Hour)
	if err := s.SettleExport("acme/queries", 7, status); err != nil {
		t.Fatal(err)
	}
	if got := unsettledNumbers(t, s); len(got) != 0 {
		t.Errorf("unsettled = %v; want none once a release holds #7", got)
	}
	settled := first
	settled.ExportStatus = status
	if exports, err := s.QueryExports(first.Query); err != nil || len(exports) != 1 || exports[0] != settled {
		t.Errorf("QueryExports = %+v, %v; want #7 with its release", exports, err)
	}
}

// Exporting the same bundle again answers the same pull request, which keeps when it opened and takes
// the newest decision; one closed unmerged is settled, and a query's exports read newest first.
func TestAnExportOpenedAgainKeepsWhenItsPullRequestOpened(t *testing.T) {
	s := newTestStore(t)
	first := recordedExport(t, s)
	second := first
	second.Version, second.Bundle, second.Number, second.URL = "v2", "sha-2", 9, "https://github.com/acme/queries/pull/9"
	second.Branch, second.Decision, second.OpenedAt = "abom/export/unpinned-v2", "d-2", exportOpened.Add(48*time.Hour)
	again := second
	again.Decision, again.OpenedAt = "d-3", second.OpenedAt.Add(time.Hour)
	for _, e := range []QueryExport{second, again} {
		if err := s.RecordExport(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SettleExport("acme/queries", 9, ExportStatus{State: "closed", Head: "head-2", CheckedAt: again.OpenedAt}); err != nil {
		t.Fatal(err)
	}
	if got := unsettledNumbers(t, s); !slices.Equal(got, []int{7}) {
		t.Errorf("unsettled = %v; want #7 alone, #9 closed unmerged", got)
	}

	exports, err := s.QueryExports(first.Query)
	if err != nil || len(exports) != 2 || exports[1] != first {
		t.Fatalf("QueryExports = %+v, %v; want #9 then #7", exports, err)
	}
	if got := exports[0]; got.Number != 9 || got.Decision != "d-3" || !got.OpenedAt.Equal(second.OpenedAt) || got.State != "closed" {
		t.Errorf("the re-exported #9 reads %+v; want the newest decision, the first opening, and closed", got)
	}
	if none, err := s.QueryExports("abom/actions/other"); err != nil || len(none) != 0 {
		t.Errorf("another query's exports = %+v, %v; want none", none, err)
	}
}

// A pull request closed unmerged can be reopened, so an export GitHub says was reopened, or one an export
// answers again with it, is read again rather than left closed for good; a merged one cannot reopen.
func TestAClosedExportReopenedIsReadAgain(t *testing.T) {
	s := newTestStore(t)
	first := recordedExport(t, s)
	closed := ExportStatus{State: "closed", Head: "head-sha", CheckedAt: exportOpened.Add(time.Hour)}
	if err := s.SettleExport("acme/queries", 7, closed); err != nil {
		t.Fatal(err)
	}
	if got := unsettledNumbers(t, s); len(got) != 0 {
		t.Fatalf("unsettled = %v; want none while #7 is closed", got)
	}

	if reopened, err := s.ReopenExport("acme/queries", 7); err != nil || !reopened {
		t.Errorf("ReopenExport = %v, %v; want #7 reopened", reopened, err)
	}
	if got := unsettledNumbers(t, s); !slices.Equal(got, []int{7}) {
		t.Errorf("unsettled = %v; want #7, reopened, read again", got)
	}

	if err := s.SettleExport("acme/queries", 7, closed); err != nil {
		t.Fatal(err)
	}
	again := first
	again.Decision = "d-2"
	if err := s.RecordExport(again); err != nil {
		t.Fatal(err)
	}
	if got := unsettledNumbers(t, s); !slices.Equal(got, []int{7}) {
		t.Errorf("unsettled = %v; want #7, which an export answered again open, read again", got)
	}

	merged := ExportStatus{State: "merged", Head: "head-sha", MergeSHA: "merge-sha", MergedAt: exportOpened.Add(2 * time.Hour),
		ReleaseTag: "v0.2.0", ReleaseURL: "https://github.com/acme/queries/releases/tag/v0.2.0",
		ReleasedAt: exportOpened.Add(24 * time.Hour), CheckedAt: exportOpened.Add(25 * time.Hour)}
	if err := s.SettleExport("acme/queries", 7, merged); err != nil {
		t.Fatal(err)
	}
	if reopened, err := s.ReopenExport("acme/queries", 7); err != nil || reopened {
		t.Errorf("ReopenExport of a merged export = %v, %v; want it left settled", reopened, err)
	}
	if got := unsettledNumbers(t, s); len(got) != 0 {
		t.Errorf("unsettled = %v; want none once a release holds #7", got)
	}
}
