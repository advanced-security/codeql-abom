package graph

import (
	"slices"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// SupplyChain is how each dependency in the graph comes to be part of it.
//
// Runtime means something under review executes the dependency; build-time means only an upstream
// project's own CI does.
type SupplyChain struct {
	// byKey holds runtime for every dependency the graph names. Absence is not build-time; see Of.
	byKey map[string]bool
}

// Of reports how a dependency is classified.
//
// known is false when nothing in the graph names the key; that is not the same as build-time.
func (c *SupplyChain) Of(nodeKey string) (runtime, known bool) {
	runtime, known = c.byKey[nodeKey]
	return runtime, known
}

// Runtime counts the dependencies something under review executes.
func (c *SupplyChain) Runtime() int {
	n := 0
	for _, runtime := range c.byKey {
		if runtime {
			n++
		}
	}
	return n
}

// Len counts every dependency the graph names.
func (c *SupplyChain) Len() int { return len(c.byKey) }

// ClassifyDependencies decides, for every dependency in the graph, whether anything under review
// executes it.
//
// The test is transitive reachability from seed repositories, not whether a container is
// referenced. Reachability stays in Go because the equivalent recursive SQL is too slow here.
func (b *Builder) ClassifyDependencies() (*SupplyChain, error) {
	// A container is a workflow or a composite action's `runs:` block; it is what a `uses:` can
	// name, and what the callee's own edges hang from once that repository is analyzed. The
	// repository comes from the edge rather than the node because a node upsert never revises
	// repository_row_id, so a container first seen as somebody else's dependency has none.
	calls, err := b.Store.DependencyCalls()
	if err != nil {
		return nil, err
	}
	chain := newChain()
	chain.add(calls)
	return &SupplyChain{byKey: chain.byKey}, nil
}

// call is one dependency a container calls.
type call struct {
	target int64
	key    string
}

// chain walks calls outward from every container a seed repository holds, and can be added to.
type chain struct {
	calledBy map[int64][]call
	reached  map[int64]bool
	byKey    map[string]bool
}

func newChain() *chain {
	return &chain{calledBy: map[int64][]call{}, reached: map[int64]bool{}, byKey: map[string]bool{}}
}

// add records calls and reaches what they newly make reachable.
func (c *chain) add(calls []store.DependencyCall) {
	var seeded []int64
	for _, dc := range calls {
		next := call{target: dc.Target, key: dc.Key}
		if !slices.Contains(c.calledBy[dc.Container], next) {
			c.calledBy[dc.Container] = append(c.calledBy[dc.Container], next)
		}
		if _, known := c.byKey[dc.Key]; !known {
			c.byKey[dc.Key] = false
		}
		if dc.Origin == store.OriginSeed {
			seeded = append(seeded, dc.Container)
		}
	}
	// A container reached before this call was added reaches it now.
	for _, dc := range calls {
		if c.reached[dc.Container] {
			seeded = append(seeded, dc.Container)
		}
	}
	c.reach(seeded...)
}

// reach marks containers reached, and everything they call, and records each call's key as run.
func (c *chain) reach(containers ...int64) {
	queue := make([]int64, 0, len(containers))
	for _, id := range containers {
		c.reached[id] = true
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		container := queue[0]
		queue = queue[1:]
		for _, callee := range c.calledBy[container] {
			c.byKey[callee.key] = true
			if c.reached[callee.target] {
				continue
			}
			c.reached[callee.target] = true
			queue = append(queue, callee.target)
		}
	}
}
