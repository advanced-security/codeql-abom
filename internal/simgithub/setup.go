package simgithub

import (
	"net/http"
	"strconv"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// recommendedConfigurationID is GitHub's own configuration, which every organization is offered.
const recommendedConfigurationID = 17

// OrgConfigurationID is the configuration the world's org-th organization attaches to every
// repository it configures default setup in.
func OrgConfigurationID(org int) int64 { return int64(1000 + org) }

// codeSecurityRequired is GitHub's answer to a code scanning read of a repository it is not licensed in.
const codeSecurityRequired = "Code Security must be enabled for this repository to use code scanning."

// scanned is the repository a code scanning read names, refused as GitHub refuses one not licensed.
func (s *Server) scanned(w http.ResponseWriter, r *http.Request, c caller) (*synthetic.Repo, bool) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return nil, false
	}
	if repo.Visibility != "public" && !repo.CodeSecurity {
		answer(w, http.StatusForbidden, codeSecurityRequired)
		return nil, false
	}
	return repo, true
}

func languagesOf(r *synthetic.Repo) []string {
	if r.SetupLanguages == nil {
		return []string{}
	}
	return r.SetupLanguages
}

func (s *Server) defaultSetup(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.scanned(w, r, c)
	if !ok {
		return
	}
	out := map[string]any{"state": "not-configured", "languages": languagesOf(repo), "query_suite": "default",
		"threat_model": "remote", "updated_at": nil, "schedule": nil, "runner_type": nil, "runner_label": nil}
	if repo.DefaultSetup {
		out["state"], out["schedule"], out["runner_type"] = "configured", "weekly", "standard"
		out["updated_at"] = repo.Created.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

// alerts answers no alert where default setup has analyzed, and GitHub's 404 where nothing has.
func (s *Server) alerts(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.scanned(w, r, c)
	if !ok {
		return
	}
	if !repo.DefaultSetup {
		answer(w, http.StatusNotFound, "no analysis found")
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

// analyses is default setup's analysis of each language it configures, at the repository's head.
func (s *Server) analyses(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.scanned(w, r, c)
	if !ok {
		return
	}
	h := s.cache.get(repo)
	head := synthetic.Head(h.times, s.Now())
	if !repo.DefaultSetup || h.err != nil || head < 0 {
		answer(w, http.StatusNotFound, "no analysis found")
		return
	}
	out := []map[string]any{}
	for i, lang := range languagesOf(repo) {
		out = append(out, map[string]any{"id": repo.ID*10 + int64(i), "ref": "refs/heads/main",
			"commit_sha": h.ids[head], "category": "/language:" + lang,
			"analysis_key": "dynamic/github-code-scanning/codeql:analyze",
			"created_at":   h.times[head].Add(10 * time.Minute).UTC().Format(time.RFC3339),
			"tool":         map[string]any{"name": "CodeQL", "version": "2.27.6"}})
	}
	writeJSON(w, http.StatusOK, out)
}

// analysis is one of default setup's analyses as a SARIF document naming no rule and no result: the
// simulator runs no CodeQL, so it cannot say what an analysis found, and ABOM evaluates every rule it
// asks for itself rather than take an answer nothing computed.
func (s *Server) analysis(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.scanned(w, r, c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !repo.DefaultSetup || id < repo.ID*10 || id >= repo.ID*10+int64(len(languagesOf(repo))) {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	lang := languagesOf(repo)[id-repo.ID*10]
	w.Header().Set("Content-Type", "application/sarif+json")
	writeJSON(w, http.StatusOK, map[string]any{"$schema": "https://json.schemastore.org/sarif-2.1.0.json",
		"version": "2.1.0", "runs": []any{map[string]any{
			"tool": map[string]any{"driver": map[string]any{"name": "CodeQL", "semanticVersion": "2.27.6",
				"rules": []any{}}, "extensions": []any{}},
			"automationDetails": map[string]any{"id": "/language:" + lang + "/"},
			"results":           []any{}}}})
}

// databases answers none: a world holds no database GitHub built.
func (s *Server) databases(w http.ResponseWriter, r *http.Request, c caller) {
	if _, ok := s.scanned(w, r, c); ok {
		writeJSON(w, http.StatusOK, []any{})
	}
}

// unanswered is a code scanning read the simulator does not model, recorded as any other is.
func (s *Server) unanswered(w http.ResponseWriter, r *http.Request, c caller) {
	if _, ok := s.repo(w, r, c); ok {
		s.refuse(r)
		answer(w, http.StatusNotFound, "Not Found: the ABOM simulator does not answer "+r.Method+" "+r.URL.Path)
	}
}

func recommended() map[string]any {
	return map[string]any{"id": recommendedConfigurationID, "name": "GitHub recommended", "target_type": "global",
		"enforcement": "unenforced", "code_scanning_default_setup": "enabled",
		"code_scanning_default_setup_options": map[string]any{"runner_type": "standard", "runner_label": nil},
		"code_scanning_options":               map[string]any{"allow_advanced": false}}
}

func (s *Server) orgConfiguration(org int) map[string]any {
	return map[string]any{"id": OrgConfigurationID(org), "name": s.World.Orgs()[org] + " baseline",
		"target_type": "organization", "enforcement": "enforced", "code_scanning_default_setup": "enabled",
		"code_scanning_default_setup_options": map[string]any{"runner_type": "standard", "runner_label": nil},
		"code_scanning_options":               map[string]any{"allow_advanced": true}}
}

func (s *Server) configurations(w http.ResponseWriter, r *http.Request, _ caller) {
	org, ok := s.org(r.PathValue("owner"))
	if !ok {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	page(w, r, []map[string]any{recommended(), s.orgConfiguration(org)}, nil)
}

// configurationRepositories is every repository an organization configures default setup in, under its
// own configuration; GitHub's recommended one is attached nowhere.
func (s *Server) configurationRepositories(w http.ResponseWriter, r *http.Request, c caller) {
	org, ok := s.org(r.PathValue("owner"))
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if !ok || err != nil || (id != recommendedConfigurationID && id != OrgConfigurationID(org)) {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	attached := []*synthetic.Repo{}
	if id == OrgConfigurationID(org) {
		for _, repo := range s.World.Repositories(s.World.Orgs()[org]) {
			if repo.DefaultSetup {
				attached = append(attached, repo)
			}
		}
	}
	page(w, r, attached, func(items []*synthetic.Repo) any {
		out := make([]map[string]any, 0, len(items))
		for _, repo := range items {
			out = append(out, map[string]any{"status": "attached", "repository": s.repoJSON(repo, origin(r), c)})
		}
		return out
	})
}

func (s *Server) repositoryConfiguration(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return
	}
	org, _ := s.org(repo.Owner)
	if !repo.DefaultSetup {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "attached", "configuration": s.orgConfiguration(org)})
}

func (s *Server) actionsPermissions(w http.ResponseWriter, r *http.Request, c caller) {
	if _, ok := s.repo(w, r, c); ok {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "allowed_actions": "all"})
	}
}

// branches is a repository's one branch, protected where the world protects it.
func (s *Server) branches(w http.ResponseWriter, r *http.Request, c caller) {
	repo, ok := s.repo(w, r, c)
	if !ok {
		return
	}
	out := []map[string]any{}
	onlyProtected := r.URL.Query().Get("protected") == "true"
	if !repo.Empty && (repo.ProtectedDefault || !onlyProtected) {
		out = append(out, map[string]any{"name": "main", "protected": repo.ProtectedDefault})
	}
	page(w, r, out, nil)
}
