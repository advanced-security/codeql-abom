package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/ghapp/ghapptest"
)

// home is the home repository as GitHub says it stands: export pull request #7, the workflow runs on
// its head, and its releases, newest first as GitHub lists them, with the tags that hold the merge.
type home struct {
	mu       sync.Mutex
	pull     map[string]any
	runs     []map[string]any
	releases []map[string]any
	holds    map[string]bool
	compared []string
}

var merged = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func (h *home) serve(t *testing.T) (*Publisher, *ghapptest.App) {
	t.Helper()
	app := ghapptest.NewApp(t, installation(exact, "selected", "queries"))
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	app.Handle("GET /repos/acme/queries/pulls/7", func(w http.ResponseWriter, _ *http.Request) { reply(w, h.pull) })
	app.Handle("GET /repos/acme/queries/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		runs := []map[string]any{}
		if r.URL.Query().Get("head_sha") == "head-sha" {
			runs = paged(r, h.runs)
		}
		reply(w, map[string]any{"total_count": len(h.runs), "workflow_runs": runs})
	})
	app.Handle("GET /repos/acme/queries/releases", func(w http.ResponseWriter, r *http.Request) { reply(w, paged(r, h.releases)) })
	app.Handle("GET /repos/acme/queries/compare/{basehead}", func(w http.ResponseWriter, r *http.Request) {
		base, tag, _ := strings.Cut(r.PathValue("basehead"), "...")
		h.mu.Lock()
		h.compared = append(h.compared, tag)
		h.mu.Unlock()
		status := "behind"
		if base == "merge-sha" && h.holds[tag] {
			status = "ahead"
		}
		reply(w, map[string]any{"status": status})
	})
	return &Publisher{App: app.App()}, app
}

func run(name, status, conclusion, url string, at time.Time) map[string]any {
	return map[string]any{"name": name, "status": status, "conclusion": conclusion, "html_url": url,
		"created_at": at.Format(time.RFC3339)}
}

func release(tag string, at time.Time, draft bool) map[string]any {
	return map[string]any{"tag_name": tag, "html_url": "https://github.com/acme/queries/releases/tag/" + tag,
		"published_at": at.Format(time.RFC3339), "draft": draft}
}

// An export's status is what its pull request says: open, merged or closed; its tests, the newest
// Test queries run on its head, pending while it runs; and, once merged, the first release since whose
// tag holds the merge commit. Each is read with a token carrying the status reads alone.
func TestAnExportsStatusIsItsPullRequestItsTestsAndTheFirstReleaseHoldingIt(t *testing.T) {
	h := &home{pull: map[string]any{"state": "open", "merged": false, "head": map[string]any{"sha": "head-sha"}},
		runs: []map[string]any{
			run("Test queries", "in_progress", "", "https://github.com/acme/queries/actions/runs/3", merged.Add(-time.Hour)),
			run("Lint", "completed", "failure", "https://github.com/acme/queries/actions/runs/4", merged),
			run("Test queries", "completed", "failure", "https://github.com/acme/queries/actions/runs/2", merged.Add(-2*time.Hour)),
		}}
	p, app := h.serve(t)
	ctx := context.Background()
	target := Target{Owner: "acme", Repo: "queries"}

	got, err := p.Status(ctx, target, 7)
	want := Status{State: "open", Head: "head-sha",
		Tests: TestRun{Conclusion: "pending", URL: "https://github.com/acme/queries/actions/runs/3"}}
	if err != nil || got != want {
		t.Errorf("an open pull request whose tests run = %+v, %v; want %+v", got, err, want)
	}
	if token := app.Mints()[len(app.Mints())-1]; !maps.Equal(token.Permissions, ghapp.StatusPermissions) ||
		!slices.Equal(token.Repositories, []string{"queries"}) {
		t.Errorf("the status was read with %v to %v; want %v to the home repository alone",
			token.Permissions, token.Repositories, ghapp.StatusPermissions)
	}

	h.pull = map[string]any{"state": "closed", "merged": true, "merge_commit_sha": "merge-sha",
		"merged_at": merged.Format(time.RFC3339), "head": map[string]any{"sha": "head-sha"}}
	h.runs[0] = run("Test queries", "completed", "success", "https://github.com/acme/queries/actions/runs/3", merged.Add(-time.Hour))
	h.releases = []map[string]any{release("v0.3.0", merged.Add(72*time.Hour), true), release("v0.2.0", merged.Add(48*time.Hour), false),
		release("v0.1.1", merged.Add(24*time.Hour), false), release("v0.1.0", merged.Add(-24*time.Hour), false)}
	h.holds = map[string]bool{"v0.2.0": true, "v0.3.0": true}
	got, err = p.Status(ctx, target, 7)
	want = Status{State: "merged", Head: "head-sha", MergeSHA: "merge-sha", MergedAt: merged,
		Tests:   TestRun{Conclusion: "success", URL: "https://github.com/acme/queries/actions/runs/3"},
		Release: Release{Tag: "v0.2.0", URL: "https://github.com/acme/queries/releases/tag/v0.2.0", PublishedAt: merged.Add(48 * time.Hour)}}
	if err != nil || got != want {
		t.Errorf("a merged pull request = %+v, %v; want %+v", got, err, want)
	}
	if !slices.Equal(h.compared, []string{"v0.1.1", "v0.2.0"}) {
		t.Errorf("compared the merge with %v; want each published release since it, oldest first, until one holds it", h.compared)
	}

	h.pull = map[string]any{"state": "closed", "merged": false, "head": map[string]any{"sha": "head-sha"}}
	if got, err := p.Status(ctx, target, 7); err != nil || got.State != "closed" || got.Release != (Release{}) {
		t.Errorf("a pull request closed unmerged = %+v, %v; want closed, in no release", got, err)
	}
}

