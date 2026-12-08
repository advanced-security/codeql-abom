package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authoringpool"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/compare"
	"github.com/advanced-security/codeql-abom/internal/coordination"
	"github.com/advanced-security/codeql-abom/internal/declare"
	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/events"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/layout"
	"github.com/advanced-security/codeql-abom/internal/lockfile"
	"github.com/advanced-security/codeql-abom/internal/loopback"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/setup"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/advanced-security/codeql-abom/internal/toolchain"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// shutdownGrace bounds how long serve waits for in-flight requests once asked to stop.
const shutdownGrace = 5 * time.Second

// poolFlushEvery is how often what the pools spent is written, and so how stale a meter can be.
const poolFlushEvery = 30 * time.Second

var _ serve.QueryTester = (*runner.Runner)(nil)

var _ serve.ASTPrinter = (*runner.Runner)(nil)

// wireTrees lets the crawl recognize a commit's content from one tree read instead of a clone.
func wireTrees(ctx context.Context, loop *supervisor.Supervisor, apiURL string, tokens ghapp.TokenSource) {
	loop.Expander.Trees = expand.GitHubTrees{Client: githubReader(ctx, apiURL, nil, tokens, processPools, treeReads)}
}

// wireEnumeration lets the loop re-read declared accounts on a period, with the options every reading
// of them runs with.
func wireEnumeration(
	loop *supervisor.Supervisor, enumerateWith func(enumerate.Ask) enumerate.Options, s store.Backend, every time.Duration,
) {
	if every <= 0 {
		return
	}
	loop.EnumerateEvery = every
	loop.Declared = func() (string, []string, error) {
		accounts, err := s.OwnedScope()
		if err != nil {
			return "", nil, err
		}
		// Every save is a new decision, so the digests its rows name identify the declaration.
		digests, owners := make([]string, 0, len(accounts)), make([]string, 0, len(accounts))
		for _, a := range accounts {
			digests, owners = append(digests, a.DecisionDigest), append(owners, a.Owner)
		}
		return strings.Join(digests, ","), owners, nil
	}
	loop.Enumerate = func(ctx context.Context, ask enumerate.Ask) (int, error) {
		report, err := enumerate.Run(ctx, enumerateWith(ask))
		if err != nil {
			return 0, err
		}
		if s := report.Scope; s.Undecided() {
			return report.Queued, fmt.Errorf("the declared scope is not acted on: %s; %s", s.Reason, undecidedRemedy)
		}
		if len(report.Failed) > 0 {
			return report.Queued, fmt.Errorf("%s could not be read: %s",
				report.Failed[0].Owner, report.Failed[0].Error)
		}
		return report.Queued, nil
	}
}

// prepareQueue puts initial owned, discovered and priority work in the queue.
func prepareQueue(s store.Backend, queue store.Frontier, stdout, stderr io.Writer) {
	if seeded, err := expand.QueueOwned(s, queue); err != nil {
		fmt.Fprintf(stderr, "serve: queueing owned repositories: %v\n", err)
	} else if seeded > 0 {
		fmt.Fprintf(stdout, "serve: %d repositories you own queued for analysis\n", seeded)
	}
	if seeded, err := expand.SeedFrontier(s, queue); err != nil {
		fmt.Fprintf(stderr, "serve: seeding the frontier: %v\n", err)
	} else if seeded > 0 {
		fmt.Fprintf(stdout, "serve: %d dependencies seeded from repositories under review\n", seeded)
	}
	if requeued, err := s.RequeueLocksReadByAnotherReader(lockfile.Reader); err != nil {
		fmt.Fprintf(stderr, "serve: requeueing locks another reader read: %v\n", err)
	} else if requeued > 0 {
		fmt.Fprintf(stdout, "serve: %d dependencies requeued to read their lock again\n", requeued)
	}
	if back, err := s.ReconsiderUnavailable(expand.Reconsidered); err != nil {
		fmt.Fprintf(stderr, "serve: reconsidering unavailable dependencies: %v\n", err)
	} else if back > 0 {
		fmt.Fprintf(stdout,
			"serve: %d dependencies settled unavailable for a reason that no longer holds were queued again\n", back)
	}
	if pinned, err := expand.ExpediteCompositePins(s, queue); err != nil {
		fmt.Fprintf(stderr, "serve: prioritizing composite pins: %v\n", err)
	} else if pinned > 0 {
		fmt.Fprintf(stdout,
			"serve: %d composite actions prioritized at the references our workflows pin\n", pinned)
	}
}

// reclaimAbandonedWork settles claims left by a stopped server before serving.
func reclaimAbandonedWork(s store.Backend, queue store.Frontier, stdout, stderr io.Writer) error {
	if n, err := queue.ReclaimOrphaned(); err != nil {
		fmt.Fprintf(stderr, "serve: reclaiming abandoned work: %v\n", err)
	} else if n > 0 {
		fmt.Fprintf(stdout, "%s serve: %d dependencies were left claimed by an interrupted run\n",
			time.Now().UTC().Format(time.RFC3339), n)
	}
	if n, err := s.InterruptAbandonedRuns(); err != nil {
		fmt.Fprintf(stderr, "serve: marking abandoned analysis runs: %v\n", err)
	} else if n > 0 {
		fmt.Fprintf(stdout, "serve: %d analysis runs were interrupted when the server last stopped\n", n)
	}
	if n, err := s.InterruptAbandonedComparisons(); err != nil {
		fmt.Fprintf(stderr, "serve: marking abandoned comparisons: %v\n", err)
	} else if n > 0 {
		fmt.Fprintf(stdout, "serve: %d comparisons were interrupted when the server last stopped\n", n)
	}
	if n, err := s.InterruptAuthoringSessions(); err != nil {
		return fmt.Errorf("serve: cannot record abandoned authoring sessions; refusing to serve: %w", err)
	} else if n > 0 {
		fmt.Fprintf(stdout, "serve: %d authoring sessions were interrupted when the server last stopped\n", n)
	}
	return nil
}

