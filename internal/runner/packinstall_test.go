package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/customql"
)

// installingCLI answers `codeql pack install <dir>` as the CLI does, by writing the lock, and logs
// every invocation one per line with its arguments joined by "|".
const installingCLI = `(IFS='|'; printf '%s\n' "$*") >> "$(dirname "$0")/calls.txt"
if [ "$1" = pack ] && [ "$2" = install ]; then
  printf 'lockVersion: 1.0.0\ndependencies: {}\ncompiled: false\n' > "$3/codeql-pack.lock.yml"
fi
`

// scaffoldedPack lays out the two manifests ABOM scaffolds, with no lock in either, as the
// operator's pack.
func scaffoldedPack(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "qlpack.yml"),
		"name: abom/custom-queries\nversion: 0.0.1\ndependencies:\n  codeql/actions-all: 0.6.2\n")
	write(t, filepath.Join(root, "test", "qlpack.yml"),
		"name: abom/custom-queries-tests\nversion: 0.0.1\nextractor: actions\n"+
			"dependencies:\n  abom/custom-queries: \"*\"\n  codeql/actions-all: 0.6.2\n")
	withCustomRoot(t, root)
	return root
}

// invocations reads what the stub CLI was asked to do, one argument list per call.
func invocations(t *testing.T, stub string) [][]string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(filepath.Dir(stub), "calls.txt"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		out = append(out, strings.Split(line, "|"))
	}
	return out
}

// searches reports whether an invocation puts dir on the pack search path.
func searches(args []string, dir string) bool {
	i := slices.Index(args, "--additional-packs")
	return i >= 0 && i+1 < len(args) &&
		slices.Contains(strings.Split(args[i+1], string(os.PathListSeparator)), dir)
}

// The CLI refuses to compile a query or a test in a pack whose dependencies were never installed,
// even when every one of them is already downloaded, so ABOM installs the pack it scaffolded: the
// query pack first, then the test pack, which names the query pack and finds it only on the
// search path.
func TestAScaffoldedPackIsInstalledWhereItHasNoLock(t *testing.T) {
	root := scaffoldedPack(t)
	stub, _ := stubCodeQL(t, installingCLI)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}}

	if err := r.InstallPack(context.Background()); err != nil {
		t.Fatalf("InstallPack: %v", err)
	}

	calls := invocations(t, stub)
	want := []string{root, filepath.Join(root, "test")}
	if len(calls) != len(want) {
		t.Fatalf("the CLI was asked %v, want one install of each of %v", calls, want)
	}
	for i, dir := range want {
		if got := calls[i][:3]; !slices.Equal(got, []string{"pack", "install", dir}) {
			t.Errorf("call %d was %v, want pack install %s", i, calls[i], dir)
		}
		if !searches(calls[i], root) {
			t.Errorf("installing %s did not search %s, where the test pack's dependency lives: %v",
				dir, root, calls[i])
		}
		if _, err := os.Stat(filepath.Join(dir, "codeql-pack.lock.yml")); err != nil {
			t.Errorf("%s has no lock after its install: %v", dir, err)
		}
	}
}

// A lock is what makes the pack's dependencies the ones it was reviewed with, and replacing it is
// `codeql pack upgrade`, the operator's to run. So a lock that exists is never touched, and only a
// pack without one is installed.
func TestAPackThatHasALockIsLeftExactlyAsItWas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		locked  []string
		install []string
	}{
		{name: "both locked", locked: []string{".", "test"}},
		{name: "query pack locked", locked: []string{"."}, install: []string{"test"}},
		{name: "test pack locked", locked: []string{"test"}, install: []string{"."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := scaffoldedPack(t)
			stub, _ := stubCodeQL(t, installingCLI)
			lock := "lockVersion: 1.0.0\ndependencies:\n  codeql/actions-all:\n    version: 0.6.2\n"
			for _, rel := range tc.locked {
				write(t, filepath.Join(root, rel, "codeql-pack.lock.yml"), lock)
			}

			if err := (&Runner{CodeQLPath: stub, Lock: &Lock{}}).InstallPack(context.Background()); err != nil {
				t.Fatalf("InstallPack: %v", err)
			}

			var installed []string
			for _, call := range invocations(t, stub) {
				if slices.Contains(call, "upgrade") {
					t.Errorf("the CLI was asked to upgrade: %v", call)
				}
				rel, err := filepath.Rel(root, call[2])
				if err != nil {
					t.Fatal(err)
				}
				installed = append(installed, rel)
			}
			if !slices.Equal(installed, tc.install) {
				t.Errorf("installed %v, want only the pack without a lock: %v", installed, tc.install)
			}
			for _, rel := range tc.locked {
				body, err := os.ReadFile(filepath.Join(root, rel, "codeql-pack.lock.yml"))
				if err != nil || string(body) != lock {
					t.Errorf("the lock in %s reads %q (%v), want it exactly as it was", rel, body, err)
				}
			}
		})
	}
}

