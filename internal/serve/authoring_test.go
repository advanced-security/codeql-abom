package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
)

// fakeAuthoring starts sessions on the store without an agent, and can be told to refuse.
type fakeAuthoring struct {
	store   *store.Store
	refuse  error
	started []int64
	// decisions are the digests each start was handed, of the decision that asked for it.
	decisions []string
	stopped   []int64
	flights   []harness.Flight
	drafted   [][]harness.Picked
	// draftDecisions are the digests each draft was handed, of the decision that asked for it.
	draftDecisions []string
}

func (f *fakeAuthoring) Draft(run int64, queryID string, picked []harness.Picked, by, decision string) (store.AuthoringSession, error) {
	f.drafted = append(f.drafted, picked)
	f.draftDecisions = append(f.draftDecisions, decision)
	if _, err := f.store.StartDraftSession(run, queryID, by, "claude-opus-5"); err != nil {
		return store.AuthoringSession{}, err
	}
	drafts, err := f.store.DraftSessions(run)
	if err != nil {
		return store.AuthoringSession{}, err
	}
	return drafts[0].AuthoringSession, nil
}

func (f *fakeAuthoring) StopDraft(int64) bool { return len(f.drafted) > 0 }

func (f *fakeAuthoring) Start(request int64, by, decision string) (store.AuthoringSession, error) {
	if f.refuse != nil {
		return store.AuthoringSession{}, f.refuse
	}
	f.started, f.decisions = append(f.started, request), append(f.decisions, decision)
	if _, err := f.store.StartAuthoringSession(request, by, "claude-opus-5"); err != nil {
		return store.AuthoringSession{}, err
	}
	all, err := f.store.AuthoringSessions(request)
	if err != nil {
		return store.AuthoringSession{}, err
	}
	return all[0], nil
}

func (f *fakeAuthoring) Stop(request int64) bool {
	for _, r := range f.started {
		if r == request {
			f.stopped = append(f.stopped, request)
			return true
		}
	}
	return false
}

func (f *fakeAuthoring) InFlight(request int64) []harness.Flight {
	for _, r := range f.started {
		if r == request {
			return f.flights
		}
	}
	return nil
}

// crawling is discovery in a given state.
type crawling struct {
	fakeDiscovery
	state string
}

func (c *crawling) Status() supervisor.Status { return supervisor.Status{State: c.state} }

func authoringServer(t *testing.T) (*Server, *store.Store, *fakeAuthoring, int64) {
	t.Helper()
	s, st := newServer(t)
	f := &fakeAuthoring{store: st}
	s.Authoring = f
	id, err := st.SaveQueryRequest(store.QueryRequest{Description: "d", Compliant: "c",
		NonCompliant: "n", RequestedBy: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	return s, st, f, id
}

func sessionGet(t *testing.T, s *Server, path string, out any) int {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, localRequest(http.MethodGet, path, nil))
	if w.Code == http.StatusOK && out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("decoding %s: %v\n%s", path, err, w.Body.String())
		}
	}
	return w.Code
}

