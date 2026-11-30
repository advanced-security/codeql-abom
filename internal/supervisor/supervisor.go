package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/graph"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Supervisor runs discovery continuously instead of once per invocation, so it has to survive its
// own failures, hand abandoned work back, and keep saying what it is doing.
type Supervisor struct {
	Store     store.Backend
	Queue     store.Frontier
	Expander  *expand.Expander
	Rechecker *expand.Rechecker
	Builder   *graph.Builder
	Options   expand.Options

	// Interval is the longest a cycle will wait before looking again.
	Interval time.Duration
	// Lease bounds how long a claim may sit before another cycle may take it.
	Lease        time.Duration
	RecheckTTL   time.Duration
	RecheckLimit int
	Aggregates   AggregatePolicy

	// Preflight reports why discovery cannot run, or nil, so a missing tool is answered with its remedy.
	Preflight func() *Problem
	// Sweeper queues what the analyzed corpus reaches but the queue lacks, on a drained queue; nil disables it.
	Sweeper func() (int, error)
	// Reclassifier is the only pass allowed to lower a queued classification, which Enqueue may only
	// strengthen; nil disables it.
	Reclassifier func() (int, error)
	// Advisor refreshes advisories for the packages the graph names; nil disables it.
	Advisor func(context.Context) (int, error)
	// AdvisoryMaxAge bounds how stale advisories get once a finished crawl stops ingesting; zero disables it.
	AdvisoryMaxAge time.Duration
	// AdvisoryMinInterval floors how often advisories are refetched, because the loop analyzes nothing meanwhile.
	AdvisoryMinInterval time.Duration
	// LastAdvisoryAt seeds the ceiling from the store, so a restart does not refetch a fresh set.
	LastAdvisoryAt time.Time

	// Enumerate reads what an Ask names (every declared account for the zero Ask) and reports how many
	// repositories it queued; nil reads nothing.
	Enumerate func(ctx context.Context, ask enumerate.Ask) (int, error)
	// Readings reads beside the loop what each listed repository protects; nil leaves that to the listing.
	Readings *enumerate.Readings
	// EnumerateEvery bounds how often the organization is re-read; zero uses the default.
	EnumerateEvery time.Duration
	// LastEnumeratedAt counts failed attempts too, or an unreachable account is retried every cycle.
	LastEnumeratedAt time.Time
	// Declared reads the declaration's version and accounts so another process's change is read next
	// cycle rather than next period; nil leaves it to the period.
	Declared func() (version string, owners []string, err error)
	// declaration is the version Declared last answered, and declarationRead whether it has.
	declaration     string
	declarationRead bool
	// asked holds what events asked the next cycle to do before a period would.
	asked map[Asking]names
	// held are the rows a resync holds out of claims until the next cycle has read what decides them.
	held []store.NodeRef

	Now func() time.Time
	// Log receives one line per event worth a human's attention; Status keeps only the latest error.
	Log io.Writer

	mu           sync.Mutex
	status       Status
	running      bool
	wake         chan struct{}
	started      bool
	everStarted  bool
	sweptOnStart bool
	// Status counters are cumulative, so a cycle's own spend is the difference from the last cycle's.
	lastRechecked int
	lastDrifted   int
}

// Default loop settings.
const (
	DefaultInterval     = 30 * time.Second
	DefaultLease        = time.Hour
	DefaultRecheckTTL   = 24 * time.Hour
	DefaultRecheckLimit = 50
	// DefaultAdvisoryMaxAge matches the aggregate ceiling: new advisories are published daily.
	DefaultAdvisoryMaxAge = 24 * time.Hour
	// DefaultAdvisoryMinInterval keeps a productive crawl from refreshing on every cycle.
	DefaultAdvisoryMinInterval = 15 * time.Minute
	// DefaultEnumerateEvery is short enough that a repository created in the morning is analyzed the same day.
	DefaultEnumerateEvery = time.Hour
	// ResyncHoldFor bounds how long a resync holds a row for the read that decides it, should nothing
	// release it first: a restart forgets what the next cycle was asked to read.
	ResyncHoldFor = time.Hour
)

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Supervisor) interval() time.Duration { return orDefault(s.Interval, DefaultInterval) }

func (s *Supervisor) recheckTTL() time.Duration { return orDefault(s.RecheckTTL, DefaultRecheckTTL) }

func (s *Supervisor) recheckLimit() int { return orDefault(s.RecheckLimit, DefaultRecheckLimit) }

