package expand

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/graph"
	"github.com/advanced-security/codeql-abom/internal/ingest"
	"github.com/advanced-security/codeql-abom/internal/lockfile"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// Fetcher materializes a repository's source tree.
type Fetcher interface {
	Fetch(ctx context.Context, dest, owner, repo, ref string) (Tree, error)
}

// SparseFilter reports the paths a fetcher takes, for a fetcher that takes only some of them.
//
// Part of a cached tree's identity, because a tree fetched under one filter cannot answer a
// request under a wider one: the files are simply not there, and nothing downstream can tell
// that apart from a repository that does not contain them.
type SparseFilter interface {
	SparsePatterns() []string
}

// Builder creates a CodeQL database from a source tree.
type Builder interface {
	CreateDatabase(ctx context.Context, srcDir, dbDir, language string) error
}

// QueryRunner evaluates queries against a database.
//
// The whole set at once rather than one at a time: the cost of a query is dominated by the
// process around it, not by the evaluation, so a lane of three costs three times the setup and
// once the answer.
type QueryRunner interface {
	// RunQueries returns the BQRS each query wrote, keyed by the query path asked for.
	RunQueries(ctx context.Context, dbPath string, queryPaths []string) (map[string]string, error)
}

// Analyzer evaluates findings-shaped queries against a database, writing SARIF.
//
// This is the second lane. `database analyze` is the only way to run a `@kind problem` query,
// and the rule id it reports is the only thing in ABOM that carries a security verdict.
type Analyzer interface {
	AnalyzeQueries(ctx context.Context, dbPath string, targets []string, sarifPath string) error
}

// Decoder converts BQRS into the JSON the ingester consumes.
type Decoder func(ctx context.Context, bqrsPath, jsonPath string) error

// Options configures one expansion round.
type Options struct {
	QueryPath string
	QueryID   string
	// Suite names a query suite to run instead of QueryPath. The set of queries ABOM runs is
	// meant to grow, so what runs is read from the suite at run time rather than compiled in.
	Suite   string
	WorkDir string
	// Limit caps how many queued dependencies a round holds claimed at once; a round with a budget
	// holds at least one a slot.
	Limit       int
	Concurrency int
	// Round is how long a round keeps claiming as slots free, and what its own work discovers, before
	// it settles and is measured. Zero claims once.
	Round time.Duration
	// KeepArtifacts retains checkouts and databases for debugging.
	KeepArtifacts bool
}

// Stats summarizes a round.
type Stats struct {
	// Processed counts analyses, not repositories: a repository reached at three references is
	// three databases and three sets of results.
	Processed int
	// Skipped counts repositories the ledger already had on record, settled without analysis.
	Skipped     int
	Items       int
	Failed      int
	Unavailable int
	// Nothing counts starting points read in full with nothing to analyze.
	Nothing    int
	Discovered int
	Edges      int
	// Reused counts trees served from the checkout cache: a clone this round did not pay for.
	// Not a skip — every one of these was analyzed or settled on the ledger's say-so.
	Reused int
	// Fetched counts the clones this round paid for here. Measured at the clone rather than
	// inferred from Processed, which counts neither the fetch a settled unit still made nor the
	// one a cache hit avoided.
	Fetched int
	// TreeReads counts the listings this round read to recognize a commit's content without a
	// clone, each one a request against GitHub's API whether or not it settled anything.
	TreeReads int
	// Built counts the databases CodeQL built here for this round: never one code scanning
	// supplied or the database cache held.
	Built int
	// Remote counts the repositories handed to workers, each fetched and built there, so neither
	// Fetched nor Built counts them.
	Remote int
	// CodeScanning is what code scanning supplied this round, and why it did not supply the rest.
	CodeScanning ReuseCounts
}

// Expander turns queued dependencies into graph data and queues what they reveal.
//
// Work is claimed and settled per repository rather than per dependency, because the clone and
// the database build are the expensive steps and several actions often share one repository.
type Expander struct {
	// Remote runs each batch's fetch and CodeQL work elsewhere; nil runs it in this process.
	Remote       RemoteRunner
	Queue        store.Frontier
	Store        store.Backend
	Ingester     *ingest.Ingester
	Writer       store.GraphWriter
	Fetcher      Fetcher
	SourcePolicy *sourcepolicy.Policy
	// Probe resolves a reference without fetching it, so outstanding work is known before a clone. Nil fetches first.
	Probe RefProbe
	// Trees lists a commit's tree without fetching it, so content already analyzed settles without a clone. Nil clones.
	Trees   TreeReader
	Builder Builder
	CodeQL  QueryRunner
	Decode  Decoder
	// Cache retains fetched trees by commit across references and rounds. Nil fetches each reference and discards it.
	Cache *CheckoutCache
	// Databases retains built databases so a query can later run across the corpus. Nil deletes each after its unit.
	Databases *DatabaseCache
	// CodeScanning stands in for builds, and an owned repository's findings lane, where it holds ABOM's own result.
	CodeScanning CodeScanning
	// CodeScanningOff says why CodeScanning is nil where the operator turned it off.
	CodeScanningOff string
	// Resolver expands Options.Suite. Only needed when a suite is used.
	Resolver Resolver
	// Analyzer runs the findings lane. Only needed when a suite holds findings-shaped queries.
	Analyzer Analyzer
	// Pace is the fetching pool clones draw on; nil means unlimited.
	Pace *work.TokenPool
	// Capacity is the analysis pool each repository's preparation spends worker-seconds from.
	Capacity *work.TokenPool
	OnEvent  func(work.Event)
	// Install installs what the operator's pack depends on wherever it has no lock, for a round
	// over a suite drawn from it: a tier can be bound to that suite before anybody has pressed
	// Test. Nil installs nothing.
	Install func(context.Context) error

	// digests remembers each pack's content hash for the life of a round. A pack cannot change
	// while the round that resolved it is running.
	digests runner.DigestCache

	// Walks are the owned closure and the supply chain each round takes once and each settle extends.
	// Nil walks the store.
	Walks     *graph.Walks
	walksOnce sync.Once

	// standing is the pool a round's work runs in, if one stands.
	standing  *standing
	standingM sync.Mutex
	// budget is when a round's budget is spent; nil reads the clock.
	budget func(time.Duration) <-chan time.Time
	// claimingPaused has every round claim nothing more, while what it holds runs on.
	claimingPaused atomic.Bool
	// fetches counts clones across every worker, so a round can report what it spent.
	fetches atomic.Int64
	// treeReads counts tree listings the same way.
	treeReads atomic.Int64
	// builds counts the databases a round's analyses built, where CodeQL built them.
	builds atomic.Int64
	// remotes counts the analyses handed to workers.
	remotes atomic.Int64
	// reuse counts what code scanning supplied to the crawl's rounds, and why not, the same way.
	reuse reuseCounter
	// configs remembers briefly what each configuration file said, shared by every repository naming it.
	configs configMemo
}

