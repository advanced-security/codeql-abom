package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/regular"
)

// QueryVersion is the content identity of a query (`abom_query_run.query_version`): its text plus
// every pack library it transitively imports. It is narrower than the pack digest, which moves when
// any file does, so an unrelated library edit does not re-run the pack. Imports that leave the pack
// contribute their name, not their content (the run's pack identity covers that). Comments are not
// stripped: a commented-out import can only move a version that need not have moved.
func QueryVersion(queryPath string) (string, error) {
	versions, err := QueryVersions([]string{queryPath})
	if err != nil {
		return "", err
	}
	return versions[0], nil
}

// QueryVersions is QueryVersion for several queries, in the order given, listing each pack's
// libraries once rather than once per query.
func QueryVersions(paths []string) ([]string, error) {
	roots := map[string][]string{}
	out := make([]string, 0, len(paths))
	for _, queryPath := range paths {
		abs, err := filepath.Abs(queryPath)
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", queryPath, err)
		}
		_, _, packDir := PackOf(abs)
		if packDir == "" {
			packDir = filepath.Dir(abs)
		}
		if _, listed := roots[packDir]; !listed {
			roots[packDir] = listRoots(packDir)
		}
		version, err := versionWith(abs, packDir, roots[packDir])
		if err != nil {
			return nil, err
		}
		out = append(out, version)
	}
	return out, nil
}

