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
	"github.com/advanced-security/codeql-abom/internal/sarifin"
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
		trees: map[string]string{}, seen: map[string]fileStamp{}, canceled: canceledRuns(s.Controls),
		reached: make(chan struct{}, 1), hasAuthoring: true}
	markCancels(tools, r.canceled)
	for _, call := range tools {
		if call.Tool == ToolResolveRefs || call.Tool == ToolCommitFiles {
			r.hasFiles = true
		}
		if call.Tool == ToolTesterVersion || call.Tool == ToolRunTests || call.Tool == ToolInstallPack {
			r.hasTester = true
		}
		if call.Tool == ToolPrinterVersion || call.Tool == ToolPrintAST {
			r.hasPrinter = true
		}
		if call.Tool == ToolRunInstall {
			r.hasRunInstaller = true
		}
		k := answerKey{control: call.Control, tool: call.Tool, key: setup.timed(call.Key)}
		r.answers[k] = append(r.answers[k], call)
	}
	if s.Capabilities != nil {
		r.capable(*s.Capabilities)
	}
	previous := runner.CustomPackRoot()
	runner.SetCustomPackRoot(setup.Pack)
	defer runner.SetCustomPackRoot(previous)
	server := r.server()
	r.runActive = server.RunUnderWay
	handler := server.Handler()
	for i, c := range s.Controls {
		if err := ctx.Err(); err != nil {
			return err
		}
		// An appended recording was made on a server of its own, which offered what it offered.
		if c.Capabilities != nil {
			r.capable(*c.Capabilities)
			server = r.server()
			r.runActive = server.RunUnderWay
			handler = server.Handler()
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
	// mu guards answers, fault and the control under way, which a run's analyses reach from its workers.
	mu      sync.Mutex
	answers map[answerKey][]ToolCall
	// fault is a divergence a run's workers met, which its control reports once the run ends.
	fault error
	// seq is the control under way, whose answers alone are read.
	seq int
	// runControl is the control that started the run under way, whose answers alone the run reads.
	runControl int
	// canceled holds each control whose run the next control canceled while it was under way, and whether
	// the run answered anything before it was.
	canceled map[int]bool
	// reached says a run gave the last answer it gave before the recording canceled it.
	reached chan struct{}
	// hasFiles reports whether the recording server had an example-file reader.
	hasFiles        bool
	hasTester       bool
	hasPrinter      bool
	hasRunInstaller bool
	// hasAuthoring leaves no answer to infer it from, so a recording naming no capabilities is taken to have had it.
	hasAuthoring bool
	runActive    func(int64) bool
	// session is the one the control under way began, in the recording.
	session *recordedSession
	// status is how the recording answered the control under way.
	status int
	// began is the session the last control began, which the control after it may stop.
	began *recordedSession
	// stops is the session the control under way stopped in the recording, which the replay already ended.
	stops *recordedSession
	// trees names each printed tree by its digest as the instance prints it.
	trees map[string]string
	// cli is the CodeQL the instance ran when the control under way arrived.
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

// takeFault is the divergence a run's workers met since it was last taken.
func (r *replayer) takeFault() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	fault := r.fault
	r.fault = nil
	return fault
}

func (r *replayer) control(h http.Handler, seq int, c Control) error {
	r.mu.Lock()
	r.seq = seq
	// A canceled run is still under way as the control canceling it arrives.
	if _, ok := r.canceled[seq-1]; !ok {
		r.runControl = 0
	}
	if idIn(runStart, c.Method, controlPath(c)) != 0 {
		r.runControl = seq
	}
	r.mu.Unlock()
	r.setup.Clock.Set(c.At.From(r.setup.Anchor))
	if err := r.lock(seq, c); err != nil {
		return err
	}
	r.stops = nil
	if c.Stopped {
		r.stops = r.began
	}
	r.session, r.began = nil, nil
	r.status = c.Status
	if c.Session != "" {
		session, err := loadRecordedSession(r.setup.Dir, c.Session)
		if err != nil {
			return err
		}
		r.session, r.began = &session, &session
	}
	if err := r.dispatch(h, c); err != nil {
		return err
	}
	if err := r.await(seq, c); err != nil {
		return errors.Join(err, r.takeFault())
	}
	if fault := r.takeFault(); fault != nil {
		return fault
	}
	if len(c.Landing) > 0 {
		if err := r.landFiles(controlLanding(seq), c.Landing, true,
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

// dispatch asks the instance for a control, as the recording's persona, and checks it answered as recorded.
func (r *replayer) dispatch(h http.Handler, c Control) error {
	req, err := http.NewRequest(c.Method, r.setup.timed(c.Path), bytes.NewReader([]byte(r.setup.timed(string(c.Body)))))
	if err != nil {
		return fmt.Errorf("the scenario holds a control no client could send: %w", err)
	}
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
	return nil
}

// await waits for what a control left under way: a run, or one the next control cancels, only as far
// as the point it was canceled at.
func (r *replayer) await(seq int, c Control) error {
	answered, canceled := r.canceled[seq]
	if !canceled {
		return r.awaitRun(c)
	}
	if !answered {
		return nil
	}
	id := idIn(runStart, c.Method, controlPath(c))
	for wait := time.Now().Add(5 * time.Minute); time.Now().Before(wait); {
		select {
		case <-r.reached:
			return nil
		case <-time.After(5 * time.Millisecond):
		}
		if r.runActive != nil {
			if !r.runActive(id) {
				return fmt.Errorf("run %d finished before where the recording canceled it", id)
			}
		} else {
			run, err := r.setup.Store.AnalysisRun(id)
			if err != nil {
				return err
			}
			if run.State != store.RunPending && run.State != store.RunRunning {
				return fmt.Errorf("run %d ended %s before where the recording canceled it", id, run.State)
			}
		}
	}
	return fmt.Errorf("run %d never reached where the recording canceled it", id)
}

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// The controls a recording and a replay treat apart, by the run, request or run drafted from they name.
var (
	runStart    = regexp.MustCompile(`^/api/runs/([0-9]+)/start$`)
	runCancel   = regexp.MustCompile(`^/api/runs/([0-9]+)/cancel$`)
	sessionStop = regexp.MustCompile(`^/api/query-requests/([0-9]+)/sessions/stop$`)
	draftStop   = regexp.MustCompile(`^/api/runs/([0-9]+)/drafts/stop$`)
)

// idIn is the id a POST to path names by pattern, and 0 for any other control.
func idIn(pattern *regexp.Regexp, method, path string) int64 {
	m := pattern.FindStringSubmatch(path)
	if m == nil || method != http.MethodPost {
		return 0
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}

// controlPath is the path a control was asked at, without its query.
func controlPath(c Control) string {
	path, _, _ := strings.Cut(c.Path, "?")
	return path
}

// canceledRuns are the controls whose run the next control canceled while it was under way.
func canceledRuns(controls []Control) map[int]bool {
	out := map[int]bool{}
	for i, start := range controls {
		id := idIn(runStart, start.Method, controlPath(start))
		if id == 0 || start.Status != http.StatusOK {
			continue
		}
		for j := i + 1; j < len(controls); j++ {
			next := controls[j]
			if idIn(runCancel, next.Method, controlPath(next)) == 0 {
				break
			}
			if next.Status != http.StatusOK {
				continue
			}
			if idIn(runCancel, next.Method, controlPath(next)) == id {
				out[i+1] = false
			}
			break
		}
	}
	return out
}

// markCancels marks the last answer each canceled run gave, including the resolver's version answer,
// which its replay also reads before it can dispatch the next resolver call.
func markCancels(tools []ToolCall, canceled map[int]bool) {
	last := map[int]int{}
	for i, call := range tools {
		if _, ok := canceled[call.Control]; ok && call.Tool != ToolTesterVersion && call.Tool != ToolPrinterVersion {
			last[call.Control] = i
		}
	}
	for control, i := range last {
		tools[i].cancels = true
		canceled[control] = true
	}
}

// awaitRun waits for a run the control started or canceled, which the server carries out after answering.
func (r *replayer) awaitRun(c Control) error {
	id := idIn(runStart, c.Method, controlPath(c))
	if id == 0 {
		id = idIn(runCancel, c.Method, controlPath(c))
	}
	if id == 0 || c.Status != http.StatusOK {
		return nil
	}
	for wait := time.Now().Add(5 * time.Minute); time.Now().Before(wait); {
		if r.runActive != nil {
			if !r.runActive(id) {
				return nil
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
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
	seq := r.seq
	r.mu.Unlock()
	return r.answerAt(seq, tool, key)
}

// runAnswer is answer for a run, read under the control that started it. At the last answer the run gave
// before the recording canceled it, it waits for the replay's cancel, so the run stops where it stopped.
func (r *replayer) runAnswer(ctx context.Context, tool, key string) (ToolCall, error) {
	r.mu.Lock()
	control := cmp.Or(r.runControl, r.seq)
	r.mu.Unlock()
	call, err := r.answerAt(control, tool, key)
	if !call.cancels {
		return call, err
	}
	select {
	case r.reached <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Minute):
		return ToolCall{}, errors.New("the run was never canceled where the recording canceled it")
	}
	if call.Canceled {
		return call, ctx.Err()
	}
	return call, err
}

func (r *replayer) answerAt(control int, tool, key string) (ToolCall, error) {
	r.mu.Lock()
	k := answerKey{control: control, tool: tool, key: key}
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
		if call.ErrKind == "nothing-to-analyze" {
			var details recordedNothing
			if err := json.Unmarshal([]byte(r.setup.timed(string(call.ErrData))), &details); err != nil {
				return ToolCall{}, r.diverged(fmt.Errorf("decoding structured %s error: %w", tool, err))
			}
			return call, &expand.NothingToAnalyze{Tree: expand.Tree{Ref: details.Ref, SHA: details.SHA}, Why: details.Why}
		}
		return call, errors.New(r.setup.timed(call.Err))
	}
	return call, nil
}

func (r *replayer) decode(tool, key string, v any) error {
	call, err := r.answer(tool, key)
	return r.decoded(call, err, tool, key, v)
}

func (r *replayer) decodeRun(ctx context.Context, tool, key string, v any) error {
	call, err := r.runAnswer(ctx, tool, key)
	return r.decoded(call, err, tool, key, v)
}

func (r *replayer) decoded(call ToolCall, err error, tool, key string, v any) error {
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

// capable offers what a recording's server offered.
func (r *replayer) capable(c Capabilities) {
	r.hasTester, r.hasPrinter = c.Tester, c.Printer
	r.hasFiles, r.hasRunInstaller, r.hasAuthoring = c.Files, c.RunInstaller, c.Authoring
}

// server answers from the record instead of CodeQL, Copilot or GitHub, as each control's persona.
func (r *replayer) server() *serve.Server {
	st := r.setup.Store
	crawl := &expand.Expander{Store: st, Fetcher: &expand.Checkout{BaseURL: "https://github.demo.invalid"},
		SourcePolicy: &sourcepolicy.Policy{Read: publicSources{}, Owned: st.RepositoryIsOwned, Now: r.setup.Clock.Now}}
	var install func(context.Context) error
	if r.hasRunInstaller {
		install = func(ctx context.Context) error {
			var installed bool
			return r.decodeRun(ctx, ToolRunInstall, "", &installed)
		}
	}
	executor := &expand.Executor{Store: st, Resolver: replayResolver{r}, Ingester: ingest.New(st, st.NewWriter(0)),
		Crawl: crawl, Remote: replayRemote{r}, Suites: []string{customql.Suite},
		WorkDir: filepath.Join(r.setup.Work, "runs"), Install: install}
	var tester serve.QueryTester
	if r.hasTester {
		tester = replayTester{r}
	}
	var printer serve.ASTPrinter
	if r.hasPrinter {
		printer = replayPrinter{r}
	}
	var files serve.ExampleFiles
	if r.hasFiles {
		files = replayFiles{r}
	}
	var authoring serve.Authoring
	if r.hasAuthoring {
		authoring = replayAuthoring{r}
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
		Executor: executor, Tester: tester, QueryDir: r.setup.Pack, Printer: printer,
		Authoring: authoring, Access: newPersonas(r.scenario.Personas), Files: files,
	}}
}

// personas signs each control in as the persona its PersonaHeader names, in process alone; reader, where
// given, signs in a read that names none.
type personas struct {
	users  map[string]access.User
	reader *access.User
}

func newPersonas(roster []Persona) personas {
	users := map[string]access.User{}
	for _, p := range roster {
		users[p.Username] = p.User()
	}
	return personas{users: users}
}

func (p personas) User(req *http.Request) (access.User, bool) {
	name := req.Header.Get(PersonaHeader)
	if u, ok := p.users[name]; ok {
		return u, true
	}
	if name == "" && p.reader != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
		return *p.reader, true
	}
	return access.User{}, false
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

func (x replayResolver) ResolveQueries(ctx context.Context, suite string) ([]string, error) {
	var paths []string
	return paths, x.r.decodeRun(ctx, ToolResolveQueries, suite, &paths)
}

func (x replayResolver) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	var md runner.Metadata
	return md, x.r.decodeRun(ctx, ToolResolveMetadata, MetadataKey(path), &md)
}

func (x replayResolver) Version(ctx context.Context) (string, error) {
	var version string
	return version, x.r.decodeRun(ctx, ToolVersion, "", &version)
}

// replayTester answers tests from the record instead of running CodeQL.
type replayTester struct{ r *replayer }

func (x replayTester) Version(_ context.Context) (string, error) {
	var version string
	return version, x.r.decode(ToolTesterVersion, "", &version)
}
func (x replayTester) InstallPack(_ context.Context) error {
	var installed bool
	return x.r.decode(ToolInstallPack, "", &installed)
}
func (x replayTester) ResolveMetadata(_ context.Context, path string) (runner.Metadata, error) {
	var md runner.Metadata
	return md, x.r.decode(ToolResolveMetadata, MetadataKey(path), &md)
}

func (x replayTester) RunTests(_ context.Context, tests []string) (runner.TestResult, error) {
	var got runner.TestResult
	return got, x.r.decode(ToolRunTests, TestsKey(tests), &got)
}

type replayPrinter struct{ r *replayer }

func (x replayPrinter) Version(_ context.Context) (string, error) {
	var version string
	return version, x.r.decode(ToolPrinterVersion, "", &version)
}

func (x replayPrinter) PrintAST(_ context.Context, database string, sources []string) (runner.PrintedTree, error) {
	var tree runner.PrintedTree
	err := x.r.decode(ToolPrintAST, printASTKey(database, sources), &tree)
	return tree, err
}

type replayRemote struct{ r *replayer }

// Run answers an analysis as recorded; one the recording cannot answer stops the replay, since the
// run would otherwise end with a failed member the recorded run never had.
func (x replayRemote) Run(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	call, err := x.r.runAnswer(ctx, ToolAnalyze, AnalysisKey(t))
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
	findings := []byte(x.r.setup.rooted(string(body)))
	// A run ingests what it can and still succeeds, so findings it cannot read would replay as none.
	if err := sarifin.Stream(bytes.NewReader(findings), sarifin.Handler{}); err != nil {
		return expand.RemoteOutput{}, fmt.Errorf("%s holds findings no run can read: %w", call.File, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return expand.RemoteOutput{}, err
	}
	out.SarifPath = filepath.Join(dir, "findings.sarif")
	return out, os.WriteFile(out.SarifPath, findings, 0o644)
}

type replayFiles struct{ r *replayer }

// FilesKey is what an example's read is looked up by.
func FilesKey(repository, commit string, paths []string) string {
	return keyOf(struct {
		Repository string   `json:"repository"`
		Commit     string   `json:"commit"`
		Paths      []string `json:"paths"`
	}{repository, commit, paths})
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
		return store.AuthoringSession{}, x.r.unstarted(request)
	}
	x.r.session = nil
	if recorded.Request != request {
		return store.AuthoringSession{}, fmt.Errorf("the recording began a session on request %d, not %d",
			recorded.Request, request)
	}
	if err := x.r.keep(recorded, by); err != nil {
		return store.AuthoringSession{}, err
	}
	if err := x.r.failedToStart(recorded); err != nil {
		return store.AuthoringSession{}, err
	}
	sessions, err := x.r.setup.Store.AuthoringSessions(request)
	if err != nil || len(sessions) == 0 {
		return store.AuthoringSession{}, errors.Join(err, errors.New("the session kept nothing"))
	}
	return sessions[0], nil
}

// failedToStart is why a session the recording kept was refused as it started: the harness ends one it cannot
// get under way, and the server answers its start with the error.
func (r *replayer) failedToStart(s *recordedSession) error {
	if r.status == http.StatusOK {
		return nil
	}
	return fmt.Errorf("session %s failed as it started", s.name)
}

// unstarted is why a start the recording began no session for was refused, as far as the instance can say
// without an agent: a request nobody filed is not found, as the harness answers, and CodeQL the recording
// found in use elsewhere on its machine, which no state a replay holds can show, is busy.
func (r *replayer) unstarted(request int64) error {
	requests, err := r.setup.Store.QueryRequests()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(requests, func(q store.QueryRequest) bool { return q.RowID == request }) {
		return fmt.Errorf("request %d: %w", request, store.ErrNoQueryRequest)
	}
	if r.status == http.StatusConflict {
		return harness.ErrBusy
	}
	return errors.New("the recording began no session here")
}

// Stop answers for the stop the recording made while the session worked; the replay ran it to its end.
func (x replayAuthoring) Stop(request int64) bool {
	if s := x.r.stops; s == nil || s.Run != 0 || s.Request != request {
		return false
	}
	x.r.stops = nil
	return true
}

func (replayAuthoring) InFlight(int64) []harness.Flight { return nil }

// StopDraft is Stop for a session drafting from a run.
func (x replayAuthoring) StopDraft(run int64) bool {
	if s := x.r.stops; s == nil || s.Run == 0 || s.Run != run {
		return false
	}
	x.r.stops = nil
	return true
}

func (x replayAuthoring) Draft(run int64, query string, _ []harness.Picked, by, _ string) (store.AuthoringSession, error) {
	recorded := x.r.session
	if recorded == nil {
		return store.AuthoringSession{}, errors.New("the recording began no session here")
	}
	if recorded.Run != run || recorded.QueryID != query {
		return store.AuthoringSession{}, fmt.Errorf("the recording drafted for run %d and query %q, not run %d and query %q",
			recorded.Run, recorded.QueryID, run, query)
	}
	x.r.session = nil
	if err := x.r.keep(recorded, by); err != nil {
		return store.AuthoringSession{}, err
	}
	if err := x.r.failedToStart(recorded); err != nil {
		return store.AuthoringSession{}, err
	}
	sessions, err := x.r.setup.Store.DraftSessions(run)
	if err != nil || len(sessions) == 0 {
		return store.AuthoringSession{}, errors.Join(err, errors.New("the drafting session kept nothing"))
	}
	return sessions[0].AuthoringSession, nil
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
	body, err := readSessionFile(dir, name)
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
	var id int64
	var err error
	if s.Run != 0 {
		id, err = st.StartDraftSession(s.Run, s.QueryID, by, s.Model)
	} else {
		id, err = st.StartAuthoringSession(s.Request, by, s.Model)
	}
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
	// An end the journal hands back may carry nothing; a replay ends the session by what it carries.
	if !e.CarriesItsKind() || e.Kind == store.EntryEnd && e.End == nil {
		return fmt.Errorf("an entry of kind %q carries nothing it can keep", e.Kind)
	}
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
	return r.landFiles(sessionLanding(s.name), s.Landing, false, at)
}

// lock writes the locks provisioning gave the pack before control seq over any it held, as provisioning does.
func (r *replayer) lock(seq int, c Control) error {
	if len(c.Locks) == 0 {
		return nil
	}
	for _, l := range c.Locks {
		if !filepath.IsLocal(l.Path) || !regular.Plain(l.Path) || !isLock(l.Path) || l.After == "" {
			return fmt.Errorf("%q names no lock file in the query pack", l.Path)
		}
	}
	bodies, err := readTree(r.setup.Dir, controlLocks(seq))
	if err != nil {
		return err
	}
	// Through the pack's root, so a scenario cannot write a lock anywhere a link in the pack points.
	pack, err := os.OpenRoot(r.setup.Pack)
	if err != nil {
		return err
	}
	defer func() { _ = pack.Close() }()
	at := c.At.From(r.setup.Anchor)
	for _, l := range c.Locks {
		body, ok := bodies[l.Path]
		if !ok || digestOf(body) != l.After {
			return fmt.Errorf("the scenario does not hold %s as provisioning left it", l.Path)
		}
		file := filepath.FromSlash(l.Path)
		if err := pack.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := pack.WriteFile(file, []byte(r.setup.rooted(string(body))), 0o644); err != nil {
			return err
		}
		if err := pack.Chtimes(file, at, at); err != nil {
			return err
		}
		delete(r.seen, l.Path)
	}
	return nil
}

// landFiles copies landing's files from the scenario's directory from, skipping ones already reproduced,
// and dates every file it leaves at, so the pack keeps the replayed timeline rather than the wall clock's.
func (r *replayer) landFiles(from string, landing []Landed, reproduced bool, at time.Time) error {
	for _, l := range landing {
		if !regular.Plain(l.Path) {
			return fmt.Errorf("%q names a path outside the query pack", l.Path)
		}
	}
	bodies, err := readTree(r.setup.Dir, from)
	if err != nil {
		return err
	}
	have, err := packFiles(r.setup.Pack, r.seen)
	if err != nil {
		return err
	}
	// Through the pack's root, so a link in the pack cannot carry a landing out of it.
	pack, err := os.OpenRoot(r.setup.Pack)
	if err != nil {
		return err
	}
	defer func() { _ = pack.Close() }()
	landing = slices.Clone(landing)
	slices.SortStableFunc(landing, func(a, b Landed) int {
		return cmp.Compare(inDatabase(a.Path), inDatabase(b.Path))
	})
	for _, l := range landing {
		path := filepath.FromSlash(l.Path)
		fileAt := at
		if l.At != nil {
			fileAt = l.At.From(r.setup.Anchor)
		}
		if reproduced && have[l.Path] == l.After {
			if l.After != "" {
				if err := pack.Chtimes(path, fileAt, fileAt); err != nil {
					return err
				}
			}
			continue
		}
		if have[l.Path] != l.Before {
			return fmt.Errorf("the instance found %s otherwise than the recording's did", l.Path)
		}
		// Dated to the millisecond, a rewrite of the same size can keep the stamp the digest was cached under.
		delete(r.seen, l.Path)
		if l.After == "" {
			if err := pack.Remove(path); err != nil {
				return err
			}
			continue
		}
		body, ok := bodies[l.Path]
		if !ok || digestOf(body) != l.After {
			return fmt.Errorf("the scenario does not hold %s as the recording left it", l.Path)
		}
		if err := pack.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := pack.WriteFile(path, []byte(r.setup.rooted(string(body))), 0o644); err != nil {
			return err
		}
		if err := pack.Chtimes(path, fileAt, fileAt); err != nil {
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

// readTree reads every file under sub, a path within the scenario at dir, by its slash path within sub,
// refusing a link on any directory of the way from dir; a landing that only removed files has no
// directory, since git keeps none that is empty.
func readTree(dir, sub string) (map[string][]byte, error) {
	out := map[string][]byte{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	sub = filepath.ToSlash(sub)
	if sub != "." {
		if err := directoryWithin(root, sub); errors.Is(err, fs.ErrNotExist) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
	}
	err = fs.WalkDir(root.FS(), sub, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := readScenarioFile(root, path)
		if err != nil {
			return err
		}
		if sub != "." {
			path = strings.TrimPrefix(path, sub+"/")
		}
		out[path] = body
		return nil
	})
	return out, err
}

// directoryWithin refuses the slash path sub unless each step of it within root is a directory, not a link.
func directoryWithin(root *os.Root, sub string) error {
	if !regular.Plain(sub) {
		return &regular.Refused{Path: sub, Why: "it is outside the scenario"}
	}
	parts := strings.Split(sub, "/")
	for i := range parts {
		info, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return &regular.Refused{Path: sub, Why: "a directory on its way is a link or a file, and a replay " +
				"never follows one out of the scenario"}
		}
	}
	return nil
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