// While the sessions this server runs are refused, a session waiting says on itself why it cannot begin,
// wherever it is read, so its card can say why it has not; a session that is not waiting says nothing of
// it, and neither does one waiting only its turn.
func TestAWaitingSessionSaysWhyItCannotBeginWhileSessionsAreRefused(t *testing.T) {
	s, st, f, request := authoringServer(t)
	ended, err := st.StartAuthoringSession(request, "operator", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EndAuthoringSession(ended, store.SessionFinished, "done"); err != nil {
		t.Fatal(err)
	}
	waiting, err := st.QueueAuthoringSession(request, "operator", "test", "")
	if err != nil {
		t.Fatal(err)
	}
	run, _ := pickedRun(t, st)
	drafting, err := st.QueueDraftSession(run, "acme/a", "operator", "test", "",
		[]store.DraftPick{{Repository: "octo/app", Kind: store.RequestMissed}})
	if err != nil {
		t.Fatal(err)
	}
	type session struct {
		RowID int64  `json:"rowId"`
		Held  string `json:"held"`
	}
	read := func() map[string]string {
		held := map[string]string{}
		var listed struct{ Sessions, Drafts, Items []session }
		for _, path := range []string{fmt.Sprintf("/api/query-requests/%d/sessions", request), fmt.Sprintf("/api/runs/%d/drafts", run),
			fmt.Sprintf("/api/authoring-sessions?request=%d", request), fmt.Sprintf("/api/authoring-sessions?run=%d", run)} {
			listed.Sessions, listed.Drafts, listed.Items = nil, nil, nil
			if code := sessionGet(t, s, path, &listed); code != http.StatusOK {
				t.Fatalf("%s answered %d", path, code)
			}
			for _, a := range append(append(listed.Sessions, listed.Drafts...), listed.Items...) {
				held[fmt.Sprintf("%s %d", path, a.RowID)] = a.Held
			}
		}
		var one session
		path := fmt.Sprintf("/api/authoring-sessions/%d", waiting)
		if code := sessionGet(t, s, path, &one); code != http.StatusOK {
			t.Fatalf("%s answered %d", path, code)
		}
		held[fmt.Sprintf("%s %d", path, one.RowID)] = one.Held
		return held
	}
	why := "no session can reach Copilot: no listener of the egress proxy for authoring sessions is ready"
	s.Authoring = refusingAuthoring{fakeAuthoring: f, why: errors.New(why)}
	held := read()
	for _, want := range []struct {
		path    string
		session int64
		held    string
	}{
		{fmt.Sprintf("/api/query-requests/%d/sessions", request), waiting, why},
		{fmt.Sprintf("/api/query-requests/%d/sessions", request), ended, ""},
		{fmt.Sprintf("/api/runs/%d/drafts", run), drafting, why},
		{fmt.Sprintf("/api/authoring-sessions?request=%d", request), waiting, why},
		{fmt.Sprintf("/api/authoring-sessions?request=%d", request), ended, ""},
		{fmt.Sprintf("/api/authoring-sessions?run=%d", run), drafting, why},
		{fmt.Sprintf("/api/authoring-sessions/%d", waiting), waiting, why},
	} {
		if got, ok := held[fmt.Sprintf("%s %d", want.path, want.session)]; !ok || got != want.held {
			t.Errorf("%s says session %d is held %q (listed %v); want %q", want.path, want.session, got, ok, want.held)
		}
	}
	s.Authoring = f
	for at, got := range read() {
		if got != "" {
			t.Errorf("with sessions not refused %s says it is held: %q", at, got)
		}
	}
}

// A session spends somebody's credits and writes into their pack, so a page on another origin
// must not be able to start one, exactly as it cannot start discovery.
func TestStartingASessionIsAGuardedControl(t *testing.T) {
	s, _, _, id := authoringServer(t)
	path := fmt.Sprintf("/api/query-requests/%d/sessions", id)
	w := control(t, s, http.MethodPost, path, `{"by":"operator"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("start answered %d: %s", w.Code, w.Body.String())
	}
	var got store.AuthoringSession
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.State != store.SessionRunning ||
		got.StartedBy != "operator" {
		t.Errorf("started %+v (%v)", got, err)
	}
}

// ql-mcp's CodeQL runs take none of ABOM's locks, and a crawl shares their cache: a session asked
// for while discovery works is refused, not left to stall the crawl for its whole length.
func TestASessionIsRefusedWhileDiscoveryIsOn(t *testing.T) {
	for _, state := range []string{supervisor.StateWorking, supervisor.StateIdle, supervisor.StatePausing} {
		s, _, f, id := authoringServer(t)
		s.Discovery = &crawling{state: state}
		w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "discovery") {
			t.Errorf("discovery %s: answered %d %s, want 409 naming discovery", state, w.Code, w.Body.String())
		}
		if len(f.started) != 0 {
			t.Errorf("discovery %s: a session started", state)
		}
	}
	for _, state := range []string{supervisor.StatePaused, supervisor.StateStopped} {
		s, _, _, id := authoringServer(t)
		s.Discovery = &crawling{state: state}
		if w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`); w.Code != http.StatusOK {
			t.Errorf("discovery %s: answered %d %s", state, w.Code, w.Body.String())
		}
	}
}

// In a cluster a session works in its own Job and takes none of this process's CodeQL, so discovery
// working is no reason to refuse one.
func TestASessionElsewhereStartsWhileDiscoveryWorks(t *testing.T) {
	s, _, f, id := authoringServer(t)
	s.Discovery, s.SessionsElsewhere = &crawling{state: supervisor.StateWorking}, true
	if w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`); w.Code != http.StatusOK || len(f.started) != 1 {
		t.Errorf("answered %d %s with %d started; want the session asked for", w.Code, w.Body.String(), len(f.started))
	}
}

// In a cluster a session's worker installs nothing, so a session or draft on a pack locking what the
// image does not hold is refused as a Test of it is, before the pool mints a token or queues it. Beside
// this server a session installs what the pack locks, so nothing is checked there.
func TestASessionElsewhereOnAPackLockingWhatWorkersDoNotHoldIsRefused(t *testing.T) {
	s, st, f, id := authoringServer(t)
	run, _ := pickedRun(t, st)
	s.PackHeld = func() error { return &runner.UnheldError{Missing: []string{"acme/helpers@1.2.3"}} }
	s.SessionsElsewhere = true
	for _, ask := range []struct{ path, body string }{
		{fmt.Sprintf("/api/query-requests/%d/sessions", id), `{}`},
		{fmt.Sprintf("/api/runs/%d/drafts", run), `{"queryId":"acme/a","evidence":[{"repository":"octo/quiet","kind":"missed"}]}`},
	} {
		w := control(t, s, http.MethodPost, ask.path, ask.body)
		if p := problemOf(t, w); p.Code != problemPackUnheld || w.Code != http.StatusConflict ||
			!strings.Contains(p.Detail, "acme/helpers@1.2.3") {
			t.Errorf("%s answered %d %+v, want 409 %s naming acme/helpers@1.2.3", ask.path, w.Code, p, problemPackUnheld)
		}
	}
	if len(f.started) != 0 || len(f.drafted) != 0 {
		t.Fatalf("the pool was asked for %d sessions and %d drafts on a pack its workers cannot resolve", len(f.started), len(f.drafted))
	}
	s.SessionsElsewhere = false
	if w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{}`); w.Code != http.StatusOK {
		t.Errorf("a session beside this server answered %d %s", w.Code, w.Body.String())
	}
}

