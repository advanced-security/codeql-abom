package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/discover"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/ghauth"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// runDiscover records which repositories in an organization have a CodeQL database, without
// downloading anything yet.
func runDiscover(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := databaseFlag(fs)
	org := fs.String("org", "", "GitHub organization to enumerate (required)")
	language := fs.String("language", "actions", "CodeQL language to look for a database in")
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	concurrency := fs.Int("concurrency", defaultConcurrency, "repositories probed at once")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbPath == "" || *org == "" {
		fs.Usage()
		return errors.New("discover: --db and --org are required")
	}

	s, err := openDecided(ctx, "discover", args, *dbPath, store.Options{BulkLoad: true})
	if err != nil {
		return err
	}
	defer s.Close()

	tokens, err := dbReaderTokens(*dbPath)
	if err != nil {
		return fmt.Errorf("discover: %w", err)
	}
	client := githubClient(ctx, *apiURL, s, tokens)
	d := &discover.Discoverer{
		Source:      client,
		Store:       s,
		Language:    *language,
		Concurrency: *concurrency,
		OnEvent:     logFailures(stdout),
	}

	stats, err := d.Run(ctx, *org)
	if err != nil {
		return fmt.Errorf("discover: %w", err)
	}
	fmt.Fprintf(stdout, "discover: %d repositories probed, %d with a %s database, %d failed\n",
		stats.Processed+stats.Failed, stats.Rows, *language, stats.Failed)
	if stats.Skipped > 0 {
		fmt.Fprintf(stdout, "discover: %d unprobed (no workflow files on the default branch); no new database measurement\n",
			stats.Skipped)
	}
	// Stated rather than inferred from a shorter run: an unchanged answer still cost a round trip,
	// and a cache that quietly stopped working looks identical to one that never helped.
	spent := client.Stats()
	fmt.Fprintf(stdout, "discover: %d reads, %d answered unchanged\n",
		spent.Requests, spent.NotModified)
	if budget := spent.GraphQL; budget.Known {
		fmt.Fprintf(stdout, "discover: %d GraphQL points spent, %d of %d GraphQL points left\n",
			spent.Points, budget.Remaining, budget.Limit)
	}
	if b := spent.RateLimit; b.Known {
		fmt.Fprintf(stdout, "discover: %d of %d requests left, until %s\n",
			b.Remaining, b.Limit, b.ResetAt.UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintln(stdout, "discover: no REST budget was reported, so none is known")
	}
	// Reported rather than absorbed: a crawl that was held back and one that was not are different
	// evidence about whether the pace is set right.
	if spent.Waits > 0 {
		fmt.Fprintf(stdout, "discover: paced %d times, %s waiting\n",
			spent.Waits, spent.Waited.Round(time.Millisecond))
	}
	return nil
}

// defaultRound is how long a served crawl keeps every slot busy before it settles what it found, so
// reach and the interface's figures move at least this often while the workers never wait on them.
const defaultRound = 2 * time.Minute

// defaultConcurrency bounds simultaneous GitHub API and CodeQL work. Small enough that a
// laptop-class runner is not overwhelmed, large enough that a single slow repository does not
// serialize an entire organization behind it.
const defaultConcurrency = 4

// defaultAPIURL prefers the URL GitHub Actions injects, which is what makes this work
// unchanged against GitHub Enterprise Server.
func defaultAPIURL() string {
	if v := os.Getenv("GITHUB_API_URL"); v != "" {
		return v
	}
	return "https://api.github.com"
}

// githubToken reads the token GitHub Actions provides automatically, then the name the gh CLI
// honors, and finally asks the CLI itself.
//
// The last step lets a local run use the operator's gh credential instead of the anonymous API
// budget, which can silently miss private repositories.
//
// It returns "" when there is no credential anywhere, which reads whatever is public. That is a
// worse answer than an error and callers should say so.
func githubToken(ctx context.Context) string {
	if v := os.Getenv("GITHUB_TOKEN"); v != "" {
		return v
	}
	if v := os.Getenv("GH_TOKEN"); v != "" {
		return v
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return ""
	}
	// Bounded because this runs during startup, and a gh that never answers would otherwise
	// hang the server before it listens.
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	token, err := ghauth.Token(ctx, ghauth.Exec)
	if err != nil {
		return ""
	}
	return token
}

// githubPace spaces every paced read this process makes, since the budget is the token's, not a client's.
var githubPace = work.NewLimiter(0)

// githubUse is one thing this process reads GitHub for, and how the client reading it is built.
type githubUse struct {
	pool string
	// graphQL charges GraphQL to the pool as well as REST.
	graphQL bool
	// cache keeps validators in the store, so asking again about something unchanged costs no quota.
	cache bool
	// fallsBack is a read with a cheaper way round a short budget, a clone or a build, so it is never
	// retried after a refusal.
	fallsBack bool
	// unpaced does not wait on githubPace either, since that wait is the cost falling back avoids.
	unpaced bool
}

// What serve reads GitHub for. Every use paces on githubPace unless it falls back rather than wait.
var (
	enumerationReads  = githubUse{pool: work.PoolEnumeration, graphQL: true, cache: true}
	eventReads        = githubUse{pool: work.PoolEvents, cache: true}
	sourcePolicyReads = githubUse{pool: work.PoolFetching, fallsBack: true}
	treeReads         = githubUse{pool: work.PoolFetching, fallsBack: true, unpaced: true}
	codeScanningReads = githubUse{pool: work.PoolFetching, cache: true, fallsBack: true, unpaced: true}
	consistencyReads  = githubUse{pool: work.PoolConsistency, graphQL: true}
)

// githubReader is the client one use reads GitHub through, charged to that use's pool in pools.
func githubReader(ctx context.Context, apiURL string, s store.Backend, tokens ghapp.TokenSource,
	pools *work.TokenPools, use githubUse,
) *catalog.Client {
	c := newReader(ctx, apiURL, tokens)
	if use.cache {
		c.Cache = s.ResponseCache()
	}
	if !use.unpaced {
		c.Pace = githubPace
	}
	if use.fallsBack {
		c.MaxRetries = 0
	}
	c.REST = pools.Pool(use.pool, work.UnitREST)
	if use.graphQL {
		c.GraphQL = pools.Pool(use.pool, work.UnitGraphQL)
	}
	return c
}

// githubClient reads GitHub on this database's behalf, remembering validators in it so that asking
// again about something unchanged costs a round trip and no primary quota.
func githubClient(ctx context.Context, apiURL string, s store.Backend, tokens ghapp.TokenSource) *catalog.Client {
	c := githubReader(ctx, apiURL, s, tokens, processPools, enumerationReads)
	protectSources(s, c)
	return c
}

// readClient is githubClient with the route the operator chose, refusing a name it does not know.
//
// Refused rather than ignored: a misspelled route that silently fell back to the default would put
// the reader on a route they did not choose while the flag says otherwise.
func readClient(
	ctx context.Context, apiURL string, s store.Backend, route string, tokens ghapp.TokenSource,
) (*catalog.Client, error) {
	switch route {
	case "", catalog.RouteGraphQL, catalog.RouteREST:
	default:
		return nil, fmt.Errorf("read route %q is not %s, %s, or empty",
			route, catalog.RouteGraphQL, catalog.RouteREST)
	}
	c := githubClient(ctx, apiURL, s, tokens)
	c.Route = route
	return c, nil
}

// tokenTimeout bounds the gh call that reads the stored credential.
const tokenTimeout = 10 * time.Second

// logFailures reports failed jobs as they happen; a run over thousands of repositories that
// only summarizes at the end would surface a repeated failure as a single confusing number.
func logFailures(w io.Writer) func(work.Event) {
	return func(ev work.Event) {
		if ev.Kind == work.EventFailed {
			fmt.Fprintf(w, "  %s: %v\n", ev.Job.Repository, ev.Err)
		}
	}
}
