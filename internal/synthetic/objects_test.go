package synthetic

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The simulator answers commits, trees and refs from ids it computes, and clones from what git built.
// The two must name every object alike, or a commit the API reports is one a clone cannot fetch.
func TestEveryIdTheSimulatorComputesIsTheOneGitGives(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git is required to materialize a repository")
	}
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	history := []Rendered{
		{Commit: Commit{At: at, Message: "Initial commit\n", Files: map[string]File{
			".github/workflows/ci.yml": {ModeFile, []byte("on: push\n")},
			"README.md":                {ModeFile, []byte("# readme\n")},
		}}},
		{Commit: Commit{At: at.Add(time.Hour), Message: "Add a script and a link\n", Files: map[string]File{
			".github/workflows/ci.yml":          {ModeFile, []byte("on: push\n")},
			".github/workflows/ci.yml.d/a.txt":  {ModeFile, []byte("ordering\n")},
			".github/actions/build/action.yml":  {ModeFile, []byte("runs: {using: composite, steps: []}\n")},
			"README.md":                         {ModeFile, []byte("# readme\n")},
			"scripts/build.sh":                  {ModeExecutable, []byte("#!/bin/sh\ntrue\n")},
			"docs/link":                         {ModeLink, []byte("../README.md")},
			".github/workflows/release.yml":     {ModeFile, []byte("on: release\n")},
			".github/workflows-other/x.yml":     {ModeFile, []byte("x\n")},
			".github/workflows/ci.yml.backup.d": {ModeFile, []byte("y\n")},
		}}},
	}
	dir := filepath.Join(t.TempDir(), "o", "r.git")

	ids, err := Materialize(context.Background(), dir, history)
	if err != nil {
		t.Fatal(err)
	}

	trees, commits := IDs(history)
	if !slices.Equal(ids, commits) {
		t.Fatalf("git named the commits %v; computed %v", ids, commits)
	}
	out, err := exec.Command("git", "--git-dir", dir, "ls-tree", "-r", "-t", "--full-tree", commits[1]).Output()
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		listed = append(listed, line)
	}
	var computed []string
	for _, e := range BuildTree(history[1].Files).Entries {
		computed = append(computed, e.Mode+" "+e.Type+" "+e.SHA+"\t"+e.Path)
	}
	slices.Sort(listed)
	slices.Sort(computed)
	if !slices.Equal(listed, computed) {
		t.Errorf("git lists\n%s\ncomputed\n%s", strings.Join(listed, "\n"), strings.Join(computed, "\n"))
	}
	// Where a ref points depends on when it is read, so a materialized repository holds none until set.
	if refs, err := exec.Command("git", "--git-dir", dir, "for-each-ref").Output(); err != nil || len(refs) != 0 {
		t.Errorf("a materialized repository holds refs %q (%v); want none until they are set", refs, err)
	}
	if tree, err := exec.Command("git", "--git-dir", dir, "rev-parse", commits[1]+"^{tree}").Output(); err != nil ||
		strings.TrimSpace(string(tree)) != trees[1] {
		t.Errorf("git names the tree %s (%v); computed %s", tree, err, trees[1])
	}
}

// A ref moved as simulated time passes is what a fetch then finds, whole.
func TestARefSetIsTheOneAFetchFinds(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	history := []Rendered{
		{Commit: Commit{At: at, Message: "one\n", Files: map[string]File{"a": {ModeFile, []byte("1")}}}},
		{Commit: Commit{At: at.Add(time.Minute), Message: "two\n", Files: map[string]File{"a": {ModeFile, []byte("2")}}}},
	}
	dir := filepath.Join(t.TempDir(), "r.git")
	ids, err := Materialize(context.Background(), dir, history)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetRefs(dir, map[string]string{"refs/heads/main": ids[0], "refs/tags/v1.0.0": ids[1]}); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "ls-remote", dir).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{ids[0] + "\trefs/heads/main", ids[1] + "\trefs/tags/v1.0.0"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("ls-remote lists\n%s\nwithout %s", out, want)
		}
	}
	if err := SetRefs(dir, map[string]string{"refs/../config": ids[0]}); err == nil {
		t.Error("a ref outside refs/ was written")
	}
}
