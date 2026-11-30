package execution

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/runner"
)

// privateTests runs a session's tests on a copy of the pack at workspace, in dir, which only this
// process writes, one run at a time: run is handed the copy and the tests within it.
//
// The agent beside a session's worker shares the pack, and the CLI follows a link in a test's code,
// copying whatever it names into the database it builds beside the test, where the agent reads it.
// The copy holds the pack's regular files, less what a run leaves; a link or a pipe anywhere else in
// the pack refuses the run. What the run leaves beside each test goes back beside it in the pack as
// the run left it, through no link, and what the run says names the pack rather than the copy.
func privateTests(workspace, dir string,
	run func(ctx context.Context, pack string, tests []string) (runner.TestResult, error)) func(context.Context, []string) (runner.TestResult, error) {
	var mu sync.Mutex
	return func(ctx context.Context, tests []string) (runner.TestResult, error) {
		mu.Lock()
		defer mu.Unlock()
		rels := make([]string, 0, len(tests))
		for _, t := range tests {
			rel, err := filepath.Rel(workspace, t)
			if err != nil || !filepath.IsLocal(rel) {
				return runner.TestResult{}, fmt.Errorf("%s is not in the pack", t)
			}
			rels = append(rels, filepath.ToSlash(rel))
		}
		if err := os.RemoveAll(dir); err != nil {
			return runner.TestResult{}, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		if err := copyRegular(workspace, dir); err != nil {
			return runner.TestResult{}, err
		}
		named := naming(dir, workspace)
		inCopy := make([]string, len(rels))
		for i, rel := range rels {
			inCopy[i] = filepath.Join(dir, filepath.FromSlash(rel))
		}
		result, err := run(ctx, dir, inCopy)
		if err != nil {
			return runner.TestResult{}, renamed{err: err, named: named}
		}
		result.Detail = named(result.Detail)
		if err := putBack(dir, workspace, leftIn(dir, rels)); err != nil {
			return runner.TestResult{}, fmt.Errorf("putting back what the tests left: %w", err)
		}
		return result, nil
	}
}

// copyRegular copies the pack at workspace to dir: each regular file, read through no link, less what
// a run leaves and the caches, within the pack's bound. Anything else in the pack refuses the copy.
func copyRegular(workspace, dir string) error {
	pack, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { _ = pack.Close() }()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	out, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	return copyFiles(pack, out, ".", true, packLimit, false)
}

// copyFiles copies the directories and regular files under name in src to the same names in dst,
// within limit, creating each anew so nothing planted where it lands is followed; dated is whether each
// file keeps the time it has in src, which is what says whether a database is older than its test.
func copyFiles(src, dst *os.Root, name string, strict bool, limit int64, dated bool) error {
	dirs, files, err := packFiles(src, name, strict)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if d != "." {
			if err := dst.Mkdir(filepath.FromSlash(d), 0o755); err != nil {
				return err
			}
		}
	}
	var size int64
	for _, f := range files {
		body, err := regular.ReadIn(src, f, limit-size)
		if err != nil {
			return err
		}
		size += int64(len(body))
		out, err := dst.OpenFile(filepath.FromSlash(f), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = out.Write(body)
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
		if !dated {
			continue
		}
		info, err := src.Stat(filepath.FromSlash(f))
		if err != nil {
			return err
		}
		if err := dst.Chtimes(filepath.FromSlash(f), info.ModTime(), info.ModTime()); err != nil {
			return err
		}
	}
	return nil
}

// putBack puts what a run in the copy at from left in each of dirs, slash paths, back in the same
// directory of the pack at to: each .actual and each database, in place of what an earlier run left
// there, dated as the run dated it.
func putBack(from, to string, dirs []string) error {
	src, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	for _, d := range dirs {
		earlier, err := fs.ReadDir(dst.FS(), d)
		if err != nil {
			return err
		}
		for _, e := range earlier {
			if rel := path.Join(d, e.Name()); leftBeside(KindActual, rel, d) || leftBeside(KindTestDatabase, rel, d) {
				if err := dst.RemoveAll(filepath.FromSlash(rel)); err != nil {
					return err
				}
			}
		}
		left, err := fs.ReadDir(src.FS(), d)
		if err != nil {
			return err
		}
		for _, e := range left {
			rel := path.Join(d, e.Name())
			switch {
			case e.Type().IsRegular() && leftBeside(KindActual, rel, d):
				err = copyFiles(src, dst, rel, false, maxObject, true)
			case e.IsDir() && leftBeside(KindTestDatabase, rel, d):
				err = copyFiles(src, dst, rel, false, databaseLimit, true)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// naming names the pack at pack wherever s names the copy at copied, as given or with its links
// resolved, which is how the CLI names it.
func naming(copied, pack string) func(s string) string {
	forms := []string{copied}
	if real, err := filepath.EvalSymlinks(copied); err == nil && real != copied {
		forms = append(forms, real)
	}
	// Longest first: the resolved form can hold the other, as /private/var holds /var.
	slices.SortFunc(forms, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return func(s string) string {
		for _, f := range forms {
			s = strings.ReplaceAll(s, f, pack)
		}
		return s
	}
}

// renamed is an error from a run in the copy, saying what it says with the copy named as the pack.
type renamed struct {
	err   error
	named func(string) string
}

func (r renamed) Error() string { return r.named(r.err.Error()) }
func (r renamed) Unwrap() error { return r.err }
