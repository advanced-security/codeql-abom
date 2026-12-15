package corpus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var corpusFixtures = filepath.Join("..", "..", "testdata", "corpus", "fixtures")

// A rebuild replaces the pack it laid out, and never an operator's own.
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
