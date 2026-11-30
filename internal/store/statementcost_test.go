package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
)

// The single writer serves every settle, claim and derivation, a round trip apiece on PostgreSQL, so
// what one call writes costs a statement per listLimit rows and a few more, never one a row: written one
// a row, a cycle's work took the connection for minutes while every result waited for it.
func TestAWriteCostsAStatementPerThousandRowsAtMost(t *testing.T) {
	for _, c := range []struct {
		name string
		// prepare builds a store and returns it with the write whose statements are counted, which
		// returns how many rows it is and checks what it stored.
		prepare func(t *testing.T) (*Store, func() (rows int, check func()))
		most    func(rows int) int64
	}{
		{"a node's reach and exposure, written whole", writeWholeReach, func(rows int) int64 { return int64(rows/listLimit + 6) }},
		// Three reads, a retraction and a write each of reach, its versions and its rollup.
		{"a node's reach, three repositories changed", replaceChangedReach, func(rows int) int64 { return int64(rows/listLimit + 9) }},
		{"the reach of many nodes, each changed", replaceManyNodesReach, func(rows int) int64 { return int64(rows/listLimit + 9) }},
		{"a run's observations", recordObservations, func(rows int) int64 { return int64(rows / listLimit) }},
		{"findings of one rule, with its documentation", recordFindings, func(int) int64 { return 5 }},
		{"an organization enqueued", enqueueOrganization, func(rows int) int64 { return int64(2 * rows / listLimit) }},
		{"an evaluation's rules", recordEvaluationRules, func(rows int) int64 { return int64(rows/listLimit + 2) }},
		{"what holds what", deriveHoldings, func(rows int) int64 { return int64(rows/listLimit + 4) }},
		{"a repository's nodes and edges", writeRepositoryGraph, func(rows int) int64 { return int64(rows/listLimit + 12) }},
		{"a claim of many rows", claimMany, func(rows int) int64 { return int64(rows/listLimit + 2) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, write := c.prepare(t)
			sent := sentStatements(t, s)
			rows, check := write()
			most := c.most(rows)
			if s.db.postgres {
				// Each transaction takes the publication lock first.
				most += sent.transactions.Load()
			}
			if got := sent.Load(); got > most {
				t.Errorf("writing %d rows sent %d statements; want at most %d", rows, got, most)
			}
			check()
		})
	}
}

func writeWholeReach(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	const repos = 3000
	node, ids := reachedNode(t, s, repos)
	write := ReachWrite{Repositories: map[int64]ReachCounts{}, MaxDepth: 3, RefsInUse: 2,
		Versions: map[string]map[int64]int{"c1": {}, "c2": {}}}
	var routes []ExposureRoute
	for i, id := range ids {
		write.Repositories[id] = ReachCounts{Hops: 1 + i%3, Steps: 2 + i%5, Jobs: 1 + i%2, Workflows: 1}
		write.Versions["c1"][id] = 1 + i%3
		if i%2 == 0 {
			write.Versions["c2"][id] = 2
		}
		routes = append(routes, ExposureRoute{RepositoryID: id, Hops: 1 + i%3,
			Path: []string{fmt.Sprintf("octo-org/repository-%d", i), "octo-org/action"}})
	}
	// A repository named again within one statement's rows: the last naming stands, as one upsert
	// each would leave it.
	again := ExposureRoute{RepositoryID: ids[0], Hops: 9, Path: []string{"octo-org/elsewhere", "octo-org/action"}}
	routes = slices.Insert(routes, 2, again)
	reachRows, exposureRows := repos+1+repos+repos/2, repos+1

	return s, func() (int, func()) {
		n, m := 0, 0
		inDerivation(t, s, func(tx DerivationWriter) (err error) {
			if n, err = tx.ReplaceReach(map[int64]*ReachWrite{node: &write}, true); err != nil {
				return err
			}
			m, err = tx.ReplaceExposure(map[int64]map[string][]ExposureRoute{node: {"GHSA-aaaa-bbbb-cccc": routes}}, true)
			return err
		})
		return reachRows + exposureRows, func() {
			if n != reachRows || m != exposureRows {
				t.Errorf("wrote %d reach and %d exposure rows; want %d and %d", n, m, reachRows, exposureRows)
			}
			want := reachRowsOf(write)
			last := map[int64]ExposureRoute{}
			for _, r := range routes {
				last[r.RepositoryID] = r
			}
			for _, r := range last {
				path, _ := json.Marshal(r.Path)
				want = append(want, fmt.Sprintf("exposure %d %d %s", r.RepositoryID, r.Hops, path))
			}
			exposure, err := queryAll(s, "reading exposure back", func(r *sql.Rows) (string, error) {
				var row string
				return row, r.Scan(&row)
			}, `SELECT 'exposure ' || repository_row_id || ' ' || hops || ' ' || path
		      FROM abom_exposure WHERE node_row_id = ? AND ghsa_id = 'GHSA-aaaa-bbbb-cccc'`, node)
			if err != nil {
				t.Fatal(err)
			}
			sameRows(t, append(storedReachRows(t, s, node), exposure...), want)
		}
	}
}

