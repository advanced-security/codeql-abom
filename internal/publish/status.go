package publish

import (
	"context"
	"fmt"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// TestsWorkflow is the workflow whose run on a pull request's head is the export's test result: the
// home repository's test.yml.
const TestsWorkflow = "Test queries"

// pageSize is GitHub's largest page; a list is read page by page until one comes back short.
const pageSize = 100

// TestRun is the newest run of TestsWorkflow on a head: its conclusion once it finishes, such as
// success or failure, and pending until then.
type TestRun struct {
	Conclusion string
	URL        string
}

// Release is a published release of the home repository.
type Release struct {
	Tag, URL    string
	PublishedAt time.Time
}

// Status is what became of an export's pull request. State is open, merged or closed, which is closed
// without merging; Release is the first release since the merge whose tag holds the merge commit, and
// empty until one does.
type Status struct {
	State    string
	Head     string
	MergeSHA string
	MergedAt time.Time
	Tests    TestRun
	Release  Release
}

// Status reads an export's pull request, its tests and the release that carries it, with a token
// holding ghapp.StatusPermissions to the home repository alone. ABOM merges, tags and releases nothing.
func (p *Publisher) Status(ctx context.Context, t Target, number int) (Status, error) {
	token, err := p.App.RepositoryTokenWith(ctx, t.Owner, t.Repo, ghapp.StatusPermissions)
	if err != nil {
		return Status{}, fmt.Errorf("minting the status token: %w", err)
	}
	c := func(path string, into any) error { return p.App.Do(ctx, http.MethodGet, path, token, nil, into) }
	repo := "/repos/" + neturl.PathEscape(t.Owner) + "/" + neturl.PathEscape(t.Repo)

	var pull struct {
		State    string    `json:"state"`
		Merged   bool      `json:"merged"`
		MergeSHA string    `json:"merge_commit_sha"`
		MergedAt time.Time `json:"merged_at"`
		Head     struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := c(repo+"/pulls/"+strconv.Itoa(number), &pull); err != nil {
		return Status{}, err
	}
	s := Status{State: pull.State, Head: pull.Head.SHA}
	if pull.Merged {
		s.State, s.MergeSHA, s.MergedAt = "merged", pull.MergeSHA, pull.MergedAt
	}
	type listedRun struct {
		Name       string    `json:"name"`
		Status     string    `json:"status"`
		Conclusion string    `json:"conclusion"`
		URL        string    `json:"html_url"`
		CreatedAt  time.Time `json:"created_at"`
	}
	var runs []listedRun
	for page := 1; ; page++ {
		var batch struct {
			Runs []listedRun `json:"workflow_runs"`
		}
		query := neturl.Values{"head_sha": {s.Head}, "per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}}
		if err := c(repo+"/actions/runs?"+query.Encode(), &batch); err != nil {
			return Status{}, err
		}
		runs = append(runs, batch.Runs...)
		if len(batch.Runs) < pageSize {
			break
		}
	}
	var newest time.Time
	for _, r := range runs {
		if r.Name != TestsWorkflow || !r.CreatedAt.After(newest) {
			continue
		}
		newest, s.Tests = r.CreatedAt, TestRun{Conclusion: r.Conclusion, URL: r.URL}
		if r.Status != "completed" {
			s.Tests.Conclusion = "pending"
		}
	}
	if s.State == "merged" {
		if s.Release, err = releaseHolding(c, repo, s.MergeSHA, s.MergedAt); err != nil {
			return Status{}, err
		}
	}
	return s, nil
}

// listedRelease is a release as GitHub lists one.
type listedRelease struct {
	Tag         string    `json:"tag_name"`
	URL         string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
}

// releaseHolding is the first release published since the merge whose tag holds the merge commit,
// asked of each release in turn, oldest first; none is the zero Release. Every page is read, since
// GitHub lists the newest first.
func releaseHolding(c func(path string, into any) error, repo, merge string, merged time.Time) (Release, error) {
	var listed []listedRelease
	for page := 1; ; page++ {
		var batch []listedRelease
		if err := c(fmt.Sprintf("%s/releases?per_page=%d&page=%d", repo, pageSize, page), &batch); err != nil {
			return Release{}, err
		}
		listed = append(listed, batch...)
		if len(batch) < pageSize {
			break
		}
	}
	slices.SortFunc(listed, func(a, b listedRelease) int { return a.PublishedAt.Compare(b.PublishedAt) })
	for _, r := range listed {
		if r.Draft || r.PublishedAt.Before(merged) {
			continue
		}
		var compared struct {
			Status string `json:"status"`
		}
		if err := c(repo+"/compare/"+neturl.PathEscape(merge)+"..."+neturl.PathEscape(r.Tag), &compared); err != nil {
			return Release{}, err
		}
		if compared.Status == "ahead" || compared.Status == "identical" {
			return Release{Tag: r.Tag, URL: r.URL, PublishedAt: r.PublishedAt}, nil
		}
	}
	return Release{}, nil
}
