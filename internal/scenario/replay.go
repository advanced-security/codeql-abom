package scenario

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access"
	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/ghauth"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/ingest"
	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Setup is the instance a replay builds into.
type Setup struct {
	// Dir is the scenario.
	Dir   string
	Store store.Backend
	// Clock is the store's, which the replay moves as the record says time passed.
	Clock *Clock
	// Anchor is when the scenario's first control arrives in the instance's history.
	Anchor time.Time
	// Pack is the instance's query pack, and Demo the directory the scenario's placeholders name.
	Pack, Demo string
	// Work is where the instance's runs keep what they analyzed.
	Work string
	// Served is whether the instance serves a repository, which its runs are limited to.
	Served func(string) bool
	// Instance is how the server says what it is, as the recording's said.
	Instance serve.Instance
	Log      io.Writer
}

// Replay rebuilds the recorded history through the server's handlers, stopping on any divergence.
func Replay(ctx context.Context, setup Setup) error {
	s, tools, err := Load(setup.Dir)
	if err != nil {
		return err
	}
	if setup.Log == nil {
		setup.Log = io.Discard
	}
	r := &replayer{setup: setup, scenario: s, answers: map[answerKey][]ToolCall{},
		trees: map[string]string{}, seen: map[string]fileStamp{}}
	for _, call := range tools {
		k := answerKey{control: call.Control, tool: call.Tool, key: setup.timed(call.Key)}
		r.answers[k] = append(r.answers[k], call)
	}
	previous := runner.CustomPackRoot()
	runner.SetCustomPackRoot(setup.Pack)
	defer runner.SetCustomPackRoot(previous)
	handler := r.server().Handler()
	for i, c := range s.Controls {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.control(handler, i+1, c); err != nil {
			return fmt.Errorf("control %d, %s %s as %s: %w", i+1, c.Method, c.Path, c.Persona, err)
		}
	}
	return nil
}

type replayer struct {
	setup    Setup
	scenario Scenario
	// mu guards answers and fault, which a run's analyses reach from its workers.
	mu      sync.Mutex
	answers map[answerKey][]ToolCall
	// fault is a divergence a run's workers met, which its control reports once the run ends.
	fault error
	// seq is the control under way, whose answers alone are read.
	seq int
	// session is the one the control under way began, in the recording.
	session *recordedSession
	// trees names each printed tree by its digest as the instance prints it.
	trees map[string]string
	// cli is the CodeQL the instance ran when the control under way arrived.
	cli string
	// seen is what each file of the pack was when it was last digested.
	seen map[string]fileStamp
}

type answerKey struct {
	control   int
	tool, key string
}

func (s Setup) rooted(text string) string { return Rooted(text, s.Pack, s.Demo) }

// timed resolves a scenario's directories and its times, as on the instance's history.
func (s Setup) timed(text string) string {
	return atPlaceholder.ReplaceAllStringFunc(s.rooted(text), func(m string) string {
		parts := atPlaceholder.FindStringSubmatch(m)
		ns, _ := strconv.ParseInt(parts[1], 10, 64)
		at := s.Anchor.Add(time.Duration(ns)).UTC()
		if parts[2] == "s" {
			return at.Format(time.RFC3339)
		}
		return at.Format(time.RFC3339Nano)
	})
}

// diverged keeps a divergence met where no handler answers for it, for its control to report.
func (r *replayer) diverged(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fault = errors.Join(r.fault, err)
	return err
}

func (r *replayer) control(h http.Handler, seq int, c Control) error {
	r.seq, r.cli = seq, cmp.Or(c.CodeQL, r.scenario.CodeQL)
	r.setup.Clock.Set(c.At.From(r.setup.Anchor))
	r.session = nil
	if c.Session != "" {
		session, err := loadRecordedSession(r.setup.Dir, c.Session)
		if err != nil {
			return err
		}
		r.session = &session
	}
	req := httptest.NewRequest(c.Method, r.setup.timed(c.Path),
		bytes.NewReader([]byte(r.setup.timed(string(c.Body)))))
	req.Host = "127.0.0.1"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Abom-Control", "1")
	req.Header.Set(PersonaHeader, c.Persona)
	got := httptest.NewRecorder()
	h.ServeHTTP(got, req)
	if got.Code != c.Status {
		return fmt.Errorf("the instance answered %d where the recording answered %d: %s", got.Code, c.Status,
			strings.TrimSpace(got.Body.String()))
	}
	if r.session != nil {
		return errors.New("the recording began a session here, and the instance began none")
	}
	if err := r.awaitRun(c); err != nil {
		return err
	}
	r.mu.Lock()
	fault := r.fault
	r.fault = nil
	r.mu.Unlock()
	if fault != nil {
		return fault
	}
	if len(c.Landing) > 0 {
		if err := r.landFiles(filepath.Join(r.setup.Dir, controlLanding(seq)), c.Landing, true,
			c.At.From(r.setup.Anchor)); err != nil {
			return err
		}
	}
	pack, err := packDigest(r.setup.Pack, r.seen)
	if err != nil {
		return err
	}
	if pack != c.Pack {
		return fmt.Errorf("the query pack differs from the recording's after it (%s, not %s)", short(pack),
			short(c.Pack))
	}
	return nil
}

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

