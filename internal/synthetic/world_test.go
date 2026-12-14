package synthetic

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/advanced-security/codeql-abom/internal/lockfile"
)

var (
	corpusPool     *Pool
	corpusPoolErr  error
	corpusPoolOnce sync.Once
)

func pool(t *testing.T) *Pool {
	t.Helper()
	corpusPoolOnce.Do(func() { corpusPool, corpusPoolErr = LoadPool(filepath.Join("..", "..", "testdata", "corpus")) })
	if corpusPoolErr != nil {
		t.Fatal(corpusPoolErr)
	}
	return corpusPool
}

func world(t *testing.T, seed uint64, size int) *World {
	t.Helper()
	w, err := New(seed, size, DefaultProfile(), pool(t))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// sample is a spread of a world's repositories: every shared one, every publisher, and consumers.
func sample(w *World, consumers int) []*Repo {
	var out []*Repo
	for _, org := range w.Orgs() {
		all := w.Repositories(org)
		step := max(1, len(all)/consumers)
		for i := 0; i < len(all); i += step {
			out = append(out, all[i])
		}
	}
	for _, p := range w.Publishers() {
		out = append(out, p.Repo)
	}
	return out
}

// A world is named by everything it follows from, and two processes given those agree on every byte:
// the simulator and the oracle checking a crawl of it are different processes.
func TestTheSameSeedAlwaysMakesTheSameWorld(t *testing.T) {
	a, b := world(t, 7, 300), world(t, 7, 300)
	if a.ID != b.ID {
		t.Fatalf("one seed made worlds %s and %s", a.ID, b.ID)
	}
	for _, other := range []*World{world(t, 8, 300), world(t, 7, 301)} {
		if other.ID == a.ID {
			t.Errorf("a different seed or size made the same world %s", a.ID)
		}
	}
	for _, r := range sample(a, 25) {
		twin, ok := b.Repo(r.FullName())
		if !ok {
			t.Fatalf("%s is in one world and not its twin", r.FullName())
		}
		ha, errA := r.History()
		hb, errB := twin.History()
		if errA != nil || errB != nil {
			t.Fatal(errA, errB)
		}
		_, ia := IDs(ha)
		_, ib := IDs(hb)
		if !slices.Equal(ia, ib) {
			t.Errorf("%s has commits %v in one world and %v in its twin", r.FullName(), ia, ib)
		}
	}
}

// Every repository is found by its name, and its name is the one listed: an API answering for a
// repository the listing never named, or the reverse, is a world that disagrees with itself.
func TestEveryRepositoryIsFoundByTheNameItIsListedUnder(t *testing.T) {
	w := world(t, 1, 2000)
	seen := map[string]bool{}
	for _, org := range w.Orgs() {
		for _, r := range w.Repositories(org) {
			if seen[r.FullName()] {
				t.Fatalf("%s is listed twice", r.FullName())
			}
			seen[r.FullName()] = true
			got, ok := w.Repo(r.FullName())
			if !ok || got.FullName() != r.FullName() || got.ID != r.ID {
				t.Fatalf("%s is listed and not found by its name: %v, %v", r.FullName(), got, ok)
			}
		}
	}
	if len(seen) != 2000+2 {
		t.Errorf("the organization lists %d repositories; want 2000 and its two shared ones", len(seen))
	}
	for _, name := range []string{"sim--enterprise/payments-api-99999", "sim--enterprise/payments-api-0", "actions/checkout", "x"} {
		if _, ok := w.Repo(name); ok {
			t.Errorf("%s was found in a world that does not hold it", name)
		}
	}
}

// Nothing a world holds names an account outside it: a reference that escaped would be fetched from
// whatever GitHub a misconfigured crawl reaches, and analyze a stranger's repository.
func TestEveryReferenceAWorldWritesStaysInsideIt(t *testing.T) {
	w := world(t, 3, 400)
	for _, r := range sample(w, 40) {
		if !strings.HasPrefix(r.Owner, Owner) {
			t.Fatalf("%s is owned outside the world", r.FullName())
		}
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range h {
			for _, u := range c.Uses {
				owner, _, _ := strings.Cut(u.Target, "/")
				// One GitHub could not name names no account, so it is kept as written.
				if !strings.HasPrefix(u.Target, Owner) && !strings.HasPrefix(u.Target, "./") &&
					!strings.HasPrefix(u.Target, "docker://") && accountName.MatchString(owner) {
					t.Errorf("%s %s uses %q, outside the world", r.FullName(), u.Path, u.Target)
				}
			}
		}
	}
}

// Every workflow a world writes is a workflow, except the broken one it writes on purpose.
func TestEveryWorkflowParsesExceptTheOnesBrokenOnPurpose(t *testing.T) {
	w := world(t, 4, 400)
	for _, r := range sample(w, 40) {
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		if len(h) == 0 {
			continue
		}
		for p, f := range h[len(h)-1].Files {
			if !strings.HasSuffix(p, ".yml") || f.Mode == ModeLink || strings.HasSuffix(p, "/broken.yml") {
				continue
			}
			var doc yaml.Node
			if err := yaml.Unmarshal(f.Body, &doc); err != nil {
				t.Errorf("%s %s does not parse: %v\n%s", r.FullName(), p, err, f.Body)
			}
		}
	}
}

// A lock names, for each workflow, the commit each ref resolves to, and GitHub's own parser reads it;
// a pin to a commit names a commit the publisher holds.
func TestEveryLockAndPinNamesACommitThePublisherHolds(t *testing.T) {
	w := world(t, 5, 600)
	locks, pins := 0, 0
	for _, r := range sample(w, 120) {
		if r.Kind != KindConsumer {
			continue
		}
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range h {
			if f, ok := c.Files[".github/workflows/actions.lock"]; ok {
				locks++
				root := t.TempDir()
				if err := os.MkdirAll(filepath.Join(root, ".github", "workflows"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".github", "workflows", "actions.lock"), f.Body, 0o644); err != nil {
					t.Fatal(err)
				}
				lock, err := lockfile.Read(root)
				if err != nil || lock.Coverage == lockfile.Unsupported {
					t.Fatalf("%s's lock is unreadable (%v, %s):\n%s", r.FullName(), err, lock.Reason, f.Body)
				}
			}
			for _, u := range c.Uses {
				target, ref, ok := strings.Cut(u.Target, "@")
				if !ok || len(ref) != 40 {
					continue
				}
				pins++
				if _, commit, _, ok := w.resolve(target, ref); !ok || commit != ref {
					t.Errorf("%s pins %s to %s, which its publisher does not hold", r.FullName(), target, ref)
				}
			}
		}
	}
	if locks == 0 || pins == 0 {
		t.Errorf("the sample holds %d locks and %d pins; the check checked nothing", locks, pins)
	}
}

// No action reaches itself through the actions it uses: a cycle would be a graph no real ecosystem
// ships, and a walk of it that never ends.
func TestNoPublishedActionReachesItself(t *testing.T) {
	w := world(t, 6, 50)
	uses := map[string][]string{}
	for _, p := range w.Publishers() {
		h, err := p.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range h[len(h)-1].Uses {
			if q := w.publisherOf(strings.SplitN(u.Target, "@", 2)[0]); q != nil {
				uses[p.FullName()] = append(uses[p.FullName()], q.FullName())
			}
		}
	}
	var visit func(from string, path []string)
	visit = func(from string, path []string) {
		if slices.Contains(path, from) {
			t.Fatalf("%s reaches itself: %v", from, append(path, from))
		}
		for _, next := range uses[from] {
			visit(next, append(path, from))
		}
	}
	for p := range uses {
		visit(p, nil)
	}
}

// A commit that changes only source leaves every workflow and action as it was, which is what lets a
// crawl settle it from a tree listing without cloning; a change to a workflow is visible there.
func TestASourceOnlyCommitLeavesEveryWorkflowAsItWas(t *testing.T) {
	w := world(t, 9, 300)
	source, changed := 0, 0
	for _, r := range sample(w, 60) {
		if r.Kind != KindConsumer {
			continue
		}
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i < len(h); i++ {
			same := github(h[i-1].Files) == github(h[i].Files)
			switch {
			case h[i].Kind == KindSource && !same:
				t.Errorf("%s commit %d changed only source and its .github moved", r.FullName(), i)
			case h[i].Kind == KindSource:
				source++
			case !same:
				changed++
			}
		}
	}
	if source == 0 || changed == 0 {
		t.Errorf("%d source-only and %d workflow commits; want both kinds sampled", source, changed)
	}
}

func github(files map[string]File) string {
	keep := map[string]File{}
	for p, f := range files {
		if strings.HasPrefix(p, ".github/") {
			keep[p] = f
		}
	}
	return BuildTree(keep).SHA
}

// A world of the size the scale test targets is drawn and listed without rendering a single
// repository, so a simulator can list a hundred thousand of them on demand.
func TestAHundredThousandRepositoriesAreListedWithoutRenderingAny(t *testing.T) {
	w := world(t, 11, 100_000)
	n := 0
	for _, org := range w.Orgs() {
		for _, r := range w.Repositories(org) {
			if len(r.Times()) > 0 {
				n++
			}
		}
	}
	if n < 90_000 {
		t.Errorf("%d of 100000 repositories have a commit", n)
	}
	if rendered := w.renders.Load(); rendered != 0 {
		t.Errorf("listing a hundred thousand repositories rendered %d workflows and actions", rendered)
	}
}

// Two actions that use each other in the pool are released so that neither reaches itself, and what
// stands in for the reference that would have closed the cycle is still inside the world.
func TestActionsThatUseEachOtherInThePoolNeverReachThemselves(t *testing.T) {
	root := t.TempDir()
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	composite := "name: x\nruns:\n  using: composite\n  steps:\n    - uses: %s@v1\n"
	write("a/x/action.yml", strings.ReplaceAll(composite, "%s", "b/y"))
	write("b/y/action.yml", strings.ReplaceAll(composite, "%s", "a/x"))
	write("c/app/.github/workflows/ci.yml", "on: push\njobs:\n  b:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: a/x@v1\n      - uses: b/y@v1\n")
	p, err := LoadPool(root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(1, 5, DefaultProfile(), p)
	if err != nil {
		t.Fatal(err)
	}
	uses := map[string][]string{}
	for _, pub := range w.Publishers() {
		h, err := pub.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range h[len(h)-1].Uses {
			if !strings.HasPrefix(u.Target, Owner) {
				t.Errorf("%s uses %q, outside the world", pub.FullName(), u.Target)
			}
			if q := w.publisherOf(strings.SplitN(u.Target, "@", 2)[0]); q != nil {
				uses[pub.FullName()] = append(uses[pub.FullName()], q.FullName())
			}
		}
	}
	for from, to := range uses {
		for _, mid := range to {
			if mid == from || slices.Contains(uses[mid], from) {
				t.Errorf("%s reaches itself through %s: %v", from, mid, uses)
			}
		}
	}
}

// A listing reads a repository's layout without rendering it, and the layout is the rendered tree's:
// a listing claiming workflows the tree does not hold would send a crawl after nothing.
func TestALayoutIsWhatTheRenderedTreeHolds(t *testing.T) {
	w := world(t, 12, 300)
	for _, r := range sample(w, 60) {
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		for _, head := range []int{0, len(h) / 2, len(h) - 1} {
			if head < 0 || len(h) == 0 {
				continue
			}
			var want Layout
			for p := range h[head].Files {
				switch {
				case strings.HasPrefix(p, ".github/workflows/") && strings.Count(p, "/") == 2:
					want.Workflows = append(want.Workflows, path.Base(p))
				case strings.HasPrefix(p, ".github/actions/"):
					want.ActionsDir = true
				case p == "action.yml":
					want.RootAction = true
				}
			}
			slices.Sort(want.Workflows)
			if got := r.LayoutAt(head); !slices.Equal(got.Workflows, want.Workflows) ||
				got.ActionsDir != want.ActionsDir || got.RootAction != want.RootAction {
				t.Errorf("%s at %d is laid out %+v; its tree holds %+v", r.FullName(), head, got, want)
			}
		}
	}
}

// Rendering a history costs what its commits change, not its length times its files: a repository with
// two thousand commits is ordinary, and the simulator renders every history a crawl of 100,000 reads.
func TestAHistoryRendersWhatItsCommitsChange(t *testing.T) {
	w := world(t, 21, 200)
	var longest *Repo
	for _, r := range w.Repositories(w.Orgs()[0]) {
		if longest == nil || len(r.Times()) > len(longest.Times()) {
			longest = r
		}
	}
	before := w.renders.Load()
	h, err := longest.History()
	if err != nil {
		t.Fatal(err)
	}
	renders := w.renders.Load() - before
	changed := 0
	for i, c := range h {
		for p, f := range c.Files {
			if !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".yaml") {
				continue
			}
			if i == 0 || string(h[i-1].Files[p].Body) != string(f.Body) {
				changed++
			}
		}
	}
	if renders == 0 || renders > int64(2*changed+8) {
		t.Errorf("%s's %d commits change a workflow or action %d times and rendered %d", longest.FullName(), len(h),
			changed, renders)
	}
}

// What a commit renders from the last commit's work is what rendering it from nothing makes: a stale
// workflow would carry a reference its commit changed.
func TestAHistoryRenderedIncrementallyIsTheOneRenderedFromNothing(t *testing.T) {
	w := world(t, 5, 300)
	compared := 0
	for _, r := range sample(w, 40) {
		if r.Kind != KindConsumer {
			continue
		}
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		times := r.Times()
		err = w.replayConsumer(r, times, len(times)-1, func(i int, _, _ string, s *consumerState) error {
			s.rendered = nil
			files, _, err := w.renderConsumer(r, s)
			if err != nil {
				return err
			}
			if got, want := BuildTree(files).SHA, BuildTree(h[i].Files).SHA; got != want {
				t.Errorf("%s commit %d renders %s from nothing and %s from its parent", r.FullName(), i, got, want)
			}
			compared++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if compared < 200 {
		t.Errorf("compared %d commits; want a sample with history", compared)
	}
}

// A reference GitHub could not name stays as written and makes no publisher: the pool keeps one on
// purpose, and a publisher named after it is a repository no GitHub could hold.
func TestAReferenceGitHubCouldNotNameMakesNoPublisher(t *testing.T) {
	w := world(t, 3, 50)
	for _, p := range w.Publishers() {
		if !accountName.MatchString(strings.TrimPrefix(p.Owner, Owner)) || !repositoryName.MatchString(p.Name) {
			t.Errorf("the world publishes %s, which GitHub could not hold", p.FullName())
		}
	}
}

// worlds are what each world a test makes holds, as one digest of every repository's head. A
// generator that changes what a world holds bumps Generation, so a store marked with a world is
// never read against a different one under the same name; then the new digest is recorded here.
var worlds = map[string]string{
	"w-2e9c7ed645d9": "69053e6eff674aef",
}

func TestAWorldsNameChangesWithWhatItHolds(t *testing.T) {
	w := world(t, 1, 60)
	digest := sha256.New()
	var repos []*Repo
	for _, org := range w.Orgs() {
		repos = append(repos, w.Repositories(org)...)
	}
	for _, p := range w.Publishers() {
		repos = append(repos, p.Repo)
	}
	for _, r := range repos {
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		_, ids := IDs(h)
		fmt.Fprintf(digest, "%s %v\n", r.FullName(), ids)
	}
	got := hex.EncodeToString(digest.Sum(nil))[:16]
	want, recorded := worlds[w.ID]
	switch {
	case !recorded:
		t.Errorf("world %s (generation %d) holds %s; record it in worlds", w.ID, Generation, got)
	case got != want:
		t.Errorf("world %s holds %s where it held %s: bump Generation, then record the new world", w.ID, got, want)
	}
}

// A pool scraped from anywhere holds whatever was written; only what GitHub could name is a publisher.
func TestOnlyAReferenceGitHubCouldNameIsReadAsOne(t *testing.T) {
	for u, want := range map[string]string{
		"actions/checkout@v4":                 "actions/checkout",
		"Octo-Org/repo.js/sub/dir@main":       "octo-org/repo.js",
		"octo/r_1/.github/workflows/x.yml@v1": "octo/r_1",
		"$/actions/foo@v1":                    "",
		".github/actions/build":               "",
		"octo/$x@v1":                          "",
		"octo/.@v1":                           "",
		"octo/..@v1":                          "",
		"-octo/repo@v1":                       "",
		"octo-/repo@v1":                       "",
		"./.github/actions/build":             "",
		"docker://alpine:3":                   "",
		"${{ matrix.owner }}/repo@v1":         "",
		"octo/repo@${{ inputs.ref }}":         "",
	} {
		repo, _, _, ok := Reference(u)
		if ok != (want != "") || repo != want {
			t.Errorf("Reference(%q) = %q, %v; want %q", u, repo, ok, want)
		}
	}
}

// poolOf is a pool of the files given, each at its owner/repo/path.
func poolOf(t *testing.T, files map[string]string) (*Pool, error) {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return LoadPool(root)
}

// GitHub expands an alias where it is written, so an anchored step written again as an alias runs, and
// is read by ABOM, as a second use: the truth a world holds counts every use a reader of its files finds.
func TestAnAliasedStepIsAUseWhereverItIsWritten(t *testing.T) {
	p, err := poolOf(t, map[string]string{"acme/app/.github/workflows/ci.yml": `on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - &checkout
        uses: actions/checkout@v4
      - run: make
      - *checkout
`})
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(1, 30, DefaultProfile(), p)
	if err != nil {
		t.Fatal(err)
	}
	aliased := 0
	for _, r := range w.Repositories(w.Orgs()[0]) {
		h, err := r.History()
		if err != nil {
			t.Fatal(err)
		}
		if len(h) == 0 {
			continue
		}
		head := h[len(h)-1]
		for path, f := range head.Files {
			if !strings.HasPrefix(path, ".github/workflows/") || !strings.HasSuffix(path, ".yml") || f.Mode == ModeLink {
				continue
			}
			written := strings.Count(string(f.Body), "uses:") + strings.Count(string(f.Body), "*checkout")
			aliased += strings.Count(string(f.Body), "*checkout")
			counted := 0
			for _, u := range head.Uses {
				if u.Path == path {
					counted++
				}
			}
			if counted != written {
				t.Errorf("%s %s writes %d uses and its truth counts %d:\n%s", r.FullName(), path, written, counted, f.Body)
			}
		}
	}
	if aliased == 0 {
		t.Fatal("no repository's workflow holds the aliased step")
	}
}

// GitHub refuses a merge key, so a template written with one is not a workflow a world could hold.
func TestATemplateWrittenWithAMergeKeyIsNotInThePool(t *testing.T) {
	p, err := poolOf(t, map[string]string{
		"acme/app/.github/workflows/ci.yml": "on: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n",
		"acme/app/.github/workflows/merged.yml": `on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - &checkout
        uses: actions/checkout@v4
      - <<: *checkout
        with: {fetch-depth: 0}
`})
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range p.Workflows {
		if strings.HasSuffix(tmpl.Origin, "merged.yml") {
			t.Errorf("the pool holds %s, which GitHub refuses", tmpl.Origin)
		}
	}
	if len(p.Workflows) != 1 {
		t.Errorf("the pool holds %d workflows; want the one without a merge key", len(p.Workflows))
	}
}

// A recorded Demo history sits inside the corpus the pool is read from, and re-recording it must not
// change the synthetic worlds: its query test fixtures are no owner's repositories.
func TestARecordedScenarioIsNotInThePool(t *testing.T) {
	ci := "on: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n"
	alone, err := poolOf(t, map[string]string{"acme/app/.github/workflows/ci.yml": ci})
	if err != nil {
		t.Fatal(err)
	}
	beside, err := poolOf(t, map[string]string{
		"acme/app/.github/workflows/ci.yml": ci,
		"scenario/scenario.json":            "{}",
		"scenario/sessions/06/test/InsecureCommandsEnabled/action.yml": "name: fixture\nruns:\n  using: composite\n" +
			"  steps:\n    - uses: actions/cache@v4\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range slices.Concat(beside.Workflows, beside.Reusable, beside.Composite) {
		if strings.HasPrefix(tmpl.Origin, "scenario/") {
			t.Errorf("the pool holds %s, from a recorded scenario", tmpl.Origin)
		}
	}
	if beside.Digest != alone.Digest {
		t.Errorf("a recorded scenario beside the corpus changes the pool from %s to %s", alone.Digest, beside.Digest)
	}
}
