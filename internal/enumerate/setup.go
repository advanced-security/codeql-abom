package enumerate

import (
	"context"
	"sync"
)

// ReadSetup reads and records one owned repository's code scanning setup: default setup, who runs
// its CodeQL analyses, and whether code scanning holds its Actions database.
type ReadSetup func(ctx context.Context, repository string) error

// ReadConfigurations reads and records an account's code security configurations and where each
// is applied. An account's whole answer, so only a full listing asks it.
type ReadConfigurations func(ctx context.Context, account string) error

// rememberSetup reads each owned repository's setup, several at once, and reports those it could not
// read. A read that fails leaves the last reading standing, because not asked is not switched off.
func (r *Readings) rememberSetup(ctx context.Context, owned []string, one *AccountEnumeration) []string {
	if r.Setup == nil {
		return nil
	}
	failed := make([]error, len(owned))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(setupWorkers, len(owned)) {
		wg.Go(func() {
			for i := range next {
				failed[i] = r.Setup(ctx, owned[i])
			}
		})
	}
	for i := range owned {
		next <- i
	}
	close(next)
	wg.Wait()
	var unread []string
	for i, err := range failed {
		if err == nil {
			one.SetupRead++
			continue
		}
		unread = append(unread, owned[i])
		one.SetupUnread++
		if one.SetupUnreadWhy == "" {
			one.SetupUnreadWhy = owned[i] + ": " + err.Error()
		}
	}
	return unread
}

// setupWorkers is how many repositories are read at once. Each read is round trips the pool paces,
// so overlapping them costs no more quota, and a large organization read one at a time would hold
// the crawl for hours.
const setupWorkers = 8

// rememberConfigurations reads an account's configurations, reporting a failure rather than
// returning it: the listing it arrived with is worth more than the configurations.
func (o Options) rememberConfigurations(ctx context.Context, account string, one *AccountEnumeration) {
	if o.Configurations == nil {
		return
	}
	if err := o.Configurations(ctx, account); err != nil {
		one.ConfigurationsUnread = err.Error()
		return
	}
	one.ConfigurationsRead = true
}
