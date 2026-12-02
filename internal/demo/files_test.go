package demo

import (
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
)

// A request links its examples to the lines they came from, so a Demo answers a link into one of its
// repositories as the simulated GitHub serves it: the branch and the commit resolve, and the file
// reads as the commit holds it.
func TestADemoReadsAnExampleFromItsOwnRepository(t *testing.T) {
	ws := initialized(t)
	repo, ok := ws.Manifest.Has("acme-corp/payments")
	if !ok {
		t.Fatal("the corpus has no acme-corp/payments")
	}
	files := Files{Layout: ws.Layout, Manifest: ws.Manifest}
	refs, err := files.ResolveRefs(t.Context(), []catalog.RefQuestion{
		{Owner: "acme-corp", Repo: "payments", Ref: Branch},
		{Owner: "acme-corp", Repo: "payments", Ref: repo.Commit[:9], OrCommit: true},
		{Owner: "acme-corp", Repo: "payments", Ref: "release"},
		{Owner: "acme-corp", Repo: "nowhere", Ref: Branch},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []catalog.RefAnswer{{Commit: repo.Commit}, {Commit: repo.Commit}, {Missing: true}, {}}
	for i, got := range refs.Answers {
		if got.Commit != want[i].Commit || got.Missing != want[i].Missing || (want[i].Commit == "" && got.Unread == "") {
			t.Errorf("answer %d is %+v, want %+v with a reason where there is no commit", i, got, want[i])
		}
	}
	read, err := files.CommitFiles(t.Context(), "acme-corp/payments", repo.Commit,
		[]string{".github/workflows/ci.yml", ".github/workflows/none.yml", "../outside"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read.Files[".github/workflows/ci.yml"].Text, "jobs:") {
		t.Errorf("ci.yml reads %q, want the workflow the corpus commits", read.Files[".github/workflows/ci.yml"].Text)
	}
	for _, path := range []string{".github/workflows/none.yml", "../outside"} {
		if f := read.Files[path]; f.Text != "" || f.Unread == "" {
			t.Errorf("%s reads %+v, want nothing and why", path, f)
		}
	}
	if _, err := files.CommitFiles(t.Context(), "acme-corp/payments", strings.Repeat("0", 40),
		[]string{".github/workflows/ci.yml"}); err == nil {
		t.Error("a commit the repository does not hold was read")
	}
}
