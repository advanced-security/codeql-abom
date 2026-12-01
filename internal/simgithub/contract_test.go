package simgithub

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
	"github.com/advanced-security/codeql-abom/internal/synthetic/synthetictest"
)

var (
	keyOnce sync.Once
	key     *rsa.PrivateKey
	keyErr  error
)

// simulated serves a world of size repositories across orgs, the default's one where none are named,
// and answers the App ABOM reads it as.
func simulated(t *testing.T, size int, orgs ...string) (*Server, *httptest.Server, *ghapp.App) {
	t.Helper()
	keyOnce.Do(func() { key, keyErr = rsa.GenerateKey(rand.Reader, 2048) })
	if keyErr != nil {
		t.Fatal(keyErr)
	}
	sim := &Server{World: synthetictest.World(t, 21, size, orgs...), Started: time.Now(), Cache: t.TempDir(), Key: key,
		Limits: EnterpriseLimits}
	srv := httptest.NewServer(sim.Handler())
	t.Cleanup(srv.Close)
	api := srv.URL + "/api/v3"
	dir := filepath.Join(t.TempDir(), "github-app")
	if err := SaveApp(dir, api, key, "whsec"); err != nil {
		t.Fatal(err)
	}
	creds, err := ghapp.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return sim, srv, &ghapp.App{Credentials: creds, API: api}
}

// ABOM's own readers, reading as its App, list an organization the same over GraphQL and REST, find
// the commit the world says each repository holds, and clone it to the tree whose listing names the
// same content: a simulator that answers anything otherwise measures a different ABOM.
func TestABOMsOwnReadersReadTheWorldAsTheSimulatorServesIt(t *testing.T) {
	sim, srv, app := simulated(t, 40)
	ctx := context.Background()
	org := sim.World.Orgs()[0]
	graphql := listsTheWorld(t, ctx, sim, app, org)

	reader := catalog.New(app.API, "", nil)
	reader.Tokens = app
	checkout := &expand.Checkout{BaseURL: srv.URL, Tokens: app, Timeout: time.Minute}
	cloned := 0
	for i, r := range sim.World.Repositories(org) {
		if i%4 != 0 || r.Archived || r.Empty {
			continue
		}
		clonesAsListed(t, ctx, sim, reader, checkout, r, graphql[r.FullName()])
		cloned++
	}
	if cloned == 0 {
		t.Fatal("nothing was cloned")
	}

	var qs []catalog.RefQuestion
	var wantRefs []string
	for _, p := range sim.World.Publishers()[:8] {
		h := sim.cache.get(p.Repo)
		last := len(h.ids) - 1
		major := fmt.Sprintf("v%d", p.Releases[last].Major)
		qs = append(qs, catalog.RefQuestion{Owner: p.Owner, Repo: p.Name, Ref: major},
			catalog.RefQuestion{Owner: p.Owner, Repo: p.Name, Ref: "no-such-ref"})
		wantRefs = append(wantRefs, h.ids[last], "")
	}
	batch, err := reader.ResolveRefs(ctx, qs)
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range batch.Answers {
		if a.Commit != wantRefs[i] || (wantRefs[i] == "" && !a.Missing) {
			t.Errorf("%s/%s@%s resolves to %+v; want %q", qs[i].Owner, qs[i].Repo, qs[i].Ref, a, wantRefs[i])
		}
	}
	if refused := sim.refusedShapes(); len(refused) != 0 {
		t.Errorf("the simulator refused reads ABOM makes: %v", refused)
	}
}

// GitHub reads an owner and a repository name in any case, and so does the simulator: a clone URL
// spelling them otherwise than the world does is served that repository, not refused as unknown.
func TestACloneURLInAnotherCaseClonesTheRepository(t *testing.T) {
	sim, srv, app := simulated(t, 40)
	i := slices.IndexFunc(sim.World.Repositories(sim.World.Orgs()[0]), func(r *synthetic.Repo) bool {
		return !r.Archived && !r.Empty
	})
	r := sim.World.Repositories(sim.World.Orgs()[0])[i]
	checkout := &expand.Checkout{BaseURL: srv.URL, Tokens: app, Timeout: time.Minute}
	fetched, err := checkout.Fetch(context.Background(), filepath.Join(t.TempDir(), "src"),
		strings.ToUpper(r.Owner), strings.ToUpper(r.Name), "")
	if err != nil {
		t.Fatalf("cloning %s as %s/%s: %v", r.FullName(), strings.ToUpper(r.Owner), strings.ToUpper(r.Name), err)
	}
	h := sim.cache.get(r)
	if want := h.ids[synthetic.Head(h.times, sim.Now())]; fetched.SHA != want {
		t.Errorf("cloning %s in upper case checked out %s; its head is %s", r.FullName(), fetched.SHA, want)
	}
}