// cycleProgressed reports whether a cycle is worth a log line: a re-analysis that only skipped still
// settled every repository it claimed, and silence through that reads as a hung crawl.
func cycleProgressed(s expand.Stats) bool {
	return cycleIngested(s) || s.Skipped > 0
}

// cycleLine is the log line for a cycle that did something.
func cycleLine(cycle int, stats expand.Stats) string {
	line := fmt.Sprintf("cycle %d analyzed %d repositories, skipped %d already on record, settled %d "+
		"dependencies, discovered %d, ingested %d edges (%d fetched, %d reused, %d failed, %d unavailable)",
		cycle, stats.Processed, stats.Skipped, stats.Items, stats.Discovered,
		stats.Edges, stats.Fetched, stats.Reused, stats.Failed, stats.Unavailable)
	if stats.Nothing > 0 {
		line += fmt.Sprintf("; %d with nothing to analyze", stats.Nothing)
	}
	if stats.Remote > 0 {
		line += fmt.Sprintf("; %d analyzed by workers", stats.Remote)
	}
	if stats.CodeScanning.Asked() {
		line += "; code scanning " + stats.CodeScanning.String()
	}
	return line
}

// cycleIngested reports whether a cycle produced new graph data; skipping produces none.
func cycleIngested(s expand.Stats) bool {
	return s.Edges > 0 || s.Processed > 0
}

// recordCycle folds a round into the running totals the interface reads.
func recordCycle(st *Status, s expand.Stats) {
	st.Analyzed += s.Processed
	st.Skipped += s.Skipped
	st.Reused += s.Reused
	st.Settled += s.Items
	st.Failed += s.Failed
	st.Unavailable += s.Unavailable
	st.Nothing += s.Nothing
	st.Discovered += s.Discovered
	st.Edges += s.Edges
}

// names is a set of names compared case-insensitively that keeps the spelling first asked for.
type names map[string]string

func (n *names) add(name string) {
	if *n == nil {
		*n = names{}
	}
	if _, ok := (*n)[strings.ToLower(name)]; !ok {
		(*n)[strings.ToLower(name)] = name
	}
}

func (n names) sorted() []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(n)) {
		out = append(out, n[key])
	}
	return out
}

// Asking is something an event has the next cycle do rather than leave to a period.
type Asking int

const (
	// List has an account listed as its marks allow.
	List Asking = iota
	// ListWhole has an account listed whole, which alone records what is gone.
	ListWhole
	// Read has one repository read, which no sweep of its account would name.
	Read
	// Reprobe has an account's unavailable references probed whatever their last probe, since an
	// installation is when access to them arrives.
	Reprobe
	// RefreshAdvisories has the advisory set refreshed once the floor allows; it names nothing.
	RefreshAdvisories
)

// Answers reports whether this loop does what an ask of kind asks, so an ask is not left to nothing.
func (s *Supervisor) Answers(kind Asking) bool {
	switch kind {
	case List, ListWhole, Read:
		return s.Enumerate != nil
	case Reprobe:
		return s.Rechecker != nil
	case RefreshAdvisories:
		return s.Advisor != nil
	}
	return false
}

// Ask has the next cycle do what kind asks of each subject, and wakes the loop.
func (s *Supervisor) Ask(kind Asking, subjects ...string) {
	s.mu.Lock()
	s.add(kind, subjects...)
	s.mu.Unlock()
	s.Wake()
}

// add records an ask; the caller holds s.mu.
func (s *Supervisor) add(kind Asking, subjects ...string) {
	if kind == RefreshAdvisories {
		subjects = []string{""}
	}
	if s.asked == nil {
		s.asked = map[Asking]names{}
	}
	set := s.asked[kind]
	for _, subject := range subjects {
		set.add(subject)
	}
	s.asked[kind] = set
}

// taken takes what was asked of kind since it was last taken.
func (s *Supervisor) taken(kind Asking) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.take(kind)
}

// take is taken for a caller holding s.mu.
func (s *Supervisor) take(kind Asking) []string {
	out := s.asked[kind].sorted()
	delete(s.asked, kind)
	return out
}

// takeReads takes what the next read of the organization was asked for, with the rows held until it
// is done: taken together, so no row is released by a read that did not take its ask.
func (s *Supervisor) takeReads() (enumerate.Ask, []store.NodeRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.held = nil
	return enumerate.Ask{Owners: s.take(List), Full: s.take(ListWhole), Repositories: s.take(Read)}, held
}

