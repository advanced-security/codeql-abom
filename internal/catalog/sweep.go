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

// Route names which API answered a read, recorded rather than inferred so a figure is attributable
// to the route that produced it.
const (
	RouteGraphQL = "graphql"
	RouteREST    = "rest"
)

// Ordering fields, spelled as GraphQL's enum and translated for REST.
const (
	orderPushed  = "PUSHED_AT"
	orderCreated = "CREATED_AT"
)

// reposPerGraphQLPage is GitHub's ceiling on `first`; asking for more is an error, not a larger page.
const reposPerGraphQLPage = 100

// Marks are the high-water instants a sorted read stops below. They only move forward: a read that
// found nothing carries the zero time, and letting it win would turn the next early stop into a full walk.
type Marks struct {
	HighCreated time.Time `json:"highCreated,omitzero"`
	HighPushed  time.Time `json:"highPushed,omitzero"`
}

// Empty reports that nothing has been established about this account: with no marks there is
// nothing to stop at, so the read is a full listing.
func (m Marks) Empty() bool { return m.HighCreated.IsZero() && m.HighPushed.IsZero() }

// bound is where a walk over one ordering field stops. A dimension with no mark of its own borrows
// the other's, or an unbounded walk beside a bounded one spends a full listing on half a question.
func (m Marks) bound(field string) time.Time {
	own, other := m.HighPushed, m.HighCreated
	if field == orderCreated {
		own, other = m.HighCreated, m.HighPushed
	}
	if own.IsZero() {
		return other
	}
	return own
}

// Listing is one read of one account, with what it cost a reader the right to conclude.
type Listing struct {
	Repositories []Repository `json:"repositories,omitempty"`
	Route        string       `json:"route"`
	// Full is true only when every page was read: only a full listing can establish that a repository is gone.
	Full bool `json:"full"`
	// Fallback says why the preferred route did not answer. Empty when it did.
	Fallback string `json:"fallback,omitempty"`
	// Pages is how many round trips the read took.
	Pages int `json:"pages"`
	// PropertiesRead is false when custom property values are unknown rather than known empty.
	PropertiesRead bool `json:"propertiesRead"`
	// PropertiesUnread says why, when they were not.
	PropertiesUnread string `json:"propertiesUnread,omitempty"`
	Marks            Marks  `json:"marks"`
}

// ListAll reads every page of an account. It is the only read that can establish absence.
func (c *Client) ListAll(ctx context.Context, account string) (Listing, error) {
	return c.read(ctx, account, Marks{})
}

// Sweep reads only what moved since the given marks, in two ordered walks: a repository can be
// created and never pushed, and a push to an old one is never reached by creation order.
func (c *Client) Sweep(ctx context.Context, account string, since Marks) (Listing, error) {
	return c.read(ctx, account, since)
}

// read runs the preferred route and falls back to the other, unless the operator pinned one.
func (c *Client) read(ctx context.Context, account string, since Marks) (Listing, error) {
	if account == "" || strings.ContainsAny(account, "/?#") {
		return Listing{}, fmt.Errorf("account %q is not a valid name", account)
	}
	if c.Route == RouteREST {
		return c.readREST(ctx, account, since)
	}

	listing, err := c.readGraphQL(ctx, account, since)
	if err == nil {
		return listing, nil
	}
	// Pinned to GraphQL, the operator wants the failure, not an answer from a budget they did not choose.
	if c.Route == RouteGraphQL {
		return Listing{}, err
	}
	listing, restErr := c.readREST(ctx, account, since)
	if restErr != nil {
		return Listing{}, fmt.Errorf("%w (GraphQL first said: %v)", restErr, err)
	}
	listing.Fallback = err.Error()
	return listing, nil
}

// readGraphQL answers both questions over the preferred route, property values riding on the same pages.
func (c *Client) readGraphQL(ctx context.Context, account string, since Marks) (Listing, error) {
	listing, err := readVia(RouteGraphQL, since,
		func(field string, bound time.Time) ([]Repository, Marks, int, error) {
			return c.walkGraphQL(ctx, account, field, bound)
		})
	if err != nil {
		return Listing{}, err
	}
	listing.PropertiesRead = true
	return listing, nil
}

// readREST answers both questions over the fallback route; properties cost it a second, paged walk.
func (c *Client) readREST(ctx context.Context, account string, since Marks) (Listing, error) {
	listing, err := readVia(RouteREST, since,
		func(field string, bound time.Time) ([]Repository, Marks, int, error) {
			return c.walkREST(ctx, account, field, bound)
		})
	if err != nil {
		return Listing{}, err
	}
	listing.PropertiesRead, listing.PropertiesUnread = c.attachRESTProperties(
		ctx, account, listing.Repositories)
	return listing, nil
}

