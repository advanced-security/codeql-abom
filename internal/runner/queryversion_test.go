package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// versionPack lays out a pack and returns its directory. It reuses digest_test.go's writer, so
// one fixture convention covers both content hashes in this package.
func versionPack(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["codeql-pack.yml"] = "name: advanced-security/test-pack\nversion: 1.0.0\n"
	// Its own workspace, or a temporary directory inside this checkout, where `make` puts them,
	// finds the repository's and walks all of it: under load that outlasted the ten seconds
	// TestAnImportCycleTerminates allows, and an import could resolve into a real pack.
	files["codeql-workspace.yml"] = "provide:\n  - \"codeql-pack.yml\"\n"
	writePack(t, dir, files)
	if roots := libraryRoots(dir); len(roots) != 1 || roots[0] != dir {
		t.Fatalf("the fixture pack finds libraries outside itself, in %v", roots)
	}
	return dir
}

func versionOf(t *testing.T, dir, query string) string {
	t.Helper()
	v, err := QueryVersion(filepath.Join(dir, query))
	if err != nil {
		t.Fatalf("QueryVersion(%s): %v", query, err)
	}
	if v == "" {
		t.Fatalf("QueryVersion(%s) is empty", query)
	}
	return v
}

// The version is what a catalog tracks a query by, so the same source has to produce the same
// answer every time. A version that moved on its own would make every run look like a new one.
func TestAQueryVersionIsTheSameOnASecondReading(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql": "import Lib\nfrom int i select i\n",
		"Lib.qll":  "class A extends int {}\n",
	})
	if first, second := versionOf(t, dir, "Edges.ql"), versionOf(t, dir, "Edges.ql"); first != second {
		t.Errorf("one query read twice versioned %s then %s", first, second)
	}
}

// Editing the query is the obvious half.
func TestAQueryVersionMovesWhenTheQueryItselfChanges(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql": "import Lib\nfrom int i select i\n",
		"Lib.qll":  "class A extends int {}\n",
	})
	before := versionOf(t, dir, "Edges.ql")
	if err := os.WriteFile(filepath.Join(dir, "Edges.ql"),
		[]byte("import Lib\nfrom int i where i > 0 select i\n"), 0o600); err != nil {
		t.Fatalf("editing the query: %v", err)
	}
	if after := versionOf(t, dir, "Edges.ql"); after == before {
		t.Error("the query was edited and its version did not move")
	}
}

// The half that matters. A library edit changes what the query *means* while leaving the query
// file untouched, so a version reading only the query would report one identity for two queries
// that answer differently.
func TestAQueryVersionMovesWhenALibraryItImportsChanges(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql": "import Lib\nfrom int i select i\n",
		"Lib.qll":  "class A extends int {}\n",
	})
	before := versionOf(t, dir, "Edges.ql")
	if err := os.WriteFile(filepath.Join(dir, "Lib.qll"),
		[]byte("class A extends int { A() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the library: %v", err)
	}
	if after := versionOf(t, dir, "Edges.ql"); after == before {
		t.Error("an imported library was edited and the query's version did not move")
	}
}

// Transitively, or a shared base library could change under a query that imports it two hops away
// and nothing would say so.
func TestAQueryVersionMovesWhenALibraryTwoHopsAwayChanges(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql": "import Mid\nfrom int i select i\n",
		"Mid.qll":  "import Base\n",
		"Base.qll": "class A extends int {}\n",
	})
	before := versionOf(t, dir, "Edges.ql")
	if err := os.WriteFile(filepath.Join(dir, "Base.qll"),
		[]byte("class A extends int { A() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the base library: %v", err)
	}
	if after := versionOf(t, dir, "Edges.ql"); after == before {
		t.Error("a library two hops away was edited and the query's version did not move")
	}
}

