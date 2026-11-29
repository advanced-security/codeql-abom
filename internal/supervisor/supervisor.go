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

// Supervisor runs discovery continuously instead of once per invocation.
//
// Expansion is recursive and long: analyzing a dependency reveals more dependencies, and a real
// corpus takes far longer than anyone will sit and watch. The loop therefore has to survive its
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

	// Preflight reports why discovery cannot run, or nil. Consulted before starting so a
	// missing tool is answered with its remedy rather than a button that does nothing.
	Preflight func() *Problem
	// Sweeper re-checks what should be queued against everything already analyzed, and reports
	// how much it added. Run only on a drained queue, where it is cheap and where a rule that
	// has since changed would otherwise never reach an existing database. Nil disables it.
	Sweeper func() (int, error)
	// Reclassifier re-derives how queued dependencies are classified from the whole graph, and
	// reports how many it changed. It is the only pass allowed to lower a claim, because Enqueue
	// may only ever strengthen one; without it a tightened rule never reaches an existing
	// database. Nil disables it.
	Reclassifier func() (int, error)
	// Advisor refreshes advisories for the packages the graph now names, reporting how many were
	// recorded. Nil disables it.
	Advisor func(context.Context) (int, error)
	// AdvisoryMaxAge bounds how stale the advisory set may get once the crawl stops growing.
	//
	// Arrival alone is not enough: a finished corpus never ingests again, so a refresh keyed only
	// on discovery would leave analyzed repositories matched forever against whatever was fetched
	// the day the queue drained. Zero disables the ceiling.
	AdvisoryMaxAge time.Duration
	// AdvisoryMinInterval floors how often the set is refetched, however much arrives.
	//
	// The refresh runs inside the cycle, and the loop analyzes nothing meanwhile. Without a floor
	// a crawl ingesting on every cycle would spend most of its time re-asking the same question.
	AdvisoryMinInterval time.Duration
	// LastAdvisoryAt seeds the ceiling from what the store already holds, so a restart does not
	// re-fetch a set collected minutes ago.
	LastAdvisoryAt time.Time

	// Enumerate reads what an Ask names, every declared account for the zero Ask, reporting how
	// many repositories it queued. Nil reads nothing, so a repository created since the last
	// enumeration is invisible to the loop however long it runs.
	Enumerate func(ctx context.Context, ask enumerate.Ask) (int, error)
	// Readings reads, beside the loop, what each repository a listing handed over protects and how
	// code scanning is set up for it. Nil leaves them to be read inside the listing.
	Readings *enumerate.Readings
	// EnumerateEvery bounds how often the organization is re-read. Zero uses the default.
	//
	// A full listing is cheap against an unchanged account — its pages are conditional, so they
	// cost a round trip and no quota — but it is not free, and a cycle runs every thirty seconds.
	// Reading it more cleverly than this is the sweep, which docs/architecture.md describes.
	EnumerateEvery time.Duration
	// LastEnumeratedAt is when the accounts were last read, successfully or not. A failed attempt
	// counts, or an unreachable account is retried on every cycle forever.
	LastEnumeratedAt time.Time
	// Declared reads the declaration's version and accounts, often saved by another process, so a change
	// is read on the next cycle rather than the next period. Nil leaves it to the period.
	Declared func() (version string, owners []string, err error)
	// declaration is the version Declared last answered, and declarationRead whether it has.
	declaration     string
	declarationRead bool
	// asked holds what events asked the next cycle to do before a period would.
	asked map[Asking]names

	Now func() time.Time
	// Log receives one line per event worth a human's attention. Nil discards them.
	//
	// A loop meant to run for hours has to leave a trail: Status carries only the most recent
	// error, so a failure that resolves itself before anyone looks leaves nothing behind.
	Log io.Writer

	mu           sync.Mutex
	status       Status
	running      bool
	wake         chan struct{}
	started      bool
	everStarted  bool
	sweptOnStart bool
	// Status counters are cumulative since the process started, so a cycle's own spend is the
	// difference from what the previous cycle had already counted.
	lastRechecked int
	lastDrifted   int
}

// Default loop settings.
const (
	DefaultInterval     = 30 * time.Second
	DefaultLease        = time.Hour
	DefaultRecheckTTL   = 24 * time.Hour
	DefaultRecheckLimit = 50
	// DefaultAdvisoryMaxAge matches the aggregate ceiling: new advisories are published daily,
	// and package advisory lookups are batched.
	DefaultAdvisoryMaxAge = 24 * time.Hour
	// DefaultAdvisoryMinInterval keeps a productive crawl from refreshing on every cycle.
	DefaultAdvisoryMinInterval = 15 * time.Minute
	// DefaultEnumerateEvery bounds how stale the list of repositories may get. An hour is short
	// enough that a repository created in the morning is analyzed the same day, and long enough
	// that the listing is a rounding error beside the analysis.
	DefaultEnumerateEvery = time.Hour
)

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Supervisor) interval() time.Duration {
	if s.Interval <= 0 {
		return DefaultInterval
	}
	return s.Interval
}