// batch is the set of queued dependencies answered by analyzing one repository at one reference.
type batch struct {
	owner string
	repo  string
	// ref is what gets checked out. Two references of one repository are two batches: they are
	// different trees, and analyzing them together would produce one answer for both.
	ref   string
	items []store.Item
	// depth is the shallowest depth among the items, and what discoveries are measured from.
	depth int
}

// revision is the exact tree a round's results describe, and what every ledger row is attributed
// to. The requested ref and the one actually analyzed are both kept: a moving ref resolves to a
// commit, and losing which ref was asked for makes a re-analysis look like a different dependency.
type revision struct {
	repository string
	commit     string
	ref        string
	analyzed   string
	// filter is the checkout filter the tree was fetched under. A commit names a repository's
	// state; only the commit and the filter together name the files the extractor saw.
	filter string
}

func (b batch) revision(p work.Prepared, filter string) revision {
	return revision{
		repository: b.full(), commit: p.Commit, ref: b.ref, analyzed: p.AnalyzedRef,
		filter: filter,
	}
}

func (b batch) full() string { return b.owner + "/" + b.repo }

// database names the CodeQL database a round's results came from.
//
// The same four fields the run key hashes, deliberately: one definition of "which database", or
// the cache and the ledger drift into disagreeing about what has already been analyzed.
func (at revision) database() store.DatabaseIdentity {
	return store.DatabaseIdentity{
		Repository:   at.repository,
		Commit:       at.commit,
		SourceFilter: at.filter,
		Mode:         store.AnalysisModeRegular,
	}
}

// key distinguishes work; full() names the repository. A batch is claimed, directoried and
// consumed by key, while the ledger and the graph are keyed by the repository.
func (b batch) key() string {
	if b.ref == "" {
		return b.full()
	}
	return b.full() + "@" + b.ref
}

// scopeNotDecided is a round refused because the declaration on record does not verify: every tier
// is read from ownership, so working on would analyze your repositories as somebody
// else's dependencies.
type scopeNotDecided struct{ Verdict store.ScopeVerdict }

func (e *scopeNotDecided) Error() string {
	return "the declared scope is not confirmed, so nothing is claimed: " + e.Verdict.Reason
}

func (e *Expander) scopeDecided() error {
	verdict, err := e.Store.ScopeVerdict()
	if err != nil {
		return err
	}
	if verdict.Undecided() {
		return &scopeNotDecided{Verdict: verdict}
	}
	return nil
}

// Run claims a round of work, analyzes it, and enqueues what it discovers.
func (e *Expander) Run(ctx context.Context, opts Options) (Stats, error) {
	if opts.WorkDir == "" {
		return Stats{}, fmt.Errorf("expand: WorkDir is required")
	}
	if err := e.scopeDecided(); err != nil {
		settled, _ := e.Settle(ctx)
		return settled, err
	}
	if err := e.walks().Refresh(); err != nil {
		return Stats{}, fmt.Errorf("walking the owned closure: %w", err)
	}
	return e.stand(ctx, opts)
}

type expanderCounts struct {
	reused       int64
	fetched      int64
	treeReads    int64
	built        int64
	remote       int64
	codeScanning ReuseCounts
}

func (e *Expander) trimBetweenRounds() {
	// Between rounds, where nothing is reading a cached tree. A round evicting an entry a unit
	// is analyzing would take the source out from under a database build.
	if _, err := e.Cache.Trim(); err != nil {
		// The crawl is what matters; a cache that cannot be tidied costs disk, not results.
		e.report("checkout-cache", "trimming the checkout cache", err)
	}
	if _, err := e.trimDatabases(); err != nil {
		e.report("database-cache", "trimming the database cache", err)
	}
}

func (e *Expander) roundCounts() expanderCounts {
	return expanderCounts{
		reused: e.Cache.Hits(), fetched: e.fetches.Load(), treeReads: e.treeReads.Load(),
		built: e.builds.Load(), remote: e.remotes.Load(), codeScanning: e.ReuseCounts(),
	}
}

func (e *Expander) checkedPlans(ctx context.Context, opts Options) (map[string]tierPlan, error) {
	plans, err := e.plansByTier(ctx, opts)
	if err != nil {
		return nil, err
	}
	// A binding that names findings queries with nothing able to run them is the defect this
	// lane exists to fix, so it fails loudly here rather than quietly producing no findings.
	for tier, p := range plans {
		if len(p.findings) > 0 && e.Analyzer == nil {
			return nil, fmt.Errorf(
				"expand: %s is bound to %d findings queries but no Analyzer is configured",
				tier, len(p.findings))
		}
	}
	return plans, nil
}

// round is what one round holds claimed: each job's batch and the plan of the tier it was claimed in,
// and how many dependencies are claimed and not yet settled. The feeder adds to it while the pool's
// workers read it.
type round struct {
	mu    sync.Mutex
	byJob map[work.Job]batch
	// plans are what a claim made now is planned under; bound is the plan each held job was claimed
	// under, which it keeps whatever a later round reads.
	plans  map[string]tierPlan
	bound  map[work.Job]tierPlan
	held   int
	claims int
	// freed is signaled when a job settles, which frees a slot and may have queued what it discovered.
	freed chan struct{}

	// tally is what settled since the round's statistics were last taken, written as each job settles.
	tally sync.Mutex
	stats Stats
	// done and rows are what the pool consumed: Processed and Edges once the ledger's skips are taken out.
	done, rows int
	settled    bool
}

func newRound(plans map[string]tierPlan) *round {
	return &round{byJob: map[work.Job]batch{}, plans: plans, bound: map[work.Job]tierPlan{}, freed: make(chan struct{}, 1)}
}

// batch resolves the batch a job names, and the plan it was claimed under.
//
// A miss fails rather than yield the zero batch, under which analysis would be filed as "/" and its work lost.
func (r *round) batch(job work.Job) (batch, tierPlan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byJob[job]
	if !ok {
		return batch{}, tierPlan{}, fmt.Errorf("expand: no batch claimed for %q", job.Repository)
	}
	return b, r.bound[job], nil
}

// take answers what settled since it was last taken, measured against the expander's counters as they
// were then; a round that claimed and settled nothing answers nothing, since what moved the counters
// meanwhile was not its work.
func (r *round) take(e *Expander, since *expanderCounts) Stats {
	// Whole under the tally, since a round's stand and a Settle can both take: read apart, the later
	// reading would be counted from a since the earlier had not yet moved, and counted twice.
	r.tally.Lock()
	now := e.roundCounts()
	stats, done, rows, settled := r.stats, r.done, r.rows, r.settled
	r.stats, r.done, r.rows, r.settled = Stats{}, 0, 0, false
	stats.Reused = int(now.reused - since.reused)
	stats.Fetched = int(now.fetched - since.fetched)
	stats.TreeReads = int(now.treeReads - since.treeReads)
	stats.Built = int(now.built - since.built)
	stats.Remote = int(now.remote - since.remote)
	stats.CodeScanning = now.codeScanning.since(since.codeScanning)
	*since = now
	r.tally.Unlock()
	r.mu.Lock()
	claimed := r.claims > 0
	r.mu.Unlock()
	if !claimed && !settled {
		return Stats{}
	}
	stats.Processed = done - stats.Skipped
	stats.Edges = rows
	return stats
}

