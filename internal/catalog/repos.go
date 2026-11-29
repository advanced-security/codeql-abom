package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// reposPerPage is the maximum GitHub allows: pages are the only lever on a 20,000 repository organization.
const reposPerPage = 100

// Repository is what the listing already tells us about a repository.
//
// DefaultBranch is empty when GitHub named none, as for a repository with no commits: "nobody
// said", never a stand-in for `main`, which would invent the fact the field carries.
type Repository struct {
	FullName      string
	DefaultBranch string
	HasWorkflows  *bool
	// HasActionsDir and HasRootAction are `.github/actions` and a root `action.yml|yaml`, read
	// beside the workflow tree. Nil is a route that cannot look inside a tree, never "no".
	HasActionsDir *bool
	HasRootAction *bool
	// Fork is nil where the answer did not say; Visibility is empty there.
	Fork       *bool
	Visibility string
	// CreatedAt and PushedAt are what a sorted read stops below. Zero means GitHub named none: a
	// repository created and never pushed, which the creation-ordered walk exists for.
	CreatedAt time.Time
	PushedAt  time.Time
	// Properties is what the organization administers about this repository, one entry per value.
	Properties []PropertyValue
	// PropertiesTruncated says the answer could not carry them all. Properties is then empty on
	// purpose: a partial dividing line puts a repository in the wrong unit.
	PropertiesTruncated bool
}

// restRepository is one entry of a REST repository listing.
type restRepository struct {
	FullName      string `json:"full_name"`
	Archived      bool   `json:"archived"`
	DefaultBranch string `json:"default_branch"`
	CreatedAt     string `json:"created_at"`
	PushedAt      string `json:"pushed_at"`
	Fork          *bool  `json:"fork"`
	Visibility    string `json:"visibility"`
}

// ListRepositories returns the non-archived repositories an account holds.
//
// An account is an organization or a person, on different endpoints that answer 404 for the wrong
// one. An organization is tried first: one asked through the user endpoint gets the wrong list, not an error.
func (c *Client) ListRepositories(ctx context.Context, account string) ([]Repository, error) {
	if account == "" || strings.ContainsAny(account, "/?#") {
		return nil, fmt.Errorf("account %q is not a valid name", account)
	}

	repos, err := c.listRepositoriesFrom(ctx, fmt.Sprintf("%s/orgs/%s/repos?per_page=%d&type=all",
		c.baseURL, url.PathEscape(account), reposPerPage), account)
	if err == nil {
		return repos, nil
	}
	if !errors.Is(err, ghapp.ErrNotFound) {
		return nil, err
	}
	// Not an organization. `type=all` is not a parameter the user endpoint takes.
	return c.listRepositoriesFrom(ctx, fmt.Sprintf("%s/users/%s/repos?per_page=%d",
		c.baseURL, url.PathEscape(account), reposPerPage), account)
}

func (c *Client) listRepositoriesFrom(
	ctx context.Context, next, account string,
) ([]Repository, error) {
	var repos []Repository
	err := eachPage(ctx, c, next, "repository page for "+account, func(page []restRepository) bool {
		for _, r := range page {
			// An archived repository cannot take a version bump, so counting it would overstate remediation.
			if r.Archived || r.FullName == "" {
				continue
			}
			repos = append(repos, Repository{FullName: r.FullName, DefaultBranch: r.DefaultBranch})
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return repos, nil
}

func workflowFiles(raw json.RawMessage) *bool {
	if len(raw) == 0 {
		return nil
	}
	found := false
	if string(raw) == "null" {
		return &found
	}
	var tree struct {
		Kind    string `json:"__typename"`
		Entries *[]struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil || tree.Kind == "" {
		return nil
	}
	if tree.Kind != "Tree" {
		return &found
	}
	if tree.Entries == nil {
		return nil
	}
	for _, entry := range *tree.Entries {
		name := strings.ToLower(entry.Name)
		if entry.Type == "blob" && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			found = true
			break
		}
	}
	return &found
}

// pathPresent reads one `object(expression:)` lookup: null is a path that is not there, and an
// absent field is a query that did not ask.
func pathPresent(raw json.RawMessage) *bool {
	if len(raw) == 0 {
		return nil
	}
	found := false
	if string(raw) == "null" {
		return &found
	}
	var object struct {
		Kind string `json:"__typename"`
	}
	if err := json.Unmarshal(raw, &object); err != nil || object.Kind == "" {
		return nil
	}
	found = true
	return &found
}

// anyPresent is yes if either lookup found its path, and unknown only if neither was asked.
func anyPresent(a, b *bool) *bool {
	switch {
	case a != nil && *a:
		return a
	case b != nil && *b:
		return b
	case a != nil:
		return a
	}
	return b
}