// The release that carries an export is the first since its merge, however many came after: GitHub lists
// releases newest first a page at a time, and the oldest can be past the first page by the time anyone asks.
func TestTheFirstReleaseHoldingAnExportIsFoundPastTheFirstPage(t *testing.T) {
	h := &home{pull: map[string]any{"state": "closed", "merged": true, "merge_commit_sha": "merge-sha",
		"merged_at": merged.Format(time.RFC3339), "head": map[string]any{"sha": "head-sha"}}, holds: map[string]bool{}}
	for n := 149; n >= 0; n-- {
		tag := fmt.Sprintf("v0.%d.0", n)
		h.releases = append(h.releases, release(tag, merged.Add(time.Duration(n+1)*time.Hour), false))
		h.holds[tag] = true
	}
	p, _ := h.serve(t)

	got, err := p.Status(context.Background(), Target{Owner: "acme", Repo: "queries"}, 7)
	if err != nil || got.Release.Tag != "v0.0.0" {
		t.Errorf("the release holding the merge = %+v, %v; want v0.0.0, the first published since it", got.Release, err)
	}
}

// An export's tests are its newest Test queries run however many other runs came after it on the same
// head: once a release holds the export it is read no more, so a run missed then is missed for good.
func TestAnExportsTestRunIsFoundPastTheFirstPageOfRuns(t *testing.T) {
	h := &home{pull: map[string]any{"state": "open", "merged": false, "head": map[string]any{"sha": "head-sha"}}}
	for n := range 120 {
		h.runs = append(h.runs, run("Lint", "completed", "success", "https://github.com/acme/queries/actions/runs/1",
			merged.Add(time.Duration(200-n)*time.Minute)))
	}
	h.runs = append(h.runs, run("Test queries", "completed", "success", "https://github.com/acme/queries/actions/runs/2", merged))
	p, _ := h.serve(t)

	got, err := p.Status(context.Background(), Target{Owner: "acme", Repo: "queries"}, 7)
	if want := (TestRun{Conclusion: "success", URL: "https://github.com/acme/queries/actions/runs/2"}); err != nil || got.Tests != want {
		t.Errorf("the tests = %+v, %v; want %+v, past the first page of runs", got.Tests, err, want)
	}
}

// paged answers a list a page at a time, as GitHub does, by per_page (30 unless named) and page.
func paged(r *http.Request, all []map[string]any) []map[string]any {
	size, page := 30, 1
	if n, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil {
		size = n
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil {
		page = n
	}
	from := min((page-1)*size, len(all))
	return all[from:min(from+size, len(all))]
}