// migratePolicyScopes writes retired policy scopes into predicates for this grouping key.
func migratePolicyScopes(s store.Backend, unitProperty string, stdout, stderr io.Writer) {
	report, err := s.MigratePolicyScopes(unitProperty)
	if err != nil {
		fmt.Fprintf(stderr, "serve: migrating policy scopes: %v\n", err)
		return
	}
	if len(report.Migrated) > 0 {
		fmt.Fprintf(stdout, "serve: %d policies had their scope written into their predicate: %s\n",
			len(report.Migrated), strings.Join(report.Migrated, ", "))
	}
	left := make([]string, 0, len(report.Left))
	for name := range report.Left {
		left = append(left, name)
	}
	sort.Strings(left)
	for _, name := range left {
		fmt.Fprintf(stderr, "serve: policy %q keeps a retired scope and is refused until migrated: %s\n",
			name, report.Left[name])
	}
}

// shouldResume reports whether discovery starts with the server.
//
// `--expand` starts it; otherwise a prior crawl resumes only when resume-on-start is set.
func shouldResume(s store.Backend, autostart bool, stdout, stderr io.Writer) bool {
	if autostart {
		return true
	}
	running, known, err := s.DiscoveryIntent()
	if err != nil {
		fmt.Fprintf(stderr, "serve: cannot read whether discovery should be running: %v\n", err)
		return false
	}
	if !known || !running {
		return false
	}

	resume, err := s.DiscoveryResumeOnStart()
	if err != nil {
		fmt.Fprintf(stderr, "serve: cannot read whether discovery may resume: %v\n", err)
		return false
	}
	if !resume {
		fmt.Fprintln(stdout,
			"serve: discovery was running when this last stopped and is left paused; "+
				"start it from the header, or turn on resume-on-start in Settings")
		return false
	}
	fmt.Fprintln(stdout, "serve: resuming discovery, which was running and is set to resume")
	return true
}

// seedDeclaration applies an untracked local declaration only when the database holds none.
func seedDeclaration(ctx context.Context, s store.Backend, path string,
	read func(ctx context.Context, owner, repo, login string) (string, error), stderr io.Writer) error {
	accounts, err := declare.Load(path)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	// Judged as Settings and `own` judge it: on the declarer's role on each repository it names.
	if existing, err := s.OwnedScope(); err != nil {
		return fmt.Errorf("serve: %w", err)
	} else if len(existing) == 0 {
		if err := declare.ReadClaimedRoles(ctx, s, accounts, read); err != nil {
			return fmt.Errorf("serve: %w", err)
		}
	}
	seeded, err := declare.Seed(s, accounts)
	// Stopping here would take down the interface, which is where a declaration the role supports
	// is made; nothing is declared, so the page already says what to do next.
	if refused := (*store.DeclarationRefused)(nil); errors.As(err, &refused) && refused.ByRole {
		fmt.Fprintf(stderr, "serve: %s was not applied, and nothing is declared: %s\n", path, refused.Reason)
		return nil
	}
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	if !seeded {
		return nil
	}
	names := make([]string, 0, len(accounts))
	for _, a := range accounts {
		names = append(names, a.Owner)
	}
	fmt.Fprintf(stderr, "serve: %s declared %s; verification still decides whether it is honored\n",
		path, strings.Join(names, ", "))
	return nil
}

// webhookSecretEnv supplies the secret when no file does; never a flag, since make status prints argv.
const webhookSecretEnv = "ABOM_WEBHOOK_SECRET"

// eventRetryEvery is how often deliveries waiting on an analysis are looked at again.
const eventRetryEvery = 30 * time.Second

func webhookSecret(path string) ([]byte, error) {
	if path == "" {
		return []byte(os.Getenv(webhookSecretEnv)), nil
	}
	secret, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("serve: reading the webhook secret: %w", err)
	}
	return bytes.TrimRight(secret, "\r\n"), nil
}

// receiveEvents turns on the receiver and its processor when a secret is set, the reading App's or one
// of an App with its own; the sweep is untouched.
func receiveEvents(
	ctx context.Context, srv *serve.Server, s store.Backend, loop *supervisor.Supervisor,
	reader *catalog.Client, secret []byte, apps map[string][]byte, installations func(), exports func(string),
	codeScanningWait time.Duration, stdout io.Writer,
) {
	if len(secret) == 0 && len(apps) == 0 {
		return
	}
	wake := make(chan struct{}, 1)
	srv.Events = &serve.EventReceiver{Secret: secret, Apps: apps, Arrived: nudge(wake)}
	processor := newProcessor(s, loop, reader, installations, codeScanningWait, stdout)
	processor.Exports = exports
	go processor.Run(ctx, wake, eventRetryEvery)
	fmt.Fprintln(stdout, "serve: receiving signed GitHub webhook deliveries at POST /api/events/github")
}

