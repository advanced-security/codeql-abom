package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/ingest"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
)

const testCodeQL = "2.27.6"

var testPersonas = []Persona{
	{Username: "avery-analyst", Name: "Avery", Role: authz.RoleAnalyst},
	{Username: "omar-operator", Name: "Omar", Role: authz.RoleOperator},
	{Username: "val-viewer", Name: "Val", Role: authz.RoleViewer},
}

// instance is a Demo-shaped instance: a workspace, the query pack in it, and its store.
type instance struct {
	demo, pack string
	st         *store.Store
}

func newInstance(t *testing.T, clock func() time.Time) instance {
	t.Helper()
	demo := t.TempDir()
	pack := filepath.Join(demo, "ql")
	if _, err := customql.Scaffold(pack, testCodeQL); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(demo, "abom.db"), store.Options{AuthzDir: filepath.Join(demo, "authz"),
		Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	return instance{demo: demo, pack: pack, st: st}
}

// selfHostedQuery is the query the fake session leaves in the pack.
const selfHostedQuery = `/**
 * @name Self-hosted runner reached from a pull request
 * @kind problem
 * @id acme/self-hosted
 */

import actions

from Job job
where job.getARunsOnLabel() = "self-hosted"
select job, "This job runs on a self-hosted runner."
`

// fakeAgent records a session as the local harness does.
type fakeAgent struct {
	records harness.Records
	pack    string
	done    chan struct{}
}

func (a *fakeAgent) Start(request int64, by, _ string) (store.AuthoringSession, error) {
	id, err := a.records.StartAuthoringSession(request, by, "a-model")
	if err != nil {
		return store.AuthoringSession{}, err
	}
	go a.work(request, id)
	sessions, err := a.records.AuthoringSessions(request)
	if err != nil {
		return store.AuthoringSession{}, err
	}
	return sessions[0], nil
}

func (a *fakeAgent) work(request, id int64) {
	defer close(a.done)
	at := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	event := func(e store.AuthoringEvent) {
		e.SessionID, e.At = id, at()
		if _, err := a.records.RecordAuthoringEvent(e); err != nil {
			panic(err)
		}
	}
	write := func(rel, body string) {
		path := filepath.Join(a.pack, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			panic(err)
		}
	}
	event(store.AuthoringEvent{Hook: harness.HookSessionStart, Tool: "session", Decision: harness.DecisionNoted})
	if err := a.records.DecideTarget(request, "acme/self-hosted", "the request names a runner"); err != nil {
		panic(err)
	}
	write("src/SelfHosted.md", "# Self-hosted runner\n")
	event(store.AuthoringEvent{Hook: harness.HookPostToolUse, Tool: "create", Decision: harness.DecisionSucceeded,
		Step: harness.StepHelp, Subject: "src/SelfHosted.md",
		Detail: "wrote " + filepath.Join(a.pack, "src", "SelfHosted.md")})
	write("src/SelfHosted.ql", selfHostedQuery)
	write("test/SelfHosted/SelfHosted.qlref", "query: src/SelfHosted.ql\npostprocess: utils/InlineExpectationsTestQuery.ql\n")
	write("test/SelfHosted/SelfHosted.expected", "")
	write("test/SelfHosted/.github/workflows/ci.yml", "on: pull_request\njobs:\n  b:\n    runs-on: self-hosted # $ Alert\n")
	tree := store.AuthoringAST{SessionID: id, QueryID: "acme/self-hosted", PrintedAt: at(), Query: "PrintAST",
		Database: "test/SelfHosted/SelfHosted.testproj", SourceFiles: "test/SelfHosted/.github/workflows/ci.yml",
		Body:       "file://" + filepath.Join(a.pack, "test", "SelfHosted", ".github", "workflows", "ci.yml") + ":1:1\n",
		CLIVersion: testCodeQL}
	// The harness keeps a tree by the digest it was printed with, as the artifact event names it.
	tree.Digest = store.TreeDigest(tree.Body)
	if _, err := a.records.RecordAuthoringAST(tree); err != nil {
		panic(err)
	}
	event(store.AuthoringEvent{Hook: harness.HookArtifact, Tool: "ql-mcp-codeql_query_run",
		Decision: harness.DecisionNoted, Step: harness.StepAST,
		Capture: store.AuditCapture{ArtifactDigest: store.TreeDigest(tree.Body)}})
	in, out := int64(1200), int64(80)
	if err := a.records.AddAuthoringSpend(id, store.AuthoringSpend{InputTokens: &in, OutputTokens: &out}); err != nil {
		panic(err)
	}
	if err := a.records.SetAuthoringSessionModel(id, "a-model"); err != nil {
		panic(err)
	}
	if err := a.records.RecordQueryTest(store.QueryTest{QueryID: "acme/self-hosted", QueryVersion: "v1",
		CLIVersion: testCodeQL, Total: 1, Failed: 1, Detail: "missing a result", RanAt: at()}); err != nil {
		panic(err)
	}
	if err := a.records.EndAuthoringSession(id, store.SessionFinished, "it reports what its fixture marks"); err != nil {
		panic(err)
	}
	event(store.AuthoringEvent{Hook: "abom-session-end", Tool: "session", Decision: store.SessionFinished})
}

func (*fakeAgent) Stop(int64) bool                 { return false }
func (*fakeAgent) InFlight(int64) []harness.Flight { return nil }
func (*fakeAgent) StopDraft(int64) bool            { return false }
func (*fakeAgent) Draft(int64, string, []harness.Picked, string, string) (store.AuthoringSession, error) {
	return store.AuthoringSession{}, nil
}

func control(t *testing.T, h http.Handler, persona, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "127.0.0.1"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Abom-Control", "1")
	req.Header.Set(PersonaHeader, persona)
	got := httptest.NewRecorder()
	h.ServeHTTP(got, req)
	return got
}

// recording is an instance as `demo serve --record` keeps one.
type recording struct {
	instance
	dir   string
	rec   *Recorder
	agent *fakeAgent
}

// practitioner verifies the identity a Demo is served as, which demo init records before anything.
func practitioner(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.ReplaceAccounts(store.Verification{Login: "demo-practitioner",
		Host: "github.demo.invalid", VerifiedAt: time.Now().UTC(),
		Accounts: []store.Account{{Owner: "acme-corp", Kind: "organization", Role: store.RoleAdmin}}}); err != nil {
		t.Fatal(err)
	}
}

// track gives an instance the base a Demo's corpus gives it: the repositories it serves.
func track(t *testing.T, st *store.Store, repositories []string) {
	t.Helper()
	for _, repository := range repositories {
		if _, err := st.UpsertRepository(repository, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// startRecording begins recording an instance whose base tracks repositories.
func startRecording(t *testing.T, repositories ...string) recording {
	t.Helper()
	r := recording{instance: newInstance(t, nil), dir: filepath.Join(t.TempDir(), "recording")}
	track(t, r.st, repositories)
	practitioner(t, r.st)
	var err error
	if r.rec, err = NewRecorder(r.dir, r.demo, r.pack, r.st, testPersonas); err != nil {
		t.Fatal(err)
	}
	r.agent = &fakeAgent{records: r.rec.Records(r.st), pack: r.pack, done: make(chan struct{})}
	return r
}

func (r recording) work() string { return filepath.Join(r.demo, "work") }

// export ends the recording and exports it as a scenario recorded under codeql, as `demo export` does.
func (r recording) export(t *testing.T, codeql string) string {
	t.Helper()
	if err := r.rec.Close(); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := writeJSON(filepath.Join(out, scenarioFile), Scenario{Format: Format, CodeQL: codeql,
		Personas: testPersonas}); err != nil {
		t.Fatal(err)
	}
	if err := Export(r.dir, out); err != nil {
		t.Fatalf("Export: %v", err)
	}
	return out
}

// replayed builds an instance from the scenario at dir, starting at anchor.
func replayed(t *testing.T, dir string, anchor time.Time, repositories ...string) instance {
	t.Helper()
	built, err := replay(t, dir, anchor, repositories...)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return built
}

// replay builds an instance from the scenario at dir, and says whether the replay held.
func replay(t *testing.T, dir string, anchor time.Time, repositories ...string) (instance, error) {
	t.Helper()
	clock := NewClock(anchor.Add(-24 * time.Hour))
	built := newInstance(t, clock.Now)
	track(t, built.st, repositories)
	return built, Replay(context.Background(), Setup{Dir: dir, Store: built.st, Clock: clock, Anchor: anchor,
		Pack: built.pack, Demo: built.demo, Work: filepath.Join(built.demo, "work"),
		Served:   func(string) bool { return true },
		Instance: serve.Instance{Mode: serve.ModeDemo}})
}

func TestAFailedExportKeepsTheScenarioItWouldHaveReplaced(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	control(t, h, "mallory-nobody", http.MethodPost, "/api/query-requests", request)
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := writeJSON(filepath.Join(out, scenarioFile), Scenario{Format: Format, CodeQL: testCodeQL,
		Personas: testPersonas}); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(out, sessionsDir, "01.json")
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Export(recorded.dir, out); err == nil {
		t.Fatal("a control made as somebody outside the roster was exported")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a refused export removed the scenario's own session: %v", err)
	}
}

func TestAFailedReplacementRestoresEveryPreviousScenarioFile(t *testing.T) {
	out, staging := t.TempDir(), t.TempDir()
	for _, dir := range []string{sessionsDir, runsDir, controlsDir} {
		for _, root := range []string{out, staging} {
			if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(out, dir, "old"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{toolsFile, scenarioFile} {
		if err := os.WriteFile(filepath.Join(out, file), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := replaceWith(staging, out); err == nil {
		t.Fatal("replacement without staged files succeeded")
	}
	for _, path := range []string{filepath.Join(sessionsDir, "old"), filepath.Join(runsDir, "old"),
		filepath.Join(controlsDir, "old"), toolsFile, scenarioFile} {
		body, err := os.ReadFile(filepath.Join(out, path))
		if err != nil || string(body) != "old" {
			t.Errorf("previous %s = %q (%v), want old", path, body, err)
		}
	}
}

// Secret scanning reads name@<hex> as a login and its password, and refuses a recording that holds one.
func TestNoRecordedKeyPairsANameWithACommitAsALogin(t *testing.T) {
	query := filepath.Join(t.TempDir(), "codeql-config.ql")
	if err := os.WriteFile(query, []byte("select 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("78e6793b", 5)
	for what, key := range map[string]string{
		"analysis": AnalysisKey(expand.RemoteTask{Owner: "globex-industries", Repo: "codeql-config", Ref: commit}),
		"files":    FilesKey("globex-industries/codeql-config", commit, []string{".github/workflows/ci.yml"}),
		"metadata": MetadataKey(query),
	} {
		var fields map[string]any
		if strings.Contains(key, "@") || json.Unmarshal([]byte(key), &fields) != nil {
			t.Errorf("the %s key is %s, want a JSON object with no name@value pair", what, key)
		}
	}
}

// Export and replay swap a key's directories as text, so a key must hold a directory as it is
// written: escaped, R&D's & matched nothing on replay.
func TestAKeyInAWorkspaceNamedWithJSONSensitiveCharactersIsFoundOnReplay(t *testing.T) {
	recorded := filepath.Join(t.TempDir(), "R&D <demo>")
	pack := filepath.Join(recorded, "ql")
	query := filepath.Join(pack, "src", "Q.ql")
	if err := os.MkdirAll(filepath.Dir(query), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(query, []byte("select 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	x := &exporter{rec: Recording{Pack: pack, Demo: recorded, Start: at}, start: at}
	kept, err := x.tools([]ToolCall{{Control: 1, Tool: ToolResolveMetadata, Key: MetadataKey(query)}}, testCodeQL)
	if err != nil || len(kept) != 1 {
		t.Fatalf("exporting the key: %v, %d kept", err, len(kept))
	}

	replayed := filepath.Join(t.TempDir(), "Q&A <replay>")
	setup := Setup{Pack: filepath.Join(replayed, "ql"), Demo: replayed}
	moved := filepath.Join(setup.Pack, "src", "Q.ql")
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, []byte("select 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := setup.timed(kept[0].Key), MetadataKey(moved); got != want {
		t.Errorf("the recorded key replays as %s, and the instance asks for %s", got, want)
	}
}

func TestAToolErrorIsExportedWithoutTheDirectoryItWasRecordedIn(t *testing.T) {
	demo := filepath.Join(t.TempDir(), "demo")
	pack := filepath.Join(demo, "ql")
	query := filepath.Join(pack, "src", "Q.ql")
	at := time.Now().UTC()
	x := &exporter{rec: Recording{Pack: pack, Demo: demo, Start: at}, start: at}
	kept, err := x.tools([]ToolCall{{Control: 1, Tool: ToolResolveMetadata, Key: MetadataKey(query),
		Err: "resolving the metadata of " + query + ": exit status 2"}}, testCodeQL)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || strings.Contains(kept[0].Err, demo) || !strings.Contains(kept[0].Err, PackRoot) {
		t.Fatalf("the kept error is %+v, want the pack named by its placeholder", kept)
	}
}

func TestAScenarioKeepsThePinItsPackWasScaffoldedWith(t *testing.T) {
	recorded := newInstance(t, nil)
	manifest := filepath.Join(recorded.pack, "qlpack.yml")
	body, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	pinned := strings.Replace(string(body), "codeql/actions-all: "+customql.ActionsAll, "codeql/actions-all: 9.9.9", 1)
	if err := os.WriteFile(manifest, []byte(pinned), 0o644); err != nil {
		t.Fatal(err)
	}
	practitioner(t, recorded.st)
	dir := filepath.Join(t.TempDir(), "recording")
	rec, err := NewRecorder(dir, recorded.demo, recorded.pack, recorded.st, testPersonas)
	if err != nil {
		t.Fatal(err)
	}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(recorded.demo, "work"), QueryDir: recorded.pack}}
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, rec.Handler(srv.Handler()), "avery-analyst", http.MethodPost, "/api/query-requests",
		request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := writeJSON(filepath.Join(out, scenarioFile), Scenario{Format: Format, CodeQL: testCodeQL,
		ActionsAll: "0.0.1", Personas: testPersonas}); err != nil {
		t.Fatal(err)
	}
	if err := Export(dir, out); err != nil {
		t.Fatal(err)
	}

	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if s.ActionsAll != "9.9.9" {
		t.Errorf("the scenario says its pack began on codeql/actions-all %s; the recorded pack pinned 9.9.9", s.ActionsAll)
	}
}

func TestATimeAPersonWroteIsReplayedOnTheHistorysTimeline(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	written := time.Now().UTC().Truncate(time.Second)
	request := fmt.Sprintf(`{"description":"Seen in a run at %s.","compliant":"a","nonCompliant":"b","kind":"missed"}`,
		written.Format(time.RFC3339))
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, out, anchor)
	requests, err := built.st.QueryRequests()
	if err != nil {
		t.Fatal(err)
	}
	said := strings.TrimSuffix(strings.TrimPrefix(requests[0].Description, "Seen in a run at "), ".")
	at, err := time.Parse(time.RFC3339, said)
	if err != nil {
		t.Fatalf("the replayed request says %q, want a time", requests[0].Description)
	}
	if apart := at.Sub(anchor); apart < -2*time.Second || apart > 2*time.Second {
		t.Errorf("the replayed request names %s, which is not where the history began, at %s", at, anchor)
	}
}

func TestAReplayKeepsWhatTheRecordedInstanceKept(t *testing.T) {
	recorded := startRecording(t)
	agent := recorded.agent
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: agent}}
	h := recorded.rec.Handler(srv.Handler())

	request := `{"description":"Report a job on a self-hosted runner reached from a pull request.",` +
		`"compliant":"runs-on: ubuntu-latest","nonCompliant":"runs-on: self-hosted","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	edit := strings.Replace(request, "a pull request", "a fork's pull request", 1)
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/query-requests/1", edit); got.Code != http.StatusOK {
		t.Fatalf("editing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-agent.done
	view := `{"predicate":"flags=findings&scope=owned"}`
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions", view); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}

	out := recorded.export(t, testCodeQL)
	exported, err := os.ReadFile(filepath.Join(out, sessionsDir, "01.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(exported, []byte(recorded.demo)) {
		t.Errorf("the scenario names the directory it was recorded in")
	}

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, out, anchor)

	requests, err := built.st.QueryRequests()
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || requests[0].RequestedBy != "avery-analyst" || requests[0].QueryID != "acme/self-hosted" ||
		!strings.Contains(requests[0].Description, "a fork's pull request") {
		t.Fatalf("the replayed requests are %d, the first by %q about %q; want Avery's, edited, about acme/self-hosted", len(requests), requests[0].RequestedBy, requests[0].QueryID)
	}
	session := replayedSession(t, recorded.st, built.st, anchor)
	replayedTimeline(t, recorded.instance, built, session)
	replayedDecisions(t, built, anchor)
}

// replayedSession checks the replayed session is the recorded one, as Avery, within the history.
func replayedSession(t *testing.T, recorded, built *store.Store, anchor time.Time) store.AuthoringSession {
	t.Helper()
	was, err := recorded.AuthoringSessions(1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := built.AuthoringSessions(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].StartedBy != "avery-analyst" || got[0].State != store.SessionFinished ||
		got[0].Events != was[0].Events || got[0].Model != "a-model" || got[0].InputTokens == nil ||
		*got[0].InputTokens != 1200 || got[0].ModelCalls == nil || *got[0].ModelCalls != 1 {
		t.Fatalf("the replayed session is %+v, want %d events, Avery's, finished, with its spend", got, was[0].Events)
	}
	started, ended := parse(t, got[0].StartedAt), parse(t, got[0].EndedAt)
	if started.Before(anchor) || ended.Before(started) {
		t.Errorf("the session ran from %s to %s, which is not within the history from %s", started, ended, anchor)
	}
	return got[0]
}

// replayedTimeline checks a session's events, paths, trees and pack changes.
func replayedTimeline(t *testing.T, recorded, built instance, session store.AuthoringSession) {
	t.Helper()
	started, ended := parse(t, session.StartedAt), parse(t, session.EndedAt)
	events, err := built.st.AuthoringEvents(session.RowID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := built.st.NewestASTs()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := built.st.AuthoringAST(trees["acme/self-hosted"].RowID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tree.Body, built.pack) || strings.Contains(tree.Body, recorded.pack) {
		t.Errorf("the replayed tree names %q, want the instance's own pack", tree.Body)
	}
	for _, e := range events {
		if at := parse(t, e.At); at.Before(started.Truncate(time.Second)) || at.After(ended.Add(time.Second)) ||
			strings.Contains(e.Detail, recorded.demo) {
			t.Errorf("event %s %s at %s names %q, before its session or outside the instance", e.Hook, e.Tool,
				e.At, e.Detail)
		}
		if e.Hook == harness.HookArtifact && e.Capture.ArtifactDigest != tree.Digest {
			t.Errorf("the artifact event names tree %s, and the tree kept is %s", e.Capture.ArtifactDigest, tree.Digest)
		}
	}
	for _, dir := range []string{recorded.pack, built.pack} {
		if _, err := os.Stat(filepath.Join(dir, "src", "SelfHosted.md")); err != nil {
			t.Errorf("the help the session wrote is not in %s: %v", dir, err)
		}
	}
}

// replayedDecisions checks every decision verifies; four are Avery's.
func replayedDecisions(t *testing.T, built instance, anchor time.Time) {
	t.Helper()
	bundle, err := authz.ReadBundle(filepath.Join(built.demo, "authz"))
	if err != nil {
		t.Fatal(err)
	}
	logged, err := built.st.Assertions(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	averys := 0
	for _, e := range logged {
		if e.PredicateType != authz.PredicateDecision {
			continue
		}
		d, err := bundle.DecisionOf(e, built.st, &authz.Pins{})
		if err != nil {
			t.Fatalf("a replayed decision does not verify against the instance's own key: %v", err)
		}
		if d.Principal() == testPersonas[0].Principal() {
			averys++
		}
		if parse(t, d.IssuedAt()).Before(anchor) {
			t.Errorf("a decision was issued at %s, before the history it decided began", d.IssuedAt())
		}
	}
	if averys != 4 {
		t.Errorf("%d replayed decisions are Avery's, want her four controls'", averys)
	}
}

// packResolver answers as the CodeQL CLI does for the fake session's pack.
type packResolver struct{ pack, cli string }

func (x packResolver) ResolveQueries(_ context.Context, suite string) ([]string, error) {
	if suite != customql.Suite {
		// A suite of the machine's own, as ABOM's shipped ones are, outside the instance.
		return []string{filepath.Join(filepath.Dir(x.pack), "..", "elsewhere", "Shipped.ql")}, nil
	}
	return filepath.Glob(filepath.Join(x.pack, "src", "*.ql"))
}

func (packResolver) ResolveMetadata(_ context.Context, path string) (runner.Metadata, error) {
	if filepath.Base(path) == "Shipped.ql" {
		return runner.Metadata{ID: "abom/shipped", Kind: "problem", Pairs: map[string]string{"id": "abom/shipped"}}, nil
	}
	pairs := map[string]string{"id": "acme/self-hosted", "kind": "problem", "name": "Self-hosted runner",
		"precision": "high", "problem.severity": "error", "security-severity": "7.5", "tags": "security"}
	return runner.Metadata{ID: pairs["id"], Name: pairs["name"], Kind: pairs["kind"], Tags: pairs["tags"],
		Pairs: pairs}, nil
}

func (x packResolver) Version(context.Context) (string, error) { return x.cli, nil }

func TestARecordedTesterKeepsItsCodeQLVersion(t *testing.T) {
	recorded := startRecording(t)
	tester := recorded.rec.Tester(packTester{packResolver{cli: testCodeQL}})
	if _, err := tester.Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(recorded.dir, toolsLog))
	if err != nil {
		t.Fatal(err)
	}
	var call ToolCall
	if err := json.Unmarshal(bytes.TrimSpace(body), &call); err != nil {
		t.Fatalf("reading recorded version: %v", err)
	}
	var version string
	if err := json.Unmarshal(call.Answer, &version); err != nil || call.Tool != ToolTesterVersion || version != testCodeQL {
		t.Errorf("recorded version is %+v (%v), want %s", call, err, testCodeQL)
	}
}

func TestRecorderRefusesOversizedControlBodies(t *testing.T) {
	recorded := startRecording(t)
	called := false
	h := recorded.rec.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	got := control(t, h, "avery-analyst", http.MethodPost, "/api/control", strings.Repeat("x", (4<<20)+1))
	if got.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("oversized control answered %d and reached the handler=%t, want 413 before dispatch", got.Code, called)
	}
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAReplayMarksUnusableAnswersAsDivergence(t *testing.T) {
	for _, test := range []struct {
		name  string
		calls []ToolCall
		fault bool
	}{
		{name: "missing", fault: true},
		{name: "malformed", calls: []ToolCall{{Answer: json.RawMessage(`not-json`)}}, fault: true},
		{name: "recorded failure", calls: []ToolCall{{Err: "recorded refusal"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			replay := &replayer{setup: Setup{Clock: NewClock(time.Now())},
				answers: map[answerKey][]ToolCall{{tool: ToolResolveQueries}: test.calls}}
			var answer []string
			if err := replay.decode(ToolResolveQueries, "", &answer); err == nil {
				t.Fatal("an unusable answer succeeded")
			}
			if (replay.fault != nil) != test.fault {
				t.Errorf("divergence = %v, want %v", replay.fault, test.fault)
			}
		})
	}
}

func restartedTerminalRun(t *testing.T) (*store.Store, int64) {
	t.Helper()
	instance := newInstance(t, nil)
	id, err := instance.st.CreateAnalysisRun(store.AnalysisRequest{
		RequestedBy: "operator", Queries: []store.AnalysisQuery{{QueryID: "acme/rule"}},
		Gaps: []store.DatabaseGap{{Repository: "acme/app", Reason: "not analyzed"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.st.SetAnalysisRunState(id, store.RunRunning); err != nil {
		t.Fatal(err)
	}
	if err := instance.st.SetAnalysisRunState(id, store.RunComplete); err != nil {
		t.Fatal(err)
	}
	return instance.st, id
}

func TestRecorderWaitsForTheCurrentRerunAfterAPriorTerminalState(t *testing.T) {
	st, id := restartedTerminalRun(t)
	polls, active := make(chan struct{}, 4), make(chan bool, 4)
	r := &Recorder{runs: st, running: []int64{id}, runActive: func(got int64) bool {
		if got != id {
			t.Errorf("runActive called for %d, want %d", got, id)
		}
		polls <- struct{}{}
		return <-active
	}}
	done := make(chan error, 1)
	go func() { done <- r.settle(context.Background()) }()
	select {
	case <-polls:
	case <-time.After(time.Second):
		t.Fatal("settle did not ask whether this run invocation was active")
	}
	active <- true
	select {
	case err := <-done:
		t.Fatalf("settle returned %v while the current run was active", err)
	default:
	}
	select {
	case <-polls:
	case <-time.After(time.Second):
		t.Fatal("settle did not recheck the active run")
	}
	active <- false
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReplayAwaitsTheCurrentRerunAfterAPriorTerminalState(t *testing.T) {
	st, id := restartedTerminalRun(t)
	polls, active := make(chan struct{}, 4), make(chan bool, 4)
	r := &replayer{setup: Setup{Store: st}, runActive: func(got int64) bool {
		if got != id {
			t.Errorf("runActive called for %d, want %d", got, id)
		}
		polls <- struct{}{}
		return <-active
	}}
	done := make(chan error, 1)
	go func() {
		done <- r.awaitRun(Control{Method: http.MethodPost, Path: fmt.Sprintf("/api/runs/%d/start", id), Status: http.StatusOK})
	}()
	select {
	case <-polls:
	case <-time.After(time.Second):
		t.Fatal("awaitRun did not ask whether this run invocation was active")
	}
	active <- true
	select {
	case err := <-done:
		t.Fatalf("awaitRun returned %v while the current run was active", err)
	default:
	}
	select {
	case <-polls:
	case <-time.After(time.Second):
		t.Fatal("awaitRun did not recheck the active run")
	}
	active <- false
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRecordingRetainsItsMachineForExportLeakChecks(t *testing.T) {
	t.Setenv("HOME", "/home/alice")
	t.Setenv("USER", "alice")
	recorded := startRecording(t)
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	var machine map[string]json.RawMessage
	if err := readJSON(filepath.Join(recorded.dir, recordingFile), &machine); err != nil {
		t.Fatal(err)
	}
	var home, user string
	if err := json.Unmarshal(machine["home"], &home); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(machine["user"], &user); err != nil {
		t.Fatal(err)
	}
	x := exporter{home: home, user: user}
	if home != "/home/alice" || user != "alice" ||
		x.leaks("file:///home/alice/.codeql/packages/x.ql") == "" {
		t.Fatalf("recording machine is %q/%q and leak reason is %q; want its home and account preserved for export", home, user,
			x.leaks("file:///home/alice/.codeql/packages/x.ql"))
	}
}

func TestReplayPreservesRecordedVersionAndPackInstallFailures(t *testing.T) {
	clock := NewClock(time.Now())
	r := &replayer{setup: Setup{Clock: clock}, seq: 1, runControl: 1, answers: map[answerKey][]ToolCall{
		{control: 1, tool: ToolTesterVersion}: {{Err: "CodeQL version unavailable"}},
		{control: 1, tool: ToolVersion}:       {{Err: "CodeQL version unavailable"}},
		{control: 1, tool: "install-pack"}:    {{Err: "pack dependencies unavailable"}},
	}}
	if _, err := (replayTester{r}).Version(context.Background()); err == nil || err.Error() != "CodeQL version unavailable" {
		t.Errorf("tester Version returned %v, want the recorded failure", err)
	}
	if _, err := (replayResolver{r}).Version(context.Background()); err == nil || err.Error() != "CodeQL version unavailable" {
		t.Errorf("resolver Version returned %v, want the recorded failure", err)
	}
	if err := (replayTester{r}).InstallPack(context.Background()); err == nil || err.Error() != "pack dependencies unavailable" {
		t.Errorf("InstallPack returned %v, want the recorded failure", err)
	}
	success := &replayer{setup: Setup{Clock: clock}, seq: 1, runControl: 1, answers: map[answerKey][]ToolCall{
		{control: 1, tool: ToolTesterVersion}:  {{Answer: json.RawMessage(`"2.27.6"`)}},
		{control: 1, tool: ToolVersion}:        {{Answer: json.RawMessage(`"2.27.6"`)}},
		{control: 1, tool: ToolPrinterVersion}: {{Answer: json.RawMessage(`"2.27.6"`)}},
	}}
	for _, answer := range []struct {
		name string
		get  func() (string, error)
	}{
		{name: "tester", get: func() (string, error) { return (replayTester{success}).Version(context.Background()) }},
		{name: "resolver", get: func() (string, error) { return (replayResolver{success}).Version(context.Background()) }},
		{name: "printer", get: func() (string, error) { return (replayPrinter{success}).Version(context.Background()) }},
	} {
		if got, err := answer.get(); err != nil || got != "2.27.6" {
			t.Errorf("%s Version returned %q (%v), want 2.27.6", answer.name, got, err)
		}
	}
}

func TestRecordedAnalysisPreservesNothingToAnalyzeKind(t *testing.T) {
	recorded := startRecording(t)
	want := &expand.NothingToAnalyze{Tree: expand.Tree{Ref: "HEAD", SHA: workerCommit}, Why: "no workflows"}
	recorded.rec.tool(ToolAnalyze, "acme/empty@HEAD", nil, want, "")
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	var call ToolCall
	if err := readLines(filepath.Join(recorded.dir, toolsLog), func(body []byte) error {
		return json.Unmarshal(body, &call)
	}); err != nil {
		t.Fatal(err)
	}
	r := &replayer{setup: Setup{Clock: NewClock(time.Now())}, answers: map[answerKey][]ToolCall{
		{control: call.Control, tool: call.Tool, key: call.Key}: {call},
	}}
	got, err := r.answerAt(call.Control, call.Tool, call.Key)
	var nothing *expand.NothingToAnalyze
	if !errors.As(err, &nothing) || nothing.Why != want.Why || nothing.Tree.SHA != want.Tree.SHA || got.Err == "" {
		t.Fatalf("replayed answer is %+v with error %#v, want the structured no-workflow result", got, err)
	}
}

type failedPackInstaller struct {
	packTester
	err error
}

func (x failedPackInstaller) InstallPack(context.Context) error { return x.err }

func TestRecorderKeepsPackInstallFailures(t *testing.T) {
	recorded := startRecording(t)
	want := errors.New("pack dependencies unavailable")
	if err := recorded.rec.Tester(failedPackInstaller{err: want}).InstallPack(context.Background()); err == nil {
		t.Fatal("the recording tester hid the pack install failure")
	}
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	var call ToolCall
	if err := readLines(filepath.Join(recorded.dir, toolsLog), func(body []byte) error {
		return json.Unmarshal(body, &call)
	}); err != nil {
		t.Fatal(err)
	}
	if call.Tool != "install-pack" || call.Err != want.Error() {
		t.Errorf("recorded install call is %+v, want the failure %q", call, want)
	}
	r := &replayer{setup: Setup{Clock: NewClock(time.Now())}, answers: map[answerKey][]ToolCall{
		{control: call.Control, tool: call.Tool, key: call.Key}: {call},
	}}
	if err := (replayTester{r}).InstallPack(context.Background()); err == nil || err.Error() != want.Error() {
		t.Errorf("replayed InstallPack returned %v, want the recorded failure %q", err, want)
	}
}

func TestRecorderKeepsRunInstallerFailures(t *testing.T) {
	recorded := startRecording(t)
	want := errors.New("run pack dependencies unavailable")
	recorded.rec.seq, recorded.rec.runControl = 1, 1
	install := recorded.rec.RunInstaller(func(context.Context) error { return want })
	if err := install(context.Background()); err == nil || err.Error() != want.Error() {
		t.Fatalf("recorded run installer returned %v, want %q", err, want)
	}
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	var call ToolCall
	if err := readLines(filepath.Join(recorded.dir, toolsLog), func(body []byte) error {
		return json.Unmarshal(body, &call)
	}); err != nil {
		t.Fatal(err)
	}
	if call.Tool != ToolRunInstall || call.Control != 1 || call.Err != want.Error() {
		t.Fatalf("recorded run install is %+v, want the run's failure under control 1", call)
	}
	r := &replayer{setup: Setup{Store: recorded.st, Clock: NewClock(time.Now()), Pack: recorded.pack, Work: recorded.work()},
		seq: 1, runControl: 1,
		hasRunInstaller: true, answers: map[answerKey][]ToolCall{{control: 1, tool: ToolRunInstall}: {call}}}
	executor, ok := r.server().Executor.(*expand.Executor)
	if !ok || executor.Install == nil {
		t.Fatal("replay did not configure the run installer")
	}
	if err := executor.Install(context.Background()); err == nil || err.Error() != want.Error() {
		t.Errorf("replayed run installer returned %v, want %q", err, want)
	}
}

func TestReplayKeepsExampleReaderAbsentWhenRecordingHadNone(t *testing.T) {
	instance := newInstance(t, nil)
	r := &replayer{setup: Setup{Store: instance.st, Clock: NewClock(time.Now())}, answers: map[answerKey][]ToolCall{}}
	if got := r.server().Files; got != nil {
		t.Errorf("replay installed an example reader %#v although the recording had none", got)
	}
}

func TestReplayPreservesCapabilitiesWithoutToolCalls(t *testing.T) {
	instance := newInstance(t, nil)
	r := &replayer{setup: Setup{Store: instance.st, Pack: instance.pack, Clock: NewClock(time.Now())},
		answers: map[answerKey][]ToolCall{}}
	r.capable(Capabilities{Tester: true, Printer: true, Files: false, RunInstaller: true})
	srv := r.server()
	if srv.Tester == nil || srv.Printer == nil || srv.Files != nil {
		t.Fatalf("replay capabilities are tester=%t printer=%t files=%t; want true, true, false",
			srv.Tester != nil, srv.Printer != nil, srv.Files != nil)
	}
	executor, ok := srv.Executor.(*expand.Executor)
	if !ok || executor.Install == nil {
		t.Fatal("replay did not configure the run installer recorded by the Demo")
	}
}

func TestLinkedExampleUnavailableInRecordingIsUnavailableInReplay(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a workflow issue.","compliant":"runs-on: hosted",` +
		`"examples":[{"side":"non-compliant","url":"https://github.com/octo/app/blob/feature/x/.github/workflows/ci.yml#L2-L3"}]}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("recording without an example reader answered %d %s, want 503", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("replaying the unavailable linked example: %v", err)
	}
}

// A drafting session belongs to the run and query it drafted from, and kept as a request's it loses both.
func TestAReplayedDraftKeepsItsRunQueryAndDraft(t *testing.T) {
	anchor := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := NewClock(anchor)
	instance := newInstance(t, clock.Now)
	run, err := instance.st.CreateAnalysisRun(store.AnalysisRequest{
		RequestedBy: "operator", Queries: []store.AnalysisQuery{{QueryID: "acme/rule"}},
		Gaps: []store.DatabaseGap{{Repository: "acme/app", Reason: "not analyzed"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	session := &recordedSession{Session: Session{Run: run, QueryID: "acme/rule", Model: "model"}, name: "01"}
	for _, entry := range []store.AuthoringEntry{
		{Kind: store.EntryDraft, Draft: &store.RequestDraft{Description: "Detect a runner", Compliant: "good", NonCompliant: "bad"}},
		{Kind: store.EntryEnd, End: &store.SessionEnd{State: store.SessionFinished, Detail: "drafted"}},
	} {
		body, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		session.Entries = append(session.Entries, rawEntry{Body: body})
	}
	replay := &replayer{setup: Setup{Dir: t.TempDir(), Store: instance.st, Clock: clock, Anchor: anchor, Pack: instance.pack},
		session: session, status: http.StatusOK}
	got, err := (replayAuthoring{replay}).Draft(run, "acme/rule", nil, "avery", "model")
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := instance.st.DraftSessions(run)
	if err != nil || len(drafts) != 1 || drafts[0].RowID != got.RowID || drafts[0].QueryID != "acme/rule" ||
		drafts[0].State != store.SessionFinished || drafts[0].Draft == nil || drafts[0].Draft.Description != "Detect a runner" {
		t.Fatalf("drafts = %+v (%v)", drafts, err)
	}
}

type scenarioPrinter struct{}

func (scenarioPrinter) Version(context.Context) (string, error) { return testCodeQL, nil }
func (scenarioPrinter) PrintAST(context.Context, string, []string) (runner.PrintedTree, error) {
	return runner.PrintedTree{Body: "recorded tree", Truncated: true}, nil
}

// A tree printed from the query page is CodeQL's answer too, which a replay has no CLI to print again.
func TestAPrintedTreeOutsideASessionIsRecordedAndReplayed(t *testing.T) {
	recorded := startRecording(t)
	printer := recorded.rec.Printer(scenarioPrinter{})
	want, err := printer.PrintAST(context.Background(), "test/db", []string{"test/ci.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorded.rec.Close(); err != nil {
		t.Fatal(err)
	}
	answers := map[answerKey][]ToolCall{}
	if err := readLines(filepath.Join(recorded.dir, toolsLog), func(body []byte) error {
		var call ToolCall
		if err := json.Unmarshal(body, &call); err != nil {
			return err
		}
		key := answerKey{control: call.Control, tool: call.Tool, key: call.Key}
		answers[key] = append(answers[key], call)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	replay := &replayer{setup: Setup{Clock: NewClock(time.Now())}, answers: answers}
	got, err := (replayPrinter{replay}).PrintAST(context.Background(), "test/db", []string{"test/ci.yml"})
	if err != nil || got != want {
		t.Errorf("replayed tree = %+v (%v), want %+v", got, err, want)
	}
}

// packTester is the CodeQL a recorded server asks what a query declares; it runs nothing.
type packTester struct{ packResolver }

func (packTester) InstallPack(context.Context) error { return nil }

// RunTests passes and extracts a test database into the pack.
func (x packTester) RunTests(context.Context, []string) (runner.TestResult, error) {
	db := filepath.Join(x.pack, "test", "SelfHosted", "SelfHosted.testproj")
	if err := os.MkdirAll(filepath.Join(db, "db-actions", "default"), 0o755); err != nil {
		return runner.TestResult{}, err
	}
	// What an extraction leaves besides its yml, which differs on every machine and run.
	if err := os.WriteFile(filepath.Join(db, "db-actions", "default", "strings.dat"),
		[]byte(time.Now().String()), 0o644); err != nil {
		return runner.TestResult{}, err
	}
	yml := "creationMetadata:\n  cliVersion: " + x.cli + "\n"
	return runner.TestResult{Passed: true, Total: 1}, os.WriteFile(filepath.Join(db, "codeql-database.yml"), []byte(yml), 0o644)
}

// workerFindings is the CodeQL-made fixture the expand package's own tests read.
var workerFindings = filepath.Join("..", "expand", "testdata", "findings.sarif")

// workerCLI is the CodeQL that wrote workerFindings, which a run reading it has to run under.
func workerCLI(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(workerFindings)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Runs []struct {
			Tool struct {
				Driver struct {
					SemanticVersion string `json:"semanticVersion"`
				} `json:"driver"`
			} `json:"tool"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Runs) == 0 {
		t.Fatalf("%s names no CodeQL: %v", workerFindings, err)
	}
	return doc.Runs[0].Tool.Driver.SemanticVersion
}

// workerAnalysis is a worker that analyzed each member at commit and found what workerFindings holds.
type workerAnalysis struct{ commit string }

func (x workerAnalysis) Run(_ context.Context, _ expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	body, err := os.ReadFile(workerFindings)
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return expand.RemoteOutput{}, err
	}
	out := expand.RemoteOutput{Commit: x.commit, SarifPath: filepath.Join(dir, "findings.sarif")}
	return out, os.WriteFile(out.SarifPath, body, 0o644)
}

// runsOver runs analyses as a Demo does.
func runsOver(st *store.Store, work string, resolver expand.Resolver, remote expand.RemoteRunner,
	suites ...string) *expand.Executor {
	crawl := &expand.Expander{Store: st, Fetcher: &expand.Checkout{BaseURL: "https://github.demo.invalid"},
		SourcePolicy: &sourcepolicy.Policy{Read: publicSources{}, Owned: st.RepositoryIsOwned}}
	return &expand.Executor{Store: st, Resolver: resolver, Ingester: ingest.New(st, st.NewWriter(0)),
		Crawl: crawl, Remote: remote, Suites: append([]string{customql.Suite}, suites...),
		WorkDir: filepath.Join(work, "runs")}
}

// ended waits for a run the server carries out after answering its start.
func ended(t *testing.T, st *store.Store, id int64) store.AnalysisRun {
	t.Helper()
	for wait := time.Now().Add(time.Minute); time.Now().Before(wait); time.Sleep(5 * time.Millisecond) {
		run, err := st.AnalysisRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if run.State != store.RunPending && run.State != store.RunRunning {
			return run
		}
	}
	t.Fatalf("run %d did not end", id)
	return store.AnalysisRun{}
}

// declared is every pair the store holds that a query declared, as name=value.
func declared(t *testing.T, st *store.Store, queryID string) []string {
	t.Helper()
	rows, err := st.DB().Query(`SELECT name, value FROM abom_query_metadata WHERE query_id = ? ORDER BY name`,
		queryID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			t.Fatal(err)
		}
		out = append(out, name+"="+value)
	}
	return out
}

// reported is what a run's member reported, as a reader of its results is shown it.
func reported(t *testing.T, st *store.Store, run int64, repository string) []string {
	t.Helper()
	found, err := st.RunFindings(run, repository, "", 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range found.Findings {
		out = append(out, fmt.Sprintf("%s %s:%d %s %s band=%s converted=%t", f.RuleID, f.FilePath, f.StartLine,
			f.Severity, f.Message, f.Band, f.ConvertedBy != ""))
	}
	return out
}

// recordedRun records a session leaving acme/self-hosted and asks for a held run of it over
// acme-corp/payments, whose analyses worker answers; it returns the handler and the run's CodeQL.
func recordedRun(t *testing.T, worker expand.RemoteRunner) (recording, http.Handler, string) {
	t.Helper()
	return recordedRunOver(t, worker, "acme-corp/payments")
}

// recordedRunOver is recordedRun over repositories.
func recordedRunOver(t *testing.T, worker expand.RemoteRunner, repositories ...string) (recording, http.Handler, string) {
	t.Helper()
	recorded := startRecording(t, repositories...)
	cli := workerCLI(t)
	resolver := packResolver{recorded.pack, cli}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent,
		Served: func(string) bool { return true }, Tester: recorded.rec.Tester(packTester{resolver}),
		Executor: runsOver(recorded.st, recorded.work(), recorded.rec.Resolver(resolver),
			recorded.rec.Remote(worker), "advanced-security/abom-shipped:codeql-suites/shipped.qls")}}
	h := recorded.rec.Handler(srv.Handler())

	request := `{"description":"Report a job on a self-hosted runner reached from a pull request.",` +
		`"compliant":"runs-on: ubuntu-latest","nonCompliant":"runs-on: self-hosted","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-recorded.agent.done
	version, err := runner.QueryVersion(filepath.Join(recorded.pack, "src", "SelfHosted.ql"))
	if err != nil {
		t.Fatal(err)
	}
	run := fmt.Sprintf(`{"queries":[{"queryId":"acme/self-hosted","queryVersion":%q}],"held":true}`, version)
	scope := make([]string, len(repositories))
	for i, repository := range repositories {
		scope[i] = url.QueryEscape(repository)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs?repositories="+strings.Join(scope, ","),
		run); got.Code != http.StatusOK {
		t.Fatalf("asking for the run: %d %s", got.Code, got.Body)
	}
	return recorded, h, cli
}

const workerCommit = "0123456789abcdef0123456789abcdef01234567"

// recordedRunEnded checks the recorded run 1 analyzed its one member and counted it.
func recordedRunEnded(t *testing.T, st *store.Store) {
	t.Helper()
	if was := ended(t, st, 1); was.State != store.RunComplete || len(was.Members) != 1 ||
		was.Members[0].Status != store.AnalysisSucceeded || !was.Members[0].Counted {
		t.Fatalf("the recorded run ended %s (%s) with %+v", was.State, was.Refusal, was.Members)
	}
}

func TestAReplayedRunKeepsWhatTheRecordedRunKept(t *testing.T) {
	recorded, h, cli := recordedRun(t, workerAnalysis{commit: workerCommit})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	recordedRunEnded(t, recorded.st)
	held, err := recorded.st.RunFindings(1, "acme-corp/payments", "", 500)
	if err != nil || len(held.Findings) == 0 {
		t.Fatalf("the recorded run held %+v (%v), want the fixture's results", held, err)
	}
	convert := fmt.Sprintf(`{"repository":"acme-corp/payments","results":[%d]}`, held.Findings[0].HeldResultID)
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/convert", convert); got.Code != http.StatusOK {
		t.Fatalf("converting a result: %d %s", got.Code, got.Body)
	}

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	out := recorded.export(t, cli)
	if kept, err := os.ReadFile(filepath.Join(out, toolsFile)); err != nil || bytes.Contains(kept, []byte("elsewhere")) {
		t.Errorf("the scenario keeps what was resolved outside the instance (%v)", err)
	}
	built := replayed(t, out, anchor, "acme-corp/payments")

	sameRun(t, recorded.st, built.st, anchor)
}

// gatedAnalysis is a worker that analyzes only once its gate opens.
type gatedAnalysis struct {
	workerAnalysis
	gate chan struct{}
}

func (x gatedAnalysis) Run(ctx context.Context, task expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	<-x.gate
	return x.workerAnalysis.Run(ctx, task, dir)
}

func TestAControlDuringARunLeavesTheRunItsOwnAnswers(t *testing.T) {
	gate := make(chan struct{})
	recorded, h, cli := recordedRun(t, gatedAnalysis{workerAnalysis{commit: workerCommit}, gate})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	viewed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		viewed <- control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions",
			`{"predicate":"flags=findings&scope=owned"}`)
	}()
	// A control that does not wait for the run answers while its analysis is still held.
	var view *httptest.ResponseRecorder
	select {
	case view = <-viewed:
	case <-time.After(200 * time.Millisecond):
	}
	close(gate)
	if view == nil {
		view = <-viewed
	}
	if view.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", view.Code, view.Body)
	}
	recordedRunEnded(t, recorded.st)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, recorded.export(t, cli), anchor, "acme-corp/payments")
	sameRun(t, recorded.st, built.st, anchor)
}

func TestAReplayMissingARecordedAnalysisStops(t *testing.T) {
	recorded, h, cli := recordedRun(t, workerAnalysis{commit: workerCommit})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	recordedRunEnded(t, recorded.st)
	out := recorded.export(t, cli)
	if err := os.Remove(filepath.Join(out, runsDir, "001.sarif")); err != nil {
		t.Fatal(err)
	}

	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), "acme-corp/payments"); err == nil ||
		!strings.Contains(err.Error(), "001.sarif") {
		t.Fatalf("a replay missing the run's recorded findings answered %v, want it refused naming them", err)
	}
}

// A run ingests what it can of its findings and still succeeds, so a recorded SARIF it cannot read would
// replay as a run that found nothing: the replay refuses it instead.
func TestAReplayRefusesFindingsARunCannotRead(t *testing.T) {
	recorded, h, cli := recordedRun(t, workerAnalysis{commit: workerCommit})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	recordedRunEnded(t, recorded.st)
	out := recorded.export(t, cli)
	if err := os.WriteFile(filepath.Join(out, runsDir, "001.sarif"), []byte(`{"version":"2.1.0","runs":[]}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), "acme-corp/payments"); err == nil ||
		!strings.Contains(err.Error(), "001.sarif") {
		t.Fatalf("a replay of findings no run can read answered %v, want it refused naming them", err)
	}
}

// A test database names the directory it was extracted in, which is the recording machine's, and a Demo is
// made under a home directory: the scenario holds the pack's placeholder there, and a replay its own pack.
func TestALandedDatabaseNamesThePackItLandsIn(t *testing.T) {
	recorded := startRecording(t)
	recorded.rec.recording.Home = filepath.Dir(recorded.demo)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	const database = "test/Query/Query.testproj/codeql-database.yml"
	// CodeQL names the directory with its links resolved, as macOS's /private/var is.
	real, err := filepath.EvalSymlinks(recorded.pack)
	if err != nil {
		t.Fatal(err)
	}
	extract := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		path := filepath.Join(recorded.pack, filepath.FromSlash(database))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "sourceLocationPrefix: " + filepath.Join(real, "test", "Query") + "\nprimaryLanguage: actions\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		srv.Handler().ServeHTTP(w, req)
	})
	h := recorded.rec.Handler(extract)
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions",
		`{"predicate":"flags=findings&scope=owned"}`); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	exported, err := os.ReadFile(filepath.Join(out, controlLanding(1), filepath.FromSlash(database)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "sourceLocationPrefix: " + PackRoot + "/test/Query\n"; !strings.HasPrefix(string(exported), want) {
		t.Fatalf("the scenario holds %q, want it to begin %q", exported, want)
	}
	built := replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	landed, err := os.ReadFile(filepath.Join(built.pack, filepath.FromSlash(database)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "sourceLocationPrefix: " + filepath.Join(built.pack, "test", "Query") + "\n"; !strings.HasPrefix(string(landed), want) {
		t.Errorf("the replay landed %q, want it to begin %q", landed, want)
	}
}

// A directory reached through a link has two names, one inside the other: /tmp/x is /private/tmp/x on macOS.
// Whichever is listed first, every mention of either becomes the placeholder whole.
func TestAPlaceholderStandsForEveryNameOfItsDirectory(t *testing.T) {
	for _, forms := range [][]string{{"/tmp/x", "/private/tmp/x"}, {"/private/tmp/x", "/tmp/x"}} {
		if got := placehold("/private/tmp/x/ql/test and /tmp/x/ql", forms, PackRoot); got != PackRoot+"/ql/test and "+PackRoot+"/ql" {
			t.Errorf("placeholding %v gave %q", forms, got)
		}
	}
}

type nothingAnalysis struct{}

func (nothingAnalysis) Run(_ context.Context, task expand.RemoteTask, _ string) (expand.RemoteOutput, error) {
	return expand.RemoteOutput{}, &expand.NothingToAnalyze{
		Tree: expand.Tree{Ref: task.Ref, SHA: workerCommit}, Why: "no workflows or action manifest",
	}
}

// A repository with no Actions files is a settled reading, not a failed analysis, after replay too.
func TestReplayedRunKeepsNothingToAnalyzeStatus(t *testing.T) {
	recorded, h, cli := recordedRun(t, nothingAnalysis{})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	was := ended(t, recorded.st, 1)
	if len(was.Members) != 1 || was.Members[0].Status != store.AnalysisNothing ||
		was.Members[0].Detail != "no workflows or action manifest" {
		t.Fatalf("recorded run member is %+v, want the structured no-workflow result", was.Members)
	}
	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, recorded.export(t, cli), anchor, "acme-corp/payments")
	got, err := built.st.AnalysisRun(1)
	if err != nil || len(got.Members) != 1 || got.Members[0].Status != store.AnalysisNothing ||
		got.Members[0].Detail != was.Members[0].Detail {
		t.Errorf("replayed run member is %+v (%v), want %+v", got.Members, err, was.Members)
	}
}

// heldUntilCanceled is a worker that analyzes first, and holds any other member until its run is canceled.
type heldUntilCanceled struct {
	workerAnalysis
	first   string
	holding chan struct{}
}

func (x heldUntilCanceled) Run(ctx context.Context, task expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	if task.Owner+"/"+task.Repo == x.first {
		return x.workerAnalysis.Run(ctx, task, dir)
	}
	x.holding <- struct{}{}
	select {
	case <-ctx.Done():
		return expand.RemoteOutput{}, ctx.Err()
	case <-time.After(time.Minute):
		return expand.RemoteOutput{}, errors.New("the run was never canceled")
	}
}

// A run can only be canceled while it is under way, so a recording that held the cancel until the run
// ended kept a refusal where a person had stopped the run; a replay stops it where it was stopped.
func TestARunCanceledWhileRecordingIsCanceledAtTheSamePointInTheReplay(t *testing.T) {
	holding := make(chan struct{}, 1)
	recorded, h, cli := recordedRunOver(t, heldUntilCanceled{workerAnalysis{commit: workerCommit}, "acme-corp/payments",
		holding}, "acme-corp/payments", "acme-corp/web")
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	select {
	case <-holding:
	case <-time.After(time.Minute):
		t.Fatal("the run never reached acme-corp/web")
	}
	canceled := make(chan *httptest.ResponseRecorder, 1)
	go func() { canceled <- control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/cancel", `{}`) }()
	select {
	case got := <-canceled:
		if got.Code != http.StatusOK {
			t.Fatalf("canceling the run: %d %s", got.Code, got.Body)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the recording held the cancel until the run it cancels had ended")
	}
	was := ended(t, recorded.st, 1)
	statuses := func(r store.AnalysisRun) []string {
		var out []string
		for _, m := range r.Members {
			out = append(out, m.Repository+" "+m.Status+" "+m.Detail)
		}
		return out
	}
	if was.State != store.RunCanceled || len(was.Members) != 2 || was.Members[0].Status != store.AnalysisSucceeded ||
		was.Members[1].Status != store.AnalysisPending {
		t.Fatalf("the recorded run ended %s with %v, want it canceled after analyzing acme-corp/payments", was.State,
			statuses(was))
	}

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, recorded.export(t, cli), anchor, "acme-corp/payments", "acme-corp/web")
	sameRun(t, recorded.st, built.st, anchor)
	if got, err := built.st.AnalysisRun(1); err != nil || !slices.Equal(statuses(got), statuses(was)) {
		t.Errorf("the replayed run's members are %v (%v); the recorded run's were %v", statuses(got), err, statuses(was))
	}
}

func TestCanceledRunMatchesSuccessfulCancelAfterARefusedCancel(t *testing.T) {
	controls := []Control{
		{Method: http.MethodPost, Path: "/api/runs/1/start", Status: http.StatusOK},
		{Method: http.MethodPost, Path: "/api/runs/9/cancel", Status: http.StatusConflict},
		{Method: http.MethodPost, Path: "/api/runs/1/cancel", Status: http.StatusOK},
	}
	canceled := canceledRuns(controls)
	tools := []ToolCall{{Control: 1, Tool: ToolAnalyze, Key: "acme/app@HEAD"}}
	markCancels(tools, canceled)
	if !canceled[1] || !tools[0].cancels {
		t.Fatalf("canceled runs are %v and tool calls are %+v, want the run start marked canceled after the later successful cancel", canceled, tools)
	}
}

// stoppableAgent leaves a query in the pack, then works its request until somebody stops it.
type stoppableAgent struct {
	records harness.Records
	pack    string
	mu      sync.Mutex
	working map[int64]chan struct{}
	wrote   chan struct{}
	done    chan struct{}
}

func (a *stoppableAgent) Start(request int64, by, _ string) (store.AuthoringSession, error) {
	id, err := a.records.StartAuthoringSession(request, by, "a-model")
	if err != nil {
		return store.AuthoringSession{}, err
	}
	stop := make(chan struct{})
	a.mu.Lock()
	a.working[request] = stop
	a.mu.Unlock()
	go func() {
		defer close(a.done)
		path := filepath.Join(a.pack, "src", "SelfHosted.ql")
		if err := os.WriteFile(path, []byte(selfHostedQuery), 0o644); err != nil {
			panic(err)
		}
		if _, err := a.records.RecordAuthoringEvent(store.AuthoringEvent{SessionID: id,
			At: time.Now().UTC().Format(time.RFC3339Nano), Hook: harness.HookPostToolUse, Tool: "create",
			Decision: harness.DecisionSucceeded, Subject: "src/SelfHosted.ql"}); err != nil {
			panic(err)
		}
		close(a.wrote)
		<-stop
		if err := a.records.EndAuthoringSession(id, store.SessionStopped, "stopped by an operator"); err != nil {
			panic(err)
		}
	}()
	sessions, err := a.records.AuthoringSessions(request)
	if err != nil {
		return store.AuthoringSession{}, err
	}
	return sessions[0], nil
}

func (a *stoppableAgent) Stop(request int64) bool {
	a.mu.Lock()
	stop, ok := a.working[request]
	delete(a.working, request)
	a.mu.Unlock()
	if ok {
		close(stop)
	}
	return ok
}

func (*stoppableAgent) InFlight(int64) []harness.Flight { return nil }
func (*stoppableAgent) StopDraft(int64) bool            { return false }
func (*stoppableAgent) Draft(int64, string, []harness.Picked, string, string) (store.AuthoringSession, error) {
	return store.AuthoringSession{}, errors.New("this agent drafts nothing")
}

// A stop the server refuses changed nothing, and the session it named still works: waiting for that
// session would hold every control, the real stop among them, so the recording keeps nothing of it.
func TestARefusedStopNeitherHoldsTheRecordingNorIsKept(t *testing.T) {
	recorded := startRecording(t)
	agent := &stoppableAgent{records: recorded.rec.Records(recorded.st), pack: recorded.pack,
		working: map[int64]chan struct{}{}, wrote: make(chan struct{}), done: make(chan struct{})}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-agent.wrote

	refused := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/query-requests/1/sessions/stop", strings.NewReader(`{}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(PersonaHeader, "avery-analyst")
		got := httptest.NewRecorder()
		h.ServeHTTP(got, req)
		refused <- got.Code
	}()
	select {
	case code := <-refused:
		if code == http.StatusOK {
			t.Fatal("a stop without the control header was let through")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a refused stop held the recording for the session it did not stop")
	}
	select {
	case <-agent.done:
		t.Fatal("the session ended though its stop was refused")
	default:
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions/stop", `{}`); got.Code != http.StatusOK {
		t.Fatalf("stopping the session: %d %s", got.Code, got.Body)
	}
	<-agent.done

	out := recorded.export(t, testCodeQL)
	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Controls) != 3 || !s.Controls[2].Stopped || s.Controls[2].Status != http.StatusOK {
		t.Fatalf("the scenario holds %+v, want the request, the session and the stop that stopped it", s.Controls)
	}
	built := replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	if sessions, err := built.st.AuthoringSessions(1); err != nil || len(sessions) != 1 || sessions[0].State != store.SessionStopped {
		t.Fatalf("the replayed sessions are %+v (%v), want the one, stopped", sessions, err)
	}
}

// A replay runs a session to its end before the next control, so a control that arrived while one
// worked would replay over a pack it never saw: the recording refuses it, and keeps the stop.
func TestARecordingKeepsASessionToItselfUntilItIsStopped(t *testing.T) {
	recorded := startRecording(t)
	agent := &stoppableAgent{records: recorded.rec.Records(recorded.st), pack: recorded.pack,
		working: map[int64]chan struct{}{}, wrote: make(chan struct{}), done: make(chan struct{})}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-agent.wrote
	const view = `{"predicate":"flags=findings&scope=owned"}`
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions", view); got.Code != http.StatusConflict {
		t.Fatalf("saving a view while the session worked answered %d %s, want it refused", got.Code, got.Body)
	}
	if _, saved, err := recorded.st.SavedViewNamed("actions"); err != nil || saved {
		t.Fatalf("the refused view was saved anyway (%v)", err)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions/stop", `{}`); got.Code != http.StatusOK {
		t.Fatalf("stopping the session: %d %s", got.Code, got.Body)
	}
	<-agent.done
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions", view); got.Code != http.StatusOK {
		t.Fatalf("saving a view once the session was stopped: %d %s", got.Code, got.Body)
	}

	out := recorded.export(t, testCodeQL)
	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Controls) != 4 || !s.Controls[2].Stopped || s.Controls[3].Method != http.MethodPut {
		t.Fatalf("the scenario holds %+v, want the request, the session, its stop and the view saved after it",
			s.Controls)
	}
	built := replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	sessions, err := built.st.AuthoringSessions(1)
	if err != nil || len(sessions) != 1 || sessions[0].State != store.SessionStopped {
		t.Fatalf("the replayed sessions are %+v (%v), want the one, stopped", sessions, err)
	}
	if _, saved, err := built.st.SavedViewNamed("actions"); err != nil || !saved {
		t.Errorf("the replay did not save the view saved after the stop (%v)", err)
	}
}

