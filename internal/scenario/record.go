package scenario

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// The files a recording holds, beside its sessions and the analyses its runs wrote.
const (
	recordingFile = "recording.json"
	controlsLog   = "controls.jsonl"
	toolsLog      = "tools.jsonl"
)

// Recording names where a recording was made, which an export puts placeholders in place of.
type Recording struct {
	Format int    `json:"format"`
	Demo   string `json:"demo"`
	Pack   string `json:"pack"`
	// ActionsAll is the codeql/actions-all the pack depended on when recording began.
	ActionsAll string `json:"actionsAll,omitempty"`
	// Start is when recording began; every offset in it is from here.
	Start time.Time `json:"start"`
}

// Recorder records a Demo's controls, sessions and CodeQL answers.
type Recorder struct {
	dir  string
	pack string
	runs Runs
	now  func() time.Time

	// control holds one control at a time, so a session's changes to the pack are its own.
	control sync.Mutex
	// running are runs a control started, which may still be answering it; control guards it.
	running []int64

	mu       sync.Mutex
	start    time.Time
	seq      int
	before   map[string]string
	live     map[int64]*liveSession
	ended    []*liveSession
	analyses int
	controls *os.File
	tools    *os.File
}

type liveSession struct {
	id      int64
	control int
	base    map[string]string
	ended   bool
	Session
}

// Runs is where a recorder reads a run a control started, which it waits for before the next control.
type Runs interface {
	AnalysisRun(id int64) (store.AnalysisRun, error)
}

// NewRecorder starts a recording in dir, which must not hold one.
func NewRecorder(dir, demo, pack string, runs Runs) (*Recorder, error) {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("%s already holds a recording; record into an empty directory", dir)
	}
	for _, sub := range []string{sessionsDir, runsDir} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	pinned, err := customql.PinnedActionsAll(pack)
	if err != nil {
		return nil, err
	}
	r := &Recorder{dir: dir, pack: pack, runs: runs, now: time.Now, live: map[int64]*liveSession{}}
	r.start = r.now().UTC()
	body, err := json.MarshalIndent(Recording{Format: Format, Demo: demo, Pack: pack, ActionsAll: pinned,
		Start: r.start}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, recordingFile), append(body, '\n'), 0o644); err != nil {
		return nil, err
	}
	if r.controls, err = os.Create(filepath.Join(dir, controlsLog)); err != nil {
		return nil, err
	}
	if r.tools, err = os.Create(filepath.Join(dir, toolsLog)); err != nil {
		return nil, err
	}
	return r, nil
}

// Close writes down every session that ended and closes the logs, once every run has answered.
func (r *Recorder) Close() error {
	r.control.Lock()
	defer r.control.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	err := errors.Join(r.settle(ctx), r.flush())
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(err, r.controls.Close(), r.tools.Close())
}

// closeWait is how long closing waits for a run still answering, whose later answers it would lose.
const closeWait = 5 * time.Minute