// Every dependent query moves, which is what makes "re-run what this edit affects" answerable.
func TestEveryQueryImportingALibraryMovesWhenItChanges(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"One.ql":  "import Lib\nfrom int i select i\n",
		"Two.ql":  "import Lib\nfrom int j select j\n",
		"Lib.qll": "class A extends int {}\n",
	})
	before := map[string]string{
		"One.ql": versionOf(t, dir, "One.ql"),
		"Two.ql": versionOf(t, dir, "Two.ql"),
	}
	if err := os.WriteFile(filepath.Join(dir, "Lib.qll"),
		[]byte("class A extends int { A() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the library: %v", err)
	}
	for _, q := range []string{"One.ql", "Two.ql"} {
		if versionOf(t, dir, q) == before[q] {
			t.Errorf("%s imports the edited library and its version did not move", q)
		}
	}
}

// A version that moved for any edit anywhere in the pack would re-run every query whenever one
// was touched, which is the cost this exists to let somebody avoid.
func TestAQueryVersionIsUnmovedByAFileItDoesNotImport(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql":     "import Lib\nfrom int i select i\n",
		"Lib.qll":      "class A extends int {}\n",
		"Unrelated.ql": "from int i select i\n",
		"Other.qll":    "class B extends int {}\n",
	})
	before := versionOf(t, dir, "Edges.ql")
	if err := os.WriteFile(filepath.Join(dir, "Other.qll"),
		[]byte("class B extends int { B() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the unrelated library: %v", err)
	}
	if after := versionOf(t, dir, "Edges.ql"); after != before {
		t.Error("a library the query does not import moved its version")
	}
}

// Libraries import each other. Following the closure without tracking what has been seen would
// not return.
func TestAnImportCycleTerminates(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql": "import A\nfrom int i select i\n",
		"A.qll":    "import B\n",
		"B.qll":    "import A\n",
	})
	// Off the test goroutine, so a closure that does not terminate fails here rather than hanging
	// until the whole package times out.
	done := make(chan error, 1)
	go func() {
		_, err := QueryVersion(filepath.Join(dir, "Edges.ql"))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("QueryVersion over a cycle: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cycle of imports did not terminate")
	}
}

// An import this cannot resolve is named rather than skipped. Skipping it would make the version
// claim the query depends on nothing it could not find, which is absent-is-not-zero arriving
// inside a content hash.
func TestAnUnresolvableImportStillContributesToTheVersion(t *testing.T) {
	before := versionOf(t, versionPack(t, map[string]string{
		"Edges.ql": "import actions\nfrom int i select i\n",
	}), "Edges.ql")
	after := versionOf(t, versionPack(t, map[string]string{
		"Edges.ql": "import somethingElse\nfrom int i select i\n",
	}), "Edges.ql")
	if before == after {
		t.Error("two queries importing different unresolvable modules share a version")
	}
}

// ABOM's own layout, which the pack-local fixtures above do not cover: the queries live in
// `ql/actions/graph-extraction/src` and the libraries they import live in a sibling pack at
// `ql/actions/lib`. Resolving only within the query's own pack would record `abom.actions.Edges`
// as a name and never notice it changing -- so every claim about re-running what an edit affects
// would be false for exactly the queries this repository ships.
func TestALibraryInASiblingPackOfTheWorkspaceStillMovesTheVersion(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "codeql-workspace.yml"),
		[]byte("provide:\n  - \"*/codeql-pack.yml\"\n"), 0o600); err != nil {
		t.Fatalf("writing the workspace: %v", err)
	}
	queries := filepath.Join(root, "queries")
	lib := filepath.Join(root, "lib")
	writePack(t, queries, map[string]string{
		"codeql-pack.yml": "name: advanced-security/test-queries\nversion: 1.0.0\n",
		"Edges.ql":        "import abom.actions.Edges\nfrom int i select i\n",
	})
	writePack(t, lib, map[string]string{
		"codeql-pack.yml":        "name: advanced-security/test-lib\nversion: 1.0.0\n",
		"abom/actions/Edges.qll": "class A extends int {}\n",
	})

	before := versionOf(t, queries, "Edges.ql")
	if err := os.WriteFile(filepath.Join(lib, "abom", "actions", "Edges.qll"),
		[]byte("class A extends int { A() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the sibling library: %v", err)
	}
	if after := versionOf(t, queries, "Edges.ql"); after == before {
		t.Error("a library in a sibling pack moved and the query's version did not")
	}
}

