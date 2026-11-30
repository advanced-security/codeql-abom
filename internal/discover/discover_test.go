package discover

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/store"
)

type fakeSource struct {
	repos     []string
	withDB    map[string]string
	workflows map[string]*bool
	failOn    string
	lookups   int32
	listErr   error
}

func (f *fakeSource) ListAll(context.Context, string) (catalog.Listing, error) {
	out := make([]catalog.Repository, 0, len(f.repos))
	for _, r := range f.repos {
		out = append(out, catalog.Repository{FullName: r, HasWorkflows: f.workflows[r]})
	}
	return catalog.Listing{Repositories: out}, f.listErr
}

func (f *fakeSource) FindDatabase(_ context.Context, repo, lang string) (catalog.Database, error) {
	atomic.AddInt32(&f.lookups, 1)
	if repo == f.failOn {
		return catalog.Database{}, errors.New("upstream exploded")
	}
	commit, ok := f.withDB[repo]
	if !ok {
		return catalog.Database{}, fmt.Errorf("%s: %w", repo, catalog.ErrNoDatabase)
	}
	return catalog.Database{Repository: repo, Language: lang, CommitOID: commit}, nil
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{BulkLoad: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return s
}

// serveGitHub answers the three reads an actions discovery makes, counting GraphQL listings and database probes.
func serveGitHub(t *testing.T, graphql, repos, databases string) (d Discoverer, s *store.Store, listings, probes *atomic.Int32) {
	t.Helper()
	listings, probes = new(atomic.Int32), new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql":
			listings.Add(1)
			fmt.Fprint(w, graphql)
		case r.URL.Path == "/orgs/octo-org/repos":
			fmt.Fprint(w, repos)
		case strings.HasSuffix(r.URL.Path, "/code-scanning/codeql/databases"):
			probes.Add(1)
			fmt.Fprint(w, databases)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	s = newStore(t)
	return Discoverer{Source: catalog.New(server.URL, "", server.Client()), Store: s, Language: "actions"}, s, listings, probes
}

// Repositories without a database are recorded, not discarded, and each is probed once.
func TestDiscoverRecordsEveryProbedRepository(t *testing.T) {
	src := &fakeSource{
		repos:  []string{"octo-org/a", "octo-org/b", "octo-org/c", "octo-org/d"},
		withDB: map[string]string{"octo-org/a": "commit-a", "octo-org/c": "commit-c"},
	}
	s := newStore(t)
	d := &Discoverer{Source: src, Store: s, Language: "actions", Concurrency: 3}

	stats, err := d.Run(context.Background(), "octo-org")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Processed != 4 || src.lookups != 4 {
		t.Errorf("Processed = %d after %d lookups, want 4 of each", stats.Processed, src.lookups)
	}
	repos, err := s.CatalogRepositories("actions")
	if err != nil {
		t.Fatalf("CatalogRepositories: %v", err)
	}
	if len(repos) != 2 || repos[0] != "octo-org/a" || repos[1] != "octo-org/c" {
		t.Errorf("catalog = %v, want [octo-org/a octo-org/c]", repos)
	}
	if withDB, total, err := s.CatalogCoverage("actions"); err != nil || withDB != 2 || total != 4 {
		t.Errorf("coverage = %d/%d (%v), want 2/4", withDB, total, err)
	}
}

// A newly enabled repository must be picked up, a rebuilt database must update the commit, and
// rediscovery must not duplicate what it already holds.
func TestRediscoveryUpdatesCommitWithoutDuplicates(t *testing.T) {
	src := &fakeSource{
		repos:  []string{"octo-org/a", "octo-org/b"},
		withDB: map[string]string{"octo-org/a": "commit-1"},
	}
	s := newStore(t)
	d := &Discoverer{Source: src, Store: s, Language: "actions"}

	if _, err := d.Run(context.Background(), "octo-org"); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	src.withDB["octo-org/a"] = "commit-2"
	if _, err := d.Run(context.Background(), "octo-org"); err != nil {
		t.Fatalf("second Run: %v", err)
	}

	commit, ok, err := s.CatalogCommit("octo-org/a", "actions")
	if err != nil || !ok || commit != "commit-2" {
		t.Errorf("commit = %q (found=%v, %v), want commit-2", commit, ok, err)
	}
	if _, total, _ := s.CatalogCoverage("actions"); total != 2 {
		t.Errorf("total = %d after two runs, want 2", total)
	}
}

// One unreachable repository must not abandon discovery of the rest.
func TestDiscoverContinuesPastFailures(t *testing.T) {
	src := &fakeSource{
		repos:  []string{"octo-org/a", "octo-org/b", "octo-org/c"},
		withDB: map[string]string{"octo-org/a": "commit-a", "octo-org/c": "commit-c"},
		failOn: "octo-org/b",
	}
	s := newStore(t)
	d := &Discoverer{Source: src, Store: s, Language: "actions", Concurrency: 2}

	stats, err := d.Run(context.Background(), "octo-org")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Failed != 1 || stats.Processed != 2 {
		t.Errorf("Failed = %d Processed = %d, want 1 and 2", stats.Failed, stats.Processed)
	}

	repos, _ := s.CatalogRepositories("actions")
	if len(repos) != 2 {
		t.Errorf("catalog has %d repositories, want 2", len(repos))
	}
}

func TestActionsDiscoveryLeavesRepositoriesWithoutWorkflowFilesUnprobed(t *testing.T) {
	discovery, storage, listings, probes := serveGitHub(t,
		`{"data":{"rateLimit":{"cost":1,"remaining":4999,"limit":5000},
			"repositoryOwner":{"repositories":{"pageInfo":{"hasNextPage":false},"nodes":[
			{"nameWithOwner":"octo-org/workflows","defaultBranchRef":{"name":"main"},
			 "workflowTree":{"__typename":"Tree","entries":[{"name":"build.yml","type":"blob"}]}},
			{"nameWithOwner":"octo-org/absent","defaultBranchRef":{"name":"main"},"workflowTree":null},
			{"nameWithOwner":"octo-org/docs","defaultBranchRef":{"name":"main"},
			 "workflowTree":{"__typename":"Tree","entries":[{"name":"README.md","type":"blob"}]}}
			]}}}}`,
		`[]`, `[{"language":"actions","commit_oid":"measured-commit"}]`)
	stats, err := discovery.Run(context.Background(), "octo-org")
	if err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 1 || listings.Load() != 1 {
		t.Errorf("database probes = %d, GraphQL listings = %d; want 1 each", probes.Load(), listings.Load())
	}
	if stats.Processed != 1 || stats.Skipped != 2 || stats.Failed != 0 {
		t.Errorf("stats = %+v; want one processed, two unprobed and none failed", stats)
	}
	withDatabase, total, err := storage.CatalogCoverage("actions")
	if err != nil {
		t.Fatal(err)
	}
	if withDatabase != 1 || total != 1 {
		t.Errorf("measured catalog = %d/%d; want 1/1, with skipped repositories unmeasured", withDatabase, total)
	}
}

func TestRESTFallbackDoesNotInventWorkflowAbsence(t *testing.T) {
	discovery, storage, _, probes := serveGitHub(t, `{"errors":[{"message":"GraphQL is unavailable"}]}`,
		`[{"full_name":"octo-org/first"},{"full_name":"octo-org/second"}]`, `[]`)
	stats, err := discovery.Run(context.Background(), "octo-org")
	if err != nil {
		t.Fatal(err)
	}
	withDatabase, total, err := storage.CatalogCoverage("actions")
	if err != nil || stats.Skipped != 0 || stats.Processed != 2 || probes.Load() != 2 || withDatabase != 0 || total != 2 {
		t.Fatalf("stats=%+v probes=%d catalog=%d/%d error=%v", stats, probes.Load(), withDatabase, total, err)
	}
}

// Workflow evidence narrows Actions probes only: other languages probe a repository without workflow files.
func TestOnlyActionsDiscoveryUsesWorkflowEvidence(t *testing.T) {
	for _, tc := range []struct {
		language          string
		skipped, lookedUp int
	}{{"actions", 2, 1}, {"javascript", 0, 3}} {
		noWorkflows := false
		source := &fakeSource{
			repos:     []string{"octo/r0", "octo/r1", "octo/r2"},
			workflows: map[string]*bool{"octo/r1": &noWorkflows, "octo/r2": &noWorkflows},
		}
		discovery := Discoverer{Source: source, Store: newStore(t), Language: tc.language}
		stats, err := discovery.Run(context.Background(), "octo")
		if err != nil {
			t.Fatal(err)
		}
		if stats.Skipped != tc.skipped || stats.Failed != 0 || int(source.lookups) != tc.lookedUp {
			t.Errorf("%s: stats = %+v, probes = %d; want %d unprobed and %d probes",
				tc.language, stats, source.lookups, tc.skipped, tc.lookedUp)
		}
	}
}

func TestSkippingAProbeKeepsEarlierDatabaseEvidence(t *testing.T) {
	source := &fakeSource{repos: []string{"octo/previous"}, withDB: map[string]string{"octo/previous": "earlier-commit"}}
	storage := newStore(t)
	discovery := Discoverer{Source: source, Store: storage, Language: "actions"}
	if _, err := discovery.Run(context.Background(), "octo"); err != nil {
		t.Fatal(err)
	}
	noWorkflows := false
	source.workflows = map[string]*bool{"octo/previous": &noWorkflows}
	stats, err := discovery.Run(context.Background(), "octo")
	if err != nil {
		t.Fatal(err)
	}
	commit, known, err := storage.CatalogCommit("octo/previous", "actions")
	if err != nil || !known || commit != "earlier-commit" || stats.Skipped != 1 || source.lookups != 1 {
		t.Fatalf("commit=%q known=%v error=%v stats=%+v probes=%d", commit, known, err, stats, source.lookups)
	}
}

func TestDiscoveryRefusesAMissingLanguageAndReturnsAnEnumerationFailure(t *testing.T) {
	d := &Discoverer{Source: &fakeSource{}, Store: newStore(t)}
	if _, err := d.RunRepositories(context.Background(), []string{"o/r"}); err == nil {
		t.Error("expected an error when Language is empty")
	}
	d = &Discoverer{Source: &fakeSource{listErr: errors.New("org not found")}, Store: newStore(t), Language: "actions"}
	if _, err := d.Run(context.Background(), "octo-org"); err == nil {
		t.Error("expected the enumeration error to propagate")
	}
}
