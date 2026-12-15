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

// Files reads a Demo repository at its single commit, as the simulated GitHub serves it.
type Files struct {
	Layout   Layout
	Manifest Manifest
	// Git is the git executable; empty finds it on PATH.
	Git string
}

// ResolveRefs resolves the default branch, HEAD, the commit and, where a commit may be named, a
// prefix of it of seven characters or more, to the one commit a Demo repository holds.
func (f Files) ResolveRefs(_ context.Context, qs []catalog.RefQuestion) (catalog.RefBatch, error) {
	out := catalog.RefBatch{Answers: make([]catalog.RefAnswer, len(qs)), Requests: 1}
	for i, q := range qs {
		repo, ok := f.Manifest.Has(q.Owner + "/" + q.Repo)
		ref := strings.ToLower(q.Ref)
		switch {
		case !ok:
			// Known not to be there, as GitHub's 404 is, rather than GitHub failing to say.
			out.Answers[i] = catalog.RefAnswer{Missing: true, Unread: "the Demo serves no repository " + q.Owner + "/" + q.Repo}
		case q.Ref == repo.Branch || q.Ref == "HEAD" || ref == repo.Commit,
			q.OrCommit && len(ref) >= 7 && strings.HasPrefix(repo.Commit, ref):
			out.Answers[i] = catalog.RefAnswer{Commit: repo.Commit}
		default:
			out.Answers[i] = catalog.RefAnswer{Missing: true, Unread: q.Owner + "/" + q.Repo + " has no " + q.Ref}
		}
	}
	return out, nil
}

// CommitFiles reads each path at the repository's commit, saying of one that is not there why; as
// GitHub does, a repository or commit that is not there leaves every path unread rather than failing.
func (f Files) CommitFiles(ctx context.Context, repository, commit string, paths []string) (catalog.FileBatch, error) {
	out := catalog.FileBatch{Files: make(map[string]catalog.CommitFile, len(paths)), Requests: 1}
	repo, ok := f.Manifest.Has(repository)
	why := ""
	switch {
	case !ok:
		why = "the Demo serves no repository " + repository
	case commit != repo.Commit:
		why = fmt.Sprintf("%s holds one commit, %s, and not %s", repository, repo.Commit, commit)
	}
	if why != "" {
		for _, path := range paths {
			out.Files[path] = catalog.CommitFile{Unread: why}
		}
		return out, nil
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
		// cat-file blob, not show: show answers a directory with its listing, which GitHub reads as no file.
		cmd := exec.CommandContext(ctx, git, "--git-dir", f.Layout.Repository(repository), "cat-file", "blob",
			commit+":"+path)
		cmd.Stdout, cmd.Stderr, cmd.Env = &stdout, &stderr, gitEnvironment()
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
