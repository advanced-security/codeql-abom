package simgithub

import (
	"slices"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// drawn is the graph ABOM draws for every repository of an organization exactly as the world holds it.
func drawn(t *testing.T, sim *Server, org string) store.Graph {
	t.Helper()
	var g store.Graph
	for _, r := range sim.World.Repositories(org) {
		uses, _, err := expected(r, sim.Now(), "")
		if err != nil {
			t.Fatal(err)
		}
		contained := map[string]bool{}
		for u, tally := range uses {
			if !contained[u.From] {
				contained[u.From] = true
				g.Edges = append(g.Edges, store.GraphEdge{Source: "repo:" + r.FullName(), Target: u.From,
					Kind: "repo-contains", Count: 1})
			}
			// Split by version where one is named, as ABOM's drawing may.
			target := u.To
			if len(tally.Refs) == 1 {
				target += "@" + tally.Refs[0]
			}
			g.Edges = append(g.Edges, store.GraphEdge{Source: u.From, Target: target, Kind: "step-uses-action",
				Count: tally.Count, Refs: tally.Refs})
		}
	}
	return g
}

// The oracle names every edge drawn otherwise than the world holds it, and nothing else: one missing,
// one counted wrong, one at another version, one the world never wrote.
func TestTheOracleNamesEveryEdgeDrawnOtherwise(t *testing.T) {
	sim, _, _ := simulated(t, 60)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	var uses []int
	for i, e := range g.Edges {
		if e.Kind != "repo-contains" {
			uses = append(uses, i)
		}
	}
	var versioned int
	for _, i := range uses[3:] {
		if len(g.Edges[i].Refs) == 1 {
			versioned = i
			break
		}
	}
	if versioned == 0 {
		t.Fatal("no drawn relationship names a version")
	}
	dropped, recounted := g.Edges[uses[0]], g.Edges[uses[1]].Target
	g.Edges[uses[1]].Count += 2
	g.Edges[versioned].Refs = []string{"v999"}
	moved := g.Edges[versioned].Target
	invented := store.GraphEdge{Source: g.Edges[uses[1]].Source, Target: "sim--nobody/nothing@v1",
		Kind: "step-uses-action", Count: 1, Refs: []string{"v1"}}
	g.Edges = append(slices.Delete(g.Edges, uses[0], uses[0]+1), invented)
	report := Compare(sim.World, g, sim.Now(), nil)
	if report.Compared == 0 {
		t.Fatal("the oracle compared no repository")
	}
	var got []string
	for _, d := range report.Discrepancies {
		got = append(got, d.String())
	}
	for _, want := range []string{baseOf(dropped.Target), baseOf(recounted), baseOf(moved), "sim--nobody/nothing"} {
		if !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, want+":") }) {
			t.Errorf("the oracle did not name %s among %v", want, got)
		}
	}
	if len(report.Discrepancies) != 4 {
		t.Errorf("%d discrepancies for four changes: %v", len(report.Discrepancies), got)
	}
}

// A repository ABOM may read and drew nothing for is named, so a crawl that skipped part of the
// world reads as incomplete rather than as matching.
func TestTheOracleNamesWhatABOMNeverRead(t *testing.T) {
	sim, _, _ := simulated(t, 60)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	var skipped *synthetic.Repo
	for _, r := range sim.World.Repositories(org) {
		if uses, _, _ := expected(r, sim.Now(), ""); len(uses) > 0 && !r.Empty && !r.Archived &&
			(r.Visibility == "public" || r.CodeSecurity) {
			skipped = r
			break
		}
	}
	g.Edges = slices.DeleteFunc(g.Edges, func(e store.GraphEdge) bool {
		return e.Source == "repo:"+skipped.FullName() || strings.HasPrefix(e.Source, skipped.FullName()+"/") ||
			e.Source == skipped.FullName()
	})
	report := Compare(sim.World, g, sim.Now(), nil)
	if !slices.Contains(report.Unread, skipped.FullName()) || len(report.Discrepancies) != 0 {
		t.Errorf("unread %v, discrepancies %v; want %s unread and nothing else", report.Unread,
			report.Discrepancies, skipped.FullName())
	}
}