// A cursor is the client's to send, so one decoding to a place before the first lists from the start,
// as one that does not decode does, rather than panicking as a slice bound and losing the answer.
func TestANegativeCursorListsFromTheStart(t *testing.T) {
	sim, _, _ := simulated(t, 40)
	org := sim.World.Orgs()[0]
	r := httptest.NewRequest(http.MethodPost, "/api/graphql", nil)
	start := sim.listingPage(r, caller{}, org, "PUSHED_AT", "", 10)
	negative := base64.StdEncoding.EncodeToString([]byte("cursor:-1"))
	if got := sim.listingPage(r, caller{}, org, "PUSHED_AT", negative, 10); !reflect.DeepEqual(got, start) {
		t.Errorf("a negative cursor listed %v; want the first page, %v", got, start)
	}
}

// A page number is the client's to send too: one so far past the end that it overflows the place it
// starts at answers an empty page, not a panic.
func TestAPageFarPastTheEndIsEmpty(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/orgs/acme/repos?per_page=100&page=9223372036854775807", nil)
	page(w, r, []int{1, 2, 3}, nil)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("a page past the end answered %d: %s", w.Code, w.Body.String())
	}
}

// listsTheWorld lists an organization over GraphQL and REST, checks both name every unarchived
// repository the world holds, and returns the GraphQL listing by name.
func listsTheWorld(t *testing.T, ctx context.Context, sim *Server, app *ghapp.App, org string) map[string]catalog.Repository {
	t.Helper()
	read := func(route string) map[string]catalog.Repository {
		t.Helper()
		c := catalog.New(app.API, "", nil)
		c.Tokens, c.Route = app, route
		listing, err := c.ListAll(ctx, org)
		if err != nil {
			t.Fatalf("listing %s over %s: %v", org, route, err)
		}
		out := map[string]catalog.Repository{}
		for _, r := range listing.Repositories {
			out[r.FullName] = r
		}
		return out
	}
	graphql, rest := read(catalog.RouteGraphQL), read(catalog.RouteREST)
	var want []string
	for _, r := range sim.World.Repositories(org) {
		if !r.Archived {
			want = append(want, r.FullName())
		}
	}
	for route, got := range map[string]map[string]catalog.Repository{"graphql": graphql, "rest": rest} {
		names := slices.Sorted(maps.Keys(got))
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Errorf("%s lists %d repositories; the world holds %d unarchived:\n%v\n%v", route, len(names), len(want), names, want)
		}
	}

	return graphql
}

// clonesAsListed reads a repository's head and tree as ABOM does, clones it, and checks the clone
// holds what the listing and the tree say it does.
func clonesAsListed(t *testing.T, ctx context.Context, sim *Server, reader *catalog.Client,
	checkout *expand.Checkout, r *synthetic.Repo, listedAs catalog.Repository) {
	t.Helper()
	head, err := reader.HeadSHA(ctx, r.FullName())
	if err != nil {
		t.Fatalf("the head of %s: %v", r.FullName(), err)
	}
	h := sim.cache.get(r)
	if want := h.ids[synthetic.Head(h.times, sim.Now())]; head != want {
		t.Errorf("%s's head reads %s; the world holds %s", r.FullName(), head, want)
	}
	tree, err := reader.Tree(ctx, r.FullName(), head)
	if err != nil {
		t.Fatalf("the tree of %s: %v", r.FullName(), err)
	}
	listed := expand.Listing{Truncated: tree.Truncated}
	for _, e := range tree.Entries {
		listed.Entries = append(listed.Entries, expand.ListedEntry{Path: e.Path, Mode: e.Mode, Type: e.Type, SHA: e.SHA})
	}
	fetched, err := checkout.Fetch(ctx, filepath.Join(t.TempDir(), "src"), r.Owner, r.Name, "")
	if err != nil {
		t.Fatalf("cloning %s: %v", r.FullName(), err)
	}
	if fetched.SHA != head {
		t.Errorf("cloning %s checked out %s; its head is %s", r.FullName(), fetched.SHA, head)
	}
	holds := func(paths ...string) bool {
		for _, p := range paths {
			if _, err := os.Lstat(filepath.Join(fetched.Dir, p)); err == nil {
				return true
			}
		}
		return false
	}
	workflows, _ := filepath.Glob(filepath.Join(fetched.Dir, ".github", "workflows", "*.y*ml"))
	for what, pair := range map[string][2]*bool{
		"workflows":         {listedAs.HasWorkflows, ptr(len(workflows) > 0)},
		"an actions folder": {listedAs.HasActionsDir, ptr(holds(".github/actions"))},
		"a root action":     {listedAs.HasRootAction, ptr(holds("action.yml", "action.yaml"))},
	} {
		if pair[0] == nil || *pair[0] != *pair[1] {
			t.Errorf("%s is listed as holding %s = %v; its head holds %v", r.FullName(), what, pair[0], *pair[1])
		}
	}
	digest, err := expand.CheckoutDigest(fetched.Dir, checkout.SparsePatterns())
	if err != nil {
		t.Fatal(err)
	}
	if listing := expand.ListingDigest(listed, checkout.SparsePatterns()); listing != digest {
		t.Errorf("%s's listing reads as %s and its checkout as %s: no commit could be settled without a clone",
			r.FullName(), listing, digest)
	}
}

