package simgithub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

func (s *Server) git(w http.ResponseWriter, r *http.Request, c caller) {
	if !strings.HasSuffix(r.PathValue("repo"), ".git") {
		s.refuse(r)
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	name := r.PathValue("owner") + "/" + strings.TrimSuffix(r.PathValue("repo"), ".git")
	repo, ok := s.World.Repo(name)
	switch {
	case !ok:
		answer(w, http.StatusNotFound, "Repository not found.")
		return
	case !s.visible(c, repo) && c.grant == nil:
		// Git sends a credential only once asked for one.
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		answer(w, http.StatusUnauthorized, "Authentication failed")
		return
	case !s.visible(c, repo):
		answer(w, http.StatusNotFound, "Repository not found.")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") != "git-upload-pack" {
		answer(w, http.StatusForbidden, "the ABOM simulator serves fetches only")
		return
	}
	dir, err := s.materialize(r.Context(), repo)
	if err != nil {
		if s.Log != nil {
			fmt.Fprintf(s.Log, "%s simgithub: materializing %s: %v\n", s.wall().UTC().Format(time.RFC3339), name, err)
		}
		answer(w, http.StatusInternalServerError, "materializing the repository failed")
		return
	}
	git, err := exec.LookPath("git")
	if err != nil {
		answer(w, http.StatusServiceUnavailable, "git is not installed")
		return
	}
	env := append(synthetic.GitEnvironment(), "GIT_PROJECT_ROOT="+filepath.Dir(filepath.Dir(dir)), "GIT_HTTP_EXPORT_ALL=1")
	if r.Header.Get("Git-Protocol") == "version=2" {
		env = append(env, "GIT_PROTOCOL=version=2")
	}
	// http-backend finds the repository by the path it is asked for, and the cache holds it as the world
	// spells it, which a case-sensitive file system tells apart from the URL's spelling.
	served := r.Clone(r.Context())
	served.URL.Path, served.URL.RawPath = "/"+repo.Owner+"/"+repo.Name+".git/git-upload-pack", ""
	if strings.HasSuffix(r.URL.Path, "/info/refs") {
		served.URL.Path = "/" + repo.Owner + "/" + repo.Name + ".git/info/refs"
	}
	(&cgi.Handler{Path: git, Args: []string{"http-backend"}, Root: "/", Env: env}).ServeHTTP(w, served)
}

// materialize is the bare repository repo is cloned from, made on its first fetch and its refs moved
// to where they point now. Building it is deterministic, so one removed is made again alike.
func (s *Server) materialize(ctx context.Context, repo *synthetic.Repo) (string, error) {
	// Absolute, because git's http-backend runs in another directory.
	cache, err := filepath.Abs(s.Cache)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, repo.Owner, repo.Name+".git")
	h := s.cache.get(repo)
	if h.err != nil {
		return "", h.err
	}
	defer s.materializing.lock(repo)()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		staged := dir + ".partial"
		_ = os.RemoveAll(staged)
		ids, err := synthetic.Materialize(context.WithoutCancel(ctx), staged, h.rendered)
		if err != nil {
			_ = os.RemoveAll(staged)
			return "", err
		}
		for i := range ids {
			if ids[i] != h.ids[i] {
				_ = os.RemoveAll(staged)
				return "", fmt.Errorf("git named commit %d %s, and the simulator computed %s", i, ids[i], h.ids[i])
			}
		}
		if err := os.Rename(staged, dir); err != nil {
			return "", err
		}
	}
	want := map[string]string{}
	if head := synthetic.Head(h.times, s.Now()); head >= 0 {
		want["refs/heads/main"] = h.ids[head]
		for tag, i := range repo.Tags() {
			if i <= head {
				want["refs/tags/"+tag] = h.ids[i]
			}
		}
	}
	held, err := synthetic.Refs(dir)
	if err != nil {
		return "", err
	}
	changed := map[string]string{}
	for name, sha := range want {
		if held[name] != sha {
			changed[name] = sha
		}
	}
	return dir, synthetic.SetRefs(dir, changed)
}
