package simgithub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// org is the index of the organization under study owner names, or false for any other account.
func (s *Server) org(owner string) (int, bool) {
	i := slices.IndexFunc(s.World.Orgs(), func(o string) bool { return strings.EqualFold(o, owner) })
	return i, i >= 0
}

// installationID is the App's installation on an organization under study, and 0 for any other account.
func (s *Server) installationID(owner string) int64 {
	if i, ok := s.org(owner); ok {
		return int64(100 + i)
	}
	return 0
}

// installed is the organization an installation is on, or false for none the App has.
func (s *Server) installed(id int64) (string, bool) {
	orgs := s.World.Orgs()
	if i := id - 100; i >= 0 && i < int64(len(orgs)) {
		return orgs[i], true
	}
	return "", false
}

// visible says whether c may read r: anyone a public repository, and only a token of its organization's
// installation a private or internal one, and then only where the token is not confined elsewhere.
func (s *Server) visible(c caller, r *synthetic.Repo) bool {
	if r.Visibility == "public" {
		return true
	}
	if c.grant == nil || c.grant.installation != s.installationID(r.Owner) {
		return false
	}
	return c.grant.repos == nil || c.grant.repos[strings.ToLower(r.FullName())]
}

// repo is the repository a request names, answering 404 as GitHub does for one the caller may not see.
func (s *Server) repo(w http.ResponseWriter, r *http.Request, c caller) (*synthetic.Repo, bool) {
	name := r.PathValue("owner") + "/" + strings.TrimSuffix(r.PathValue("repo"), ".git")
	repo, ok := s.World.Repo(name)
	if !ok || !s.visible(c, repo) {
		answer(w, http.StatusNotFound, "Not Found")
		return nil, false
	}
	return repo, true
}

