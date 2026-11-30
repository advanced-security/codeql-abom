package graph

import (
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store/storetest"
)

// The crawl's resolved tag-to-commit pair must be recorded for later graph walks.
func TestRebuildRecordsWhatTheCrawlResolved(t *testing.T) {
	s := storetest.Open(t)
	if _, err := s.DB().Exec(`
		INSERT INTO abom_frontier (node_key, ref, owner, repo, depth, status, score,
			enqueued_at, analysis_count, resolved_sha)
		VALUES ('actions/checkout', 'v4.2.2', 'actions', 'checkout', 1, 'done', 1,
			'2026-01-01T00:00:00Z', 1, 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678')`); err != nil {
		t.Fatalf("seeding the queue: %v", err)
	}

	if _, err := (&Builder{Store: s}).Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}

	got, ok, err := s.SemverForSHA("actions", "checkout", "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678")
	if err != nil {
		t.Fatalf("SemverForSHA: %v", err)
	}
	if !ok || got != "v4.2.2" {
		t.Errorf("SemverForSHA = %q, %v; the rebuild must record what the crawl resolved", got, ok)
	}
}
