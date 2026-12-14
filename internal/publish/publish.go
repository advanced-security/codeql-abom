// Package publish opens pull requests in the one repository ABOM's home App may write to, and refuses
// anything broader before a byte is written.
package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"unicode/utf8"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// Misinstalled is a home App GitHub reports installed somewhere other than exactly one repository
// with the permissions ghapp.HomeDiff accepts; failing to read the installations at all is not one.
type Misinstalled struct{ Reason string }

func (e *Misinstalled) Error() string { return e.Reason }

// Target is the one repository exports go to.
type Target struct {
	Owner, Repo string
}

func (t Target) String() string { return t.Owner + "/" + t.Repo }

// File is one path an export writes, relative to the repository root.
type File struct {
	Path    string
	Content []byte
}

// Export is one pull request: its branch, its title and body, and every file it writes.
type Export struct {
	Title, Body, Branch string
	Files               []File
}

// Publisher acts as the home App.
type Publisher struct {
	App *ghapp.App
}

// Target reads where the home App is installed and refuses unless it is exactly one repository with
// ghapp.HomePermissions, less any ghapp.HomeWhenApproved grant not approved yet. Read each time, so a
// widened installation is refused at the next export.
func (p *Publisher) Target(ctx context.Context) (Target, error) {
	sync := p.App.ReadInstallations(ctx)
	if sync.Unread != "" {
		return Target{}, fmt.Errorf("the home App's installations cannot be read: %s", sync.Unread)
	}
	active := sync.Installations[:0]
	for _, inst := range sync.Installations {
		if !inst.Suspended {
			active = append(active, inst)
		}
	}
	switch len(active) {
	case 0:
		return Target{}, &Misinstalled{"the home App is not installed; install it on the one repository queries are built in"}
	case 1:
	default:
		return Target{}, &Misinstalled{fmt.Sprintf("the home App is installed on %d accounts; it belongs to one organization",
			len(active))}
	}
	inst := active[0]
	switch {
	case inst.RepositorySelection != "selected":
		return Target{}, &Misinstalled{fmt.Sprintf("the home App is installed on every repository of %s; "+
			"choose only the repository queries are built in", inst.Owner)}
	case inst.RepositoriesUnread != "":
		return Target{}, fmt.Errorf("the home App's repositories cannot be read: %s", inst.RepositoriesUnread)
	case len(inst.Repositories) != 1:
		return Target{}, &Misinstalled{fmt.Sprintf("the home App is installed on %d repositories of %s; it may write to one only",
			len(inst.Repositories), inst.Owner)}
	}
	if wrong := ghapp.HomeDiff(inst.Permissions); len(wrong) > 0 {
		return Target{}, &Misinstalled{fmt.Sprintf("the home App's permissions differ: %s; it holds contents and "+
			"pull requests write, actions, metadata, members and Copilot requests read, and nothing else",
			strings.Join(wrong, "; "))}
	}
	return Target{Owner: inst.Owner, Repo: inst.Repositories[0]}, nil
}

// Opened is the pull request an export opened, or one already open from its branch, which is Reused.
type Opened struct {
	URL    string
	Number int
	Branch string
	Reused bool
}

// pullRequest is a pull request as GitHub lists or opens one.
type pullRequest struct {
	HTMLURL string `json:"html_url"`
	Number  int    `json:"number"`
}

// Open commits the export's files on the bundle's branch and opens a pull request from it; one already
// open from that branch answers without writing. Merging is yours to do.
func (p *Publisher) Open(ctx context.Context, t Target, e Export) (Opened, error) {
	for _, f := range e.Files {
		if !utf8.Valid(f.Content) {
			return Opened{}, fmt.Errorf("%s is not text, and an export writes text only", f.Path)
		}
	}
	token, err := p.App.RepositoryTokenWith(ctx, t.Owner, t.Repo, ghapp.ExportPermissions)
	if err != nil {
		return Opened{}, fmt.Errorf("minting the export's token: %w", err)
	}
	c := func(method, path string, body, into any) error {
		return p.App.Do(ctx, method, path, token, body, into)
	}
	repo := "/repos/" + neturl.PathEscape(t.Owner) + "/" + neturl.PathEscape(t.Repo)

	var open []pullRequest
	query := neturl.Values{"head": {t.Owner + ":" + e.Branch}, "state": {"open"}}
	if err := c(http.MethodGet, repo+"/pulls?"+query.Encode(), nil, &open); err != nil {
		return Opened{}, err
	}
	if len(open) > 0 {
		return Opened{URL: open[0].HTMLURL, Number: open[0].Number, Branch: e.Branch, Reused: true}, nil
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c(http.MethodGet, repo, nil, &meta); err != nil {
		return Opened{}, err
	}
	base := meta.DefaultBranch
	switch err := c(http.MethodGet, repo+"/git/ref/heads/"+ref(e.Branch), nil, nil); {
	case err == nil:
		// Named after the bundle, the branch holds these files from an export whose pull request
		// closed; its record names that export's decision, so this one's is committed on top.
		base = e.Branch
	case !errors.Is(err, ghapp.ErrNotFound):
		return Opened{}, err
	}
	if err := commit(c, repo, base, e); err != nil {
		return Opened{}, err
	}
	var pull pullRequest
	if err := c(http.MethodPost, repo+"/pulls",
		map[string]any{"title": e.Title, "head": e.Branch, "base": meta.DefaultBranch, "body": e.Body}, &pull); err != nil {
		return Opened{}, err
	}
	return Opened{URL: pull.HTMLURL, Number: pull.Number, Branch: e.Branch}, nil
}

// commit writes the export's files as one commit on top of base, and points the export's branch at
// it: made from base when base is another branch, moved forward when base is the branch itself.
func commit(c func(method, path string, body, into any) error, repo, base string, e Export) error {
	var head struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c(http.MethodGet, repo+"/git/ref/heads/"+ref(base), nil, &head); err != nil {
		return err
	}
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c(http.MethodGet, repo+"/git/commits/"+neturl.PathEscape(head.Object.SHA), nil, &commit); err != nil {
		return err
	}
	entries := make([]map[string]string, 0, len(e.Files))
	for _, f := range e.Files {
		entries = append(entries, map[string]string{"path": f.Path, "mode": "100644", "type": "blob", "content": string(f.Content)})
	}
	var tree, made struct {
		SHA string `json:"sha"`
	}
	if err := c(http.MethodPost, repo+"/git/trees",
		map[string]any{"base_tree": commit.Tree.SHA, "tree": entries}, &tree); err != nil {
		return err
	}
	if err := c(http.MethodPost, repo+"/git/commits",
		map[string]any{"message": e.Title, "tree": tree.SHA, "parents": []string{head.Object.SHA}}, &made); err != nil {
		return err
	}
	if base == e.Branch {
		return c(http.MethodPatch, repo+"/git/refs/heads/"+ref(e.Branch), map[string]any{"sha": made.SHA}, nil)
	}
	return c(http.MethodPost, repo+"/git/refs",
		map[string]any{"ref": "refs/heads/" + e.Branch, "sha": made.SHA}, nil)
}

// ref is branch as a path, each segment escaped: a branch is named after its query, and an unescaped
// "#" or "?" would end the path at another export's branch.
func ref(branch string) string {
	segments := strings.Split(branch, "/")
	for i, segment := range segments {
		segments[i] = neturl.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}