// walk is one ordered pass over an account, stopping below bound. A zero bound reads everything.
type walk func(field string, bound time.Time) ([]Repository, Marks, int, error)

// readVia runs the walks one route needs, so both routes answer the same questions in the same
// order. The route is passed in because a fallback runs with none pinned and would label REST's
// answer as GraphQL's.
func readVia(route string, since Marks, w walk) (Listing, error) {
	listing := Listing{Route: route, Full: since.Empty()}

	if listing.Full {
		repos, marks, pages, err := w(orderPushed, time.Time{})
		if err != nil {
			return Listing{}, err
		}
		listing.Repositories, listing.Marks, listing.Pages = repos, marks, pages
		return listing, nil
	}

	moved, movedMarks, movedPages, err := w(orderPushed, since.bound(orderPushed))
	if err != nil {
		return Listing{}, err
	}
	created, createdMarks, createdPages, err := w(orderCreated, since.bound(orderCreated))
	if err != nil {
		return Listing{}, err
	}
	listing.Repositories = mergeByName(moved, created)
	listing.Marks = Marks{HighCreated: createdMarks.HighCreated, HighPushed: movedMarks.HighPushed}
	listing.Pages = movedPages + createdPages
	return listing, nil
}

// mergeByName joins two prefixes, keeping the first sighting: a repository both pushed and created
// since the last read is in both walks and is one repository.
func mergeByName(first, second []Repository) []Repository {
	seen := make(map[string]struct{}, len(first)+len(second))
	out := make([]Repository, 0, len(first)+len(second))
	for _, group := range [][]Repository{first, second} {
		for _, r := range group {
			if _, dup := seen[r.FullName]; dup {
				continue
			}
			seen[r.FullName] = struct{}{}
			out = append(out, r)
		}
	}
	return out
}

// repositoriesQuery reads one page of an account's repositories in a chosen order.
//
// `repositoryOwner` answers for an organization or a person alike, where REST answers the wrong
// list for the wrong endpoint. `rateLimit` rides along so the price is GitHub's figure, not ours.
const repositoriesQuery = `
query($login:String!,$after:String,$field:RepositoryOrderField!,$first:Int!,$properties:Int!){
  rateLimit{cost remaining limit resetAt}
  repositoryOwner(login:$login){
    repositories(first:$first,after:$after,orderBy:{field:$field,direction:DESC}){
      pageInfo{hasNextPage endCursor}
      nodes{
        nameWithOwner isArchived isFork visibility createdAt pushedAt defaultBranchRef{name}
				workflowTree:object(expression:"HEAD:.github/workflows"){__typename ... on Tree{entries{name type}}}
        actionsDir:object(expression:"HEAD:.github/actions"){__typename}
        actionYml:object(expression:"HEAD:action.yml"){__typename}
        actionYaml:object(expression:"HEAD:action.yaml"){__typename}
        repositoryCustomPropertyValues(first:$properties){totalCount nodes{propertyName value}}
      }
    }
  }
}`

// walkGraphQL pages through an account in the given order, stopping below bound.
func (c *Client) walkGraphQL(
	ctx context.Context, account, field string, bound time.Time,
) ([]Repository, Marks, int, error) {
	var (
		repos  []Repository
		marks  Marks
		cursor string
		pages  int
	)
	for {
		var page struct {
			RepositoryOwner *struct {
				Repositories struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []struct {
						NameWithOwner    string          `json:"nameWithOwner"`
						IsArchived       bool            `json:"isArchived"`
						IsFork           *bool           `json:"isFork"`
						Visibility       string          `json:"visibility"`
						CreatedAt        string          `json:"createdAt"`
						PushedAt         string          `json:"pushedAt"`
						WorkflowTree     json.RawMessage `json:"workflowTree"`
						ActionsDir       json.RawMessage `json:"actionsDir"`
						ActionYml        json.RawMessage `json:"actionYml"`
						ActionYaml       json.RawMessage `json:"actionYaml"`
						DefaultBranchRef *struct {
							Name string `json:"name"`
						} `json:"defaultBranchRef"`
						Properties struct {
							TotalCount int            `json:"totalCount"`
							Nodes      []propertyNode `json:"nodes"`
						} `json:"repositoryCustomPropertyValues"`
					} `json:"nodes"`
				} `json:"repositories"`
			} `json:"repositoryOwner"`
		}
		vars := map[string]any{
			"login": account, "field": field,
			"first": reposPerGraphQLPage, "properties": maxRepositoryProperties,
		}
		if cursor != "" {
			vars["after"] = cursor
		}
		if err := c.graphQL(ctx, repositoriesQuery, vars, &page); err != nil {
			return nil, Marks{}, pages, err
		}
		pages++
		if page.RepositoryOwner == nil {
			return nil, Marks{}, pages, fmt.Errorf("%s: %w", account, ghapp.ErrNotFound)
		}

		for _, node := range page.RepositoryOwner.Repositories.Nodes {
			repo := Repository{
				FullName:   node.NameWithOwner,
				CreatedAt:  parseTimestamp(node.CreatedAt),
				PushedAt:   parseTimestamp(node.PushedAt),
				Fork:       node.IsFork,
				Visibility: node.Visibility,
			}
			if node.DefaultBranchRef != nil {
				repo.DefaultBranch = node.DefaultBranchRef.Name
			}
			repo.HasWorkflows = workflowFiles(node.WorkflowTree)
			repo.HasActionsDir = pathPresent(node.ActionsDir)
			repo.HasRootAction = anyPresent(pathPresent(node.ActionYml), pathPresent(node.ActionYaml))
			// Kept whole or not at all: half the values would read as a deliberate placement.
			if node.Properties.TotalCount > len(node.Properties.Nodes) {
				repo.PropertiesTruncated = true
			} else {
				for _, p := range node.Properties.Nodes {
					repo.Properties = append(repo.Properties, p.values()...)
				}
			}
			if stop := absorb(&repos, &marks, repo, node.IsArchived, field, bound); stop {
				return repos, marks, pages, nil
			}
		}

		info := page.RepositoryOwner.Repositories.PageInfo
		if !info.HasNextPage || info.EndCursor == "" {
			return repos, marks, pages, nil
		}
		cursor = info.EndCursor
	}
}

