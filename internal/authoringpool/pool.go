// Package authoringpool runs authoring sessions in a cluster, each as a Job of the authoring pool.
// At most a few work at once; the rest wait in the order they were asked for, and each is checked
// again as it begins. The coordinator keeps what a session's worker reports and lands what it
// changed, under the gate's own rules; the worker only runs it.
package authoringpool

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Workers run one session each, in the authoring pool: execution.Runner.RunSession in production.
type Workers interface {
	RunSession(ctx context.Context, root string, t execution.SessionTask, in execution.SessionInputs,
		secrets map[string]string, calls execution.SessionCalls) error
}

// Egress is where sessions reach Copilot from: agentnet.Listeners, the authoring pool's listeners of
// the egress proxy, in production.
type Egress interface {
	// Refusal is why no session can reach Copilot now, nil where one can. Sessions waiting wait on while
	// it may clear, and end with it only where it is Lasting.
	Refusal() error
	// Pin chooses the listener a session's pod reaches out through, and what its agent trusts there. Gone
	// closes if that listener goes away, and release lets it go once the session has ended.
	Pin(ctx context.Context) (pin execution.Egress, gone <-chan struct{}, release func(), err error)
}

// Lasting is a refusal that lasts while this server runs, as where no listener is named or none can be
// watched: a session waiting on it would wait for ever, so it ends with it instead.
type Lasting struct{ Err error }

func (l Lasting) Error() string { return l.Err.Error() }

func (l Lasting) Unwrap() error { return l.Err }

// The routes a press of Start on a request, and of Draft on a run, is decided on: a waiting session
// begins only on a decision that allowed a session on its own request or run.
const (
	startRoute = "POST /api/query-requests/{id}/sessions"
	draftRoute = "POST /api/runs/{id}/drafts"
)

// Pool runs the sessions people start in a cluster.
type Pool struct {
	Store   store.Backend
	Workers Workers
	// Workspace is the coordinator's pack, which a session's worker unpacks at the same path and
	// what it changed lands in.
	Workspace string
	Model     string
	Limit     time.Duration
	Credits   float64
	// Concurrency is how many sessions work at once; fewer than one is one.
	Concurrency int
	// Mint mints the token one session's agent works with, and says when it expires.
	Mint func(ctx context.Context) (string, time.Time, error)
	// Revoke ends a session's token once its worker is done; nil leaves it to expire.
	Revoke func(ctx context.Context, token string) error
	Now    func() time.Time
	// Egress is where sessions reach Copilot from. While it refuses, Start and Draft answer why before
	// anything is asked for, and a session left waiting waits on, or ends with a Lasting refusal before
	// a token is minted; each session is pinned to one of its listeners as it begins. Nil pins nothing.
	Egress Egress
	// Retry is how often the sessions waiting are looked at again while a refusal holds them that may
	// clear; zero is every five seconds.
	Retry time.Duration

	mu      sync.Mutex
	running map[int64]*work
	// looking is whether the sessions waiting are to be looked at again.
	looking bool
	// scheduling lets one pass at a time begin sessions, reading and writing the store outside mu.
	scheduling sync.Mutex
	// landing lands one session at a time, each checked against the pack as the last left it.
	landing sync.Mutex
}

// work is one session the pool began: on a request, or drafting from a run.
type work struct {
	session, request, run int64
	by, decision          string
	cancel                context.CancelFunc
	// stop closes when somebody stops the session, which its worker then reports.
	stop    chan struct{}
	stopped bool
	// inflight are the calls the worker last reported under way, and end how it reported the session
	// ended, nil until it did.
	inflight []harness.Flight
	end      *store.SessionEnd
	// lost says the listener the session was pinned to went away while it worked.
	lost bool
}

