// Package corpus builds a populated ABOM database from the fixtures under testdata/corpus.
//
// Offline by construction:
// the expensive, non-deterministic half of a corpus is CodeQL, and its output is recorded beside
// the source trees by scripts/regenerate-corpus-fixtures.sh. Rebuilding is then pure Go, so CI can
// hold a populated database rather than gating only the empty half.
package corpus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/advisory"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/graph"
	"github.com/advanced-security/codeql-abom/internal/ingest"
	"github.com/advanced-security/codeql-abom/internal/lockfile"
	"github.com/advanced-security/codeql-abom/internal/scenario"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Options name one build.
type Options struct {
	// DB is the SQLite path or empty PostgreSQL URL to build into; a SQLite file is replaced.
	Database string
	// Fixtures is the recorded CodeQL output, beside the source trees it was recorded from.
	Fixtures string
	// Queries is where the query pack is laid out and the scenario replayed; empty skips both.
	Queries string
	// Without names facts to leave out: advisories, findings.
	Without map[string]bool
	// AuthzDir is a decision key directory the operator named; empty keeps the key beside a SQLite
	// database, which a rebuild starts over with it.
	AuthzDir string
	// Demo marks the database as Demo practice data before anything is written to it, so a build
	// that stops halfway is still refused by every ordinary command.
	Demo *store.DemoDataset
	// Out receives the counts of what was built.
	Out io.Writer
	// Root is the instance directory the scenario's placeholders resolve to; empty is the query pack's.
	Root string
	// Served limits which repositories runs analyze; nil serves all.
	Served func(string) bool
	// Prepare runs before anything is declared or ingested.
	Prepare func(store.Backend) error
	// Now is when the instance is built, an hour after its history ends; zero is now.
	Now time.Time
}

// Base is how long before the scenario's first control the corpus it ran over was built.
const Base = 24 * time.Hour

// Build replays the recorded fixtures into a fresh database.
func Build(o Options) error {
	if o.Out == nil {
		o.Out = io.Discard
	}
	recorded := filepath.Join(filepath.Dir(o.Fixtures), scenarioDir)
	history, clock, anchor, err := timeline(o, recorded)
	if err != nil {
		return err
	}
	if o.Without["findings"] && len(history.Controls) > 0 {
		return fmt.Errorf("--without=findings cannot replay the recorded scenario, whose runs report findings; " +
			"build without --queries")
	}
	s, err := openBuilt(o, clock)
	if err != nil {
		return err
	}
	defer s.Close()
	repos, err := Repositories(o.Fixtures)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return fmt.Errorf("no fixtures under %q; run scripts/regenerate-corpus-fixtures.sh", o.Fixtures)
	}
	if err := buildBase(o, s, repos); err != nil {
		return err
	}
	if o.Queries != "" {
		if err := layOutQueries(o.Queries, history.Began(), history.Scaffolded()); err != nil {
			return fmt.Errorf("laying out the query pack: %w", err)
		}
		if len(history.Controls) > 0 {
			if err := replay(o, s, recorded, o.Queries, repos, clock, anchor); err != nil {
				return fmt.Errorf("replaying the scenario: %w", err)
			}
		}
	}
	return report(o.Out, s, o.Database)
}

