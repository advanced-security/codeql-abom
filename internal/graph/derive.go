package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// ErrNoMark refuses incremental derivation: stored reach does not say what it was derived from.
var ErrNoMark = errors.New("stored reach carries no mark of what it was derived from")

// Derivation is what one derivation of reach did, in the units its cost scales with.
type Derivation struct {
	Incremental bool
	// Changed counts nodes where what a walk reads differs from what the stored reach read.
	Changed int
	// Walked counts walks: one per node whose reach was derived and one per node whose exposure was.
	Walked int
	// Rows counts rows deleted, inserted or updated in reach, exposure and edge facts.
	Rows int
}

// ReachMarkVersion names the walk a mark was written by. Bump it with any change to the walk, its
// inputs or its writes.
const ReachMarkVersion = "reach-inputs/3"

// buildRevision makes a new build rebuild once rather than trust a mark that other code wrote.
var buildRevision = sync.OnceValue(func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var revision, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if modified == "true" {
		revision += "+modified"
	}
	return revision
})

func (b *Builder) markVersion() string {
	return fmt.Sprintf("%s depth=%d build=%s", ReachMarkVersion, b.MaxDepth, buildRevision())
}

// Rebuild is the oracle: every aggregate wholesale, then the mark the next Derive starts from.
func (b *Builder) Rebuild() (d Derivation, err error) {
	st := b.Laps
	// Classifying first: it only ever fills edges that have none, so it costs nothing once the
	// graph and the classification agree, and the aggregates below can read it.
	if _, err := b.Store.ClassifyEdgeBoundaries(); err != nil {
		return d, err
	}
	st.Lap("classify")
	// Recording the tags the queue resolved lets a commit-pinned reference be named as the version
	// GitHub can match an advisory against.
	if _, err := b.Store.BackfillRefResolutions(); err != nil {
		return d, err
	}
	st.Lap("references")
	if _, err := b.Store.DeriveContainment(); err != nil {
		return d, err
	}
	st.Lap("containment")
	// One graph for both walks and the mark, so what is recorded as read is what was walked.
	m, err := b.load()
	if err != nil {
		return d, err
	}
	st.Lap("load")
	targets, err := b.affectedNodes()
	if err != nil {
		return d, err
	}
	st.Lap("advisories")
	now := m.reachInputs(targets)
	p := plan{now: now, mark: now, advisories: advisoriesByNode(targets), reach: m.referenceable}
	p.exposed = slices.Collect(maps.Keys(p.advisories))
	return b.derive(m, p, true, st)
}

// Derive rewrites reach, exposure and the advisory fact only where what the walk reads changed.
// Diffing the walk's inputs rather than listing their writers leaves no writer to forget.
func (b *Builder) Derive() (d Derivation, err error) {
	st := b.Laps
	mark, ok, err := b.Store.ReadReachMark()
	if err != nil {
		return Derivation{Incremental: true}, err
	}
	if !ok || mark.Version != b.markVersion() {
		return Derivation{Incremental: true}, ErrNoMark
	}
	// A repository analyzed since the mark holds its files from the cycle that read them.
	if _, err := b.Store.DeriveContainment(); err != nil {
		return Derivation{Incremental: true}, err
	}
	st.Lap("containment")
	m, err := b.walkable()
	if err != nil {
		return Derivation{Incremental: true}, err
	}
	st.Lap("load")
	targets, err := b.affectedNodes()
	if err != nil {
		return Derivation{Incremental: true}, err
	}
	st.Lap("advisories")
	p := plan{now: m.reachInputs(targets), advisories: advisoriesByNode(targets)}
	p.mark = changedInputs(mark.Inputs, p.now)
	var moved []int64
	for node := range p.mark {
		if mark.Inputs[node].Walk != p.now[node].Walk {
			moved = append(moved, node)
		}
	}
	// Reach whose walk may stand at a change; exposure there too where an advisory covers the node,
	// and wherever the advisories covering a node changed.
	exposed := map[int64]bool{}
	for node := range m.walksThrough(moved) {
		if mark.Inputs[node].Advisories != "" || p.now[node].Advisories != "" {
			exposed[node] = true
		}
		if mark.Inputs[node].Walk != "" || p.now[node].Walk != "" {
			p.reach = append(p.reach, node)
		}
	}
	for node := range p.mark {
		if mark.Inputs[node].Advisories != p.now[node].Advisories {
			exposed[node] = true
		}
	}
	p.exposed = slices.Collect(maps.Keys(exposed))
	st.Lap("inputs")
	d, err = b.derive(m, p, false, st)
	d.Incremental, d.Changed = true, len(p.mark)
	return d, err
}

// plan is what one derivation rewrites from what the walk reads now: reach at each node of reach, and
// exposure at each node of exposed to each advisory covering it. mark is the inputs it records.
type plan struct {
	now, mark      map[int64]store.ReachInput
	reach, exposed []int64
	advisories     map[int64][]string
}