func (p *Pool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Refusal is why no session can work here now, nil where one can.
func (p *Pool) Refusal() error {
	if p.Egress == nil {
		return nil
	}
	return p.Egress.Refusal()
}

// Start asks for a session on a request, kept with the digest of the signed decision that asked for
// it. It begins now if fewer than the limit are working, and otherwise waits its turn.
func (p *Pool) Start(request int64, by, decision string) (store.AuthoringSession, error) {
	if err := p.Refusal(); err != nil {
		return store.AuthoringSession{}, err
	}
	return p.queue(func() (int64, error) { return p.Store.QueueAuthoringSession(request, by, p.Model, decision) },
		func() ([]store.AuthoringSession, error) { return p.Store.AuthoringSessions(request) })
}

// Draft asks for a session drafting a request about queryID from the results picked out of run, kept
// with the picks and the digest of the signed decision that asked for it. It waits its turn with the
// sessions on requests.
func (p *Pool) Draft(run int64, queryID string, picked []harness.Picked, by, decision string) (store.AuthoringSession, error) {
	if err := p.Refusal(); err != nil {
		return store.AuthoringSession{}, err
	}
	picks := make([]store.DraftPick, 0, len(picked))
	for _, pick := range picked {
		picks = append(picks, store.DraftPick(pick))
	}
	return p.queue(func() (int64, error) {
		return p.Store.QueueDraftSession(run, queryID, by, p.Model, decision, picks)
	}, func() ([]store.AuthoringSession, error) { return p.drafts(run) })
}

// queue asks for a session, begins it if there is room, and reads it back as it stands.
func (p *Pool) queue(ask func() (int64, error), read func() ([]store.AuthoringSession, error)) (store.AuthoringSession, error) {
	id, err := ask()
	if err != nil {
		return store.AuthoringSession{}, err
	}
	p.schedule()
	sessions, err := read()
	if err != nil {
		return store.AuthoringSession{}, err
	}
	for _, a := range sessions {
		if a.RowID == id {
			return a, nil
		}
	}
	return store.AuthoringSession{}, fmt.Errorf("session %d is not on record", id)
}

// drafts are the sessions drafting from run.
func (p *Pool) drafts(run int64) ([]store.AuthoringSession, error) {
	drafts, err := p.Store.DraftSessions(run)
	sessions := make([]store.AuthoringSession, 0, len(drafts))
	for _, d := range drafts {
		sessions = append(sessions, d.AuthoringSession)
	}
	return sessions, err
}

// Resume takes up the sessions that were waiting when the coordinator last stopped.
func (p *Pool) Resume() { p.schedule() }

// schedule begins waiting sessions, the longest waiting first, while fewer than the limit work.
func (p *Pool) schedule() {
	p.scheduling.Lock()
	defer p.scheduling.Unlock()
	for p.room() {
		w, more := p.next()
		if w == nil {
			if !more {
				return
			}
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		p.mu.Lock()
		p.running[w.session] = w
		p.mu.Unlock()
		go p.work(ctx, w)
	}
}

// room reports whether fewer than the limit work.
func (p *Pool) room() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running = map[int64]*work{}
	}
	return len(p.running) < max(1, p.Concurrency)
}

// next begins the session waiting longest, or ends it unstarted, saying why it may not begin. While a
// refusal that may clear holds every session back, each waits on, looked at again a little later. It
// answers the session begun, if one was, and whether another may be waiting.
func (p *Pool) next() (*work, bool) {
	waiting, err := p.Store.QueuedAuthoringSessions()
	if err != nil {
		slog.Error("authoring: reading the sessions waiting", "error", err)
		return nil, false
	}
	if len(waiting) == 0 {
		return nil, false
	}
	q := waiting[0]
	var decision, state, why string
	var lasting Lasting
	switch refused := p.Refusal(); {
	case refused == nil:
		decision, state, why = p.recheck(q)
	case errors.As(refused, &lasting):
		state, why = store.SessionFailed, refused.Error()
	default:
		p.later()
		return nil, false
	}
	if why != "" {
		if err := p.Store.EndAuthoringSession(q.RowID, state, why); err != nil {
			slog.Error("authoring: ending a session that may not begin", "session", q.RowID, "error", err)
			return nil, false
		}
		return nil, true
	}
	if err := p.Store.BeginQueuedSession(q.RowID); err != nil {
		slog.Error("authoring: beginning a session", "session", q.RowID, "error", err)
		return nil, false
	}
	return &work{session: q.RowID, request: q.RequestID, run: q.RunID, by: q.StartedBy, decision: decision,
		stop: make(chan struct{})}, true
}

// later looks at the sessions waiting again in a little while, once however often it is asked.
func (p *Pool) later() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.looking {
		return
	}
	p.looking = true
	time.AfterFunc(cmp.Or(p.Retry, 5*time.Second), func() {
		p.mu.Lock()
		p.looking = false
		p.mu.Unlock()
		p.schedule()
	})
}