// timeline returns the scenario, its replay clock, and when the corpus was built.
func timeline(o Options, recorded string) (scenario.Scenario, *scenario.Clock, time.Time, error) {
	var history scenario.Scenario
	var span scenario.Offset
	if o.Queries != "" {
		var tools []scenario.ToolCall
		var err error
		if history, tools, err = scenario.Load(recorded); err != nil {
			return history, nil, time.Time{}, fmt.Errorf("reading the scenario: %w", err)
		}
		if span, err = scenario.Span(recorded, history, tools); err != nil {
			return history, nil, time.Time{}, fmt.Errorf("reading the scenario: %w", err)
		}
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	anchor := now.Add(-time.Hour).Add(-time.Duration(span) * time.Millisecond).Truncate(time.Millisecond)
	return history, scenario.NewClock(anchor.Add(-Base)), anchor, nil
}

// openBuilt is the fresh database the corpus is built into, stamping by clock.
func openBuilt(o Options, clock *scenario.Clock) (store.Backend, error) {
	if err := refuseANamedKeyAfter(o.AuthzDir, clock.Now()); err != nil {
		return nil, err
	}
	if err := resetCorpusDatabase(o.Database, o.AuthzDir == ""); err != nil {
		return nil, err
	}
	s, err := openCorpusStore(o.Database, o.AuthzDir, o.Demo != nil, clock.Now)
	if err != nil {
		return nil, err
	}
	if o.Demo != nil {
		if err := s.MarkDemo(*o.Demo); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	if store.IsPostgresTarget(o.Database) {
		if err := refuseWhenPopulated(s); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	return s, nil
}

// buildBase builds the corpus with no history: identity, declarations and crawl.
func buildBase(o Options, s store.Backend, repos []string) error {
	if o.Prepare != nil {
		if err := o.Prepare(s); err != nil {
			return err
		}
	}
	if err := s.DeclareOwnedScope(context.Background(), declaredAccounts(repos), store.DeclaredByCLI); err != nil {
		return fmt.Errorf("declaring the fixture accounts: %w", err)
	}
	if err := ingestFixtureRepositories(s, o.Fixtures, repos, o.Without); err != nil {
		return err
	}
	if err := recordPropertyScopeFacts(s); err != nil {
		return fmt.Errorf("recording what the property scopes judge: %w", err)
	}
	if err := recordCorpusAdvisories(s, o.Fixtures, o.Without); err != nil {
		return err
	}
	return rebuildCorpusGraph(s)
}

// replay builds the scenario's history over the corpus, through the server's own handlers.
func replay(o Options, s store.Backend, recorded, queries string, repos []string, clock *scenario.Clock,
	anchor time.Time) error {
	root := o.Root
	if root == "" {
		root = filepath.Dir(queries)
	}
	served := o.Served
	if served == nil {
		held := map[string]bool{}
		for _, r := range repos {
			held[r] = true
		}
		served = func(repository string) bool { return held[repository] }
	}
	instance := serve.Instance{Mode: serve.ModeDemo, Repositories: "simulated"}
	if o.Demo != nil {
		instance.Dataset, instance.Scenario = o.Demo.ID, o.Demo.Scenario
	}
	return scenario.Replay(context.Background(), scenario.Setup{
		Dir: recorded, Store: s, Clock: clock, Anchor: anchor, Pack: queries, Demo: root,
		Work: filepath.Join(root, "work"), Served: served, Instance: instance, Log: io.Discard,
	})
}

// Omitted reads a --without list into a set.
func Omitted(list string) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = true
		}
	}
	return out
}

// refuseWhenPopulated stops a replay into a PostgreSQL database that already holds anything.
func refuseWhenPopulated(s store.Backend) error {
	summary, err := s.Summary()
	if err != nil {
		return err
	}
	owned, err := s.OwnedScope()
	if err != nil {
		return err
	}
	if summary.Nodes != 0 || summary.Edges != 0 || summary.Findings != 0 ||
		summary.SeedRepos != 0 || summary.UpstreamRepos != 0 || len(owned) != 0 {
		return fmt.Errorf("refusing to replay fixtures into a populated PostgreSQL database")
	}
	return nil
}

