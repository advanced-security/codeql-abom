package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/ghauth"
	"github.com/advanced-security/codeql-abom/internal/store"
)

func concrete(pattern string) (string, string) {
	method, path, _ := strings.Cut(pattern, " ")
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") {
			parts[i] = "1"
		}
	}
	return method, strings.Join(parts, "/")
}

func headDecision(t *testing.T, s *store.Store, authzDir string) (authz.Decision, int64) {
	t.Helper()
	head, ok, err := s.Head()
	if err != nil || !ok {
		t.Fatalf("nothing logged: %v", err)
	}
	bundle, err := authz.ReadBundle(authzDir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := bundle.DecisionOf(head, s, nil)
	if err != nil {
		t.Fatalf("the head of the log is not a decision that verifies: %v", err)
	}
	return d, head.Seq
}

// decided is every route whose writes are controls, as a server with nothing configured serves them.
func decided() []route {
	var out []route
	for _, rt := range (&Server{}).table() {
		if rt.mutation() && rt.access == session {
			out = append(out, rt)
		}
	}
	return out
}

// Every mutation the API serves is an operation the guard registry holds, and no route names an
// operation nothing decides. A route added without one fails here, before anyone can reach it.
func TestEveryAPIMutationIsARegisteredOperation(t *testing.T) {
	for _, rt := range (&Server{}).table() {
		isDecided := rt.mutation() && rt.access == session
		switch _, known := authz.Lookup(rt.op); {
		case isDecided && rt.op == "":
			t.Errorf("%s is a mutation no operation names; give its route an op", rt.pattern)
		case isDecided && !known:
			t.Errorf("%s names %q, which the guard registry does not hold", rt.pattern, rt.op)
		case !isDecided && rt.op != "":
			t.Errorf("%s names %q, and nothing decides it", rt.pattern, rt.op)
		}
	}
}

// Each control is refused at the boundary without the control header, and otherwise decided, signed
// and logged before its handler runs, the decision naming its operation, its route and the digest of
// exactly what was asked.
func TestEveryAPIMutationSignsItsDecisionBeforeActing(t *testing.T) {
	s, st, dir := controlServer(t, "")
	s.Verify = func(context.Context) (ghauth.Identity, error) {
		return ghauth.Identity{}, errors.New("an untrusted request reached the identity reader")
	}
	routes := s.routing()
	body := `{"asked":true}`
	sum := sha256.Sum256([]byte(body))
	for _, rt := range decided() {
		t.Run(rt.pattern, func(t *testing.T) {
			method, path := concrete(rt.pattern)
			before, _, _ := st.Head()
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, boundaryRequest(method, path, "{}", false))
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), controlHeader) {
				t.Errorf("unguarded mutation answered %d: %s", w.Code, w.Body.String())
			}
			if after, _, _ := st.Head(); after.Seq != before.Seq {
				t.Error("a control refused at the boundary was logged")
			}

			var reached string
			guard := s.guardRequests(routes, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				reached = string(got)
			}))
			r := localRequest(method, path, strings.NewReader(body))
			r.Header.Set(controlHeader, "1")
			guard.ServeHTTP(httptest.NewRecorder(), r)

			if reached != body {
				t.Fatalf("the handler received %q; want the request as asked", reached)
			}
			d, _ := headDecision(t, st, dir)
			if d.Operation() != rt.op || !d.Allowed() || d.Subject() != "abom/route:"+rt.pattern {
				t.Errorf("decided %s %s allowed=%v; want %s for this route", d.Operation(), d.Subject(), d.Allowed(), rt.op)
			}
			if !strings.Contains(string(d.Evidence()), hex.EncodeToString(sum[:])) {
				t.Errorf("the evidence does not bind the request body: %s", d.Evidence())
			}
		})
	}
}