// An install that fails is the answer: nothing in the pack can compile, and what the CLI said is
// the only account of why.
func TestAFailedInstallAnswersWithWhatTheCLISaid(t *testing.T) {
	root := scaffoldedPack(t)
	stub, _ := stubCodeQL(t, `(IFS='|'; printf '%s\n' "$*") >> "$(dirname "$0")/calls.txt"
echo "A fatal error occurred: Failed to download codeql/actions-all@0.6.2" >&2
exit 1
`)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}}

	err := r.InstallPack(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Failed to download codeql/actions-all@0.6.2") ||
		!strings.Contains(err.Error(), root) {
		t.Fatalf("a failed install answered %v, want the CLI's reason and the pack", err)
	}
	if calls := invocations(t, stub); len(calls) != 1 {
		t.Errorf("the CLI was asked %v, want the test pack left alone once its query pack failed", calls)
	}
	if _, err := os.Stat(filepath.Join(root, "codeql-pack.lock.yml")); err == nil {
		t.Error("a failed install left a lock")
	}
}

// Pack installs write the package cache every other CodeQL invocation reads, so one takes the lock
// they take.
func TestAnInstallWaitsForCodeQLToBeFree(t *testing.T) {
	scaffoldedPack(t)
	stub, _ := stubCodeQL(t, installingCLI)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}}
	release, err := r.Lock.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := r.InstallPack(ctx); err == nil {
		t.Error("an install ran while somebody else held CodeQL")
	}
	if calls := invocations(t, stub); len(calls) != 0 {
		t.Errorf("the CLI was asked %v while the lock was held", calls)
	}
}

// A Test or a run of a pack that is already installed must not queue behind a crawl to find that
// out, so a pack with nothing to install takes no lock.
func TestAnInstalledPackDoesNotWaitForCodeQL(t *testing.T) {
	root := scaffoldedPack(t)
	for _, rel := range []string{".", "test"} {
		write(t, filepath.Join(root, rel, "codeql-pack.lock.yml"), "lockVersion: 1.0.0\n")
	}
	stub, _ := stubCodeQL(t, installingCLI)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}}
	release, err := r.Lock.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := r.InstallPack(ctx); err != nil {
		t.Errorf("an installed pack waited on CodeQL: %v", err)
	}
}

// An authoring session holds the lock for its whole life, and its pack is installed before the
// agent starts; waiting for the lock there would wait on itself.
func TestAnInstallForTheHolderOfTheLockDoesNotWaitForIt(t *testing.T) {
	root := scaffoldedPack(t)
	stub, _ := stubCodeQL(t, installingCLI)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}}
	release, err := r.Lock.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.InstallPackHeld(ctx); err != nil {
		t.Fatalf("InstallPackHeld: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "test", "codeql-pack.lock.yml")); err != nil {
		t.Errorf("the pack was not installed for the holder of the lock: %v", err)
	}
}

// Without an operator's pack there is nothing ABOM scaffolded, so nothing to install.
func TestWithoutAnOperatorsPackNothingIsInstalled(t *testing.T) {
	withCustomRoot(t, "")
	stub, _ := stubCodeQL(t, installingCLI)
	if err := (&Runner{CodeQLPath: stub}).InstallPack(context.Background()); err != nil {
		t.Fatalf("InstallPack: %v", err)
	}
	if calls := invocations(t, stub); len(calls) != 0 {
		t.Errorf("the CLI was asked %v with no pack configured", calls)
	}
}

