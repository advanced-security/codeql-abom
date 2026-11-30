package checkouts

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// workDir builds a scratch directory holding the named entries as real directories.
func workDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(dir, n, "src"), 0o755); err != nil {
			t.Fatalf("creating %s: %v", n, err)
		}
	}
	return dir
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}

func staleNames(t *testing.T, dir string, repositories ...string) []string {
	t.Helper()
	got, err := Stale(dir, repositories)
	if err != nil {
		t.Fatalf("Stale: %v", err)
	}
	var out []string
	for _, p := range got {
		out = append(out, filepath.Base(p))
	}
	return out
}

func TestStaleFindsOnlyTheCheckoutsOfTheNamedRepository(t *testing.T) {
	for name, c := range map[string]struct {
		dirs  []string
		repos []string
		want  []string
	}{
		"a checkout outside the closure": {
			[]string{"octo_app", "stranger_thing"}, []string{"stranger/thing"}, []string{"stranger_thing"}},
		// Every reference is a separate tree, so none may be left behind.
		"every reference of a repository goes together": {
			[]string{"stranger_thing", "stranger_thing@v4", "stranger_thing@refs-heads-main"},
			[]string{"stranger/thing"},
			[]string{"stranger_thing", "stranger_thing@refs-heads-main", "stranger_thing@v4"}},
		// A prefix match would take `stranger/thing-extra`'s tree for `stranger/thing`'s.
		"a name that extends another is not taken for it": {
			[]string{"stranger_thing_extra", "stranger_thingy"}, []string{"stranger/thing"}, nil},
		// Removing every checkout on the strength of an empty list is the most destructive answer.
		"an empty list names nothing": {[]string{"octo_app", "stranger_thing"}, nil, nil},
	} {
		if got := staleNames(t, workDir(t, c.dirs...), c.repos...); !slices.Equal(got, c.want) {
			t.Errorf("%s: Stale = %v, want %v", name, got, c.want)
		}
	}
}

// A cleanup that removes what ABOM did not create is a cleanup nobody can leave running.
func TestWhatABOMDidNotCreateIsLeftAlone(t *testing.T) {
	dir := workDir(t)
	if err := os.WriteFile(filepath.Join(dir, "stranger_thing"), []byte("not ours"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "stranger_thing@v4")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if got := staleNames(t, dir, "stranger/thing"); len(got) != 0 {
		t.Errorf("Stale = %v, want nothing: a file and a symlink are not checkouts", got)
	}
}

func TestRemovingTakesOnlyWhatItWasGiven(t *testing.T) {
	dir := workDir(t, "octo_app", "stranger_thing", "stranger_thing@v4")

	stale, err := Stale(dir, []string{"stranger/thing"})
	if err != nil {
		t.Fatalf("Stale: %v", err)
	}
	removed, err := Remove(dir, stale)
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed %d, want the repository's 2 trees", removed)
	}
	if left := names(t, dir); !slices.Equal(left, []string{"octo_app"}) {
		t.Errorf("left %v, want only the checkout still inside the closure", left)
	}
}

// The paths come from a caller, and a caller is where a mistake gets in: nothing outside the work
// directory is removed however it is named.
func TestNothingOutsideTheWorkDirectoryIsRemoved(t *testing.T) {
	dir := workDir(t, "octo_app")
	victim := filepath.Join(t.TempDir(), "precious")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatalf("creating the victim: %v", err)
	}

	removed, err := Remove(dir, []string{victim, filepath.Join(dir, "..", "escaped")})
	if err == nil {
		t.Error("removing a path outside the work directory was not refused")
	}
	if removed != 0 {
		t.Errorf("removed %d outside the work directory", removed)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the directory outside the work directory is gone: %v", err)
	}
}

// A work directory never created is a server that has not fetched anything yet, not a fault.
func TestAWorkDirectoryThatDoesNotExistYetIsNotAFault(t *testing.T) {
	if got := staleNames(t, filepath.Join(t.TempDir(), "never-made"), "stranger/thing"); len(got) != 0 {
		t.Errorf("Stale = %v, want nothing", got)
	}
}
