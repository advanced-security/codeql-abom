package corpus

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/customql"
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

func TestAReTestedHistoryReplaysOverThePackItBeganWith(t *testing.T) {
	const began, upgraded = "2.27.6", "2.27.7"
	sources := t.TempDir()
	if err := os.CopyFS(filepath.Join(sources, "fixtures"), os.DirFS(corpusFixtures)); err != nil {
		t.Fatal(err)
	}
	laid := filepath.Join(t.TempDir(), "ql")
	if err := layOutQueries(laid, began, customql.ActionsAll); err != nil {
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
			CodeQL: began}}, ActionsAll: customql.ActionsAll}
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

// upgrade-packs.sh moves the codeql/actions-all the scaffold pins, and a history recorded before
// it began over the older pin: rebuilt with today's, its first pack digest no longer matches.
func TestAHistoryReplaysOverTheActionsAllItWasScaffoldedWith(t *testing.T) {
	const began, recorded = "2.27.6", "0.0.1-recorded"
	sources := t.TempDir()
	if err := os.CopyFS(filepath.Join(sources, "fixtures"), os.DirFS(corpusFixtures)); err != nil {
		t.Fatal(err)
	}
	laid := filepath.Join(t.TempDir(), "ql")
	if err := layOutQueries(laid, began, customql.ActionsAll); err != nil {
		t.Fatal(err)
	}
	for _, manifest := range []string{"qlpack.yml", filepath.Join("test", "qlpack.yml")} {
		path := filepath.Join(laid, manifest)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pinned := strings.ReplaceAll(string(body), "codeql/actions-all: "+customql.ActionsAll,
			"codeql/actions-all: "+recorded)
		if pinned == string(body) {
			t.Fatalf("%s does not pin codeql/actions-all %s", manifest, customql.ActionsAll)
		}
		if err := os.WriteFile(path, []byte(pinned), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := scenario.PackDigest(laid)
	if err != nil {
		t.Fatal(err)
	}
	history := scenario.Scenario{Format: scenario.Format, CodeQL: began, ActionsAll: recorded,
		Personas: []scenario.Persona{{Username: "avery-analyst", Name: "Avery", Role: authz.RoleAnalyst}},
		Controls: []scenario.Control{{Persona: "avery-analyst", Method: http.MethodPut, Path: "/api/views/custom",
			Body: json.RawMessage(`{"predicate":"flags=findings&scope=owned"}`), Status: http.StatusOK, Pack: digest}}}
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

// The recorded history's runs are where findings come from, so a corpus built without them cannot
// also replay it; built anyway, it renders a state that has findings as one that has none.
func TestACorpusWithoutFindingsRefusesToReplayAHistory(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "abom.db")

	err := build(db, corpusFixtures, filepath.Join(dir, "ql"), Omitted("findings"))
	if err == nil || !strings.Contains(err.Error(), "--without=findings") {
		t.Fatalf("build without findings over a history returned %v, want a refusal naming it", err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Errorf("the refused build left a database behind: %v", err)
	}
}