// A dotted module name is a path. Resolving it as a flat filename would miss the library and
// quietly produce a version that never moves when it changes.
func TestADottedImportResolvesThroughDirectories(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"Edges.ql":       "import abom.Edges\nfrom int i select i\n",
		"abom/Edges.qll": "class A extends int {}\n",
	})
	before := versionOf(t, dir, "Edges.ql")
	if err := os.WriteFile(filepath.Join(dir, "abom", "Edges.qll"),
		[]byte("class A extends int { A() { this > 0 } }\n"), 0o600); err != nil {
		t.Fatalf("editing the nested library: %v", err)
	}
	if after := versionOf(t, dir, "Edges.ql"); after == before {
		t.Error("a library reached by a dotted import moved and the version did not")
	}
}

// Versions read together are the versions read one at a time; reading them together only saves
// the listing of where libraries live.
func TestVersionsReadTogetherAreTheVersionsReadAlone(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"A.ql":    "import Lib\nfrom int i select i\n",
		"B.ql":    "from int i select i\n",
		"Lib.qll": "class A extends int {}\n",
	})
	paths := []string{filepath.Join(dir, "A.ql"), filepath.Join(dir, "B.ql")}

	got, err := QueryVersions(paths)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{versionOf(t, dir, "A.ql"), versionOf(t, dir, "B.ql")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("read together %v, read alone %v", got, want)
	}
}

// Finding the libraries walks the whole CodeQL workspace, which for a pack inside this repository
// is the repository. Doing that once per query made listing ten queries cost ten walks.
func TestTheLibrariesAreListedOncePerPackNotOncePerQuery(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"A.ql": "from int i select i\n", "B.ql": "from int i select i\n",
		"C.ql": "from int i select i\n",
	})
	listed := 0
	before := listRoots
	listRoots = func(packDir string) []string {
		listed++
		return before(packDir)
	}
	t.Cleanup(func() { listRoots = before })

	if _, err := QueryVersions([]string{
		filepath.Join(dir, "A.ql"), filepath.Join(dir, "B.ql"), filepath.Join(dir, "C.ql"),
	}); err != nil {
		t.Fatal(err)
	}
	if listed != 1 {
		t.Errorf("listed the libraries %d times for three queries in one pack, want once", listed)
	}
}

// A query handed over must carry every library of its own pack it imports, however far away, and
// nothing else of the pack; what another pack supplies is named, since the lock says where from.
func TestAQuerysImportsAreTheLibrariesOfItsPackItReachesAndTheModulesOutsideIt(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"src/Q.ql":             "import actions\nprivate import lib.Helper\nfrom int i select i\n",
		"src/lib/Helper.qll":   "import Shared\nimport codeql.actions.Ast\n",
		"src/lib/Shared.qll":   "import Helper\n",
		"src/lib/Unused.qll":   "import actions\n",
		"src/Other.ql":         "import lib.Unused\nfrom int i select i\n",
		"test/Q/Q.qlref":       "query: src/Q.ql\n",
		"test/Q/fixture.yml":   "on: push\n",
		"src/README.md":        "nothing\n",
		"src/lib/Helper.md":    "nothing\n",
		"src/lib/nested/X.qll": "import actions\n",
	})

	got, err := QueryImports(filepath.Join(dir, "src", "Q.ql"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "src", "lib", "Helper.qll"), filepath.Join(dir, "src", "lib", "Shared.qll")}
	if !slices.Equal(got.Libraries, want) {
		t.Errorf("libraries = %v, want %v", got.Libraries, want)
	}
	if want := []string{"actions", "codeql.actions.Ast"}; !slices.Equal(got.Outside, want) {
		t.Errorf("outside = %v, want %v", got.Outside, want)
	}
}

