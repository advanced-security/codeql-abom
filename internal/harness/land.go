package harness

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/regular"
)

// Change is a file a session left different, by slash path in the pack: the digests before and after,
// empty where it created or removed one, and what it left.
type Change struct {
	Path          string
	Before, After string
	Body          []byte
}

// Land writes a worker's session's changes into the pack at workspace, all or none, and answers the
// session's test directory. A worker's identity can sign any change, so each must replace exactly the
// file the session read and be one its bounds, bound to target, allowed in the pack as landed. check,
// when given, is asked about that test directory before anything is written.
func Land(workspace, target string, changes []Change, check func(tests string) error) (string, error) {
	if target == "" {
		if len(changes) > 0 {
			return "", fmt.Errorf("the session changed %s without deciding the query its request is about",
				changes[0].Path)
		}
		return "", nil
	}
	pack, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer func() { _ = pack.Close() }()
	for _, c := range changes {
		if err := c.holds(pack); err != nil {
			return "", err
		}
	}
	tests, err := rehearse(workspace, target, changes, check)
	if err != nil {
		return "", err
	}
	for _, c := range changes {
		if err := c.apply(pack); err != nil {
			return "", fmt.Errorf("landing %s: %w", c.Path, err)
		}
	}
	return tests, nil
}

// rehearse lands the changes in a copy of the pack and answers the session's test directory there, once
// the copy binds the session as the pack as read did and check accepts it.
func rehearse(workspace, target string, changes []Change, check func(tests string) error) (string, error) {
	staged, err := os.MkdirTemp("", "abom-landing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staged)
	if err := stage(workspace, staged); err != nil {
		return "", fmt.Errorf("staging the pack: %w", err)
	}
	staging, err := os.OpenRoot(staged)
	if err != nil {
		return "", err
	}
	defer func() { _ = staging.Close() }()
	// Bound as locate binds it: in the pack as read, with only the queries it created and their scaffolds.
	for _, c := range changes {
		created := c.Before == "" && c.After != ""
		if created && path.Ext(c.Path) == ".ql" || c.laidFor(strings.TrimSuffix(path.Base(c.Path), path.Ext(c.Path))) {
			if err := c.apply(staging); err != nil {
				return "", err
			}
		}
	}
	query, tests, err := bindIn(staged, target)
	if err != nil {
		return "", fmt.Errorf("binding the session: %w", err)
	}
	if err := writableIn(staged, query, tests, changes); err != nil {
		return "", err
	}
	// The pack as it will be must bind the session the same way, or what lands is another query.
	for _, c := range changes {
		if err := c.apply(staging); err != nil {
			return "", err
		}
	}
	if q, d, err := boundTo(staged, target); err != nil || q != query || d != tests {
		rel, _ := filepath.Rel(staged, query)
		return "", fmt.Errorf("once the session's changes land, %s is no longer %s with its test: %v",
			filepath.ToSlash(rel), target, err)
	}
	rel, err := filepath.Rel(staged, tests)
	if err != nil {
		return "", err
	}
	if check != nil {
		if err := check(filepath.ToSlash(rel)); err != nil {
			return "", err
		}
	}
	return filepath.ToSlash(rel), nil
}

// writableIn checks that each change is one a session bound to query and tests in the pack at staged
// could write, or what its test's scaffold lays out.
func writableIn(staged, query, tests string, changes []Change) error {
	b, err := NewBounds(staged, nil)
	if err == nil {
		b, err = b.Bind(query, tests)
	}
	if err != nil {
		return err
	}
	name := strings.TrimSuffix(filepath.Base(query), ".ql")
	for _, c := range changes {
		if c.laidFor(name) {
			continue
		}
		if _, err := b.writable(filepath.Join(staged, filepath.FromSlash(c.Path))); err != nil {
			return fmt.Errorf("%s is not a file the session could write: %w", c.Path, err)
		}
	}
	return nil
}

// laidFor reports whether c creates exactly what the scaffold of a test named name lays out.
func (c Change) laidFor(name string) bool {
	want, ok := customql.TestScaffold(name)[c.Path]
	return ok && c.Before == "" && c.After != "" && string(c.Body) == want
}

// landLimit bounds a file a landing reads back, as a worker's pack is bounded.
const landLimit = 64 << 20

// holds checks a change against pack: a plain path reached through no link, bytes that are what the
// session left, over exactly the file the session read.
func (c Change) holds(pack *os.Root) error {
	if !regular.Plain(c.Path) {
		return fmt.Errorf("%q is not a plain relative path", c.Path)
	}
	if c.After != "" && digestOf(c.Body) != c.After {
		return fmt.Errorf("%s is not what the session left there", c.Path)
	}
	body, err := regular.ReadIn(pack, c.Path, landLimit)
	switch {
	case errors.Is(err, fs.ErrNotExist) && c.Before == "":
		return nil
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("a session writes only the pack's own files: %w", err)
	case digestOf(body) == c.Before:
		return nil
	}
	return fmt.Errorf("%s changed since the session read it, so nothing the session did lands", c.Path)
}

// apply makes the change in root: the file written whole in place, or removed.
func (c Change) apply(root *os.Root) error {
	name := filepath.FromSlash(c.Path)
	if c.After == "" {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".landing-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(c.Body)
	if err = errors.Join(err, f.Chmod(0o644), f.Close()); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return root.Rename(tmp, name)
}

// stage copies the pack's own files to dir: not caches, test databases or what a run leaves, which a
// session's bounds are not read from.
func stage(workspace, dir string) error {
	return filepath.WalkDir(workspace, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && p != workspace && (d.Name() == ".codeql" || d.Name() == ".git" ||
			strings.HasSuffix(d.Name(), ".testproj")):
			return filepath.SkipDir
		case !d.Type().IsRegular() || strings.HasSuffix(d.Name(), ".actual"):
			return nil
		}
		rel, err := filepath.Rel(workspace, p)
		if err != nil {
			return err
		}
		body, err := regular.ReadFile(p)
		if err != nil {
			return err
		}
		out := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		return os.WriteFile(out, body, 0o644)
	})
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}
