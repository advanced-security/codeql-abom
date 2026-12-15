package demo

import (
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
)

func TestADemoResolvesARefOnlyToTheOneCommitItServes(t *testing.T) {
	ws := initialized(t)
	repo, _ := ws.Manifest.Has("acme-corp/payments")
	files := Files{Layout: ws.Layout, Manifest: ws.Manifest}
	refs, err := files.ResolveRefs(t.Context(), []catalog.RefQuestion{
		{Owner: "acme-corp", Repo: "payments", Ref: Branch},
		{Owner: "acme-corp", Repo: "payments", Ref: repo.Commit[:9], OrCommit: true},
		{Owner: "acme-corp", Repo: "payments", Ref: repo.Commit[:9]},
		{Owner: "acme-corp", Repo: "payments", Ref: "release"},
		{Owner: "acme-corp", Repo: "nowhere", Ref: Branch},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A repository the Demo does not serve is known not to be there, as GitHub's 404 says, not unanswered.
	want := []catalog.RefAnswer{{Commit: repo.Commit}, {Commit: repo.Commit}, {Missing: true}, {Missing: true}, {Missing: true}}
	for i, got := range refs.Answers {
		if got.Commit != want[i].Commit || got.Missing != want[i].Missing || (want[i].Commit == "" && got.Unread == "") {
			t.Errorf("answer %d is %+v, want %+v with a reason where there is no commit", i, got, want[i])
		}
	}
}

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