// newProcessor hands the processor only the asks this loop can answer, and reads GitHub through
// the event follow-up reader.
func newProcessor(
	s store.Backend, loop *supervisor.Supervisor, reader *catalog.Client, installations func(),
	codeScanningWait time.Duration, stdout io.Writer,
) *events.Processor {
	processor := &events.Processor{
		Store: s, Queue: loop.Queue, Log: stdout, Installations: installations, Wake: loop.Wake,
		Pace: processPools.Pool(work.PoolEvents, work.UnitGit),
	}
	processor.Forget = loop.Expander.SourcePolicy.Invalidate
	// Waiting for code scanning buys something only where the crawl takes what it supplies.
	if loop.Expander.CodeScanning != nil {
		processor.CodeScanningWait = codeScanningWait
	}
	if reader != nil {
		processor.Branches, processor.Databases = reader.ProtectedBranches, reader.FindDatabase
		processor.Setup = sourceSetupReader(s, loop.Expander.SourcePolicy, setup.Reader{Store: s, Catalog: reader}.Read)
		processor.Dependencies = reader.CompareDependencies
	}
	processor.Loop = loop
	if loop.Rechecker != nil {
		processor.Probe = loop.Rechecker.Probe
	}
	return processor
}

// nudge wakes whoever reads ch without blocking; one pending wake is as good as several.
func nudge(ch chan<- struct{}) func() {
	return func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// serveConfig is what serve's flags and its environment say.
type serveConfig struct {
	dbPath string
	// readPool reads for the interface through a connection of its own to dbPath.
	readPool       bool
	declareFile    string
	addr           string
	probeAddr      string
	uiDir          string
	allowRemote    bool
	diagnostics    bool
	apiURL         string
	enumerateEvery time.Duration
	listEvery      time.Duration
	route          string
	groupProperty  string
	submitTargets  []string
	enableTargets  []string
	enableAccounts []string
	// webhookSecret is what a file or the environment holds; an App's own replaces it.
	webhookSecret []byte
	appDir        string
	homeDir       string
	authzDir      string
	executor      executorConfig
	access        accessFlags
	allowHosts    []string
	// waitForLease is how long to wait for a coordinator that died holding the lease; zero refuses at once.
	waitForLease   time.Duration
	appPublicReads string
	eventsRelay    string
	// world is the simulated world this server reads, or empty for a GitHub.
	world     string
	discovery discoveryOptions
	authoring authoringOptions
	// tracing is where the traces of slow changes and of every cycle go; no endpoint sends none.
	tracing telemetry.Tracing
}

// started is what serve learns before it listens: what it draws with and what it reads GitHub as.
type started struct {
	// graphviz is the version every figure is drawn with.
	graphviz string
	// tokens is the App's token source, nil while reading as you.
	tokens ghapp.TokenSource
	// credentials chooses what each call carries: the App's tokens, or yours without one.
	credentials githubCredentials
	// toolchain is what sessions need, nil where nothing checks it.
	toolchain *toolchain.Toolchain
	// webhookSecret verifies deliveries: the App's, or the one the flags named.
	webhookSecret []byte
	// home is the home App, nil where none is configured.
	home *homeApp
}

// runServe answers interface queries over HTTP until the context is canceled.
func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) (result error) {
	cfg, err := parseServeArgs(args, stderr)
	if err != nil {
		return err
	}
	var st started
	var stopTracing func()
	if st.graphviz, stopTracing, err = beforeServing(ctx, cfg, stdout, stderr); err != nil {
		return err
	}
	defer stopTracing()

	s, err := openServeStore(cfg, stdout, stderr)
	if err != nil {
		return err
	}
	defer s.Close()

	ctx, s, release, err := coordination.HoldWaiting(ctx, s, cfg.waitForLease)
	if err != nil {
		return fmt.Errorf("serve: acquiring coordinator ownership: %w", err)
	}
	defer func() { result = errors.Join(result, release()) }()

	// After ownership: only the coordinator signs, and the checkpoint covers what it decided,
	// including a seeded declaration.
	decisions, err := openDecisionPoint(ctx, cfg.authzDir, s, stdout)
	if err != nil {
		return err
	}
	if decisions != nil {
		defer func() { result = errors.Join(result, decisions.Checkpoint(context.WithoutCancel(ctx))) }()
	}
	app, err := st.readAs(ctx, &cfg, s, stderr)
	if err != nil {
		return err
	}
	if st.home, err = homeFor(ctx, cfg.homeDir, cfg.apiURL, stderr); err != nil {
		return err
	}
	st.credentials.copilot(&cfg.authoring, st.home)
	st.toolchain = newToolchain(s, &cfg, stderr)
	openCustomQueries(cfg.discovery.customQLDir, cfg.discovery.codeqlPath, stdout, stderr)

	loop, err := newSupervisor(s, cfg.discovery, cfg.apiURL, st.tokens, stderr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	wireTrees(ctx, loop, cfg.apiURL, st.tokens)
	wireSourcePolicy(ctx, loop.Expander, s, cfg.apiURL, st.tokens)
	wireCodeScanning(ctx, loop, s, cfg, st.tokens)
	jobs, err := wireExecutor(ctx, cfg.executor, loop, decisions, cfg.authzDir, workerTokens(app), stdout)
	if err != nil {
		return err
	}
	if jobs.authoring != nil {
		recoverSessions(ctx, s, jobs.authoring, stdout, stderr)
	}
	if err := primeServedStore(s, loop.Queue, stdout, stderr); err != nil {
		return err
	}

	srv, err := newConfiguredServer(ctx, cfg, st, s, loop, jobs, stderr)
	if err != nil {
		return err
	}
	if cfg.readPool {
		pool, err := openReadPool(cfg)
		if err != nil {
			return fmt.Errorf("opening the read pool: %w", err)
		}
		defer pool.Close()
		srv.ReadPool = pool
	}
	resync := make(chan struct{}, 1)
	exportsChanged := st.home.follow(ctx, s, stderr)
	receiveEvents(ctx, srv, s, loop, githubReader(ctx, cfg.apiURL, s, st.tokens, processPools, eventReads),
		st.webhookSecret, st.home.secrets(), nudge(resync), exportsChanged, cfg.discovery.codeScanningWait, stdout)
	relayed := []*ghapp.App{app}
	if st.home != nil {
		relayed = append(relayed, st.home.app)
	}
	if err := startRelays(ctx, cfg, relayed, len(st.webhookSecret) > 0 || st.home != nil, stdout); err != nil {
		return err
	}
	if app != nil {
		fmt.Fprintln(stdout, describeApp(app))
		go syncInstallations(ctx, app, s, installationSyncEvery, resync, stderr)
	}
	writeIdentityBanner(stdout, s)

	go srv.ReadUnreadDeclarations(ctx)
	go srv.MeterPools(ctx, poolFlushEvery)
	go pruneHistory(ctx, s, time.Hour, time.Now, stdout)
	pollExternalReferences(ctx, cfg, st.tokens, s, loop, stdout)

	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	startDiscovery(loopCtx, loop, s, cfg.discovery.autostart, stdout, stderr)

	return serveWithProbes(ctx, cfg, srv, stdout)
}

// beforeServing checks what serving needs before it opens anything, and starts tracing; the stop it
// answers flushes the traces.
func beforeServing(ctx context.Context, cfg serveConfig, stdout, stderr io.Writer) (graphviz string, stop func(), err error) {
	// Every details page draws with Graphviz, so without it this is a broken installation. Asked
	// apart from ctx, which a caller may cancel before serving to run only the open-time work.
	if graphviz, err = layout.Require(context.WithoutCancel(ctx)); err != nil {
		return "", nil, fmt.Errorf("serve: %w", err)
	}
	fmt.Fprintf(stdout, "serve: drawing with Graphviz %s\n", graphviz)
	stopTracing, err := telemetry.StartTracing(ctx, cfg.tracing)
	if err != nil {
		return "", nil, fmt.Errorf("serve: tracing to %s: %w", redactURL(cfg.tracing.Endpoint), err)
	}
	stop = func() {
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = stopTracing(flush)
	}
	if cfg.tracing.Endpoint != "" {
		fmt.Fprintf(stdout, "serve: the trace of every cycle, of every change waiting %s or more, of every "+
			"retried or unavailable one, and of %.0f%% of the rest, goes to %s\n",
			cfg.tracing.Slow, cfg.tracing.Ratio*100, redactURL(cfg.tracing.Endpoint))
	}
	if reason := volatileDatabase(cfg.dbPath); reason != "" {
		fmt.Fprintf(stderr, "serve: %s\n", reason)
	}
	if err := readsWorld(ctx, cfg); err != nil {
		stop()
		return "", nil, err
	}
	return graphviz, stop, nil
}

// readAs settles what this server reads GitHub as, and what verifies the deliveries it is sent.
func (st *started) readAs(ctx context.Context, cfg *serveConfig, s store.Backend, stderr io.Writer) (*ghapp.App, error) {
	app, err := readerApp(cfg.appDir, cfg.appPublicReads, cfg.apiURL)
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	st.tokens = readerTokens(app)
	st.credentials = newCredentials(app)
	if err := st.credentials.refuseWrites(*cfg); err != nil {
		return nil, err
	}
	if err := seedDeclaration(ctx, s, cfg.declareFile, st.credentials.roleReader(), stderr); err != nil {
		return nil, err
	}
	if st.webhookSecret, err = eventSecret(app, cfg.appDir, cfg.webhookSecret); err != nil {
		return nil, err
	}
	return app, nil
}

// startDiscovery runs the supervisor until ctx ends, and starts it when the last run is to resume.
func startDiscovery(ctx context.Context, loop *supervisor.Supervisor, s store.Backend, autostart bool, stdout, stderr io.Writer) {
	go func() {
		if err := loop.Run(ctx); err != nil {
			fmt.Fprintf(stderr, "serve: discovery stopped: %v\n", err)
		}
	}()
	if !shouldResume(s, autostart, stdout, stderr) {
		return
	}
	if problem := loop.Start(); problem != nil {
		fmt.Fprintf(stderr, "serve: discovery cannot start: %s\n  %s\n", problem.Reason, problem.Remedy)
		return
	}
	fmt.Fprintln(stdout, "serve: discovery running")
}

func parseServeArgs(args []string, stderr io.Writer) (serveConfig, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := databaseFlag(fs)
	readPool := fs.Bool("read-pool", false,
		"read for the interface through a connection of its own to the PostgreSQL store, so no write holds a read back")
	declareFile := fs.String("declare-file", declare.DefaultFileName,
		"local file declaring owned accounts, applied only when nothing is declared")
	addr := fs.String("addr", "localhost:8080", "address to listen on")
	probeAddr := fs.String("probe-addr", "",
		"address for a second listener serving only /healthz and /metrics, with no host check or sign-in, "+
			"for a cluster's kubelet and scraper (default: off)")
	uiDir := fs.String("ui-dir", "", "directory containing the published interface (optional)")
	allowRemote := fs.Bool("allow-remote-control", false,
		"allow non-loopback request hosts for reads and controls; this does not authenticate callers")
	diagnostics := fs.Bool("diagnostics", false, "expose /debug/pprof/ for local performance analysis")
	traceEndpoint := fs.String("trace-endpoint", "",
		"OTLP/HTTP collector the traces of slow changes and of every discovery cycle are sent to: https, or http "+
			"on loopback or a cluster Service such as http://tempo.monitoring.svc:4318 (default: none, and nothing is traced)")
	traceSlow := fs.Duration("trace-slow", 30*time.Minute,
		"how long a change may wait to be analyzed before its trace is always kept")
	traceRatio := fs.Float64("trace-ratio", 0.01, "the share of other changes whose trace is kept, from 0 to 1")
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	enumerateEvery := fs.Duration("enumerate-every", supervisor.DefaultEnumerateEvery,
		"how often the declared accounts are re-read for new repositories (0: never)")
	listEvery := fs.Duration("list-every", enumerate.DefaultFullListingEvery,
		"how often every page of an account is read, which is the only way a deletion is seen")
	route := fs.String("read-route", "",
		"which API reads an account: graphql, rest, or empty to prefer graphql and fall back")
	groupProperty := fs.String("group-property", "",
		"repository custom property to group by on screen, for example business_id")
	submitTargets := fs.String("submit-targets", "",
		"comma-separated repositories that may receive dependency snapshots")
	enableTargets := fs.String("enable-targets", "",
		"comma-separated repositories whose default setup may gain actions, once an approved preview lists them")
	enableAccounts := fs.String("enable-accounts", "",
		"comma-separated accounts whose declared repositories' default setup may gain actions, once approved")
	webhookSecretFile := fs.String("webhook-secret-file", "",
		"file holding the secret GitHub signs webhook deliveries with "+
			"(default: $"+webhookSecretEnv+"; neither refuses every delivery; an App's own is used when one is configured)")
	appDir := fs.String("app-dir", "",
		"directory holding the GitHub App ABOM reads as (default: github-app beside --db; none there reads as you)")
	homeDir := fs.String("home-app-dir", "",
		"directory holding the home App, which query exports open pull requests with and GitHub sign-in goes through "+
			"(default: github-app-home beside --db; none there offers neither)")
	executor := addExecutorFlags(fs)
	signIn := addAccessFlags(fs)
	allowHosts := fs.String("allow-host", "",
		"comma-separated request hosts admitted beside loopback, exactly as written, such as the name a Codespace "+
			"forwards the interface under")
	waitForLease := fs.Duration("wait-for-coordinator", 0,
		"how long to wait for another coordinator's lease to lapse before refusing (default: refuse at once)")
	authzDir := fs.String("authz-dir", "",
		"directory holding the key decisions are signed with and the bundle that verifies them (default: authz beside --db)")
	eventsRelay := envFlag(fs, "events-relay", eventsRelayEnv,
		"further relay channels to read deliveries from, comma separated, such as https://smee.io/<channel>; "+
			"a smee.io channel its Apps deliver to is read anyway (default: $"+eventsRelayEnv+")")
	world := envFlag(fs, "simulated-world", store.WorldEnv,
		"simulated world this server reads, from the simulated GitHub at --api-url and through the App it issued "+
			"(default: $"+store.WorldEnv+", which an empty value does not unset: every command in the process reads it)")
	appPublicReads := fs.String("app-public-reads", "",
		"account whose installation reads owners the App is not installed on (default: the earliest installation)")
	var d discoveryOptions
	d.register(fs)
	var authoring authoringOptions
	authoring.register(fs)
	if err := fs.Parse(args); err != nil {
		return serveConfig{}, err
	}
	fs.Visit(func(f *flag.Flag) { authoring.creditsGiven = authoring.creditsGiven || f.Name == "authoring-credits" })
	executor.qlmcp = authoring.qlmcp
	if err := authoring.check(executor.mode == "kubernetes"); err != nil {
		return serveConfig{}, fmt.Errorf("serve: %w", err)
	}
	// A session trusts the authorities its listener published as it launched for one period, and no longer.
	if timeout := executor.authoring.timeout; executor.mode == "kubernetes" && timeout > egress.RotationPeriod {
		return serveConfig{}, fmt.Errorf("serve: --authoring-worker-timeout %v is longer than the %v a session's agent "+
			"trusts the authorities of the listener it is pinned to; a session would outlive what it trusts", timeout,
			egress.RotationPeriod)
	}
	if *dbPath == "" {
		fs.Usage()
		return serveConfig{}, errors.New("serve: --db is required")
	}
	tracing := telemetry.Tracing{Endpoint: *traceEndpoint, Slow: *traceSlow, Ratio: *traceRatio}
	if err := refuseFlagsThatCannotApply(*dbPath, *addr, *readPool, *allowRemote, *diagnostics, signIn.mode, tracing); err != nil {
		return serveConfig{}, err
	}
	secret, err := webhookSecret(*webhookSecretFile)
	if err != nil {
		return serveConfig{}, err
	}
	if err := absolute(&d.customQLDir, &d.workDir, &d.cacheDir, &d.databaseCacheDir); err != nil {
		return serveConfig{}, err
	}
	if strings.ContainsRune(d.codeqlPath, filepath.Separator) {
		if err := absolute(&d.codeqlPath); err != nil {
			return serveConfig{}, err
		}
	}
	return serveConfig{
		dbPath:         *dbPath,
		readPool:       *readPool,
		declareFile:    *declareFile,
		addr:           *addr,
		probeAddr:      *probeAddr,
		tracing:        tracing,
		uiDir:          *uiDir,
		allowRemote:    *allowRemote,
		diagnostics:    *diagnostics,
		apiURL:         *apiURL,
		enumerateEvery: *enumerateEvery,
		listEvery:      *listEvery,
		route:          *route,
		groupProperty:  *groupProperty,
		submitTargets:  splitList(*submitTargets),
		enableTargets:  splitList(*enableTargets),
		enableAccounts: splitList(*enableAccounts),
		webhookSecret:  secret,
		appDir:         cmp.Or(*appDir, readerAppDir(*dbPath)),
		world:          store.NamedWorld(*world),
		homeDir:        cmp.Or(*homeDir, ghapp.DefaultHomeDir(*dbPath)),
		authzDir:       cmp.Or(*authzDir, store.DefaultAuthzDir(*dbPath)),
		executor:       *executor,
		access:         *signIn,
		allowHosts:     splitList(*allowHosts),
		waitForLease:   *waitForLease,
		appPublicReads: *appPublicReads,
		eventsRelay:    *eventsRelay,
		discovery:      d,
		authoring:      authoring,
	}, nil
}

// privateCollector reports whether traces reach endpoint encrypted, or without leaving this machine or
// the cluster.
func privateCollector(endpoint string) bool {
	u, err := url.Parse(endpoint)
	switch {
	case err != nil || u.Host == "":
		return false
	case u.Scheme == "https":
		return true
	}
	host := u.Hostname()
	return u.Scheme == "http" && (loopback.Is(host) || strings.HasSuffix(strings.ToLower(host), ".svc"))
}

// refuseFlagsThatCannotApply refuses a combination serve could only honor by doing something else.
func refuseFlagsThatCannotApply(dbPath, addr string, readPool, allowRemote, diagnostics bool, signIn string,
	tracing telemetry.Tracing,
) error {
	if tracing.Slow < 0 || tracing.Ratio < 0 || tracing.Ratio > 1 {
		return errors.New("serve: --trace-slow must not be negative, and --trace-ratio is a share from 0 to 1")
	}
	if tracing.Endpoint != "" && !privateCollector(tracing.Endpoint) {
		return fmt.Errorf("--trace-endpoint %s would send traces, which name repositories and changes, in the clear; "+
			"name an https collector, or one on this machine or a cluster Service ending in .svc", redactURL(tracing.Endpoint))
	}
	signedIn := signIn != "" && signIn != "none"
	if diagnostics && signedIn {
		return errors.New("--diagnostics serves the heap, which holds sessions and the provider's " +
			"secret; it is for this machine only and cannot be combined with --auth")
	}
	// Without sign-in nobody is asked who they are, so the interface listens on loopback alone.
	if !signedIn {
		if host, _, err := net.SplitHostPort(addr); err != nil || !loopback.Is(host) {
			return fmt.Errorf("--addr %s is reachable beyond this machine, and without sign-in "+
				"anyone who reaches it may change anything; listen on loopback, or have people sign in with --auth", addr)
		}
		if allowRemote {
			return errors.New("--allow-remote-control admits requests from beyond this machine, and " +
				"without sign-in anyone who reaches it may change anything; have people sign in with --auth")
		}
	}
	if readPool && !store.IsPostgresTarget(dbPath) {
		return errors.New("--read-pool reads a PostgreSQL store; SQLite has one connection to read through")
	}
	return nil
}

func openServeStore(cfg serveConfig, stdout, stderr io.Writer) (store.Backend, error) {
	s, err := store.OpenBackend(cfg.dbPath, store.Options{AuthzDir: cfg.authzDir, World: cfg.world, Measured: "primary"})
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", store.DatabaseLabel(cfg.dbPath), err)
	}
	if err := s.Migrate(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrating %s: %w", store.DatabaseLabel(cfg.dbPath), err)
	}
	if cfg.world != "" {
		fmt.Fprintf(stdout, "serve: reading simulated world %s from %s; nothing here is a real repository\n",
			cfg.world, redactURL(cfg.apiURL))
	}
	migratePolicyScopes(s, cfg.groupProperty, stdout, stderr)
	return s, nil
}

