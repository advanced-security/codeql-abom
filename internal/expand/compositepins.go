package expand

import (
	"fmt"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// ExpediteCompositePins prioritizes the composite actions the operator's workflows pin, at the
// references they pin, and never enqueues (SeedFrontier already queued them). A child edge is
// attributable to a consumer only when the parent was analyzed at the pinned reference, so until
// these are read the submission reports a shallower supply chain than exists.
func ExpediteCompositePins(s store.Backend, q store.Frontier) (int, error) {
	pins, err := s.UnanalyzedCompositePins()
	if err != nil {
		return 0, fmt.Errorf("reading unanalyzed composite pins: %w", err)
	}

	refs := make([]store.NodeRef, 0, len(pins))
	for _, p := range pins {
		if p.Owner == "" || p.Repo == "" {
			// Nothing can be checked out for a reference that names no repository.
			continue
		}
		refs = append(refs, store.NodeRef{NodeKey: p.NodeKey, Ref: p.Ref})
	}
	return q.ExpediteRefs(refs)
}