func (s *Supervisor) lease() time.Duration {
	if s.Lease <= 0 {
		return DefaultLease
	}
	return s.Lease
}

// cycleProgressed reports whether a cycle is worth a log line. A re-analysis that finds
// everything already on record still settles every repository it claimed, and staying silent
// through that reads as a hung crawl.
func cycleProgressed(s expand.Stats) bool {
	return s.Edges > 0 || s.Processed > 0 || s.Skipped > 0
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

// cycleIngested reports whether a cycle produced new graph data. Skipping produces none, so the
// work that follows ingestion has nothing to chew on.
func cycleIngested(s expand.Stats) bool {
	return s.Edges > 0 || s.Processed > 0
}

// recordCycle folds a round into the running totals the interface reads. Named rather than
// inlined so every count the cycle log reports has somewhere to land, which Skipped did not.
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
	// Reprobe has an account's unavailable references probed whenever they were last: an
	// installation is when access to them arrives.
	Reprobe
	// RefreshAdvisories has the advisory set refreshed once the floor allows; it names nothing.
	RefreshAdvisories
)

// Answers reports whether this loop does what an ask of kind asks: one that does not enumerate,
// probe or refresh advisories would leave the ask to nothing.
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

// Ask has the next cycle do what kind asks of each subject, rather than leave it to a period, and
// wakes the loop.
func (s *Supervisor) Ask(kind Asking, subjects ...string) {
	if kind == RefreshAdvisories {
		subjects = []string{""}
	}
	s.mu.Lock()
	if s.asked == nil {
		s.asked = map[Asking]names{}
	}
	set := s.asked[kind]
	for _, subject := range subjects {
		set.add(subject)
	}
	s.asked[kind] = set
	s.mu.Unlock()
	s.Wake()
}

// taken takes what was asked of kind since it was last taken.
func (s *Supervisor) taken(kind Asking) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.asked[kind].sorted()
	delete(s.asked, kind)
	return out
}

// readOrganization re-reads the declared accounts when the period has elapsed, and reads what
// events asked for on the next cycle whatever the period says.
//
// A failure is recorded and the cycle continues: an account that could not be reached is a
// coverage gap, and stopping the analysis already queued would turn one unreachable account into
// no progress at all.
func (s *Supervisor) readOrganization(ctx context.Context) {
	if s.Enumerate == nil {
		return
	}
	ask := enumerate.Ask{Owners: s.taken(List), Full: s.taken(ListWhole), Repositories: s.taken(Read)}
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
}

// QueueOwned queues the owned repositories of the accounts named and has the standing pool claim them,
// while a listing goes on to the next account rather than every worker waiting for the last.
func (s *Supervisor) QueueOwned(owners ...string) (int, error) {
	queued, err := expand.QueueOwned(s.Store, s.Queue, owners...)
	if queued > 0 {
		s.Expander.Poke()
	}
	return queued, err
}

// redeclared names the declared accounts when the declaration changed since a cycle last read it.
//
// Compared by version rather than by when it was saved, so one saved while its accounts were being
// listed is still listed again. The first read only learns it: a process's first cycle reads every
// account, and enumeration lists one declared since its last full listing whole.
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
			st.LastErrorAt = s.now().Format(time.RFC3339)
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
	every := s.EnumerateEvery
	if every <= 0 {
		every = DefaultEnumerateEvery
	}
	return s.now().Sub(s.LastEnumeratedAt) >= every
}

// reclaimLease is zero for the first cycle of a process: the store admits a single writer, so a
// claim that outlived the process holding it cannot be in flight anywhere, and honoring the lease
// would only hide that work behind an hour of apparent progress.
func (s *Supervisor) reclaimLease() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sweptOnStart {
		s.sweptOnStart = true
		return 0
	}
	return s.lease()
}

func (s *Supervisor) recheckTTL() time.Duration {
	if s.RecheckTTL <= 0 {
		return DefaultRecheckTTL
	}
	return s.RecheckTTL
}

