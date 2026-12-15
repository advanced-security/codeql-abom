package corpus

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/scenario"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// corpusBesideScenario is the corpus laid out in a directory of its own, with a scenario beside its
// fixtures that names avery-analyst and no history yet.
func corpusBesideScenario(t *testing.T) (fixtures, recorded string) {
	t.Helper()
	root := t.TempDir()
	source, err := filepath.Abs(filepath.Dir(corpusFixtures))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		// The corpus's own history, which a link would let this test's scenario overwrite.
		if e.Name() == scenarioDir {
			continue
		}
		if err := os.Symlink(filepath.Join(source, e.Name()), filepath.Join(root, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	recorded = filepath.Join(root, scenarioDir)
	if err := os.MkdirAll(recorded, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(scenario.Scenario{Format: scenario.Format, CodeQL: "2.27.6",
		Personas: []scenario.Persona{{Username: "avery-analyst", Name: "Avery", Role: authz.RoleAnalyst}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recorded, "scenario.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "fixtures"), recorded
}

// recordARequest serves a corpus built from fixtures with a recorder, files one request as
// avery-analyst, and exports what was recorded into the scenario at recorded.
func recordARequest(t *testing.T, fixtures, recorded string) {
	t.Helper()
	demo := t.TempDir()
	db, pack := filepath.Join(demo, "abom.db"), filepath.Join(demo, "ql")
	if err := Build(Options{Database: db, Fixtures: fixtures, Queries: pack}); err != nil {
		t.Fatalf("building the instance to record: %v", err)
	}
	st, err := store.Open(db, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.ReplaceAccounts(store.Verification{Login: "demo-practitioner", Host: "github.demo.invalid",
		VerifiedAt: time.Now().UTC(),
		Accounts:   []store.Account{{Owner: "acme-corp", Kind: "organization", Role: store.RoleAdmin}}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "recording")
	authored, _, err := scenario.Load(recorded)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := scenario.NewRecorder(dir, demo, pack, st, authored.Personas)
	if err != nil {
		t.Fatal(err)
	}
	srv := &serve.Server{Store: st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(demo, "work"), QueryDir: pack}}
	req := httptest.NewRequest(http.MethodPost, "/api/query-requests", strings.NewReader(
		`{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`))
	req.Host = "127.0.0.1"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Abom-Control", "1")
	req.Header.Set(scenario.PersonaHeader, "avery-analyst")
	got := httptest.NewRecorder()
	rec.Handler(srv.Handler()).ServeHTTP(got, req)
	if got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := scenario.Export(dir, recorded); err != nil {
		t.Fatalf("exporting: %v", err)
	}
}

// A history recorded beside the fixtures is replayed in place of the seeded one, an hour before the
// build, over a base built a day before the history began.
func TestACorpusReplaysTheHistoryRecordedBesideItsFixtures(t *testing.T) {
	t.Setenv(authz.KeyDirEnv, "")
	fixtures, recorded := corpusBesideScenario(t)
	recordARequest(t, fixtures, recorded)

	dir := t.TempDir()
	path := filepath.Join(dir, "abom.db")
	made := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := Build(Options{Database: path, Fixtures: fixtures, Queries: filepath.Join(dir, "ql"), Now: made}); err != nil {
		t.Fatalf("building with the recorded history: %v", err)
	}
	s, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	requests, err := s.QueryRequests()
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0].RequestedBy != "avery-analyst" {
		t.Fatalf("the built corpus holds %d requests, the first by %q; want the one avery-analyst filed, and no seeded one",
			len(requests), requests[0].RequestedBy)
	}
	filed, err := time.Parse(time.RFC3339, requests[0].CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if ended := made.Add(-time.Hour); filed.After(ended) || filed.Before(ended.Add(-time.Minute)) {
		t.Errorf("the replayed request was filed at %s; the history ends an hour before the build, at %s", filed, ended)
	}
	if v, err := s.ScopeVerdict(); err != nil || v.State != store.ScopeSigned {
		t.Errorf("the base's declaration reads %+v (%v), want %s", v, err, store.ScopeSigned)
	} else if decided, err := time.Parse(time.RFC3339Nano, v.DecidedAt); err != nil || !decided.Before(filed.Add(-23*time.Hour)) {
		t.Errorf("the base was declared at %s (%v), want a day before the history began at %s", v.DecidedAt, err, filed)
	}
	if err := Build(Options{Database: filepath.Join(t.TempDir(), "abom.db"), Fixtures: fixtures,
		Queries: filepath.Join(t.TempDir(), "ql"), Without: map[string]bool{"findings": true}}); err == nil {
		t.Error("a build without findings replayed a history whose runs report them")
	}
}

// The seeded queries are gone: a query pack is laid out only for a history recorded beside the fixtures.
func TestAQueryPackIsLaidOutOnlyForARecordedHistory(t *testing.T) {
	t.Setenv(authz.KeyDirEnv, "")
	fixtures, recorded := corpusBesideScenario(t)
	if err := os.RemoveAll(recorded); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	err := Build(Options{Database: filepath.Join(dir, "abom.db"), Fixtures: fixtures, Queries: filepath.Join(dir, "ql")})
	if err == nil || !strings.Contains(err.Error(), "scenario") {
		t.Fatalf("a pack laid out with no recorded history: %v", err)
	}
}

// A history answered by another CodeQL than the one pinned would replay answers this build cannot give.
func TestTheScenarioWasRecordedUnderThePinnedCodeQL(t *testing.T) {
	pinned, err := os.ReadFile(filepath.Join("..", "..", ".codeql-version"))
	if err != nil {
		t.Fatal(err)
	}
	history, _, err := scenario.Load(filepath.Join(filepath.Dir(corpusFixtures), scenarioDir))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimPrefix(strings.TrimSpace(string(pinned)), "v"); history.CodeQL != want || len(history.Controls) == 0 {
		t.Errorf("the scenario holds %d controls and was recorded under CodeQL %q, and %s is pinned; re-test it "+
			"with scripts/record-demo-scenario.py --retest", len(history.Controls), history.CodeQL, want)
	}
}

// A file the recorder left that git ignores replays on the machine that recorded it and nowhere
// else: each session's codeql-database.yml sits under a *.testproj/ directory.
func TestEveryFileTheScenarioHoldsIsOneGitCommits(t *testing.T) {
	var held []string
	err := filepath.WalkDir(filepath.Join(filepath.Dir(corpusFixtures), scenarioDir), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			held = append(held, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	check := exec.Command("git", "check-ignore", "--no-index", "--stdin")
	check.Stdin = strings.NewReader(strings.Join(held, "\n"))
	out, err := check.Output()
	if ignored := strings.Fields(string(out)); len(ignored) > 0 {
		t.Errorf("git ignores %d of the %d files the scenario holds, so no other checkout replays it; the first is %s",
			len(ignored), len(held), ignored[0])
	} else if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("asking git which of the scenario's %d files it ignores: %v", len(held), err)
	}
}