// recheck reads a waiting session's request or run, and its decision, as it is about to begin,
// answering the decision's digest, or how the session ends instead and why.
func (p *Pool) recheck(q store.QueuedSession) (decision, state, why string) {
	if q.RunID != 0 {
		if _, err := p.Store.AnalysisRun(q.RunID); err != nil {
			return "", store.SessionFailed, fmt.Sprintf("run %d is no longer on record", q.RunID)
		}
		return p.decided(q.RowID, draftRoute, q.RunID, "run")
	}
	r, err := p.request(q.RequestID)
	switch {
	case err != nil:
		return "", store.SessionFailed, err.Error()
	case r.Status == store.RequestDone || r.Status == store.RequestDeclined:
		return "", store.SessionStopped, fmt.Sprintf("request %d is %s, so the session waiting on it did not begin",
			r.RowID, r.Status)
	}
	return p.decided(q.RowID, startRoute, q.RequestID, "request")
}

// request is a request as it stands now.
func (p *Pool) request(id int64) (store.QueryRequest, error) {
	requests, err := p.Store.QueryRequests()
	if err != nil {
		return store.QueryRequest{}, fmt.Errorf("reading request %d: %w", id, err)
	}
	for _, r := range requests {
		if r.RowID == id {
			return r, nil
		}
	}
	return store.QueryRequest{}, fmt.Errorf("request %d is no longer on record", id)
}

// decided verifies the signed decision that asked for a waiting session as one allowing it on route
// for the request or run id, what names, answering its digest, or how the session ends instead and why.
func (p *Pool) decided(session int64, route string, id int64, what string) (decision, state, why string) {
	decision, err := p.Store.SessionDecision(session)
	if err != nil {
		return "", store.SessionFailed, err.Error()
	}
	d, err := p.Store.VerifiedDecision(decision)
	if err != nil {
		return "", store.SessionFailed, "the decision that asked for it does not verify: " + err.Error()
	}
	if err := d.Allows(authz.OpAuthoring, func(d authz.Decision) error {
		if !d.OnRoute(route, strconv.FormatInt(id, 10)) {
			return errors.New("it allowed a session on another " + what)
		}
		return nil
	}); err != nil {
		return "", store.SessionFailed, "the decision that asked for it does not allow this session: " + err.Error()
	}
	return decision, "", ""
}

// work runs one begun session to its end, and begins the next waiting.
func (p *Pool) work(ctx context.Context, w *work) {
	state, detail := p.run(ctx, w)
	p.mu.Lock()
	delete(p.running, w.session)
	p.mu.Unlock()
	w.cancel()
	if err := p.Store.EndAuthoringSession(w.session, state, detail); err != nil {
		slog.Error("authoring: ending a session", "session", w.session, "error", err)
	}
	p.schedule()
}

// run grants a session's worker what it reads and the token its agent works with, and keeps what it
// reports and lands what it changed, answering how the session ends.
func (p *Pool) run(ctx context.Context, w *work) (string, string) {
	failed := func(format string, a ...any) (string, string) {
		return store.SessionFailed, audit.Text(fmt.Sprintf(format, a...))
	}
	snap, err := p.Store.AuthoringSnapshot(w.session)
	if err != nil {
		return failed("reading what the session reads: %v", err)
	}
	snapshot, err := json.Marshal(snap)
	if err != nil {
		return failed("writing what the session reads: %v", err)
	}
	in := execution.SessionInputs{Snapshot: snapshot}
	if w.run != 0 {
		var state, why string
		if in.Databases, state, why = draftDatabases(snap); why != "" {
			return state, audit.Text(why)
		}
	}
	unpin, err := p.pin(ctx, w, &in)
	if err != nil {
		return failed("%v", err)
	}
	defer unpin()
	token, expires, err := p.Mint(ctx)
	if err != nil {
		return failed("minting the session's Copilot token: %v", err)
	}
	defer p.revoke(ctx, w.session, token)
	limit := p.Limit
	if until := expires.Sub(p.now()) - harness.TokenMargin; until < limit {
		limit = until
	}
	if limit < time.Second {
		return failed("the Copilot token minted for the session ends before the session could work")
	}
	connection := make([]byte, 24)
	if _, err := rand.Read(connection); err != nil {
		return failed("making the token the session's agent admits its worker with: %v", err)
	}
	task := execution.SessionTask{Session: w.session, Request: w.request, Run: w.run, By: w.by, Model: p.Model,
		Workspace: p.Workspace, LimitSeconds: int64(limit / time.Second), Credits: p.Credits, Decision: w.decision}
	secrets := map[string]string{execution.CopilotTokenSecret: token,
		execution.AgentConnectionSecret: hex.EncodeToString(connection)}
	err = p.Workers.RunSession(ctx, p.Workspace, task, in, secrets, execution.SessionCalls{
		Began: func(attempt, grant string) error { return p.Store.SetSessionAttempt(w.session, attempt, grant) },
		Keep:  func(r execution.Reported) error { return p.keep(w, r) },
		Land:  func(l execution.SessionLanding) error { return p.land(w, l) },
		Stop:  w.stop,
	})
	unpin()
	p.mu.Lock()
	stopped, end, lost := w.stopped, w.end, w.lost
	p.mu.Unlock()
	switch {
	case err != nil && lost:
		return failed("its egress listener went away, and with it the authorities its agent trusted, so it could " +
			"no longer reach Copilot")
	case err != nil && stopped:
		return store.SessionStopped, audit.Text("stopped while it worked, and what it changed was not landed: " +
			err.Error())
	case err != nil:
		return failed("%v", err)
	case end == nil:
		return failed("its worker reported no end")
	}
	return end.State, end.Detail
}

