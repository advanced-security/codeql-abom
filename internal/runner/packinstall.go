package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/regular"
)

// packLock is what `codeql pack install` writes, and what the CLI will not resolve a pack's
// dependencies without.
const packLock = "codeql-pack.lock.yml"

const actionsAll = "codeql/actions-all"

// InstallPack installs the dependencies of the operator's pack and its test pack, wherever either
// has no lock, under the CodeQL lock: the CLI refuses to compile in a pack whose dependencies were
// never installed. An existing lock is the operator's (`codeql pack upgrade`), except one ABOM
// wrote under the "*" its older scaffold declared, which alignActionsAll brings forward.
func (r *Runner) InstallPack(ctx context.Context) error {
	return r.installPack(ctx, true)
}

// InstallPackHeld is InstallPack for a caller already holding the lock: an authoring session holds
// it for its whole life, and would otherwise wait on itself.
func (r *Runner) InstallPackHeld(ctx context.Context) error {
	return r.installPack(ctx, false)
}

func (r *Runner) installPack(ctx context.Context, lock bool) error {
	// Nothing to install takes no lock: a Test or a run of an installed pack must not queue behind
	// a crawl to find that out.
	root := CustomPackRoot()
	unlocked := unlockedPacks(root)
	if len(unlocked) == 0 && (r.Offline || len(unaligned(root, customql.ActionsAll)) == 0) {
		return nil
	}
	if r.Offline {
		return fmt.Errorf("%s has no lock file, and this server installs nothing from a registry; "+
			"provision its locks before serving", strings.Join(unlocked, " and "))
	}
	if lock {
		release, err := r.Lock.Acquire(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	if err := alignActionsAll(root, customql.ActionsAll); err != nil {
		return err
	}
	// Read again under the lock, which another install may have been holding.
	for _, dir := range unlockedPacks(root) {
		// The search path, because the test pack names the query pack, which is on no registry.
		args := append([]string{"pack", "install", dir}, localPackArgs()...)
		out, err := r.command(ctx, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("codeql pack install %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// unlockedPacks lists the operator's query pack and its test pack, where each is a pack with no
// lock. The query pack first: the test pack's dependencies are resolved through it.
func unlockedPacks(root string) []string {
	if root == "" {
		return nil
	}
	var out []string
	for _, dir := range []string{root, filepath.Join(root, "test")} {
		if !isPack(dir) {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, packLock)); err == nil {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// isPack reports whether dir holds a pack manifest, under either name the CLI reads.
func isPack(dir string) bool {
	for name := range manifestNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// anyActionsAll is the manifest line ABOM's older scaffold declared codeql/actions-all on: any
// version, which nobody chose, however the line is quoted, spaced, commented or ended.
var anyActionsAll = regexp.MustCompile(`(?m)^([ \t]*` + regexp.QuoteMeta(actionsAll) +
	`[ \t]*:[ \t]*)(?:"\*"|'\*')([ \t]*(?:#[^\r\n]*)?\r?)$`)

// unaligned lists the operator's packs whose manifest still declares codeql/actions-all as "*" on a
// line that can be rewritten in place, and whose lock resolved another version than want. Both files
// are read as YAML, not matched as text. One that cannot be rewritten, such as a flow-style mapping,
// is left as it is: it would otherwise take the CodeQL lock on every install, only to change nothing.
func unaligned(root, want string) []string {
	if root == "" {
		return nil
	}
	var out []string
	for _, dir := range []string{root, filepath.Join(root, "test")} {
		var manifest struct {
			Dependencies map[string]string `yaml:"dependencies"`
		}
		body, err := regular.ReadFile(filepath.Join(dir, "qlpack.yml"))
		if err != nil || yaml.Unmarshal(body, &manifest) != nil || manifest.Dependencies[actionsAll] != "*" ||
			!anyActionsAll.Match(body) {
			continue
		}
		var lock struct {
			Dependencies map[string]struct {
				Version string `yaml:"version"`
			} `yaml:"dependencies"`
		}
		body, err = regular.ReadFile(filepath.Join(dir, packLock))
		if err != nil || yaml.Unmarshal(body, &lock) != nil || lock.Dependencies[actionsAll].Version == want {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// alignActionsAll pins codeql/actions-all to want in each pack nobody pinned, and drops the lock ABOM
// wrote for it, so the install that follows locks the library ABOM's own queries run.
func alignActionsAll(root, want string) error {
	for _, dir := range unaligned(root, want) {
		path := filepath.Join(dir, "qlpack.yml")
		manifest, err := regular.ReadFile(path)
		if err != nil {
			return err
		}
		found := anyActionsAll.FindIndex(manifest)
		if found == nil {
			continue
		}
		line := manifest[found[0]:found[1]]
		pinned := slices.Concat(manifest[:found[0]],
			anyActionsAll.ReplaceAll(line, []byte("${1}"+want+"${2}")), manifest[found[1]:])
		if err := os.WriteFile(path, pinned, 0o644); err != nil {
			return fmt.Errorf("pinning codeql/actions-all %s in %s: %w", want, path, err)
		}
		if err := os.Remove(filepath.Join(dir, packLock)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("dropping the lock in %s: %w", dir, err)
		}
	}
	return nil
}

// UnheldError is a pack locking dependencies a CLI that installs nothing cannot resolve.
type UnheldError struct {
	// Missing names each, as name@version, sorted.
	Missing []string
}

func (e *UnheldError) Error() string {
	return fmt.Sprintf("your pack locks %s, which the image analyses run in does not hold, and nothing there "+
		"installs a pack; lock only packs the image ships, as ABOM's scaffold does with %s@%s",
		strings.Join(e.Missing, ", "), actionsAll, customql.ActionsAll)
}

var (
	// packName is a pack's scope and name, each letters, digits, hyphens and underscores.
	packName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9][A-Za-z0-9_-]*$`)
	// packVersion is a semantic version, as a lock resolves one.
	packVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
)

// LocksHeld checks that a CLI resolving packs from the package cache at packages, which installs
// nothing, can resolve every dependency the operator's pack under root and its test pack lock: each is
// in that cache at the version locked, or named by a pack on the search path, as ABOM's own and the
// operator's are, whatever its version. It answers an *UnheldError naming the rest. A pack with no lock
// has resolved nothing yet, so names nothing.
func LocksHeld(root, packages string) error {
	local, err := packsOn(searchPath(root))
	if err != nil {
		return err
	}
	var missing []string
	for _, dir := range []string{root, filepath.Join(root, "test")} {
		body, err := readIn(dir, packLock)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var lock struct {
			Dependencies map[string]struct {
				Version string `yaml:"version"`
			} `yaml:"dependencies"`
		}
		if err == nil {
			err = yaml.Unmarshal(body, &lock)
		}
		if err != nil {
			return fmt.Errorf("reading the lock in %s: %w", dir, err)
		}
		for name, dep := range lock.Dependencies {
			version := dep.Version
			if version == "" || local[name] {
				continue
			}
			// The lock is your pack's own file, so only a pack name and a version reach the cache's path:
			// anything else is no pack the CLI downloads, and is named, quoted, without being looked for.
			if !packName.MatchString(name) {
				missing = append(missing, strconv.Quote(name+"@"+version))
				continue
			}
			if !packVersion.MatchString(version) {
				missing = append(missing, strconv.Quote(name+"@"+version))
				continue
			}
			// The cache keeps each version of a pack under its scope and name, as the CLI downloads it.
			if _, err := os.Stat(filepath.Join(packages, filepath.FromSlash(name), version)); err == nil {
				continue
			}
			missing = append(missing, name+"@"+version)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return &UnheldError{Missing: slices.Compact(missing)}
}

// maxManifest bounds what is read of one manifest or lock, each a few kilobytes.
const maxManifest = 1 << 20

// readIn reads the file at slash path rel within dir, only as a regular file reached through no link and
// never waiting on a pipe, since your pack is yours to write; one that is not there is fs.ErrNotExist.
func readIn(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return regular.ReadIn(root, rel, maxManifest)
}

// packsOn names every pack under dirs, which the CLI resolves by name before the package cache.
func packsOn(dirs []string) (map[string]bool, error) {
	names := map[string]bool{}
	for _, dir := range dirs {
		if err := packsIn(dir, names); err != nil {
			return nil, fmt.Errorf("reading the packs under %s: %w", dir, err)
		}
	}
	return names, nil
}

// packsIn adds the name of every pack under dir to names. Test databases and caches hold no pack, so
// are not walked. A manifest is read only as a regular file reached through no link, which is all a
// pack bundle carries to a worker, and never by waiting on a pipe.
func packsIn(dir string, names map[string]bool) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && p != "." && (strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".testproj")):
			return fs.SkipDir
		case !d.Type().IsRegular() || !manifestNames[d.Name()]:
			return nil
		}
		body, err := regular.ReadIn(root, p, maxManifest)
		if err != nil {
			return err
		}
		// Decoded rather than scanned as packIdentity scans, so a comment after the name is no part of it.
		var manifest struct {
			Name string `yaml:"name"`
		}
		if err := yaml.Unmarshal(body, &manifest); err != nil {
			return fmt.Errorf("reading %s: %w", p, err)
		}
		if manifest.Name != "" {
			names[manifest.Name] = true
		}
		return nil
	})
}
