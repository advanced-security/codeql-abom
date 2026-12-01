package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/layout"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
)

// A database migrated in place and never crawled carries no boundary on any edge, because the
// only thing that classifies them runs inside a discovery cycle. Every boundary filter then
// answers nothing, which reads as "no cross-owner dependencies" rather than "never measured".
func TestServingClassifiesEdgesNoCycleHasClassified(t *testing.T) {
	db := prunableDB(t)
	if unclassifiedEdgeCount(t, db) == 0 {
		t.Fatal("fixture arrives classified, so this test would pass against an empty change")
	}

	serveUntilOpened(t, db)

	if n := unclassifiedEdgeCount(t, db); n != 0 {
		t.Errorf("%d edges unclassified after serving; a boundary filter would answer nothing", n)
	}
}

// A crawl that was running is remembered, and a restart does not act on the memory unless the
// operator asked it to. Resuming on its own spends rate limit, disk and every core on a decision
// nobody took at that moment.
func TestARunningCrawlIsNotResumedUnlessResumingWasConfigured(t *testing.T) {
	s := openStore(t)
	if err := s.SetDiscoveryIntent(true); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if shouldResume(s, false, &out, &out) {
		t.Error("discovery resumed without anybody configuring it to")
	}
	if !strings.Contains(out.String(), "left paused") {
		t.Errorf("a crawl that stopped resuming says nothing about it: %q", out.String())
	}
}

// Configured, it resumes — otherwise the preference is a control that does nothing.
func TestAConfiguredCrawlResumes(t *testing.T) {
	s := openStore(t)
	if err := s.SetDiscoveryIntent(true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDiscoveryResumeOnStart(true); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if !shouldResume(s, false, &out, &out) {
		t.Error("resume-on-start is set and the crawl did not resume")
	}
}

// The preference is about resuming, never about starting: an installation that was paused, or
// that nobody ever started, stays stopped however the preference is set.
func TestResumeOnStartDoesNotStartACrawlNobodyStarted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		intent func(*store.Store) error
	}{
		{"never started", func(*store.Store) error { return nil }},
		{"paused", func(s *store.Store) error { return s.SetDiscoveryIntent(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t)
			if err := tc.intent(s); err != nil {
				t.Fatal(err)
			}
			if err := s.SetDiscoveryResumeOnStart(true); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			if shouldResume(s, false, &out, &out) {
				t.Error("a crawl started that the operator had not started")
			}
		})
	}
}

// `--expand` is somebody asking on this invocation, which is explicit enough on its own.
func TestExpandStartsDiscoveryWhateverIsRecorded(t *testing.T) {
	s := openStore(t)

	var out bytes.Buffer
	if !shouldResume(s, true, &out, &out) {
		t.Error("--expand did not start discovery")
	}
}

// The loop learns of a declaration from the store every writer shares, so one saved in Settings,
// with `own`, or by another replica is read on the next cycle rather than when the period comes round.
func TestTheLoopTellsOneDeclarationFromTheNext(t *testing.T) {
	s := openStore(t)
	loop := &supervisor.Supervisor{}
	wireEnumeration(loop, nil, s, time.Hour)
	declare := func(accounts ...store.DeclaredAccount) (string, []string) {
		t.Helper()
		if err := s.DeclareOwnedScope(context.Background(), accounts, store.DeclaredByCLI); err != nil {
			t.Fatal(err)
		}
		version, owners, err := loop.Declared()
		if err != nil {
			t.Fatal(err)
		}
		return version, owners
	}
	whole := store.DeclaredAccount{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true}
	narrowed := whole
	narrowed.IncludesOnly, narrowed.Includes = true, []string{"one"}

	before, _ := declare(whole)
	after, owners := declare(narrowed, store.DeclaredAccount{Owner: "octo", Kind: store.AccountUser, Enabled: true})

	if before == "" || before == after {
		t.Errorf("the two declarations read as %q and %q, which the loop cannot tell apart", before, after)
	}
	if slices.Sort(owners); strings.Join(owners, ",") != "has-ghas,octo" {
		t.Errorf("owners = %v, want both accounts the declaration names", owners)
	}
}