// pin pins w to a listener of the egress proxy, into in, and watches that listener while the session
// works: one that goes away ends the session, which can no longer reach Copilot. It answers what stops
// watching and lets the listener go, as many times as it is called.
func (p *Pool) pin(ctx context.Context, w *work, in *execution.SessionInputs) (func(), error) {
	if p.Egress == nil {
		return func() {}, nil
	}
	pinned, gone, release, err := p.Egress.Pin(ctx)
	if err != nil {
		return nil, err
	}
	in.Egress = pinned
	watching, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-gone:
			p.mu.Lock()
			w.lost = true
			p.mu.Unlock()
			w.cancel()
		case <-watching:
		}
	}()
	return sync.OnceFunc(func() {
		close(watching)
		<-watched
		release()
	}), nil
}

// keep keeps one report of a session as its worker made it: what the session did, the calls it had
// under way, and how it ended once it says.
func (p *Pool) keep(w *work, r execution.Reported) error {
	end, inflight, err := keepReport(p.Store, w.session, r)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.inflight = inflight
	if end != nil {
		w.end = end
	}
	return nil
}

// keepReport replays one verified report of a worker's session into the store, answering how it says
// the session ended, if it does, and the calls it had under way.
func keepReport(st store.Backend, session int64, r execution.Reported) (*store.SessionEnd, []harness.Flight, error) {
	var body harness.Reported
	if err := json.Unmarshal(r.Body, &body); err != nil {
		return nil, nil, fmt.Errorf("reading report %d: %w", r.Seq, err)
	}
	end, err := st.IngestAuthoringReport(session, store.AuthoringReport{Seq: r.Seq, Digest: r.Digest, Prev: r.Prev,
		Entries: body.Entries})
	return end, body.InFlight, err
}

// draftDatabases are what a draft reads of each picked repository's database, as the run kept it: a
// run that no longer keeps one ends the draft stopped, and one that cannot be handed over fails it.
func draftDatabases(snap store.AuthoringSnapshot) (map[string][]byte, string, string) {
	if snap.Run == nil || len(snap.Picks) == 0 {
		return nil, store.SessionFailed, "the session names no run and picks to draft from"
	}
	kept := map[string]string{}
	for _, m := range snap.Run.Members {
		kept[m.Repository] = m.DatabasePath
	}
	where := map[string]string{}
	for _, pick := range snap.Picks {
		db := kept[pick.Repository]
		if db == "" {
			return nil, store.SessionFailed, fmt.Sprintf("run %d holds no %s", snap.Run.RowID, pick.Repository)
		}
		where[pick.Repository] = db
	}
	databases, err := execution.DraftDatabases(where)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, store.SessionStopped, fmt.Sprintf("a database run %d kept is gone, so there is nothing to draft "+
			"from: %v", snap.Run.RowID, err)
	case err != nil:
		return nil, store.SessionFailed, err.Error()
	}
	return databases, "", ""
}

