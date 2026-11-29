package main

import (
	"flag"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
)

// register defines serve's discovery flags.
func (d *discoveryOptions) register(fs *flag.FlagSet) {
	d.registerShared(fs)
	fs.BoolVar(&d.autostart, "expand", false, "start discovery as soon as the server is up")
	fs.StringVar(&d.queryPath, "query", "", "single edges query to run instead of the stored per-tier suites")
	fs.StringVar(&d.suite, "expand-suite", "",
		"query suite to run against each database instead of a single query")
	fs.IntVar(&d.concurrency, "expand-concurrency", defaultConcurrency, "repositories analyzed at once")
	fs.IntVar(&d.threads, "expand-threads", 0,
		"threads per codeql invocation (0: share the machine between concurrent analyses)")
	fs.IntVar(&d.ramMB, "expand-ram", 0, "memory cap per codeql invocation in MB (0: codeql decides)")
	fs.IntVar(&d.limit, "expand-limit", 20,
		"dependencies held claimed at once; a round holds at least one for each repository analyzed at once")
	fs.DurationVar(&d.round, "expand-round", defaultRound,
		"how long a round claims work as analyses finish before it settles what it found and measures reach")
	fs.IntVar(&d.rateLimitPerHour, "rate-limit-per-hour", 0,
		"git requests an hour for fetching and probing, where Settings saved no rate (0: none)")
	fs.DurationVar(&d.interval, "expand-interval", supervisor.DefaultInterval,
		"longest a cycle waits before looking for work again")
	fs.DurationVar(&d.recheckTTL, "recheck-ttl", supervisor.DefaultRecheckTTL,
		"how old an analysis must be before its ref is probed for drift")
	fs.DurationVar(&d.lease, "expand-lease", supervisor.DefaultLease,
		"how long a claimed dependency may sit before an interrupted run's work is taken back")
	fs.DurationVar(&d.advisoryMaxAge, "advisory-max-age", supervisor.DefaultAdvisoryMaxAge,
		"longest the advisory set may go unrefreshed once the queue has drained (0: only on arrival)")
	fs.DurationVar(&d.advisoryMinPeriod, "advisory-min-interval", supervisor.DefaultAdvisoryMinInterval,
		"shortest gap between two advisory refreshes, however much arrives")
	fs.StringVar(&d.customQLDir, "custom-ql-dir", "",
		"directory holding your own CodeQL pack, scaffolded if empty (default: off)")
	fs.IntVar(&d.aggregateAfter, "aggregate-after-edges", supervisor.DefaultAfterEdges,
		"dependencies that must arrive before reach is recomputed")
	fs.DurationVar(&d.aggregateMaxAge, "aggregate-max-age", supervisor.DefaultMaxAge,
		"longest reach may go unmeasured, however little arrives")
	fs.DurationVar(&d.aggregateMinPeriod, "aggregate-min-interval", supervisor.DefaultMinInterval,
		"shortest gap between two reach rebuilds; each also waits nine times as long as the last took")
	fs.BoolVar(&d.codeScanningReuse, "code-scanning-reuse", true,
		"take code scanning's database and default setup's analysis where each is what ABOM would "+
			"produce; false builds and evaluates everything")
	fs.DurationVar(&d.codeScanningWait, "code-scanning-wait", 10*time.Minute,
		"longest a push to an owned default branch whose default setup reads Actions waits for code "+
			"scanning's own analysis of it before ABOM builds anyway (0: never waits)")
}

// registerShared defines the flags serve and expand-all mean the same thing by.
func (d *discoveryOptions) registerShared(fs *flag.FlagSet) {
	fs.StringVar(&d.queryID, "query-id", defaultEdgesQueryID, "ledger identity for the query")
	fs.StringVar(&d.codeqlPath, "codeql", "", "codeql CLI to invoke (default: codeql on PATH)")
	fs.StringVar(&d.workDir, "work-dir", "", "scratch directory for checkouts (default: a temp dir)")
	fs.IntVar(&d.maxDepth, "max-depth", store.DefaultMaxDepth, "hops beyond a seed repository to follow")
	fs.StringVar(&d.cacheDir, "cache-dir", "",
		"retain fetched checkouts here and reuse each commit across references (default: off)")
	fs.Int64Var(&d.cacheMaxMB, "cache-max-mb", defaultCacheMaxMB,
		"ceiling for retained checkouts, least recently used evicted first (0: unbounded)")
	fs.StringVar(&d.databaseCacheDir, "database-cache-dir", "",
		"retain built CodeQL databases here and analyze them again without extracting (default: off)")
	fs.Int64Var(&d.databaseCacheMaxMB, "database-cache-max-mb", defaultDatabaseCacheMaxMB,
		"ceiling for retained databases, least recently used evicted first (0: unbounded)")
}