// A dependency every repository uses gains one reaching repository at a time, and deleting and writing
// all its rows again whenever anything referencing it changed grew every derivation with the
// organization. Only what differs is written.
func replaceChangedReach(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	const repos = 3000
	node, ids := reachedNode(t, s, repos)
	before := ReachWrite{Repositories: map[int64]ReachCounts{}, MaxDepth: 3, RefsInUse: 2,
		Versions: map[string]map[int64]int{"c1": {}, "c2": {}}}
	for i, id := range ids[:repos-1] {
		before.Repositories[id] = ReachCounts{Hops: 1 + i%3, Steps: 2, Jobs: 1, Workflows: 1}
		before.Versions["c1"][id] = 1 + i%3
		if i%2 == 0 {
			before.Versions["c2"][id] = 2
		}
	}
	replace := func(r *ReachWrite) (n int) {
		t.Helper()
		inDerivation(t, s, func(tx DerivationWriter) (err error) {
			n, err = tx.ReplaceReach(map[int64]*ReachWrite{node: r}, false)
			return err
		})
		return n
	}
	replace(&before)
	sameRows(t, storedReachRows(t, s, node), reachRowsOf(before))

	after := ReachWrite{Repositories: maps.Clone(before.Repositories), MaxDepth: 3, RefsInUse: 2,
		Versions: map[string]map[int64]int{"c1": maps.Clone(before.Versions["c1"]), "c2": maps.Clone(before.Versions["c2"])}}
	added, moved, gone := ids[repos-1], ids[0], ids[1]
	after.Repositories[added] = ReachCounts{Hops: 1, Steps: 1, Jobs: 1, Workflows: 1}
	after.Versions["c1"][added] = 1
	after.Repositories[moved] = ReachCounts{Hops: 4, Steps: 2, Jobs: 1, Workflows: 1}
	after.Versions["c1"][moved] = 4
	delete(after.Repositories, gone)
	delete(after.Versions["c1"], gone)
	delete(after.Versions["c2"], gone)

	return s, func() (int, func()) {
		n := replace(&after)
		return n, func() {
			// Three repositories' rows, three versions' and the rollup: nothing of the 2,996 that stayed.
			if n != 7 {
				t.Errorf("replacing reach with one repository added, one moved and one gone changed %d rows; want 7", n)
			}
			sameRows(t, storedReachRows(t, s, node), reachRowsOf(after))
			if n := replace(nil); n != repos-1+len(after.Versions["c1"])+len(after.Versions["c2"])+1 {
				t.Errorf("replacing reach with none removed %d rows; want every row of the node's", n)
			}
			if left := storedReachRows(t, s, node); len(left) != 0 {
				t.Errorf("replacing reach with none left %d rows", len(left))
			}
		}
	}
}