// A session that waits its turn is checked again as it begins against the decision that asked for
// it, so the route hands that decision over with the request.
func TestStartingASessionHandsOverTheDecisionThatAskedForIt(t *testing.T) {
	s, st, f, id := authoringServer(t)
	if w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`); w.Code != http.StatusOK {
		t.Fatalf("start answered %d: %s", w.Code, w.Body.String())
	}
	if len(f.decisions) != 1 || f.decisions[0] == "" {
		t.Fatalf("the session was handed decisions %q", f.decisions)
	}
	d, err := st.VerifiedDecision(f.decisions[0])
	if err != nil || d.Operation() != authz.OpAuthoring || !d.Allowed() {
		t.Errorf("the decision handed over verifies as %v, %v", d.Operation(), err)
	}
}

func TestARefusedSessionSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		refuse error
		want   int
	}{
		{harness.ErrNoAgent, http.StatusBadRequest},
		{harness.ErrBusy, http.StatusConflict},
		{fmt.Errorf("request 1: %w", store.ErrSessionUnderWay), http.StatusConflict},
		{fmt.Errorf("request 9: %w", store.ErrNoQueryRequest), http.StatusNotFound},
		{errors.New("actions/unpinned-tag is not a query in the pack"), http.StatusBadRequest},
	} {
		s, _, f, id := authoringServer(t)
		f.refuse = tc.refuse
		w := control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`)
		if w.Code != tc.want || !strings.Contains(w.Body.String(), strings.SplitN(tc.refuse.Error(), ";", 2)[0]) {
			t.Errorf("%v: answered %d %s, want %d with the reason", tc.refuse, w.Code, w.Body.String(), tc.want)
		}
	}
	s, _ := newServer(t)
	w := control(t, s, http.MethodPost, "/api/query-requests/1/sessions", `{"by":"operator"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "query pack") {
		t.Errorf("a server with no authoring answered %d %s", w.Code, w.Body.String())
	}
}

type sessionsAnswer struct {
	Sessions []store.AuthoringSession `json:"sessions"`
	InFlight []harness.Flight         `json:"inFlight"`
}

// What CodeQL is doing on the agent's behalf right now is the one thing the store cannot say.
func TestARequestsSessionsAreListedWithTheCodeQLUnderWay(t *testing.T) {
	s, _, f, id := authoringServer(t)
	path := fmt.Sprintf("/api/query-requests/%d/sessions", id)
	var empty sessionsAnswer
	if code := sessionGet(t, s, path, &empty); code != http.StatusOK || empty.Sessions == nil ||
		len(empty.Sessions) != 0 || empty.InFlight == nil {
		t.Fatalf("no sessions answered %d %+v", code, empty)
	}
	f.flights = []harness.Flight{{Tool: "ql-mcp-codeql_test_run", Subject: "test/A", Step: "tests",
		Since: time.Now()}}
	if w := control(t, s, http.MethodPost, path, `{"by":"operator"}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	var got sessionsAnswer
	sessionGet(t, s, path, &got)
	if len(got.Sessions) != 1 || len(got.InFlight) != 1 || got.InFlight[0].Subject != "test/A" {
		t.Errorf("listed %+v", got)
	}
}

func TestStoppingASessionNobodyIsRunningIsAConflict(t *testing.T) {
	s, _, f, id := authoringServer(t)
	stop := fmt.Sprintf("/api/query-requests/%d/sessions/stop", id)
	if w := control(t, s, http.MethodPost, stop, ""); w.Code != http.StatusConflict {
		t.Errorf("stopping nothing answered %d", w.Code)
	}
	control(t, s, http.MethodPost, fmt.Sprintf("/api/query-requests/%d/sessions", id), `{"by":"operator"}`)
	if w := control(t, s, http.MethodPost, stop, ""); w.Code != http.StatusOK || len(f.stopped) != 1 {
		t.Errorf("stop answered %d %s", w.Code, w.Body.String())
	}
}