// openReadPool opens the connections the interface reads through, naming the world the server reads.
func openReadPool(cfg serveConfig) (store.Backend, error) {
	return store.OpenBackend(cfg.dbPath, store.Options{ReadOnly: true, AuthzDir: cfg.authzDir, World: cfg.world,
		Measured: "read-pool"})
}

// recoverSessions keeps what workers reported for the sessions this server was running when it last
// stopped and had not yet read, before those sessions are marked interrupted.
func recoverSessions(ctx context.Context, s store.Backend, reports authoringpool.Reader, stdout, stderr io.Writer) {
	kept, err := authoringpool.Recover(ctx, s, reports)
	if err != nil {
		fmt.Fprintf(stderr, "serve: reading what interrupted authoring sessions reported: %v\n", err)
	}
	if kept > 0 {
		fmt.Fprintf(stdout, "serve: kept %d reports from authoring sessions this server was running when it last stopped\n", kept)
	}
}

func primeServedStore(s store.Backend, queue store.Frontier, stdout, stderr io.Writer) error {
	if _, err := s.LinkFindingsToNodes(); err != nil {
		fmt.Fprintf(stderr, "serve: attributing findings: %v\n", err)
	}
	if _, err := s.ClassifyEdgeBoundaries(); err != nil {
		fmt.Fprintf(stderr, "serve: classifying edge boundaries: %v\n", err)
	}
	prepareQueue(s, queue, stdout, stderr)
	return reclaimAbandonedWork(s, queue, stdout, stderr)
}

