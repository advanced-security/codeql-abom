// Package demotest builds what tests of a Demo workspace build one from.
package demotest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/scenario"
)

// Sources copies the corpus at corpus into a directory of t's own with no history recorded over it:
// the same repositories, personas and CodeQL, as the corpus stood before anybody used it. A workspace
// built from it takes seconds where replaying the recorded history takes many, so a test of the
// workspace itself builds from this, and only a test of the history builds from the corpus.
func Sources(t testing.TB, corpus string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "corpus")
	entries, err := os.ReadDir(corpus)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		from, to := filepath.Join(corpus, e.Name()), filepath.Join(dir, e.Name())
		switch {
		case e.Name() == "scenario":
		case e.IsDir():
			if err := os.CopyFS(to, os.DirFS(from)); err != nil {
				t.Fatal(err)
			}
		default:
			body, err := os.ReadFile(from)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(to, body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	history, _, err := scenario.Load(filepath.Join(corpus, "scenario"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(scenario.Scenario{Format: history.Format, CodeQL: history.Began(),
		Personas: history.Personas})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "scenario"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenario", "scenario.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
