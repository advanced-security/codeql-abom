package store

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
)

// A Demo's history is built in one pass, and every row it holds must read as written when the history
// says, or the instance asserts a session that ended before it began. So a store opened with a clock
// stamps what it writes, and what it signs, with that clock and with nothing else.
func TestAStoreStampsWhatItWritesAndSignsWithItsClock(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	s, err := openTestStore(t, filepath.Join(t.TempDir(), "abom.db"),
		Options{AuthzDir: t.TempDir(), Now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if got := s.Now(); !got.Equal(at) {
		t.Fatalf("Now() = %s, want the store's clock, %s", got, at)
	}

	request, err := s.SaveQueryRequest(QueryRequest{Description: "Report a step that runs on a self-hosted runner.",
		Compliant: "runs-on: ubuntu-latest", NonCompliant: "runs-on: self-hosted",
		Kind: RequestMissed, RequestedBy: "avery-analyst"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DecideTarget(request, "acme/self-hosted-runner", "the request names a runner"); err != nil {
		t.Fatal(err)
	}
	session, err := s.StartAuthoringSession(request, "avery-analyst", "a-model")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordAuthoringEvent(AuthoringEvent{SessionID: session, At: at.Format(time.RFC3339Nano),
		Hook: "message", Tool: "agent", Decision: "noted"}); err != nil {
		t.Fatal(err)
	}
	if err := s.EndAuthoringSession(session, SessionFinished, "done"); err != nil {
		t.Fatal(err)
	}
	decision, err := s.Decide(context.Background(), authz.Request{Operation: authz.OpQueryRequest,
		Principal: authz.Local(""), Subject: "request", Allow: true})
	if err != nil {
		t.Fatal(err)
	}

	second, nano := at.Format(time.RFC3339), at.Format(time.RFC3339Nano)
	for _, c := range []struct{ what, query, want string }{
		{"the request's creation", `SELECT created_at FROM abom_query_request WHERE row_id = ?`, second},
		{"the request's target decision", `SELECT updated_at FROM abom_query_request WHERE row_id = ?`, second},
		{"the session's start", `SELECT started_at FROM abom_authoring_session WHERE request_id = ?`, second},
		{"the session's end", `SELECT ended_at FROM abom_authoring_session WHERE request_id = ?`, second},
		{"the event's arrival", `SELECT e.received_at FROM abom_authoring_event e
			JOIN abom_authoring_session s ON s.row_id = e.session_id WHERE s.request_id = ?`, nano},
	} {
		var got string
		if err := s.db.QueryRow(c.query, request).Scan(&got); err != nil {
			t.Fatalf("reading %s: %v", c.what, err)
		}
		if got != c.want {
			t.Errorf("%s is stamped %s, want the store's clock, %s", c.what, got, c.want)
		}
	}
	if got := decision.IssuedAt(); got != nano {
		t.Errorf("the decision was issued at %s, want the store's clock, %s", got, nano)
	}
	var logged string
	if err := s.db.QueryRow(`SELECT recorded_at FROM abom_authz_log WHERE digest = ?`,
		decision.Digest()).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(logged, at.Format("2006-01-02T15:04:05")) {
		t.Errorf("the decision was logged at %s, want the store's clock, %s", logged, nano)
	}
}

// A stamp that reads the wall clock rather than the store's is a row a replayed history dates to the
// moment it was built, after everything it records.
func TestEveryStampTheStoreWritesComesFromItsClock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var stray []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		positions := token.NewFileSet()
		file, err := parser.ParseFile(positions, name, body, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.SelectorExpr)
			if !ok || call.Sel.Name != "Now" {
				return true
			}
			if pkg, ok := call.X.(*ast.Ident); ok && pkg.Name == "time" && !clockSource(file, call.Pos()) {
				stray = append(stray, positions.Position(call.Pos()).String())
			}
			return true
		})
	}
	if len(stray) > 0 {
		t.Errorf("these read the wall clock instead of the store's: %s", strings.Join(stray, ", "))
	}
}

// clockSource is whether pos lies in the one function that falls back to the wall clock for a store
// given none.
func clockSource(file *ast.File, pos token.Pos) bool {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "wallClock" && fn.Pos() <= pos && pos <= fn.End() {
			return true
		}
	}
	return false
}

// now is the wall clock as the store writes it, for a fixture written by a store given no clock.
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