// openDecisionPoint opens the key decisions are signed with, making it on first start, and names it.
// No directory means none can be named here, as for a PostgreSQL database started without
// --authz-dir; nothing this server decides can then be signed, and what needs a signature refuses.
func openDecisionPoint(ctx context.Context, dir string, s store.Backend, stdout io.Writer) (*authz.Point, error) {
	if dir == "" {
		return nil, nil
	}
	point, err := s.DecisionPoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("serve: opening the decision key: %w", err)
	}
	fmt.Fprintf(stdout, "serve: decisions are signed with %s, trusted through %s\n", point.Signer.KeyID(),
		filepath.Join(dir, authz.BundleFile))
	return point, nil
}

// baseServer is the server serve's flags describe, before anything that reads or runs is wired to it.
func baseServer(cfg serveConfig, s store.Backend) *serve.Server {
	srv := &serve.Server{Store: s, Config: serve.Config{
		AllowRemoteControl: cfg.allowRemote, AllowedHosts: cfg.allowHosts, Diagnostics: cfg.diagnostics,
		GroupProperty: cfg.groupProperty,
	}}
	if cfg.uiDir != "" {
		srv.UI = os.DirFS(cfg.uiDir)
	}
	return srv
}

// wireAuthoring runs authoring sessions as Jobs of the authoring pool where there is one, and otherwise
// beside this server, where a Copilot CLI is named.
func wireAuthoring(o authoringOptions, st started, s store.Backend, loop *supervisor.Supervisor, jobs pools,
	srv *serve.Server, stderr io.Writer) {
	if jobs.authoring != nil {
		listeners := jobs.egress
		if listeners == nil {
			listeners = refusedEgress{errors.New("no session can reach Copilot: no listener of the egress proxy is watched for sessions")}
		}
		pool := &authoringpool.Pool{Store: s, Workers: jobs.authoring, Workspace: runner.CustomPackRoot(),
			Model: o.model, Limit: o.limit, Credits: o.credits,
			Concurrency: o.concurrency, Mint: sessionMint(o.mint), Revoke: o.revoke, Egress: listeners}
		srv.Authoring, srv.SessionsElsewhere = pool, true
		if o.mint == nil {
			fmt.Fprintln(stderr, "serve: no GitHub App is configured, so no authoring session can begin: "+
				"in a cluster a session works on a token the App mints for it, never yours")
		}
		pool.Resume()
		return
	}
	if sessions, agentFor := newAuthoring(s, o, loop.Expander, loop.Options.WorkDir, stderr); sessions != nil {
		srv.Authoring = harness.Local{Sessions: sessions}
		if st.toolchain != nil {
			st.toolchain.ApplyCopilot = func(cli string) { sessions.SetAgent(agentFor(cli)) }
		}
	}
}