// readOrganization re-reads the declared accounts when the period has elapsed, and what events asked
// for whatever the period says. A failure is recorded and the cycle continues: one unreachable
// account must not stop the analysis already queued.
func (s *Supervisor) readOrganization(ctx context.Context) {
	if s.Enumerate == nil {
		return
	}
	ask, held := s.takeReads()
	redeclared := s.redeclared()
	if s.enumerationDue() {
		// Recorded before the attempt, so an account that fails is not retried every thirty seconds.
		s.LastEnumeratedAt = s.now()
		s.enumerate(ctx, enumerate.Ask{}, "")
		// Listed as their marks allow by the due read; whole listings and repositories are not.
		ask.Owners = nil
	}
	if len(redeclared) > 0 {
		s.enumerate(ctx, enumerate.Ask{Full: redeclared}, "because the declaration changed")
		// Listed whole, which answers an event's ask for them either way.
		ask.Owners, ask.Full = without(ask.Owners, redeclared), without(ask.Full, redeclared)
	}
	if !ask.Empty() {
		s.enumerate(ctx, ask, "as events asked")
	}
	if ctx.Err() == nil {
		s.release(held)
	}
}

// release lets the rows a resync held be claimed once what decides them has been read, whether or
// not the read answered: a failure is kept beside the account, and the rows go on to admission.
func (s *Supervisor) release(held []store.NodeRef) {
	if len(held) == 0 {
		return
	}
	n, err := s.Queue.ReleaseResynced(held)
	if err != nil {
		s.logf("could not release resynced rows after reading what decides them: %v", err)
		return
	}
	if n > 0 {
		s.Expander.Poke()
	}
}

// holdResynced renews the hold on what a resync put back and no read has taken yet, before a pool
// claims anything: a crawl paused past the ceiling would otherwise analyze it before reading it.
func (s *Supervisor) holdResynced() {
	s.mu.Lock()
	held := slices.Clone(s.held)
	s.mu.Unlock()
	if len(held) == 0 {
		return
	}
	if _, err := s.Queue.HoldResynced(held, s.now().Add(ResyncHoldFor)); err != nil {
		s.logf("could not keep resynced rows for the reads that decide them: %v", err)
	}
}

// QueueOwned queues the owned repositories of the accounts named and has the standing pool claim them
// while a listing goes on to the next account.
func (s *Supervisor) QueueOwned(owners ...string) (int, error) {
	queued, err := expand.QueueOwned(s.Store, s.Queue, owners...)
	if queued > 0 {
		s.Expander.Poke()
	}
	return queued, err
}

// redeclared names the declared accounts when the declaration changed since a cycle last read it.
// Compared by version, not save time, so one saved mid-listing is listed again; the first read only
// learns it, since a process's first cycle reads every account anyway.
func (s *Supervisor) redeclared() []string {
	if s.Declared == nil {
		return nil
	}
	version, owners, err := s.Declared()
	if err != nil {
		s.logf("could not read the declaration: %v", err)
		return nil
	}
	changed := s.declarationRead && version != s.declaration
	s.declaration, s.declarationRead = version, true
	if !changed {
		return nil
	}
	return owners
}

// without is list less every name in drop, compared case-insensitively, and nil when nothing is left.
func without(list, drop []string) []string {
	list = slices.DeleteFunc(list, func(n string) bool {
		return slices.ContainsFunc(drop, func(d string) bool { return strings.EqualFold(n, d) })
	})
	if len(list) == 0 {
		return nil
	}
	return list
}

func (s *Supervisor) enumerate(ctx context.Context, ask enumerate.Ask, why string) {
	queued, err := s.Enumerate(ctx, ask)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.record(func(st *Status) {
			st.LastError = fmt.Sprintf("reading the organization: %v", err)
			st.LastErrorAt = s.timestamp()
		})
		s.logf("could not read the organization: %v", err)
		return
	}
	switch {
	case !ask.Empty():
		s.logf("%s %s, and queued %d repositories", ask, why, queued)
	case queued > 0:
		s.logf("read the organization and queued %d repositories", queued)
	}
}

// enumerationDue reports whether the organization is worth re-reading.
func (s *Supervisor) enumerationDue() bool {
	if s.LastEnumeratedAt.IsZero() {
		return true
	}
	return s.now().Sub(s.LastEnumeratedAt) >= orDefault(s.EnumerateEvery, DefaultEnumerateEvery)
}