// An offline runner, such as a Demo's, must never reach a registry: installing contacts one even
// when every dependency is cached, so an unlocked pack is refused, by name, without running the CLI.
func TestAnOfflineRunnerRefusesAnUnlockedPackWithoutAskingTheCLI(t *testing.T) {
	root := scaffoldedPack(t)
	stub, _ := stubCodeQL(t, installingCLI)
	r := &Runner{CodeQLPath: stub, Lock: &Lock{}, Offline: true}

	err := r.InstallPack(context.Background())
	if err == nil || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("InstallPack offline: %v, want a refusal naming %s and its lock", err, root)
	}
	if calls := invocations(t, stub); len(calls) != 0 {
		t.Fatalf("an offline runner asked the CLI %v", calls)
	}
	for _, dir := range []string{root, filepath.Join(root, "test")} {
		write(t, filepath.Join(dir, "codeql-pack.lock.yml"), "lockVersion: 1.0.0\ndependencies: {}\ncompiled: false\n")
	}
	if err := r.InstallPack(context.Background()); err != nil {
		t.Fatalf("an offline runner refused a locked pack: %v", err)
	}
}

// ABOM's older scaffold declared codeql/actions-all as "*", and ABOM's own install then locked
// whatever was newest; nobody chose either. Such a pack is pinned to the library ABOM's queries run
// and its lock dropped for the install to write again, while a version an operator pinned, and the
// lock under it, are theirs and stay as they are.
func TestAPackNobodyPinnedIsBroughtToTheLibraryABOMRuns(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lock := "---\nlockVersion: 1.0.0\ndependencies:\n  codeql/actions-all:\n    version: 0.6.2\ncompiled: false\n"
	write("qlpack.yml", "name: abom/custom-queries\nversion: 2.27.0\nlibrary: false\ndependencies:\n  codeql/actions-all: \"*\"\nsuites: codeql-suites\n")
	write("codeql-pack.lock.yml", lock)
	pinned := "name: abom/custom-queries-tests\nversion: 2.27.0\nlibrary: false\nextractor: actions\ndependencies:\n  abom/custom-queries: \"*\"\n  codeql/actions-all: 0.6.2\n"
	write("test/qlpack.yml", pinned)
	write("test/codeql-pack.lock.yml", lock)

	if err := alignActionsAll(root, "0.7.0"); err != nil {
		t.Fatal(err)
	}
	manifest, _ := os.ReadFile(filepath.Join(root, "qlpack.yml"))
	if !strings.Contains(string(manifest), "  codeql/actions-all: 0.7.0\n") || strings.Contains(string(manifest), `"*"`) {
		t.Errorf("the pack nobody pinned reads:\n%s", manifest)
	}
	if _, err := os.Stat(filepath.Join(root, "codeql-pack.lock.yml")); !os.IsNotExist(err) {
		t.Errorf("the lock ABOM wrote for 0.6.2 is still there: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "test", "qlpack.yml")); string(got) != pinned {
		t.Errorf("the pack an operator pinned was changed:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "test", "codeql-pack.lock.yml")); string(got) != lock {
		t.Error("the lock under an operator's pin was changed")
	}
	if got := unlockedPacks(root); len(got) != 1 || got[0] != root {
		t.Errorf("unlocked after aligning: %v, want the pack to install again", got)
	}
}

// A manifest is YAML however it is written: quoted either way, with CRLF endings or a comment, "*"
// is still a version nobody chose. One whose line cannot be rewritten in place keeps its lock, or
// every install would drop it and lock whatever is newest again.
func TestAPackNobodyPinnedIsFoundHoweverItsManifestIsWritten(t *testing.T) {
	lock := "---\nlockVersion: 1.0.0\ndependencies:\n  codeql/actions-all:\n    version: 0.6.2\ncompiled: false\n"
	aligned := strings.ReplaceAll(strings.Replace(lock, "0.6.2", "0.7.0", 1), "\n", "\r\n")
	for name, c := range map[string]struct {
		manifest, lock, want string
		pinned               bool
	}{
		"single-quoted": {"name: q\ndependencies:\n  codeql/actions-all: '*'\n", lock,
			"name: q\ndependencies:\n  codeql/actions-all: 0.7.0\n", true},
		"CRLF": {"name: q\r\ndependencies:\r\n  codeql/actions-all: \"*\"\r\n", lock,
			"name: q\r\ndependencies:\r\n  codeql/actions-all: 0.7.0\r\n", true},
		"commented": {"name: q\ndependencies:\n  codeql/actions-all:   \"*\" # any\n", lock,
			"name: q\ndependencies:\n  codeql/actions-all:   0.7.0 # any\n", true},
		"already locked to it": {"name: q\ndependencies:\n  codeql/actions-all: \"*\"\n", aligned,
			"name: q\ndependencies:\n  codeql/actions-all: \"*\"\n", false},
		"flow-style": {"name: q\ndependencies: {codeql/actions-all: \"*\"}\n", lock,
			"name: q\ndependencies: {codeql/actions-all: \"*\"}\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "qlpack.yml"), []byte(c.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, packLock), []byte(c.lock), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := alignActionsAll(root, "0.7.0"); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(filepath.Join(root, "qlpack.yml")); string(got) != c.want {
				t.Errorf("the manifest reads %q, want %q", got, c.want)
			}
			if _, err := os.Stat(filepath.Join(root, packLock)); os.IsNotExist(err) != c.pinned {
				t.Errorf("lock dropped: %v, want %v", os.IsNotExist(err), c.pinned)
			}
			if got := unaligned(root, "0.7.0"); len(got) != 0 {
				t.Errorf("still unaligned after aligning: %v, so every install takes the lock to do nothing", got)
			}
		})
	}
}

