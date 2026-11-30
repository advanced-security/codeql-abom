// Package waittest waits in tests for what another goroutine will make true.
package waittest

import (
	"testing"
	"time"
)

// Until polls cond until it holds, and fails the test naming what it waited for once the test's
// context ends or half a minute passes: long enough that a loaded machine is never the failure.
func Until(t testing.TB, what string, cond func() bool) {
	t.Helper()
	give := time.After(30 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-give:
			t.Fatalf("still waiting for %s", what)
		case <-t.Context().Done():
			t.Fatalf("still waiting for %s: %v", what, t.Context().Err())
		case <-tick.C:
		}
	}
}