// The loop and the Discovery button read the declared accounts with one set of options: each listing
// queues its account as soon as it is recorded, for the loop's pool to claim while the rest are listed,
// and leaves each repository's own readings to the loop's reader.
func TestTheLoopAndTheButtonQueueEachAccountAsItIsListed(t *testing.T) {
	for _, by := range []string{"the loop", "the button"} {
		t.Run(by, func(t *testing.T) {
			s := openStore(t)
			if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
				{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true},
				{Owner: "octo", Kind: store.AccountOrganization, Enabled: true}}, store.DeclaredByCLI); err != nil {
				t.Fatal(err)
			}
			queue := s.Frontier(store.FrontierOptions{})
			loop := &supervisor.Supervisor{Store: s, Queue: queue, Expander: &expand.Expander{Queue: queue, Store: s}}
			queuedFirst, read := -1, 0
			readOne := func(context.Context, string) error { read++; return nil }
			enumerateWith := enumeration(enumerate.Options{Store: s,
				Read: func(_ context.Context, account string, _ catalog.Marks) (catalog.Listing, error) {
					if account == "octo" {
						if err := s.DB().QueryRow(`SELECT COUNT(*) FROM abom_frontier WHERE depth = 0`).Scan(&queuedFirst); err != nil {
							t.Error(err)
						}
					}
					return catalog.Listing{Route: catalog.RouteGraphQL, Full: true, Repositories: []catalog.Repository{
						{FullName: account + "/one", DefaultBranch: "main"}, {FullName: account + "/two", DefaultBranch: "main"}}}, nil
				},
				Readings: &enumerate.Readings{Store: s, Setup: readOne,
					Branches: func(ctx context.Context, r string) ([]string, error) { return nil, readOne(ctx, r) }},
			}, loop)
			wireEnumeration(loop, enumerateWith, s, time.Hour)
			srv := &serve.Server{Store: s, Config: serve.Config{Enumeration: enumerateWith}}

			queued := 0
			if by == "the loop" {
				var err error
				if queued, err = loop.Enumerate(context.Background(), enumerate.Ask{}); err != nil {
					t.Fatal(err)
				}
			} else {
				r := httptest.NewRequest(http.MethodPost, "/api/owned-scope/enumerate", nil)
				r.Host = "127.0.0.1:8080"
				r.Header.Set("X-Abom-Control", "1")
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, r)
				var report enumerate.Report
				if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("the button answered %d: %s", rec.Code, rec.Body)
				}
				queued = report.Queued
			}

			if queuedFirst != 2 {
				t.Errorf("%d repositories were queued when the second account was listed; want the first account's two", queuedFirst)
			}
			if queued != 4 || read != 0 {
				t.Errorf("queued %d after %d readings; want 4 queued and none read by the listing", queued, read)
			}
			if got := loop.Readings.Progress().Pending; got != 4 {
				t.Errorf("%d repositories wait to be read beside the loop; want 4", got)
			}
		})
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{})
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	return s
}

// serveUntilOpened runs the open-time work and stops. The context is canceled before the call,
// so serve reaches its shutdown select immediately rather than waiting for a signal that a test
// has no way to send.
//
// The writer is locked because serve hands it to the goroutine that prints the listening banner
// and returns without waiting for it: reading a plain bytes.Buffer afterwards is a race, and the
// detector finds it every run.
func serveUntilOpened(t *testing.T, db string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := &lockedWriter{}
	if err := runServe(ctx, []string{"--db", db, "--addr", "127.0.0.1:0"}, out, out); err != nil {
		t.Fatalf("serve --db %s: %v (%s)", db, err, out.String())
	}
}

