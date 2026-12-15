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

	"github.com/advanced-security/codeql-abom/internal/authz"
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
	locksArchive  = "locks.tar.gz"
	// lostLog names what the recording lost; a recording holding one is never exported.
	lostLog = "lost.log"
)

// Recording names where a recording was made, which an export puts placeholders in place of.
type Recording struct {
	Format       int           `json:"format"`
	Demo         string        `json:"demo"`
	Pack         string        `json:"pack"`
	Home         string        `json:"home,omitempty"`
	User         string        `json:"user,omitempty"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
	// ActionsAll is the codeql/actions-all the pack depended on when recording began.
	ActionsAll string `json:"actionsAll,omitempty"`
	// Locks are the lock files the pack held when recording began, which provisioning wrote; their
	// contents are in locks.tar.gz.
	Locks []Landed `json:"locks,omitempty"`
	// Personas are who a control could be made as, each with the role the recording decided it by.
	Personas []Persona `json:"personas,omitempty"`
	// Start is when recording began; every offset in it is from here.
	Start time.Time `json:"start"`
}

// Recorder records a Demo's controls, sessions and CodeQL answers.
type Recorder struct {
	dir       string
	pack      string
	runs      Runs
	now       func() time.Time
	recording Recording
	access    personas
	// sent is whether the server lets a control reach a handler as it was sent; nil keeps every control.
	sent func(*http.Request) bool

	// control holds one control at a time, so a session's changes to the pack are its own.
	control sync.Mutex
	// running are runs a control started, which may still be answering it; control guards it.
	running []int64

	mu        sync.Mutex
	start     time.Time
	seq       int
	before    map[string]fileStamp
	live      map[int64]*liveSession
	ended     []*liveSession
	analyses  int
	controls  *os.File
	tools     *os.File
	runActive func(int64) bool
	// runControl is the control that started the run still answering, whose answers they are.
	runControl int
	// calls counts a run's CodeQL calls under way and not yet kept, one of which a cancel waits for.
	calls int

	// lostMu guards lost, apart from mu, since a write that fails under mu reports it.
	lostMu sync.Mutex
	lost   []string
}

type liveSession struct {
	id      int64
	control int
	base    map[string]fileStamp
	ended   bool
	Session
}

// Runs is where a recorder reads a run a control started, which it waits for before the next control.
type Runs interface {
	AnalysisRun(id int64) (store.AnalysisRun, error)
}

// NewRecorder starts a recording in dir, which must not hold one, of controls made as one of roster.
func NewRecorder(dir, demo, pack string, runs Runs, roster []Persona) (*Recorder, error) {
	if len(roster) == 0 {
		return nil, errors.New("a recording keeps each control as one of the scenario's personas, and it names none")
	}
	if err := checkPersonas(roster); err != nil {
		return nil, err
	}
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
	locks, err := locksOf(pack)
	if err != nil {
		return nil, err
	}
	if len(locks) > 0 {
		if err := writeLanding(filepath.Join(dir, locksArchive), pack, locks); err != nil {
			return nil, err
		}
	}
	r := &Recorder{dir: dir, pack: pack, runs: runs, now: time.Now, live: map[int64]*liveSession{},
		access: newPersonas(roster)}
	r.access.reader = &reader
	r.start = r.now().UTC()
	home, _ := os.UserHomeDir()
	r.recording = Recording{Format: Format, Demo: demo, Pack: pack, ActionsAll: pinned,
		Home: home, User: os.Getenv("USER"), Locks: locks, Personas: roster, Start: r.start}
	body, err := json.MarshalIndent(r.recording, "", "  ")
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

// locksOf lists the lock files the pack at root holds.
func locksOf(root string) ([]Landed, error) {
	files, err := PackFiles(root)
	if err != nil {
		return nil, err
	}
	var locks []Landed
	for _, path := range sortedKeys(files) {
		if isLock(path) {
			locks = append(locks, Landed{Path: path, After: files[path]})
		}
	}
	return locks, nil
}

// Close writes down every session that ended and closes the logs, once every run has answered.
func (r *Recorder) Close() error {
	r.control.Lock()
	defer r.control.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	err := errors.Join(r.settle(ctx), r.flush(), r.writeRecording())
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(err, r.controls.Close(), r.tools.Close(), r.lostAnything())
}

func (r *Recorder) writeRecording() error {
	r.mu.Lock()
	recording := r.recording
	r.mu.Unlock()
	body, err := json.MarshalIndent(recording, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.dir, recordingFile), append(body, '\n'), 0o644)
}

// SetCapabilities records server interfaces that may reject a control before calling their tools.
func (r *Recorder) SetCapabilities(capabilities Capabilities) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recording.Capabilities == nil {
		r.recording.Capabilities = &Capabilities{}
	}
	r.recording.Capabilities.Tester = r.recording.Capabilities.Tester || capabilities.Tester
	r.recording.Capabilities.Printer = r.recording.Capabilities.Printer || capabilities.Printer
	r.recording.Capabilities.Files = r.recording.Capabilities.Files || capabilities.Files
	r.recording.Capabilities.RunInstaller = r.recording.Capabilities.RunInstaller || capabilities.RunInstaller
	r.recording.Capabilities.Authoring = r.recording.Capabilities.Authoring || capabilities.Authoring
}

// SetRunActive tracks the server's in-memory execution rather than a run row's previous terminal state.
func (r *Recorder) SetRunActive(active func(int64) bool) { r.runActive = active }

// reader is who a recording's interface reads as, since its reads name no persona: the least role that reads.
var reader = Persona{Username: "recording-reader", Name: "Recording", Role: authz.RoleViewer}.User()

// Access signs each control in as the persona it names, as a replay does, so the recording decides it by
// the same role.
func (r *Recorder) Access() serve.Access { return r.access }

func (r *Recorder) onRoster(persona string) bool {
	_, ok := r.access.users[persona]
	return ok
}

// SetSentAsControl names the server's check that a control was sent so as to reach a handler, as a replay
// sends every control.
func (r *Recorder) SetSentAsControl(sent func(*http.Request) bool) { r.sent = sent }

// closeWait is how long closing waits for a run still answering, whose later answers it would lose.
const closeWait = 5 * time.Minute

// settle waits for every run an earlier control started, since what a run's analyses answer
// belongs to that control and a replay waits for it there.
func (r *Recorder) settle(ctx context.Context) error {
	for len(r.running) > 0 {
		if r.runActive != nil {
			if !r.runActive(r.running[0]) {
				r.running = r.running[1:]
				continue
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("run %d is still answering the control that started it: %w", r.running[0], ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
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
	r.mu.Lock()
	r.runControl = 0
	r.mu.Unlock()
	return nil
}

// awaitCall waits until a run is inside a CodeQL call, or none is under way.
func (r *Recorder) awaitCall(ctx context.Context) error {
	for {
		r.mu.Lock()
		calls := r.calls
		r.mu.Unlock()
		if calls > 0 {
			return nil
		}
		under := false
		for _, id := range r.running {
			if r.runActive != nil {
				under = under || r.runActive(id)
				continue
			}
			run, err := r.runs.AnalysisRun(id)
			if err != nil {
				return err
			}
			under = under || run.State == store.RunPending || run.State == store.RunRunning
		}
		if !under {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// calling counts a run's CodeQL call as under way until it is kept.
func (r *Recorder) calling() func() {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.calls--
		r.mu.Unlock()
	}
}

// recorded is whether a request is a control a scenario keeps: anything but a read, of the API.
func recorded(req *http.Request) bool {
	return req.Method != http.MethodGet && req.Method != http.MethodHead &&
		strings.HasPrefix(req.URL.Path, "/api/")
}

// Handler writes down every control the server is asked for, one at a time, with how it answered.
func (r *Recorder) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// One refused for how it was sent decides and changes nothing, and a replay would send it as a control.
		if !recorded(req) || r.sent != nil && !r.sent(req) {
			next.ServeHTTP(w, req)
			return
		}
		if persona := req.Header.Get(PersonaHeader); !r.onRoster(persona) {
			http.Error(w, fmt.Sprintf("a recording keeps each control as one of the scenario's personas, named by "+
				"%s, and %q is not one", PersonaHeader, persona), http.StatusBadRequest)
			return
		}
		r.control.Lock()
		defer r.control.Unlock()
		p, ok := r.admit(w, req)
		if !ok {
			return
		}
		answer := &answered{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(answer, req)
		r.keepControl(req, p, answer.status)
	})
}

// admitted is a control the recording let through, and what it knew as the control arrived.
type admitted struct {
	seq    int
	at     time.Time
	body   []byte
	before map[string]fileStamp
	// stopping is the session the control would stop.
	stopping *liveSession
}

// admit lets a control through to the server, answering for it instead where the recording cannot keep it.
func (r *Recorder) admit(w http.ResponseWriter, req *http.Request) (admitted, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, serve.MaxControlBody))
	live, stopping := r.overlap(req)
	// Only once no session works, so every session that ended is kept before this control changes the pack.
	if err == nil && (live == nil || stopping) {
		err = r.flush()
	}
	if err == nil && live != nil && !stopping {
		http.Error(w, fmt.Sprintf("session %d is still working, and a replay runs a session to its end before "+
			"the next control, so the recording keeps nothing else until it ends: wait for it, or stop it", live.id),
			http.StatusConflict)
		return admitted{}, false
	}
	// A cancel is for the run under way, which waiting for would leave nothing to cancel. It cuts short a
	// call the recording keeps, so a replay stops the run where it stopped.
	if err == nil && idIn(runCancel, req.Method, req.URL.Path) != 0 {
		err = r.awaitCall(req.Context())
	} else if err == nil {
		err = r.settle(req.Context())
	}
	var before map[string]fileStamp
	if err == nil {
		before, err = snapshot(r.pack)
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "the request body is too large", http.StatusRequestEntityTooLarge)
			return admitted{}, false
		}
		http.Error(w, "the recording could not be kept, so nothing was done: "+err.Error(),
			http.StatusInternalServerError)
		return admitted{}, false
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	p := admitted{body: body, before: before}
	if stopping {
		p.stopping = live
	}
	r.mu.Lock()
	// A stop is numbered once the server stops the session: one it refuses changed nothing, and is not kept.
	if !stopping {
		r.seq++
		p.seq = r.seq
	}
	p.at = r.now().UTC()
	r.before = before
	if idIn(runStart, req.Method, req.URL.Path) != 0 {
		r.runControl = p.seq
	}
	r.mu.Unlock()
	return p, true
}

// keepControl writes down a control the server answered with status.
func (r *Recorder) keepControl(req *http.Request, p admitted, status int) {
	if p.stopping != nil {
		// Waiting for a session a refused stop left working would hold every control, the real stop among them.
		if status != http.StatusOK {
			return
		}
		// A replay runs the session to its end before the stop, so the stop leaves the pack as the session did,
		// and what the session asked for until then is its own.
		if err := r.awaitEnd(p.stopping); err != nil {
			r.fail(err)
		}
		r.mu.Lock()
		r.seq++
		p.seq = r.seq
		r.mu.Unlock()
	}
	c := Control{At: OffsetOf(r.start, p.at), Persona: req.Header.Get(PersonaHeader), Method: req.Method,
		Path: req.URL.RequestURI(), Status: status, Stopped: p.stopping != nil}
	if len(bytes.TrimSpace(p.body)) > 0 {
		c.Body = json.RawMessage(compact(p.body))
	}
	if idIn(runCancel, req.Method, req.URL.Path) != 0 && status == http.StatusOK {
		ctx, cancel := context.WithTimeout(context.Background(), closeWait)
		err := r.settle(ctx)
		cancel()
		if err != nil {
			r.fail(err)
		}
	}
	r.mu.Lock()
	for _, l := range r.live {
		if l.control == p.seq && c.Session == "" {
			c.Session = sessionName(l.id)
		}
	}
	r.mu.Unlock()
	if c.Session == "" {
		r.packAfter(&c, p)
	}
	if id := idIn(runStart, req.Method, req.URL.Path); id != 0 && status == http.StatusOK {
		r.running = append(r.running, id)
	}
	r.write(r.controls, c)
}

// packAfter keeps what a control left in the pack; what a session left before its stop is the session's.
func (r *Recorder) packAfter(c *Control, p admitted) {
	var err error
	if p.stopping == nil {
		if c.Landing, err = r.landed(p.seq, p.before); err != nil {
			r.fail(err)
		}
	}
	if c.Pack, err = PackDigest(r.pack); err != nil {
		r.fail(err)
	}
}

// overlap is the session still working as a control arrives, and whether the control stops it.
func (r *Recorder) overlap(req *http.Request) (*liveSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.live {
		if l.ended {
			continue
		}
		if l.Run != 0 {
			return l, idIn(draftStop, req.Method, req.URL.Path) == l.Run
		}
		return l, l.Request != 0 && idIn(sessionStop, req.Method, req.URL.Path) == l.Request
	}
	return nil, false
}

// awaitEnd waits for a stopped session to end.
func (r *Recorder) awaitEnd(l *liveSession) error {
	for wait := time.Now().Add(closeWait); time.Now().Before(wait); time.Sleep(20 * time.Millisecond) {
		r.mu.Lock()
		ended := l.ended
		r.mu.Unlock()
		if ended {
			return nil
		}
	}
	return fmt.Errorf("session %d did not end once it was stopped", l.id)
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

// fail says a recording lost something, which a scenario built from it would be missing, and marks the
// recording so no export accepts it.
func (r *Recorder) fail(err error) {
	fmt.Fprintf(os.Stderr, "scenario: the recording lost something: %v\n", err)
	r.lostMu.Lock()
	defer r.lostMu.Unlock()
	r.lost = append(r.lost, err.Error())
	// Kept as it happens, so a recording never closed is refused too; Close tries again.
	_ = r.markLost()
}

// markLost writes down everything the recording lost; lostMu is held.
func (r *Recorder) markLost() error {
	return os.WriteFile(filepath.Join(r.dir, lostLog), []byte(strings.Join(r.lost, "\n")+"\n"), 0o644)
}

// lostAnything is why no export will accept the recording, or nil when it lost nothing.
func (r *Recorder) lostAnything() error {
	r.lostMu.Lock()
	defer r.lostMu.Unlock()
	if len(r.lost) == 0 {
		return nil
	}
	return errors.Join(fmt.Errorf("the recording lost %d things, so no export will accept it: %s", len(r.lost),
		strings.Join(r.lost, "; ")), r.markLost())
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
	landed, err := r.changedSince(l.base)
	if err != nil {
		return err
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
func (r *Recorder) landed(seq int, before map[string]fileStamp) ([]Landed, error) {
	landed, err := r.changedSince(before)
	if err != nil {
		return nil, err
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

// snapshot is each pack file's digest and when it was written.
func snapshot(root string) (map[string]fileStamp, error) {
	stamps := map[string]fileStamp{}
	_, err := packFiles(root, stamps)
	return stamps, err
}

// changedSince lists the pack files that differ from before, in what they hold or in when they were written,
// since a test database is stale where a fixture was written after it, whatever the fixture holds.
func (r *Recorder) changedSince(before map[string]fileStamp) ([]Landed, error) {
	after, err := snapshot(r.pack)
	if err != nil {
		return nil, err
	}
	var landed []Landed
	for _, path := range sortedKeys(union(before, after)) {
		b, a := before[path], after[path]
		if b.digest == a.digest && b.modified == a.modified {
			continue
		}
		var at Offset
		if a.digest != "" {
			at = OffsetOf(r.start, time.Unix(0, a.modified))
		}
		landed = append(landed, Landed{Path: path, Before: b.digest, After: a.digest, At: offsetPointer(at)})
	}
	return landed, nil
}

func offsetPointer(offset Offset) *Offset { return &offset }

func union[V any](a, b map[string]V) map[string]V {
	out := make(map[string]V, len(a)+len(b))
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
		r.fail(fmt.Errorf("a %s was kept by %d sessions in flight", e.Kind, len(to)))
		return
	}
	to[0].Entries = append(to[0].Entries, Entry{At: OffsetOf(r.start, r.now()), AuthoringEntry: e})
}

// tool keeps one answer CodeQL gave outside a session, under the control it was asked during.
func (r *Recorder) tool(name, key string, answer any, err error, file string) {
	r.keepCall(ToolCall{Tool: name, Key: key, File: file}, answer, err, false)
}

// runTool keeps one answer CodeQL gave a run, under the control that started the run, which a cancel
// arriving while the run is under way does not take from it.
func (r *Recorder) runTool(ctx context.Context, name, key string, answer any, err error, file string) {
	canceled := err != nil && errors.Is(ctx.Err(), context.Canceled)
	r.keepCall(ToolCall{Tool: name, Key: key, File: file, Canceled: canceled}, answer, err, true)
}

func (r *Recorder) keepCall(call ToolCall, answer any, err error, run bool) {
	if err != nil {
		if merr := recordStructuredError(&call, err); merr != nil {
			r.fail(merr)
			return
		}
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
	if run && r.runControl != 0 {
		call.Control = r.runControl
	}
	r.mu.Unlock()
	r.write(r.tools, call)
}

func recordStructuredError(call *ToolCall, err error) error {
	call.Err = err.Error()
	var nothing *expand.NothingToAnalyze
	if !errors.As(err, &nothing) {
		return nil
	}
	call.ErrKind = "nothing-to-analyze"
	body, err := json.Marshal(recordedNothing{Ref: nothing.Tree.Ref, SHA: nothing.Tree.SHA, Why: nothing.Why})
	if err != nil {
		return err
	}
	call.ErrData = body
	return nil
}

type recordedNothing struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
	Why string `json:"why"`
}

// Resolver keeps what CodeQL answered a run about the queries a suite holds and what each declares.
func (r *Recorder) Resolver(inner expand.Resolver) expand.Resolver { return resolver{inner, r} }

type resolver struct {
	inner expand.Resolver
	r     *Recorder
}

func (x resolver) ResolveQueries(ctx context.Context, suite string) ([]string, error) {
	defer x.r.calling()()
	got, err := x.inner.ResolveQueries(ctx, suite)
	x.r.runTool(ctx, ToolResolveQueries, suite, got, err, "")
	return got, err
}

func (x resolver) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	defer x.r.calling()()
	got, err := x.inner.ResolveMetadata(ctx, path)
	x.r.runTool(ctx, ToolResolveMetadata, MetadataKey(path), declaredPairs(got), err, "")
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
	defer x.r.calling()()
	got, err := x.inner.Version(ctx)
	x.r.runTool(ctx, ToolVersion, "", got, err, "")
	return got, err
}

// MetadataKey is a query's path and content, since an edit changes its metadata.
func MetadataKey(path string) string {
	k := metadataKey{Path: path}
	if body, err := os.ReadFile(path); err == nil {
		k.Digest = digestOf(body)
	}
	return keyOf(k)
}

type metadataKey struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

// keyOf writes a lookup key as a JSON object, since secret scanning reads name@value as a login.
// Export and replay swap its directories as text, so & < > stay as written rather than escaped.
func keyOf(k any) string {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(k)
	return strings.TrimSuffix(body.String(), "\n")
}

// Remote keeps what each analysis of a run found, and the commit it analyzed.
func (r *Recorder) Remote(inner expand.RemoteRunner) expand.RemoteRunner { return remote{inner, r} }

type remote struct {
	inner expand.RemoteRunner
	r     *Recorder
}

// AnalysisKey is what an analysis is looked up by: the repository, and the commit it was asked for.
func AnalysisKey(t expand.RemoteTask) string {
	return keyOf(struct {
		Repository string `json:"repository"`
		Ref        string `json:"ref"`
	}{t.Owner + "/" + t.Repo, t.Ref})
}

// Analysis is what a recorded analysis answered, beside the findings it wrote.
type Analysis struct {
	Commit string `json:"commit"`
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
}

func (x remote) Run(ctx context.Context, t expand.RemoteTask, dir string) (expand.RemoteOutput, error) {
	defer x.r.calling()()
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
	x.r.runTool(ctx, ToolAnalyze, AnalysisKey(t), Analysis{Commit: out.Commit, Ref: out.Ref, Digest: out.Digest}, err, file)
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

func (r *Recorder) RunInstaller(inner func(context.Context) error) func(context.Context) error {
	if inner == nil {
		return nil
	}
	return func(ctx context.Context) error {
		defer r.calling()()
		err := inner(ctx)
		r.runTool(ctx, ToolRunInstall, "", true, err, "")
		return err
	}
}

// Printer records the trees CodeQL printed outside sessions.
func (r *Recorder) Printer(inner serve.ASTPrinter) serve.ASTPrinter { return printer{inner, r} }

type printer struct {
	serve.ASTPrinter
	r *Recorder
}

func (x printer) Version(ctx context.Context) (string, error) {
	got, err := x.ASTPrinter.Version(ctx)
	x.r.tool(ToolPrinterVersion, "", got, err, "")
	return got, err
}

func (x printer) PrintAST(ctx context.Context, database string, sources []string) (runner.PrintedTree, error) {
	got, err := x.ASTPrinter.PrintAST(ctx, database, sources)
	x.r.tool(ToolPrintAST, printASTKey(database, sources), got, err, "")
	return got, err
}

func printASTKey(database string, sources []string) string {
	body, _ := json.Marshal(struct {
		Database string
		Sources  []string
	}{database, sources})
	return string(body)
}

func (x tester) RunTests(ctx context.Context, tests []string) (runner.TestResult, error) {
	got, err := x.QueryTester.RunTests(ctx, tests)
	x.r.tool(ToolRunTests, TestsKey(tests), got, err, "")
	return got, err
}

func (x tester) InstallPack(ctx context.Context) error {
	err := x.QueryTester.InstallPack(ctx)
	x.r.tool(ToolInstallPack, "", true, err, "")
	return err
}

type tester struct {
	serve.QueryTester
	r *Recorder
}

func (x tester) Version(ctx context.Context) (string, error) {
	got, err := x.QueryTester.Version(ctx)
	x.r.tool(ToolTesterVersion, "", got, err, "")
	return got, err
}

func (x tester) ResolveMetadata(ctx context.Context, path string) (runner.Metadata, error) {
	got, err := x.QueryTester.ResolveMetadata(ctx, path)
	x.r.tool(ToolResolveMetadata, MetadataKey(path), declaredPairs(got), err, "")
	return got, err
}
