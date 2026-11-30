package expand

import (
	"context"
	"fmt"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Selection is what one selective requeue put back, and what it judged by.
//
// The identity travels with the count because a count alone cannot be checked against anything.
type Selection struct {
	Requeued int
	// Expedited counts what will run ahead of the ranking. Requeueing and expediting are
	// separate decisions, so they are separate numbers.
	Expedited int
	// CLIVersion and Packs are empty for a selection that did not judge staleness.
	CLIVersion string
	Packs      int
}

// RequeueStale puts back the dependencies whose repository was not analyzed at the identity the
// bound suites resolve to now.
//
// One implementation for the command line and the interface. Assembled separately they would
// disagree the moment either grew a field, and the disagreement reads as a crawl doing too much
// rather than as a bug.
func (e *Expander) RequeueStale(ctx context.Context) (Selection, error) {
	cliVersion, digests, err := e.CurrentIdentity(ctx)
	if err != nil {
		return Selection{}, fmt.Errorf("resolving what the bound suites run now: %w", err)
	}
	n, err := e.Store.RequeueStale(cliVersion, digests)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Requeued: n, CLIVersion: cliVersion, Packs: len(digests)}, nil
}

// RequeueRepository puts back the dependencies one repository answers, ahead of the ranking.
//
// Expediting is the second half of the same request: someone who has just fixed a dependency
// they own wants that one answer, and filing it behind nine hundred better-scored items refuses
// the request in all but name. It runs even when nothing was put back, because a repository
// already in the queue can still be moved to the front — which is what "run this next" meant.
func (e *Expander) RequeueRepository(name string) (Selection, error) {
	name = strings.TrimSpace(name)
	if e.SourcePolicy != nil {
		e.SourcePolicy.Invalidate(name)
	}
	n, err := e.Store.RequeueRepository(name)
	if err != nil {
		return Selection{}, err
	}

	keys, err := e.Store.FrontierKeysFor(name)
	if err != nil {
		return Selection{}, err
	}
	expedited, err := e.Queue.Expedite(keys...)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Requeued: n, Expedited: expedited}, nil
}

// PutBack runs exactly the chosen rows again ahead of the ranking, having admission read each
// repository again: what prompts it follows a fix, so a remembered refusal would refuse it in all but
// name. hold, when given, names the rows no worker may claim until what decides them is read. It
// reports how many rows it moved ahead.
func (e *Expander) PutBack(refs []store.NodeRef, hold func(found store.Resync) store.ResyncHold) (store.Resync, int, error) {
	got, err := e.Store.ResyncRows(refs, func(found store.Resync) store.ResyncHold {
		for _, repository := range found.Repositories {
			e.SourcePolicy.Invalidate(repository)
		}
		if hold == nil {
			return store.ResyncHold{}
		}
		return hold(found)
	})
	if err != nil {
		return got, 0, err
	}
	expedited, err := e.Queue.ExpediteRefs(refs)
	if err != nil {
		return got, 0, err
	}
	e.Poke()
	return got, expedited, nil
}
