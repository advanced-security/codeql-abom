package enumerate

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Readings reads, beside the crawl, what each repository a listing named protects and how code
// scanning is set up for it.
//
// Those are a request or more per owned repository, so read before the queue they would hold a large
// organization's first analysis behind its budget: handed here, the listing queues at once and the
// crawl analyzes while they are read. A read that fails is counted and left for the next listing to
// hand over again, because not asked is not unprotected.
type Readings struct {
	Store    store.Backend
	Branches ReadBranches
	Setup    ReadSetup

	mu       sync.Mutex
	pending  []string
	held     map[string]bool
	progress ReadingsProgress
	wake     chan struct{}
}

// ReadingsProgress is what Readings has read since the process started, and how much is waiting.
type ReadingsProgress struct {
	// Pending is how many repositories wait to be read.
	Pending int `json:"pending"`
	// Read is how many were read whole, and Unread how many had a reading that failed.
	Read   int    `json:"read"`
	Unread int    `json:"unread"`
	Why    string `json:"why,omitempty"`
}

// readingsBatch is how many repositories one pass reads before taking what was handed over since.
const readingsBatch = 200

// Add hands repositories over to be read. One already waiting or being read is not taken twice.
func (r *Readings) Add(repositories []string) {
	r.mu.Lock()
	if r.held == nil {
		r.held = map[string]bool{}
	}
	for _, name := range repositories {
		key := strings.ToLower(name)
		if r.held[key] {
			continue
		}
		r.held[key] = true
		r.pending = append(r.pending, name)
	}
	r.progress.Pending = len(r.pending)
	wake := r.signal()
	r.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Progress reports what has been read and what is waiting.
func (r *Readings) Progress() ReadingsProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.progress
}

// signal is the channel Add wakes Run on, made on first use. Called with mu held.
func (r *Readings) signal() chan struct{} {
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	return r.wake
}

// Run reads what is handed over until the context ends.
func (r *Readings) Run(ctx context.Context, logf func(string, ...any)) {
	r.mu.Lock()
	wake := r.signal()
	r.mu.Unlock()
	for {
		batch := r.take()
		if len(batch) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				continue
			}
		}
		if err := r.read(ctx, batch); err != nil && ctx.Err() == nil {
			logf("could not record what %d repositories protect and how code scanning is set up: %v", len(batch), err)
		}
		r.release(batch)
		if ctx.Err() != nil {
			return
		}
	}
}

func (r *Readings) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := min(readingsBatch, len(r.pending))
	batch := r.pending[:n:n]
	r.pending = r.pending[n:]
	r.progress.Pending = len(r.pending)
	return batch
}

func (r *Readings) release(batch []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range batch {
		delete(r.held, strings.ToLower(name))
	}
}

// read reads one batch handed over, counting each repository asked as read or unread.
func (r *Readings) read(ctx context.Context, batch []string) error {
	var one AccountEnumeration
	asked, unread, err := r.readNow(ctx, batch, &one)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress.Read += len(asked) - len(unread)
	r.progress.Unread += len(unread)
	if r.progress.Why == "" {
		r.progress.Why = cmp.Or(one.BranchesUnreadWhy, one.SetupUnreadWhy)
	}
	return err
}

// readNow reads what each owned repository among listed protects and how code scanning is set up for
// it into one, reading ownership once, and reports the owned repositories it asked about and those it
// could not read.
func (r *Readings) readNow(ctx context.Context, listed []string, one *AccountEnumeration) (asked, unread []string, err error) {
	if len(listed) == 0 || (r.Branches == nil && r.Setup == nil) {
		return nil, nil, nil
	}
	ours, err := r.Store.OwnedAmong(listed)
	if err != nil {
		return nil, nil, err
	}
	asked = slices.DeleteFunc(slices.Clone(listed), func(n string) bool { return !ours[strings.ToLower(n)] })
	if unread, err = r.rememberBranches(ctx, asked, one); err != nil {
		return asked, unread, err
	}
	for _, repository := range r.rememberSetup(ctx, asked, one) {
		if !slices.Contains(unread, repository) {
			unread = append(unread, repository)
		}
	}
	return asked, unread, nil
}