// An incremental derivation rewrites the reach of every node a change touches, and a statement or
// three a node grew each cycle with how much changed.
func replaceManyNodesReach(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	const nodes = 300
	_, ids := reachedNode(t, s, 4)
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO abom_node (node_key, node_kind) SELECT 'octo-org/action-' || i, 'action' FROM n`, nodes-1); err != nil {
		t.Fatal(err)
	}
	all, err := queryAll(s, "reading nodes", scanID, `SELECT row_id FROM abom_node ORDER BY row_id`)
	if err != nil {
		t.Fatal(err)
	}
	reach := func(hops int) map[int64]*ReachWrite {
		out := map[int64]*ReachWrite{}
		for i, node := range all {
			w := ReachWrite{Repositories: map[int64]ReachCounts{ids[i%2]: {Hops: hops, Steps: 1, Jobs: 1, Workflows: 1}},
				Versions: map[string]map[int64]int{"c1": {ids[i%2]: hops}}, MaxDepth: hops}
			if i%3 == 0 {
				w.Repositories[ids[2]] = ReachCounts{Hops: hops, Steps: 1, Jobs: 1, Workflows: 1}
			}
			out[node] = &w
		}
		return out
	}
	inDerivation(t, s, func(tx DerivationWriter) error { _, err := tx.ReplaceReach(reach(1), false); return err })
	moved := reach(2)
	for i, node := range all {
		if i%3 == 0 {
			delete(moved[node].Repositories, ids[2])
		}
	}

	return s, func() (int, func()) {
		n := 0
		inDerivation(t, s, func(tx DerivationWriter) (err error) { n, err = tx.ReplaceReach(moved, false); return err })
		return n, func() {
			for _, node := range all[:3] {
				sameRows(t, storedReachRows(t, s, node), reachRowsOf(*moved[node]))
			}
		}
	}
}

// Every analysis records what its queries observed, about fifty facts a repository.
func recordObservations(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	run := testRun(t, s, "abom/step-reachability")
	// More than one statement can bind on SQLite, at eight values a row.
	const n = 5000
	obs := make([]Observation, 0, n)
	for i := range n {
		obs = append(obs, Observation{SubjectKind: "step", SubjectKey: fmt.Sprintf("octo/app/.github/workflows/ci.yml:%d", i),
			Name: "condition", Value: "github.ref == 'main'", StartLine: i + 1})
	}
	return s, func() (int, func()) {
		written, err := s.AddObservations(run, obs)
		if err != nil {
			t.Fatal(err)
		}
		return n, func() {
			if written != n {
				t.Errorf("recorded %d observations; want %d", written, n)
			}
			var stored int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM abom_observation WHERE query_run_id = ?`, run).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != n {
				t.Errorf("%d observations stored; want %d", stored, n)
			}
		}
	}
}