// A self reference is the repository's own, as a local one is, and a reference GitHub rejects is
// counted apart rather than judged: whatever ABOM draws for one is a question about ABOM, not about
// whether the crawl read the world.
func TestTheOracleKeysWhatABOMKeysAndJudgesOnlyWhatGitHubAccepts(t *testing.T) {
	const repo = "sim--enterprise/app"
	for target, want := range map[string][2]string{
		"./.github/actions/build":  {repo + "/.github/actions/build", ""},
		"./":                       {repo, ""},
		"$/actions/foo":            {repo + "/actions/foo", ""},
		"$/":                       {repo, ""},
		"$/actions/foo@v1":         {},
		"sim--actions/checkout@V4": {"sim--actions/checkout", "V4"},
		"sim--enterprise/ci-workflows/.github/workflows/shared-1.yml@main": {
			"sim--enterprise/ci-workflows/.github/workflows/shared-1.yml", "main"},
		"docker://alpine:3":       {"docker://alpine:3", ""},
		".github/actions/action1": {},
		"sim--foo/bar":            {},
		"${{ format('{0}/x@v1', github.repository_owner) }}": {},
	} {
		key, ref, ok := keyOf(repo, target)
		if ok != (want[0] != "") || key != want[0] || ref != want[1] {
			t.Errorf("keyOf(%q) = %q, %q, %v; want %q", target, key, ref, ok, want)
		}
	}
}

// A Git ref is case-sensitive, and the simulator resolves one only as written: a graph naming `@V1`
// where the world writes `@v1` names a reference that does not resolve, so it is drawn otherwise.
func TestTheOracleComparesAReferenceAsWritten(t *testing.T) {
	sim, _, _ := simulated(t, 60)
	g := drawn(t, sim, sim.World.Orgs()[0])
	i := slices.IndexFunc(g.Edges, func(e store.GraphEdge) bool {
		return len(e.Refs) == 1 && strings.ToUpper(e.Refs[0]) != e.Refs[0]
	})
	if i < 0 {
		t.Fatal("no drawn relationship names a version with a letter in it")
	}
	g.Edges[i].Refs = []string{strings.ToUpper(g.Edges[i].Refs[0])}
	report := Compare(sim.World, g, sim.Now(), nil)
	if len(report.Discrepancies) != 1 || report.Discrepancies[0].Use.To != baseOf(g.Edges[i].Target) {
		t.Errorf("%s drawn at %v: discrepancies %v; want that one", g.Edges[i].Target, g.Edges[i].Refs, report.Discrepancies)
	}
}

// What ABOM draws for a reference the oracle does not judge is no discrepancy, and is counted.
func TestAReferenceGitHubRejectsIsCountedNotJudged(t *testing.T) {
	sim, _, _ := simulated(t, 200)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	var with *synthetic.Repo
	var raw, from string
	for _, r := range sim.World.Repositories(org) {
		h, err := r.History()
		if err != nil || len(h) == 0 {
			continue
		}
		for _, u := range h[synthetic.Head(r.Times(), sim.Now())].Uses {
			if _, _, ok := keyOf(strings.ToLower(r.FullName()), u.Target); !ok {
				with, raw, from = r, u.Target, fromKey(strings.ToLower(r.FullName()), u.Path)
			}
		}
		if with != nil {
			break
		}
	}
	if with == nil {
		t.Fatal("no repository in the world writes a reference GitHub rejects")
	}
	g.Edges = append(g.Edges, store.GraphEdge{Source: "repo:" + with.FullName(), Target: from, Kind: "repo-contains", Count: 1},
		store.GraphEdge{Source: from, Target: raw, Kind: "step-uses-action", Count: 1})
	report := Compare(sim.World, g, sim.Now(), nil)
	if len(report.Discrepancies) != 0 || report.Unjudged == 0 {
		t.Errorf("%s's %q: %d unjudged, discrepancies %v", with.FullName(), raw, report.Unjudged, report.Discrepancies)
	}
}

// An archived repository runs no workflow, and ABOM lists none: one it did not read is no gap.
func TestAnArchivedRepositoryIsNotOneABOMShouldHaveRead(t *testing.T) {
	sim, _, _ := simulated(t, 200)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	var archived []string
	for _, r := range sim.World.Repositories(org) {
		if r.Archived {
			archived = append(archived, r.FullName())
			g.Edges = slices.DeleteFunc(g.Edges, func(e store.GraphEdge) bool {
				return e.Source == "repo:"+r.FullName() || strings.HasPrefix(e.Source, r.FullName()+"/")
			})
		}
	}
	if len(archived) == 0 {
		t.Fatal("the world archives no repository")
	}
	if report := Compare(sim.World, g, sim.Now(), nil); len(report.Unread) != 0 {
		t.Errorf("archived repositories reported unread: %v", report.Unread)
	}
}