// A stop is replayed only where the recording stopped a session, and only for that session's request or run.
func TestAReplayStopsOnlyTheSessionTheRecordingStopped(t *testing.T) {
	for _, test := range []struct {
		name     string
		stopped  Session
		request  int64
		draftRun int64
	}{
		{name: "request", stopped: Session{Request: 3}, request: 3},
		{name: "draft", stopped: Session{Run: 3, QueryID: "acme/rule"}, draftRun: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			x := replayAuthoring{&replayer{stops: &recordedSession{Session: test.stopped}}}
			if x.Stop(4) || x.StopDraft(4) {
				t.Fatal("a replay stopped a session the recording did not stop")
			}
			if test.request != 0 && (x.StopDraft(test.request) || !x.Stop(test.request)) {
				t.Error("the request's stop was not replayed as the request's")
			}
			if test.draftRun != 0 && (x.Stop(test.draftRun) || !x.StopDraft(test.draftRun)) {
				t.Error("the draft's stop was not replayed as the draft's")
			}
			if x.Stop(test.request) || x.StopDraft(test.draftRun) {
				t.Error("a replay stopped the same session twice")
			}
		})
	}
}

// writeLocks gives the pack at root the lock files provisioning would.
func writeLocks(t *testing.T, root string, locks map[string]string) {
	t.Helper()
	for rel, body := range locks {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// lockedAs checks the pack at root holds the lock files locks names, as they name them.
func lockedAs(t *testing.T, root string, locks map[string]string) {
	t.Helper()
	for rel, body := range locks {
		if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))); err != nil || string(got) != body {
			t.Errorf("the replayed pack holds %s as %q (%v), want %q", rel, got, err, body)
		}
	}
}