func versionWith(abs, packDir string, roots []string) (string, error) {
	hashed := map[string]string{}
	unresolved := map[string]bool{}
	if err := hashClosure(abs, packDir, roots, hashed, unresolved); err != nil {
		return "", err
	}

	// Sorted and keyed by the path relative to the pack, so the version is the same wherever the
	// pack is checked out and on either path separator.
	names := make([]string, 0, len(hashed))
	for name := range hashed {
		names = append(names, name)
	}
	sort.Strings(names)
	missing := make([]string, 0, len(unresolved))
	for name := range unresolved {
		missing = append(missing, name)
	}
	sort.Strings(missing)

	h := sha256.New()
	for _, name := range names {
		// Length-prefixed, so no two names and bodies can concatenate to a third that hashes the
		// same.
		fmt.Fprintf(h, "%d:%s\x00%s\x00", len(name), name, hashed[name])
	}
	for _, name := range missing {
		fmt.Fprintf(h, "unresolved %d:%s\x00", len(name), name)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// listRoots is libraryRoots, named apart so a test can count the walks.
var listRoots = libraryRoots

// hashClosure records one file and follows what it imports. Already-hashed files are skipped,
// which is also what makes a cycle of imports terminate.
func hashClosure(
	path, packDir string, roots []string, hashed map[string]string, unresolved map[string]bool,
) error {
	// Keyed by the path relative to the pack when the file is in it, and by an absolute-ish name
	// otherwise, so a library shared by two packs is still one entry.
	rel := keyFor(path, packDir, roots)
	if _, seen := hashed[rel]; seen {
		return nil
	}

	// Read once and used twice: the closure walks every library a query imports, and a second
	// pass over each would double the I/O for a value computed on every round.
	source, err := readSource(path)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(source)
	hashed[rel] = hex.EncodeToString(digest[:])

	for _, module := range importsIn(string(source)) {
		next, ok := resolveModule(module, filepath.Dir(path), roots)
		if !ok {
			unresolved[module] = true
			continue
		}
		if err := hashClosure(next, packDir, roots, hashed, unresolved); err != nil {
			return err
		}
	}
	return nil
}

// maxSource bounds one QL file a version reads.
const maxSource = 16 << 20

// readSource reads the QL file at path as a regular file, opened without waiting and bounded: a pack is
// written by you and by agents, and a pipe where a library resolves would hold the read, and the
// request waiting on it, open until something wrote to it. A link is followed, as the CLI follows one;
// what leaves ABOM is read again by the bundle, which refuses it.
func readSource(path string) ([]byte, error) {
	f, err := regular.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	source, err := io.ReadAll(io.LimitReader(f, maxSource+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("reading %s: %w", path, err)
	case len(source) > maxSource:
		return nil, fmt.Errorf("reading %s: it is longer than the %d bytes ABOM reads of one QL file", path, maxSource)
	}
	return source, nil
}

// keyFor names a file in the version stably, wherever the workspace is checked out.
func keyFor(path, packDir string, roots []string) string {
	for _, root := range append([]string{packDir}, roots...) {
		if rel, err := filepath.Rel(root, path); err == nil && within(root, path) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(filepath.Base(path))
}

// libraryRoots are the directories a module name may be resolved against: the query's own pack,
// then every other pack in the same CodeQL workspace.
//
// ABOM keeps its queries and the libraries they import in *different* packs -- the queries in
// `ql/actions/graph-extraction/src`, `abom.actions.Edges` in `ql/actions/lib`. Resolving only
// within the query's pack would record that import as a name and never notice it changing, which
// would make a version that cannot answer the one question it exists for.
func libraryRoots(packDir string) []string {
	workspace := workspaceAbove(packDir)
	if workspace == "" {
		return []string{packDir}
	}
	roots := []string{packDir}
	_ = filepath.WalkDir(workspace, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable directory holds no library this can use
		}
		if d.IsDir() {
			if name := d.Name(); name != "." && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "codeql-pack.yml" {
			return nil
		}
		if dir := filepath.Dir(path); dir != packDir {
			roots = append(roots, dir)
		}
		return nil
	})
	// Sorted so two runs resolve an ambiguous module to the same file.
	sort.Strings(roots[1:])
	return roots
}

// workspaceAbove finds the CodeQL workspace a pack belongs to, or "" when it is standalone.
func workspaceAbove(packDir string) string {
	dir := packDir
	for {
		if _, err := os.Stat(filepath.Join(dir, "codeql-workspace.yml")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// importsIn reports the modules a QL source imports, in the order it names them.
func importsIn(source string) []string {
	var out []string
	for _, line := range strings.Split(source, "\n") {
		field := strings.TrimSpace(line)
		field = strings.TrimPrefix(field, "//")
		field = strings.TrimSpace(field)
		field = strings.TrimPrefix(field, "private ")
		rest, ok := strings.CutPrefix(strings.TrimSpace(field), "import ")
		if !ok {
			continue
		}
		// `import Foo as Bar`, `import Foo::Bar` and `import Foo::Make<Baz>` all name the library Foo
		// first, and what follows `::` is a module inside it.
		module := strings.TrimSpace(rest)
		if end := strings.IndexAny(module, " \t:<"); end >= 0 {
			module = module[:end]
		}
		if module = strings.TrimSpace(module); module != "" {
			out = append(out, module)
		}
	}
	return out
}

// resolveModule finds the library a module name refers to, against the importing file's own
// directory first and then each library root. A dotted name is a path: `abom.actions.Edges` is
// `abom/actions/Edges.qll`. Whatever is there but a directory is the library, as the CLI would take
// it, so a pipe is refused when it is read rather than resolved elsewhere.
func resolveModule(module, fromDir string, roots []string) (string, bool) {
	relative := filepath.FromSlash(strings.ReplaceAll(module, ".", "/")) + ".qll"
	for _, root := range append([]string{fromDir}, roots...) {
		candidate := filepath.Join(root, relative)
		// A module name is input, so refuse anything that climbs out of the root it resolved
		// against rather than hashing a file this version has no business naming.
		if !within(root, candidate) {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// within reports whether a path is inside a root.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Imports is what a query imports, as files of its own pack and module names from outside it.
type Imports struct {
	Libraries []string
	Outside   []string
}

// QueryImports walks a query's imports as its version does: Libraries are the files of the query's
// own pack it transitively imports, and Outside the modules it imports that its pack does not hold,
// each sorted. A module another pack supplies is named rather than read; the pack's lock says which.
func QueryImports(queryPath string) (Imports, error) {
	abs, err := filepath.Abs(queryPath)
	if err != nil {
		return Imports{}, fmt.Errorf("resolving %s: %w", queryPath, err)
	}
	_, _, packDir := PackOf(abs)
	if packDir == "" {
		packDir = filepath.Dir(abs)
	}
	roots := listRoots(packDir)
	libraries, outside := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{abs: true}
	pending := []string{abs}
	for len(pending) > 0 {
		file := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		source, err := readSource(file)
		if err != nil {
			return Imports{}, err
		}
		for _, module := range importsIn(string(source)) {
			next, ok := resolveModule(module, filepath.Dir(file), roots)
			if !ok || !within(packDir, next) {
				outside[module] = true
				continue
			}
			if !seen[next] {
				seen[next], libraries[next] = true, true
				pending = append(pending, next)
			}
		}
	}
	out := Imports{Libraries: make([]string, 0, len(libraries)), Outside: make([]string, 0, len(outside))}
	for file := range libraries {
		out.Libraries = append(out.Libraries, file)
	}
	for module := range outside {
		out.Outside = append(out.Outside, module)
	}
	sort.Strings(out.Libraries)
	sort.Strings(out.Outside)
	return out, nil
}