// packageCache is a package cache holding each name@version, laid out as the CLI lays out the one
// under ~/.codeql/packages.
func packageCache(t *testing.T, packs ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, p := range packs {
		name, version, _ := strings.Cut(p, "@")
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(name), version), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// lockOf is a lock as `codeql pack install` writes one, resolving each name to its version.
func lockOf(locked ...string) string {
	body := "---\nlockVersion: 1.0.0\ndependencies:\n"
	for _, p := range locked {
		name, version, _ := strings.Cut(p, "@")
		body += "  " + name + ":\n    version: " + version + "\n"
	}
	return body + "compiled: false\n"
}

// A CLI that installs nothing resolves what a pack locks from its package cache, or from a pack on
// its search path, so each dependency neither holds is named at the version locked. A pack ABOM
// scaffolds locks the library ABOM ships, and its test pack the query pack beside it, both held.
func TestWhatALockNamesThatNothingHoldsIsNamedAtItsVersion(t *testing.T) {
	root := t.TempDir()
	if _, err := customql.Scaffold(root, "2.27.1"); err != nil {
		t.Fatal(err)
	}
	shipped := actionsAll + "@" + customql.ActionsAll
	packages := packageCache(t, shipped, "codeql/util@2.0.50")
	if err := LocksHeld(root, packages); err != nil {
		t.Fatalf("a pack with no lock yet: %v", err)
	}
	write(t, filepath.Join(root, packLock), lockOf(shipped, "codeql/util@2.0.50"))
	write(t, filepath.Join(root, "test", packLock), lockOf("abom/custom-queries@0.0.1", shipped))
	if err := LocksHeld(root, packages); err != nil {
		t.Errorf("a scaffolded pack locking what ABOM ships: %v", err)
	}

	write(t, filepath.Join(root, "lib", "qlpack.yml"), "name: acme/lib\nversion: 0.1.0\n")
	write(t, filepath.Join(root, packLock), lockOf(shipped, "acme/lib@0.1.0", "codeql/util@2.0.51", "acme/helpers@1.2.3"))
	var unheld *UnheldError
	err := LocksHeld(root, packages)
	if !errors.As(err, &unheld) || !slices.Equal(unheld.Missing, []string{"acme/helpers@1.2.3", "codeql/util@2.0.51"}) ||
		!strings.Contains(err.Error(), "acme/helpers@1.2.3") {
		t.Errorf("a lock naming what neither the cache nor the search path holds answered %v; "+
			"want acme/helpers@1.2.3 and codeql/util@2.0.51 named, and nothing else", err)
	}
}

// A lock is your pack's own file, so what it names reaches the cache's path only as a pack name and a
// version. One that climbs out of the cache is named as not held, never looked for where it leads.
func TestALockNamingAPathOutOfTheCacheIsNotHeld(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "qlpack.yml"), "name: abom/custom-queries\nversion: 0.0.1\n")
	outside := t.TempDir()
	packages := filepath.Join(outside, "cache")
	for _, dir := range []string{filepath.Join(packages, "codeql", "util", "2.0.50"), filepath.Join(outside, "evil", "1.0.0")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, packLock), lockOf("../evil@1.0.0", "codeql/util@../../../evil/1.0.0", "codeql/xml@2.0.50/../../util/2.0.50"))

	var unheld *UnheldError
	err := LocksHeld(root, packages)
	if want := []string{`"../evil@1.0.0"`, `"codeql/util@../../../evil/1.0.0"`, `"codeql/xml@2.0.50/../../util/2.0.50"`}; !errors.As(err, &unheld) ||
		!slices.Equal(unheld.Missing, want) {
		t.Errorf("a lock naming paths out of the cache answered %v; want each named, quoted, as not held: %q", err, want)
	}
}