// provisioned are lock files as `codeql pack install` writes them, resolving codeql/actions-all at version.
func provisioned(version string) map[string]string {
	lock := "---\nlockVersion: 1.0.0\ndependencies:\n  codeql/actions-all:\n    version: " + version +
		"\ncompiled: false\n"
	return map[string]string{"codeql-pack.lock.yml": lock, "test/codeql-pack.lock.yml": lock}
}

// Provisioning, not the history, writes a pack's locks, and a run's evaluation identity digests them: a
// replay that dropped them keys every replayed evaluation apart from what the Demo evaluates once locked.
func TestAReplayLocksThePackAsTheRecordingWasLocked(t *testing.T) {
	recorded := recording{instance: newInstance(t, nil), dir: filepath.Join(t.TempDir(), "recording")}
	practitioner(t, recorded.st)
	began := provisioned("0.4.21")
	writeLocks(t, recorded.pack, began)
	var err error
	if recorded.rec, err = NewRecorder(recorded.dir, recorded.demo, recorded.pack, recorded.st, testPersonas); err != nil {
		t.Fatal(err)
	}
	recorded.agent = &fakeAgent{records: recorded.rec.Records(recorded.st), pack: recorded.pack, done: make(chan struct{})}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-recorded.agent.done
	out := recorded.export(t, testCodeQL)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	built := replayed(t, out, anchor)
	lockedAs(t, built.pack, began)
	samePack(t, recorded.pack, built.pack)

	// A re-test is recorded over a Demo provisioning locked again, for the CodeQL it re-tests under.
	base := replayed(t, out, anchor)
	st, err := store.Open(filepath.Join(base.demo, "abom.db"), store.Options{AuthzDir: filepath.Join(base.demo, "authz")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	practitioner(t, st)
	upgraded := provisioned("0.4.22")
	writeLocks(t, base.pack, upgraded)
	dir := filepath.Join(t.TempDir(), "extension")
	rec, err := NewRecorder(dir, base.demo, base.pack, st, testPersonas)
	if err != nil {
		t.Fatal(err)
	}
	again := &serve.Server{Store: st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(base.demo, "work"), QueryDir: base.pack}}
	if got := control(t, rec.Handler(again.Handler()), "avery-analyst", http.MethodPut, "/api/views/actions",
		`{"predicate":"flags=findings&scope=owned"}`); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}
	(extension{base: base, st: st, rec: rec, dir: dir}).appendTo(t, out, testCodeQL)
	rebuilt := replayed(t, out, anchor)
	lockedAs(t, rebuilt.pack, upgraded)
	samePack(t, base.pack, rebuilt.pack)
}

