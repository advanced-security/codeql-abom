package expand

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// wholeReads counts the reads of every dependency edge in the organization.
type wholeReads struct {
	store.Backend
	n atomic.Int32
}

func (w *wholeReads) RepositoryDependencies() ([]store.RepositoryDependency, error) {
	w.n.Add(1)
	return w.Backend.RepositoryDependencies()
}

func (w *wholeReads) DependencyCalls() ([]store.DependencyCall, error) {
	w.n.Add(1)
	return w.Backend.DependencyCalls()
}

// A round's settles read the organization's dependency edges once, as the round takes its walks whole,
// rather than once a settle; each round takes them again, which is what drops what left.
func TestEachRoundsSettlesReadTheOrganizationsEdgesOnce(t *testing.T) {
	h := newHarness(t)
	counted := &wholeReads{Backend: h.store}
	h.expander.Store = counted
	for round, names := range [][]string{{"a/one", "b/two", "c/three"}, {"d/four", "e/five", "f/six"}} {
		for _, name := range names {
			owner, repo, _ := strings.Cut(name, "/")
			h.enqueue(item(owner, repo, "", 1))
		}

		stats := h.run(10)

		if stats.Processed < 3 {
			t.Fatalf("round %d analyzed %d; want the 3 queued at least", round+1, stats.Processed)
		}
		if n := counted.n.Load(); n != int32(2*(round+1)) {
			t.Errorf("after round %d of three settles each, the organization's dependency edges were read %d times; want twice a round, the closure and the chain once each",
				round+1, n)
		}
	}
}