// origin is the scheme and host a request reached the simulator at, which every URL it answers names.
func origin(r *http.Request) string {
	if r.TLS != nil {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// repoJSON is a repository as GitHub's REST API answers c, as of now: its own organization's
// installation is shown whether code scanning is licensed there, and nobody else is.
func (s *Server) repoJSON(r *synthetic.Repo, origin string, c caller) map[string]any {
	times := r.Times()
	head := synthetic.Head(times, s.Now())
	var pushed any
	if head >= 0 {
		pushed = times[head].UTC().Format(time.RFC3339)
	}
	ownerType := "Organization"
	out := map[string]any{
		"id": r.ID, "node_id": "R_" + strconv.FormatInt(r.ID, 10), "name": r.Name, "full_name": r.FullName(),
		"owner":   map[string]any{"login": r.Owner, "id": r.OwnerID, "type": ownerType},
		"private": r.Visibility != "public", "visibility": r.Visibility, "archived": r.Archived, "fork": r.Fork,
		"default_branch": "main", "created_at": r.Created.UTC().Format(time.RFC3339), "pushed_at": pushed,
		"updated_at": pushed, "html_url": origin + "/" + r.FullName(), "clone_url": origin + "/" + r.FullName() + ".git",
	}
	if r.Visibility != "public" && c.grant != nil && c.grant.installation == s.installationID(r.Owner) {
		status := map[bool]string{true: "enabled", false: "disabled"}[r.CodeSecurity]
		out["security_and_analysis"] = map[string]any{"code_security": map[string]any{"status": status},
			"advanced_security": map[string]any{"status": status}}
	}
	return out
}

func (s *Server) app(w http.ResponseWriter, _ *http.Request, c caller) {
	if !c.app {
		answer(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": AppID, "slug": AppSlug, "client_id": AppClientID,
		"name": "ABOM simulation", "owner": map[string]any{"login": s.World.Orgs()[0], "type": "Organization"}})
}

// crawlGrant is every permission ABOM's App asks for, granted.
var crawlGrant = map[string]string{"metadata": "read", "contents": "read", "security_events": "read",
	"organization_custom_properties": "read", "actions": "read", "organization_administration": "read",
	"administration": "read", "members": "read", "organization_copilot_requests": "read"}

func (s *Server) installations(w http.ResponseWriter, r *http.Request, c caller) {
	if !c.app {
		answer(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
		return
	}
	var all []map[string]any
	for _, org := range s.World.Orgs() {
		id, _ := s.World.OwnerID(org)
		all = append(all, map[string]any{"id": s.installationID(org), "app_id": AppID,
			"account":              map[string]any{"login": org, "id": id, "type": "Organization"},
			"repository_selection": "all", "permissions": crawlGrant, "suspended_at": nil})
	}
	page(w, r, all, nil)
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request, c caller) {
	if !c.app {
		answer(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	org, ok := s.installed(id)
	if err != nil || !ok {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	var body struct {
		Permissions  map[string]string `json:"permissions"`
		Repositories []string          `json:"repositories"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			answer(w, http.StatusBadRequest, "Problems parsing JSON")
			return
		}
	}
	var repos []string
	for _, name := range body.Repositories {
		full := name
		if !strings.Contains(name, "/") {
			full = org + "/" + name
		}
		repo, ok := s.World.Repo(full)
		if !ok || !strings.EqualFold(repo.Owner, org) {
			answer(w, http.StatusUnprocessableEntity,
				"There is at least one repository that does not exist or is not accessible to the parent installation.")
			return
		}
		repos = append(repos, repo.FullName())
	}
	token, g := s.tokens.mint(id, repos, s.wall())
	selection := "all"
	if len(repos) > 0 {
		selection = "selected"
	}
	perms := body.Permissions
	if perms == nil {
		perms = crawlGrant
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": token, "expires_at": g.expires.UTC().Format(time.RFC3339),
		"permissions": perms, "repository_selection": selection})
}

func (s *Server) revokeToken(w http.ResponseWriter, _ *http.Request, c caller) {
	if c.grant == nil {
		answer(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	s.tokens.revoke(c.token)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) installationRepositories(w http.ResponseWriter, r *http.Request, c caller) {
	if c.grant == nil {
		answer(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	org, _ := s.installed(c.grant.installation)
	repos := s.World.Repositories(org)
	page(w, r, repos, func(items []*synthetic.Repo) any {
		out := make([]map[string]any, 0, len(items))
		for _, repo := range items {
			out = append(out, s.repoJSON(repo, origin(r), c))
		}
		return map[string]any{"total_count": len(repos), "repository_selection": "all", "repositories": out}
	})
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request, c caller) {
	owner := r.PathValue("owner")
	if _, ok := s.World.OwnerID(owner); !ok {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	field := "pushed"
	if r.URL.Query().Get("sort") == "created" {
		field = "created"
	}
	page(w, r, s.listFor(c, owner, field), func(items []*synthetic.Repo) any {
		out := make([]map[string]any, 0, len(items))
		for _, repo := range items {
			out = append(out, s.repoJSON(repo, origin(r), c))
		}
		return out
	})
}

// page answers one page of items as GitHub pages a list, naming the next in a Link header.
func page[T any](w http.ResponseWriter, r *http.Request, items []T, shape func([]T) any) {
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per < 1 || per > 100 {
		per = 30
	}
	n, _ := strconv.Atoi(q.Get("page"))
	n = max(1, n)
	// Past the end before multiplying, so a page number near the largest int cannot overflow to a place
	// before the first.
	from := len(items)
	if n-1 < len(items)/per+1 {
		from = min(len(items), (n-1)*per)
	}
	to := min(len(items), from+per)
	if to < len(items) {
		next := *r.URL
		q.Set("page", strconv.Itoa(n+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, origin(r), next.RequestURI()))
	}
	if shape == nil {
		writeJSON(w, http.StatusOK, items[from:to])
		return
	}
	writeJSON(w, http.StatusOK, shape(items[from:to]))
}

func (s *Server) repository(w http.ResponseWriter, r *http.Request, c caller) {
	if repo, ok := s.repo(w, r, c); ok {
		writeJSON(w, http.StatusOK, s.repoJSON(repo, origin(r), c))
	}
}

func (s *Server) empty(w http.ResponseWriter, r *http.Request, c caller) {
	if _, ok := s.World.OwnerID(r.PathValue("owner")); !ok {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) repoEmpty(w http.ResponseWriter, r *http.Request, c caller) {
	if _, ok := s.repo(w, r, c); ok {
		writeJSON(w, http.StatusOK, []any{})
	}
}

// resolveRef is the commit a ref names in repo now: a branch, a tag, HEAD, or a commit it holds by
// whole or abbreviated id. Commits made after now are not there yet.
func (s *Server) resolveRef(repo *synthetic.Repo, ref string) (int, *history, bool) {
	h := s.cache.get(repo)
	head := synthetic.Head(h.times, s.Now())
	if h.err != nil || head < 0 {
		return 0, h, false
	}
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
	if ref == "HEAD" || ref == "main" {
		return head, h, true
	}
	if idx, ok := repo.Tags()[ref]; ok && idx <= head {
		return idx, h, true
	}
	if len(ref) >= 7 && len(ref) <= 40 && strings.Trim(ref, "0123456789abcdef") == "" {
		for i := head; i >= 0; i-- {
			if strings.HasPrefix(h.ids[i], ref) {
				return i, h, true
			}
		}
	}
	return 0, h, false
}

func (s *Server) commit(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	i, h, ok := s.resolveRef(repo, ref)
	if !ok {
		answer(w, http.StatusUnprocessableEntity, "No commit found for SHA: "+ref)
		return
	}
	at := h.times[i].UTC().Format(time.RFC3339)
	writeJSON(w, http.StatusOK, map[string]any{"sha": h.ids[i], "commit": map[string]any{
		"tree": map[string]any{"sha": h.trees[i]}, "message": h.rendered[i].Message,
		"committer": map[string]any{"date": at}, "author": map[string]any{"date": at}}})
}

func (s *Server) tree(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	h := s.cache.get(repo)
	head := synthetic.Head(h.times, s.Now())
	for i := head; i >= 0; i-- {
		if h.ids[i] != sha && h.trees[i] != sha {
			continue
		}
		t := synthetic.BuildTree(h.rendered[i].Files)
		entries := make([]map[string]any, 0, len(t.Entries))
		for _, e := range t.Entries {
			if r.URL.Query().Get("recursive") == "" && strings.Contains(e.Path, "/") {
				continue
			}
			entries = append(entries, map[string]any{"path": e.Path, "mode": e.Mode, "type": e.Type, "sha": e.SHA})
		}
		writeJSON(w, http.StatusOK, map[string]any{"sha": t.SHA, "tree": entries, "truncated": false})
		return
	}
	answer(w, http.StatusNotFound, "Not Found")
}

func (s *Server) compare(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return
	}
	spec, err := url.PathUnescape(r.PathValue("spec"))
	base, headRef, found := strings.Cut(spec, "...")
	if err != nil || !found {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	b, _, okBase := s.resolveRef(repo, base)
	hd, _, okHead := s.resolveRef(repo, headRef)
	if !okBase || !okHead {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	status := "identical"
	switch {
	case hd > b:
		status = "ahead"
	case hd < b:
		status = "behind"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status, "ahead_by": max(0, hd-b), "behind_by": max(0, b-hd),
		"total_commits": max(0, hd-b)})
}

// advisories answers that no advisory names what a world's workflows use: none has been published.
func (s *Server) advisories(w http.ResponseWriter, r *http.Request, _ caller) {
	if r.URL.Query().Get("ecosystem") != "actions" {
		s.refuse(r)
		answer(w, http.StatusNotFound, "Not Found: the ABOM simulator answers advisories for the actions ecosystem alone")
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}
