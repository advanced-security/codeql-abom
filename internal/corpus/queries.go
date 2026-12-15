package corpus

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/advanced-security/codeql-abom/internal/customql"
)

// scenarioDir holds a recorded history beside the fixtures, every one of which is read as a repository.
const scenarioDir = "scenario"

// corpusMarker is left in a directory the corpus wrote, and is what lets a rebuild replace it.
const corpusMarker = ".abom-corpus"

// clearQueries empties dir for a rebuild, refusing one the corpus did not write: it is replaced
// wholesale, and pointed at an operator's own pack that would delete their queries.
func clearQueries(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) == 0:
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, corpusMarker)); err != nil {
		return fmt.Errorf("refusing to replace %q, which the corpus did not write", dir)
	}
	return os.RemoveAll(dir)
}

// layOutQueries scaffolds the query pack a recorded history began with in dir, replacing any other.
func layOutQueries(dir, codeql, actionsAll string) error {
	// Leftover files would be read as the operator's.
	if err := clearQueries(dir); err != nil {
		return err
	}
	if _, err := customql.ScaffoldPinned(dir, codeql, actionsAll); err != nil {
		return err
	}
	return put(filepath.Join(dir, corpusMarker), "written by cmd/abom-corpus; a rebuild replaces this directory\n")
}

func put(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body), 0o644)
}
