// Package demotest builds what tests of a Demo workspace build one from.
package demotest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/scenario"
)

// Personas are the people a test's Demo history is made by.
var Personas = []scenario.Persona{
	{Username: "avery-analyst", Name: "Avery Ng", Role: "analyst"},
	{Username: "omar-operator", Name: "Omar Haddad", Role: "operator"},
	{Username: "ada-admin", Name: "Ada Brooks", Role: "admin"},
}

// Sources copies the corpus with a history of its people and nothing they did, so a test adds only
// the history it is about.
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
	// The release the corpus's CodeQL output was recorded under.
	var recorded struct {
		CLIVersion string `json:"cliVersion"`
	}
	body, err := os.ReadFile(filepath.Join(corpus, "authoring.json"))
	if err == nil {
		err = json.Unmarshal(body, &recorded)
	}
	if err != nil || recorded.CLIVersion == "" {
		t.Fatalf("reading the corpus's CodeQL release: %v", err)
	}
	body, err = json.Marshal(scenario.Scenario{Format: scenario.Format, CodeQL: recorded.CLIVersion, Personas: Personas})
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