func newConfiguredServer(
	ctx context.Context, cfg serveConfig, st started, s store.Backend, loop *supervisor.Supervisor, jobs pools,
	stderr io.Writer,
) (*serve.Server, error) {
	srv := baseServer(cfg, s)
	srv.Graphviz, srv.Discovery, srv.Log = st.graphviz, loop, stderr
	srv.WorkDir, srv.Pools = loop.Options.WorkDir, processPools
	srv.RecheckFloor = cmp.Or(loop.RecheckTTL, supervisor.DefaultRecheckTTL)
	through, err := wireAccess(ctx, cfg.access, st.home, srv)
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	if srv.Access != nil {
		fmt.Fprintf(stderr, "serve: people sign in through %s; every API request needs a session\n", through)
	}
	srv.Publisher = st.home.exports()
	runs := newRunExecutor(s, loop.Expander, loop.Options.WorkDir, stderr)
	if jobs.runs != nil {
		runs.Remote = jobs.runs
	}
	srv.Executor = runs
	if tester, ok := loop.Expander.Resolver.(serve.QueryTester); ok {
		srv.Tester, srv.QueryDir = tester, runner.CustomPackRoot()
		if jobs.tests != nil {
			srv.Tester = remoteTests{QueryTester: tester, pool: jobs.tests}
		}
	}
	// Workers install nothing, so a Test, run or session of your pack is refused while it locks what they lack.
	if jobs.tests != nil && jobs.tests.Packages != "" && srv.QueryDir != "" {
		root, packages := srv.QueryDir, jobs.tests.Packages
		srv.PackHeld = func() error { return runner.LocksHeld(root, packages) }
	}
	if printer, ok := loop.Expander.Resolver.(serve.ASTPrinter); ok && srv.QueryDir != "" {
		srv.Printer = printer
	}
	if resolver := loop.Expander.Resolver; resolver != nil {
		srv.ReadDeclarations = func(ctx context.Context, unread []store.CatalogQuery) (map[string]string, error) {
			return expand.ReadDeclarations(ctx, s, resolver, unread)
		}
	}
	wireAuthoring(cfg.authoring, st, s, loop, jobs, srv, stderr)
	if st.toolchain != nil {
		srv.Toolchain = st.toolchain
	}
	reader, err := readClient(ctx, cfg.apiURL, s, cfg.route, st.tokens)
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	setupReader := setup.Reader{Store: s, Catalog: reader}
	if policy := loop.Expander.SourcePolicy; policy != nil {
		reader.SourcePolicy = policy.Check
		srv.InvalidateSources = policy.InvalidateAll
	}
	srv.CodeScanningWrites = codeScanningWrites(ctx, cfg, st.credentials, s, setupReader)
	srv.FindDatabase = reader.FindDatabase
	srv.Files = reader
	srv.Comparer = &compare.Comparer{Store: s, Read: reader}
	srv.QueueClosure = loop.Expander.Walks.Names
	var sourceCheck func(context.Context, string) error
	if policy := loop.Expander.SourcePolicy; policy != nil {
		sourceCheck = policy.Check
	}
	verifier := lockVerifierWithPolicy(s, st.tokens, sourceCheck, cfg.apiURL)
	fetchTree, locks := verifier.Fetch, processPools.Pool(work.PoolLocks, work.UnitGit)
	verifier.Fetch = func(ctx context.Context, dest, owner, repo, commit string) error {
		if err := locks.Take(ctx); err != nil {
			return err
		}
		return fetchTree(ctx, dest, owner, repo, commit)
	}
	srv.VerifyLock = func(ctx context.Context, repository, mode string) (store.LockVerification, error) {
		return verifier.Request(ctx, repository, mode, "interface")
	}
	srv.Enumeration = enumeration(enumerate.Options{Store: s, Read: reader.Sweep, Schema: reader.PropertySchema,
		ReadRepository: reader.ReadRepository, Configurations: setupReader.ReadConfigurations,
		FullListingEvery: cfg.listEvery, Readings: &enumerate.Readings{Store: s, Branches: reader.ProtectedBranches,
			Setup: sourceSetupReader(s, loop.Expander.SourcePolicy, setupReader.Read)}}, loop)
	wireEnumeration(loop, srv.Enumeration, s, cfg.enumerateEvery)
	submissions, headSHA := st.credentials.snapshotClient(ctx, cfg.apiURL, cfg.submitTargets)
	wireSnapshots(srv, s, submissions, headSHA)
	srv.Verify, srv.ReadRepositoryRole = st.credentials.verify(), st.credentials.roleReader()
	if st.credentials.app != nil {
		srv.IdentityBy = serve.IdentityByApp
	}
	srv.ListRepositories, srv.ReadProperties = st.credentials.picker()
	return srv, nil
}

