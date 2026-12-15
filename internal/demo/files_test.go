package demo

import (
	"strings"
	"testing"
)

func TestADemoReadsAFileFromItsOwnRepositoryAndSaysWhyItCannot(t *testing.T) {
	ws := initialized(t)
	repo, ok := ws.Manifest.Has("acme-corp/payments")
	if !ok {
		t.Fatal("the corpus has no acme-corp/payments")
	}
	files := Files{Layout: ws.Layout, Manifest: ws.Manifest}
	read, err := files.CommitFiles(t.Context(), "acme-corp/payments", repo.Commit,
		[]string{".github/workflows/ci.yml", ".github/workflows/none.yml", "../outside", ".github/workflows"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read.Files[".github/workflows/ci.yml"].Text, "jobs:") {
		t.Errorf("ci.yml reads %q, want the workflow the corpus commits", read.Files[".github/workflows/ci.yml"].Text)
	}
	// A directory is not a file, as GitHub's file reader answers.
	for _, path := range []string{".github/workflows/none.yml", "../outside", ".github/workflows"} {
		if f := read.Files[path]; f.Text != "" || f.Unread == "" {
			t.Errorf("%s reads %+v, want nothing and why", path, f)
		}
	}
	// As GitHub answers: a commit or repository that is not there is a file nobody can read.
	for _, at := range []struct{ repository, commit string }{
		{"acme-corp/payments", strings.Repeat("0", 40)}, {"acme-corp/nowhere", repo.Commit}} {
		read, err := files.CommitFiles(t.Context(), at.repository, at.commit, []string{".github/workflows/ci.yml"})
		if err != nil {
			t.Errorf("reading %s at %s failed as the server's fault: %v", at.repository, at.commit[:7], err)
			continue
		}
		if f := read.Files[".github/workflows/ci.yml"]; f.Text != "" || f.Unread == "" {
			t.Errorf("%s at %s reads %+v, want nothing and why", at.repository, at.commit[:7], f)
		}
	}
}