// A private repository is read only through its organization's installation, and a token lent for one
// repository reads nothing else, as GitHub confines them: a simulator that let a worker read beyond its
// grant would measure a crawl production could not run.
func TestARepositoryIsReadOnlyByATokenThatMayReadIt(t *testing.T) {
	sim, srv, app := simulated(t, 40, synthetic.Owner+"one", synthetic.Owner+"two")
	// Relative, as abom-sim serve is given it: git's http-backend runs elsewhere.
	t.Chdir(t.TempDir())
	sim.Cache = "cache"
	ctx := context.Background()
	var private, other, elsewhere *synthetic.Repo
	for _, r := range sim.World.Repositories(sim.World.Orgs()[0]) {
		if r.Visibility != "public" && !r.Empty && r.Kind == synthetic.KindConsumer {
			if private == nil {
				private = r
			} else if other == nil {
				other = r
			}
		}
	}
	for _, r := range sim.World.Repositories(sim.World.Orgs()[1]) {
		if r.Visibility != "public" && !r.Empty && r.Kind == synthetic.KindConsumer && elsewhere == nil {
			elsewhere = r
		}
	}
	whole, err := app.AccountToken(ctx, private.Owner)
	if err != nil {
		t.Fatal(err)
	}
	lent, err := app.RepositoryToken(ctx, private.Owner, private.Name)
	if err != nil || lent == "" {
		t.Fatalf("lending a token for %s: %q, %v", private.FullName(), lent, err)
	}
	fetch := func(r *synthetic.Repo, token string) error {
		c := &expand.Checkout{BaseURL: srv.URL, Timeout: time.Minute}
		if token != "" {
			c.Tokens = lentToken(token)
		}
		_, err := c.Fetch(ctx, filepath.Join(t.TempDir(), "src"), r.Owner, r.Name, "")
		return err
	}
	for _, tc := range []struct {
		repo    *synthetic.Repo
		token   string
		allowed bool
	}{
		{private, lent, true}, {other, lent, false}, {other, whole, true},
		{elsewhere, whole, false}, {private, "", false}, {sim.World.Publishers()[0].Repo, "", true},
	} {
		if err := fetch(tc.repo, tc.token); (err == nil) != tc.allowed {
			t.Errorf("cloning %s: %v, want allowed=%v", tc.repo.FullName(), err, tc.allowed)
		}
	}
}

func ptr(b bool) *bool { return &b }

type lentToken string

func (t lentToken) Token(context.Context, string) (string, bool, error)  { return string(t), true, nil }
func (t lentToken) AccountToken(context.Context, string) (string, error) { return string(t), nil }
func (lentToken) Reject(string) bool                                     { return false }

// GitHub budgets an unauthenticated caller by its address, so two callers share a budget only when they
// share an address, whichever IP version they reach it over.
func TestEachAnonymousAddressSpendsItsOwnBudget(t *testing.T) {
	sim, _, _ := simulated(t, 10)
	sim.Limits = Limits{Core: 10, GraphQL: 10, Anonymous: 1, Concurrent: 10}
	public := sim.World.Publishers()[0].FullName()
	read := func(addr string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v3/repos/"+public, nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		sim.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for _, addr := range []string{"192.0.2.1:1000", "192.0.2.2:1000", "[2001:db8::1]:1000", "[2001:db8::2]:1000"} {
		if code := read(addr); code != http.StatusOK {
			t.Errorf("the first anonymous read from %s answered %d", addr, code)
		}
	}
	if code := read("[2001:db8::1]:2000"); code != http.StatusForbidden {
		t.Errorf("a second anonymous read from 2001:db8::1 answered %d, past its budget of one", code)
	}
}