// reclaimLease is zero for a process's first cycle: the store admits one writer, so a claim that
// outlived its process is in flight nowhere, and honoring the lease would hide that work for an hour.
func (s *Supervisor) reclaimLease() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sweptOnStart {
		s.sweptOnStart = true
		return 0
	}
	return orDefault(s.Lease, DefaultLease)
}

// Start asks the loop to work. Starting an already-running loop is a no-op rather than a second
// loop, which would put two workers on one SQLite writer.
func (s *Supervisor) Start() *Problem {
	if s.Preflight != nil {
		if problem := s.Preflight(); problem != nil {
			s.mu.Lock()
			s.status.Problem = problem
			s.mu.Unlock()
			s.logf("cannot start: %s (%s)", problem.Reason, problem.Remedy)
			return problem
		}
	}
	s.mu.Lock()
	s.status.Problem = nil
	already := s.running
	s.running = true
	s.everStarted = true
	s.mu.Unlock()
	s.Expander.ResumeClaiming()
	if !already {
		s.signal()
		s.logf("started")
	}
	s.rememberIntent(true)
	return nil
}

// Pause stops claiming new work. Anything already in flight finishes.
func (s *Supervisor) Pause() {
	s.Expander.PauseClaiming()
	s.mu.Lock()
	was := s.running
	s.running = false
	s.mu.Unlock()
	if was {
		s.logf("paused")
	}
	s.rememberIntent(false)
	s.signal()
}

// rememberIntent records what the operator asked for so a restart does not undo it. A failure is
// logged, not returned: refusing to start because a preference could not be saved would be worse.
func (s *Supervisor) rememberIntent(running bool) {
	if s.Store == nil {
		return
	}
	if err := s.Store.SetDiscoveryIntent(running); err != nil {
		s.logf("could not record that discovery should be running=%v: %v", running, err)
	}
}

// logf records one line, timestamped so a trail read hours later can be placed in time.
func (s *Supervisor) logf(format string, args ...any) {
	if s.Log == nil {
		return
	}
	fmt.Fprintf(s.Log, "%s discovery: %s\n", s.timestamp(), fmt.Sprintf(format, args...))
}

// Wake asks a running loop to look for work now rather than at the end of its interval. It does
// not start a paused loop: work appearing is not a reason to override someone having stopped it.
func (s *Supervisor) Wake() {
	// A round under way claims what woke it in its free slots, not when a running one frees.
	s.Expander.Poke()
	s.signal()
}

// RequeueStale and RequeueRepository are here because the loop holds the expansion that can resolve a pack identity.
func (s *Supervisor) RequeueStale(ctx context.Context) (expand.Selection, error) {
	return s.Expander.RequeueStale(ctx)
}

func (s *Supervisor) RequeueRepository(name string) (expand.Selection, error) {
	return s.Expander.RequeueRepository(name)
}

// Resynced is what a resync put back, and what the next cycle reads before it analyzes anything.
type Resynced struct {
	store.Resync
	Expedited int `json:"expedited"`
	// Reread names the owned repositories, and Relisted the accounts, read again first; empty where
	// this server does not enumerate.
	Reread   []string `json:"reread"`
	Relisted []string `json:"relisted"`
}

// Resync puts back the rows somebody chose, ahead of the ranking, and has the next cycle read again
// what decides them (each owned repository, each named account listed whole) before analyzing,
// since the fix that prompts a resync is as often to the declaration or the token as the repository.
// A row waiting on such a read is held out of every claim until the read is done.
func (s *Supervisor) Resync(refs []store.NodeRef, accounts []string) (Resynced, error) {
	var hold func(store.Resync) store.ResyncHold
	if s.Enumerate != nil {
		hold = func(found store.Resync) store.ResyncHold {
			return store.ResyncHold{Repositories: readFirst(found, accounts), Until: s.now().Add(ResyncHoldFor)}
		}
	}
	got, expedited, err := s.Expander.PutBack(refs, hold)
	if err != nil {
		return Resynced{}, err
	}
	out := Resynced{Resync: got, Expedited: expedited, Reread: []string{}, Relisted: []string{}}
	if s.Enumerate != nil {
		out.Reread, out.Relisted = got.Owned, slices.Clone(accounts)
	}
	if out.Requeued+out.Expedited+len(out.Reread)+len(out.Relisted) == 0 {
		return out, nil
	}
	s.mu.Lock()
	if hold != nil {
		s.held = append(s.held, refs...)
	}
	s.add(Read, out.Reread...)
	s.add(ListWhole, out.Relisted...)
	s.mu.Unlock()
	s.Wake()
	return out, nil
}