// Your pack is written by you and by agents, so a library a query imports may be a pipe, which a read
// holds open until something writes to it, or past what ABOM reads of one file. Versioning the query
// and listing its imports refuse either by name, without waiting; the components, bundle and export
// of the query are read through both. A link is followed, as the CLI follows one, and listed, so the
// bundle can name it as a file it refuses.
func TestAnImportedLibraryThatIsAPipeOrTooLongIsRefusedWithoutWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		plant func(lib string) error
		why   string
	}{
		"a pipe": {func(lib string) error { return syscall.Mkfifo(lib, 0o600) }, "not a regular file"},
		"a library past the bound": {func(lib string) error {
			return os.WriteFile(lib, []byte(strings.Repeat("/", maxSource+1)), 0o600)
		}, "longer than"},
	} {
		dir := versionPack(t, map[string]string{
			"src/Q.ql":          "import lib.Lib\nfrom int i select i\n",
			"src/lib/Other.qll": "class B extends int {}\n",
		})
		if err := c.plant(filepath.Join(dir, "src", "lib", "Lib.qll")); err != nil {
			t.Fatal(err)
		}
		query := filepath.Join(dir, "src", "Q.ql")
		for what, read := range map[string]func() error{
			"versioning the query":        func() error { _, err := QueryVersion(query); return err },
			"listing the query's imports": func() error { _, err := QueryImports(query); return err },
		} {
			if err := waited(t, what, read); err == nil || !strings.Contains(err.Error(), "Lib.qll") ||
				!strings.Contains(err.Error(), c.why) {
				t.Errorf("with %s imported, %s answered %v; want it refused by name", name, what, err)
			}
		}
	}

	outside := filepath.Join(t.TempDir(), "Lib.qll")
	write(t, outside, "class A extends int {}\n")
	dir := versionPack(t, map[string]string{"src/Q.ql": "import lib.Lib\nfrom int i select i\n"})
	linked := filepath.Join(dir, "src", "lib", "Lib.qll")
	if err := os.MkdirAll(filepath.Dir(linked), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}
	imports, err := QueryImports(filepath.Join(dir, "src", "Q.ql"))
	if err != nil || !slices.Equal(imports.Libraries, []string{linked}) {
		t.Errorf("a linked library listed %+v, %v; want it listed for the bundle to refuse", imports, err)
	}
}

// Finding the pack a query is in reads its manifest, which you and agents write too: a pipe at either
// name is passed over without waiting, as a manifest that cannot be read is.
func TestAPackManifestThatIsAPipeIsPassedOverWithoutWaiting(t *testing.T) {
	for _, manifest := range []string{"codeql-pack.yml", "qlpack.yml"} {
		dir := versionPack(t, map[string]string{"src/Q.ql": "from int i select i\n"})
		if err := syscall.Mkfifo(filepath.Join(dir, "src", manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		query := filepath.Join(dir, "src", "Q.ql")
		for what, read := range map[string]func() error{
			"versioning the query":        func() error { _, err := QueryVersion(query); return err },
			"listing the query's imports": func() error { _, err := QueryImports(query); return err },
		} {
			_ = waited(t, "with "+manifest+" a pipe, "+what, read)
		}
	}
}

// A qualified import names a module inside a library, and the library is the file: `lib.Helper::Inner`
// is `lib/Helper.qll`, as `lib.Make::Make<Input>` is `lib/Make.qll`. Looked for as a file of its own,
// the library would be left out of what the query carries and out of its version.
func TestAQualifiedImportIsOfTheLibraryHoldingTheModule(t *testing.T) {
	dir := versionPack(t, map[string]string{
		"src/Q.ql":           "private import lib.Helper::Inner\nimport lib.Make::Make<Input>\nfrom int i select i\n",
		"src/lib/Helper.qll": "module Inner { predicate p() { any() } }\n",
		"src/lib/Make.qll":   "module Make<InputSig I> { predicate q() { any() } }\n",
	})
	imports, err := QueryImports(filepath.Join(dir, "src", "Q.ql"))
	want := []string{filepath.Join(dir, "src", "lib", "Helper.qll"), filepath.Join(dir, "src", "lib", "Make.qll")}
	if err != nil || !slices.Equal(imports.Libraries, want) || len(imports.Outside) != 0 {
		t.Errorf("imports %+v, %v; want the libraries %v and nothing outside", imports, err, want)
	}
	before := versionOf(t, dir, "src/Q.ql")
	write(t, filepath.Join(dir, "src", "lib", "Helper.qll"), "module Inner { predicate p() { none() } }\n")
	if versionOf(t, dir, "src/Q.ql") == before {
		t.Error("the library a qualified import names moved and the query's version did not")
	}
}
