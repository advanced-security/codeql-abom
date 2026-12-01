package simgithub

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// The two operations the simulator answers: a page of an account's repositories, and where a batch
// of references point. Anything else is refused by name.
var (
	listingQuery = regexp.MustCompile(`repositoryOwner\(login:\$login\)\{\s*repositories\(first:\$first,after:\$after,orderBy:\{field:\$field,direction:DESC\}\)`)
	refsBlock    = regexp.MustCompile(`(?m)^(r\d+): repository\(owner: \$(o\d+), name: \$(n\d+)\) \{ (.*) \}$`)
	refField     = regexp.MustCompile(`(\w+): ref\(qualifiedName: \$(\w+)\) \{ target \{ \.\.\.peel \} \}`)
	objectField  = regexp.MustCompile(`(\w+): object\(expression: \$(\w+)\) \{ \.\.\.peel \}`)
)

func (s *Server) graphql(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		answer(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	limit, _ := strconv.Atoi(w.Header().Get("X-RateLimit-Limit"))
	remaining, _ := strconv.Atoi(w.Header().Get("X-RateLimit-Remaining"))
	reset, _ := strconv.ParseInt(w.Header().Get("X-RateLimit-Reset"), 10, 64)
	rate := map[string]any{"cost": 1, "remaining": remaining, "limit": limit,
		"resetAt": time.Unix(reset, 0).UTC().Format(time.RFC3339)}
	switch {
	case listingQuery.MatchString(req.Query):
		var vars struct {
			Login string `json:"login"`
			After string `json:"after"`
			Field string `json:"field"`
			First int    `json:"first"`
		}
		_ = json.Unmarshal(req.Variables, &vars)
		owner := s.listingPage(r, c, vars.Login, vars.Field, vars.After, vars.First)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"rateLimit": rate, "repositoryOwner": owner}})
	case strings.Contains(req.Query, "fragment peel on GitObject") && refsBlock.MatchString(req.Query):
		var vars map[string]string
		_ = json.Unmarshal(req.Variables, &vars)
		data, errs := s.refs(c, req.Query, vars)
		data["rateLimit"] = rate
		body := map[string]any{"data": data}
		if len(errs) > 0 {
			body["errors"] = errs
		}
		writeJSON(w, http.StatusOK, body)
	default:
		s.refuse(r)
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]any{{"type": "UNSUPPORTED",
			"message": "the ABOM simulator does not answer this GraphQL query"}}})
	}
}

// listingPage is one page of an account's repositories, newest first by field, or nil for an account
// the world does not hold.
func (s *Server) listingPage(r *http.Request, c caller, login, field, after string, first int) any {
	if _, ok := s.World.OwnerID(login); !ok {
		return nil
	}
	order := "pushed"
	if field == "CREATED_AT" {
		order = "created"
	}
	visible := s.listFor(c, login, order)
	from := 0
	// A cursor that does not decode, or decodes to a place before the first, lists from the start.
	if raw, err := base64.StdEncoding.DecodeString(after); err == nil {
		if n, err := strconv.Atoi(strings.TrimPrefix(string(raw), "cursor:")); err == nil && n > 0 {
			from = n
		}
	}
	first = min(max(first, 1), 100)
	from = min(from, len(visible))
	to := min(len(visible), from+first)
	now := s.Now()
	nodes := make([]map[string]any, 0, to-from)
	for _, repo := range visible[from:to] {
		times := repo.Times()
		head := synthetic.Head(times, now)
		node := map[string]any{"nameWithOwner": repo.FullName(), "isArchived": repo.Archived, "isFork": repo.Fork,
			"visibility": strings.ToUpper(repo.Visibility), "createdAt": repo.Created.UTC().Format(time.RFC3339),
			"pushedAt": nil, "defaultBranchRef": nil, "workflowTree": nil, "actionsDir": nil, "actionYml": nil,
			"actionYaml": nil, "repositoryCustomPropertyValues": map[string]any{"totalCount": 0, "nodes": []any{}}}
		if head >= 0 {
			layout := repo.LayoutAt(head)
			node["pushedAt"] = times[head].UTC().Format(time.RFC3339)
			node["defaultBranchRef"] = map[string]any{"name": "main"}
			if len(layout.Workflows) > 0 {
				entries := make([]map[string]any, 0, len(layout.Workflows))
				for _, name := range layout.Workflows {
					entries = append(entries, map[string]any{"name": name, "type": "blob"})
				}
				node["workflowTree"] = map[string]any{"__typename": "Tree", "entries": entries}
			}
			if layout.ActionsDir {
				node["actionsDir"] = map[string]any{"__typename": "Tree"}
			}
			if layout.RootAction {
				node["actionYml"] = map[string]any{"__typename": "Blob"}
			}
		}
		nodes = append(nodes, node)
	}
	end := base64.StdEncoding.EncodeToString([]byte("cursor:" + strconv.Itoa(to)))
	return map[string]any{"repositories": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": to < len(visible), "endCursor": end}, "nodes": nodes}}
}

// refs answers where each reference a batch names points, in the shape catalog.ResolveRefs asks.
func (s *Server) refs(c caller, query string, vars map[string]string) (map[string]any, []map[string]any) {
	data := map[string]any{}
	var errs []map[string]any
	for _, m := range refsBlock.FindAllStringSubmatch(query, -1) {
		alias, owner, name, fields := m[1], vars[m[2]], vars[m[3]], m[4]
		repo, ok := s.World.Repo(owner + "/" + name)
		if !ok || !s.visible(c, repo) {
			data[alias] = nil
			errs = append(errs, map[string]any{"type": "NOT_FOUND", "path": []any{alias},
				"message": "Could not resolve to a Repository with the name '" + owner + "/" + name + "'."})
			continue
		}
		answers := map[string]any{}
		commit := func(ref string) any {
			i, h, ok := s.resolveRef(repo, ref)
			if !ok {
				return nil
			}
			return map[string]any{"__typename": "Commit", "oid": h.ids[i]}
		}
		if strings.Contains(fields, "d: defaultBranchRef") {
			if target := commit("HEAD"); target != nil {
				answers["d"] = map[string]any{"target": target}
			} else {
				answers["d"] = nil
			}
		}
		for _, f := range refField.FindAllStringSubmatch(fields, -1) {
			qualified := vars[f[2]]
			var target any
			if strings.HasPrefix(qualified, "refs/heads/") && strings.TrimPrefix(qualified, "refs/heads/") == "main" {
				target = commit("main")
			} else if tag, ok := strings.CutPrefix(qualified, "refs/tags/"); ok {
				if _, ok := repo.Tags()[tag]; ok {
					target = commit(tag)
				}
			}
			if target == nil {
				answers[f[1]] = nil
			} else {
				answers[f[1]] = map[string]any{"target": target}
			}
		}
		for _, f := range objectField.FindAllStringSubmatch(fields, -1) {
			answers[f[1]] = commit(vars[f[2]])
		}
		data[alias] = answers
	}
	return data, errs
}
