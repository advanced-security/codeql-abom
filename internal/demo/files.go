package demo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/catalog"
)

// Files reads a Demo repository's files at the one commit its default branch holds, as the simulated
// GitHub answers for them, so a request can link an example in one.
type Files struct {
	Layout   Layout
	Manifest Manifest
	// Git is the git executable; empty finds it on PATH.
	Git string
}

// ResolveRefs answers where each reference points: the default branch, HEAD and the commit itself, by
// any prefix of seven characters or more where the question allows one, point at the one commit, and
// nothing else exists.
func (f Files) ResolveRefs(_ context.Context, qs []catalog.RefQuestion) (catalog.RefBatch, error) {
	out := catalog.RefBatch{Answers: make([]catalog.RefAnswer, len(qs)), Requests: 1}
	for i, q := range qs {
		repo, ok := f.Manifest.Has(q.Owner + "/" + q.Repo)
		ref := strings.ToLower(q.Ref)
		switch {
		case !ok:
			out.Answers[i] = catalog.RefAnswer{Unread: "the Demo serves no repository " + q.Owner + "/" + q.Repo}
		case q.Ref == repo.Branch || q.Ref == "HEAD" || ref == repo.Commit,
			q.OrCommit && len(ref) >= 7 && strings.HasPrefix(repo.Commit, ref):
			out.Answers[i] = catalog.RefAnswer{Commit: repo.Commit}
		default:
			out.Answers[i] = catalog.RefAnswer{Missing: true, Unread: q.Owner + "/" + q.Repo + " has no " + q.Ref}
		}
	}
	return out, nil
}

// CommitFiles reads each path at the repository's commit, saying of one that is not there why.
func (f Files) CommitFiles(ctx context.Context, repository, commit string, paths []string) (catalog.FileBatch, error) {
	out := catalog.FileBatch{Files: make(map[string]catalog.CommitFile, len(paths)), Requests: 1}
	repo, ok := f.Manifest.Has(repository)
	if !ok {
		return out, fmt.Errorf("the Demo serves no repository %s", repository)
	}
	if commit != repo.Commit {
		return out, fmt.Errorf("%s holds one commit, %s, and not %s", repository, repo.Commit, commit)
	}
	git := f.Git
	if git == "" {
		git = "git"
	}
	for _, path := range paths {
		if strings.HasPrefix(path, "/") || strings.Contains(path, "..") || strings.ContainsAny(path, ":\x00") {
			out.Files[path] = catalog.CommitFile{Unread: path + " is not a path in the repository"}
			continue
		}
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, git, "--git-dir", f.Layout.Repository(repository), "show", commit+":"+path)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				return out, err
			}
			out.Files[path] = catalog.CommitFile{Unread: fmt.Sprintf("%s holds no file %s at %s", repository, path,
				commit[:7])}
			continue
		}
		out.Files[path] = catalog.CommitFile{Text: stdout.String()}
	}
	return out, nil
}