type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func unclassifiedEdgeCount(t *testing.T, db string) int {
	t.Helper()
	s, err := store.Open(db, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()
	var n int
	if err := s.DB().QueryRow(
		`SELECT COUNT(*) FROM abom_edge_live WHERE boundary IS NULL`).Scan(&n); err != nil {
		t.Fatalf("counting unclassified edges: %v", err)
	}
	return n
}

// The crawl recognizes a moved reference's content from one tree read, and a read that would wait
// out a rate limit is refused rather than retried: the clone it falls back to costs less.
func TestTheCrawlReadsTreesWithoutWaitingOutARateLimit(t *testing.T) {
	loop := &supervisor.Supervisor{Expander: &expand.Expander{}}

	wireTrees(context.Background(), loop, "https://api.example.test", nil)

	trees, ok := loop.Expander.Trees.(expand.GitHubTrees)
	if !ok || trees.Client == nil {
		t.Fatalf("the crawl reads no trees: %#v", loop.Expander.Trees)
	}
	if trees.Client.MaxRetries != 0 {
		t.Errorf("a tree read retries %d times; it should fall back to the clone", trees.Client.MaxRetries)
	}
}

// Every details page draws with Graphviz, so a server without it is a broken installation: it
// refuses to start and names the remedy rather than serving pages that cannot draw.
func TestServeRefusesToStartWithoutGraphviz(t *testing.T) {
	db := filepath.Join(t.TempDir(), "abom.db")
	t.Setenv("PATH", t.TempDir())
	// Bounded, so a server that wrongly starts stops and fails the test rather than hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := &lockedWriter{}
	err := runServe(ctx, []string{"--db", db, "--addr", "127.0.0.1:0"}, out, out)
	if err == nil {
		t.Fatalf("serve started without Graphviz: %s", out.String())
	}
	if !strings.Contains(err.Error(), "install Graphviz") {
		t.Errorf("serve refused without naming the remedy: %v", err)
	}
}

// The banner names the Graphviz it draws with, which is what a figure's bytes depend on.
func TestServeNamesTheGraphvizItDrawsWith(t *testing.T) {
	version, err := layout.Version(context.Background())
	if err != nil {
		t.Fatalf("Graphviz is required to run these tests: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := &lockedWriter{}
	db := filepath.Join(t.TempDir(), "abom.db")
	if err := runServe(ctx, []string{"--db", db, "--addr", "127.0.0.1:0"}, out, out); err != nil {
		t.Fatalf("serve: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "Graphviz "+version) {
		t.Errorf("the banner does not name Graphviz %s:\n%s", version, out.String())
	}
}

// A session runs its CLIs in the pack and confines the agent to paths read against it, so a path
// flag named relative to where the server started must reach neither relative: it is made absolute
// once, at parse, and nobody has to know to pass absolute paths.
func TestPathFlagsAreNamedFromWhereTheServerStarted(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, err := parseServeArgs([]string{"--db", "abom.db", "--custom-ql-dir", "ql/custom", "--work-dir", "work",
		"--cache-dir", "cache", "--database-cache-dir", "databases", "--codeql", "bin/codeql"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.discovery
	for name, got := range map[string]string{"--custom-ql-dir": d.customQLDir, "--work-dir": d.workDir,
		"--cache-dir": d.cacheDir, "--database-cache-dir": d.databaseCacheDir, "--codeql": d.codeqlPath} {
		if !filepath.IsAbs(got) {
			t.Errorf("%s reached the server as %q", name, got)
		}
	}
	bare, err := parseServeArgs([]string{"--db", "abom.db", "--codeql", "codeql"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if bare.discovery.codeqlPath != "codeql" || bare.discovery.workDir != "" {
		t.Errorf("a bare name or an absent flag changed: codeql %q, work dir %q",
			bare.discovery.codeqlPath, bare.discovery.workDir)
	}
}

// The local file seeds a fresh database for convenience. Refusing what it declares because of the
// role on record must not take the interface down with it: the interface is where a declaration
// the role supports is made. A file that cannot be a declaration at all still stops the server.
func TestALocalDeclarationTheRoleCannotSupportIsSkippedAndServingGoesOn(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "abom.db")
	s, err := store.Open(db, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceAccounts(store.Verification{Login: "octocat", Host: "github.com", VerifiedAt: time.Now().UTC(),
		Accounts: []store.Account{{Owner: "acme", Kind: store.AccountOrganization, Role: store.RoleMember,
			SecurityManager: "no"}}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	file := filepath.Join(dir, "abom.local.json")
	if err := os.WriteFile(file, []byte(`{"own": {"orgs": ["acme"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	served, err := openServeStore(serveConfig{dbPath: db}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer served.Close()
	if err := seedDeclaration(t.Context(), served, file, parityRole, &stderr); err != nil {
		t.Fatalf("a declaration the role cannot support stopped the server: %v", err)
	}
	declared, err := served.OwnedScope()
	if err != nil || len(declared) != 0 {
		t.Errorf("the refused declaration was written anyway: %+v, %v", declared, err)
	}
	if !strings.Contains(stderr.String(), file) || !strings.Contains(stderr.String(), "administer or maintain") {
		t.Errorf("serving went on without saying the file was refused, or why:\n%s", stderr.String())
	}

	if err := os.WriteFile(file, []byte(`{"own": {"users": ["acme"], "properties": [{"org": "acme", "match": [{"name": "team", "value": "x"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := seedDeclaration(t.Context(), served, file, parityRole, io.Discard); err == nil {
		t.Error("a file that cannot be a declaration at all no longer stops the server")
	}
}

// serveFlags is every flag serve parses, each with the default -help prints, or "" where it prints none.
func serveFlags(t *testing.T) map[string]string {
	t.Helper()
	for _, name := range []string{"ABOM_DB", "ABOM_WORKER_IMAGE", "COPILOT_CLI_PATH", "GITHUB_API_URL", store.WorldEnv} {
		t.Setenv(name, "")
	}
	// The image's home, so --worker-package-cache shows the default a coordinator in it takes.
	t.Setenv("HOME", "/home/abom")
	var help bytes.Buffer
	if _, err := parseServeArgs([]string{"-help"}, &help); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("serve -help: %v", err)
	}
	flags, name := map[string]string{}, ""
	for _, line := range strings.Split(help.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "  -"); ok {
			name, _, _ = strings.Cut(rest, " ")
			flags[name] = ""
		} else if m := flagDefault.FindStringSubmatch(line); m != nil && name != "" {
			flags[name] = m[1]
		}
	}
	if len(flags) < 50 {
		t.Fatalf("read only %d flags from serve -help; the help no longer reads as the flag package prints it", len(flags))
	}
	return flags
}

var flagDefault = regexp.MustCompile(`\(default ([^:].*)\)$`)

// serve's flags are the CLI a deployment is written against, so a rename, a dropped flag or a new
// default shows here and is changed on purpose. testdata/serve-help.txt is that surface.
func TestServesFlagsAndTheirDefaultsChangeOnlyOnPurpose(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "serve-help.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for name, value := range serveFlags(t) {
		// The ql-mcp pin moves with every CodeQL upgrade, and check-versions holds it to the CLI.
		got = append(got, name+"="+qlmcpPin.ReplaceAllString(value, "${1}<pinned>"))
	}
	slices.Sort(got)
	if shown := strings.Join(got, "\n") + "\n"; shown != string(want) {
		t.Errorf("serve's flags differ from testdata/serve-help.txt:\n%s", shown)
	}
}

// The chart is written against serve's flags, and a flag it renders that serve does not parse stops
// the coordinator at its first start in a cluster, which nothing before an install would show.
func TestEveryFlagTheChartRendersIsOneServeParses(t *testing.T) {
	templates := filepath.Join(repoRoot(t), "infra", "k8s", "helm", "codeql-abom", "templates")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(templates, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	helpers, coordinator := read("_helpers.tpl"), read("coordinator.yaml")
	listed := func(define, key string) []string {
		_, body, _ := strings.Cut(helpers, `define "`+define+`"`)
		body, _, _ = strings.Cut(body, "{{- end -}}")
		var out []string
		for _, m := range regexp.MustCompile(key+`: ([a-z-]+)`).FindAllStringSubmatch(body, -1) {
			out = append(out, m[1])
		}
		if len(out) == 0 {
			t.Fatalf("%s lists no %s; the chart no longer reads as this test expects", define, key)
		}
		return out
	}
	expand := map[string][]string{
		"{{ $pool.flags }}": listed("abom.pools", "flags"), "{{ .flag }}": listed("abom.apps", "flag"),
	}
	_, args, _ := strings.Cut(coordinator, "- serve\n")
	args, _, _ = strings.Cut(args, "\n          env:")
	var rendered []string
	for _, m := range regexp.MustCompile(`--((?:\{\{ [$.a-zA-Z]+ \}\}|[a-z0-9-])+)`).FindAllStringSubmatch(args, -1) {
		names := []string{m[1]}
		for template, values := range expand {
			if prefix, suffix, ok := strings.Cut(m[1], template); ok {
				names = nil
				for _, v := range values {
					names = append(names, prefix+v+suffix)
				}
			}
		}
		rendered = append(rendered, names...)
	}
	if len(rendered) < 30 {
		t.Fatalf("read only %d flags from the coordinator's arguments", len(rendered))
	}
	flags := serveFlags(t)
	for _, name := range rendered {
		if strings.Contains(name, "{{") {
			t.Errorf("--%s is rendered from a template this test cannot expand", name)
		} else if _, ok := flags[name]; !ok {
			t.Errorf("the chart renders --%s, which serve does not parse", name)
		}
	}
}

var qlmcpPin = regexp.MustCompile(`(codeql-development-mcp-server@)[0-9][^" ]*`)

// serve refuses a combination it could only honor by doing something else, and accepts the same
// flags where they apply.
func TestServeRefusesFlagsThatCannotApply(t *testing.T) {
	t.Setenv(oidcSecretEnv, "s")
	signedIn := []string{"--auth=oidc", "--oidc-issuer=https://login.example/t/v2.0", "--oidc-client-id=abom",
		"--oidc-redirect-url=https://abom.example/auth/callback"}
	for _, c := range []struct {
		why  string
		args []string
		// refused names what the refusal says; empty means serve starts.
		refused string
	}{
		// Without sign-in nobody is asked who they are, so ABOM listens on loopback alone.
		{"an address every interface reaches", []string{"--addr", "0.0.0.0:8080"}, "--auth"},
		{"an address with no host", []string{"--addr", ":8080"}, "--auth"},
		{"a network address", []string{"--addr", "10.0.0.5:8080"}, "--auth"},
		{"a name a network resolves", []string{"--addr", "abom.example:8080"}, "--auth"},
		{"relaxing the host check", []string{"--allow-remote-control"}, "--auth"},
		{"localhost", []string{"--addr", "localhost:8080"}, ""},
		{"loopback", []string{"--addr", "127.0.0.1:8099"}, ""},
		{"IPv6 loopback", []string{"--addr", "[::1]:8080"}, ""},
		{"a network address people sign in at", append([]string{"--addr", "0.0.0.0:8080"}, signedIn...), ""},
		// pprof serves the heap, which holds the provider's secret and every live session.
		{"diagnostics people sign in to", append([]string{"--diagnostics"}, signedIn...), "--diagnostics"},
		{"diagnostics on this machine", []string{"--diagnostics"}, ""},
		// A share outside zero to one, or a negative threshold, is not keeping everything or nothing.
		{"a share above all", []string{"--trace-ratio", "1.5"}, "--trace-ratio"},
		{"a negative share", []string{"--trace-ratio", "-0.1"}, "--trace-ratio"},
		{"a negative threshold", []string{"--trace-slow", "-1s"}, "--trace-slow"},
		{"a collector", []string{"--trace-endpoint", "http://127.0.0.1:4318", "--trace-slow", "5m",
			"--trace-ratio", "0.25"}, ""},
		// A trace names repositories and changes, so it leaves in the clear only for this machine or the cluster.
		{"a collector read in the clear", []string{"--trace-endpoint", "http://tempo:4318"}, "--trace-endpoint"},
		{"a collector in the cluster", []string{"--trace-endpoint", "http://tempo.monitoring.svc:4318"}, ""},
		{"a collector over TLS", []string{"--trace-endpoint", "https://collector.example/v1"}, ""},
		// A read pool is a connection of its own to the store the coordinator writes, which only
		// PostgreSQL offers.
		{"a read pool beside SQLite", []string{"--read-pool"}, "--read-pool reads a PostgreSQL store"},
		{"a read pool beside PostgreSQL", []string{"--db", "postgres://abom@primary/abom", "--read-pool"}, ""},
	} {
		_, err := parseServeArgs(append([]string{"--db", "abom.db"}, c.args...), io.Discard)
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s (%v) was refused: %v", c.why, c.args, err)
		case c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)):
			t.Errorf("%s (%v): %v; want it refused, naming %q", c.why, c.args, err, c.refused)
		}
	}
}

// A URL is printed in a banner, a log and an error, which are pasted into issues: none carries what
// was written into it as a credential.
func TestAPrintedURLCarriesNoCredential(t *testing.T) {
	const secret = "hunter2-in-a-url"
	for raw, want := range map[string]string{
		"https://abom:" + secret + "@api.example.test/api/v3?token=" + secret + "#" + secret: "https://api.example.test/api/v3",
		"http://tempo.monitoring.svc:4318":                                                   "http://tempo.monitoring.svc:4318",
	} {
		if got := redactURL(raw); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", raw, got, want)
		}
	}
	world := serveConfig{world: "w-0123456789ab", apiURL: "ftp://abom:" + secret + "@sim.example.test"}
	if err := readsWorld(context.Background(), world); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("a simulated world named at an unreadable URL said: %v", err)
	}
	if err := absoluteURL("--events-relay", "ftp://abom:"+secret+"@smee.example"); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("a relay named at an unreadable URL said: %v", err)
	}
}