// waited runs f, failing t if it is still waiting after five seconds, as it would be on a pipe.
func waited(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited on a pipe for a writer", what)
		return nil
	}
}

// Your pack is yours to write, so its lock may be a pipe, which a read holds open until something
// writes to it. The lock is refused as not a regular file, without waiting.
func TestALockThatIsAPipeIsRefusedWithoutWaiting(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "qlpack.yml"), "name: abom/custom-queries\nversion: 0.0.1\n")
	if err := syscall.Mkfifo(filepath.Join(root, packLock), 0o600); err != nil {
		t.Fatal(err)
	}
	var unheld *UnheldError
	if err := waited(t, "reading a lock", func() error { return LocksHeld(root, t.TempDir()) }); err == nil ||
		errors.As(err, &unheld) || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a lock that is a pipe answered %v; want it refused as not a regular file", err)
	}
}

// Aligning reads the manifests and locks of your pack and its test pack, a pipe at any of which would
// hold the read open: each is passed over without waiting, as one that cannot be read is.
func TestAlignmentPassesOverAManifestOrLockThatIsAPipe(t *testing.T) {
	lock := "---\nlockVersion: 1.0.0\ndependencies:\n  codeql/actions-all:\n    version: 0.6.2\ncompiled: false\n"
	for _, piped := range []string{"qlpack.yml", packLock, "test/qlpack.yml", "test/" + packLock} {
		root := t.TempDir()
		for _, dir := range []string{root, filepath.Join(root, "test")} {
			write(t, filepath.Join(dir, "qlpack.yml"),
				"name: abom/custom-queries\nversion: 0.0.1\ndependencies:\n  codeql/actions-all: \"*\"\n")
			write(t, filepath.Join(dir, packLock), lock)
		}
		path := filepath.Join(root, filepath.FromSlash(piped))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = waited(t, "aligning with "+piped+" a pipe", func() error { return alignActionsAll(root, "0.7.0") })
	}
}

// A manifest found on the search path is read only as a regular file reached through no link: a pipe
// would hold the check open, and a pack bundle carries no link, so a worker would never hold a pack
// whose manifest is one. A dependency on either is not held.
func TestOnlyARegularManifestHoldsAPack(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "qlpack.yml"), "name: abom/custom-queries\nversion: 0.0.1\n")
	write(t, filepath.Join(root, "real", "qlpack.yml"), "name: acme/real\nversion: 0.1.0\n")
	if err := os.MkdirAll(filepath.Join(root, "piped"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "piped", "qlpack.yml"), 0o600); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "qlpack.yml")
	write(t, elsewhere, "name: acme/linked\nversion: 0.1.0\n")
	if err := os.MkdirAll(filepath.Join(root, "linked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, "linked", "qlpack.yml")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, packLock), lockOf("acme/real@0.1.0", "acme/linked@0.1.0"))

	var unheld *UnheldError
	err := waited(t, "finding the packs on the search path", func() error { return LocksHeld(root, t.TempDir()) })
	if !errors.As(err, &unheld) || !slices.Equal(unheld.Missing, []string{"acme/linked@0.1.0"}) {
		t.Errorf("answered %v; want acme/linked@0.1.0 alone not held", err)
	}
}

// A manifest is YAML, so its name is what the YAML says, a comment after it included.
func TestAManifestsNameIsReadAsYAML(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "qlpack.yml"), "name: abom/custom-queries # your pack\nversion: 0.0.1\n")
	write(t, filepath.Join(root, "test", "qlpack.yml"), "name: 'abom/custom-queries-tests'\nversion: 0.0.1\n")
	write(t, filepath.Join(root, "test", packLock), lockOf("abom/custom-queries@0.0.1"))
	if err := LocksHeld(root, t.TempDir()); err != nil {
		t.Errorf("a test pack locking the query pack beside it, whose manifest comments its name: %v", err)
	}
}