var runStart = regexp.MustCompile(`^/api/runs/([0-9]+)/start$`)

// awaitRun waits for a run the control started, which the server carries out after answering.
func (r *replayer) awaitRun(c Control) error {
	m := runStart.FindStringSubmatch(c.Path)
	if m == nil || c.Method != http.MethodPost || c.Status != http.StatusOK {
		return nil
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	for wait := time.Now().Add(5 * time.Minute); time.Now().Before(wait); {
		run, err := r.setup.Store.AnalysisRun(id)
		if err != nil {
			return err
		}
		if run.State != store.RunPending && run.State != store.RunRunning {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("run %d did not finish", id)
}

// answer returns the recorded answer for the current control; repeats reuse the last.
func (r *replayer) answer(tool, key string) (ToolCall, error) {
	r.mu.Lock()
	k := answerKey{control: r.seq, tool: tool, key: key}
	calls := r.answers[k]
	if len(calls) == 0 {
		r.mu.Unlock()
		return ToolCall{}, fmt.Errorf("the recording holds no %s answer for %q during control %d", tool, key, k.control)
	}
	call := calls[0]
	if len(calls) > 1 {
		r.answers[k] = calls[1:]
	}
	r.mu.Unlock()
	r.setup.Clock.Set(call.At.From(r.setup.Anchor))
	if call.Err != "" {
		return call, errors.New(r.setup.timed(call.Err))
	}
	return call, nil
}

func (r *replayer) decode(tool, key string, v any) error {
	call, err := r.answer(tool, key)
	if err != nil {
		if call.Err != "" {
			return err
		}
		return r.diverged(err)
	}
	if err := json.Unmarshal([]byte(r.setup.timed(string(call.Answer))), v); err != nil {
		return r.diverged(fmt.Errorf("decoding %s answer for %q: %w", tool, key, err))
	}
	return nil
}

// server answers from the record instead of CodeQL, Copilot or GitHub, as each control's persona.
func (r *replayer) server() *serve.Server {
	st := r.setup.Store
	crawl := &expand.Expander{Store: st, Fetcher: &expand.Checkout{BaseURL: "https://github.demo.invalid"},
		SourcePolicy: &sourcepolicy.Policy{Read: publicSources{}, Owned: st.RepositoryIsOwned, Now: r.setup.Clock.Now}}
	executor := &expand.Executor{Store: st, Resolver: replayResolver{r}, Ingester: ingest.New(st, st.NewWriter(0)),
		Crawl: crawl, Remote: replayRemote{r}, Suites: []string{customql.Suite},
		WorkDir: filepath.Join(r.setup.Work, "runs")}
	users := map[string]access.User{}
	for _, p := range r.scenario.Personas {
		users[p.Username] = p.User()
	}
	refuse := errors.New("a replayed instance reads no GitHub identity")
	return &serve.Server{Store: st, Config: serve.Config{
		Log: r.setup.Log, WorkDir: r.setup.Work, Instance: r.setup.Instance, Served: r.setup.Served,
		Verify: func(context.Context) (ghauth.Identity, error) { return ghauth.Identity{}, refuse },
		ListRepositories: func(context.Context, string, bool) ([]ghauth.Repository, error) {
			return nil, refuse
		},
		ReadProperties: func(context.Context, string) ([]ghauth.PropertyDefinition, []ghauth.RepositoryProperties, error) {
			return nil, nil, refuse
		},
		Executor: executor, Tester: replayTester{r}, QueryDir: r.setup.Pack, Printer: replayTester{r},
		Authoring: replayAuthoring{r}, Access: personas(users), Files: replayFiles{r},
	}}
}

// personas signs each control in as the persona the recording made it as, in process alone.
type personas map[string]access.User

func (p personas) User(req *http.Request) (access.User, bool) {
	u, ok := p[req.Header.Get(PersonaHeader)]
	return u, ok
}
func (personas) Page(w http.ResponseWriter, _ *http.Request)     { w.WriteHeader(http.StatusNotFound) }
func (personas) Login(w http.ResponseWriter, _ *http.Request)    { w.WriteHeader(http.StatusNotFound) }
func (personas) Callback(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }
func (personas) Logout(w http.ResponseWriter, _ *http.Request)   { w.WriteHeader(http.StatusNotFound) }
func (personas) Activity(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }

// Ended and Idle: a persona's session never ends, so nothing ended and no idle limit applies.
func (personas) Ended(*http.Request) string                     { return "" }
func (personas) Idle(*http.Request) (left, limit time.Duration) { return 0, 0 }

// publicSources answers for a Demo's repositories as its simulated GitHub does: every one is public.
type publicSources struct{}

func (publicSources) SourceAccess(_ context.Context, repository string) (catalog.SourceAccess, error) {
	return catalog.SourceAccess{Repository: repository, Visibility: "public"}, nil
}

func (publicSources) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return catalog.DefaultSetup{}, errors.New("a replayed instance reads no default setup")
}

func (publicSources) CheckScanningAccess(context.Context, string) error { return nil }

type replayResolver struct{ r *replayer }

func (x replayResolver) ResolveQueries(_ context.Context, suite string) ([]string, error) {
	var paths []string
	return paths, x.r.decode(ToolResolveQueries, suite, &paths)
}

func (x replayResolver) ResolveMetadata(_ context.Context, path string) (runner.Metadata, error) {
	var md runner.Metadata
	return md, x.r.decode(ToolResolveMetadata, MetadataKey(path), &md)
}

func (x replayResolver) Version(context.Context) (string, error) { return x.r.cli, nil }

// replayTester answers tests from the record instead of running CodeQL.
type replayTester struct{ r *replayer }

func (x replayTester) Version(context.Context) (string, error) { return x.r.cli, nil }
func (replayTester) InstallPack(context.Context) error         { return nil }
func (x replayTester) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	return replayResolver(x).ResolveMetadata(ctx, path)
}

func (x replayTester) RunTests(_ context.Context, tests []string) (runner.TestResult, error) {
	var got runner.TestResult
	return got, x.r.decode(ToolRunTests, TestsKey(tests), &got)
}

func (replayTester) PrintAST(context.Context, string, []string) (runner.PrintedTree, error) {
	return runner.PrintedTree{}, errors.New("a scenario records trees only as the sessions that printed them")
}

type replayRemote struct{ r *replayer }

// Run answers an analysis as recorded; one the recording cannot answer stops the replay, since the
// run would otherwise end with a failed member the recorded run never had.
func (x replayRemote) Run(_ context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	call, err := x.r.answer(ToolAnalyze, AnalysisKey(t))
	if err != nil && call.Err != "" {
		return expand.RemoteOutput{}, err
	}
	if err != nil {
		return expand.RemoteOutput{}, x.r.diverged(err)
	}
	out, err := x.analysis(call, dir)
	if err != nil {
		return expand.RemoteOutput{}, x.r.diverged(fmt.Errorf("the recorded analysis of %s: %w", AnalysisKey(t), err))
	}
	return out, nil
}

func (x replayRemote) analysis(call ToolCall, dir string) (expand.RemoteOutput, error) {
	var a Analysis
	if err := json.Unmarshal(call.Answer, &a); err != nil {
		return expand.RemoteOutput{}, err
	}
	out := expand.RemoteOutput{Commit: a.Commit, Ref: a.Ref, Digest: a.Digest}
	if call.File == "" {
		return out, nil
	}
	if !regular.Plain(call.File) {
		return expand.RemoteOutput{}, outside(call.File)
	}
	root, err := os.OpenRoot(x.r.setup.Dir)
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	defer func() { _ = root.Close() }()
	body, err := readScenarioFile(root, call.File)
	if err != nil {
		return expand.RemoteOutput{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return expand.RemoteOutput{}, err
	}
	out.SarifPath = filepath.Join(dir, "findings.sarif")
	return out, os.WriteFile(out.SarifPath, []byte(x.r.setup.rooted(string(body))), 0o644)
}

type replayFiles struct{ r *replayer }

// FilesKey is what an example's read is looked up by.
func FilesKey(repository, commit string, paths []string) string {
	return repository + "@" + commit + ":" + strings.Join(paths, ",")
}

// RefsKey is what a resolution of references is looked up by.
func RefsKey(qs []catalog.RefQuestion) string {
	body, _ := json.Marshal(qs)
	return string(body)
}

// The answers of the simulated GitHub a scenario keeps.
const (
	ToolResolveRefs = "resolve-refs"
	ToolCommitFiles = "commit-files"
)

func (x replayFiles) ResolveRefs(_ context.Context, qs []catalog.RefQuestion) (catalog.RefBatch, error) {
	var b catalog.RefBatch
	return b, x.r.decode(ToolResolveRefs, RefsKey(qs), &b)
}

func (x replayFiles) CommitFiles(_ context.Context, repository, commit string, paths []string) (catalog.FileBatch, error) {
	var b catalog.FileBatch
	return b, x.r.decode(ToolCommitFiles, FilesKey(repository, commit, paths), &b)
}

// replayAuthoring replays each recorded session's entries and pack changes.
type replayAuthoring struct{ r *replayer }

func (x replayAuthoring) Start(request int64, by, _ string) (store.AuthoringSession, error) {
	recorded := x.r.session
	if recorded == nil {
		return store.AuthoringSession{}, errors.New("the recording began no session here")
	}
	x.r.session = nil
	if recorded.Request != request {
		return store.AuthoringSession{}, fmt.Errorf("the recording began a session on request %d, not %d",
			recorded.Request, request)
	}
	if err := x.r.keep(recorded, by); err != nil {
		return store.AuthoringSession{}, err
	}
	sessions, err := x.r.setup.Store.AuthoringSessions(request)
	if err != nil || len(sessions) == 0 {
		return store.AuthoringSession{}, errors.Join(err, errors.New("the session kept nothing"))
	}
	return sessions[0], nil
}

func (replayAuthoring) Stop(int64) bool                 { return false }
func (replayAuthoring) InFlight(int64) []harness.Flight { return nil }
func (replayAuthoring) StopDraft(int64) bool            { return false }
func (x replayAuthoring) Draft(int64, string, []harness.Picked, string, string) (store.AuthoringSession, error) {
	return store.AuthoringSession{}, errors.New("a scenario holds no drafting session")
}

// recordedSession keeps entries as text, since placeholders name earlier trees.
type recordedSession struct {
	Session
	Entries []rawEntry `json:"entries"`
	name    string
}

type rawEntry struct {
	At   Offset          `json:"at"`
	Body json.RawMessage `json:"-"`
}

func (e *rawEntry) UnmarshalJSON(b []byte) error {
	var at struct {
		At Offset `json:"at"`
	}
	if err := json.Unmarshal(b, &at); err != nil {
		return err
	}
	e.At, e.Body = at.At, append(json.RawMessage{}, b...)
	return nil
}

func loadRecordedSession(dir, name string) (recordedSession, error) {
	var s recordedSession
	if !filepath.IsLocal(name) {
		return s, outside(name)
	}
	body, err := os.ReadFile(filepath.Join(dir, sessionsDir, name+".json"))
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return s, fmt.Errorf("reading session %s: %w", name, err)
	}
	s.name = name
	return s, nil
}

var (
	atPlaceholder   = regexp.MustCompile(`\{\{abom:at:(-?[0-9]+):([sn])\}\}`)
	treePlaceholder = regexp.MustCompile(`\{\{abom:tree:([0-9]+)\}\}`)
)

// resolve replaces a scenario's placeholders with the instance's directories, times and trees.
func (r *replayer) resolve(text string) (string, error) {
	text = r.setup.timed(text)
	var missing error
	text = treePlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		n := treePlaceholder.FindStringSubmatch(m)[1]
		digest, ok := r.trees[n]
		if !ok {
			missing = fmt.Errorf("an entry names tree %s before any session printed it", n)
		}
		return digest
	})
	return text, missing
}

