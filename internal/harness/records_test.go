package harness

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// eachSelector hands visit every pkg.Name the harness's and authoring's own code names.
func eachSelector(t *testing.T, visit func(at token.Position, pkg, name string)) {
	t.Helper()
	here, _ := filepath.Glob("*.go")
	authoring, _ := filepath.Glob(filepath.Join("..", "authoring", "*.go"))
	read := 0
	for _, path := range append(here, authoring...) {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		read++
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok {
					visit(fset.Position(sel.Pos()), pkg.Name, sel.Sel.Name)
				}
			}
			return true
		})
	}
	if read == 0 {
		t.Fatal("no source was read; the scan is looking in the wrong place")
	}
}

// In a cluster the agent beside the worker can write the pack and the scratch, which the harness reads.
// A pipe there holds a read open, and a session's worker would wait on it, stopped or not, until its
// pod is killed with nothing it did landed; so the harness and what it calls read a file only as a
// regular file.
func TestTheHarnessReadsOnlyRegularFiles(t *testing.T) {
	eachSelector(t, func(at token.Position, pkg, name string) {
		if pkg == "os" && (name == "Open" || name == "ReadFile") {
			t.Errorf("%s reads with os.%s; read through regular, which a pipe cannot hold open", at, name)
		}
	})
}

// A session reaches the store only through Records, so a worker can run the same code against a
// snapshot of what the session reads and a journal of what it writes. A field, parameter or value
// typed as the store anywhere else would be a write the journal never sees, and a read of a store a
// worker does not have.
func TestTheHarnessReachesTheStoreOnlyThroughRecords(t *testing.T) {
	eachSelector(t, func(at token.Position, pkg, name string) {
		if pkg == "store" && (name == "Backend" || name == "Store") {
			t.Errorf("%s names store.%s; a session reaches the store through Records", at, name)
		}
	})
}