// walkREST does the same over the fallback route, which GitHub sorts with the same two orderings.
func (c *Client) walkREST(
	ctx context.Context, account, field string, bound time.Time,
) ([]Repository, Marks, int, error) {
	sort := "pushed"
	if field == orderCreated {
		sort = "created"
	}
	next := fmt.Sprintf("%s/orgs/%s/repos?per_page=%d&type=all&sort=%s&direction=desc",
		c.baseURL, url.PathEscape(account), reposPerPage, sort)

	repos, marks, pages, err := c.walkRESTFrom(ctx, next, account, field, bound)
	if err == nil {
		return repos, marks, pages, nil
	}
	if !errors.Is(err, ghapp.ErrNotFound) {
		return nil, Marks{}, pages, err
	}
	// Not an organization. `type=all` is not a parameter the user endpoint takes.
	return c.walkRESTFrom(ctx, fmt.Sprintf("%s/users/%s/repos?per_page=%d&sort=%s&direction=desc",
		c.baseURL, url.PathEscape(account), reposPerPage, sort), account, field, bound)
}

func (c *Client) walkRESTFrom(
	ctx context.Context, next, account, field string, bound time.Time,
) ([]Repository, Marks, int, error) {
	var (
		repos []Repository
		marks Marks
		pages int
	)
	err := eachPage(ctx, c, next, "repository page for "+account, func(page []restRepository) bool {
		pages++
		for _, r := range page {
			repo := Repository{
				FullName:      r.FullName,
				DefaultBranch: r.DefaultBranch,
				CreatedAt:     parseTimestamp(r.CreatedAt),
				PushedAt:      parseTimestamp(r.PushedAt),
				Fork:          r.Fork,
				Visibility:    r.Visibility,
			}
			if absorb(&repos, &marks, repo, r.Archived, field, bound) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, Marks{}, pages, err
	}
	return repos, marks, pages, nil
}

// absorb takes one repository from a walk, reporting whether the walk has reached the mark.
//
// The marks move for every repository seen, archived ones included: skipping an archived
// repository's timestamp would stop below it again on every later run.
func absorb(repos *[]Repository, marks *Marks, repo Repository, archived bool, field string, bound time.Time) bool {
	if repo.FullName == "" {
		return false
	}
	// Ordered descending, so the first value at or below the mark ends the walk.
	if !bound.IsZero() && !ordering(repo, field).After(bound) {
		return true
	}
	if repo.CreatedAt.After(marks.HighCreated) {
		marks.HighCreated = repo.CreatedAt
	}
	if repo.PushedAt.After(marks.HighPushed) {
		marks.HighPushed = repo.PushedAt
	}
	// An archived repository cannot take a version bump, so counting it would overstate remediation.
	if archived {
		return false
	}
	*repos = append(*repos, repo)
	return false
}

// ordering picks the field a walk is sorted by.
func ordering(r Repository, field string) time.Time {
	if field == orderCreated {
		return r.CreatedAt
	}
	return r.PushedAt
}

// parseTimestamp reads one of GitHub's instants, answering the zero time for a repository that has
// none: one with no commits has never been pushed, and year one would be a fabrication.
func parseTimestamp(v string) time.Time {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}