// readFirst names the chosen rows' repositories the next cycle reads before analyzing them: each
// owned one, and each in an account listed again.
func readFirst(found store.Resync, accounts []string) []string {
	out := slices.Clone(found.Owned)
	for _, repository := range found.Repositories {
		owner, _, _ := strings.Cut(repository, "/")
		if slices.ContainsFunc(accounts, func(a string) bool { return strings.EqualFold(a, owner) }) {
			out = append(out, repository)
		}
	}
	return out
}

func (s *Supervisor) signal() {
	s.mu.Lock()
	ch := s.wake
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Supervisor) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// restingState tells a loop that was paused from one that has never been asked to do anything.
func (s *Supervisor) restingState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.everStarted {
		return StatePaused
	}
	return StateStopped
}

// Run drives the loop until the context is canceled, returning nil because stopping is how it ends.
func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	s.started = true
	wake := s.wake
	s.mu.Unlock()
	defer s.setState(StateStopped)
	if s.Readings != nil {
		read := make(chan struct{})
		defer func() { <-read }()
		go func() { defer close(read); s.Readings.Run(ctx, s.logf) }()
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		if !s.isRunning() {
			ingested := s.settle(ctx)
			s.setState(s.restingState())
			// Reach an older build measured wrongly, or nothing did, reads wrong until recomputed,
			// whether or not anybody starts the crawl.
			if err := s.refreshAggregates(ctx, false, ingested); err != nil {
				s.logf("could not recompute reach: %v", err)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-wake:
				continue
			}
		}

		wait := s.cycle(ctx)
		if ctx.Err() != nil {
			return nil
		}
		s.setState(StateIdle)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// settle has the workers claim nothing more and waits for what they hold, which a paused crawl must
// not leave claimed, then attributes what it ingested. It reports whether anything was.
func (s *Supervisor) settle(ctx context.Context) bool {
	if s.Expander.Holding() > 0 {
		s.setState(StateWorking)
	}
	// Settled whether or not anything is held: what finished since the last round is counted here.
	stats, err := s.Expander.Settle(ctx)
	s.record(func(st *Status) { recordCycle(st, stats) })
	if err != nil && ctx.Err() == nil {
		s.logf("settling what the workers held: %v", err)
	}
	if !cycleIngested(stats) {
		return false
	}
	s.logf("%s", cycleLine(s.Status().Cycle, stats))
	if _, err := s.Store.LinkFindingsToNodes(); err != nil {
		s.logf("attributing findings: %v", err)
	}
	return true
}

// attributeFailedRound links and measures what a failed round ingested, only logging what fails in
// turn: the round's own failure is the one the cycle reports.
func (s *Supervisor) attributeFailedRound(ctx context.Context) {
	if _, err := s.Store.LinkFindingsToNodes(); err != nil {
		s.logf("attributing findings: %v", err)
	}
	if err := s.refreshAggregates(ctx, false, true); err != nil {
		s.logf("could not recompute reach: %v", err)
	}
}

// cycle does one round of work and reports how long to wait before the next. It never returns an
// error: a failure is recorded and the loop continues, or the process would die silently hours later.
func (s *Supervisor) cycle(ctx context.Context) time.Duration {
	s.beginCycle()
	started := s.now()
	timeline := &telemetry.Timeline{}
	ctx = telemetry.WithTimeline(ctx, timeline)
	cycle := s.Status().Cycle
	defer func() { telemetry.TraceCycle(cycle, started, s.now(), timeline) }()
	// Each stage is timed from where the last ended, so the stages add up to the cycle.
	laps := telemetry.NewLaps(ctx, "cycle", s.now)

	// What the workers still hold is in flight however long ago it was claimed; taking it back would
	// analyze it twice.
	if n, err := s.Queue.ReclaimStale(s.reclaimLease(), s.Expander.HeldClaims()...); err != nil {
		return s.fail("reclaiming abandoned work", err)
	} else if n > 0 {
		s.record(func(st *Status) { st.Reclaimed += n })
		s.logf("reclaimed %d dependencies left claimed by an interrupted run", n)
	}
	laps.Lap("reclaim")

	// Before the pool starts, so what a resync holds for this cycle's reads is not claimed first.
	s.holdResynced()
	// Listing a large organization takes minutes, so queued work goes to the workers first.
	if err := s.Expander.Stand(ctx, s.Options); err != nil {
		s.logf("could not hand queued work to workers before reading the organization: %v", err)
	}
	// Before expansion, so a repository found now is queued before this cycle claims its work.
	s.readOrganization(ctx)
	laps.Lap("organization")

	// Before the claim too, so what is put back is analyzed this cycle rather than the next.
	if err := s.reobserve(); err != nil {
		return s.fail("putting back commits whose declarations are not known", err)
	}
	laps.Lap("reobserve")

	s.setState(StateWorking)
	stats, err := s.Expander.Run(ctx, s.Options)
	laps.Lap("expand")
	s.record(func(st *Status) { recordCycle(st, stats) })
	ingested := cycleIngested(stats)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		// What it ingested is attributed and measured all the same, or the next round failing the
		// same way would leave its findings off every graph.
		if ingested {
			s.attributeFailedRound(ctx)
		}
		return s.fail("expanding dependencies", err)
	}
	if cycleProgressed(stats) {
		s.logf("%s", cycleLine(s.Status().Cycle, stats))
	}
	if ingested {
		if _, err := s.Store.LinkFindingsToNodes(); err != nil {
			return s.fail("attributing findings", err)
		}
		laps.Lap("findings")
	}
	if s.advisoryRefreshDue(ingested) {
		s.refreshAdvisories(ctx)
	}
	laps.Lap("advisories")
	return s.settleQueue(ctx, laps, stats, ingested, started)
}