// Once commits land during a run, ABOM's graph stands at the commit it analyzed and the world's head
// has moved on: the oracle compares each repository at the commit ABOM analyzed it at, whatever case
// either names it in, and names one the world never held, an empty repository's included.
func TestTheOracleComparesEachRepositoryAtTheCommitABOMAnalyzed(t *testing.T) {
	sim, _, _ := simulated(t, 60, "sim--Mixed-Case")
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	later := sim.Now().AddDate(0, 6, 0)
	if moved := Compare(sim.World, g, later, nil); len(moved.Discrepancies) == 0 {
		t.Fatal("no repository's uses change in six months, so nothing here tells one commit from another")
	}
	analyzed := map[string]string{}
	var named, empty string
	for _, r := range sim.World.Repositories(org) {
		if r.Empty {
			empty = r.FullName()
		}
		h := sim.cache.get(r)
		if head := synthetic.Head(h.times, sim.Now()); head >= 0 {
			analyzed[strings.ToUpper(r.FullName())] = strings.ToUpper(h.ids[head])
			if uses, _, _ := expected(r, sim.Now(), ""); named == "" && len(uses) > 0 {
				named = r.FullName()
			}
		}
	}
	if report := Compare(sim.World, g, later, analyzed); report.Compared == 0 || len(report.Discrepancies) != 0 {
		t.Errorf("a graph drawn at the commits analyzed, compared there: %d compared, %v", report.Compared, report.Discrepancies)
	}
	if empty == "" {
		t.Fatal("the world holds no empty repository")
	}
	analyzed[strings.ToUpper(named)], analyzed[empty] = strings.Repeat("0", 40), strings.Repeat("1", 40)
	report := Compare(sim.World, g, later, analyzed)
	var neverHeld []string
	for _, d := range report.Discrepancies {
		if strings.Contains(d.String(), "never held") {
			neverHeld = append(neverHeld, d.Repository)
		}
	}
	slices.Sort(neverHeld)
	if want := []string{empty, named}; len(report.Discrepancies) != 2 || !slices.Equal(neverHeld, slices.Sorted(slices.Values(want))) {
		t.Errorf("ABOM analyzed %s and %s at commits the world never held, and the oracle said %v", named, empty, report.Discrepancies)
	}
}

// A component ABOM draws only at the version its callers name, as a reusable workflow every caller
// names at `@main` is, is that component: the version is how ABOM's drawing split it, and compared as
// another component each of its edges would read as one missing and one invented.
func TestAComponentDrawnOnlyAtAVersionIsThatComponent(t *testing.T) {
	sim, _, _ := simulated(t, 60)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	moved := ""
	for i, e := range g.Edges {
		if e.Kind == "repo-contains" && strings.Contains(e.Target, "/.github/workflows/") && moved == "" {
			moved = e.Target
		}
		if moved != "" && (e.Target == moved || e.Source == moved) {
			if e.Target == moved {
				g.Edges[i].Target = moved + "@main"
			} else {
				g.Edges[i].Source = moved + "@main"
			}
		}
	}
	if moved == "" {
		t.Fatal("no repository's drawing holds a workflow")
	}

	report := Compare(sim.World, g, sim.Now(), nil)

	if len(report.Discrepancies) != 0 {
		t.Errorf("a workflow drawn only at @main was compared as another: %v", report.Discrepancies)
	}
}

// A component drawn plain and at a version as well, as an action its callers name at `@v1` is, is
// compared plain: the version's edges are its analysis at another reference, and the oracle judges a
// repository at the one commit ABOM analyzed it at.
func TestAVersionDrawnBesideItsComponentIsNotJudgedAsIt(t *testing.T) {
	sim, _, _ := simulated(t, 60)
	org := sim.World.Orgs()[0]
	g := drawn(t, sim, org)
	var extra []store.GraphEdge
	component := ""
	for _, e := range g.Edges {
		if e.Kind == "repo-contains" && component == "" {
			component = e.Target
			extra = append(extra, store.GraphEdge{Source: e.Source, Target: component + "@v1", Kind: "repo-contains", Count: 1})
		}
	}
	for _, e := range g.Edges {
		if e.Source == component {
			e.Source = component + "@v1"
			e.Count++
			extra = append(extra, e)
		}
	}
	g.Edges = append(g.Edges, extra...)

	report := Compare(sim.World, g, sim.Now(), nil)

	if len(report.Discrepancies) != 0 {
		t.Errorf("a version drawn beside its component was judged against the commit compared: %v", report.Discrepancies)
	}
}
