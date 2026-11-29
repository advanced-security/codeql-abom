// Package checkouts removes working copies of repositories the corpus no longer reaches.
//
// A deleted directory tree is only recoverable by fetching it again, so everything here is derived
// forward from repository names the closure ruled out, never inferred backwards from what is on disk.
package checkouts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// dirName is the directory `expand` gives a repository's working copy, without the reference
// suffix; the two must agree, so it is stated here rather than imported.
func dirName(fullName string) (string, bool) {
	owner, repo, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || repo == "" {
		return "", false
	}
	return owner + "_" + repo, true
}

// Stale lists the working copies belonging to the named repositories. A repository has one tree
// per reference (`owner_repo`, `owner_repo@v4`), so a name matches exactly or up to the `@`: a
// prefix match would take `stranger/thing-extra`'s tree for `stranger/thing`'s.
func Stale(workDir string, repositories []string) ([]string, error) {
	bases := make(map[string]bool, len(repositories))
	for _, r := range repositories {
		if base, ok := dirName(strings.ToLower(r)); ok {
			bases[base] = true
		}
	}
	if workDir == "" || len(bases) == 0 {
		return nil, nil
	}

	entries, err := os.ReadDir(workDir)
	// Nothing fetched yet is the state every install starts in.
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the work directory: %w", err)
	}

	var out []string
	for _, e := range entries {
		// ABOM creates only directories here, so a file or a symlink is somebody else's.
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		base, _, _ := strings.Cut(strings.ToLower(e.Name()), "@")
		if bases[base] {
			out = append(out, filepath.Join(workDir, e.Name()))
		}
	}
	return out, nil
}

// Remove deletes the given working copies and reports how many went. Every path is checked back
// against the work directory first: the one thing this must never do is remove somebody's source tree.
func Remove(workDir string, paths []string) (int, error) {
	root, err := filepath.Abs(workDir)
	if err != nil {
		return 0, fmt.Errorf("resolving the work directory: %w", err)
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return 0, fmt.Errorf("resolving %s: %w", p, err)
		}
		if filepath.Dir(abs) != root {
			return 0, fmt.Errorf(
				"refusing to remove %s: it is not a checkout directly under %s", abs, root)
		}
	}
	var removed int
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			return removed, fmt.Errorf("removing %s: %w", p, err)
		}
		removed++
	}
	return removed, nil
}