// samePack checks a replayed pack keys an evaluation as the recorded one did.
func samePack(t *testing.T, recorded, built string) {
	t.Helper()
	want, err := runner.PackDigest(recorded)
	if err != nil {
		t.Fatal(err)
	}
	if have, err := runner.PackDigest(built); err != nil || have != want {
		t.Errorf("the replayed pack digests as %s (%v), and the recorded one as %s", have, err, want)
	}
}

// A scenario is data a workflow appends to, so a landing naming a path out of the pack is refused before
// anything is landed, rather than removed or written wherever it points.
func TestAReplayRefusesALandingOutsideThePack(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-recorded.agent.done
	out := recorded.export(t, testCodeQL)

	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("not the pack's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escape := strings.Repeat("../", 64) + strings.TrimPrefix(filepath.ToSlash(victim), "/")
	session, err := LoadSession(out, "01")
	if err != nil {
		t.Fatal(err)
	}
	session.Landing = append([]Landed{{Path: escape}}, session.Landing...)
	if err := writeJSON(filepath.Join(out, sessionsDir, "01.json"), session); err != nil {
		t.Fatal(err)
	}

	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err == nil ||
		!strings.Contains(err.Error(), "outside the query pack") {
		t.Errorf("a landing naming %s replayed as %v, want it refused", escape, err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the replay reached a file outside the pack: %v", err)
	}
}

// What a recorded analysis wrote is read from beside the scenario, never from wherever its record points.
func TestAReplayRefusesAnAnalysisFileOutsideTheScenario(t *testing.T) {
	recorded, h, cli := recordedRun(t, workerAnalysis{commit: workerCommit})
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/runs/1/start", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the run: %d %s", got.Code, got.Body)
	}
	recordedRunEnded(t, recorded.st)
	out := recorded.export(t, cli)

	elsewhere := filepath.Join(t.TempDir(), "elsewhere.sarif")
	sarif, err := os.ReadFile(filepath.Join(out, runsDir, "001.sarif"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(elsewhere, sarif, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tools, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	pointed := 0
	for i := range tools {
		if tools[i].File != "" {
			tools[i].File = strings.Repeat("../", 64) + strings.TrimPrefix(filepath.ToSlash(elsewhere), "/")
			pointed++
		}
	}
	if pointed == 0 {
		t.Fatal("the recording kept no analysis file to point elsewhere")
	}
	if err := writeJSON(filepath.Join(out, toolsFile), tools); err != nil {
		t.Fatal(err)
	}

	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), "acme-corp/payments"); err == nil ||
		!strings.Contains(err.Error(), "outside the scenario") {
		t.Errorf("an analysis file outside the scenario replayed as %v, want it refused", err)
	}
}

// sameRun checks a replayed run matches the recorded one.
func sameRun(t *testing.T, recorded, built *store.Store, anchor time.Time) {
	t.Helper()
	was, err := recorded.AnalysisRun(1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := built.AnalysisRun(1)
	if err != nil {
		t.Fatal(err)
	}
	member := func(r store.AnalysisRun) []string {
		var out []string
		for _, m := range r.Members {
			out = append(out, fmt.Sprintf("%s@%s %s %d %v", m.Repository, m.Commit, m.Status, m.Results, m.ByQuery))
		}
		return out
	}
	if got.State != was.State || got.Held != was.Held || got.RequestedBy != "avery-analyst" ||
		!slices.Equal(member(got), member(was)) {
		t.Errorf("the replayed run is %s, held %t, Avery's? %q, members %v; the recorded run was %s, held %t, members %v",
			got.State, got.Held, got.RequestedBy, member(got), was.State, was.Held, member(was))
	}
	if created := parse(t, got.CreatedAt); created.Before(anchor) {
		t.Errorf("the replayed run was asked for at %s, before its history began at %s", created, anchor)
	}
	if want, have := declared(t, recorded, "acme/self-hosted"), declared(t, built, "acme/self-hosted"); len(want) == 0 ||
		!slices.Equal(have, want) {
		t.Errorf("the replayed query declares %v; the recorded one declared %v", have, want)
	}
	if want, have := reported(t, recorded, 1, "acme-corp/payments"), reported(t, built, 1, "acme-corp/payments"); !slices.Equal(have, want) {
		t.Errorf("the replayed run reports\n%s\nand the recorded one reported\n%s", strings.Join(have, "\n"),
			strings.Join(want, "\n"))
	}
	converted, err := built.RunFindings(1, "acme-corp/payments", "", 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range converted.Findings {
		if f.ConvertedBy != "" && (f.ConvertedBy != "avery-analyst" || parse(t, f.ConvertedAt).Before(anchor)) {
			t.Errorf("a result was made a finding by %q at %s; want Avery, within the history", f.ConvertedBy,
				f.ConvertedAt)
		}
	}
}

func parse(t *testing.T, at string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		t.Fatalf("%q is not a time: %v", at, err)
	}
	return parsed
}

func TestALandedDatabaseIsNewerThanEveryFixtureItWasExtractedFrom(t *testing.T) {
	dir, landed := t.TempDir(), t.TempDir()
	recorded := filepath.Join(dir, sessionLanding("01"))
	files := map[string]string{
		"test/Query/Query.testproj/codeql-database.yml": "creationMetadata:\n  cliVersion: " + testCodeQL + "\n",
		"test/Query/action/action.yml":                  "runs:\n  using: composite\n",
		"test/Query/.github/workflows/ci.yml":           "on: push\n",
	}
	var landing []Landed
	for _, path := range sortedKeys(map[string]string{"test/Query/Query.testproj/codeql-database.yml": "",
		"test/Query/action/action.yml": "", "test/Query/.github/workflows/ci.yml": ""}) {
		full := filepath.Join(recorded, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(files[path]), 0o644); err != nil {
			t.Fatal(err)
		}
		landing = append(landing, Landed{Path: path, After: digestOf([]byte(files[path]))})
	}
	r := &replayer{setup: Setup{Dir: dir, Pack: landed}}
	if err := r.land(&recordedSession{Session: Session{Landing: landing}, name: "01"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	modified := func(path string) time.Time {
		info, err := os.Stat(filepath.Join(landed, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	database := modified("test/Query/Query.testproj/codeql-database.yml")
	for _, fixture := range []string{"test/Query/action/action.yml", "test/Query/.github/workflows/ci.yml"} {
		if modified(fixture).After(database) {
			t.Errorf("%s landed after the database extracted from it", fixture)
		}
	}
}

func TestRecorderKeepsTheMtimeOffsetOfALandedFile(t *testing.T) {
	recorded := startRecording(t)
	before, err := snapshot(recorded.pack)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(recorded.pack, "src", "Mtime.ql")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("select 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	modified := recorded.rec.start.Add(3*time.Second + 250*time.Millisecond)
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	zeroPath := filepath.Join(recorded.pack, "src", "AtStart.ql")
	if err := os.WriteFile(zeroPath, []byte("select 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(zeroPath, recorded.rec.start, recorded.rec.start); err != nil {
		t.Fatal(err)
	}
	landed, err := recorded.rec.landed(1, before)
	if err != nil {
		t.Fatal(err)
	}
	var foundModified, foundZero bool
	for _, file := range landed {
		switch file.Path {
		case "src/Mtime.ql":
			foundModified = file.At != nil && *file.At == OffsetOf(recorded.rec.start, modified)
		case "src/AtStart.ql":
			foundZero = file.At != nil && *file.At == 0
		}
	}
	if !foundModified || !foundZero {
		t.Errorf("landed files are %+v, want the nonzero and exact-zero modification offsets", landed)
	}
}

func TestAReplayedSessionPreservesFixtureChangesMadeAfterExtraction(t *testing.T) {
	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	databaseAt, fixtureAt := anchor.Add(time.Minute), anchor.Add(2*time.Minute)
	dir, landed := t.TempDir(), t.TempDir()
	paths := map[string]string{
		"test/Query/Query.testproj/codeql-database.yml": "creationMetadata:\n  cliVersion: " + testCodeQL + "\n",
		"test/Query/.github/workflows/ci.yml":           "on: push\n",
	}
	sessionDir := filepath.Join(dir, sessionLanding("01"))
	var files []Landed
	for path, body := range paths {
		full := filepath.Join(sessionDir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		at := databaseAt
		if strings.Contains(path, ".github/workflows") {
			at = fixtureAt
		}
		files = append(files, Landed{Path: path, After: digestOf([]byte(body)), At: offsetPointer(OffsetOf(anchor, at))})
	}
	r := &replayer{setup: Setup{Dir: dir, Pack: landed, Anchor: anchor}}
	if err := r.land(&recordedSession{Session: Session{Landing: files}, name: "01"}, anchor.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stat := func(path string) time.Time {
		info, err := os.Stat(filepath.Join(landed, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	database := stat("test/Query/Query.testproj/codeql-database.yml")
	fixture := stat("test/Query/.github/workflows/ci.yml")
	if !database.Before(fixture) || !fixture.Equal(fixtureAt) {
		t.Errorf("the database time is %s and fixture time is %s; want extraction at %s before the later fixture edit at %s",
			database, fixture, databaseAt, fixtureAt)
	}
}

func TestAReplayRefusesSymlinkedScenarioFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	scenarioDir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(scenarioDir, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := readTree(scenarioDir, "."); err == nil {
		t.Error("landing tree followed a symlink outside the scenario")
	}
	remote := replayRemote{r: &replayer{setup: Setup{Dir: scenarioDir}}}
	if _, err := remote.analysis(ToolCall{File: "linked", Answer: json.RawMessage(`{}`)}, t.TempDir()); err == nil {
		t.Error("analysis followed a symlink outside the scenario")
	}
}

// A landing is read from within the scenario, so a link anywhere on its way, not only below the
// landing, cannot hand a replay a file from outside it to write into the pack.
func TestALockLandingBehindALinkedScenarioDirectoryIsRefused(t *testing.T) {
	outside := t.TempDir()
	body := []byte("lockVersion: 1.0.0\n")
	if err := os.MkdirAll(filepath.Join(outside, "001-locks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "001-locks", lockFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
	scenarioDir, pack := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(scenarioDir, controlsDir)); err != nil {
		t.Fatal(err)
	}
	r := &replayer{setup: Setup{Dir: scenarioDir, Pack: pack, Anchor: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)}}
	err := r.lock(1, Control{Locks: []Landed{{Path: lockFile, After: digestOf(body)}}})
	if err == nil {
		t.Error("a lock was read through a linked scenario directory")
	}
	if _, statErr := os.Stat(filepath.Join(pack, lockFile)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the pack holds a lock from outside the scenario (%v)", statErr)
	}
}

func TestLoadRefusesSymlinkedScenarioManifests(t *testing.T) {
	for _, name := range []string{scenarioFile, toolsFile} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == toolsFile {
				if err := writeJSON(filepath.Join(dir, scenarioFile), Scenario{Format: Format, CodeQL: testCodeQL}); err != nil {
					t.Fatal(err)
				}
			}
			outside := filepath.Join(t.TempDir(), "outside.json")
			body := []byte(`[]`)
			if name == scenarioFile {
				body, _ = json.Marshal(Scenario{Format: Format, CodeQL: testCodeQL})
			}
			if err := os.WriteFile(outside, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Load(dir); err == nil {
				t.Errorf("Load followed the symlinked %s", name)
			}
		})
	}
}

func TestSessionLoadersRefuseSymlinkedSessionFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"startedBy":"avery-analyst"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, sessionsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, sessionsDir, "01.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSession(dir, "01"); err == nil {
		t.Error("LoadSession followed a symlink outside the scenario")
	}
	if _, err := loadRecordedSession(dir, "01"); err == nil {
		t.Error("replay followed a symlink outside the scenario")
	}
}

func TestAReplayedTestRunKeepsWhatTheCLIAnswered(t *testing.T) {
	recorded := startRecording(t)
	resolver := packResolver{recorded.pack, testCodeQL}
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent,
		Tester: recorded.rec.Tester(packTester{resolver})}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a job on a self-hosted runner reached from a pull request.",` +
		`"compliant":"runs-on: ubuntu-latest","nonCompliant":"runs-on: self-hosted","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-recorded.agent.done
	version, err := runner.QueryVersion(filepath.Join(recorded.pack, "src", "SelfHosted.ql"))
	if err != nil {
		t.Fatal(err)
	}
	test := fmt.Sprintf(`{"queryId":"acme/self-hosted","queryVersion":%q}`, version)
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/queries/test", test); got.Code != http.StatusOK {
		t.Fatalf("running the tests: %d %s", got.Code, got.Body)
	}

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	out := recorded.export(t, testCodeQL)
	carriedAsText(t, out)
	built := replayed(t, out, anchor)
	verdicts := func(st *store.Store) []string {
		tests, err := st.QueryTestsOf("acme/self-hosted")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, q := range tests {
			out = append(out, fmt.Sprintf("%s %s passed=%t %d/%d tests=%s fixtures=%s", q.QueryVersion, q.CLIVersion,
				q.Passed, q.Failed, q.Total, short(q.TestDigest), short(q.FixturesDigest)))
		}
		slices.Sort(out)
		return out
	}
	if want, have := verdicts(recorded.st), verdicts(built.st); len(want) != 2 || !slices.Equal(have, want) {
		t.Errorf("the replayed tests are\n%s\nand the recorded ones were\n%s", strings.Join(have, "\n"),
			strings.Join(want, "\n"))
	}
	info, err := os.Stat(filepath.Join(built.pack, "test", "SelfHosted", "SelfHosted.testproj",
		"codeql-database.yml"))
	if err != nil {
		t.Fatalf("the database the tests were run against is not in the replayed pack: %v", err)
	}
	tests, err := built.st.QueryTestsOf("acme/self-hosted")
	if err != nil {
		t.Fatal(err)
	}
	var newest time.Time
	for _, q := range tests {
		if at := parse(t, q.RanAt); at.After(newest) {
			newest = at
		}
	}
	// The interface shows both to the second, and the store keeps a run's time no finer.
	if at := info.ModTime().Truncate(time.Second); at.After(newest) || at.Before(anchor) {
		t.Errorf("the replayed database was extracted at %s, off the replayed timeline from %s to the newest test run at %s",
			at.UTC().Format(time.RFC3339Nano), anchor.Format(time.RFC3339Nano), newest.Format(time.RFC3339Nano))
	}
}

// carriedAsText checks a scenario holds what was left in the pack as plain files, and of a test
// database only the codeql-database.yml that says it was extracted.
func carriedAsText(t *testing.T, out string) {
	t.Helper()
	var yml int
	err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch {
		case strings.HasSuffix(path, ".tar.gz"):
			t.Errorf("the scenario holds an archive, %s, where a reviewer can read nothing", path)
		case strings.Contains(path, ".testproj"+string(filepath.Separator)) && d.Name() != "codeql-database.yml":
			t.Errorf("the scenario holds %s, which a test database's extraction rebuilds", path)
		case d.Name() == "codeql-database.yml":
			yml++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if yml == 0 {
		t.Error("the scenario holds no test database's codeql-database.yml, so nothing says one was extracted")
	}
}

// extension records over a Demo built from a scenario, on the wall clock.
type extension struct {
	base instance
	st   *store.Store
	rec  *Recorder
	dir  string
}

func extend(t *testing.T, scenario string, anchor time.Time) extension {
	t.Helper()
	base := replayed(t, scenario, anchor)
	st, err := store.Open(filepath.Join(base.demo, "abom.db"), store.Options{AuthzDir: filepath.Join(base.demo, "authz")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	practitioner(t, st)
	dir := filepath.Join(t.TempDir(), "extension")
	rec, err := NewRecorder(dir, base.demo, base.pack, st, testPersonas)
	if err != nil {
		t.Fatal(err)
	}
	return extension{base: base, st: st, rec: rec, dir: dir}
}

// appendTo ends the recording and appends it to the scenario at out, under CodeQL codeql, a day on.
func (x extension) appendTo(t *testing.T, out, codeql string) {
	t.Helper()
	if err := x.rec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Append(x.dir, out, codeql, 24*time.Hour); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

func TestAReTestIsAppendedAfterTheHistoryItReTests(t *testing.T) {
	const upgraded = "2.27.7"
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent,
		Tester: recorded.rec.Tester(packTester{packResolver{recorded.pack, testCodeQL}})}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a job on a self-hosted runner reached from a pull request.",` +
		`"compliant":"runs-on: ubuntu-latest","nonCompliant":"runs-on: self-hosted","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusOK {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	<-recorded.agent.done
	testOf := func(pack string) string {
		version, err := runner.QueryVersion(filepath.Join(pack, "src", "SelfHosted.ql"))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"queryId":"acme/self-hosted","queryVersion":%q}`, version)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/queries/test", testOf(recorded.pack)); got.Code != http.StatusOK {
		t.Fatalf("running the tests: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	x := extend(t, out, anchor)
	again := &serve.Server{Store: x.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(x.base.demo, "work"), QueryDir: x.base.pack,
		Tester: x.rec.Tester(packTester{packResolver{x.base.pack, upgraded}})}}
	if got := control(t, x.rec.Handler(again.Handler()), "avery-analyst", http.MethodPost, "/api/queries/test",
		testOf(x.base.pack)); got.Code != http.StatusOK {
		t.Fatalf("re-testing: %d %s", got.Code, got.Body)
	}
	// An append stages beside the scenario, so a temporary directory on another filesystem cannot fail its renames.
	previous := os.Getenv("TMPDIR")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	x.appendTo(t, out, upgraded)
	t.Setenv("TMPDIR", previous)

	merged, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(merged.Controls); merged.CodeQL != upgraded || n != 4 || merged.Controls[2].CodeQL != testCodeQL ||
		merged.Controls[3].CodeQL != "" || merged.Controls[3].At-merged.Controls[2].At < Offset(24*time.Hour/time.Millisecond) {
		t.Fatalf("the merged scenario ends under %s with %d controls: %+v", merged.CodeQL, n, merged.Controls)
	}
	built := replayed(t, out, anchor)
	tests, err := built.st.QueryTestsOf("acme/self-hosted")
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(tests, func(a, b store.QueryTest) int { return parse(t, a.RanAt).Compare(parse(t, b.RanAt)) })
	var clis []string
	for _, q := range tests {
		clis = append(clis, q.CLIVersion)
	}
	if !slices.Equal(clis, []string{testCodeQL, testCodeQL, upgraded}) {
		t.Fatalf("the replayed tests ran under %v, want the session's and the first run's under %s, then the re-test's under %s",
			clis, testCodeQL, upgraded)
	}
	// A test run outside a session is stamped to the second.
	for _, earlier := range tests[:2] {
		if apart := parse(t, tests[2].RanAt).Sub(parse(t, earlier.RanAt)); apart < 24*time.Hour-time.Second {
			t.Errorf("the re-test ran %s after a test it re-ran, want a day or more", apart)
		}
	}
}

func TestASessionAppendedToAHistoryReplaysAfterIt(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a job on a self-hosted runner reached from a pull request.",` +
		`"compliant":"runs-on: ubuntu-latest","nonCompliant":"runs-on: self-hosted","kind":"missed"}`
	for _, c := range []struct{ path, body string }{{"/api/query-requests", request}, {"/api/query-requests/1/sessions", `{}`}} {
		if got := control(t, h, "avery-analyst", http.MethodPost, c.path, c.body); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, got.Code, got.Body)
		}
	}
	<-recorded.agent.done
	out := recorded.export(t, testCodeQL)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	x := extend(t, out, anchor)
	agent := &fakeAgent{records: x.rec.Records(x.st), pack: x.base.pack, done: make(chan struct{})}
	again := &serve.Server{Store: x.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(x.base.demo, "work"), QueryDir: x.base.pack, Authoring: agent}}
	h = x.rec.Handler(again.Handler())
	improve := strings.Replace(request, "a pull request", "a fork's pull request", 1)
	for _, c := range []struct{ path, body string }{{"/api/query-requests", improve}, {"/api/query-requests/2/sessions", `{}`}} {
		if got := control(t, h, "avery-analyst", http.MethodPost, c.path, c.body); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, got.Code, got.Body)
		}
	}
	<-agent.done
	x.appendTo(t, out, testCodeQL)

	merged, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range merged.Controls {
		if c.CodeQL != "" {
			t.Errorf("control %d names CodeQL %s, and the whole history ran under %s", i+1, c.CodeQL, merged.CodeQL)
		}
	}
	built := replayed(t, out, anchor)
	first, err := built.st.AuthoringSessions(1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := built.st.AuthoringSessions(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || len(second) != 1 || second[0].StartedBy != "avery-analyst" || second[0].State != store.SessionFinished {
		t.Fatalf("the replayed sessions are %+v and %+v, want one each, the second Avery's and finished", first, second)
	}
	if apart := parse(t, second[0].StartedAt).Sub(parse(t, first[0].EndedAt)); apart < 24*time.Hour-time.Second {
		t.Errorf("the appended session began %s after the history before it ended, want a day or more", apart)
	}
	trees, err := built.st.AuthoringASTs(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(trees) != 1 || trees[0].SessionID != second[0].RowID {
		t.Errorf("the appended session printed %+v, want its own one tree", trees)
	}
}

// Appending over a read-only artifact must stage the full history and replace it atomically.
func TestAppendReplacesReadOnlyArtifactsAsAWhole(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: recorded.agent}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	for _, c := range []struct{ path, body string }{{"/api/query-requests", request}, {"/api/query-requests/1/sessions", `{}`}} {
		if got := control(t, h, "avery-analyst", http.MethodPost, c.path, c.body); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, got.Code, got.Body)
		}
	}
	<-recorded.agent.done
	out := recorded.export(t, testCodeQL)
	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	x := extend(t, out, anchor)
	agent := &fakeAgent{records: x.rec.Records(x.st), pack: x.base.pack, done: make(chan struct{})}
	again := &serve.Server{Store: x.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(x.base.demo, "work"), QueryDir: x.base.pack, Authoring: agent}}
	h = x.rec.Handler(again.Handler())
	for _, c := range []struct{ path, body string }{{"/api/query-requests", request}, {"/api/query-requests/2/sessions", `{}`}} {
		if got := control(t, h, "avery-analyst", http.MethodPost, c.path, c.body); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, got.Code, got.Body)
		}
	}
	<-agent.done
	if err := x.rec.Close(); err != nil {
		t.Fatal(err)
	}
	tools := filepath.Join(out, toolsFile)
	if err := os.Chmod(tools, 0o444); err != nil {
		t.Fatal(err)
	}

	if err := Append(x.dir, out, testCodeQL, 24*time.Hour); err != nil {
		t.Fatalf("Append with a read-only prior tools file: %v", err)
	}
	merged, _, err := Load(out)
	if err != nil || len(merged.Controls) != 4 {
		t.Fatalf("the appended scenario has %d controls (%v), want the four controls from both histories", len(merged.Controls), err)
	}
	if _, err := replay(t, out, anchor); err != nil {
		t.Fatalf("the atomically appended scenario does not replay: %v", err)
	}
}

