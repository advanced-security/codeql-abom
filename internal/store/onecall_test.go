package store

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// oneCall is a write that may name one row more than once, made in one call and in one call an item.
type oneCall struct {
	items int
	// prepare is what both stores hold before the items are written.
	prepare func(t *testing.T, s *Store)
	// write writes items [from, to) in one call and answers what it reported of each.
	write  func(t *testing.T, s *Store, from, to int) []string
	stored func(t *testing.T, s *Store) []string
	check  func(t *testing.T, got, reported []string)
}

// One call naming a row more than once stores what one call each would: PostgreSQL refuses a statement
// that names one row twice, and a batch keeping only the first or the last naming would let the order a
// crawl happens to list things in change what is stored.
func TestOneCallNamingARowTwiceStoresWhatOneCallEachWould(t *testing.T) {
	for name, c := range map[string]oneCall{
		"observations":        observationsTwice(),
		"queue rows":          queueRowsTwice(),
		"findings":            findingsTwice(),
		"nodes and edges":     graphTwice(),
		"repository roles":    rolesTwice(),
		"listed repositories": listedTwice(),
	} {
		t.Run(name, func(t *testing.T) {
			together, apart := newTestStore(t), newTestStore(t)
			for _, s := range []*Store{together, apart} {
				if c.prepare != nil {
					c.prepare(t, s)
				}
			}
			reported := c.write(t, together, 0, c.items)
			var reportedApart []string
			for i := range c.items {
				reportedApart = append(reportedApart, c.write(t, apart, i, i+1)...)
			}
			got, want := c.stored(t, together), c.stored(t, apart)
			if !slices.Equal(got, want) {
				t.Errorf("one call stored\n  %v\none call each stored\n  %v", got, want)
			}
			if !slices.Equal(reported, reportedApart) {
				t.Errorf("one call reported %v; one call each reported %v", reported, reportedApart)
			}
			c.check(t, got, reported)
		})
	}
}