// settleQueue is the end of a cycle: it reads the queue, sweeps and reclassifies what a drained one
// leaves, re-derives reach, rechecks and records the spend, and reports how long to wait.
func (s *Supervisor) settleQueue(
	ctx context.Context, laps *telemetry.Laps, stats expand.Stats, ingested bool, started time.Time,
) time.Duration {
	next, pending, err := s.Queue.NextAttemptAt()
	if err != nil {
		return s.fail("reading the queue", err)
	}
	// Not !pending: a stuck row is pending forever and would hold every drained-queue pass off.
	drained, err := s.Queue.Drained()
	if err != nil {
		return s.fail("reading the queue", err)
	}
	laps.Lap("queue")

	// Classification is a whole-graph judgement, re-derived before the sweep so anything the sweep
	// enqueues is classified by the same rule on the way in.
	if drained && s.Reclassifier != nil {
		n, err := s.Reclassifier()
		if err != nil {
			return s.fail("reclassifying queued dependencies", err)
		}
		if n > 0 {
			s.logf("reclassified %d dependencies against what the seed repositories reach", n)
		}
		laps.Lap("reclassify")
	}

	// A drained queue is the moment to check the rule against everything already known.
	if drained {
		if next, pending, drained, err = s.sweepUnqueued(next, pending); err != nil {
			return s.fail("re-checking what should be queued", err)
		}
	}
	laps.Lap("sweep")

	if err := s.refreshAggregates(ctx, drained, ingested); err != nil {
		return s.fail("recomputing aggregates", err)
	}
	laps.Lap("aggregates")
	if err := s.Queue.Rescore(); err != nil {
		return s.fail("rescoring the queue", err)
	}
	laps.Lap("rescore")

	progress, err := s.Queue.Completeness()
	if err != nil {
		return s.fail("reading completeness", err)
	}
	laps.Lap("completeness")
	if err := s.recheck(ctx, progress); err != nil && ctx.Err() == nil {
		return s.fail("rechecking analyzed dependencies", err)
	}
	laps.Lap("recheck")
	if err := s.reprobe(ctx); err != nil && ctx.Err() == nil {
		return s.fail("probing unavailable references", err)
	}
	laps.Lap("reprobe")
	// After the recheck, so the probes it spent are in the cycle's own accounting.
	s.recordSpend(stats, progress, started)

	return s.waitFor(next, pending)
}