// An installation spends a budget, and once it is spent GitHub refuses until the hour resets; the
// headers ABOM paces itself by say so throughout.
func TestAnInstallationsBudgetRunsOutAsGitHubsDoes(t *testing.T) {
	sim, _, app := simulated(t, 10)
	sim.Limits = Limits{Core: 3, GraphQL: 3, Anonymous: 1, Concurrent: 10}
	reader := catalog.New(app.API, "", nil)
	reader.Tokens = app
	// Refused rather than waited out: the budget resets an hour from now.
	reader.MaxRetries = 0
	repo := sim.World.Repositories(sim.World.Orgs()[0])[2].FullName()
	var last error
	for range 4 {
		_, last = reader.HeadSHA(context.Background(), repo)
	}
	if last == nil || !strings.Contains(last.Error(), "rate limit") {
		t.Errorf("a fourth read of a budget of three = %v; want it refused for the rate limit", last)
	}
}

// ABOM reads a private repository's source only where GitHub reports code scanning licensed, and the
// simulator reports it as GitHub does: a world licensed everywhere would never exercise a refusal, and
// one licensed nowhere would analyze nothing.
func TestTheSourcePolicyAdmitsWhatTheWorldLicensesAndRefusesTheRest(t *testing.T) {
	sim, _, app := simulated(t, 200)
	reader := catalog.New(app.API, "", nil)
	reader.Tokens = app
	policy := &sourcepolicy.Policy{Read: reader, Owned: func(string) (bool, error) { return true, nil }}
	admitted, refused, public := 0, 0, 0
	for _, r := range sim.World.Repositories(sim.World.Orgs()[0]) {
		reason, err := policy.Admission(context.Background(), r.FullName())
		switch {
		case r.Visibility == "public":
			public++
			if reason != "public" {
				t.Errorf("public %s was admitted as %q, %v", r.FullName(), reason, err)
			}
		case r.CodeSecurity:
			admitted++
			if err != nil || !strings.Contains(reason, "enabled") {
				t.Errorf("licensed %s was admitted as %q, %v", r.FullName(), reason, err)
			}
		default:
			refused++
			if !sourcepolicy.IsDenied(err) {
				t.Errorf("unlicensed %s was admitted as %q, %v", r.FullName(), reason, err)
			}
		}
	}
	if admitted == 0 || refused == 0 || public == 0 {
		t.Errorf("%d licensed, %d unlicensed and %d public; the world should hold each", admitted, refused, public)
	}
}

// An empty repository is served as GitHub serves one, a repository holding no commit, so ABOM finds
// nothing to analyze there rather than a server that failed.
func TestAnEmptyRepositoryHoldsNothingToAnalyze(t *testing.T) {
	sim, srv, app := simulated(t, 200)
	org := sim.World.Orgs()[0]
	var empty *synthetic.Repo
	for _, r := range sim.World.Repositories(org) {
		if r.Empty && (r.Visibility == "public" || r.CodeSecurity) {
			empty = r
			break
		}
	}
	if empty == nil {
		t.Fatal("the world holds no empty repository ABOM may read")
	}
	checkout := &expand.Checkout{BaseURL: srv.URL, Tokens: app}
	_, err := checkout.Fetch(context.Background(), filepath.Join(t.TempDir(), "tree"), org, empty.Name, "")
	var nothing *expand.NothingToAnalyze
	if !errors.As(err, &nothing) {
		t.Errorf("cloning the empty %s: %v; want nothing to analyze", empty.FullName(), err)
	}
}

// A repository's history can leave the cache while a clone is still materializing it. A second clone
// then reads the history anew and must still wait for the first: two building the same directory
// remove each other's half-made repository, and both clones fail.
func TestARepositoryIsMaterializedOnceAtATimeEvenAfterItsHistoryIsEvicted(t *testing.T) {
	sim, _, _ := simulated(t, 20)
	repos := sim.World.Repositories(sim.World.Orgs()[0])
	a, b := repos[0], repos[1]
	sim.cache.entries, sim.cache.limit = map[string]*history{}, 1
	sim.cache.get(a)
	// As a clone materializing a holds it.
	release := sim.materializing.lock(a)
	sim.cache.get(b)

	done := make(chan error, 1)
	go func() {
		_, err := sim.materialize(context.Background(), a)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a second clone materialized %s while the first still was (%v)", a.FullName(), err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("materializing %s once the first clone was done: %v", a.FullName(), err)
	}
}
