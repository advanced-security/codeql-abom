package store

import (
	"fmt"
	"testing"
)

// attribution reads whether key is external and which repository holds it.
func attribution(t *testing.T, s *Store, key string) (external bool, repository string) {
	t.Helper()
	var held *string
	if err := s.DB().QueryRow(`SELECT n.is_external, r.repository_full_name FROM abom_node n
		LEFT JOIN repository r ON r.row_id = n.repository_row_id WHERE n.node_key = ?`, key).Scan(&external, &held); err != nil {
		t.Fatal(err)
	}
	if held != nil {
		repository = *held
	}
	return external, repository
}

func writeNodes(t *testing.T, s *Store, nodes ...Node) {
	t.Helper()
	w := NewWriter(s, 0)
	add := adder(t, w)
	for _, n := range nodes {
		add(n)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// A reusable workflow a repository under study holds is that repository's, whichever was read first:
// another repository naming it before its own was analyzed left it external and held by nobody, so
// it was drawn outside the organization that wrote it, and nothing ever corrected that.
func TestASeedsOwnFileIsItsWhicheverWasReadFirst(t *testing.T) {
	const key = "octo/shared/.github/workflows/build.yml"
	reference := Node{Key: key, Kind: "reusable_workflow", Owner: "octo", Repo: "shared",
		Path: ".github/workflows/build.yml", IsExternal: true}
	for _, order := range []string{"referenced first", "analyzed first", "analyzed again"} {
		t.Run(order, func(t *testing.T) {
			s := newTestStore(t)
			shared, err := s.UpsertRepository("octo/shared", "")
			if err != nil {
				t.Fatal(err)
			}
			own := Node{Key: key, Kind: "reusable_workflow", Path: ".github/workflows/build.yml", RepositoryID: shared}
			first, second := reference, own
			switch order {
			case "analyzed first":
				first, second = own, reference
			case "analyzed again":
				// Every cycle reads a repository's files again; reloading every page each time would cost
				// the whole graph per crawl.
				first = own
			}
			writeNodes(t, s, first)
			seen, err := s.RecordGraphGeneration(GraphRebuild{})
			if err != nil {
				t.Fatal(err)
			}
			writeNodes(t, s, second)
			if external, repository := attribution(t, s, key); external || repository != "octo/shared" {
				t.Errorf("the workflow is external %v and held by %q; want octo/shared's own", external, repository)
			}
			delta, err := s.GraphDelta(seen, FullGraphOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if changed := order == "referenced first"; delta.Reset != changed {
				t.Errorf("a page that drew the workflow outside octo/shared is told to reload %v; want %v",
					delta.Reset, changed)
			}
		})
	}
}

// Discovery writes every repository through one writer, which remembers the shared files it has
// resolved; a seed's own file known from that memory is still claimed by the seed.
func TestASeedClaimsItsOwnFileTheWriterAlreadyResolved(t *testing.T) {
	const key = "octo/shared/.github/workflows/build.yml"
	s := newTestStore(t)
	shared, err := s.UpsertRepository("octo/shared", "")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(s, 0)
	add := adder(t, w)
	add(Node{Key: key, Kind: "reusable_workflow", Owner: "octo", Repo: "shared",
		Path: ".github/workflows/build.yml", IsExternal: true})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.ResetLocal()
	add(Node{Key: key, Kind: "workflow", Path: ".github/workflows/build.yml", RepositoryID: shared})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if external, repository := attribution(t, s, key); external || repository != "octo/shared" {
		t.Errorf("the workflow is external %v and held by %q; want octo/shared's own", external, repository)
	}
}

// A repository fetched only because something depends on it claims nothing its reference named: the
// reference always comes first there, so every dependency is drawn alike, split by the versions in use.
func TestAnUpstreamAnalysisLeavesTheNodeItsReferenceNamed(t *testing.T) {
	s := newTestStore(t)
	writeNodes(t, s, Node{Key: "vendor/comp", Kind: "composite_action", Owner: "vendor", Repo: "comp", IsExternal: true})
	upstream, err := s.InsertUpstreamRepository("vendor/comp")
	if err != nil {
		t.Fatal(err)
	}
	writeNodes(t, s, Node{Key: "vendor/comp", Kind: "composite_action", RepositoryID: upstream})
	if external, repository := attribution(t, s, "vendor/comp"); !external || repository != "" {
		t.Errorf("the dependency is external %v and held by %q; want it as its reference named it", external, repository)
	}
}

// The writer remembers what it resolved so a crawl does not write actions/checkout again for every
// repository naming it, nor a repository's own node again for every query naming it. A repository's
// own file the writer knew only from another's reference is the one write worth paying for.
// SQLite only, because a trigger counts the writes.
func TestSQLiteAWriterRewritesOnlyTheFileARepositoryClaims(t *testing.T) {
	s := newTestStore(t)
	for _, stmt := range []string{
		`CREATE TABLE node_rewrites (n INTEGER NOT NULL)`,
		`INSERT INTO node_rewrites VALUES (0)`,
		`CREATE TRIGGER count_node_rewrites AFTER UPDATE ON abom_node
		 BEGIN UPDATE node_rewrites SET n = n + 1; END`,
	} {
		if _, err := s.DB().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	// One node per flush, as rows arrive query by query.
	w := NewWriter(s, 1)
	add := adder(t, w)
	const shared = "octo/shared/.github/workflows/build.yml"
	checkout := Node{Key: "actions/checkout", Kind: "action", Owner: "actions", Repo: "checkout", IsExternal: true}
	read := func(name string, nodes ...func(int64) Node) {
		t.Helper()
		repo, err := s.UpsertRepository(name, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			add(n(repo))
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		w.ResetLocal()
	}
	external := func(n Node) func(int64) Node { return func(int64) Node { return n } }
	own := func(key, kind string) func(int64) Node {
		return func(repo int64) Node { return Node{Key: key, Kind: kind, RepositoryID: repo} }
	}
	for i := range 3 {
		name := fmt.Sprintf("octo/app-%d", i)
		workflow := own("workflow:"+name+":.github/workflows/ci.yml", "workflow")
		read(name, external(checkout), workflow, workflow,
			external(Node{Key: shared, Kind: "reusable_workflow", Owner: "octo", Repo: "shared", IsExternal: true}))
	}
	read("octo/shared", external(checkout), own(shared, "workflow"), own(shared, "workflow"))

	var rewrites int
	if err := s.DB().QueryRow(`SELECT n FROM node_rewrites`).Scan(&rewrites); err != nil {
		t.Fatal(err)
	}
	if rewrites != 1 {
		t.Errorf("the crawl rewrote %d nodes; want 1, octo/shared claiming its own workflow", rewrites)
	}
	if external, repository := attribution(t, s, shared); external || repository != "octo/shared" {
		t.Errorf("the workflow is external %v and held by %q; want octo/shared's own", external, repository)
	}
}