// recordSpend appends what this cycle cost and what it bought. Failures are logged, not returned:
// losing a line of accounting must not fail a cycle whose work succeeded.
func (s *Supervisor) recordSpend(stats expand.Stats, progress []store.DepthProgress,
	started time.Time) {
	st := s.Status()
	spend := store.CycleSpend{
		Cycle:     st.Cycle,
		StartedAt: started.UTC().Format(time.RFC3339Nano),
		Millis:    s.now().Sub(started).Milliseconds(),
		// Only evaluations are once per analysis: a cached checkout, or a database code scanning
		// supplied, costs nothing, so fetches and builds are counted where they happen.
		Fetches:     stats.Fetched,
		Builds:      stats.Built,
		Evaluations: stats.Processed,
		Probes:      st.Rechecked - s.lastRechecked,
		TreeReads:   stats.TreeReads,
		Analyzed:    stats.Processed,
		Skipped:     stats.Skipped,
		Settled:     stats.Items,
		Discovered:  stats.Discovered,
		Drifted:     st.Drifted - s.lastDrifted,
		CodeScanning: &store.CycleCodeScanning{Databases: stats.CodeScanning.Databases,
			Analyses: stats.CodeScanning.Analyses, Refused: stats.CodeScanning.Refused},
	}
	spend.ShallowestIncomplete, spend.HasOutstanding = store.ShallowestIncomplete(progress)
	s.lastRechecked, s.lastDrifted = st.Rechecked, st.Drifted

	if err := s.Store.RecordCycle(spend); err != nil {
		s.logf("could not record what cycle %d spent: %v", spend.Cycle, err)
	}
}

// sweepUnqueued queues what the seed repositories reach and nothing queued, rereading the queue
// when it found any, since the one the cycle read is then out of date.
func (s *Supervisor) sweepUnqueued(next time.Time, pending bool) (time.Time, bool, bool, error) {
	if s.Sweeper == nil {
		return next, pending, true, nil
	}
	n, err := s.Sweeper()
	if err != nil || n == 0 {
		return next, pending, true, err
	}
	s.record(func(st *Status) { st.Discovered += n })
	s.logf("queue drained: %d dependencies were reachable but had never been queued", n)
	if next, pending, err = s.Queue.NextAttemptAt(); err != nil {
		return next, pending, false, err
	}
	drained, err := s.Queue.Drained()
	return next, pending, drained, err
}

// refreshAggregates derives reach from what changed, rebuilding when the policy or a missing mark
// says to, and records a generation whenever the graph or its reach moved, so clients can tell.
func (s *Supervisor) refreshAggregates(ctx context.Context, drained, ingested bool) error {
	staleness, err := s.Store.ReachStaleness()
	if err != nil {
		return err
	}
	due, why := s.Aggregates.due(staleness, drained, s.now())
	if !due {
		started := time.Now()
		derived, err := s.timed(ctx, "derive").Derive()
		if err == nil {
			return s.derived(derived, time.Since(started), ingested)
		}
		if !errors.Is(err, graph.ErrNoMark) {
			return err
		}
		why = "reach carries no mark of what it was derived from"
	}

	started := time.Now()
	if _, err := s.timed(ctx, "rebuild").Rebuild(); err != nil {
		return err
	}
	elapsed := time.Since(started)
	if err := s.recordGeneration(store.GraphRebuild{ReachRebuilt: true, Duration: elapsed}); err != nil {
		return err
	}
	s.record(func(st *Status) {
		st.ReachPending = 0
		st.LastRebuildReason = why
		st.LastRebuildMillis = elapsed.Milliseconds()
	})
	s.logf("recomputed reach in %dms because %s", elapsed.Milliseconds(), why)
	return nil
}

// timed is the loop's builder timing each step of a derivation as a stage of pool, so the step that
// grows with the graph is named.
func (s *Supervisor) timed(ctx context.Context, pool string) *graph.Builder {
	b := *s.Builder
	b.Laps = telemetry.NewLaps(ctx, pool, nil)
	return &b
}

// recordGeneration records a graph generation sized by the graph as it now stands.
func (s *Supervisor) recordGeneration(g store.GraphRebuild) error {
	version, err := s.Store.GraphVersion()
	if err != nil {
		return err
	}
	g.Nodes, g.Edges = version.Nodes, version.Edges
	_, err = s.Store.RecordGraphGeneration(g)
	return err
}

// derived records a generation where the derivation wrote or the graph grew, and logs only writes.
func (s *Supervisor) derived(d graph.Derivation, elapsed time.Duration, ingested bool) error {
	if d.Rows > 0 || ingested {
		err := s.recordGeneration(store.GraphRebuild{ReachRebuilt: true, Incremental: true, Duration: elapsed})
		if err != nil {
			return err
		}
	}
	s.record(func(st *Status) { st.ReachPending = 0 })
	if d.Rows > 0 {
		s.logf("derived reach in %dms from %d changed nodes: %d walked, %d rows written",
			elapsed.Milliseconds(), d.Changed, d.Walked, d.Rows)
	}
	return nil
}

