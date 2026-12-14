package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp/ghapptest"
)

// github is the slice of GitHub the publisher talks to: its installations, and one repository's Git
// data and pull requests, recording every write.
type github struct {
	installations []ghapptest.Installation
	mu            sync.Mutex
	trees         []map[string]any
	refs          []map[string]any
	moved         []map[string]any
	pulls         []map[string]any
	// branches is the repository's branch names, and open its open pull requests' head branches
	// with their addresses.
	branches map[string]bool
	open     map[string]string
}

func (g *github) serve(t *testing.T) *ghapptest.App {
	app := ghapptest.NewApp(t, g.installations...)
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	read := func(r *http.Request) map[string]any {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		return body
	}
	app.Handle("GET /repos/acme/queries", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"default_branch": "main"})
	})
	app.Handle("GET /repos/acme/queries/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"object": map[string]any{"sha": "head-sha"}})
	})
	app.Handle("GET /repos/acme/queries/git/ref/heads/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if !g.branches[r.PathValue("branch")] {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		reply(w, map[string]any{"object": map[string]any{"sha": "export-sha"}})
	})
	app.Handle("GET /repos/acme/queries/pulls", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		head := strings.TrimPrefix(r.URL.Query().Get("head"), "acme:")
		pulls := []map[string]any{}
		if url, ok := g.open[head]; ok && r.URL.Query().Get("state") == "open" {
			number, _ := strconv.Atoi(url[strings.LastIndex(url, "/")+1:])
			pulls = append(pulls, map[string]any{"html_url": url, "number": number})
		}
		reply(w, pulls)
	})
	app.Handle("GET /repos/acme/queries/git/commits/head-sha", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"tree": map[string]any{"sha": "head-tree"}})
	})
	app.Handle("GET /repos/acme/queries/git/commits/export-sha", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"tree": map[string]any{"sha": "export-tree"}})
	})
	app.Handle("PATCH /repos/acme/queries/git/refs/heads/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		body["branch"] = r.PathValue("branch")
		g.mu.Lock()
		g.moved = append(g.moved, body)
		g.mu.Unlock()
		reply(w, map[string]any{"ref": "refs/heads/" + r.PathValue("branch")})
	})
	app.Handle("POST /repos/acme/queries/git/trees", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.trees = append(g.trees, read(r))
		g.mu.Unlock()
		reply(w, map[string]any{"sha": "new-tree"})
	})
	app.Handle("POST /repos/acme/queries/git/commits", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		if body["tree"] != "new-tree" {
			http.Error(w, "wrong tree", http.StatusUnprocessableEntity)
			return
		}
		reply(w, map[string]any{"sha": "new-commit"})
	})
	app.Handle("POST /repos/acme/queries/git/refs", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		g.mu.Lock()
		g.refs = append(g.refs, body)
		if g.branches == nil {
			g.branches = map[string]bool{}
		}
		ref, _ := body["ref"].(string)
		g.branches[strings.TrimPrefix(ref, "refs/heads/")] = true
		g.mu.Unlock()
		reply(w, map[string]any{"ref": ref})
	})
	app.Handle("POST /repos/acme/queries/pulls", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		g.mu.Lock()
		g.pulls = append(g.pulls, body)
		url := fmt.Sprintf("https://github.com/acme/queries/pull/%d", 6+len(g.pulls))
		if g.open == nil {
			g.open = map[string]string{}
		}
		head, _ := body["head"].(string)
		g.open[head] = url
		g.mu.Unlock()
		reply(w, map[string]any{"html_url": url, "number": 6 + len(g.pulls)})
	})
	return app
}

func installation(perms map[string]string, selection string, repos ...string) ghapptest.Installation {
	return ghapptest.Installation{ID: 42, Login: "acme", Selection: selection, Repos: repos, Granted: perms}
}

var exact = map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "members": "read",
	"organization_copilot_requests": "read", "actions": "read"}

// exportToken is what an export writes with: the home repository, and nothing of its organization.
var exportToken = map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}

// publisher acts as the App g serves.
func publisher(t *testing.T, g *github) (*Publisher, *ghapptest.App) {
	t.Helper()
	app := g.serve(t)
	return &Publisher{App: app.App()}, app
}