// storedRows reads one text column of query.
func storedRows(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := queryAll(s, "reading back", func(r *sql.Rows) (string, error) {
		var row string
		return row, r.Scan(&row)
	}, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// runNamed is the run testRun recorded for queryID.
func runNamed(t *testing.T, s *Store, queryID string) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRow(`SELECT row_id FROM abom_query_run WHERE query_id = ?`, queryID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A fact stated twice keeps the last statement's line and number, in the row the first created, so a
// reader letting the newest row win still finds a later fact newer.
func observationsTwice() oneCall {
	step := "octo/app/.github/workflows/ci.yml:3"
	obs := []Observation{
		{SubjectKind: "step", SubjectKey: step, Name: "condition", Value: "always()", StartLine: 3},
		{SubjectKind: "step", SubjectKey: step, Name: "condition", Value: "github.ref == 'main'", StartLine: 3},
		{SubjectKind: "job", SubjectKey: "octo/app/.github/workflows/ci.yml#build", Name: "runs-on", Value: "ubuntu-latest"},
		{SubjectKind: "step", SubjectKey: step, Name: "condition", Value: "always()", StartLine: 4, Number: 2, HasNumber: true,
			FilePath: ".github/workflows/ci.yml"},
		{SubjectKind: "job", SubjectKey: "octo/app/.github/workflows/ci.yml#build", Name: "runs-on", Value: "ubuntu-latest",
			FilePath: ".github/workflows/ci.yml"},
	}
	return oneCall{
		items:   len(obs),
		prepare: func(t *testing.T, s *Store) { testRun(t, s, "abom/step-reachability") },
		write: func(t *testing.T, s *Store, from, to int) []string {
			if _, err := s.AddObservations(runNamed(t, s, "abom/step-reachability"), obs[from:to]); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		stored: func(t *testing.T, s *Store) []string {
			return storedRows(t, s, `SELECT subject_kind || ' ' || subject_key || ' ' || name || '=' || value ||
				' number=' || COALESCE(CAST(value_num AS TEXT), '') || ' line=' || COALESCE(CAST(start_line AS TEXT), '') ||
				' path=' || COALESCE(file_path, '') FROM abom_observation ORDER BY row_id`)
		},
		check: func(t *testing.T, got, _ []string) {
			if len(got) != 3 {
				t.Errorf("stored %d facts; want 3", len(got))
			}
		},
	}
}

// A dependency named twice keeps the shallowest depth, the first provenance it was given, and runtime
// over build time.
func queueRowsTwice() oneCall {
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	known := Item{NodeKey: "octo-org/known", Owner: "octo-org", Repo: "known", Depth: 4,
		DiscoveredFrom: "octo-org/first", SupplyChain: SupplyChainBuild}
	batch := []Item{
		{NodeKey: "octo-org/tool", Owner: "octo-org", Repo: "tool", Depth: 3, SupplyChain: SupplyChainBuild},
		{NodeKey: "octo-org/tool", Owner: "octo-org", Repo: "tool", Depth: 1, DiscoveredFrom: "octo-org/app"},
		{NodeKey: "octo-org/tool", Owner: "octo-org", Repo: "tool", Depth: 2, DiscoveredFrom: "octo-org/other", SupplyChain: SupplyChainBuild},
		{NodeKey: "octo-org/known", Owner: "octo-org", Repo: "known", Depth: 3, DiscoveredFrom: "octo-org/second"},
		{NodeKey: "octo-org/known", Owner: "octo-org", Repo: "known", Depth: 2, SupplyChain: SupplyChainBuild},
		{NodeKey: "docker://alpine", Depth: 1},
		{NodeKey: "docker://alpine", Depth: 2},
		{NodeKey: "octo-org/lib", Owner: "octo-org", Repo: "lib", Ref: "v1", Depth: 2, SupplyChain: SupplyChainBuild},
		{NodeKey: "octo-org/lib", Owner: "octo-org", Repo: "lib", Depth: 2, SupplyChain: SupplyChainBuild},
		{NodeKey: "octo-org/lib", Owner: "octo-org", Repo: "lib", Ref: "v1", Depth: 1, DiscoveredFrom: "octo-org/app", SupplyChain: SupplyChainBuild},
		{NodeKey: "octo-org/deep", Owner: "octo-org", Repo: "deep", Depth: 6},
	}
	queue := func(s *Store) Frontier {
		return s.Frontier(FrontierOptions{MaxDepth: 5, Now: func() time.Time { return at }})
	}
	added := 0
	return oneCall{
		items: len(batch),
		prepare: func(t *testing.T, s *Store) {
			if _, err := queue(s).Enqueue([]Item{known}); err != nil {
				t.Fatal(err)
			}
		},
		write: func(t *testing.T, s *Store, from, to int) []string {
			n, err := queue(s).Enqueue(batch[from:to])
			if err != nil {
				t.Fatal(err)
			}
			added += n
			return nil
		},
		stored: func(t *testing.T, s *Store) []string {
			return storedRows(t, s, `SELECT node_key || '@' || ref || ' owner=' || COALESCE(owner, '') ||
				' depth=' || depth || ' status=' || status || ' from=' || COALESCE(discovered_from, '') ||
				' chain=' || supply_chain || ' reason=' || COALESCE(reason, '') || ' completed=' ||
				COALESCE(completed_at, '') || ' enqueued=' || enqueued_at || ' since=' || COALESCE(pending_since, '') ||
				' via=' || COALESCE(pending_via, '') || ' cost=' || cost_estimate
			  FROM abom_frontier ORDER BY node_key, ref`)
		},
		check: func(t *testing.T, got, _ []string) {
			if added != 8 {
				t.Errorf("added %d in one call and one at a time; want 4 both ways", added)
			}
			for _, row := range []string{
				"octo-org/tool@ owner=octo-org depth=1 status=pending from=octo-org/app chain=runtime",
				"octo-org/known@ owner=octo-org depth=2 status=pending from=octo-org/first chain=runtime",
				"octo-org/lib@v1 owner=octo-org depth=1 status=pending from=octo-org/app chain=build_time",
			} {
				if !slices.ContainsFunc(got, func(r string) bool { return strings.HasPrefix(r, row) }) {
					t.Errorf("no queued row begins %q in\n  %v", row, got)
				}
			}
		},
	}
}

// A finding reported twice is one row naming the latest provenance and keeping a hash once known, sighted
// by each run with its latest evidence, under the latest documentation of its rule.
func findingsTwice() oneCall {
	findings := func(t *testing.T, s *Store) []Finding {
		app := repoID(t, s, "octo/app")
		first, second := runNamed(t, s, "abom/first"), runNamed(t, s, "abom/second")
		doc := func(tag string) json.RawMessage { return json.RawMessage(`{"tags":["` + tag + `"]}`) }
		at := func(line int, run int64, hash, evidence string, documentation json.RawMessage) Finding {
			f := Finding{Provider: "CodeQL", QueryRunID: run, RuleID: "actions/unpinned-tag", RepositoryID: app,
				FilePath: ".github/workflows/ci.yml", StartLine: line, ResultHash: hash, RuleDocumentation: documentation}
			if evidence != "" {
				f.Evidence = json.RawMessage(evidence)
			}
			return f
		}
		return []Finding{
			at(3, first, "", `{"a":1}`, doc("old")),
			at(3, second, "h3", "", doc("security")),
			at(7, first, "h7", `{"b":2}`, nil),
			at(3, first, "", `{"a":3}`, nil),
			at(9, first, "", "", doc("new")),
			// No file: NULL is distinct in the key, so these are two findings.
			{Provider: "CodeQL", QueryRunID: first, RuleID: "actions/unpinned-tag", RepositoryID: app, StartLine: 9},
			{Provider: "CodeQL", QueryRunID: first, RuleID: "actions/unpinned-tag", RepositoryID: app, StartLine: 9},
		}
	}
	return oneCall{
		items: 7,
		prepare: func(t *testing.T, s *Store) {
			if _, err := s.UpsertRepository("octo/app", OriginSeed); err != nil {
				t.Fatal(err)
			}
			testRun(t, s, "abom/first")
			testRun(t, s, "abom/second")
		},
		write: func(t *testing.T, s *Store, from, to int) []string {
			if _, err := s.AddFindings(findings(t, s)[from:to]); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		stored: func(t *testing.T, s *Store) []string {
			return storedRows(t, s, `
				SELECT 'finding ' || f.start_line || ' ' || COALESCE(f.file_path, '-') || ' run=' || q.query_id ||
				       ' hash=' || COALESCE(f.result_hash, '') FROM abom_finding f
				  JOIN abom_query_run q ON q.row_id = f.query_run_id
				UNION ALL
				SELECT 'sighting ' || f.start_line || ' ' || q.query_id || ' ' || COALESCE(sg.evidence_json, '')
				  FROM abom_finding_sighting sg JOIN abom_finding f ON f.row_id = sg.finding_row_id
				  JOIN abom_query_run q ON q.row_id = sg.query_run_id
				UNION ALL
				SELECT 'tag ' || q.query_id || ' ' || t.tag FROM abom_query_run_rule_tag t
				  JOIN abom_query_run q ON q.row_id = t.query_run_id
				ORDER BY 1`)
		},
		check: func(t *testing.T, got, _ []string) {
			for _, row := range []string{"finding 3 .github/workflows/ci.yml run=abom/first hash=h3",
				`sighting 3 abom/first {"a":3}`, "tag abom/first new", "tag abom/second security"} {
				if !slices.Contains(got, row) {
					t.Errorf("no row %q in\n  %v", row, got)
				}
			}
			if n := len(slices.DeleteFunc(slices.Clone(got), func(r string) bool { return !strings.HasPrefix(r, "finding 9 -") })); n != 2 {
				t.Errorf("stored %d findings with no file at line 9; want 2", n)
			}
		},
	}
}

// A file named twice is one node held by its repository, in the container it was first added in; a
// reference written twice is one edge pointing where the last says, sighted by its run.
func graphTwice() oneCall {
	writers := map[*Store]*Writer{}
	return oneCall{
		items: 8,
		prepare: func(t *testing.T, s *Store) {
			if _, err := s.UpsertRepository("octo/app", OriginSeed); err != nil {
				t.Fatal(err)
			}
			testRun(t, s, "abom/edges")
			writers[s] = NewWriter(s, 0)
		},
		write: func(t *testing.T, s *Store, from, to int) []string {
			app, run, workflow := repoID(t, s, "octo/app"), runNamed(t, s, "abom/edges"), "octo/app/.github/workflows/ci.yml"
			items := []any{
				Node{Key: "octo/app/action.yml", Kind: "composite_action", IsExternal: true},
				Node{Key: workflow, Kind: "workflow", RepositoryID: app, Path: ".github/workflows/ci.yml"},
				Node{Key: "step", Kind: "step", RepositoryID: app, ContainerKey: workflow},
				Node{Key: "octo/app/action.yml", Kind: "composite_action", RepositoryID: app, Path: "action.yml"},
				Node{Key: "actions/checkout", Kind: "action", Owner: "actions", Repo: "checkout", IsExternal: true},
				Edge{Key: "step->", SrcKey: "step", DstKey: "octo/app/action.yml", Kind: EdgeKindStepUsesAction,
					RefRaw: "./", RepositoryID: app, QueryRunID: run},
				Node{Key: "step", Kind: "step", RepositoryID: app},
				Edge{Key: "step->", SrcKey: "step", DstKey: "actions/checkout", Kind: EdgeKindStepUsesAction,
					RefRaw: "actions/checkout@v4", RefValue: "v4", RepositoryID: app, QueryRunID: run},
			}
			w := writers[s]
			for _, it := range items[from:to] {
				var err error
				switch it := it.(type) {
				case Node:
					err = w.AddNode(it)
				case Edge:
					err = w.AddEdge(it)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		stored: func(t *testing.T, s *Store) []string {
			return storedRows(t, s, `
				SELECT 'node ' || n.node_key || ' ' || n.node_kind || ' external=' || n.is_external ||
				       ' repo=' || COALESCE(r.repository_full_name, '') || ' in=' || COALESCE(c.node_key, '')
				  FROM abom_node n LEFT JOIN repository r ON r.row_id = n.repository_row_id
				  LEFT JOIN abom_node c ON c.row_id = n.container_node_row_id
				UNION ALL
				SELECT 'edge ' || e.edge_key || ' ' || s.node_key || ' -> ' || d.node_key || ' ' || COALESCE(e.ref_raw, '')
				  FROM abom_edge e JOIN abom_node s ON s.row_id = e.src_node_row_id
				  JOIN abom_node d ON d.row_id = e.dst_node_row_id
				UNION ALL
				SELECT 'sighting ' || e.edge_key || ' -> ' || d.node_key FROM abom_edge_sighting sg
				  JOIN abom_edge e ON e.row_id = sg.edge_row_id JOIN abom_node d ON d.row_id = sg.dst_node_row_id
				ORDER BY 1`)
		},
		check: func(t *testing.T, got, _ []string) {
			for _, row := range []string{
				"node octo/app/action.yml composite_action external=0 repo=octo/app in=",
				"node step step external=0 repo=octo/app in=octo/app/.github/workflows/ci.yml",
				"edge step-> step -> actions/checkout actions/checkout@v4",
				"sighting step-> -> actions/checkout",
			} {
				if !slices.Contains(got, row) {
					t.Errorf("no row %q in\n  %v", row, got)
				}
			}
		},
	}
}

// A repository read twice, in another case, keeps the last read.
func rolesTwice() oneCall {
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	roles := []RepositoryRole{
		{Owner: "member-org", Repo: "written", Role: "write"},
		{Owner: "member-org", Repo: "maintained", Role: "maintain"},
		{Owner: "Member-Org", Repo: "Written", Role: "admin"},
	}
	return oneCall{
		items: len(roles),
		write: func(t *testing.T, s *Store, from, to int) []string {
			if err := s.RecordRepositoryRoles("octocat", at, roles[from:to], false); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		stored: func(t *testing.T, s *Store) []string {
			return storedRows(t, s, `SELECT LOWER(owner || '/' || repo) || ' ' || COALESCE(role, '')
				FROM abom_repository_role ORDER BY 1`)
		},
		check: func(t *testing.T, got, _ []string) {
			if want := []string{"member-org/maintained maintain", "member-org/written admin"}; !slices.Equal(got, want) {
				t.Errorf("stored %v; want %v", got, want)
			}
		},
	}
}

// A repository listed twice keeps the last default branch named and the last properties listed whole,
// and answers how it was recorded before each listing.
func listedTwice() oneCall {
	listed := []ListedRepository{
		{Repository: "octo/app", DefaultBranch: "main", ReplaceProperties: true,
			Properties: []PropertyValue{{Name: "team", Value: "red"}}},
		{Repository: "octo/lib"},
		{Repository: "octo/app", ReplaceProperties: true, Properties: []PropertyValue{{Name: "team", Value: "blue"}}},
		{Repository: "octo/app", DefaultBranch: "trunk"},
	}
	return oneCall{
		items: len(listed),
		prepare: func(t *testing.T, s *Store) {
			if _, err := s.InsertUpstreamRepository("octo/lib"); err != nil {
				t.Fatal(err)
			}
		},
		write: func(t *testing.T, s *Store, from, to int) []string {
			before, err := s.RecordListedRepositories(listed[from:to])
			if err != nil {
				t.Fatal(err)
			}
			return before
		},
		stored: func(t *testing.T, s *Store) []string {
			rows := storedRows(t, s, `
				SELECT 'repository ' || repository_full_name || ' ' || origin || ' ' || COALESCE(default_branch, '')
				  FROM repository
				UNION ALL
				SELECT 'property ' || repository_full_name || ' ' || property_name || '=' || value
				  FROM abom_repository_property`)
			slices.Sort(rows)
			return rows
		},
		check: func(t *testing.T, got, reported []string) {
			for _, row := range []string{"repository octo/app seed trunk", "property octo/app team=blue"} {
				if !slices.Contains(got, row) {
					t.Errorf("no row %q in\n  %v", row, got)
				}
			}
			if want := []string{"", OriginUpstream, OriginSeed, OriginSeed}; !slices.Equal(reported, want) {
				t.Errorf("answered %v recorded before; want %v", reported, want)
			}
		},
	}
}