// An account name is only a leak inside a home directory: GitHub's own runner account is "runner",
// and every SARIF rule help linking github.com/actions/runner would otherwise refuse to export.
func TestAnAccountIsALeakOnlyInsideAHomeDirectory(t *testing.T) {
	x := &exporter{home: "/somewhere/else", user: "runner"}
	for _, text := range []string{
		"see https://github.com/actions/runner/issues/1173",
		"/opt/actions/runner/bin",
	} {
		if why := x.leaks(text); why != "" {
			t.Errorf("%q %s", text, why)
		}
	}
	for _, text := range []string{
		"file:///home/runner/.codeql/packages/x.ql",
		"/Users/runner/work/x",
		`C:\Users\runner\work\x`,
	} {
		if why := x.leaks(text); why == "" {
			t.Errorf("%q names the recording account, and was kept", text)
		}
	}
}

// Replay numbers every tree a session printed, referenced or not, so a tree appended after one
// nothing referenced must be numbered past it, not resolve to it.
func TestAppendedTreesAreNumberedPastEveryPrintedTree(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, sessionsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	session := `{"entries":[{"kind":"tree","at":1},{"kind":"event","at":2,"event":{"text":"{{abom:tree:1}}"}},` +
		`{"kind":"tree","at":3}]}`
	if err := os.WriteFile(filepath.Join(dir, sessionsDir, "01.json"), []byte(session), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := numberedAfter(dir, Scenario{Controls: []Control{{Session: "01"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := n.text("{{abom:tree:1}}"); got != "{{abom:tree:3}}" {
		t.Errorf("the first appended tree is %s, want {{abom:tree:3}} after the two printed", got)
	}
}

// A session entry without what its kind names is a malformed scenario: a replay refuses it, rather than
// panicking out of the corpus build that called it.
func TestAReplayRefusesAnEntryMissingWhatItsKindNames(t *testing.T) {
	built := newInstance(t, nil)
	r := &replayer{setup: Setup{Store: built.st}, trees: map[string]string{}}
	for _, kind := range []string{store.EntryEvent, store.EntryTree, store.EntrySpend, store.EntryModel,
		store.EntryTarget, store.EntryTest, store.EntryDraft, store.EntryEnd} {
		t.Run(kind, func(t *testing.T) {
			if err := r.apply(1, &recordedSession{name: "01"}, store.AuthoringEntry{Kind: kind}); err == nil {
				t.Errorf("an empty %s entry was applied", kind)
			}
		})
	}
}

// An appended failure is dated on the re-test's timeline, as its answer is, so its replay never says it
// happened before the re-test began.
func TestAnAppendedFailureIsDatedOnTheReTestsTimeline(t *testing.T) {
	n := numbering{shift: Offset(24 * time.Hour / time.Millisecond)}
	got, err := n.tool("", "", ToolCall{Err: "stale since {{abom:at:5:s}}",
		ErrData: json.RawMessage(`{"why":"read at {{abom:at:5:n}}"}`)})
	if err != nil {
		t.Fatal(err)
	}
	moved := fmt.Sprint(int64(24*time.Hour) + 5)
	if want := "stale since {{abom:at:" + moved + ":s}}"; got.Err != want {
		t.Errorf("the appended error reads %q, want %q", got.Err, want)
	}
	if want := `{"why":"read at {{abom:at:` + moved + `:n}}"}`; string(got.ErrData) != want {
		t.Errorf("the appended error's details read %s, want %s", got.ErrData, want)
	}
}

// absentRequests answers every start as the harness answers one on a request nobody filed.
type absentRequests struct{ *fakeAgent }

func (absentRequests) Start(request int64, _, _ string) (store.AuthoringSession, error) {
	return store.AuthoringSession{}, fmt.Errorf("request %d: %w", request, store.ErrNoQueryRequest)
}

// A session asked for on a request nobody filed is not found, and its replay, which begins no session
// there either, must answer not found too rather than refuse the history.
func TestASessionOnARequestNobodyFiledReplaysAsNotFound(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: absentRequests{recorded.agent}}}
	h := recorded.rec.Handler(srv.Handler())
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/9/sessions", `{}`); got.Code != http.StatusNotFound {
		t.Fatalf("starting a session on request 9: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Replay: %v", err)
	}
}

// Landings date a file to the millisecond, and a pack digest reuses what it read while a file keeps its size
// and time; one rewritten to the same size within that millisecond must still be read again.
func TestAFileLandedTwiceInOneMillisecondIsDigestedAsLanded(t *testing.T) {
	dir, pack := t.TempDir(), t.TempDir()
	first, second := []byte("aaaa"), []byte("bbbb")
	for seq, body := range map[int][]byte{1: first, 2: second} {
		path := filepath.Join(dir, controlLanding(seq), "q.ql")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	r := &replayer{setup: Setup{Dir: dir, Pack: pack, Anchor: anchor}, seen: map[string]fileStamp{}}
	at := Offset(5)
	if err := r.landFiles(controlLanding(1), []Landed{{Path: "q.ql", After: digestOf(first), At: &at}},
		false, anchor); err != nil {
		t.Fatal(err)
	}
	if err := r.landFiles(controlLanding(2), []Landed{{Path: "q.ql", Before: digestOf(first),
		After: digestOf(second), At: &at}}, false, anchor); err != nil {
		t.Fatal(err)
	}
	got, err := packDigest(pack, r.seen)
	if err != nil {
		t.Fatal(err)
	}
	if want, err := PackDigest(pack); err != nil || got != want {
		t.Fatalf("the pack digests as %s, want %s as landed (%v)", short(got), short(want), err)
	}
}

// A replay decides each control as its persona's role, so a recording does too: a viewer's request is refused
// in both, a control by nobody on the roster is not kept, and a read, which names no persona, is answered.
func TestARecordingDecidesEachControlAsItsPersona(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Access: recorded.rec.Access()}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	for persona, want := range map[string]int{"val-viewer": http.StatusForbidden, "nobody": http.StatusBadRequest} {
		if got := control(t, h, persona, http.MethodPost, "/api/query-requests", request); got.Code != want {
			t.Fatalf("filing the request as %s: %d %s, want %d", persona, got.Code, got.Body, want)
		}
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request as avery-analyst: %d %s", got.Code, got.Body)
	}
	read := httptest.NewRequest(http.MethodGet, "/api/query-requests", nil)
	read.Host = "127.0.0.1"
	got := httptest.NewRecorder()
	h.ServeHTTP(got, read)
	if got.Code != http.StatusOK {
		t.Fatalf("reading the requests as no persona: %d %s", got.Code, got.Body)
	}

	out := recorded.export(t, testCodeQL)
	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, c := range s.Controls {
		kept = append(kept, fmt.Sprintf("%s %d", c.Persona, c.Status))
	}
	if want := []string{"val-viewer 403", "avery-analyst 200"}; !slices.Equal(kept, want) {
		t.Fatalf("the scenario keeps %v, want %v", kept, want)
	}
	built := replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	if requests, err := built.st.QueryRequests(); err != nil || len(requests) != 1 {
		t.Fatalf("the replay holds %d requests (%v), want avery-analyst's alone", len(requests), err)
	}

	// Exported for a roster giving val-viewer another role, the refusal would replay as an acceptance.
	other := t.TempDir()
	roster := slices.Clone(testPersonas)
	roster[2].Role = authz.RoleAnalyst
	if err := writeJSON(filepath.Join(other, scenarioFile), Scenario{Format: Format, CodeQL: testCodeQL,
		Personas: roster}); err != nil {
		t.Fatal(err)
	}
	if err := Export(recorded.dir, other); err == nil {
		t.Error("a recording was exported for a roster that decides its controls by other roles")
	}
}

// A control the server refuses for how it was sent decides and changes nothing, and a replay sends every
// control as a control, from loopback: kept, it would replay as one the server acted on.
func TestAControlRefusedForHowItWasSentIsNotKept(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	recorded.rec.SetSentAsControl(srv.SentAsControl)
	h := recorded.rec.Handler(srv.Handler())
	save := func(sent func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/views/actions",
			strings.NewReader(`{"predicate":"flags=findings&scope=owned"}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Abom-Control", "1")
		req.Header.Set(PersonaHeader, "avery-analyst")
		sent(req)
		got := httptest.NewRecorder()
		h.ServeHTTP(got, req)
		return got
	}
	for how, sent := range map[string]func(*http.Request){
		"without the control header":   func(r *http.Request) { r.Header.Del("X-Abom-Control") },
		"from another site":            func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"at a host it does not answer": func(r *http.Request) { r.Host = "elsewhere.example" },
	} {
		if got := save(sent); got.Code != http.StatusForbidden {
			t.Errorf("saving a view %s: %d %s", how, got.Code, got.Body)
		}
	}
	if got := save(func(*http.Request) {}); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}

	out := recorded.export(t, testCodeQL)
	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Controls) != 1 || s.Controls[0].Status != http.StatusOK {
		t.Fatalf("the scenario keeps %+v, want the one view saved", s.Controls)
	}
	replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
}

// A landing names a path inside the pack, and a link inside the pack must not carry the write out of it.
func TestALandingThroughALinkInThePackIsRefused(t *testing.T) {
	dir, pack, outside := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "query.ql"), []byte("theirs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pack, "src")); err != nil {
		t.Fatal(err)
	}
	landed := []byte("landed")
	path := filepath.Join(dir, controlLanding(1), "src", "query.ql")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, landed, 0o644); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	r := &replayer{setup: Setup{Dir: dir, Pack: pack, Anchor: anchor}, seen: map[string]fileStamp{}}
	err := r.landFiles(controlLanding(1), []Landed{{Path: "src/query.ql", After: digestOf(landed)}}, false, anchor)
	if body, _ := os.ReadFile(filepath.Join(outside, "query.ql")); string(body) != "theirs" {
		t.Fatalf("the landing wrote %q outside the pack", body)
	}
	if err == nil {
		t.Error("a landing through a link out of the pack was not refused")
	}
}

// A recording Demo without Copilot offers no sessions, so its server refuses a start before asking whether
// the request exists; its replay must offer none either, or it answers a start the recording never could.
func TestAReplayOffersNoSessionsWhereTheRecordingOfferedNone(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	recorded.rec.SetCapabilities(Capabilities{})
	h := recorded.rec.Handler(srv.Handler())
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/9/sessions", `{}`); got.Code != http.StatusBadRequest {
		t.Fatalf("starting a session with no authoring: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Replay: %v", err)
	}
}

// What a recording kept before it lost a control still reads as a whole history, so a scenario built from it
// would miss the lost control without anybody noticing: such a recording is never exported.
func TestARecordingThatLostAControlIsNotExported(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	h := recorded.rec.Handler(srv.Handler())
	save := `{"predicate":"flags=findings&scope=owned"}`
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions", save); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}
	// The log refuses the next control, as a full disk would.
	if err := recorded.rec.controls.Close(); err != nil {
		t.Fatal(err)
	}
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions", save); got.Code != http.StatusOK {
		t.Fatalf("saving the view again: %d %s", got.Code, got.Body)
	}
	_ = recorded.rec.Close()
	out := t.TempDir()
	if err := writeJSON(filepath.Join(out, scenarioFile), Scenario{Format: Format, CodeQL: testCodeQL,
		Personas: testPersonas}); err != nil {
		t.Fatal(err)
	}
	if err := Export(recorded.dir, out); err == nil {
		t.Fatal("a recording that lost a control was exported")
	}
}

// Each recording replays on a server offering what the one it was made on offered: a history without authoring,
// re-tested on a Demo with it, replays its refused start as refused and the re-test's session as a session.
func TestAnAppendedRecordingReplaysOnTheServerItWasMadeOn(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	recorded.rec.SetCapabilities(Capabilities{})
	h := recorded.rec.Handler(srv.Handler())
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/9/sessions", `{}`); got.Code != http.StatusBadRequest {
		t.Fatalf("starting a session with no authoring: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)

	anchor := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	x := extend(t, out, anchor)
	agent := &fakeAgent{records: x.rec.Records(x.st), pack: x.base.pack, done: make(chan struct{})}
	again := &serve.Server{Store: x.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: filepath.Join(x.base.demo, "work"), QueryDir: x.base.pack, Authoring: agent}}
	x.rec.SetCapabilities(Capabilities{Authoring: true})
	h = x.rec.Handler(again.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	for _, c := range []struct{ path, body string }{{"/api/query-requests", request}, {"/api/query-requests/1/sessions", `{}`}} {
		if got := control(t, h, "avery-analyst", http.MethodPost, c.path, c.body); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, got.Code, got.Body)
		}
	}
	<-agent.done
	x.appendTo(t, out, testCodeQL)

	built := replayed(t, out, anchor)
	if sessions, err := built.st.AuthoringSessions(1); err != nil || len(sessions) != 1 {
		t.Fatalf("the replay holds %d sessions on the re-test's request (%v), want its one", len(sessions), err)
	}
}

// failingAgent begins a session and fails it before it is under way, as the harness does when it cannot
// prepare the session's directory.
type failingAgent struct{ *fakeAgent }

func (a failingAgent) Start(request int64, by, _ string) (store.AuthoringSession, error) {
	id, err := a.records.StartAuthoringSession(request, by, "a-model")
	if err != nil {
		return store.AuthoringSession{}, err
	}
	if err := a.records.EndAuthoringSession(id, store.SessionFailed, "preparing the session's directory"); err != nil {
		return store.AuthoringSession{}, err
	}
	return store.AuthoringSession{}, errors.New("preparing the session's directory")
}

// A session that failed as it started is kept, and its start refused: a replay keeps the session and
// refuses the start too, rather than answering it as one under way.
func TestASessionThatFailedAsItStartedReplaysAsRefused(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: failingAgent{recorded.agent}}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusBadRequest {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	built := replayed(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	if sessions, err := built.st.AuthoringSessions(1); err != nil || len(sessions) != 1 || sessions[0].State != store.SessionFailed {
		t.Fatalf("the replayed sessions are %+v (%v), want the one, failed", sessions, err)
	}
}

// A scenario naming a request no client could send is malformed: a replay refuses it, rather than panicking
// out of the corpus build that called it.
func TestAReplayRefusesAControlNoClientCouldSend(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	h := recorded.rec.Handler(srv.Handler())
	if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions",
		`{"predicate":"flags=findings&scope=owned"}`); got.Code != http.StatusOK {
		t.Fatalf("saving a view: %d %s", got.Code, got.Body)
	}
	out := recorded.export(t, testCodeQL)
	s, _, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	s.Controls[0].Path = "/api/%zz"
	if err := writeJSON(filepath.Join(out, scenarioFile), s); err != nil {
		t.Fatal(err)
	}
	if _, err := replay(t, out, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("a control at /api/%zz was replayed")
	}
}

// busyAgent finds CodeQL held elsewhere on the machine, as the harness does when a run or test holds its lock.
type busyAgent struct{ *fakeAgent }

func (busyAgent) Start(int64, string, string) (store.AuthoringSession, error) {
	return store.AuthoringSession{}, harness.ErrBusy
}

// Whether CodeQL was held elsewhere is the recording machine's, and no state a replay holds says so: a start
// the recording found CodeQL busy for replays as busy, rather than refusing the history.
func TestAStartTheRecordingFoundCodeQLBusyForReplaysAsBusy(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack, Authoring: busyAgent{recorded.agent}}}
	h := recorded.rec.Handler(srv.Handler())
	request := `{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests", request); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if got := control(t, h, "avery-analyst", http.MethodPost, "/api/query-requests/1/sessions", `{}`); got.Code != http.StatusConflict {
		t.Fatalf("starting the session: %d %s", got.Code, got.Body)
	}
	if _, err := replay(t, recorded.export(t, testCodeQL), time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Replay: %v", err)
	}
}

// A test database older than its fixtures is stale, which is read from when each was written, not what each
// holds: a fixture written again unchanged after extraction leaves the replayed database stale too.
func TestAFixtureWrittenAgainUnchangedLeavesItsDatabaseStaleInReplay(t *testing.T) {
	recorded := startRecording(t)
	srv := &serve.Server{Store: recorded.st, Config: serve.Config{Instance: serve.Instance{Mode: serve.ModeDemo},
		WorkDir: recorded.work(), QueryDir: recorded.pack}}
	const fixture, database = "test/Query/.github/workflows/ci.yml", "test/Query/Query.testproj/codeql-database.yml"
	now := time.Now()
	write := func(rel, body string, at time.Time) {
		path := filepath.Join(recorded.pack, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	steps := []func(){
		func() {
			write(fixture, "on: push\n", now)
			write(database, "primaryLanguage: actions\n", now.Add(time.Second))
		},
		func() { write(fixture, "on: push\n", now.Add(2*time.Second)) },
	}
	for i, step := range steps {
		h := recorded.rec.Handler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			step()
			srv.Handler().ServeHTTP(w, req)
		}))
		if got := control(t, h, "avery-analyst", http.MethodPut, "/api/views/actions",
			`{"predicate":"flags=findings&scope=owned"}`); got.Code != http.StatusOK {
			t.Fatalf("control %d: %d %s", i+1, got.Code, got.Body)
		}
	}
	built := replayed(t, recorded.export(t, testCodeQL), time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	modified := func(rel string) time.Time {
		info, err := os.Stat(filepath.Join(built.pack, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	if !modified(fixture).After(modified(database)) {
		t.Errorf("the replayed fixture was written %s, before its database at %s, which the recording's was not",
			modified(fixture), modified(database))
	}
}