// publishing serves g with the publisher installed on the one repository, and reads its target.
func publishing(t *testing.T, g *github) (*Publisher, Target, *ghapptest.App) {
	t.Helper()
	g.installations = []ghapptest.Installation{installation(exact, "selected", "queries")}
	p, app := publisher(t, g)
	target, err := p.Target(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return p, target, app
}

// The home App writes to exactly one repository with exactly the permissions it needs: anything
// broader is refused before anything is written, naming what to change.
func TestTheHomeAppIsRefusedUnlessItHoldsExactlyOneRepositoryAndItsPermissions(t *testing.T) {
	for name, c := range map[string]struct {
		installations []ghapptest.Installation
		why           string
	}{
		"not installed": {nil, "not installed"},
		"two accounts": {[]ghapptest.Installation{installation(exact, "selected", "queries"),
			{ID: 43, Login: "other", Selection: "selected", Repos: []string{"queries"}, Granted: exact}}, "2 accounts"},
		"every repository": {[]ghapptest.Installation{installation(exact, "all")}, "every repository"},
		"two repositories": {[]ghapptest.Installation{installation(exact, "selected", "queries", "service")}, "2 repositories"},
		"a broader grant": {[]ghapptest.Installation{installation(map[string]string{"contents": "write", "pull_requests": "write",
			"metadata": "read", "members": "read", "administration": "write"}, "selected", "queries")}, "administration"},
		"a missing grant": {[]ghapptest.Installation{installation(map[string]string{"contents": "write", "metadata": "read",
			"members": "read"}, "selected", "queries")}, "pull_requests"},
		"no membership read": {[]ghapptest.Installation{installation(map[string]string{"contents": "write", "pull_requests": "write",
			"metadata": "read"}, "selected", "queries")}, "members"},
		"a read where write": {[]ghapptest.Installation{installation(map[string]string{"contents": "read", "pull_requests": "write",
			"metadata": "read", "members": "read"}, "selected", "queries")}, "contents"},
		"a feature's read as a write": {[]ghapptest.Installation{installation(map[string]string{"contents": "write",
			"pull_requests": "write", "metadata": "read", "members": "read", "actions": "write"}, "selected", "queries")}, "actions"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := publisher(t, &github{installations: c.installations})
			_, err := p.Target(context.Background())
			var mis *Misinstalled
			if !errors.As(err, &mis) || !strings.Contains(err.Error(), c.why) {
				t.Errorf("Target = %v; want it refused as misinstalled, naming %q", err, c.why)
			}
		})
	}
}

// A grant only one feature needs is the installation's owner's to approve when they choose: until then
// that feature refuses, naming it, and the home repository is still where exports go and who signs in.
func TestAGrantOnlyOneFeatureNeedsIsNotRequiredToFindTheHomeRepository(t *testing.T) {
	for name, unapproved := range map[string][]string{
		"Copilot requests": {"organization_copilot_requests"},
		"actions":          {"actions"},
		"neither":          {"actions", "organization_copilot_requests"},
	} {
		t.Run(name, func(t *testing.T) {
			granted := maps.Clone(exact)
			for _, permission := range unapproved {
				delete(granted, permission)
			}
			p, _ := publisher(t, &github{installations: []ghapptest.Installation{installation(granted, "selected", "queries")}})
			if target, err := p.Target(context.Background()); err != nil || target != (Target{Owner: "acme", Repo: "queries"}) {
				t.Errorf("Target with %v not approved = %v, %v; want acme/queries", unapproved, target, err)
			}
		})
	}
}

// A listing that could not be read says nothing about how the home App is installed, so it is
// not a misinstall: serve keeps running and the next export asks again.
func TestAnUnreadableListingIsNotAMisinstall(t *testing.T) {
	p, _ := publisher(t, &github{})
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	p.App.API = down.URL
	_, err := p.Target(context.Background())
	var mis *Misinstalled
	if err == nil || errors.As(err, &mis) {
		t.Errorf("Target = %v; want an error that is not a misinstall", err)
	}
}

