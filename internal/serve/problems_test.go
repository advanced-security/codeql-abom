package serve

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func problemOf(t *testing.T, rec *httptest.ResponseRecorder) problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json: %s", ct, rec.Body.String())
	}
	var p problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("not a problem: %v: %s", err, rec.Body.String())
	}
	if p.Status != rec.Code || p.Type != "urn:abom:problem:"+string(p.Code) || p.Title == "" || p.Detail == "" {
		t.Errorf("problem %+v does not describe the %d it answered", p, rec.Code)
	}
	return p
}

// A refusal says what kind it is in a code a client can switch on, and in a sentence a person can
// read, in one shape whatever refused it: the guard, a handler, or a route nobody registered.
func TestEveryRefusalIsAProblemWithACode(t *testing.T) {
	srv, _ := newServer(t)
	for _, c := range []struct {
		r    *http.Request
		code string
	}{
		{localRequest(http.MethodGet, "/api/frontier?nonsense=1", nil), "unknown-parameter"},
		{localRequest(http.MethodGet, "/api/no-such-route", nil), "not-found"},
		{localRequest(http.MethodPost, "/api/discovery/pause", nil), "control-header-missing"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, c.r)
		if p := problemOf(t, rec); string(p.Code) != c.code {
			t.Errorf("%s %s answered %q, want %q", c.r.Method, c.r.URL, p.Code, c.code)
		}
	}
}

// Without a session, the refusal names ABOM's sign-in page, saying why the session ended where one
// did, and never GitHub's: the interface asks by itself, and a session that ended unused or signed
// out would otherwise be signed straight back in, with nobody there.
func TestASignInRefusalNamesThePageThatSaysWhy(t *testing.T) {
	srv, _, _ := controlServer(t, "")
	srv.Access = signedIn
	for session, want := range map[string]string{
		"":            "/auth/",
		"ended:idle":  "/auth/?signin=idle",
		"ended:ended": "/auth/?signin=ended",
		"ended:<b>":   "/auth/?signin=%3Cb%3E",
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, as(session, localRequest(http.MethodGet, "/api/frontier", nil)))
		if p := problemOf(t, rec); p.Code != "sign-in-required" || p.Login != want {
			t.Errorf("session %q: problem = %+v, want sign-in-required naming %s", session, p, want)
		}
	}
}

// A failure inside the server is said in its own words, not under the Go package that raised it.
func TestAServerFailureNamesNoGoPackage(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, nil, errors.New("store: reading the frontier: database is locked"))
	if p := problemOf(t, rec); p.Code != "internal" || p.Detail != "reading the frontier: database is locked" {
		t.Errorf("problem = %+v", p)
	}
}

// The codes are a closed list, each with one status: a call naming a code outside it, or a code
// nothing names, fails here rather than reaching a client that cannot switch on it.
func TestEveryProblemNamesAListedCodeAndEveryCodeIsUsed(t *testing.T) {
	listed := listedProblemCodes(t)
	used := usedProblemCodes(t, listed)
	for code, p := range problems {
		if p.status == 0 || p.title == "" {
			t.Errorf("%s has no status or title", code)
		}
		if !used[code] && !p.generic {
			t.Errorf("%s is listed and nothing answers it", code)
		}
	}
	for name, code := range listed {
		if _, ok := problems[code]; !ok {
			t.Errorf("%s is %q, which has no entry in the list", name, code)
		}
	}
}

// listedProblemCodes reads problems.go's constants: constant name -> code.
func listedProblemCodes(t *testing.T) map[string]problemCode {
	t.Helper()
	listed := map[string]problemCode{}
	tree, err := parser.ParseFile(token.NewFileSet(), "problems.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range tree.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			for i, name := range v.Names {
				if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					code, _ := strconv.Unquote(lit.Value)
					listed[name.Name] = problemCode(code)
				}
			}
		}
	}
	return listed
}

// usedProblemCodes is every listed code some call outside problems.go names.
func usedProblemCodes(t *testing.T, listed map[string]problemCode) map[problemCode]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[problemCode]bool{}
	for _, file := range files {
		// problems.go answers writeError's statuses with codes chosen from the list itself.
		if strings.HasSuffix(file, "_test.go") || file == "problems.go" {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, _ := call.Fun.(*ast.Ident)
			if fn == nil {
				return true
			}
			at, named := map[string]int{"writeProblem": 1, "newProblem": 0}[fn.Name]
			if !named || len(call.Args) <= at {
				return true
			}
			name, _ := call.Args[at].(*ast.Ident)
			if name == nil || listed[name.Name] == "" {
				t.Errorf("%s: writeProblem names its code with something other than a constant problems.go lists", file)
				return true
			}
			used[listed[name.Name]] = true
			return true
		})
	}
	return used
}
