package graph

import (
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Walks are the owned closure and how each dependency comes into the supply chain, taken whole once a
// round and extended as each settle writes, because taken whole either reads every dependency edge in
// the organization. A settle only adds: what leaves either waits for the next round's walk, since what
// one repository dropped another may still reach.
type Walks struct {
	Store store.Backend
	// MaxAge is how old a walk may be before whatever asks next takes it whole again, so a declaration
	// reaches the queue while nothing crawls; zero waits for the next Refresh.
	MaxAge time.Duration

	mu        sync.Mutex
	taken     bool
	takenAt   time.Time
	closure   *Closure
	dependsOn dependencies
	chain     *chain
	// version moves whenever the closure may have: each time it is taken, and each settle that grew it.
	version uint64
	// now is the clock a walk's age is read by; nil is the system's.
	now func() time.Time
}

func (w *Walks) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// Refresh takes both walks whole.
func (w *Walks) Refresh() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.take()
}

// take reads both walks whole. Called with mu held.
func (w *Walks) take() error {
	roots, err := w.Store.OwnedRepositories()
	if err != nil {
		return err
	}
	rows, err := w.Store.RepositoryDependencies()
	if err != nil {
		return err
	}
	calls, err := w.Store.DependencyCalls()
	if err != nil {
		return err
	}
	dependsOn := dependencies{}
	dependsOn.add(rows)
	closure := &Closure{byRepository: map[string]string{}, roots: len(roots)}
	closure.admit(dependsOn, roots...)
	chain := newChain()
	chain.add(calls)
	w.closure, w.dependsOn, w.chain, w.taken, w.takenAt = closure, dependsOn, chain, true, w.clock()
	w.version++
	return nil
}

// held takes both walks whole the first time anything asks, and again once they are older than MaxAge.
// Called with mu held.
func (w *Walks) held() error {
	if w.taken && (w.MaxAge <= 0 || w.clock().Sub(w.takenAt) < w.MaxAge) {
		return nil
	}
	return w.take()
}

// Settled adds what repository's own edges now say to both walks, and reports whether it is inside
// the closure.
func (w *Walks) Settled(repository string) (bool, error) {
	rows, err := w.Store.RepositoryDependenciesOf(repository)
	if err != nil {
		return false, err
	}
	calls, err := w.Store.DependencyCallsOf(repository)
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.held(); err != nil {
		return false, err
	}
	w.dependsOn.add(rows)
	inside := w.closure.Contains(repository)
	if inside {
		admitted := len(w.closure.byRepository)
		w.closure.admit(w.dependsOn, w.dependsOn[strings.ToLower(repository)]...)
		if len(w.closure.byRepository) != admitted {
			w.version++
		}
	}
	w.chain.add(calls)
	return inside, nil
}

// Of reports how the round's chain classifies a dependency, as SupplyChain.Of does.
func (w *Walks) Of(nodeKey string) (runtime, known bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.held(); err != nil {
		return false, false
	}
	runtime, known = w.chain.byKey[nodeKey]
	return runtime, known
}

// Version changes whenever Names may answer differently, taking the walks again first if they are too
// old; a walk that could not be taken moves it too, so whoever asks reads Names and meets the error.
func (w *Walks) Version() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.held(); err != nil {
		w.version++
	}
	return w.version
}

// Names is every repository the round's closure admits, as the discovery queue bounds its claims by.
func (w *Walks) Names() ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.held(); err != nil {
		return nil, err
	}
	return w.closure.Repositories(), nil
}
