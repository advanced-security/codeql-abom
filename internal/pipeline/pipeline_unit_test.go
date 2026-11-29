package pipeline

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/ingest"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/work"
)

type fakeSource struct {
	commit    string
	notFound  bool
	downloads atomic.Int32
	lookups   atomic.Int32
}

func (f *fakeSource) FindDatabase(_ context.Context, repo, lang string) (catalog.Database, error) {
	f.lookups.Add(1)
	if f.notFound {
		return catalog.Database{}, fmt.Errorf("%s: %w", repo, catalog.ErrNoDatabase)
	}
	return catalog.Database{Repository: repo, Language: lang, CommitOID: f.commit}, nil
}

func (f *fakeSource) DownloadDatabase(_ context.Context, _, _, destPath string) error {
	f.downloads.Add(1)
	return writeDatabaseZip(destPath)
}

type fakeRunner struct{}

// writeDatabaseZip produces the minimum archive runner.Extract accepts: a database marker.
func writeDatabaseZip(destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	w, err := zw.Create("actions-database/codeql-database.yml")
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte("sourceLocationPrefix: /src\n")); err != nil {
		return err
	}
	return zw.Close()
}

func (f *fakeRunner) RunQuery(_ context.Context, _, _, outputPath string) error {
	return os.WriteFile(outputPath, []byte("bqrs"), 0o644)
}

// fixtureDecoder substitutes the real query output, so no CodeQL CLI is needed.
func fixtureDecoder(t *testing.T) Decoder {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "abom-edges.json"))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return func(_ context.Context, _, jsonPath string) error {
		return os.WriteFile(jsonPath, data, 0o644)
	}
}

func newPipeline(t *testing.T, src DatabaseSource, r QueryRunner) (*Pipeline, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{BulkLoad: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	w := store.NewWriter(s, 0)
	return &Pipeline{
		Source:   src,
		Runner:   r,
		Decode:   fixtureDecoder(t),
		Store:    s,
		Ingester: ingest.New(s, w),
		Writer:   w,
		Config: Config{
			Language:         "actions",
			QueryPath:        "/queries/AbomEdges.ql",
			QueryID:          "actions/abom/edges",
			WorkDir:          t.TempDir(),
			Concurrency:      2,
			ExtractorVersion: "test",
		},
	}, s
}

func run(t *testing.T, p *Pipeline, repos ...string) work.Stats {
	t.Helper()
	stats, err := p.Run(context.Background(), repos)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return stats
}

func TestPipelineIngestsRepositories(t *testing.T) {
	p, s := newPipeline(t, &fakeSource{commit: "abc123"}, &fakeRunner{})
	var done atomic.Int32
	p.OnEvent = func(e work.Event) {
		if e.Kind == work.EventDone {
			done.Add(1)
		}
	}

	stats := run(t, p, "octo-org/a", "octo-org/b")

	if stats.Processed != 2 || stats.Rows != 26 || done.Load() != 2 {
		t.Errorf("stats %+v with %d done events, want 2 processed, 26 rows (13 edges x 2 repositories), 2 events", stats, done.Load())
	}
	var repos int
	s.DB().QueryRow(`SELECT COUNT(*) FROM repository`).Scan(&repos)
	if repos != 2 {
		t.Errorf("stored %d repositories, want 2", repos)
	}
}

// An unchanged repository must cost a metadata lookup and nothing more; a new commit invalidates
// the ledger entry and the work runs again.
func TestUnchangedRepositoryIsNotDownloadedAgainButANewCommitIs(t *testing.T) {
	src := &fakeSource{commit: "commit1"}
	p, _ := newPipeline(t, src, &fakeRunner{})

	run(t, p, "octo-org/a")
	if got := src.downloads.Load(); got != 1 {
		t.Fatalf("first run made %d downloads, want 1", got)
	}
	if stats := run(t, p, "octo-org/a"); stats.Skipped != 1 || src.downloads.Load() != 1 || src.lookups.Load() != 2 {
		t.Errorf("an unchanged repository is skipped after a lookup alone; got %+v, %d downloads, %d lookups",
			stats, src.downloads.Load(), src.lookups.Load())
	}

	src.commit = "commit2"
	if stats := run(t, p, "octo-org/a"); stats.Processed != 1 || src.downloads.Load() != 2 {
		t.Errorf("a new commit is reprocessed; got %+v, %d downloads", stats, src.downloads.Load())
	}
}

// Most repositories in a large organization have no actions database.
func TestRepositoriesWithoutDatabaseAreSkipped(t *testing.T) {
	src := &fakeSource{notFound: true}
	p, _ := newPipeline(t, src, &fakeRunner{})

	stats := run(t, p, "octo-org/a", "octo-org/b")

	if stats.Skipped != 2 || stats.Failed != 0 || src.downloads.Load() != 0 {
		t.Errorf("want 2 skipped, 0 failed, no downloads; got %+v and %d downloads", stats, src.downloads.Load())
	}
}

func TestArtifactsAreRemovedAfterIngestionUnlessKept(t *testing.T) {
	for _, keep := range []bool{false, true} {
		p, _ := newPipeline(t, &fakeSource{commit: "abc123"}, &fakeRunner{})
		p.Config.KeepArtifacts = keep

		run(t, p, "octo-org/a")

		entries, err := os.ReadDir(p.Config.WorkDir)
		if err != nil {
			t.Fatalf("reading work dir: %v", err)
		}
		if kept := len(entries) > 0; kept != keep {
			t.Errorf("KeepArtifacts=%v but the work directory holds %d entries", keep, len(entries))
		}
	}
}

// A failed unit must be recorded as failed so the next run retries it.
func TestFailedUnitIsRetriedOnNextRun(t *testing.T) {
	p, s := newPipeline(t, &fakeSource{commit: "abc123"}, &fakeRunner{})
	var failing atomic.Bool
	failing.Store(true)
	good := p.Decode
	p.Decode = func(ctx context.Context, b, j string) error {
		if failing.Load() {
			return fmt.Errorf("decode exploded")
		}
		return good(ctx, b, j)
	}

	if stats := run(t, p, "octo-org/a"); stats.Failed != 1 {
		t.Fatalf("Failed = %d, want 1", stats.Failed)
	}
	failing.Store(false)
	if stats := run(t, p, "octo-org/a"); stats.Processed != 1 {
		t.Errorf("Processed = %d, want 1 after retry", stats.Processed)
	}

	counts, err := s.LedgerCounts()
	if err != nil {
		t.Fatalf("LedgerCounts: %v", err)
	}
	if counts[store.StatusDone] != 1 {
		t.Errorf("done count = %d, want 1", counts[store.StatusDone])
	}
}

func TestMissingConfigIsRejected(t *testing.T) {
	for name, clear := range map[string]func(*Config){
		"WorkDir":   func(c *Config) { c.WorkDir = "" },
		"QueryPath": func(c *Config) { c.QueryPath = "" },
	} {
		p, _ := newPipeline(t, &fakeSource{}, &fakeRunner{})
		clear(&p.Config)
		if _, err := p.Run(context.Background(), []string{"o/r"}); err == nil {
			t.Errorf("expected an error when %s is empty", name)
		}
	}
}