// land lands what a session changed, every change checked again against the gate's rules and the pack
// as the last landing left it, and what its tests left beside the test it is bound to; nothing is
// written unless all of it may be. A draft changes nothing: what it drafted came in its reports.
func (p *Pool) land(w *work, l execution.SessionLanding) error {
	if w.run != 0 {
		if n := len(l.Manifest.Changed); n > 0 {
			return fmt.Errorf("a draft changes no file, and its worker says this one changed %d", n)
		}
		return nil
	}
	r, err := p.request(w.request)
	if err != nil {
		return err
	}
	changes := make([]harness.Change, 0, len(l.Manifest.Changed))
	for _, c := range l.Manifest.Changed {
		changes = append(changes, harness.Change{Path: c.Path, Before: c.Before, After: c.After, Body: l.Files[c.Path]})
	}
	p.landing.Lock()
	defer p.landing.Unlock()
	tests, err := harness.Land(p.Workspace, r.QueryID, changes, func(tests string) error {
		return execution.CheckBeside(tests, l.Actuals, l.Databases)
	})
	if err != nil {
		return fmt.Errorf("landing what the session changed: %w", err)
	}
	if tests == "" {
		return nil
	}
	if err := execution.LandBeside(p.Workspace, tests, l.Actuals, l.Databases); err != nil {
		return fmt.Errorf("landing what the session's tests left: %w", err)
	}
	return nil
}

// revoke ends a session's token, however the session ended: whatever held it is gone.
func (p *Pool) revoke(ctx context.Context, session int64, token string) {
	if p.Revoke == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := p.Revoke(ctx, token); err != nil {
		slog.Warn("authoring: revoking a session's Copilot token; it ends when it expires", "session", session,
			"error", err)
	}
}

// Stop ends the session on a request: one waiting ends unstarted, and one working is asked to stop,
// which its worker reports, landing what it changed, as a session stopped in the single binary keeps
// what it wrote. It reports whether there was one.
func (p *Pool) Stop(request int64) bool {
	if p.stopWorking(func(w *work) bool { return w.request == request }) {
		return true
	}
	sessions, err := p.Store.AuthoringSessions(request)
	return err == nil && p.stopWaiting(sessions)
}

// StopDraft ends the session drafting from a run as Stop ends one on a request.
func (p *Pool) StopDraft(run int64) bool {
	if p.stopWorking(func(w *work) bool { return w.run == run }) {
		return true
	}
	sessions, err := p.drafts(run)
	return err == nil && p.stopWaiting(sessions)
}

// stopWorking asks the working session that is, if one is, to stop, and reports whether there was one.
func (p *Pool) stopWorking(is func(*work) bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.running {
		if is(w) {
			if !w.stopped {
				w.stopped = true
				close(w.stop)
			}
			return true
		}
	}
	return false
}

// stopWaiting ends the first of sessions that is waiting, unstarted, and reports whether there was one.
func (p *Pool) stopWaiting(sessions []store.AuthoringSession) bool {
	for _, a := range sessions {
		if a.State == store.SessionQueued {
			return p.Store.EndAuthoringSession(a.RowID, store.SessionStopped, "stopped while it waited, so it never began") == nil
		}
	}
	return false
}

// InFlight is the calls a request's session had under way when its worker last reported.
func (p *Pool) InFlight(request int64) []harness.Flight {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.running {
		if w.request == request {
			return slices.Clone(w.inflight)
		}
	}
	return nil
}

// Reader reads what a worker reported for an attempt after a given report: execution.Runner.Reports.
type Reader interface {
	Reports(ctx context.Context, attempt, grant string, after int64, head string,
		keep func(execution.Reported) error) error
}

// Recover keeps what workers reported for the sessions a coordinator was running when it stopped,
// before a restart marks them interrupted. It answers how many reports it kept; a session whose
// reports cannot be read or verified keeps those before.
func Recover(ctx context.Context, st store.Backend, r Reader) (int, error) {
	sessions, err := st.RunningRemoteSessions()
	if err != nil {
		return 0, err
	}
	kept := 0
	var errs []error
	for _, s := range sessions {
		err := r.Reports(ctx, s.Attempt, s.Grant, s.JournalSeq, s.JournalHead, func(rep execution.Reported) error {
			if _, _, err := keepReport(st, s.Session, rep); err != nil {
				return err
			}
			kept++
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("session %d: %w", s.Session, err))
		}
	}
	return kept, errors.Join(errs...)
}
