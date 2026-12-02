package corpus

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/scenario"
)

var corpusFixtures = filepath.Join("..", "..", "testdata", "corpus", "fixtures")

// The pack is replaced wholesale on a rebuild, so pointed at an operator's own it must refuse
// rather than delete their queries.
func TestARebuildRefusesADirectoryTheCorpusDidNotWrite(t *testing.T) {
	dir := t.TempDir()
	theirs := filepath.Join(dir, "ql")
	mine := filepath.Join(theirs, "src", "Mine.ql")
	if err := put(mine, "select 1\n"); err != nil {
		t.Fatal(err)
	}

	err := build(filepath.Join(dir, "abom.db"), corpusFixtures, theirs, nil)
	if err == nil || !strings.Contains(err.Error(), "did not write") {
		t.Fatalf("build over somebody's pack returned %v, want a refusal", err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("their query is gone: %v", err)
	}
}

// The scenario's sessions tested and printed under one CodeQL, and its runs evaluated under it. A
// Demo built from it under another reads every mark as stale and every run as another CLI's, so an
// upgrade of the pin re-tests the scenario before it lands.
func TestTheScenarioWasRecordedUnderThePinnedCodeQL(t *testing.T) {
	pinned, err := os.ReadFile(filepath.Join("..", "..", ".codeql-version"))
	if err != nil {
		t.Fatal(err)
	}
	history, _, err := scenario.Load(filepath.Join(filepath.Dir(corpusFixtures), "scenario"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimPrefix(strings.TrimSpace(string(pinned)), "v"); history.CodeQL != want {
		t.Errorf("the scenario was recorded under CodeQL %s and %s is pinned; re-test it with "+
			"scripts/regenerate-corpus-fixtures.sh", history.CodeQL, want)
	}
}

// A history re-tested after an upgrade replays over the pack it began with: the scaffold names the
// release it was laid out for, and the first control was answered over the pack laid out then, not
// for the release the history ends under.
func TestAReTestedHistoryReplaysOverThePackItBeganWith(t *testing.T) {
	const began, upgraded = "2.27.6", "2.27.7"
	sources := t.TempDir()
	if err := os.CopyFS(filepath.Join(sources, "fixtures"), os.DirFS(corpusFixtures)); err != nil {
		t.Fatal(err)
	}
	laid := filepath.Join(t.TempDir(), "ql")
	if err := layOutQueries(laid, began); err != nil {
		t.Fatal(err)
	}
	digest, err := scenario.PackDigest(laid)
	if err != nil {
		t.Fatal(err)
	}
	history := scenario.Scenario{Format: scenario.Format, CodeQL: upgraded,
		Personas: []scenario.Persona{{Username: "avery-analyst", Name: "Avery", Role: authz.RoleAnalyst}},
		Controls: []scenario.Control{{Persona: "avery-analyst", Method: http.MethodPut, Path: "/api/views/custom",
			Body: json.RawMessage(`{"predicate":"flags=findings&scope=owned"}`), Status: http.StatusOK, Pack: digest,
			CodeQL: began}}}
	for name, v := range map[string]any{"scenario.json": history, "tools.json": []scenario.ToolCall{}} {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := put(filepath.Join(sources, "scenario", name), string(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := Build(Options{Database: filepath.Join(t.TempDir(), "abom.db"), Fixtures: filepath.Join(sources, "fixtures"),
		Queries: filepath.Join(t.TempDir(), "ql")}); err != nil {
		t.Fatalf("Build: %v", err)
	}
}
