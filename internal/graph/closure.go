package graph

import (
	"slices"
	"sort"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Closure is every repository reachable from a declared account by dependency edges.
//
// This is what bounds discovery. A dependency of something you own is your supply chain however
// deep it sits; a dependency of a repository nothing owned reaches is somebody else's, and
// following it is how a corpus of 56,830 nodes grows from 204 repositories nobody owns.
type Closure struct {
	// byRepository holds every repository admitted, keyed in lower case with the spelling it was
	// first met under. GitHub's names are not case-sensitive and a `uses:` can spell one unlike
	// the row it resolves to; keyed by spelling, the walk stopped at the first difference and all
	// beyond it read as outside. Absence means "not reached", which is a real answer rather than a
	// missing one: the walk visits the whole graph.
	byRepository map[string]string
	roots        int
}

// Contains reports whether a repository is inside the owned closure, however it is spelled.
func (c *Closure) Contains(fullName string) bool {
	if c == nil {
		return true
	}
	_, ok := c.byRepository[strings.ToLower(fullName)]
	return ok
}

// Roots is how many declared repositories the walk started from. Zero means nothing is declared
// or nothing declared is in the graph, and a caller drawing a conclusion from an empty closure
// needs to be able to tell those from a corpus that genuinely reaches nothing.
func (c *Closure) Roots() int {
	if c == nil {
		return 0
	}
	return c.roots
}

// Size is how many repositories are admitted.
func (c *Closure) Size() int {
	if c == nil {
		return 0
	}
	return len(c.byRepository)
}

// Repositories is every repository admitted, sorted so two closures can be diffed.
func (c *Closure) Repositories() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.byRepository))
	for _, name := range c.byRepository {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// OwnedClosure walks outward from the declared accounts at repository granularity.
func (b *Builder) OwnedClosure() (*Closure, error) {
	roots, err := b.Store.OwnedRepositories()
	if err != nil {
		return nil, err
	}
	return b.ClosureFrom(roots)
}

// KeepList names corpus repositories the declared scope reaches, and the closure behind them.
func (b *Builder) KeepList() ([]string, *Closure, error) {
	closure, err := b.OwnedClosure()
	if err != nil {
		return nil, nil, err
	}
	all, err := b.Store.AllRepositories()
	if err != nil {
		return nil, nil, err
	}
	keep := make([]string, 0, len(all))
	for _, name := range all {
		if closure.Contains(name) {
			keep = append(keep, name)
		}
	}
	return keep, closure, nil
}

// ClosureFrom walks outward from an explicit root set, so a declaration that has not been stored
// can be measured before anyone commits to it.
func (b *Builder) ClosureFrom(roots []string) (*Closure, error) {
	// Edges by containing repository to the repository each target belongs to. The target's
	// owner and repo come from the node rather than its repository_row_id, which a node first
	// seen as somebody else's dependency does not have.
	rows, err := b.Store.RepositoryDependencies()
	if err != nil {
		return nil, err
	}
	dependsOn := dependencies{}
	dependsOn.add(rows)
	out := &Closure{byRepository: map[string]string{}, roots: len(roots)}
	out.admit(dependsOn, roots...)
	return out, nil
}

// dependencies are the repositories each depends on, keyed in lower case.
type dependencies map[string][]string

func (d dependencies) add(rows []store.RepositoryDependency) {
	for _, r := range rows {
		from := strings.ToLower(r.From)
		if !slices.Contains(d[from], r.To) {
			d[from] = append(d[from], r.To)
		}
	}
}

// admit takes names into the closure and whatever they reach through dependsOn.
func (c *Closure) admit(dependsOn dependencies, names ...string) {
	queue := make([]string, 0, len(names))
	take := func(name string) {
		key := strings.ToLower(name)
		if _, seen := c.byRepository[key]; !seen {
			c.byRepository[key] = name
			queue = append(queue, key)
		}
	}
	for _, n := range names {
		take(n)
	}
	for len(queue) > 0 {
		from := queue[0]
		queue = queue[1:]
		for _, to := range dependsOn[from] {
			take(to)
		}
	}
}
