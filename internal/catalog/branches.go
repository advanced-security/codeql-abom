package catalog

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// ProtectedBranches names the branches a repository protects, which decides whether a pull request
// check can *block* a merge or only comment on it.
//
// An empty result is a finding, not the same statement as never having asked; the caller records
// that it looked. `?protected=true` filters server-side so a repository with hundreds of branches
// does not cost pages of requests to answer a question about two.
func (c *Client) ProtectedBranches(ctx context.Context, repository string) ([]string, error) {
	owner, repo, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || repo == "" {
		return nil, fmt.Errorf("repository %q is not owner/name", repository)
	}

	next := fmt.Sprintf("%s/repos/%s/%s/branches?protected=true&per_page=%d",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), reposPerPage)

	type branch struct {
		Name string `json:"name"`
	}
	branches := []string{}
	err := eachPage(ctx, c, next, "branches for "+repository, func(page []branch) bool {
		for _, b := range page {
			if b.Name != "" {
				branches = append(branches, b.Name)
			}
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return branches, nil
}