// An export is one commit on a branch of its own, holding every file, and a pull request you
// merges; the token it writes with carries the home repository's permissions and nothing of its organization.
func TestAnExportIsOneCommitOnItsOwnBranchAndAPullRequest(t *testing.T) {
	g := &github{}
	p, target, app := publishing(t, g)
	if target != (Target{Owner: "acme", Repo: "queries"}) {
		t.Fatalf("target = %+v", target)
	}

	opened, err := p.Open(context.Background(), target, unpinned)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Opened{URL: "https://github.com/acme/queries/pull/7", Number: 7, Branch: unpinned.Branch}); opened != want {
		t.Errorf("opened %+v; want %+v", opened, want)
	}
	if len(g.trees) != 1 || g.trees[0]["base_tree"] != "head-tree" || len(g.trees[0]["tree"].([]any)) != 2 {
		t.Errorf("trees = %+v; want one tree of both files on the default branch's", g.trees)
	}
	if want := []map[string]any{{"ref": "refs/heads/abom/export/unpinned-v3", "sha": "new-commit"}}; !reflect.DeepEqual(g.refs, want) {
		t.Errorf("refs = %+v, want %+v", g.refs, want)
	}
	if want := []map[string]any{{"title": unpinned.Title, "head": unpinned.Branch, "base": "main", "body": unpinned.Body}}; !reflect.DeepEqual(g.pulls, want) {
		t.Errorf("pulls = %+v, want %+v", g.pulls, want)
	}
	mints := app.Mints()
	if token := mints[len(mints)-1]; !maps.Equal(token.Permissions, exportToken) || !slices.Equal(token.Repositories, []string{"queries"}) {
		t.Errorf("the writing token carried %v to %v; want exactly %v to the target repository alone",
			token.Permissions, token.Repositories, exportToken)
	}
}

var unpinned = Export{Title: "Add abom/unpinned v3", Body: "decision sha256:abc", Branch: "abom/export/unpinned-v3",
	Files: []File{
		{Path: "queries/unpinned/qlpack.yml", Content: []byte("name: acme/unpinned\n")},
		{Path: "queries/unpinned/Unpinned.ql", Content: []byte("select 1\n")},
	}}

// The branch is named after the bundle, so exporting the same bundle again is the same proposal: the
// pull request already open for it is the answer, and nothing is written twice.
func TestExportingTheSameBundleAgainAnswersItsOpenPullRequest(t *testing.T) {
	g := &github{}
	p, target, _ := publishing(t, g)
	written := func() [4]int { return [4]int{len(g.trees), len(g.refs), len(g.pulls), len(g.moved)} }
	ctx := context.Background()

	first, err := p.Open(ctx, target, unpinned)
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.Open(ctx, target, unpinned)
	if err != nil || again.URL != first.URL || again.Number != first.Number || !again.Reused {
		t.Errorf("exporting again = %+v, %v; want the open pull request %+v", again, err, first)
	}
	if got := written(); got != [4]int{1, 1, 1, 0} {
		t.Errorf("exporting again wrote %v trees, refs, pulls and moves; want one of each in all and no move", got)
	}

	// Exported again after its pull request closed, under a decision of its own: the branch holds the
	// bundle already, and its record is brought up to this decision on top of it.
	delete(g.open, unpinned.Branch)
	second := unpinned
	second.Files = []File{unpinned.Files[0], {Path: unpinned.Files[1].Path, Content: []byte("{\"decision\":\"second\"}\n")}}
	reopened, err := p.Open(ctx, target, second)
	if err != nil || reopened.Number == first.Number || reopened.Reused {
		t.Errorf("exporting after its pull request closed = %+v, %v; want a new pull request", reopened, err)
	}
	if got := written(); got != [4]int{2, 1, 2, 1} {
		t.Fatalf("reopening left %v trees, refs, pulls and moves; want the branch moved to a commit holding this decision", got)
	}
	if g.trees[1]["base_tree"] != "export-tree" || !strings.Contains(fmt.Sprint(g.trees[1]["tree"]), "second") {
		t.Errorf("the re-export's tree is %+v; want this decision's record on the branch's own tree", g.trees[1])
	}
	if g.moved[0]["branch"] != unpinned.Branch || g.moved[0]["sha"] != "new-commit" {
		t.Errorf("the branch moved as %+v", g.moved[0])
	}
}

// A branch is named after the query, so each segment of a ref is escaped: unescaped, a "#" ends the
// path, and the export would read and move another export's branch.
func TestAnExportWritesOnlyItsOwnBranchWhateverItIsNamed(t *testing.T) {
	g := &github{branches: map[string]bool{"abom/export/other": true}}
	p, target, _ := publishing(t, g)
	odd := unpinned
	odd.Branch = "abom/export/other#a?b%2F"
	if _, err := p.Open(context.Background(), target, odd); err != nil {
		t.Fatal(err)
	}
	if len(g.moved) != 0 || len(g.refs) != 1 || g.refs[0]["ref"] != "refs/heads/"+odd.Branch {
		t.Errorf("moved %+v and created %+v; want only refs/heads/%s created", g.moved, g.refs, odd.Branch)
	}
}
