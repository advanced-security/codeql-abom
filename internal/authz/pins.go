package authz

import (
	"fmt"
	"sync"
)

// pinPage is how many entries one read of the chain takes. A checkpoint lies within checkpointEvery
// of any entry, so one read usually reaches it.
const pinPage = 2 * checkpointEvery

// Pins remembers the entries a retired key signed that the chain has been shown to commit to. The
// zero value is ready to use, and it is safe for concurrent use.
type Pins struct {
	mu   sync.Mutex
	held map[string]bool
}

// vouch shows that the log's chain commits to e, up to a checkpoint a key still deciding signed. A
// retired key's signature verifies wherever it was trusted, so a copy of the key could rewrite such a
// row; the chain is all that records the original. An entry is remembered by its position, digest and
// chain, so a row changed since reads as another entry and is walked again.
func (p *Pins) vouch(b Bundle, e Entry, log LogReader) error {
	key := fmt.Sprintf("%d %s %s", e.Seq, e.Digest, e.Chain)
	if p != nil {
		p.mu.Lock()
		held := p.held[key]
		p.mu.Unlock()
		if held {
			return nil
		}
	}
	if log == nil {
		return fmt.Errorf("authz: entry %d was signed by a retired key, and no log was given to read the chain from", e.Seq)
	}
	if err := walkToCheckpoint(b, e, log); err != nil {
		return err
	}
	if p != nil {
		p.mu.Lock()
		if p.held == nil {
			p.held = map[string]bool{}
		}
		p.held[key] = true
		p.mu.Unlock()
	}
	return nil
}

func walkToCheckpoint(b Bundle, e Entry, log LogReader) error {
	prev := Genesis
	if e.Seq > 1 {
		before, err := log.Assertions(e.Seq-2, 1)
		if err != nil {
			return err
		}
		if len(before) != 1 || before[0].Seq != e.Seq-1 {
			return fmt.Errorf("authz: entry %d has no entry before it to chain from", e.Seq)
		}
		prev = before[0].Chain
	}
	covered := false
	failed, why, err := walk(log, e.Seq-1, prev, pinPage, func(x Entry, prev string) (bool, string) {
		if x.Seq == e.Seq && (x.Digest != e.Digest || x.Chain != e.Chain) {
			return false, "it changed while its chain was read"
		}
		if x.PredicateType != PredicateCheckpoint {
			return false, ""
		}
		st, by, err := b.verifyAt(x)
		if err != nil {
			return false, "its checkpoint does not verify: " + err.Error()
		}
		if !checkpointNames(st, x.Seq, prev) {
			return false, "its checkpoint does not name the head before it"
		}
		// One a retired key signed is itself vouched for only by a later one.
		covered = !b.retired(by)
		return covered, ""
	})
	switch {
	case err != nil:
		return err
	case why != "":
		return fmt.Errorf("authz: entry %d was signed by a retired key, and the chain from it breaks at entry %d: %s",
			e.Seq, failed, why)
	case !covered:
		return fmt.Errorf("authz: entry %d was signed by a retired key, and no checkpoint by a key still "+
			"deciding covers it yet", e.Seq)
	}
	return nil
}

// retired reports whether the bundle has retired the key id names, or does not name it at all.
func (b Bundle) retired(id string) bool {
	for _, k := range b.Keys {
		if k.KeyID == id {
			return k.NotAfter != ""
		}
	}
	return true
}
