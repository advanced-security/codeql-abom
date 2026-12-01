package simgithub

import (
	"container/list"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// history is a repository's rendered commits and their ids, kept for the most recently read.
type history struct {
	rendered   []synthetic.Rendered
	trees, ids []string
	times      []time.Time
	err        error
	once       sync.Once
	element    *list.Element
}

type repoCache struct {
	mu      sync.Mutex
	entries map[string]*history
	lru     list.List
	limit   int
}

func (c *repoCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *repoCache) get(r *synthetic.Repo) *history {
	key := strings.ToLower(r.FullName())
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*history{}
		c.limit = 4096
	}
	h, ok := c.entries[key]
	if ok {
		c.lru.MoveToFront(h.element)
	} else {
		h = &history{}
		h.element = c.lru.PushFront(key)
		c.entries[key] = h
		for c.lru.Len() > c.limit {
			oldest := c.lru.Back()
			delete(c.entries, oldest.Value.(string))
			c.lru.Remove(oldest)
		}
	}
	c.mu.Unlock()
	h.once.Do(func() {
		h.times = r.Times()
		h.rendered, h.err = r.History()
		h.trees, h.ids = synthetic.IDs(h.rendered)
	})
	return h
}

// repositoryLocks hold one clone at a time to materializing a repository. They are kept apart from
// the history cache: a history evicted while its repository is materializing is read anew by the next
// clone, which must still wait for the first rather than build the same directory beside it.
type repositoryLocks struct {
	mu   sync.Mutex
	held map[string]*repositoryLock
}

type repositoryLock struct {
	sync.Mutex
	// wanting is how many hold or wait for it; the lock is dropped once none do.
	wanting int
}

// lock holds r until the answered release is called.
func (l *repositoryLocks) lock(r *synthetic.Repo) (release func()) {
	key := strings.ToLower(r.FullName())
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]*repositoryLock{}
	}
	held := l.held[key]
	if held == nil {
		held = &repositoryLock{}
		l.held[key] = held
	}
	held.wanting++
	l.mu.Unlock()
	held.Lock()
	return func() {
		held.Unlock()
		l.mu.Lock()
		if held.wanting--; held.wanting == 0 {
			delete(l.held, key)
		}
		l.mu.Unlock()
	}
}

// listed is an account's repositories in an order, as of a second of simulated time.
type listed struct {
	at    time.Time
	repos []*synthetic.Repo
}

type listingCache struct {
	mu   sync.Mutex
	byID map[string]listed
}

// ordered is owner's repositories newest first by pushed or created time, as GitHub lists them.
func (s *Server) ordered(owner, field string) []*synthetic.Repo {
	now := s.Now()
	key := strings.ToLower(owner) + "\x00" + field
	s.listing.mu.Lock()
	defer s.listing.mu.Unlock()
	if l, ok := s.listing.byID[key]; ok && l.at.Equal(now) {
		return l.repos
	}
	repos := s.World.Repositories(owner)
	when := make(map[*synthetic.Repo]time.Time, len(repos))
	for _, r := range repos {
		if field == "created" {
			when[r] = r.Created
			continue
		}
		times := r.Times()
		if head := synthetic.Head(times, now); head >= 0 {
			when[r] = times[head]
		}
	}
	sorted := slices.Clone(repos)
	slices.SortStableFunc(sorted, func(a, b *synthetic.Repo) int { return when[b].Compare(when[a]) })
	if s.listing.byID == nil {
		s.listing.byID = map[string]listed{}
	}
	s.listing.byID[key] = listed{at: now, repos: sorted}
	return sorted
}

// listFor is what c may see of owner's repositories, newest first by pushed or created time, as both
// REST and GraphQL list them.
func (s *Server) listFor(c caller, owner, field string) []*synthetic.Repo {
	var visible []*synthetic.Repo
	for _, repo := range s.ordered(owner, field) {
		if s.visible(c, repo) {
			visible = append(visible, repo)
		}
	}
	return visible
}