// A request the boundary refuses never reaches its handler and is not logged: a page in any
// browser can send one, and signing each would let it grow the append-only log without end.
func TestARequestTheBoundaryRefusesIsNotLogged(t *testing.T) {
	s, st, _ := controlServer(t, "")
	reached := false
	guard := s.guardRequests(s.routing(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	r := localRequest(http.MethodPost, "/api/discovery/start", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.Header.Set(controlHeader, "1")
	w := httptest.NewRecorder()
	guard.ServeHTTP(w, r)

	if reached || w.Code != http.StatusForbidden {
		t.Errorf("a cross-site control answered %d and reached=%v", w.Code, reached)
	}
	if _, ok, _ := st.Head(); ok {
		t.Error("a boundary refusal was logged")
	}
}

// Unrecorded is undone: when the decision cannot be signed and logged, the control is not acted on.
func TestAControlWhoseDecisionCannotBeRecordedIsNotActedOn(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _, _ := controlServer(t, blocked)
	reached := false
	guard := s.guardRequests(s.routing(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	r := localRequest(http.MethodPost, "/api/discovery/start", nil)
	r.Header.Set(controlHeader, "1")
	w := httptest.NewRecorder()
	guard.ServeHTTP(w, r)

	if reached || w.Code != http.StatusServiceUnavailable {
		t.Errorf("an unrecorded control answered %d and reached=%v", w.Code, reached)
	}
}

// A role too low for an operation is refused before anything of the request is read, so a viewer
// cannot make the server hold a large body to refuse it.
func TestARoleTooLowIsRefusedBeforeTheBodyIsRead(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	r := localRequest(http.MethodPut, "/api/owned-scope", io.LimitReader(neverEnding('x'), maxControlBody+1))
	r.Header.Set(controlHeader, "1")
	if w := serveAs(s, "viewer", r); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), string(problemRoleTooLow)) {
		t.Errorf("a viewer's oversized declaration answered %d: %.200s", w.Code, w.Body.String())
	}
}

// No control sends more than a declaration naming each repository it includes, so a larger body is
// refused before anything is decided.
func TestAControlLargerThanAnyControlIsRefusedUndecided(t *testing.T) {
	s, st, _ := controlServer(t, "")
	r := localRequest(http.MethodPut, "/api/owned-scope", io.LimitReader(neverEnding('x'), 8<<20))
	r.Header.Set(controlHeader, "1")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an 8 MiB declaration answered %d: %.200s", w.Code, w.Body.String())
	}
	if _, logged, _ := st.Head(); logged {
		t.Error("a control too large to be one was decided")
	}
}

// An operation the registry does not hold names no role, so nothing can be judged against it: it is
// refused, never allowed for want of a rule.
func TestAnOperationNobodyRegisteredIsRefused(t *testing.T) {
	s, st, _ := controlServer(t, "")
	reached := false
	rt := route{pattern: "POST /api/unregistered", h: func(http.ResponseWriter, *http.Request) { reached = true },
		op: "abom/no-such-operation"}
	w := httptest.NewRecorder()
	r := localRequest(http.MethodPost, "/api/unregistered", nil)
	r.Header.Set(controlHeader, "1")
	if _, ok := s.recordControl(w, r, rt); ok || reached || w.Code != http.StatusForbidden {
		t.Errorf("an unregistered operation was decided: %d %s", w.Code, w.Body.String())
	}
	if _, logged, _ := st.Head(); logged {
		t.Error("an unregistered operation was logged")
	}
}

// A refusal is signed and kept for good, so one person refused over and over is answered without
// another signature once they have been refused enough to know.
func TestRefusalsOnePersonKeepsAskingForAreNotAllSigned(t *testing.T) {
	s, st, _ := controlServer(t, "")
	s.Access = signedIn
	at := time.Unix(1_000_000, 0)
	s.refusals.Now = func() time.Time { return at }
	limited := 0
	for range refusalBurst + 20 {
		r := localRequest(http.MethodPost, "/api/discovery/start", nil)
		r.Header.Set(controlHeader, "1")
		if serveAs(s, "viewer", r).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	head, _, err := st.Head()
	if err != nil {
		t.Fatal(err)
	}
	if limited != 20 || head.Seq != refusalBurst {
		t.Errorf("%d refusals were answered without signing, and %d were logged; want 20 and %d",
			limited, head.Seq, refusalBurst)
	}
	r := localRequest(http.MethodPut, "/api/views/mine", strings.NewReader(`{"terms":"scope=owned"}`))
	r.Header.Set(controlHeader, "1")
	if w := serveAs(s, "operator", r); w.Code != http.StatusOK {
		t.Errorf("another person's control answered %d once the viewer was limited: %s", w.Code, w.Body.String())
	}
}

// Refusals are limited on the clock their decisions are dated by, so a history replayed on a clock it
// moves is limited as it was when it happened, not by how quickly it is replayed.
func TestRefusalsAreLimitedOnTheClockTheyAreDatedBy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	at := time.Unix(1_000_000, 0)
	st, err := store.Open(path, store.Options{BulkLoad: true, AuthzDir: store.DefaultAuthzDir(path),
		Now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	verifiedAs(t, st, "operator")
	s := &Server{Store: st, coverage: coverageCache{settled: make(chan struct{}, 64)}}
	s.Access = signedIn
	for i := range refusalBurst + 5 {
		at = at.Add(refusalEvery + time.Second)
		r := localRequest(http.MethodPost, "/api/discovery/start", nil)
		r.Header.Set(controlHeader, "1")
		if w := serveAs(s, "viewer", r); w.Code != http.StatusForbidden {
			t.Fatalf("refusal %d, %s after the one before it, answered %d: %.200s", i+1, refusalEvery+time.Second,
				w.Code, w.Body.String())
		}
	}
}

// neverEnding is an endless body of one byte.
type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}
