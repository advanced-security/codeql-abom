package expand

import (
	"fmt"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// QueueOwned queues the owned repositories of the accounts named, or of every account where none is.
//
// SeedFrontier reads edges, so it can only queue the dependencies of a repository already analyzed;
// the operator's own repositories need an explicit first batch. They are queued at depth 0, and
// claiming is depth-first, so the operator's own work precedes every hop of anybody's supply chain.
func QueueOwned(s store.Backend, q store.Frontier, owners ...string) (int, error) {
	read := s.OwnedRepositories
	if len(owners) > 0 {
		read = func() ([]string, error) { return s.OwnedRepositoriesOf(owners...) }
	}
	owned, err := read()
	if err != nil {
		return 0, fmt.Errorf("reading owned repositories: %w", err)
	}
	var items []store.Item
	for _, fullName := range owned {
		owner, repo, ok := strings.Cut(fullName, "/")
		if !ok || owner == "" || repo == "" {
			// Without both halves there is no checkout to perform, and the row would sit in
			// the queue failing for as long as the queue exists.
			continue
		}
		// DiscoveredFrom is deliberately empty: this is queued because the operator owns it,
		// and naming a referrer would invent a dependency nobody recorded.
		items = append(items, store.Item{NodeKey: fullName, Owner: owner, Repo: repo, Depth: 0})
	}
	return q.Enqueue(items)
}