// advisoryRefreshDue reports whether the advisory question has changed: new packages arrived, an
// event announced an advisory, or the answer has aged past the ceiling. The floor outranks all three.
func (s *Supervisor) advisoryRefreshDue(ingested bool) bool {
	if s.Advisor == nil {
		return false
	}
	since := s.now().Sub(s.LastAdvisoryAt)
	if s.AdvisoryMinInterval > 0 && since < s.AdvisoryMinInterval {
		return false
	}
	if asked := len(s.taken(RefreshAdvisories)) > 0; ingested || asked {
		return true
	}
	return s.AdvisoryMaxAge > 0 && since >= s.AdvisoryMaxAge
}

// refreshAdvisories brings the advisory set up to date. A failure is recorded and the cycle
// continues: a GitHub outage or an exhausted rate limit must not stop dependencies being analyzed.
func (s *Supervisor) refreshAdvisories(ctx context.Context) {
	n, err := s.Advisor(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.fail("refreshing advisories", err)
		}
		return
	}
	// Recorded even when nothing came back, or asking again at once spends the rate limit for the same answer.
	s.LastAdvisoryAt = s.now()
	if n > 0 {
		s.logf("refreshed %d advisories for the packages now in the graph", n)
	}
}

// reobserve returns analyzed dependencies whose commit's declarations are not known to the queue,
// one claim's worth at a time, so the crawl analyzes those commits again. It is claimable work, not
// freshness: until a commit is observed a walk through it can miss a route it declares.
func (s *Supervisor) reobserve() error {
	inside, err := s.Queue.Inside()
	if err != nil {
		return err
	}
	got, err := s.Store.ReobserveInside(s.Options.Limit, inside)
	if err != nil {
		return err
	}
	if got.Requeued > 0 {
		s.logf("put back %d analyzed dependencies to observe what their commits declared; "+
			"%d commits are not yet observed", got.Requeued, got.Unobserved)
	}
	return nil
}

// recheck probes analyzed dependencies for ref drift once completeness is satisfied. It is
// deliberately last: re-analyzing what moved matters less than analyzing what was never seen.
func (s *Supervisor) recheck(ctx context.Context, progress []store.DepthProgress) error {
	if s.Rechecker == nil || !freshnessDue(progress) {
		return nil
	}
	stats, err := s.Rechecker.Run(ctx, s.recheckTTL(), s.recheckLimit())
	s.record(func(st *Status) {
		st.Rechecked += stats.Checked
		st.Drifted += stats.Drifted
	})
	if stats.Checked > 0 {
		s.logf("probed %d analyzed dependencies for drift, %d had moved",
			stats.Checked, stats.Drifted)
	}
	return err
}

// reprobe probes unavailable references on the recheck's clock, and those of accounts an
// installation named at once. Not gated on completeness as the recheck is: a reference that answers
// again closes a coverage gap, which is the first stage's work, not freshness.
func (s *Supervisor) reprobe(ctx context.Context) error {
	owners := s.taken(Reprobe)
	if s.Rechecker == nil {
		return nil
	}
	stats, err := s.Rechecker.Reprobe(ctx, s.recheckTTL(), owners, s.recheckLimit())
	if err != nil && len(owners) > 0 {
		// Asked again, so a probe that stopped part-way does not leave them to the daily clock.
		s.Ask(Reprobe, owners...)
	}
	if stats.Back > 0 {
		s.logf("probed %d unavailable references; %d answered again and were queued", stats.Checked, stats.Back)
		s.signal()
	}
	return err
}

// freshnessDue reports whether the objective has reached its third stage. It is gated on
// completeness, not a momentarily empty queue, which is transiently true while work waits on a retry;
// a row stuck past the attempt ceiling is settled for now and cannot hold it off.
func freshnessDue(progress []store.DepthProgress) bool {
	_, outstanding := store.ShallowestIncomplete(progress)
	return !outstanding
}

// waitFor sleeps until there is work, rather than polling a queue whose next item is hours away.
func (s *Supervisor) waitFor(next time.Time, pending bool) time.Duration {
	if !pending {
		return s.interval()
	}
	return max(0, min(next.Sub(s.now()), s.interval()))
}
