package simgithub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/setup"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// refused are the shapes of requests nothing answered.
func (s *Server) refusedShapes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.refused))
}

// reading is how many streams read the relay's channel.
func (r *relay) reading() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.readers)
}

// recording keeps what a setup.Reader writes, and writes it through.
type recording struct {
	store.Backend
	readings    map[string]store.SetupReading
	attachments map[string]string
	analyses    map[string]store.AnalysesSummary
}

func (r *recording) RecordAnalysesSummary(x store.AnalysesSummary) error {
	r.analyses[x.Repository] = x
	return r.Backend.RecordAnalysesSummary(x)
}

func (r *recording) RecordSetupReading(x store.SetupReading) error {
	r.readings[x.Repository] = x
	return r.Backend.RecordSetupReading(x)
}

func (r *recording) ReplaceSecurityConfigurations(account string, at time.Time, cfgs []store.SecurityConfiguration,
	attached []store.ConfigurationAttachment) error {
	for _, a := range attached {
		r.attachments[a.Repository] = a.Status
	}
	return r.Backend.ReplaceSecurityConfigurations(account, at, cfgs, attached)
}

// ABOM reads each repository's code scanning setup, and its organization's configurations, as the
// world holds them: a simulator answering every repository unreadable measures a crawl that spends
// none of the requests a real one does, and classifies nothing.
func TestABOMReadsTheWorldsCodeScanningSetupAsTheWorldHoldsIt(t *testing.T) {
	sim, _, app := simulated(t, 200)
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{BulkLoad: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	org := sim.World.Orgs()[0]
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{{Owner: org, Kind: store.AccountOrganization, Enabled: true}},
		store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	for _, r := range sim.World.Repositories(org) {
		if _, err := s.InsertOwnedRepository(r.FullName()); err != nil {
			t.Fatal(err)
		}
	}
	rec := &recording{Backend: s, readings: map[string]store.SetupReading{}, attachments: map[string]string{},
		analyses: map[string]store.AnalysesSummary{}}
	client := catalog.New(app.API, "", nil)
	client.Tokens = app
	reader := setup.Reader{Store: rec, Catalog: client}
	if err := reader.ReadConfigurations(ctx, org); err != nil {
		t.Fatalf("reading %s's configurations: %v", org, err)
	}
	c := setupCheck{t: t, ctx: ctx, client: client, rec: rec, counts: map[string]int{}}
	for _, r := range sim.World.Repositories(org) {
		if err := reader.Read(ctx, r.FullName()); err != nil {
			t.Errorf("reading %s's setup: %v", r.FullName(), err)
			continue
		}
		c.reading(r)
		c.surface(r)
	}
	counts := c.counts
	if len(rec.analyses) == 0 {
		t.Error("no repository's analyses were read")
	}
	for _, k := range []string{"unlicensed", "configured", "configured without Actions", "not-configured"} {
		if counts[k] == 0 {
			t.Errorf("no repository is %s: %v", k, counts)
		}
	}
	if refused := sim.refusedShapes(); len(refused) > 0 {
		t.Errorf("the simulator refused %v", refused)
	}
}

// setupCheck compares what ABOM read of one repository's setup with what the world holds.
type setupCheck struct {
	t      *testing.T
	ctx    context.Context
	client *catalog.Client
	rec    *recording
	counts map[string]int
}

// reading checks the setup reading itself, counting which kind of repository it was.
func (c setupCheck) reading(r *synthetic.Repo) {
	name, got := r.FullName(), c.rec.readings[r.FullName()]
	switch {
	case r.Visibility != "public" && !r.CodeSecurity:
		c.counts["unlicensed"]++
		if !strings.Contains(got.Unreadable, "Code Security must be enabled") {
			c.t.Errorf("unlicensed %s was read as %+v", name, got)
		}
	case r.DefaultSetup:
		c.counts["configured"]++
		if !slices.Contains(r.SetupLanguages, "actions") {
			c.counts["configured without Actions"]++
		}
		if got.State != "configured" || !slices.Equal(got.Languages, r.SetupLanguages) {
			c.t.Errorf("%s configures %v and was read as %+v", name, r.SetupLanguages, got)
		}
		c.analyses(r)
	default:
		c.counts["not-configured"]++
		if got.State != "not-configured" || !slices.Equal(got.Languages, r.SetupLanguages) {
			c.t.Errorf("%s would analyze %v and was read as %+v", name, r.SetupLanguages, got)
		}
	}
}

// analyses checks a configured repository's analyses: one per language, each naming no rule and no
// result, and none it never made.
func (c setupCheck) analyses(r *synthetic.Repo) {
	name := r.FullName()
	analyses, err := c.client.CodeQLAnalyses(c.ctx, name)
	categories := []string{}
	for _, a := range analyses {
		categories = append(categories, strings.TrimPrefix(a.Category, "/language:"))
	}
	if err != nil || !slices.Equal(categories, r.SetupLanguages) {
		c.t.Errorf("%s configures %v and its analyses are of %v, %v", name, r.SetupLanguages, categories, err)
	}
	for _, a := range analyses {
		sarif := filepath.Join(c.t.TempDir(), "analysis.sarif")
		if err := c.client.DownloadAnalysis(c.ctx, name, a.ID, sarif); err != nil {
			c.t.Errorf("downloading %s's analysis %d: %v", name, a.ID, err)
			continue
		}
		if rules, results := sarifContent(c.t, sarif); rules != 0 || results != 0 {
			c.t.Errorf("%s's analysis %d names %d rules and %d results; the simulator ran no CodeQL to say so",
				name, a.ID, rules, results)
		}
	}
	if err := c.client.DownloadAnalysis(c.ctx, name, r.ID*10+9, filepath.Join(c.t.TempDir(), "x.sarif")); !errors.Is(err, ghapp.ErrNotFound) {
		c.t.Errorf("%s answered an analysis it never made with %v, not GitHub's 404", name, err)
	}
}

// surface checks what else ABOM reads of the repository: its configuration, alerts, analyses
// summary, protected branches and Actions policy.
func (c setupCheck) surface(r *synthetic.Repo) {
	name := r.FullName()
	if status, attached := c.rec.attachments[name]; attached != r.DefaultSetup || (attached && status != "attached") {
		c.t.Errorf("%s configures default setup %v and its configuration was read as %q", name, r.DefaultSetup, status)
	}
	if r.Visibility == "public" || r.CodeSecurity {
		c.licensed(r)
	}
	protected, err := c.client.ProtectedBranches(c.ctx, name)
	if err != nil || (len(protected) == 1 && protected[0] == "main") != r.ProtectedDefault ||
		len(protected) > 1 {
		c.t.Errorf("%s protects its default branch %v and reads %v, %v", name, r.ProtectedDefault, protected, err)
	}
	if perms, err := c.client.ActionsPermissions(c.ctx, name); err != nil || !perms.Enabled {
		c.t.Errorf("%s's Actions policy reads %+v, %v", name, perms, err)
	}
}

// licensed checks what only a repository code scanning may read answers.
func (c setupCheck) licensed(r *synthetic.Repo) {
	name := r.FullName()
	cfg, err := c.client.RepositoryConfiguration(c.ctx, name)
	if _, err := c.client.CodeScanningAlerts(c.ctx, name); errors.Is(err, catalog.ErrNoAnalysis) == r.DefaultSetup ||
		(err != nil && !errors.Is(err, catalog.ErrNoAnalysis)) {
		c.t.Errorf("%s configures default setup %v and its alerts read %v", name, r.DefaultSetup, err)
	}
	if a, read := c.rec.analyses[name]; read && (a.Unreadable != "" || a.AdvancedKey != "" ||
		(a.ActionsDefaultAt != "") != (r.DefaultSetup && slices.Contains(r.SetupLanguages, "actions"))) {
		c.t.Errorf("%s configures default setup %v for %v and its analyses read %+v", name, r.DefaultSetup,
			r.SetupLanguages, a)
	}
	if err != nil || (cfg.Configuration != nil) != r.DefaultSetup {
		c.t.Errorf("%s configures default setup %v and its own configuration reads %+v, %v", name, r.DefaultSetup, cfg, err)
	}
}

// unmodeled are reads the App declares that a world deliberately does not answer, each with why. A
// read ABOM adds to the manifest fails the test below until the simulator answers it or is excused here.
var unmodeled = map[string]string{
	"GET /repos/{owner}/{repo}/dependency-graph/compare/{basehead}": "no discovery path reads it",
	"GET /repos/{owner}/{repo}/contents/{path}":                     "a world sets no CodeQL config file, the one file ABOM reads through it",
	"GET /repos/{owner}/{repo}/code-scanning/codeql/databases/{language}": "a world holds no database GitHub built, " +
		"so ABOM's own workers analyze every repository",
	"GET /orgs/{org}/memberships/{username}":                   "signing in is not simulated",
	"GET /orgs/{org}/teams/{team_slug}/memberships/{username}": "signing in is not simulated",
}

// Every REST read ABOM's App declares is answered, or named above as one a world does not model.
func TestEveryReadTheAppDeclaresIsAnsweredOrExcused(t *testing.T) {
	sim, srv, app := simulated(t, 40)
	org := sim.World.Orgs()[0]
	var repo *synthetic.Repo
	for _, r := range sim.World.Repositories(org) {
		if r.DefaultSetup && len(r.Times()) > 1 {
			repo = r
			break
		}
	}
	h := sim.cache.get(repo)
	head := synthetic.Head(h.times, sim.Now())
	token, err := app.AccountToken(context.Background(), org)
	if err != nil {
		t.Fatal(err)
	}
	values := strings.NewReplacer("{owner}", org, "{org}", org, "{username}", org, "{repo}", repo.Name,
		"{ref}", "HEAD", "{tree_sha}", h.trees[head], "{basehead}", h.ids[0]+"..."+h.ids[head], "{configuration_id}", "1",
		"{analysis_id}", strconv.FormatInt(repo.ID*10, 10), "{language}", "actions", "{path}", "README.md", "{team_slug}", "team")
	seen := map[string]bool{}
	for _, g := range ghapp.Permissions {
		for _, u := range g.Uses {
			for _, call := range strings.Split(u.Calls, ", ") {
				if !strings.HasPrefix(call, "GET /") || seen[call] {
					continue
				}
				seen[call] = true
				_, excused := unmodeled[call]
				path := values.Replace(strings.TrimPrefix(call, "GET "))
				if call == "GET /orgs/{org}/code-security/configurations/{configuration_id}/repositories" {
					path = strings.Replace(path, "/configurations/1/", fmt.Sprintf("/configurations/%d/", OrgConfigurationID(0)), 1)
				}
				req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v3"+path, nil)
				req.Header.Set("Authorization", "token "+token)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				answered := resp.StatusCode < 300
				if answered == excused {
					t.Errorf("%s answered %d, and is excused: %v", call, resp.StatusCode, excused)
				}
			}
		}
	}
	for call := range unmodeled {
		if !seen[call] {
			t.Errorf("%s is excused and the App no longer declares it", call)
		}
	}
}

// A refused read is named by what it asks for, with only what varies between repositories hidden, so
// the log says which read ABOM added rather than that one was.
func TestARefusedReadIsNamedByWhatItAsks(t *testing.T) {
	sim, srv, app := simulated(t, 20)
	org := sim.World.Orgs()[0]
	repo := sim.World.Repositories(org)[0].Name
	token, err := app.AccountToken(context.Background(), org)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/repos/" + org + "/" + repo + "/a-new-read",
		"/orgs/" + org + "/a-new/read", "/repos/" + org + "/" + repo + "/code-scanning/a-new-read/42"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v3"+path, nil)
		req.Header.Set("Authorization", "token "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	want := []string{"GET /api/v3/orgs/*/a-new/read", "GET /api/v3/repos/*/*/a-new-read",
		"GET /api/v3/repos/*/*/code-scanning/a-new-read/*"}
	if got := sim.refusedShapes(); !slices.Equal(got, want) {
		t.Errorf("refused %v, want %v", got, want)
	}
}

// sarifContent counts the rules a document's runs name and the results they report.
func sarifContent(t *testing.T, path string) (rules, results int) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version string `json:"version"`
		Runs    []struct {
			Tool struct {
				Driver struct {
					Rules []json.RawMessage `json:"rules"`
				} `json:"driver"`
				Extensions []struct {
					Rules []json.RawMessage `json:"rules"`
				} `json:"extensions"`
			} `json:"tool"`
			Results []json.RawMessage `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Version != "2.1.0" || len(doc.Runs) != 1 {
		t.Fatalf("%s is not one run of SARIF 2.1.0: %v %s", path, err, body)
	}
	run := doc.Runs[0]
	rules = len(run.Tool.Driver.Rules)
	for _, e := range run.Tool.Extensions {
		rules += len(e.Rules)
	}
	return rules, len(run.Results)
}