// serveWithProbes runs the interface's listener, and the probe listener beside it when one is named.
// Either failing stops both.
func serveWithProbes(ctx context.Context, cfg serveConfig, srv *serve.Server, stdout io.Writer) error {
	web, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	var probes net.Listener
	if cfg.probeAddr != "" {
		if probes, err = net.Listen("tcp", cfg.probeAddr); err != nil {
			_ = web.Close()
			return fmt.Errorf("serve: probes: %w", err)
		}
	}
	return serveOn(ctx, srv, web, probes, stdout)
}

// serveOn serves the interface on web, and health and metrics on probes unless it is nil.
func serveOn(ctx context.Context, srv *serve.Server, web, probes net.Listener, stdout io.Writer) error {
	if probes == nil {
		return serveListener(ctx, listener(srv.Handler()), web, stdout)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	probing := listener(srv.ProbeHandler())
	stopped := make(chan error, 1)
	go func() {
		fmt.Fprintf(stdout, "serve: probes on http://%s\n", probes.Addr())
		err := probing.Serve(probes)
		cancel()
		stopped <- err
	}()
	err := serveListener(ctx, listener(srv.Handler()), web, stdout)
	shutdownCtx, done := context.WithTimeout(context.Background(), shutdownGrace)
	defer done()
	_ = probing.Shutdown(shutdownCtx)
	if probeErr := <-stopped; err == nil && !errors.Is(probeErr, http.ErrServerClosed) {
		return fmt.Errorf("serve: probes: %w", probeErr)
	}
	return err
}

// listener is how serve answers on a port a network may reach, which a slow or bloated request must
// not be able to hold.
func listener(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		MaxHeaderBytes: 64 << 10}
}

// serveHTTP serves httpServer on addr until the context is canceled.
func serveHTTP(ctx context.Context, httpServer *http.Server, addr string, stdout io.Writer) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return serveListener(ctx, httpServer, l, stdout)
}

func serveListener(ctx context.Context, httpServer *http.Server, l net.Listener, stdout io.Writer) error {
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(stdout, "%s serve: listening on http://%s (pid %d)\n",
			time.Now().UTC().Format(time.RFC3339), l.Addr(), os.Getpid())
		errCh <- httpServer.Serve(l)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("serve: shutting down: %w", err)
		}
		return nil
	}
}

// absolute names each path from where the server started. A session runs its CLIs in the pack and
// reads an agent's paths against it, so a relative path flag would mean something else there.
func absolute(paths ...*string) error {
	for _, p := range paths {
		if *p == "" {
			continue
		}
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = abs
	}
	return nil
}