// keep keeps one recorded session again, as by, then lands what it left in the pack.
func (r *replayer) keep(s *recordedSession, by string) error {
	st := r.setup.Store
	r.setup.Clock.Set(s.Start.From(r.setup.Anchor))
	id, err := st.StartAuthoringSession(s.Request, by, s.Model)
	if err != nil {
		return err
	}
	// The CLI extracts a test's database when it runs the test, so the last run dates what lands.
	var extracted time.Time
	for i, raw := range s.Entries {
		r.setup.Clock.Set(raw.At.From(r.setup.Anchor))
		text, err := r.resolve(string(raw.Body))
		if err != nil {
			return err
		}
		var e store.AuthoringEntry
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			return fmt.Errorf("entry %d of session %s: %w", i+1, s.name, err)
		}
		if err := r.apply(id, s, e); err != nil {
			return fmt.Errorf("entry %d of session %s, a %s: %w", i+1, s.name, e.Kind, err)
		}
		if e.Kind == store.EntryTest {
			if ran, err := time.Parse(time.RFC3339Nano, e.Test.RanAt); err == nil {
				extracted = ran
			}
		}
	}
	if extracted.IsZero() {
		extracted = r.setup.Clock.Now()
	}
	return r.land(s, extracted)
}

// apply keeps one entry through the call that kept it in the recording.
func (r *replayer) apply(session int64, s *recordedSession, e store.AuthoringEntry) error {
	st := r.setup.Store
	switch e.Kind {
	case store.EntryEvent:
		event := *e.Event
		event.SessionID, event.RowID, event.PolicyID = session, 0, 0
		_, err := st.RecordAuthoringEvent(event)
		return err
	case store.EntryTree:
		tree := *e.Tree
		tree.SessionID, tree.RowID, tree.Digest = session, 0, ""
		if _, err := st.RecordAuthoringAST(tree); err != nil {
			return err
		}
		r.trees[strconv.Itoa(len(r.trees)+1)] = store.TreeDigest(tree.Body)
		return nil
	case store.EntrySpend:
		return st.AddAuthoringSpend(session, *e.Spend)
	case store.EntryModel:
		return st.SetAuthoringSessionModel(session, e.Model)
	case store.EntryTarget:
		return st.DecideTarget(s.Request, e.Target.QueryID, e.Target.Rationale)
	case store.EntryTest:
		return st.RecordQueryTest(*e.Test)
	case store.EntryDraft:
		draft := *e.Draft
		draft.SessionID = session
		_, err := st.RecordRequestDraft(draft)
		return err
	case store.EntryEnd:
		return st.EndAuthoringSession(session, e.End.State, e.End.Detail)
	}
	return fmt.Errorf("no entry of kind %q", e.Kind)
}