// Paging stays on one complete snapshot even when the reader visits a session route.
func TestATimelineIsReadOnFromWhereTheReaderLeftOff(t *testing.T) {
	s, st, _, id := authoringServer(t)
	session, err := st.StartAuthoringSession(id, "operator", "claude-opus-5")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, tool := range []string{"bash", "view", "ql-mcp-codeql_test_run"} {
		rowID, err := st.RecordAuthoringEvent(store.AuthoringEvent{SessionID: session, At: "2026-09-23T12:00:00Z",
			Hook: "pre-tool-use", Tool: tool, Decision: "allowed"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rowID)
	}
	var all store.AuditPage
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/events?limit=1", session), &all); code != http.StatusOK ||
		len(all.Items) != 1 || all.Through != ids[2] || all.Total != 3 {
		t.Fatalf("answered %d %+v", code, all)
	}
	var later store.AuditPage
	sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/events?cursor=%s", session, all.NextCursor), &later)
	if len(later.Items) != 2 || later.Items[0].RowID != ids[1] || later.Through != ids[2] {
		t.Errorf("after %d: %+v", ids[0], later)
	}
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/events?since=1", session), nil); code != http.StatusBadRequest {
		t.Errorf("an undeclared term answered %d", code)
	}
}

// The request lists the trees its sessions printed without shipping them; a reader who clicks one
// is sent that tree alone.
func TestThePrintedTreesOfARequestAreListedAndReadOneAtATime(t *testing.T) {
	s, st, _, id := authoringServer(t)
	session, err := st.StartAuthoringSession(id, "operator", "claude-opus-5")
	if err != nil {
		t.Fatal(err)
	}
	tree := "#10000 UsesStep\n"
	ast, err := st.RecordAuthoringAST(store.AuthoringAST{SessionID: session, QueryID: "acme/a",
		PrintedAt: "2026-09-23T12:00:00Z", Query: "PrintAST", Database: "test/A/A.testproj", Body: tree,
		CLIVersion: "2.27.1"})
	if err != nil {
		t.Fatal(err)
	}

	var listed struct {
		ASTs []store.AuthoringAST `json:"asts"`
	}
	if code := sessionGet(t, s, fmt.Sprintf("/api/query-requests/%d/asts", id), &listed); code != http.StatusOK ||
		len(listed.ASTs) != 1 || listed.ASTs[0].Body != "" || listed.ASTs[0].Size != len(tree) {
		t.Fatalf("listed %d %+v", code, listed)
	}
	var one store.AuthoringAST
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-asts/%d", ast), &one); code != http.StatusOK ||
		one.Body != tree || one.RequestID != id {
		t.Errorf("read %d %+v", code, one)
	}
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-asts/%d", ast+1), nil); code != http.StatusNotFound {
		t.Errorf("a tree nobody printed answered %d", code)
	}
	var none struct {
		ASTs []store.AuthoringAST `json:"asts"`
	}
	if sessionGet(t, s, "/api/query-requests/999/asts", &none); none.ASTs == nil {
		t.Error("no trees answered null rather than an empty list")
	}
}

// An event names the tree it printed by digest, within its session, and a reader following that name
// is sent the tree; a name that is not a digest is refused, and one nobody printed is not found.
func TestAPrintedTreeIsReadByTheDigestItsEventNames(t *testing.T) {
	s, st, _, id := authoringServer(t)
	session, err := st.StartAuthoringSession(id, "operator", "claude-opus-5")
	if err != nil {
		t.Fatal(err)
	}
	tree := "#10000 UsesStep\n"
	if _, err := st.RecordAuthoringAST(store.AuthoringAST{SessionID: session, QueryID: "acme/a",
		PrintedAt: "2026-09-23T12:00:00Z", Query: "PrintAST", Database: "test/A/A.testproj", Body: tree,
		CLIVersion: "2.27.1"}); err != nil {
		t.Fatal(err)
	}

	var one store.AuthoringAST
	digest := store.TreeDigest(tree)
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/asts/%s", session, digest), &one); code != http.StatusOK ||
		one.Body != tree || one.Digest != digest {
		t.Errorf("read %d %+v", code, one)
	}
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/asts/%s", session,
		store.TreeDigest("another tree")), nil); code != http.StatusNotFound {
		t.Errorf("a tree nobody printed answered %d", code)
	}
	if code := sessionGet(t, s, fmt.Sprintf("/api/authoring-sessions/%d/asts/12", session), nil); code != http.StatusBadRequest {
		t.Errorf("a name that is not a digest answered %d", code)
	}
}