// A key directory the operator named is theirs to replace, so one too new for the history is refused before any reset.
func refuseANamedKeyAfter(dir string, from time.Time) error {
	if dir == "" {
		return nil
	}
	b, err := authz.ReadBundle(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, k := range b.Keys {
		trusted, err := time.Parse(time.RFC3339Nano, k.NotBefore)
		if k.NotAfter != "" || err != nil || !trusted.After(from) {
			continue
		}
		return fmt.Errorf("the decision key %s in %s is trusted from %s, after this corpus's history begins at %s, "+
			"so it can sign none of it; name an empty directory with %s, or unset it to keep the key beside the database",
			k.KeyID, dir, k.NotBefore, from.Format(time.RFC3339Nano), authz.KeyDirEnv)
	}
	return nil
}

func resetCorpusDatabase(dbPath string, keyBeside bool) error {
	if store.IsPostgresTarget(dbPath) {
		return nil
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// The key beside the database signed only it, and is trusted from after the history a rebuild replays.
	if keyBeside {
		if dir := store.AuthzDirBeside(dbPath); dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
	}
	return os.MkdirAll(filepath.Dir(dbPath), 0o755)
}

func openCorpusStore(dbPath, authzDir string, demo bool, now func() time.Time) (store.Backend, error) {
	s, err := store.OpenBackend(dbPath, store.Options{Demo: demo, Now: now, AuthzDir: authzDir})
	if err != nil {
		return nil, fmt.Errorf("opening %q: %w", store.DatabaseLabel(dbPath), err)
	}
	if err := s.Migrate(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrating: %w", err)
	}
	return s, nil
}

func ingestFixtureRepositories(
	s store.Backend, fixtures string, repos []string, without map[string]bool,
) error {
	for _, r := range repos {
		if err := ingestRepository(s, fixtures, r, without); err != nil {
			return fmt.Errorf("%q: %w", r, err)
		}
	}
	return nil
}

func recordCorpusAdvisories(s store.Backend, fixtures string, without map[string]bool) error {
	if without["advisories"] {
		return nil
	}
	return recordAdvisories(s, filepath.Join(filepath.Dir(fixtures), "advisories.json"))
}

func rebuildCorpusGraph(s store.Backend) error {
	if _, err := s.ClassifyEdgeBoundaries(); err != nil {
		return fmt.Errorf("classifying boundaries: %w", err)
	}
	if _, err := s.LinkFindingsToNodes(); err != nil {
		return fmt.Errorf("linking findings: %w", err)
	}
	if _, err := (&graph.Builder{Store: s}).Rebuild(); err != nil {
		return fmt.Errorf("rebuilding aggregates: %w", err)
	}
	return nil
}

// declaredAccounts names every account the fixtures describe.
//
// Read from the trees rather than fixed in code, so adding an account is adding a directory.
// Declared rather than inferred, because nothing in ABOM happens until an operator claims
// ownership, and a data set that skipped that step would exercise a path no install takes.
// More than one, because an estate of a single account cannot exercise anything that compares
// two — and the interface groups by account throughout.
func declaredAccounts(repos []string) []store.DeclaredAccount {
	seen := map[string]bool{}
	owners := []string{}
	for _, r := range repos {
		owner, _, ok := strings.Cut(r, "/")
		if !ok || seen[owner] {
			continue
		}
		seen[owner] = true
		owners = append(owners, owner)
	}
	sort.Strings(owners)

	out := make([]store.DeclaredAccount, 0, len(owners))
	for _, owner := range owners {
		a := store.DeclaredAccount{Owner: owner, Kind: "organization", Enabled: true}
		if owner == propertyScopedAccount {
			a.IncludesOnly, a.Properties = true, propertyScopes
		}
		out = append(out, a)
	}
	return out
}

// propertyScopedAccount is declared by property rather than whole. Its scopes cover every one of
// its repositories between them, so no owned figure differs from declaring it whole.
const propertyScopedAccount = "acme-corp"

// The value acme-corp gives every repository nobody set otherwise.
const corpusDefaultTier = "standard"

var propertyScopes = []store.PropertyClause{
	{Terms: []store.PropertyTerm{{Name: "team", Value: "payments"}}},
	{Terms: []store.PropertyTerm{{Name: "review-tier", Value: corpusDefaultTier}}},
	// Declared before the schema said repository administrators can set it, so it is held.
	{Terms: []store.PropertyTerm{{Name: "cost-center", Value: "7"}}},
}

// recordPropertyScopeFacts writes what a listing and a schema read would have, after the
// declaration, which is the order they arrive in.
func recordPropertyScopeFacts(s store.Backend) error {
	if err := s.ReplacePropertySchema(propertyScopedAccount, []store.PropertyDefinition{
		{Name: "team", ValueType: "single_select", ValuesEditableBy: store.PropertyEditableByOrganization},
		{Name: "review-tier", ValueType: "single_select", ValuesEditableBy: store.PropertyEditableByOrganization,
			HasDefault: true, DefaultValue: corpusDefaultTier},
		{Name: "cost-center", ValueType: "string", ValuesEditableBy: "org_and_repo_actors"},
	}); err != nil {
		return err
	}
	for repo, values := range map[string][]store.PropertyValue{
		"acme-corp/payments":   {{Name: "team", Value: "payments"}, {Name: "review-tier", Value: "elevated"}, {Name: "cost-center", Value: "7"}},
		"acme-corp/storefront": {{Name: "team", Value: "storefront"}, {Name: "review-tier", Value: corpusDefaultTier}, {Name: "cost-center", Value: "7"}},
		"acme-corp/shared-ci":  {{Name: "review-tier", Value: corpusDefaultTier}},
	} {
		if err := s.ReplacePropertyValues(repo, values); err != nil {
			return err
		}
	}
	return s.RecordPropertyJudgement(propertyScopedAccount, 0)
}

func ingestRepository(s store.Backend, fixtures, full string, without map[string]bool) error {
	if _, err := s.InsertOwnedRepository(full); err != nil {
		return fmt.Errorf("recording ownership: %w", err)
	}

	// The lockfile is not CodeQL output, so no recording carries it; it is read from the source
	// tree beside them. Keyed by the fixture provenance rather than a commit, because a corpus
	// tree has no revision and a synthesized SHA would read as one.
	lock, workflows, err := lockfile.Survey(filepath.Join(filepath.Dir(fixtures), full))
	if err != nil {
		return fmt.Errorf("reading the lockfile: %w", err)
	}
	if err := s.RecordLockReading(full, "corpus-fixture", lockfile.Reader, store.LockCoverageRows(
		string(lock.Coverage), lock.Schema, lock.Digest, lock.Reason, workflows),
		store.LockGraphOf(lock)); err != nil {
		return fmt.Errorf("recording lock coverage: %w", err)
	}

	dir := filepath.Join(fixtures, strings.ReplaceAll(full, "/", "__"))
	w := s.NewWriter(0)
	ing := ingest.New(s, w)

	edges, err := os.Open(filepath.Join(dir, "edges.json"))
	if err != nil {
		return err
	}
	defer edges.Close()
	if _, err := ing.EdgesFromBQRS(edges, ingest.Options{
		Repository:    full,
		RepositoryURL: "https://github.com/" + full,
		Provenance:    "corpus-fixture",
	}); err != nil {
		return fmt.Errorf("edges: %w", err)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flushing edges: %w", err)
	}

	// Skipped rather than ingested and hidden: --without=findings exists to render the state of
	// a corpus that has none, and a database that held them anyway would render the other one.
	if !without["findings"] {
		sarif, err := os.Open(filepath.Join(dir, "findings.sarif"))
		if err != nil {
			return err
		}
		defer sarif.Close()
		runID, err := s.RecordQueryRun(store.QueryRun{
			QueryID: "corpus-fixture/findings", QueryVersion: "corpus-fixture", Repository: full,
			AnalysisMode: store.AnalysisModeRegular, RecordedBy: store.RecordedByCorpus,
		})
		if err != nil {
			return fmt.Errorf("recording the findings replay: %w", err)
		}
		if _, err := ing.FindingsFromSARIF(sarif, ingest.Options{Repository: full, QueryRunID: runID}); err != nil {
			return fmt.Errorf("findings: %w", err)
		}
	}

	// Recorded later than the rest, so a fixture written before it stays loadable rather than
	// failing the whole build on a file nobody regenerated yet.
	surface, err := os.Open(filepath.Join(dir, "surface.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer surface.Close()

	// Every observation names the run that produced it. This one replays a recording, so it says
	// so and leaves the CLI version empty: nothing here witnessed which CodeQL wrote the file,
	// and naming one would attest to something nobody checked.
	runID, err := s.RecordQueryRun(store.QueryRun{
		QueryID:      "abom/surface",
		QueryVersion: "corpus-fixture",
		Repository:   full,
		// The recording replays one repository's own checkout, which is the shape it was taken
		// from.
		AnalysisMode: store.AnalysisModeRegular,
		RecordedBy:   store.RecordedByCorpus,
	})
	if err != nil {
		return fmt.Errorf("recording the fixture run: %w", err)
	}
	if _, err := ing.ObservationsFromBQRS(surface, ingest.Options{
		Repository: full, QueryRunID: runID,
	}); err != nil {
		return fmt.Errorf("surface: %w", err)
	}
	return nil
}

// recordAdvisories stores a recorded GHSA response, which is the one fact the recorded CodeQL
// output cannot carry.
//
// Absent rather than empty is a legitimate corpus: an operator who has never refreshed advisories
// has none, and that has to stay buildable. A malformed one is not, so it is reported.
func recordAdvisories(s store.Backend, path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading advisories: %w", err)
	}
	defer f.Close()

	advisories, err := advisory.Parse(f)
	if err != nil {
		return fmt.Errorf("parsing %q: %w", path, err)
	}
	if _, err := s.AddAdvisories(ingest.Advisories(advisories)); err != nil {
		return fmt.Errorf("recording advisories: %w", err)
	}
	return nil
}

// Repositories lists the repositories the fixture directory holds, as `owner/name`.
func Repositories(fixtures string) ([]string, error) {
	entries, err := os.ReadDir(fixtures)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", fixtures, err)
	}
	out := []string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		out = append(out, strings.Replace(e.Name(), "__", "/", 1))
	}
	sort.Strings(out)
	return out, nil
}

// report prints what was built, because a builder that says only "done" is one nobody notices has
// started producing an empty database.
//
// The path is quoted rather than interpolated: it arrives from a flag, and a newline in it would
// otherwise forge a line that reads like the tool's own.
func report(w io.Writer, s store.Backend, dbPath string) error {
	counts, err := s.CorpusCounts()
	if err != nil {
		return err
	}
	for _, c := range counts {
		fmt.Fprintf(w, "%-20s %5d\n", c.Label, c.Count)
	}
	fmt.Fprintf(w, "corpus: %q\n", store.DatabaseLabel(dbPath))
	return nil
}