// derive walks p, then writes it in one transaction with the edge facts and the mark: whole replaces
// every stored row, where otherwise only what p names is read and rewritten. Walking first holds the
// store's one connection only for the writes.
func (b *Builder) derive(m *model, p plan, whole bool, st *telemetry.Laps) (Derivation, error) {
	var d Derivation
	reach := make(map[int64]*store.ReachWrite, len(p.reach))
	for _, node := range p.reach {
		reach[node] = nil
		// Nothing references a node with no walk input, so its walk would find nobody.
		if p.now[node].Walk != "" {
			r := storedReach(m.reachOf(node, b.MaxDepth))
			reach[node] = &r
			d.Walked++
		}
	}
	exposure := make(map[int64]map[string][]store.ExposureRoute, len(p.exposed))
	for _, node := range p.exposed {
		exposure[node] = nil
		if p.now[node].Walk == "" || len(p.advisories[node]) == 0 {
			continue
		}
		routes := storedExposure(m.exposureOf(node, b.MaxDepth))
		d.Walked++
		exposure[node] = make(map[string][]store.ExposureRoute, len(p.advisories[node]))
		for _, ghsa := range p.advisories[node] {
			exposure[node][ghsa] = routes
		}
	}
	st.Lap("walk")

	tx, err := b.Store.BeginDerivation()
	if err != nil {
		return d, err
	}
	defer func() { _ = tx.Rollback() }()
	n, err := tx.ReplaceReach(reach, whole)
	if err != nil {
		return d, err
	}
	d.Rows += n
	st.Lap("reach")
	if n, err = tx.ReplaceExposure(exposure, whole); err != nil {
		return d, err
	}
	d.Rows += n
	st.Lap("exposure")
	// After exposure, because the advisory fact reads the routes it stored. Every edge: one ingested
	// at a commit nothing walks still gets the fact the rebuild gives it.
	if n, err = tx.DeriveEdgeFacts(whole); err != nil {
		return d, err
	}
	d.Rows += n
	st.Lap("facts")
	if whole || len(p.mark) > 0 {
		if err := tx.MarkReach(b.markVersion(), p.mark, whole); err != nil {
			return d, err
		}
	}
	err = tx.Commit()
	st.Lap("mark")
	return d, err
}

// reachInputs is what a derivation reads at each node: its walk digest and covering advisories.
func (m *model) reachInputs(targets []affected) map[int64]store.ReachInput {
	out := make(map[int64]store.ReachInput, len(m.referenceable))
	for _, node := range m.referenceable {
		out[node] = store.ReachInput{Walk: m.walkDigest(node)}
	}
	for node, ghsas := range advisoriesByNode(targets) {
		in := out[node]
		in.Advisories = strings.Join(ghsas, ",")
		out[node] = in
	}
	return out
}

// walkDigest is everything a walk or its visitors read standing at node; a new read belongs here.
func (m *model) walkDigest(node int64) string {
	h := sha256.New()
	key := m.keyOf[node]
	fmt.Fprintf(h, "%q %t %d\n", key, m.isExternal[node], len(m.reverse[node]))
	for _, in := range m.reverse[node] {
		fmt.Fprintf(h, "e %d %d %q %q %q\n", in.row, in.src, in.ref, in.commits,
			m.resolved[key+"\x00"+in.ref])
		for _, l := range m.locks[in.row] {
			fmt.Fprintf(h, "l %q %d %t\n", l.commit, l.consumer, l.own)
		}
		repo, hasRepo := m.repoOf[in.src]
		fmt.Fprintf(h, "s %q %q %t %d %t %t\n", m.kindOf[in.src], m.jobOf[in.src], hasRepo, repo,
			m.seedRepo[repo], m.startsAt(repo, in.commits))
		if c, ok := m.container[in.src]; ok {
			fmt.Fprintf(h, "c %d %q %q %t\n", c, m.keyOf[c], m.kindOf[c], m.isExternal[c])
		} else {
			fmt.Fprintln(h, "c -")
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// walksThrough lists every node whose walk may stand at one of moved: each, and what it depends on.
// The graph as it is now suffices: a route only the old graph had ends at a node that moved itself.
func (m *model) walksThrough(moved []int64) map[int64]bool {
	dependsOn := map[int64][]int64{}
	for target, ins := range m.reverse {
		for _, in := range ins {
			if c, ok := m.container[in.src]; ok {
				dependsOn[c] = append(dependsOn[c], target)
			}
		}
	}
	out := map[int64]bool{}
	queue := slices.Clone(moved)
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		if out[node] {
			continue
		}
		out[node] = true
		queue = append(queue, dependsOn[node]...)
	}
	return out
}

// changedInputs lists nodes whose inputs differ, with the new input; zero means it has none now.
func changedInputs(was, now map[int64]store.ReachInput) map[int64]store.ReachInput {
	out := map[int64]store.ReachInput{}
	for node, in := range now {
		if was[node] != in {
			out[node] = in
		}
	}
	for node := range was {
		if _, ok := now[node]; !ok {
			out[node] = store.ReachInput{}
		}
	}
	return out
}

// advisoriesByNode lists, sorted, the live advisories covering each node.
func advisoriesByNode(targets []affected) map[int64][]string {
	out := map[int64][]string{}
	for _, t := range targets {
		if !slices.Contains(out[t.nodeID], t.ghsaID) {
			out[t.nodeID] = append(out[t.nodeID], t.ghsaID)
		}
	}
	for node := range out {
		slices.Sort(out[node])
	}
	return out
}
