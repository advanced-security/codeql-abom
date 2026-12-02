package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/supervisor"
	"github.com/advanced-security/codeql-abom/internal/toolchain"
)

type fakeToolchain struct {
	checks []toolchain.Check
	fresh  bool
	set    map[string]string
	refuse error
}

func (f *fakeToolchain) Checks(_ context.Context, fresh bool) []toolchain.Check {
	f.fresh = fresh
	return f.checks
}

func (f *fakeToolchain) SetTool(_ context.Context, tool, path, _ string) error {
	if f.refuse != nil {
		return f.refuse
	}
	f.set[tool] = path
	return nil
}

type readinessAnswer struct {
	Known  bool              `json:"known"`
	Ready  bool              `json:"ready"`
	Checks []toolchain.Check `json:"checks"`
}

func readReadiness(t *testing.T, s *Server, query string) readinessAnswer {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, localRequest("GET", "/api/authoring/readiness"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("readiness answered %d: %s", w.Code, w.Body.String())
	}
	var got readinessAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReadinessIsUnknownWhereNothingChecksIt(t *testing.T) {
	s, _ := newServer(t)
	got := readReadiness(t, s, "")
	if got.Known || got.Ready || got.Checks == nil || len(got.Checks) != 0 {
		t.Errorf("a server with no toolchain answered %+v", got)
	}
}

func TestASingleProblemMakesTheLoopNotReady(t *testing.T) {
	s, _ := newServer(t)
	tc := &fakeToolchain{checks: []toolchain.Check{
		{Key: toolchain.KeyCodeQL, State: toolchain.Ready},
		{Key: toolchain.KeyCopilot, State: toolchain.Problem, Reason: "no Copilot CLI", Remedy: "name one"},
	}}
	s.Toolchain = tc
	got := readReadiness(t, s, "?fresh=1")
	if !got.Known || got.Ready || len(got.Checks) != 2 || !tc.fresh {
		t.Errorf("answered %+v (fresh probe %v)", got, tc.fresh)
	}
	tc.checks[1].State = toolchain.Ready
	if got := readReadiness(t, s, ""); !got.Ready || tc.fresh {
		t.Errorf("with every check ready answered %+v (fresh probe %v)", got, tc.fresh)
	}
}

func TestADiscoveryHoldingCodeQLIsReportedBeforeASessionIsRefused(t *testing.T) {
	s, _ := newServer(t)
	s.Toolchain = &fakeToolchain{checks: []toolchain.Check{{Key: toolchain.KeyCodeQL, State: toolchain.Ready}}}
	s.Discovery = &crawling{state: supervisor.StateWorking}
	got := readReadiness(t, s, "")
	if got.Ready || len(got.Checks) != 2 || got.Checks[1].Key != "codeql-free" || got.Checks[1].Remedy == "" {
		t.Errorf("with discovery running answered %+v", got)
	}
}

// In a cluster a session works in a Job whose image holds the Copilot CLI, ql-mcp and CodeQL, and
// takes none of this process's, so what the coordinator itself runs says nothing about whether one
// can begin: the pack it lands in and the credential its token is minted from do.
func TestASessionElsewhereIsReadyOnThePackAndTheCredentialAlone(t *testing.T) {
	s, _ := newServer(t)
	s.Toolchain = &fakeToolchain{checks: []toolchain.Check{
		{Key: toolchain.KeyPack, State: toolchain.Ready},
		{Key: toolchain.KeyCodeQL, State: toolchain.Problem, Reason: "no CodeQL"},
		{Key: toolchain.KeyCopilot, State: toolchain.Problem, Reason: "no Copilot CLI"},
		{Key: toolchain.KeyQLMCP, State: toolchain.Problem, Reason: "no ql-mcp"},
		{Key: toolchain.KeyToken, State: toolchain.Ready},
	}}
	s.Discovery, s.SessionsElsewhere = &crawling{state: supervisor.StateWorking}, true
	got := readReadiness(t, s, "")
	if !got.Ready || len(got.Checks) != 2 || got.Checks[0].Key != toolchain.KeyPack || got.Checks[1].Key != toolchain.KeyToken {
		t.Errorf("a cluster's readiness answered %+v; want the pack and the credential, ready", got)
	}
}

// refusingAuthoring is a cluster's sessions, which no session can work on, for why.
type refusingAuthoring struct {
	*fakeAuthoring
	why error
}

func (r refusingAuthoring) Refusal() error { return r.why }

// A listener can become verified between the two times a readiness check asks why sessions are
// refused. The second answer is then nil, and calling Error on it would abort the request. The
// check keeps the first answer.
func TestAReadinessCheckKeepsTheRefusalItRead(t *testing.T) {
	s, _ := newServer(t)
	s.Toolchain = &fakeToolchain{checks: []toolchain.Check{
		{Key: toolchain.KeyPack, State: toolchain.Ready}, {Key: toolchain.KeyToken, State: toolchain.Ready},
	}}
	s.SessionsElsewhere = true
	s.Authoring = &clearingRefusal{refusingAuthoring: refusingAuthoring{fakeAuthoring: &fakeAuthoring{},
		why: errors.New("no listener is verified")}}
	got := readReadiness(t, s, "")
	if got.Ready || len(got.Checks) != 3 || got.Checks[2].Reason != "no listener is verified" {
		t.Errorf("readiness answered %+v; want the refusal it first read, and not to panic", got)
	}
}

// clearingRefusal is refused on the first ask and not on the next, as a listener verified between them.
type clearingRefusal struct {
	refusingAuthoring
	calls int
}

func (c *clearingRefusal) Refusal() error {
	c.calls++
	if c.calls == 1 {
		return c.why
	}
	return nil
}

// A cluster that refuses every session says why among what a session needs, so the panel says so
// before you press Start.
func TestAClusterThatRefusesSessionsSaysWhyInItsReadiness(t *testing.T) {
	s, _ := newServer(t)
	s.Toolchain = &fakeToolchain{checks: []toolchain.Check{
		{Key: toolchain.KeyPack, State: toolchain.Ready}, {Key: toolchain.KeyToken, State: toolchain.Ready},
	}}
	s.SessionsElsewhere = true
	s.Authoring = refusingAuthoring{fakeAuthoring: &fakeAuthoring{}, why: errors.New("no session can check its token from here")}
	got := readReadiness(t, s, "")
	if got.Ready || len(got.Checks) != 3 || got.Checks[2].State != toolchain.Problem ||
		got.Checks[2].Reason != "no session can check its token from here" {
		t.Errorf("a cluster refusing sessions answered %+v; want not ready, saying why", got)
	}
}

func TestAToolPathIsSetOnlyAsAControlActAndAnUnusableOneIsRefused(t *testing.T) {
	s, _ := newServer(t)
	tc := &fakeToolchain{set: map[string]string{}, checks: []toolchain.Check{}}
	s.Toolchain = tc
	if w := control(t, s, http.MethodPut, "/api/authoring/tools/copilot", `{"path":"/opt/copilot","by":"alice"}`); w.Code != http.StatusOK {
		t.Fatalf("setting answered %d: %s", w.Code, w.Body.String())
	}
	if tc.set["copilot"] != "/opt/copilot" {
		t.Errorf("set %v", tc.set)
	}
	tc.refuse = errors.Join(toolchain.ErrUnusable, errors.New("/opt/x is not executable"))
	if w := control(t, s, http.MethodPut, "/api/authoring/tools/codeql", `{"path":"/opt/x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("an unusable path answered %d, want 400", w.Code)
	}
}
