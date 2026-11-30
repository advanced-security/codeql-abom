package expand

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// requireGit states a prerequisite of `make test` rather than sniffing for one.
//
// These tests clone from a local path to exercise checkout against git itself, which is the only
// thing that proves the argument order and the error text. Skipping when git is absent would let
// the suite report success having quietly stopped testing the part most likely to break.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is not on PATH, and these tests need it: %v", err)
	}
}

// originRepo builds a real git repository on disk so checkout behavior is exercised against
// git itself rather than a mock of it. Cloning from a local path keeps the test hermetic.
func originRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	requireGit(t)

	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("creating %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	for _, args := range [][]string{
		{"init", "--initial-branch=main"},
		{"config", "user.email", "abom@example.test"},
		{"config", "user.name", "ABOM Test"},
		{"add", "-A"},
		{"commit", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func newCheckout(t *testing.T, origin string) *Checkout {
	t.Helper()
	return &Checkout{BaseURL: filepath.Dir(origin)}
}

func fetch(t *testing.T, origin string) Tree {
	t.Helper()
	c := newCheckout(t, origin)
	tree, err := c.Fetch(context.Background(), filepath.Join(t.TempDir(), "work"),
		"", filepath.Base(origin), "")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	return tree
}

func exists(t *testing.T, dir, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// An actions database needs the action manifest and any workflows; nothing else in the tree
// contributes, and downloading it would dominate the cost of a large expansion.
func TestFetchTakesOnlyActionsContent(t *testing.T) {
	origin := originRepo(t, map[string]string{
		"action.yml":                "name: test\nruns:\n  using: node20\n",
		".github/workflows/ci.yml":  "on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n",
		"src/main.js":               "console.log('irrelevant')\n",
		"docs/guide.md":             "# irrelevant\n",
		"vendor/big/library.min.js": "irrelevant\n",
	})

	tree := fetch(t, origin)

	for _, want := range []string{"action.yml", ".github/workflows/ci.yml"} {
		if !exists(t, tree.Dir, want) {
			t.Errorf("%s missing from checkout", want)
		}
	}
	for _, unwanted := range []string{"src/main.js", "docs/guide.md", "vendor/big/library.min.js"} {
		if exists(t, tree.Dir, unwanted) {
			t.Errorf("%s should not have been checked out", unwanted)
		}
	}
}

// The SHA is what makes a later drift check possible, so it has to be the real commit.
func TestFetchResolvesHeadSHA(t *testing.T) {
	origin := originRepo(t, map[string]string{"action.yml": "name: test\n"})

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = origin
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	want := strings.TrimSpace(string(out))

	tree := fetch(t, origin)
	if tree.SHA != want {
		t.Errorf("SHA = %q, want %q", tree.SHA, want)
	}
	if tree.Ref != "HEAD" {
		t.Errorf("Ref = %q, want HEAD", tree.Ref)
	}
}

// Composite actions frequently live in subdirectories and reference their siblings by relative
// path, so taking manifests at any depth avoids a needless second pass.
func TestFetchTakesNestedActionManifests(t *testing.T) {
	origin := originRepo(t, map[string]string{
		"setup-gradle/action.yml":           "name: setup\n",
		"dependency-submission/action.yaml": "name: submit\n",
		"setup-gradle/dist/index.js":        "irrelevant\n",
	})

	tree := fetch(t, origin)

	for _, want := range []string{"setup-gradle/action.yml", "dependency-submission/action.yaml"} {
		if !exists(t, tree.Dir, want) {
			t.Errorf("%s missing from checkout", want)
		}
	}
	if exists(t, tree.Dir, "setup-gradle/dist/index.js") {
		t.Error("bundled javascript should not have been checked out")
	}
}

// A repository holding neither workflows nor an action manifest has a permanent answer, and the
// commit it was read at: for an owned repository that is a reading, not a failure.
func TestFetchReportsNothingToAnalyze(t *testing.T) {
	origin := originRepo(t, map[string]string{"src/main.js": "console.log(1)\n"})

	c := newCheckout(t, origin)
	_, err := c.Fetch(context.Background(), filepath.Join(t.TempDir(), "work"),
		"", filepath.Base(origin), "")
	if !IsUnavailable(err) {
		t.Fatalf("err = %v, want an unavailable error", err)
	}
	var nothing *NothingToAnalyze
	if !errors.As(err, &nothing) {
		t.Fatalf("err = %v, want it to say there is nothing to analyze", err)
	}
	if want := headOf(t, origin); nothing.Tree.SHA != want || nothing.Tree.Ref != store.HeadRef {
		t.Errorf("read at %q of %q, want %s of %s", nothing.Tree.SHA, nothing.Tree.Ref, want, store.HeadRef)
	}
}

// A checkout lost before it can be read isn't evidence the repository has no workflows.
func TestFetchReportsAnUnreadableTreeAsRetryable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git stand-in is a shell script")
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "git")
	script := `#!/bin/sh
if [ "$1" = rev-parse ]; then
	mv ../work ../moved || exit 1
	echo 0123456789abcdef0123456789abcdef01234567
fi
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Checkout{Git: stub}
	_, err := c.Fetch(context.Background(), filepath.Join(dir, "work"), "o", "r", "")
	if !errors.Is(err, os.ErrNotExist) || IsUnavailable(err) {
		t.Errorf("Fetch = %v, want a retryable error preserving the filesystem cause", err)
	}
}

// Actions content is what the extractor indexes, not any file under .github: a repository holding
// only secret scanning or code scanning configuration there made `codeql database create` exit 32,
// "detected code written in GitHub Actions but could not process any of it", and read as a failure.
func TestOnlyWhatTheExtractorIndexesIsActionsContent(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"secret scanning configuration": {map[string]string{".github/secret_scanning.yml": "paths-ignore: []\n"}, false},
		"code scanning configuration":   {map[string]string{".github/codeql-config.yml": "name: x\n"}, false},
		"Dependabot and owners":         {map[string]string{".github/dependabot.yml": "version: 2\n", ".github/CODEOWNERS": "* @o\n"}, false},
		"a workflow below workflows":    {map[string]string{".github/workflows/nested/ci.yml": "on: push\n"}, false},
		"a workflow":                    {map[string]string{".github/workflows/ci.yml": "on: push\n"}, true},
		"a .yaml workflow":              {map[string]string{".github/workflows/ci.yaml": "on: push\n"}, true},
		"a reusable workflow":           {map[string]string{".github/reusable_workflows/o/r/w.yml": "on: workflow_call\n"}, true},
		"an action in .github":          {map[string]string{".github/actions/setup/action.yml": "runs:\n  using: composite\n"}, true},
		"an action at the root":         {map[string]string{"action.yaml": "runs:\n  using: node20\n"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			origin := originRepo(t, c.files)
			_, err := newCheckout(t, origin).Fetch(context.Background(), filepath.Join(t.TempDir(), "work"),
				"", filepath.Base(origin), "")
			var nothing *NothingToAnalyze
			if got := !errors.As(err, &nothing); got != c.want || (c.want && err != nil) {
				t.Errorf("err = %v, want actions content %v", err, c.want)
			}
		})
	}
}

func headOf(t *testing.T, repo string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// An unborn default branch is a fact about the repository; retried, codeql-clone spent ten attempts.
func TestFetchReportsARepositoryWithNoCommitAsUnavailable(t *testing.T) {
	requireGit(t)
	origin := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatalf("creating %s: %v", origin, err)
	}
	cmd := exec.Command("git", "init", "--initial-branch=main")
	cmd.Dir = origin
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	c := newCheckout(t, origin)
	_, err := c.Fetch(context.Background(), filepath.Join(t.TempDir(), "work"),
		"", filepath.Base(origin), "")
	if !IsUnavailable(err) {
		t.Fatalf("err = %v, want an unavailable error", err)
	}
	if !strings.Contains(err.Error(), "no commit") {
		t.Errorf("reason = %q, want it to say the default branch has no commit", err)
	}
	// An answer, not a failure, so it does not repeat git's "fatal:" at the reader.
	if strings.Contains(err.Error(), "fatal") {
		t.Errorf("reason = %q, which carries git's own error for a known answer", err)
	}
	// Nothing to analyze, and no commit to say it of.
	var nothing *NothingToAnalyze
	if !errors.As(err, &nothing) || nothing.Tree.SHA != "" {
		t.Errorf("err = %v, want nothing to analyze with no commit", err)
	}
}

// An owned repository with no commit has nothing to analyze, which is a reading rather than a
// failure: settled, with its reason, and no attempt charged.
func TestTheCrawlSettlesAnOwnedRepositoryWithNoCommitAsNothingToAnalyze(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	origin := filepath.Join(base, "octo", "unborn")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatalf("creating %s: %v", origin, err)
	}
	cmd := exec.Command("git", "init", "--initial-branch=main")
	cmd.Dir = origin
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	h := newHarness(t)
	h.expander.Fetcher = &Checkout{BaseURL: base}
	h.enqueue(item("octo", "unborn", "", 0))

	stats := h.run(10)

	status, sha, attempts := statusOf(t, h.store, "octo/unborn")
	if status != store.StatusNothing || attempts != 0 || sha != "" {
		t.Errorf("status = %q at %q after %d attempts, want nothing to analyze, no commit and no attempt",
			status, sha, attempts)
	}
	var reason string
	if err := h.store.DB().QueryRow(
		`SELECT COALESCE(reason, '') FROM abom_frontier WHERE node_key = 'octo/unborn'`).
		Scan(&reason); err != nil {
		t.Fatalf("reading reason: %v", err)
	}
	if !strings.Contains(reason, "no commit on its default branch") {
		t.Errorf("reason = %q, want the repository fact", reason)
	}
	if stats.Nothing != 1 || stats.Unavailable != 0 || stats.Failed != 0 {
		t.Errorf("nothing = %d, unavailable = %d, failed = %d, want 1, 0 and 0",
			stats.Nothing, stats.Unavailable, stats.Failed)
	}
}

// An owned repository with no workflow and no action manifest was read in full. It is recorded at
// the commit it was read at, so a push that adds a workflow is a change from nothing; and no run
// is recorded, because CodeQL refuses to build a database from no Actions source.
func TestAnOwnedRepositoryWithNoWorkflowsIsReadAtItsCommit(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	origin := filepath.Join(base, "octo", "docs")
	built := originRepo(t, map[string]string{"README.md": "docs\n"})
	if err := os.MkdirAll(filepath.Dir(origin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(built, origin); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.expander.Fetcher = &Checkout{BaseURL: base}
	h.enqueue(item("octo", "docs", "", 0))

	h.run(10)

	status, sha, attempts := statusOf(t, h.store, "octo/docs")
	if status != store.StatusNothing || sha != headOf(t, origin) || attempts != 0 {
		t.Errorf("status = %q at %q after %d attempts, want nothing to analyze at %s",
			status, sha, attempts, headOf(t, origin))
	}
	var analyzedAt, checkedAt sql.NullString
	var count, runs int
	if err := h.store.DB().QueryRow(`SELECT analyzed_at, checked_at, analysis_count FROM abom_frontier
		WHERE node_key = 'octo/docs'`).Scan(&analyzedAt, &checkedAt, &count); err != nil {
		t.Fatal(err)
	}
	if analyzedAt.Valid || checkedAt.Valid || count != 0 {
		t.Errorf("analyzed_at %v, checked_at %v, analysis_count %d: a reading must not stand in for an analysis or a probe",
			analyzedAt, checkedAt, count)
	}
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM abom_query_run`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Errorf("%d runs recorded for a repository nothing was run against", runs)
	}
}