func (r *round) holding() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

// release settles a job's claim, after its results were written.
func (r *round) release(job work.Job) {
	r.mu.Lock()
	if b, ok := r.byJob[job]; ok {
		r.held -= len(b.items)
		delete(r.byJob, job)
		delete(r.bound, job)
	}
	r.mu.Unlock()
	signal(r.freed)
}

// dispatch records what was claimed and hands each repository's batch to the pool.
func (e *Expander) dispatch(ctx context.Context, r *round, claimed []store.Item, jobs chan<- work.Job) error {
	if len(claimed) == 0 {
		return nil
	}
	batches := groupByRepository(claimed)
	// Read as it is claimed: ownership decides a batch's tier and does not change while it runs.
	names := make([]string, 0, len(batches))
	for _, b := range batches {
		names = append(names, b.owner+"/"+b.repo)
	}
	owned, err := e.Store.OwnedAmong(names)
	if err != nil {
		return err
	}
	lowered := make(map[string]bool, len(owned))
	for name, yes := range owned {
		lowered[strings.ToLower(name)] = yes
	}
	r.mu.Lock()
	r.claims++
	pending := make([]work.Job, 0, len(batches))
	for _, b := range batches {
		job := work.Job{Repository: b.key(), Claim: r.claims}
		r.byJob[job] = b
		r.bound[job] = r.plans[tierOf(b, lowered)]
		r.held += len(b.items)
		pending = append(pending, job)
	}
	r.mu.Unlock()
	for _, job := range pending {
		select {
		case jobs <- job:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func (e *Expander) pool(opts Options, r *round) *work.Pool {
	return &work.Pool{
		Name:        work.PoolAnalysis,
		Concurrency: opts.Concurrency,
		Capacity:    e.Capacity,
		Prepare: func(ctx context.Context, job work.Job) (work.Prepared, error) {
			b, planned, err := r.batch(job)
			if err != nil {
				return work.Prepared{}, err
			}
			// What the job's stages took is the trace of each row it settles, if one is kept.
			subjects := make([]string, 0, len(b.items))
			for _, it := range b.items {
				subjects = append(subjects, it.Key().Subject())
			}
			telemetry.Follow(ctx, subjects...)
			prepared, err := e.prepare(ctx, b, opts, planned)
			// The claim, which tells this job from another of the same repository, is the round's.
			prepared.Job = job
			return prepared, err
		},
		Consume: func(ctx context.Context, p work.Prepared) (int, error) {
			b, planned, err := r.batch(p.Job)
			if err != nil {
				return 0, err
			}
			// Counted as consumed in the same hold, so no round is taken between a settle's counts.
			r.tally.Lock()
			defer r.tally.Unlock()
			rows, err := e.consume(ctx, b, p, opts, planned, &r.stats)
			if err == nil {
				r.done++
				r.rows += rows
			}
			return rows, err
		},
		OnEvent: func(ev work.Event) {
			r.tally.Lock()
			if ev.Kind == work.EventFailed {
				b, _, _ := r.batch(ev.Job)
				e.settleFailure(b, ev.Err, &r.stats)
			}
			r.settled = true
			r.tally.Unlock()
			if e.OnEvent != nil {
				e.OnEvent(ev)
			}
			r.release(ev.Job)
		},
	}
}

// groupByRepository collapses claimed dependencies onto the repositories that answer them.
func groupByRepository(items []store.Item) []batch {
	order := []string{}
	seen := map[string]*batch{}
	for _, it := range items {
		if it.Owner == "" || it.Repo == "" {
			continue
		}
		key := it.Owner + "/" + it.Repo + "@" + it.Ref
		b, ok := seen[key]
		if !ok {
			b = &batch{owner: it.Owner, repo: it.Repo, ref: it.Ref, depth: it.Depth}
			seen[key] = b
			order = append(order, key)
		}
		if it.Depth < b.depth {
			b.depth = it.Depth
		}
		b.items = append(b.items, it)
	}

	out := make([]batch, 0, len(order))
	for _, key := range order {
		out = append(out, *seen[key])
	}
	return out
}

// pending is the part of a plan that is not yet on record for one database.
type pending struct {
	bqrs     []plannedQuery
	findings bool
}

func (p pending) empty() bool { return len(p.bqrs) == 0 && !p.findings }

// without names the lanes p holds that sent does not.
func (p pending) without(sent pending) []string {
	var out []string
	for _, q := range p.bqrs {
		if !slices.ContainsFunc(sent.bqrs, func(s plannedQuery) bool { return s.id == q.id }) {
			out = append(out, q.id)
		}
	}
	if p.findings && !sent.findings {
		out = append(out, "the findings lane")
	}
	return out
}

// pendingWork reports which lanes still have something to prove against this exact database.
//
// Per lane rather than per repository, because the lanes come from different packs with different
// digests and nothing about running one requires running the other, and the lanes cost far more
// than the database build.
//
// An unknown commit leaves everything outstanding: an empty one would collide with every other
// unknown, so it can never be treated as a match.
//
// The digest is the same argument one level down. A release moves a tag over a rebuilt `dist/`
// and touches nothing the extractor reads, so the commit is new but the database is not; where
// the content is known to match, an earlier commit's run answers for this one. Every other part
// of the run identity still has to match, and nothing is written for the new commit — the run
// stays recorded where it happened.
func (e *Expander) pendingWork(
	planned tierPlan, repository, commit, digest string,
) (pending, error) {
	if commit == "" {
		return pending{bqrs: planned.bqrs, findings: len(planned.findings) > 0}, nil
	}

	done := func(q store.QueryRun) (bool, error) {
		ran, err := e.Store.QueryRunExists(q)
		if err != nil || ran {
			return ran, err
		}
		return e.Store.QueryRunExistsForContent(q, digest)
	}
	// An edges run stands for its commit only once its sightings say what that commit declared.
	edgesDone := func(q store.QueryRun) (bool, error) {
		ran, err := e.Store.EdgeRunExists(q)
		if err != nil || ran {
			return ran, err
		}
		return e.Store.EdgeRunExistsForContent(q, digest)
	}

	var out pending
	// No ref: this asks whether the evaluation is on record, and the ref is not part of a run's
	// identity. Putting one here would make the skip miss whenever a second reference reached
	// content already analyzed, which is the case it exists for.
	at := revision{repository: repository, commit: commit, filter: e.sourceFilter()}
	for _, q := range planned.bqrs {
		check := done
		if q.shape == ingest.ShapeEdges {
			check = edgesDone
		}
		ran, err := check(planned.queryRun(q.id, at))
		if err != nil {
			return pending{}, err
		}
		if !ran {
			out.bqrs = append(out.bqrs, q)
		}
	}
	if len(planned.findings) > 0 {
		ran, err := done(planned.findingsRun(at))
		if err != nil {
			return pending{}, err
		}
		out.findings = !ran
	}
	return out, nil
}

// analyzedRef names the reference a checkout produced. Shared with the skip path, which settles
// without a checkout and still has to describe the reference the same way.
func analyzedRef(ref string) string {
	if ref == "" {
		return "HEAD"
	}
	return ref
}

func (e *Expander) prepare(
	ctx context.Context, b batch, opts Options, planned tierPlan,
) (work.Prepared, error) {
	// One directory per reference: two refs of a repository are two trees, and sharing a path
	// would have the second overwrite the first mid-round.
	dir := filepath.Join(opts.WorkDir, cacheName(b.full()))
	if b.ref != "" {
		dir += "@" + cacheName(b.ref)
	}
	src := filepath.Join(dir, "src")

	// Resolved once and carried, because the commit decides both whether anything is
	// outstanding and which tree answers the fetch.
	sha, resolved := e.commitWithoutFetching(ctx, b)
	settled, ok, lacking, err := e.settleWithoutFetching(ctx, b, planned, sha, resolved)
	if err != nil {
		return work.Prepared{}, err
	}
	if ok {
		return settled, nil
	}
	if e.Remote != nil {
		return e.prepareRemote(ctx, b, opts, planned, dir, lacking)
	}

	fetching := time.Now()
	tree, retained, err := e.materialize(ctx, b, src, sha, resolved)
	telemetry.Since(ctx, work.PoolAnalysis, telemetry.StageCheckout, fetching)
	if err != nil {
		return work.Prepared{}, err
	}

	// What the extractor would read, recorded whether or not this round goes on to analyze it:
	// the value of knowing it is that a later commit can be recognized as the same database.
	digest, err := CheckoutDigest(tree.Dir, sparsePatternsOf(e.Fetcher))
	if err != nil {
		return work.Prepared{}, err
	}
	// Asked of every batch that reaches here, including one whose tree came from the cache: the
	// bytes being on disk already says nothing about whether this pair has been analyzed.
	outstanding, err := e.recordObserved(b, planned, tree, scopedDigest(e.sourceFilter(), digest))
	if err != nil {
		return work.Prepared{}, err
	}
	if outstanding.empty() {
		discardTree(opts, tree, retained)
		return alreadyRecorded(b, tree.SHA, tree.Ref), nil
	}

	return e.analyzeTree(ctx, b, opts, planned, dir, tree, retained, outstanding)
}

// recordObserved records what a fetch of b found in tree, and answers the work still outstanding
// at its commit. The scoped digest is recorded whether or not the round goes on to analyze: knowing
// it lets a later commit be recognized as the same database. Lock coverage is read from the tree at
// the commit, never from the repository's current state, since a lock describes the revision it was
// committed with, and discovery reads what it selects when the batch settles.
func (e *Expander) recordObserved(b batch, planned tierPlan, tree Tree, digest string) (pending, error) {
	if digest != "" && tree.SHA != "" {
		if err := e.Store.RecordCommitContent(b.full(), tree.SHA, digest); err != nil {
			return pending{}, err
		}
	}
	if tree.SHA != "" && tree.Dir != "" {
		if err := e.recordLockCoverage(b.full(), tree); err != nil {
			return pending{}, err
		}
	}
	return e.pendingWork(planned, b.full(), tree.SHA, digest)
}

// alreadyRecorded settles b at commit with nothing new to ingest.
func alreadyRecorded(b batch, commit, ref string) work.Prepared {
	return work.Prepared{Job: work.Job{Repository: b.key()}, Commit: commit, AnalyzedRef: ref, AlreadyRecorded: true}
}

// materialize puts the batch's source on disk, reusing the tree already held for its commit.
//
// The commit is the identity, so a reference the cache has never seen still hits when it
// resolves to a commit that is held; and a reference that has moved misses, because it now
// names a different commit.
func (e *Expander) materialize(
	ctx context.Context, b batch, src, sha string, resolved bool,
) (Tree, bool, error) {
	if e.Cache == nil {
		tree, err := e.fetch(ctx, b, src)
		return tree, false, err
	}
	patterns := sparsePatternsOf(e.Fetcher)
	if resolved {
		// One clone per commit rather than one per reference: two references that resolve to
		// the same commit arrive here together, and the second waits for the first's fetch
		// instead of racing it.
		release := e.Cache.Hold(b.owner, b.repo, sha)
		if held, ok := e.Cache.Reuse(b.owner, b.repo, sha, patterns); ok {
			release()
			return Tree{Dir: held, Ref: analyzedRef(b.ref), SHA: sha}, true, nil
		}
		// The lock is carried into the fetch rather than released here, because promoting what
		// it clones is the other half of the work this commit is held for.
		return e.fetchAndRetain(ctx, b, src, patterns, sha, release)
	}
	return e.fetchAndRetain(ctx, b, src, patterns, "", nil)
}

// fetchAndRetain clones into staging and promotes the tree once its commit is known.
//
// Staged first because the fetch is what answers "which commit is this" for a reference nothing
// could resolve, and a tree under a commit's name has to be the whole tree. holding names the
// commit whose lock the caller already took, if any, and release frees it.
func (e *Expander) fetchAndRetain(
	ctx context.Context, b batch, src string, patterns []string, holding string, release func(),
) (Tree, bool, error) {
	// Whatever lock is held when this returns is the one released: the commit it is taken for
	// can change once the clone says which commit it actually is.
	defer func() {
		if release != nil {
			release()
		}
	}()
	staged, err := e.Cache.Stage()
	if err != nil {
		// A cache that cannot stage costs a re-clone next round, not this round's work.
		tree, err := e.fetch(ctx, b, src)
		return tree, false, err
	}
	// Owned from here: promotion renames this directory away, and every other way out has to
	// leave nothing behind. A staged fetch nothing promoted keeps a whole checkout, `.git` and
	// all, until the abandonment sweep a day later.
	defer os.RemoveAll(staged)

	tree, err := e.fetch(ctx, b, stagedTree(staged))
	if err != nil {
		return Tree{}, false, err
	}

	// Which commit this is may only be known now: a reference nothing could resolve has no lock
	// yet, and one that moved between the probe and the clone holds the wrong commit's. Two
	// promotions of one commit running together can each find no entry, and the second replaces
	// the tree the first is already analyzing.
	if !strings.EqualFold(tree.SHA, holding) {
		if release != nil {
			// Released before the next is taken: a unit waiting on two commit locks at once can
			// wait on one another unit already holds while holding the one it wants.
			release()
		}
		release = e.Cache.Hold(b.owner, b.repo, tree.SHA)
		if held, ok := e.Cache.Reuse(b.owner, b.repo, tree.SHA, patterns); ok {
			tree.Dir = held
			return tree, true, nil
		}
	}

	held, err := e.Cache.Retain(staged, b.owner, b.repo, tree.SHA, patterns)
	if err != nil {
		// The clone succeeded, so the round proceeds from its own directory rather than paying
		// for the tree again; staging is not somewhere a unit can be left reading from.
		e.report(b.key(), "retaining a fetched tree", err)
		return e.moveOutOfStaging(ctx, b, staged, src, tree)
	}
	tree.Dir = held
	return tree, true, nil
}

// moveOutOfStaging puts a tree a promotion refused into the round's own directory, so the unit
// analyzes it where the round's cleanup can find it.
func (e *Expander) moveOutOfStaging(
	ctx context.Context, b batch, staged, src string, tree Tree,
) (Tree, bool, error) {
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		return Tree{}, false, fmt.Errorf("preparing %s: %w", filepath.Dir(src), err)
	}
	if err := os.RemoveAll(src); err != nil {
		return Tree{}, false, fmt.Errorf("clearing %s: %w", src, err)
	}
	if err := os.Rename(stagedTree(staged), src); err != nil {
		// A cache on another filesystem cannot be renamed out of, and a copy of a checkout is
		// no cheaper than the clone that produced it.
		fetched, err := e.fetch(ctx, b, src)
		return fetched, false, err
	}
	tree.Dir = src
	return tree, false, nil
}

// fetch clones one reference once the source policy admits it, paying the rate limit that a cache hit
// does not.
func (e *Expander) fetch(ctx context.Context, b batch, dest string) (Tree, error) {
	if _, err := e.admit(ctx, b.full()); err != nil {
		return Tree{}, err
	}
	return e.fetchWith(ctx, e.Fetcher, b, dest)
}

func (e *Expander) fetchWith(ctx context.Context, f Fetcher, b batch, dest string) (Tree, error) {
	if err := e.Pace.Take(ctx); err != nil {
		return Tree{}, err
	}
	e.fetches.Add(1)
	return f.Fetch(ctx, dest, b.owner, b.repo, b.ref)
}

// discardTree removes a checkout the cache is not holding.
//
// A retained tree outlives the unit that fetched it, which is the point of retaining it.
// KeepArtifacts is a separate question about the database and the results this round produced.
func discardTree(opts Options, tree Tree, retained bool) {
	if retained || opts.KeepArtifacts || tree.Dir == "" {
		return
	}
	os.RemoveAll(tree.Dir)
}

// sparsePatternsOf reports the filter a fetcher applies, or none when it does not narrow the
// tree. Part of a cached tree's identity: a tree fetched under narrower patterns is missing
// files, and downstream that is indistinguishable from a repository that does not have them.
func sparsePatternsOf(f Fetcher) []string {
	filter, ok := f.(SparseFilter)
	if !ok {
		return nil
	}
	return filter.SparsePatterns()
}

// filterID names a pattern set in something short enough to be a path segment and stable enough
// to be an identity.
//
// Fetching nothing in particular is a filter too, with an id of its own: "no patterns" is what a
// whole-repository fetch means, and it has to be told apart from a narrowed one rather than read
// as an absence that matches anything.
func filterID(patterns []string) string {
	h := sha256.New()
	for _, p := range patterns {
		// Length-prefixed, so no two different pattern sets can concatenate to the same bytes.
		fmt.Fprintf(h, "%d:%s\x00", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// sourceFilter names the filter this round fetches under, for the identities that have to move
// when it does.
func (e *Expander) sourceFilter() string { return filterID(sparsePatternsOf(e.Fetcher)) }

// scopedDigest labels a content hash with the filter that produced it.
//
// The hash covers the files that were fetched, and says nothing about the ones that were not, so
// two filters over one commit can hash the same tree and mean different things. Labeling makes
// the stored value self-describing: a reader asking under a different filter sees a digest that
// is not its own instead of a match it did not earn.
func scopedDigest(filter, digest string) string {
	if digest == "" {
		return ""
	}
	return filter + ":" + digest
}

// digestUnderFilter reports a recorded digest if this round's filter is the one that produced it,
// and nothing otherwise. Nothing is the truthful answer: the content under the current filter has
// not been measured at that commit, and an unmeasured tree must not settle anything.
func digestUnderFilter(recorded, filter string) string {
	if recorded == "" || !strings.HasPrefix(recorded, filter+":") {
		return ""
	}
	return recorded
}

// settleWithoutFetching answers a batch that needs no checkout, reporting whether it did.
//
// Before the clone, not after: the ledger only needs the commit, and a reference resolves
// remotely for a fraction of what fetching it costs. A tier requeue puts back everything
// including what is already current, and those are settled here without a checkout.
func (e *Expander) settleWithoutFetching(
	ctx context.Context, b batch, planned tierPlan, sha string, resolved bool,
) (work.Prepared, bool, *pending, error) {
	if !resolved {
		return work.Prepared{}, false, nil, nil
	}
	// A commit seen before has its content on record, so the equivalence is available here
	// too. A commit never seen has none, and its listing may say what it holds. Neither has one
	// recorded under a filter this round no longer uses: the files it did not fetch are exactly
	// what settling here would decline to look at.
	recorded, _, err := e.Store.CommitContentDigest(b.full(), sha)
	if err != nil {
		return work.Prepared{}, false, nil, err
	}
	digest := digestUnderFilter(recorded, e.sourceFilter())
	listed := false
	if digest == "" {
		if digest, err = e.listedDigest(ctx, b, sha); err != nil {
			return work.Prepared{}, false, nil, err
		}
		listed = digest != ""
	}
	outstanding, err := e.pendingWork(planned, b.full(), sha, digest)
	if err != nil {
		return work.Prepared{}, false, nil, err
	}
	if !outstanding.empty() {
		return work.Prepared{}, false, &outstanding, nil
	}
	// A database whose analyzed refs have no pending work never fetches again, and an upgrade or
	// a tier requeue is exactly that case. Absence of rows means nobody looked, which is a
	// different fact from "no lockfile", so the commit is read once to say which.
	covered, err := e.lockCovered(b.full(), sha, digest)
	if err != nil {
		return work.Prepared{}, false, nil, err
	}
	if !covered {
		// Resolved, with every lane on record: only the lock is read, which a fetch alone answers.
		return work.Prepared{}, false, &pending{}, nil
	}
	// Recorded only once it settles: the listing is the commit's measured content, and the walks
	// read an identical commit's sightings for it from here on.
	if listed {
		if err := e.Store.RecordCommitContent(b.full(), sha, digest); err != nil {
			return work.Prepared{}, false, nil, err
		}
	}
	return alreadyRecorded(b, sha, analyzedRef(b.ref)), true, nil, nil
}

// listedDigest says what a never-fetched commit holds by reading its tree listing, or nothing.
//
// Read only where it could match: the digest is computable from a listing in one scheme alone,
// and a repository with no commit recorded in that scheme under this filter has nothing it could
// equal. A listing that cannot be read, or that GitHub cut short, is unknown, and unknown settles
// nothing; the clone it would have saved goes ahead.
func (e *Expander) listedDigest(ctx context.Context, b batch, sha string) (string, error) {
	if e.Trees == nil {
		return "", nil
	}
	filter := e.sourceFilter()
	comparable, err := e.Store.HasCommitContentLabeled(b.full(), scopedDigest(filter, treeScheme+":"), sha)
	if err != nil || !comparable {
		return "", err
	}
	if err := e.Pace.Wait(ctx); err != nil {
		return "", err
	}
	e.treeReads.Add(1)
	listing, err := e.Trees.ReadTree(ctx, b.owner, b.repo, sha)
	if err != nil {
		e.report(b.key(), "listing the tree at "+sha, err)
		return "", nil
	}
	return scopedDigest(filter, ListingDigest(listing, sparsePatternsOf(e.Fetcher))), nil
}

// lockCovered reports whether a commit's lock has been read, carrying the reading of an identical
// commit where the digest vouches for everything the lock reader reads.
//
// Lock coverage is read from a checkout, so settling here is the one path that can skip it
// indefinitely. A digest in the listing scheme covers links as well as files, so where its filter
// takes the whole directory the reader reads, two identical digests are two identical readings.
// Anywhere else the commit is read once from a checkout to say what its lock holds.
func (e *Expander) lockCovered(repository, sha, digest string) (bool, error) {
	covered, err := e.Store.HasLockCoverage(repository, sha, lockfile.Reader)
	if err != nil || covered {
		return covered, err
	}
	filter := e.sourceFilter()
	if !strings.HasPrefix(digest, scopedDigest(filter, treeScheme+":")) ||
		!parseFilter(sparsePatternsOf(e.Fetcher)).coversDirectory(lockDirectory) {
		return false, nil
	}
	return e.Store.CarryLockReading(repository, sha, digest, lockfile.Reader)
}

// analyzeTree builds the database for a checkout and runs everything the tier still wants.
func (e *Expander) analyzeTree(
	ctx context.Context, b batch, opts Options, planned tierPlan,
	dir string, tree Tree, retained bool, outstanding pending,
) (work.Prepared, error) {
	dbDir := filepath.Join(dir, "db")
	// A tree served from the cache means nothing has created the round's directory, and the
	// results written below it are what the serialized phase reads.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return work.Prepared{}, fmt.Errorf("creating %s: %w", dir, err)
	}
	id := store.DatabaseIdentity{
		Repository:   b.full(),
		Commit:       tree.SHA,
		SourceFilter: e.sourceFilter(),
		Mode:         store.AnalysisModeRegular,
	}
	building := time.Now()
	dbDir, staged, source, err := e.databaseFor(ctx, id, dbDir, tree, planned.cliVersion, &e.reuse)
	telemetry.Since(ctx, work.PoolAnalysis, telemetry.StageDatabase, building)
	if err != nil {
		return work.Prepared{}, err
	}
	if source == dbBuilt {
		e.builds.Add(1)
	}
	reused := source == dbHeld

	evaluating := time.Now()
	jsonPath, edgesID, extra, err := e.runQueries(ctx, dbDir, dir, outstanding.bqrs)
	telemetry.Since(ctx, work.PoolAnalysis, telemetry.StageEvaluate, evaluating)
	if err != nil {
		return work.Prepared{}, err
	}

	// The findings lane runs against the same database, before it is removed below.
	var sarifPath string
	var taken takenAnalysis
	if outstanding.findings {
		analyzing := time.Now()
		sarifPath, taken, err = e.evaluateFindings(ctx, b.full(), tree.SHA, dbDir, planned, filepath.Join(dir, "findings.sarif"))
		telemetry.Since(ctx, work.PoolAnalysis, telemetry.StageFindings, analyzing)
		if err != nil {
			return work.Prepared{}, err
		}
	}

	// The checkout and database are the bulk of the disk cost and are finished with here, so
	// they go before the serialized phase rather than after it.
	discardTree(opts, tree, retained)
	held, bytes, err := e.keepDatabase(staged, dbDir, id, opts, reused)
	if err != nil {
		return work.Prepared{}, err
	}
	return work.Prepared{
		Job:            work.Job{Repository: b.key()},
		ResultPath:     jsonPath,
		ResultQueryID:  edgesID,
		SarifPath:      sarifPath,
		TakenSarifPath: taken.path,
		TakenFrom:      taken.from,
		Extra:          extra,
		Commit:         tree.SHA,
		AnalyzedRef:    tree.Ref,
		DatabasePath:   held,
		DatabaseBytes:  bytes,
		DatabaseReused: reused,
	}, nil
}

// dbSource is where a round's database came from.
type dbSource int

const (
	dbBuilt dbSource = iota
	// dbHeld was retained by the database cache.
	dbHeld
	// dbDownloaded is code scanning's, admitted as the database a build would have produced.
	dbDownloaded
)

// databaseFor produces the database to analyze: the cache's, else code scanning's where a build would match it, else a build.
//
// Reuse skips extraction, never analysis: whether a query still has to run is the ledger's call,
// and a database being on disk says nothing about it. What code scanning answered is counted into
// counts, which is nil for an analysis run: a round reports only what it was itself given.
func (e *Expander) databaseFor(
	ctx context.Context, id store.DatabaseIdentity, roundDB string, tree Tree, cli string, counts *reuseCounter,
) (string, string, dbSource, error) {
	if held, ok := e.Databases.Reuse(id, cli); ok {
		return held, "", dbHeld, nil
	}
	// Built inside the cache when there is one, so promoting it is a rename rather than a copy
	// across filesystems.
	staged, dbDir := "", roundDB
	if e.Databases != nil {
		var err error
		staged, dbDir, err = e.Databases.Stage()
		if err != nil {
			return "", "", dbBuilt, err
		}
	}
	if e.downloadDatabase(ctx, id.Repository, tree, dbDir, cli, counts) {
		return dbDir, staged, dbDownloaded, nil
	}
	if err := e.Builder.CreateDatabase(ctx, tree.Dir, dbDir, "actions"); err != nil {
		// A build that refused leaves a staged directory the ceiling cannot see, because the
		// ceiling is computed from the rows naming promoted databases.
		e.Databases.DiscardStaged(staged)
		return "", "", dbBuilt, err
	}
	return dbDir, staged, dbBuilt, nil
}

// keepDatabase promotes a freshly built database, or removes it when nothing retains databases.
// It reports where the database was kept, which is empty when it was not kept at all.
func (e *Expander) keepDatabase(
	staged, dbDir string, id store.DatabaseIdentity, opts Options, reused bool,
) (string, int64, error) {
	if reused {
		return dbDir, 0, nil
	}
	if e.Databases == nil {
		// codeql refuses to write into an existing directory, which re-analysis would otherwise hit.
		if !opts.KeepArtifacts {
			os.RemoveAll(dbDir)
		}
		return "", 0, nil
	}
	return e.Databases.Retain(staged, id)
}

func (e *Expander) consume(
	ctx context.Context, b batch, p work.Prepared, opts Options, planned tierPlan, stats *Stats,
) (count int, result error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.AlreadyRecorded {
		stats.Skipped++
		if err := e.attachRefs(b, p, planned); err != nil {
			return 0, err
		}
		return 0, e.settle(b, p, opts, stats)
	}
	finish, recorded, err := e.beginReceipt(b, p, opts, planned)
	if err != nil {
		return 0, err
	}
	if recorded {
		p.AlreadyRecorded = true
		stats.Skipped++
		if err := e.attachRefs(b, p, planned); err != nil {
			return 0, err
		}
		return 0, e.settle(b, p, opts, stats)
	}
	complete := true
	if finish != nil {
		defer func() { result = errors.Join(result, finish(result == nil && complete)) }()
	}
	// The repository is being analyzed because something depends on it, not because it is
	// under review, so its own CI must not register as dependency pressure.
	if _, err := e.Store.InsertUpstreamRepository(b.full()); err != nil {
		return 0, err
	}

	// A suite decides which query supplied the edges, so the ledger records that query rather
	// than whatever --query-id happened to say. There may be none: a round that had only the
	// findings lane left to prove built a database and never ran an edges query.
	at := b.revision(p, e.sourceFilter())
	if err := e.recordDatabase(p, at, planned); err != nil {
		return 0, err
	}
	rows, edgesRun, err := e.ingestEdges(p, opts, planned, at)
	if err != nil {
		return 0, err
	}

	// Everything else the suite produced. A query that fails to ingest must not lose the
	// dependency edges already written for this repository, so these are reported and skipped
	// rather than aborting the round.
	for queryID, path := range p.Extra {
		err := e.ingestExtra(queryID, path, at, planned)
		complete = complete && err == nil
		e.report(at.repository, queryID, err)
	}

	if p.SarifPath != "" || p.TakenSarifPath != "" {
		err := e.ingestFindings(p, at, planned)
		complete = complete && err == nil
		e.report(at.repository, "findings", err)
	}

	if err := e.Writer.Flush(); err != nil {
		return 0, err
	}
	e.Writer.ResetLocal()
	if edgesRun > 0 {
		if err := e.Store.MarkSightedContent(edgesRun); err != nil {
			return 0, err
		}
	}

	return rows, e.settle(b, p, opts, stats)
}

// trimDatabases evicts retained databases, least recently used first, until the cache is inside
// its ceiling. It reports how many it dropped.
//
// The index goes first and the directory second. An interrupted trim then leaves a directory
// nothing refers to, which is reclaimable; the other order leaves a row naming a database that
// is gone, which is a hit nothing can serve.
func (e *Expander) trimDatabases() (int, error) {
	if e.Databases == nil {
		return 0, nil
	}
	// Abandoned builds first: they occupy disk the ceiling below cannot account for, so trimming
	// to a ceiling without reclaiming them frees less than it believes it has.
	reclaimed, err := e.Databases.ReclaimStaging()
	if err != nil {
		return reclaimed, err
	}
	if e.Databases.MaxBytes <= 0 {
		return reclaimed, nil
	}
	dropped, err := e.Store.EvictDatabasesOver(e.Databases.MaxBytes)
	if err != nil {
		return reclaimed, err
	}
	for _, d := range dropped {
		if err := e.Databases.Discard(d.Path); err != nil {
			return reclaimed + len(dropped), err
		}
	}
	return reclaimed + len(dropped), nil
}

// recordDatabase indexes the database a round's results came from, when one was retained.
//
// The directory is promoted first and indexed here, so an interrupted round leaves a directory
// nothing refers to rather than a row naming a build that never finished. Reuse only moves the
// row's recency: the size belongs to the build that measured it, and re-measuring a database on
// every hit would walk the whole corpus for nothing.
func (e *Expander) recordDatabase(p work.Prepared, at revision, planned tierPlan) error {
	if p.DatabasePath == "" {
		return nil
	}
	id := at.database()
	if p.DatabaseReused {
		return e.useHeld(id, p.DatabasePath, planned.cliVersion)
	}
	_, err := e.Store.RetainDatabase(store.RetainedDatabase{
		DatabaseIdentity: id,
		Path:             p.DatabasePath,
		Bytes:            p.DatabaseBytes,
		CLIVersion:       planned.cliVersion,
	})
	return err
}

// useHeld moves a held database's recency, and records one found on disk with no row: unrecorded,
// the ceiling cannot count it and the inventory keeps asking for a build.
func (e *Expander) useHeld(id store.DatabaseIdentity, path, cli string) error {
	recorded, err := e.Store.UseDatabase(id)
	if err != nil || recorded {
		return err
	}
	size, err := treeBytes(path)
	if err != nil {
		return err
	}
	_, err = e.Store.RetainDatabase(store.RetainedDatabase{
		DatabaseIdentity: id, Path: path, Bytes: size, CLIVersion: cli,
	})
	return err
}

// ingestEdges records the dependency edges one round produced, how many rows they were, and the
// run they are sighted under, which answers for its commit once they are flushed.
func (e *Expander) ingestEdges(
	p work.Prepared, opts Options, planned tierPlan, at revision,
) (int, int64, error) {
	if p.ResultPath == "" {
		return 0, 0, nil
	}
	queryID := p.ResultQueryID
	if queryID == "" {
		queryID = opts.QueryID
	}
	runID, err := e.Store.RecordQueryRun(planned.queryRun(queryID, at))
	if err != nil {
		return 0, 0, err
	}
	f, err := os.Open(p.ResultPath)
	if err != nil {
		return 0, 0, fmt.Errorf("opening results: %w", err)
	}
	defer f.Close()
	rows, err := e.Ingester.EdgesFromBQRS(f, ingest.Options{
		Repository: at.repository, QueryRunID: runID,
	})
	return rows, runID, err
}

// report surfaces a failure that must not abort the round, naming what failed.
func (e *Expander) report(repository, what string, err error) {
	if err == nil || e.OnEvent == nil {
		return
	}
	e.OnEvent(work.Event{
		Kind: work.EventFailed,
		Job:  work.Job{Repository: repository},
		Err:  fmt.Errorf("%s: %w", what, err),
	})
}

// settle enqueues what the repository revealed and takes its dependencies out of the queue.
//
// A skipped repository goes through this too. The ledger row is written before discoveries are
// enqueued, so a run interrupted between the two would otherwise skip on the next pass and never
// discover what it had already paid to find.
func (e *Expander) settle(b batch, p work.Prepared, opts Options, stats *Stats) error {
	discovered, err := e.enqueueDiscoveries(b, p.Commit)
	if err != nil {
		return err
	}
	stats.Discovered += discovered

	// The reference this batch checked out, not the default branch. Recording HEAD for a row
	// pinned to a SHA would make Resolution.Mutable() call an immutable reference movable.
	ref := b.ref
	if ref == "" {
		ref = store.HeadRef
	}
	res := store.Resolution{Ref: ref, SHA: p.Commit}
	for _, it := range b.items {
		if err := e.Queue.Complete(it.Key(), res); err != nil {
			return err
		}
		stats.Items++
	}

	if !opts.KeepArtifacts && p.ResultPath != "" {
		os.RemoveAll(filepath.Dir(p.ResultPath))
	}
	return nil
}

// enqueueDiscoveries queues what the repository names. analyzed is the commit this settle is
// about to record, so the lock read at it can answer before the frontier knows the commit.
func (e *Expander) enqueueDiscoveries(b batch, analyzed string) (int, error) {
	inside, err := e.walks().Settled(b.full())
	// Nothing owned reaches this repository, so what it names is somebody else's supply chain.
	if err != nil || !inside {
		return 0, err
	}
	items, err := discoveriesOf(e.Store, e.walks().Of, b.full(), b.depth, analyzed)
	if err != nil {
		return 0, err
	}
	return e.Queue.Enqueue(items)
}

// walks are the closure and supply chain the crawl's rounds take and its settles extend, walked from
// the store where none were given.
func (e *Expander) walks() *graph.Walks {
	e.walksOnce.Do(func() {
		if e.Walks == nil {
			e.Walks = &graph.Walks{Store: e.Store}
		}
	})
	return e.Walks
}

// ReclassifySupplyChain re-derives how every queued dependency is classified from the whole
// graph, and is what lets a tightened rule reach a corpus that is already built.
func ReclassifySupplyChain(s store.Backend, q store.Frontier) (int, error) {
	chain, err := (&graph.Builder{Store: s}).ClassifyDependencies()
	if err != nil {
		return 0, err
	}
	return q.Reclassify(chain)
}

// SweepDiscoveries re-applies the discovery rule to every repository already analyzed.
//
// enqueueDiscoveries runs only at the moment a repository is analyzed, so a change to what
// counts as a dependency reaches an existing database only when something is re-analyzed — and
// on a drained queue nothing ever is. Enqueue ignores what it already holds, so this settles to
// zero once the rule and the stored graph agree.
func SweepDiscoveries(s store.Backend, q store.Frontier) (int, error) {
	chain, err := (&graph.Builder{Store: s}).ClassifyDependencies()
	if err != nil {
		return 0, err
	}
	closure, err := (&graph.Builder{Store: s}).OwnedClosure()
	if err != nil {
		return 0, err
	}
	sources, err := s.DiscoverySources()
	if err != nil {
		return 0, err
	}

	added := 0
	for _, src := range sources {
		// The sweep re-applies the discovery rule to everything analyzed, which before the
		// boundary meant every repository in the table — including the 895 upstream ones nothing
		// owned reaches.
		if !closure.Contains(src.Repository) {
			continue
		}
		items, err := discoveriesOf(s, chain.Of, src.Repository, src.Depth, "")
		if err != nil {
			return added, err
		}
		n, err := q.Enqueue(items)
		if err != nil {
			return added, err
		}
		added += n
	}
	return added, nil
}

// discoveriesOf lists the external dependencies one analyzed repository names, classified by
// whether anything under review executes them.
//
// What contains a `uses:` is decided by CodeQL, not here: `AbomEdges.qll` emits
// `composite-step-uses-action` for a step inside a `runs:` block and `step-uses-action` for one
// inside a workflow job. Re-deriving that from file paths would reinvent the parser and get it
// wrong — an earlier gate required the container to be referenced from *another* repository,
// which dropped every composite action called only by its own repository's workflows, and with
// it dependencies that run whenever the organization uses the parent action.
//
// Classification is a whole-graph question and is answered by graph.ClassifyDependencies, not
// from the rows below: what this repository can see is whether it names a dependency, never
// whether anyone under review reaches the file that names it.
//
// A dependency a lock selects is also queued at the commit it selects, beside its declared ref
// rather than instead of it: every reader that describes the source as written is keyed on the
// declared ref, and an unlocked consumer of the same pin still runs what the tag names.
func discoveriesOf(
	s store.Backend, classify func(nodeKey string) (runtime, known bool), full string, depth int, analyzed string,
) ([]store.Item, error) {
	items, err := s.DependenciesToQueue(full)
	if err != nil {
		return nil, err
	}
	for i := range items {
		it := &items[i]
		fromKey(it)
		it.Depth = depth + 1
		it.DiscoveredFrom = full
		it.SupplyChain = store.SupplyChainBuild
		if runtime, _ := classify(it.NodeKey); runtime {
			it.SupplyChain = store.SupplyChainRuntime
		}
	}

	sort.Slice(items, func(i, j int) bool { return items[i].NodeKey < items[j].NodeKey })

	selected, err := s.LockSelectedDependencies(full, analyzed)
	if err != nil {
		return nil, err
	}
	for _, sel := range selected {
		it := store.Item{
			NodeKey: sel.NodeKey, Owner: sel.Owner, Repo: sel.Repo, Subpath: sel.Path,
			Ref: sel.Commit, Depth: depth + 1, DiscoveredFrom: full,
			SupplyChain: store.SupplyChainBuild,
		}
		if runtime, _ := classify(it.NodeKey); runtime {
			it.SupplyChain = store.SupplyChainRuntime
		}
		items = append(items, it)
	}
	return items, nil
}

// settleFailure decides whether a failed repository is worth trying again.
func (e *Expander) settleFailure(b batch, cause error, stats *Stats) {
	permanent := IsUnavailable(cause) || runner.IsNoSourceCode(cause)
	var nothing *NothingToAnalyze
	if errors.As(cause, &nothing) && slices.ContainsFunc(b.items, func(it store.Item) bool { return it.Depth == 0 }) {
		for _, it := range b.items {
			if it.Depth == 0 {
				_ = e.Queue.Nothing(it.Key(), nothing.Tree.Ref, nothing.Tree.SHA, nothing.Why)
				continue
			}
			_ = e.Queue.Unavailable(it.Key(), reasonOf(cause))
		}
		stats.Nothing++
		return
	}
	for _, it := range b.items {
		// Discarded deliberately. This runs from the failure path, where the caller is already
		// being told about `cause`; returning a second error here would replace the one that
		// explains what actually went wrong. An item whose state was not recorded stays claimed
		// and is retried on a later run.
		if permanent {
			_ = e.Queue.Unavailable(it.Key(), reasonOf(cause))
			continue
		}
		_ = e.Queue.Fail(it.Key(), reasonOf(cause))
	}
	if permanent {
		stats.Unavailable++
		return
	}
	stats.Failed++
}

// reasonOf is what a row keeps of a failure, bounded: what was being done, and how it ended.
func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	return audit.Clip(strings.TrimSpace(err.Error()), 300)
}