// settle waits for every run an earlier control started, since what a run's analyses answer
// belongs to that control and a replay waits for it there.
func (r *Recorder) settle(ctx context.Context) error {
	for len(r.running) > 0 {
		run, err := r.runs.AnalysisRun(r.running[0])
		if err != nil {
			return err
		}
		if run.State != store.RunPending && run.State != store.RunRunning {
			r.running = r.running[1:]
			continue
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("run %d is still answering the control that started it: %w", r.running[0], ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// recorded is whether a request is a control a scenario keeps: anything but a read, of the API.
func recorded(req *http.Request) bool {
	return req.Method != http.MethodGet && req.Method != http.MethodHead &&
		strings.HasPrefix(req.URL.Path, "/api/")
}

// Handler writes down every control the server is asked for, one at a time, with how it answered.
func (r *Recorder) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !recorded(req) {
			next.ServeHTTP(w, req)
			return
		}
		r.control.Lock()
		defer r.control.Unlock()
		body, err := io.ReadAll(req.Body)
		if err == nil {
			err = r.settle(req.Context())
		}
		if err == nil {
			err = r.flush()
		}
		var before map[string]string
		if err == nil {
			before, err = PackFiles(r.pack)
		}
		if err != nil {
			http.Error(w, "the recording could not be kept, so nothing was done: "+err.Error(),
				http.StatusInternalServerError)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		r.mu.Lock()
		r.seq++
		seq, at := r.seq, r.now().UTC()
		r.before = before
		r.mu.Unlock()

		answer := &answered{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(answer, req)

		c := Control{At: OffsetOf(r.start, at), Persona: req.Header.Get(PersonaHeader), Method: req.Method,
			Path: req.URL.RequestURI(), Status: answer.status}
		if len(bytes.TrimSpace(body)) > 0 {
			c.Body = json.RawMessage(compact(body))
		}
		r.mu.Lock()
		for _, l := range r.live {
			if l.control == seq && c.Session == "" {
				c.Session = sessionName(l.id)
			}
		}
		r.mu.Unlock()
		if c.Session == "" {
			if c.Landing, err = r.landed(seq, before); err != nil {
				r.fail(err)
			}
			if c.Pack, err = PackDigest(r.pack); err != nil {
				r.fail(err)
			}
		}
		if m := runStart.FindStringSubmatch(req.URL.Path); m != nil && c.Method == http.MethodPost && c.Status == http.StatusOK {
			id, _ := strconv.ParseInt(m[1], 10, 64)
			r.running = append(r.running, id)
		}
		r.write(r.controls, c)
	})
}

// answered keeps the status a handler answered with.
type answered struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (a *answered) WriteHeader(code int) {
	if !a.wrote {
		a.status, a.wrote = code, true
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *answered) Write(b []byte) (int, error) {
	// As serve's recorder: net/http would sniff an undeclared body, and serve markup it merely resembles.
	if header := a.Header(); header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	a.wrote = true
	return a.ResponseWriter.Write(b)
}

// Flush passes a flush through, which the server's streamed answers need.
func (a *answered) Flush() {
	if f, ok := a.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func compact(body []byte) []byte {
	var out bytes.Buffer
	if json.Compact(&out, body) != nil {
		quoted, _ := json.Marshal(string(body))
		return quoted
	}
	return out.Bytes()
}

func sessionName(id int64) string { return fmt.Sprintf("%03d", id) }

// write appends v to a log, as one line.
func (r *Recorder) write(f *os.File, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		r.fail(err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := f.Write(append(body, '\n')); err != nil {
		r.fail(err)
	}
}

// fail says a recording lost something, which a scenario built from it would be missing.
func (r *Recorder) fail(err error) {
	fmt.Fprintf(os.Stderr, "scenario: the recording lost something: %v\n", err)
}

// flush writes ended sessions; their last events arrive late, so it runs on the next control or close.
func (r *Recorder) flush() error {
	r.mu.Lock()
	ended := r.ended
	r.ended = nil
	r.mu.Unlock()
	for _, l := range ended {
		if err := r.writeSession(l); err != nil {
			return err
		}
		r.mu.Lock()
		delete(r.live, l.id)
		r.mu.Unlock()
	}
	return nil
}

func (r *Recorder) writeSession(l *liveSession) error {
	after, err := PackFiles(r.pack)
	if err != nil {
		return err
	}
	var landed []Landed
	for _, path := range sortedKeys(union(l.base, after)) {
		if l.base[path] != after[path] {
			landed = append(landed, Landed{Path: path, Before: l.base[path], After: after[path]})
		}
	}
	l.Landing = landed
	if err := writeLanding(filepath.Join(r.dir, sessionsDir, sessionName(l.id)+".tar.gz"), r.pack, landed); err != nil {
		return err
	}
	digest, err := PackDigest(r.pack)
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(struct {
		Session
		Control int    `json:"control"`
		Pack    string `json:"pack"`
	}{l.Session, l.control, digest}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.dir, sessionsDir, sessionName(l.id)+".json"), append(body, '\n'), 0o644)
}

// landed returns the pack files control seq changed outside a session.
func (r *Recorder) landed(seq int, before map[string]string) ([]Landed, error) {
	after, err := PackFiles(r.pack)
	if err != nil {
		return nil, err
	}
	var landed []Landed
	for _, path := range sortedKeys(union(before, after)) {
		if before[path] != after[path] {
			landed = append(landed, Landed{Path: path, Before: before[path], After: after[path]})
		}
	}
	if len(landed) == 0 {
		return nil, nil
	}
	r.mu.Lock()
	working := len(r.live)
	r.mu.Unlock()
	if working > 0 {
		return nil, fmt.Errorf("control %d changed the pack while a session worked in it", seq)
	}
	if err := os.MkdirAll(filepath.Join(r.dir, controlsDir), 0o755); err != nil {
		return nil, err
	}
	return landed, writeLanding(filepath.Join(r.dir, recordedLanding(seq)), r.pack, landed)
}

func union(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// writeLanding archives what each landed file holds now, by its path in the pack.
func writeLanding(path, pack string, landed []Landed) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	for _, l := range landed {
		if l.After == "" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(pack, filepath.FromSlash(l.Path)))
		if err != nil {
			return errors.Join(err, f.Close())
		}
		if err := tw.WriteHeader(&tar.Header{Name: l.Path, Mode: 0o644, Size: int64(len(body)),
			ModTime: time.Unix(0, 0)}); err != nil {
			return errors.Join(err, f.Close())
		}
		if _, err := tw.Write(body); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return errors.Join(tw.Close(), zw.Close(), f.Close())
}

// Records keeps what every session keeps, as it keeps it, beside the store it keeps it in.
func (r *Recorder) Records(inner harness.Records) harness.Records {
	return &records{Records: inner, r: r}
}

type records struct {
	harness.Records
	r *Recorder
}

func (x *records) StartAuthoringSession(request int64, by, model string) (int64, error) {
	id, err := x.Records.StartAuthoringSession(request, by, model)
	if err == nil {
		x.r.begin(id, Session{Request: request, StartedBy: by, Model: model})
	}
	return id, err
}

func (x *records) StartDraftSession(run int64, queryID, by, model string) (int64, error) {
	id, err := x.Records.StartDraftSession(run, queryID, by, model)
	if err == nil {
		x.r.begin(id, Session{Run: run, QueryID: queryID, StartedBy: by, Model: model})
	}
	return id, err
}

func (x *records) RecordAuthoringEvent(e store.AuthoringEvent) (int64, error) {
	id, err := x.Records.RecordAuthoringEvent(e)
	if err == nil {
		x.r.keep(e.SessionID, store.AuthoringEntry{Kind: store.EntryEvent, Event: &e})
	}
	return id, err
}

func (x *records) RecordAuthoringAST(a store.AuthoringAST) (int64, error) {
	id, err := x.Records.RecordAuthoringAST(a)
	if err == nil {
		x.r.keep(a.SessionID, store.AuthoringEntry{Kind: store.EntryTree, Tree: &a})
	}
	return id, err
}

func (x *records) AddAuthoringSpend(session int64, spent store.AuthoringSpend) error {
	err := x.Records.AddAuthoringSpend(session, spent)
	if err == nil {
		x.r.keep(session, store.AuthoringEntry{Kind: store.EntrySpend, Spend: &spent})
	}
	return err
}

func (x *records) SetAuthoringSessionModel(session int64, model string) error {
	err := x.Records.SetAuthoringSessionModel(session, model)
	if err == nil {
		x.r.keep(session, store.AuthoringEntry{Kind: store.EntryModel, Model: model})
	}
	return err
}

func (x *records) DecideTarget(request int64, queryID, rationale string) error {
	err := x.Records.DecideTarget(request, queryID, rationale)
	if err == nil {
		x.r.keepFor(func(l *liveSession) bool { return l.Request == request }, store.AuthoringEntry{
			Kind: store.EntryTarget, Target: &store.TargetDecision{QueryID: queryID, Rationale: rationale}})
	}
	return err
}

func (x *records) RecordQueryTest(t store.QueryTest) error {
	err := x.Records.RecordQueryTest(t)
	if err == nil {
		x.r.keepFor(func(*liveSession) bool { return true }, store.AuthoringEntry{Kind: store.EntryTest, Test: &t})
	}
	return err
}

func (x *records) RecordRequestDraft(d store.RequestDraft) (int64, error) {
	id, err := x.Records.RecordRequestDraft(d)
	if err == nil {
		x.r.keep(d.SessionID, store.AuthoringEntry{Kind: store.EntryDraft, Draft: &d})
	}
	return id, err
}

func (x *records) EndAuthoringSession(session int64, state, detail string) error {
	err := x.Records.EndAuthoringSession(session, state, detail)
	if err == nil {
		x.r.keep(session, store.AuthoringEntry{Kind: store.EntryEnd,
			End: &store.SessionEnd{State: state, Detail: detail}})
		x.r.mu.Lock()
		if l := x.r.live[session]; l != nil && !l.ended {
			l.ended = true
			x.r.ended = append(x.r.ended, l)
		}
		x.r.mu.Unlock()
	}
	return err
}

// begin starts keeping a session, from the pack as it was before the control that began it.
func (r *Recorder) begin(id int64, s Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.Start = OffsetOf(r.start, r.now())
	r.live[id] = &liveSession{id: id, control: r.seq, base: r.before, Session: s}
}

func (r *Recorder) keep(session int64, e store.AuthoringEntry) {
	r.keepFor(func(l *liveSession) bool { return l.id == session }, e)
}

// keepFor files an entry under its one in-flight session, or drops it with a warning.
func (r *Recorder) keepFor(belongs func(*liveSession) bool, e store.AuthoringEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var to []*liveSession
	for _, l := range r.live {
		if belongs(l) && (!l.ended || e.Kind == store.EntryEvent) {
			to = append(to, l)
		}
	}
	if len(to) != 1 {
		fmt.Fprintf(os.Stderr, "scenario: a %s was kept by %d sessions in flight, so the recording lost it\n",
			e.Kind, len(to))
		return
	}
	to[0].Entries = append(to[0].Entries, Entry{At: OffsetOf(r.start, r.now()), AuthoringEntry: e})
}

// tool keeps one answer CodeQL gave outside a session.
func (r *Recorder) tool(name, key string, answer any, err error, file string) {
	call := ToolCall{Tool: name, Key: key, File: file}
	if err != nil {
		call.Err = err.Error()
	} else if answer != nil {
		body, merr := json.Marshal(answer)
		if merr != nil {
			r.fail(merr)
			return
		}
		call.Answer = body
	}
	r.mu.Lock()
	call.Control, call.At = r.seq, OffsetOf(r.start, r.now())
	r.mu.Unlock()
	r.write(r.tools, call)
}

// Resolver keeps what CodeQL answered a run about the queries a suite holds and what each declares.
func (r *Recorder) Resolver(inner expand.Resolver) expand.Resolver { return resolver{inner, r} }

type resolver struct {
	inner expand.Resolver
	r     *Recorder
}

func (x resolver) ResolveQueries(ctx context.Context, suite string) ([]string, error) {
	got, err := x.inner.ResolveQueries(ctx, suite)
	x.r.tool(ToolResolveQueries, suite, got, err, "")
	return got, err
}

func (x resolver) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	got, err := x.inner.ResolveMetadata(ctx, path)
	x.r.tool(ToolResolveMetadata, MetadataKey(path), declaredPairs(got), err, "")
	return got, err
}

// declaredPairs returns every metadata pair a query declares, as runner.Metadata reads it.
func declaredPairs(md runner.Metadata) map[string]string {
	pairs := maps.Clone(md.Pairs)
	if pairs == nil {
		pairs = map[string]string{}
	}
	for name, value := range map[string]string{"id": md.ID, "name": md.Name, "kind": md.Kind, "tags": md.Tags} {
		if _, ok := pairs[name]; !ok && value != "" {
			pairs[name] = value
		}
	}
	return pairs
}

func (x resolver) Version(ctx context.Context) (string, error) {
	got, err := x.inner.Version(ctx)
	x.r.tool(ToolVersion, "", got, err, "")
	return got, err
}

// MetadataKey is a query's path and content, since an edit changes its metadata.
func MetadataKey(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return path + "@"
	}
	return path + "@" + digestOf(body)
}

// Remote keeps what each analysis of a run found, and the commit it analyzed.
func (r *Recorder) Remote(inner expand.RemoteRunner) expand.RemoteRunner { return remote{inner, r} }

type remote struct {
	inner expand.RemoteRunner
	r     *Recorder
}

// AnalysisKey is what an analysis is looked up by: the repository, and the commit it was asked for.
func AnalysisKey(t expand.RemoteTask) string { return t.Owner + "/" + t.Repo + "@" + t.Ref }

// Analysis is what a recorded analysis answered, beside the findings it wrote.
type Analysis struct {
	Commit string `json:"commit"`
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
}

func (x remote) Run(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	out, err := x.inner.Run(ctx, t, dir)
	file := ""
	if err == nil && out.SarifPath != "" {
		x.r.mu.Lock()
		x.r.analyses++
		file = filepath.ToSlash(filepath.Join(runsDir, strconv.Itoa(x.r.analyses)+".sarif"))
		x.r.mu.Unlock()
		if cerr := copyFile(out.SarifPath, filepath.Join(x.r.dir, file)); cerr != nil {
			x.r.fail(cerr)
		}
	}
	x.r.tool(ToolAnalyze, AnalysisKey(t), Analysis{Commit: out.Commit, Ref: out.Ref, Digest: out.Digest}, err, file)
	return out, err
}

func copyFile(from, to string) error {
	body, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, body, 0o644)
}

// Files keeps what the simulated GitHub answered about the commits and files an example names.
func (r *Recorder) Files(inner serve.ExampleFiles) serve.ExampleFiles { return files{inner, r} }

type files struct {
	inner serve.ExampleFiles
	r     *Recorder
}

func (x files) ResolveRefs(ctx context.Context, qs []catalog.RefQuestion) (catalog.RefBatch, error) {
	got, err := x.inner.ResolveRefs(ctx, qs)
	x.r.tool(ToolResolveRefs, RefsKey(qs), got, err, "")
	return got, err
}

func (x files) CommitFiles(ctx context.Context, repository, commit string, paths []string) (catalog.FileBatch, error) {
	got, err := x.inner.CommitFiles(ctx, repository, commit, paths)
	x.r.tool(ToolCommitFiles, FilesKey(repository, commit, paths), got, err, "")
	return got, err
}

// Tester records CodeQL's metadata and test answers outside sessions.
func (r *Recorder) Tester(inner serve.QueryTester) serve.QueryTester { return tester{inner, r} }

func (x tester) RunTests(ctx context.Context, tests []string) (runner.TestResult, error) {
	got, err := x.QueryTester.RunTests(ctx, tests)
	x.r.tool(ToolRunTests, TestsKey(tests), got, err, "")
	return got, err
}

type tester struct {
	serve.QueryTester
	r *Recorder
}

func (x tester) Version(ctx context.Context) (string, error) {
	got, err := x.QueryTester.Version(ctx)
	x.r.tool(ToolVersion, "", got, err, "")
	return got, err
}

func (x tester) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	got, err := x.QueryTester.ResolveMetadata(ctx, path)
	x.r.tool(ToolResolveMetadata, MetadataKey(path), declaredPairs(got), err, "")
	return got, err
}