// What a workflow names is a dependency, and one with nothing to run cannot be run: for it,
// unavailable is the right answer still.
func TestADependencyWithNoWorkflowsIsStillUnavailable(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	origin := filepath.Join(base, "octo", "lib")
	built := originRepo(t, map[string]string{"src/main.js": "console.log(1)\n"})
	if err := os.MkdirAll(filepath.Dir(origin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(built, origin); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.expander.Fetcher = &Checkout{BaseURL: base}
	h.enqueue(item("octo", "lib", "", 1))

	stats := h.run(10)

	if status, _, _ := statusOf(t, h.store, "octo/lib"); status != store.StatusUnavailable {
		t.Errorf("status = %q, want unavailable", status)
	}
	if stats.Unavailable != 1 || stats.Nothing != 0 {
		t.Errorf("unavailable = %d, nothing = %d, want 1 and 0", stats.Unavailable, stats.Nothing)
	}
}

// One checkout answers both the owned repository and a workflow somebody calls in it. The
// repository has nothing to analyze; the workflow it was asked for does not exist there.
func TestOneCheckoutWithNothingSettlesTheRepositoryAndFailsTheDependency(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	origin := filepath.Join(base, "octo", "docs")
	built := originRepo(t, map[string]string{"README.md": "docs\n"})
	if err := os.MkdirAll(filepath.Dir(origin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(built, origin); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.expander.Fetcher = &Checkout{BaseURL: base}
	h.enqueue(item("octo", "docs", "", 0), item("octo", "docs", ".github/workflows/ci.yml", 1))

	stats := h.run(10)

	if status, _, _ := statusOf(t, h.store, "octo/docs"); status != store.StatusNothing {
		t.Errorf("repository status = %q, want nothing to analyze", status)
	}
	if status, _, _ := statusOf(t, h.store, "octo/docs/.github/workflows/ci.yml"); status != store.StatusUnavailable {
		t.Errorf("dependency status = %q, want unavailable", status)
	}
	if stats.Nothing != 1 {
		t.Errorf("nothing = %d, want the one checkout", stats.Nothing)
	}
}

// A deleted, renamed or private repository is likewise permanent: retrying costs quota and
// cannot succeed.
func TestFetchReportsMissingRepository(t *testing.T) {
	requireGit(t)
	c := &Checkout{BaseURL: t.TempDir()}

	_, err := c.Fetch(context.Background(), filepath.Join(t.TempDir(), "work"),
		"", "does-not-exist", "")
	if !IsUnavailable(err) {
		t.Fatalf("err = %v, want an unavailable error", err)
	}
}

// git writes a repository's links as links, and the extractor follows one wherever it points, so a
// link could put any file the worker can read into the database it builds, and a link to a directory
// holding it makes a walk that doubles at every level. One naming a file inside is kept: a composite
// action may link its manifest to another on purpose.
func TestACheckoutKeepsOnlyLinksToFilesInsideIt(t *testing.T) {
	origin := originRepo(t, map[string]string{
		".github/workflows/ci.yml": "on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n",
		"actions/real/action.yml":  "name: real\nruns:\n  using: node20\n  main: index.js\n",
	})
	secret := filepath.Join(t.TempDir(), "secret.yml")
	if err := os.WriteFile(secret, []byte("token: hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		".github/workflows/absolute.yml": secret,
		".github/workflows/climbs.yml":   strings.Repeat("../", 40) + secret,
		".github/workflows/chained.yml":  "absolute.yml",
		".github/workflows/git.yml":      "../../.git/config",
		".github/workflows/dangling.yml": "missing.yml",
		".github/workflows/loop":         "../..",
		"actions/linked/action.yml":      "../real/action.yml",
		".github/workflows/again.yml":    "ci.yml",
	}
	for link, target := range links {
		path := filepath.Join(origin, link)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", "links"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = origin
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	tree := fetch(t, origin)

	var kept []string
	err := filepath.WalkDir(tree.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(tree.Dir, path)
		if d.Type()&os.ModeSymlink != 0 {
			kept = append(kept, filepath.ToSlash(rel))
		}
		if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), "hunter2") {
			t.Errorf("%s reads a file outside the checkout", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(kept)
	if want := []string{".github/workflows/again.yml", "actions/linked/action.yml"}; !slices.Equal(kept, want) {
		t.Errorf("links kept = %v, want only %v", kept, want)
	}
}

func TestFetchIsRepeatableIntoTheSameWorkDir(t *testing.T) {
	origin := originRepo(t, map[string]string{"action.yml": "name: test\n"})
	c := newCheckout(t, origin)
	dest := filepath.Join(t.TempDir(), "work")

	first, err := c.Fetch(context.Background(), dest, "", filepath.Base(origin), "")
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	second, err := c.Fetch(context.Background(), dest, "", filepath.Base(origin), "")
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if first.SHA != second.SHA {
		t.Errorf("SHA changed across fetches: %q then %q", first.SHA, second.SHA)
	}
}

func TestCloneURLUsesOwnerAndRepo(t *testing.T) {
	c := &Checkout{}
	if got := c.cloneURL("actions", "checkout"); got != "https://github.com/actions/checkout.git" {
		t.Errorf("cloneURL = %q", got)
	}
}

// A worker is moved to the origin its grant names, so that origin has to be somewhere git reaches over
// HTTP, carrying no credential of its own: the worker's lent token is the only one it may present.
func TestACheckoutMovesOnlyToAnHTTPOriginCarryingNoCredential(t *testing.T) {
	c := &Checkout{Git: "/opt/git", Timeout: time.Minute}
	if got := c.Origin(); got != "https://github.com" {
		t.Errorf("an unconfigured checkout clones from %q; want github.com", got)
	}
	for origin, want := range map[string]string{
		"https://ghe.example/":         "https://ghe.example/actions/checkout.git",
		"https://ghe.example":          "https://ghe.example/actions/checkout.git",
		"http://sim.abom.svc:8080/git": "http://sim.abom.svc:8080/git/actions/checkout.git",
	} {
		moved, err := c.At(origin)
		if err != nil {
			t.Errorf("At(%q) = %v", origin, err)
			continue
		}
		m := moved.(*Checkout)
		if got := m.cloneURL("actions", "checkout"); got != want || m.Git != c.Git || m.Timeout != c.Timeout {
			t.Errorf("At(%q) clones %q with git %q and timeout %v; want %q, keeping the rest", origin, got, m.Git, m.Timeout, want)
		}
	}
	if c.BaseURL != "" {
		t.Errorf("moving a copy moved the checkout itself to %q", c.BaseURL)
	}
	for _, origin := range []string{"", "ghe.example", "file:///srv/git", "ssh://ghe.example", "ext::sh -c id",
		"https://", "https://user:secret@ghe.example", "https://ghe.example/?token=x", "https://ghe.example/#x",
		"https://ghe.example/?", "https://ghe.example/#"} {
		if _, err := c.At(origin); err == nil {
			t.Errorf("At(%q) was accepted", origin)
		}
	}
}

// Discovery runs with nobody watching. An askpass program inherited from the launching terminal,
// which VS Code sets, would leave a private repository's probe waiting on a dialog, not failing.
func TestUnattendedGitNeverUsesAnInheritedAskpassProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git stand-in is a shell script")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "askpass-seen")
	stub := filepath.Join(dir, "git")
	script := "#!/bin/sh\n" +
		"printf '%s' \"${GIT_ASKPASS-unset}\" > \"$ABOM_TEST_ASKPASS_SEEN\"\n" +
		"printf '0123456789abcdef0123456789abcdef01234567\\tHEAD\\n'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatalf("writing the git stand-in: %v", err)
	}
	t.Setenv("ABOM_TEST_ASKPASS_SEEN", seen)
	t.Setenv("GIT_ASKPASS", "/Applications/Editor.app/askpass.sh")

	if _, err := (&Checkout{Git: stub}).Resolve(context.Background(), "octo", "private", ""); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the git stand-in recorded nothing: %v", err)
	}
	if string(got) != "" {
		t.Errorf("git ran with GIT_ASKPASS=%q; an unattended probe must have no askpass program", got)
	}
}