// land writes a session's pack changes as of at; test databases go last so they are newer than their fixtures.
func (r *replayer) land(s *recordedSession, at time.Time) error {
	return r.landFiles(filepath.Join(r.setup.Dir, sessionLanding(s.name)), s.Landing, false, at)
}

// landFiles copies landing's files from the directory from, skipping ones already reproduced, and dates
// every file it leaves at, so the pack keeps the replayed timeline rather than the wall clock's.
func (r *replayer) landFiles(from string, landing []Landed, reproduced bool, at time.Time) error {
	for _, l := range landing {
		if !regular.Plain(l.Path) {
			return fmt.Errorf("%q names a path outside the query pack", l.Path)
		}
	}
	bodies, err := readTree(from)
	if err != nil {
		return err
	}
	have, err := packFiles(r.setup.Pack, r.seen)
	if err != nil {
		return err
	}
	landing = slices.Clone(landing)
	slices.SortStableFunc(landing, func(a, b Landed) int {
		return cmp.Compare(inDatabase(a.Path), inDatabase(b.Path))
	})
	for _, l := range landing {
		path := filepath.Join(r.setup.Pack, filepath.FromSlash(l.Path))
		if reproduced && have[l.Path] == l.After {
			if l.After != "" {
				if err := os.Chtimes(path, at, at); err != nil {
					return err
				}
			}
			continue
		}
		if have[l.Path] != l.Before {
			return fmt.Errorf("the instance found %s otherwise than the recording's did", l.Path)
		}
		if l.After == "" {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		body, ok := bodies[l.Path]
		if !ok || digestOf(body) != l.After {
			return fmt.Errorf("the scenario does not hold %s as the recording left it", l.Path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return err
		}
		if err := os.Chtimes(path, at, at); err != nil {
			return err
		}
	}
	return nil
}

// inDatabase is 1 for a path inside a test database, and 0 for any other.
func inDatabase(path string) int {
	for _, part := range strings.Split(path, "/") {
		if strings.HasSuffix(part, ".testproj") {
			return 1
		}
	}
	return 0
}

// readTree reads every file under dir by its slash path within it; a landing that only removed files
// has no directory, since git keeps none that is empty.
func readTree(dir string) (map[string][]byte, error) {
	out := map[string][]byte{}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == dir {
				return filepath.SkipDir
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		body, err := readScenarioFile(root, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = body
		return nil
	})
	return out, err
}

func readScenarioFile(root *os.Root, path string) ([]byte, error) {
	if err := regular.Within(root, path); err != nil {
		return nil, err
	}
	file, err := regular.OpenIn(root, filepath.FromSlash(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

// readLanding reads a recording's archive of what a control or session left in the pack.
func readLanding(path string) (map[string][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out[h.Name] = body
	}
}