func (s *Supervisor) recheckLimit() int {
	if s.RecheckLimit <= 0 {
		return DefaultRecheckLimit
	}
	return s.RecheckLimit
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

// rememberIntent records what the operator asked for, so a restart does not undo it.
//
// A failure to write is logged and not returned: the loop is already doing what was asked, and
// refusing to start because a preference could not be saved would be the worse of the two.
func (s *Supervisor) rememberIntent(running bool) {
	if s.Store == nil {
		return
	}
	if err := s.Store.SetDiscoveryIntent(running); err != nil {
		s.logf("could not record that discovery should be running=%v: %v", running, err)
	}
}

// logf records one line, timestamped, so a trail read hours later can be placed in time.
func (s *Supervisor) logf(format string, args ...any) {
	if s.Log == nil {
		return
	}
	fmt.Fprintf(s.Log, "%s discovery: %s\n",
		s.now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// Wake asks a running loop to look for work now rather than at the end of its interval. It does
// not start a paused loop: work appearing is not a reason to override someone having stopped it.
func (s *Supervisor) Wake() {
	// A round already under way claims what woke it in its free slots, rather than when one running frees.
	s.Expander.Poke()
	s.signal()
}

// RequeueStale and RequeueRepository belong here because the interface reaches the selection
// through the loop, and the loop is what holds the expansion that can resolve a pack identity.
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
	// Reread names the owned repositories, and Relisted the accounts, read again first. Empty where
	// this server does not enumerate, because nothing would read them.
	Reread   []string `json:"reread"`
	Relisted []string `json:"relisted"`
}

// Resync puts back the rows somebody chose, ahead of the ranking, and has the next cycle read again
// what decides them: each owned repository among them, and each named account listed whole. The
// read comes first because the fix that prompts a resync is as often to the declaration, the App or
// the token as to the repository.
func (s *Supervisor) Resync(refs []store.NodeRef, accounts []string) (Resynced, error) {
	got, expedited, err := s.Expander.PutBack(refs)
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
	s.Ask(Read, out.Reread...)
	s.Ask(ListWhole, out.Relisted...)
	return out, nil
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

// Run drives the loop until the context is canceled. It returns nil on cancellation: stopping is
// how this ends, not a failure.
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
			// Measuring reach is not crawling: what an older build measured, or nothing did, reads
			// wrong on every page until it is recomputed, whether or not anybody starts the crawl.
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
		// What is held runs to completion, and is reported as the pause it is.
		s.setState(StateWorking)
	}
	// Taken whether or not anything is held: what settled since the last round is counted here.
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

// attributeFailedRound links and measures what a failed round ingested, logging what fails in turn: the
// round's own failure is the one the cycle reports.
func (s *Supervisor) attributeFailedRound(ctx context.Context) {
	if _, err := s.Store.LinkFindingsToNodes(); err != nil {
		s.logf("attributing findings: %v", err)
	}
	if err := s.refreshAggregates(ctx, false, true); err != nil {
		s.logf("could not recompute reach: %v", err)
	}
}

// cycle does one round of work and reports how long to wait before the next.
//
// It never returns an error: a failure inside one cycle is recorded and the loop continues,
// because the alternative is a background process that dies silently hours after anyone looked.
func (s *Supervisor) cycle(ctx context.Context) time.Duration {
	s.beginCycle()
	started := s.now()
	timeline := &telemetry.Timeline{}
	ctx = telemetry.WithTimeline(ctx, timeline)
	cycle := s.Status().Cycle
	defer func() { telemetry.TraceCycle(cycle, started, s.now(), timeline) }()
	// Each stage is timed from where the last ended, so the stages add up to the cycle.
	laps := telemetry.NewLaps(ctx, "cycle", s.now)

	// What the workers still hold is in flight however long ago it was claimed: taken back, a Job
	// running toward its deadline would be claimed again and analyzed twice.
	if n, err := s.Queue.ReclaimStale(s.reclaimLease(), s.Expander.HeldClaims()...); err != nil {
		return s.fail("reclaiming abandoned work", err)
	} else if n > 0 {
		s.record(func(st *Status) { st.Reclaimed += n })
		s.logf("reclaimed %d dependencies left claimed by an interrupted run", n)
	}
	laps.Lap("reclaim")

	// A listing of a large organization takes minutes, which a process's first cycle spent with
	// every worker slot empty though work was queued: that work goes to the workers first.
	if err := s.Expander.Stand(ctx, s.Options); err != nil {
		s.logf("could not hand queued work to workers before reading the organization: %v", err)
	}
	// Before expansion, not after: a repository found now should be queued before this cycle
	// claims its work, rather than waiting for the next one.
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
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		// What it ingested first is attributed and measured all the same: the next round can fail the
		// same way, and its findings would stay off every graph until one did not.
		if cycleIngested(stats) {
			s.attributeFailedRound(ctx)
		}
		return s.fail("expanding dependencies", err)
	}

	ingested := cycleIngested(stats)
	if cycleProgressed(stats) {
		// Only when something happened: a loop waiting on a queue whose next retry is hours
		// away would otherwise write two lines a minute all night.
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

	// Classification is a whole-graph judgement, so it is re-derived here rather than from
	// whatever this cycle happened to analyze. It runs before the sweep because anything the
	// sweep then enqueues is classified by the same rule on the way in.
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

	// A drained queue is the moment to check the rule against everything already known, rather
	// than only against whatever happened to be analyzed this cycle.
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
	// After the recheck, so the probes it spent are in the cycle's own accounting rather than
	// the next one's.
	s.recordSpend(stats, progress, started)

	return s.waitFor(next, pending)
}

// recordSpend appends what this cycle cost and what it bought.
//
// Failures are logged and not returned: losing a line of accounting is not a reason to fail a
// cycle whose work already succeeded.
func (s *Supervisor) recordSpend(stats expand.Stats, progress []store.DepthProgress,
	started time.Time) {
	st := s.Status()
	spend := store.CycleSpend{
		Cycle:     st.Cycle,
		StartedAt: started.UTC().Format(time.RFC3339Nano),
		Millis:    s.now().Sub(started).Milliseconds(),
		// Evaluations are once per analysis, so they are the analysis count. Fetches and builds
		// are not: a checkout served from the cache costs nothing, and neither does a database
		// code scanning supplied or the database cache held, so each is counted where it happens.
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

// sweepUnqueued queues what the seed repositories reach and nothing queued, and reads the queue
// again when it found any, since the one the cycle read is then out of date.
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
		switch {
		case errors.Is(err, graph.ErrNoMark):
			why = "reach carries no mark of what it was derived from"
		case err != nil:
			return err
		default:
			return s.derived(derived, time.Since(started), ingested)
		}
	}

	started := time.Now()
	if _, err := s.timed(ctx, "rebuild").Rebuild(); err != nil {
		return err
	}
	elapsed := time.Since(started)

	version, err := s.Store.GraphVersion()
	if err != nil {
		return err
	}
	if _, err := s.Store.RecordGraphGeneration(store.GraphRebuild{
		ReachRebuilt: true, Duration: elapsed,
		Nodes: version.Nodes, Edges: version.Edges,
	}); err != nil {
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

// timed is the loop's builder timing each step of a derivation as a stage of pool, so the one that
// grows with the graph is named rather than only their total.
func (s *Supervisor) timed(ctx context.Context, pool string) *graph.Builder {
	b := *s.Builder
	b.Laps = telemetry.NewLaps(ctx, pool, nil)
	return &b
}

// derived records a generation where the derivation wrote or the graph grew, and logs only writes.
func (s *Supervisor) derived(d graph.Derivation, elapsed time.Duration, ingested bool) error {
	if d.Rows > 0 || ingested {
		version, err := s.Store.GraphVersion()
		if err != nil {
			return err
		}
		if _, err := s.Store.RecordGraphGeneration(store.GraphRebuild{
			ReachRebuilt: true, Incremental: true, Duration: elapsed,
			Nodes: version.Nodes, Edges: version.Edges,
		}); err != nil {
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
	if s.AdvisoryMaxAge <= 0 {
		return false
	}
	return since >= s.AdvisoryMaxAge
}

// refreshAdvisories brings the advisory set up to date with the packages just discovered.
//
// A failure is recorded and the cycle continues. Advisories enrich the graph; they are not what
// the crawl is for, and a GitHub outage or an exhausted rate limit must not stop dependencies
// being analyzed.
func (s *Supervisor) refreshAdvisories(ctx context.Context) {
	if s.Advisor == nil {
		return
	}
	n, err := s.Advisor(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.fail("refreshing advisories", err)
		return
	}
	// Recorded even when nothing came back: the question was asked, and asking again immediately
	// would spend the rate limit to be told the same thing.
	s.LastAdvisoryAt = s.now()
	if n > 0 {
		s.logf("refreshed %d advisories for the packages now in the graph", n)
	}
}

// reobserve returns analyzed dependencies whose commit's declarations are not known to the queue,
// one claim's worth at a time, so the crawl analyzes those commits again.
//
// Claimable work rather than freshness: until a commit is observed, a walk through it can miss a
// route it declares and a submission reading it is refused. That is a gap in what is known, and
// freshness waits on every gap being closed.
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
// again closes a gap in coverage, which is the first stage's work, not freshness.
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

// freshnessDue reports whether the objective has reached its third stage.
//
// Gated on completeness rather than on a momentarily empty queue: `drained` means nothing is
// claimable *right now*, which is transiently true while work waits on a retry, and freshness
// must not spend a probe while anything at any depth has never been analyzed.
// A row stuck past the attempt ceiling is settled for now, so it cannot hold freshness off.
func freshnessDue(progress []store.DepthProgress) bool {
	_, outstanding := store.ShallowestIncomplete(progress)
	return !outstanding
}

// waitFor sleeps until there is work, rather than polling a queue whose next item is hours away.
func (s *Supervisor) waitFor(next time.Time, pending bool) time.Duration {
	if !pending {
		return s.interval()
	}
	until := next.Sub(s.now())
	if until <= 0 {
		return 0
	}
	if until > s.interval() {
		return s.interval()
	}
	return until
}