// A findings suite reports one rule many times in a repository, and its documentation, the same for
// every finding the rule made in the run, is written once.
func recordFindings(t *testing.T) (*Store, func() (int, func())) {
	s := subgraphFixture(t)
	run := sourcedRun(t, s, QueryRun{QueryID: "abom-findings.qls", QueryVersion: "lane-v1", Pack: upstreamFindings,
		Repository: "octo-org/app", DBCommit: "c-app"})
	app := repoID(t, s, "octo-org/app")
	doc := json.RawMessage(`{"id":"actions/unpinned-tag","shortDescription":{"text":"Unpinned tag"},"tags":["security"]}`)
	const n = 300
	findings := make([]Finding, 0, n)
	for i := range n {
		findings = append(findings, Finding{RuleID: "actions/unpinned-tag", QueryRunID: run, Provider: "CodeQL",
			RepositoryID: app, FilePath: ".github/workflows/ci.yml", StartLine: i + 1, RuleDocumentation: doc})
	}
	return s, func() (int, func()) {
		if _, err := s.AddFindings(findings); err != nil {
			t.Fatal(err)
		}
		return n, func() {
			var stored string
			if err := s.db.QueryRow(`SELECT documentation_json FROM abom_query_run_rule
			WHERE query_run_id = ? AND rule_id = 'actions/unpinned-tag'`, run).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal([]byte(stored), &got); err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(doc, &want)
			if !jsonEqual(got, want) {
				t.Errorf("the rule's documentation stored as %s; want %s", stored, doc)
			}
			var sightings, tags int
			if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM abom_finding_sighting WHERE query_run_id = ?),
			(SELECT COUNT(*) FROM abom_query_run_rule_tag WHERE query_run_id = ? AND tag = 'security')`,
				run, run).Scan(&sightings, &tags); err != nil {
				t.Fatal(err)
			}
			if sightings != n || tags != 1 {
				t.Errorf("recorded %d sightings and %d tags; want %d and 1", sightings, tags, n)
			}
		}
	}
}

// Seeding a listed organization enqueues all of it in one call, inside the write fence.
func enqueueOrganization(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	q := s.Frontier(FrontierOptions{})
	// More than one statement can bind on either backend, at fifteen values a row.
	const n = 5000
	items := make([]Item, 0, n)
	for i := range n {
		name := fmt.Sprintf("repository-%d", i)
		items = append(items, Item{NodeKey: "octo-org/" + name, Owner: "octo-org", Repo: name})
	}
	if _, err := q.Enqueue(items[:100]); err != nil {
		t.Fatal(err)
	}
	return s, func() (int, func()) {
		added, err := q.Enqueue(items)
		if err != nil {
			t.Fatal(err)
		}
		return n, func() {
			if added != n-100 {
				t.Errorf("enqueuing %d repositories, 100 of them already queued, added %d; want %d", n, added, n-100)
			}
			var queued int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM abom_frontier`).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			if queued != n {
				t.Errorf("%d rows queued; want %d", queued, n)
			}
		}
	}
}

// Every evaluation records the rules it ran, about forty for a findings suite.
func recordEvaluationRules(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	// More than one statement can bind on SQLite, at nine values a row.
	const n = 4000
	rules := make([]QueryRunRule, 0, n)
	for i := range n {
		rules = append(rules, QueryRunRule{RuleID: fmt.Sprintf("actions/rule-%d", i), QueryVersion: "1",
			Pack: upstreamFindings, PackVersion: "0.6.36", PackDigest: "d-up"})
	}
	return s, func() (int, func()) {
		run := sourcedRun(t, s, QueryRun{QueryID: "abom-findings.qls", QueryVersion: "lane-v1", Pack: upstreamFindings,
			Repository: "octo-org/app", DBCommit: "c-app", Rules: rules})
		return n, func() {
			var stored int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM abom_query_run_rule
			WHERE query_run_id = ? AND query_version = '1' AND pack_digest = 'd-up' AND source IS NOT NULL`, run).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != n {
				t.Errorf("%d of the evaluation's %d rules stored with their versions and source", stored, n)
			}
		}
	}
}

// Every cycle derives what holds what, whose reads are a handful whatever the corpus holds.
func deriveHoldings(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	w := NewWriter(s, 0)
	const repos = 600
	for i := range repos {
		name := fmt.Sprintf("app-%d", i)
		id, err := s.UpsertRepository("octo-org/"+name, OriginSeed)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []Node{
			{Key: "repo:octo-org/" + name, Kind: "repo", Owner: "octo-org", Repo: name, RepositoryID: id},
			{Key: "octo-org/" + name + "/.github/workflows/ci.yml", Kind: "workflow", RepositoryID: id},
			{Key: "job:octo-org/" + name + ":ci.yml:build", Kind: "job", RepositoryID: id},
		} {
			if err := w.AddNode(n); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return s, func() (int, func()) {
		changed, err := s.DeriveContainment()
		if err != nil {
			t.Fatal(err)
		}
		return changed, func() {
			if changed < 2*repos {
				t.Fatalf("derived %d holdings from %d repositories, too few to measure a cost by", changed, repos)
			}
			if again, err := s.DeriveContainment(); err != nil || again != 0 {
				t.Errorf("deriving again changed %d holdings (%v); want none", again, err)
			}
			if stored := storedContainment(t, s); len(stored) != changed {
				t.Errorf("stored %d holdings; derived %d", len(stored), changed)
			}
		}
	}
}

// Settling a repository writes its workflows, jobs and steps and every reference they make, which the
// writer read back, probed and wrote a statement or four apiece.
func writeRepositoryGraph(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	id, err := s.UpsertRepository("octo-org/app", OriginSeed)
	if err != nil {
		t.Fatal(err)
	}
	run := testRun(t, s, "abom/edges")
	const steps = 1500
	w := NewWriter(s, 10*steps)
	workflow := "octo-org/app/.github/workflows/ci.yml"
	add := adder(t, w)
	add(Node{Key: workflow, Kind: "workflow", RepositoryID: id, Path: ".github/workflows/ci.yml"})
	for i := range steps {
		step := fmt.Sprintf("%s:%d", workflow, i)
		action := fmt.Sprintf("vendor/action-%d", i%500)
		add(Node{Key: step, Kind: "step", RepositoryID: id, ContainerKey: workflow, StepIndex: i})
		add(Node{Key: action, Kind: "action", Owner: "vendor", Repo: fmt.Sprintf("action-%d", i%500), IsExternal: true})
		if err := w.AddEdge(Edge{Key: step + "->" + action, SrcKey: step, DstKey: action, Kind: EdgeKindStepUsesAction,
			RefRaw: action + "@v1", RefValue: "v1", RepositoryID: id, QueryRunID: run, StartLine: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	return s, func() (int, func()) {
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		return 1 + 2*steps + steps, func() {
			var nodes, edges, sightings, held int
			if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM abom_node_live), (SELECT COUNT(*) FROM abom_edge_live),
			(SELECT COUNT(*) FROM abom_edge_sighting WHERE query_run_id = ?),
			(SELECT COUNT(*) FROM abom_node_live s JOIN abom_node_live c ON c.row_id = s.container_node_row_id
			  WHERE s.node_kind = 'step' AND c.node_key = ?)`, run, workflow).Scan(&nodes, &edges, &sightings, &held); err != nil {
				t.Fatal(err)
			}
			if nodes != 1+steps+500 || edges != steps || sightings != steps || held != steps {
				t.Errorf("stored %d nodes, %d edges, %d sightings and %d steps in their workflow; want %d, %d, %d and %d",
					nodes, edges, sightings, held, 1+steps+500, steps, steps, steps)
			}
		}
	}
}

// A standing pool claims many rows at once, and marked each running in a statement of its own.
func claimMany(t *testing.T) (*Store, func() (int, func())) {
	s := newTestStore(t)
	q := s.Frontier(FrontierOptions{})
	const n = 1500
	items := make([]Item, 0, n)
	for i := range n {
		name := fmt.Sprintf("repository-%d", i)
		items = append(items, Item{NodeKey: "octo-org/" + name, Owner: "octo-org", Repo: name})
	}
	if _, err := q.Enqueue(items); err != nil {
		t.Fatal(err)
	}
	return s, func() (int, func()) {
		claimed, err := q.Claim(n)
		if err != nil {
			t.Fatal(err)
		}
		return n, func() {
			ids := map[string]bool{}
			for _, it := range claimed {
				ids[it.ClaimID] = true
			}
			var running, matched int
			if err := s.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT claim_id) FROM abom_frontier
			WHERE status = 'running'`).Scan(&running, &matched); err != nil {
				t.Fatal(err)
			}
			if len(claimed) != n || len(ids) != n || running != n || matched != n {
				t.Errorf("claimed %d rows with %d ids, and %d run under %d ids; want %d of each", len(claimed), len(ids),
					running, matched, n)
			}
		}
	}
}

// inDerivation runs write in a derivation, committing it.
func inDerivation(t *testing.T, s *Store, write func(DerivationWriter) error) {
	t.Helper()
	tx, err := s.BeginDerivation()
	if err != nil {
		t.Fatal(err)
	}
	if err := write(tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
