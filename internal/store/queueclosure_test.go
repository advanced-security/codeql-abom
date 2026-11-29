package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// versioned bounds a queue by names, read through reads and changed by moving the version.
type versioned struct {
	names   []string
	version uint64
	reads   int
}

func (v *versioned) queue(s *Store) *Queue {
	return &Queue{Store: s, FrontierOptions: FrontierOptions{MaxDepth: 5,
		Closure:        func() ([]string, error) { v.reads++; return v.names, nil },
		ClosureVersion: func() uint64 { return v.version }}}
}

func pending(t *testing.T, q *Queue, keys ...string) {
	t.Helper()
	for _, key := range keys {
		owner, repo, _ := strings.Cut(key, "/")
		if _, err := q.Enqueue([]Item{{NodeKey: key, Owner: owner, Repo: repo, Ref: "v1", Depth: 1}}); err != nil {
			t.Fatalf("Enqueue %s: %v", key, err)
		}
	}
}

func claimed(t *testing.T, q *Queue, limit int) []string {
	t.Helper()
	items, err := q.Claim(limit)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	keys := []string{}
	for _, it := range items {
		keys = append(keys, it.NodeKey)
	}
	return keys
}

// A claim reads the closure only when it changed rather than sending every name in it each time, and
// still claims exactly inside it as it grows and shrinks.
func TestAClaimReadsTheClosureOnlyWhenItChanged(t *testing.T) {
	s := newTestStore(t)
	closure := &versioned{names: []string{"Octo/One", "octo/two", "octo/three", "octo/gone"}, version: 1}
	q := closure.queue(s)
	pending(t, q, "octo/one", "octo/two", "octo/three", "other/theirs", "octo/gone")

	var got []string
	for range 3 {
		got = append(got, claimed(t, q, 1)...)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"octo/one", "octo/three", "octo/two"}) {
		t.Errorf("claimed %v; want the first three inside the closure", got)
	}
	if closure.reads != 1 {
		t.Errorf("read an unchanged closure %d times over 3 claims; want once", closure.reads)
	}

	closure.names, closure.version = []string{"other/theirs"}, 2
	if got := claimed(t, q, 10); !slices.Equal(got, []string{"other/theirs"}) {
		t.Errorf("claimed %v once the closure moved; want other/theirs alone, not octo/gone, which left it", got)
	}
	if closure.reads != 2 {
		t.Errorf("read the closure %d times; want again once it changed", closure.reads)
	}
}

// Another process claiming inside its own closure replaces what the database holds of it; a claim
// after that must be bounded by its own closure again, not the other's.
func TestAClaimAfterAnotherProcessClaimedIsBoundedByItsOwnClosure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	q := (&versioned{names: []string{"octo/mine", "octo/later"}, version: 1}).queue(reopen(t, path))
	pending(t, q, "octo/mine", "other/theirs", "octo/later")
	if got := claimed(t, q, 1); len(got) != 1 || !strings.HasPrefix(got[0], "octo/") {
		t.Fatalf("claimed %v; want one of mine", got)
	}

	theirs := (&versioned{names: []string{"other/theirs", "other/next"}, version: 1}).queue(reopen(t, path))
	if got := claimed(t, theirs, 1); !slices.Equal(got, []string{"other/theirs"}) {
		t.Fatalf("the other process claimed %v; want other/theirs", got)
	}
	pending(t, q, "other/next")

	if got := claimed(t, q, 10); len(got) != 1 || !strings.HasPrefix(got[0], "octo/") {
		t.Errorf("claimed %v after another process claimed; want only the rest of mine", got)
	}
}

// A claim that fails leaves the closure it was writing unwritten, so the next claim writes it again
// rather than trusting what was rolled back.
func TestAClaimThatFailsLeavesTheNextToWriteTheClosure(t *testing.T) {
	s := newTestStore(t)
	closure := &versioned{names: []string{"octo/one"}, version: 1}
	q := closure.queue(s)
	pending(t, q, "octo/one")
	if got := claimed(t, q, 1); !slices.Equal(got, []string{"octo/one"}) {
		t.Fatalf("claimed %v; want octo/one", got)
	}
	pending(t, q, "octo/two")
	closure.names, closure.version = []string{"octo/one", "octo/two"}, 2
	refuse, allow := `CREATE TRIGGER refuse_claims BEFORE UPDATE ON abom_frontier BEGIN SELECT RAISE(ABORT, 'refused'); END`,
		`DROP TRIGGER refuse_claims`
	if s.db.postgres {
		refuse = `CREATE FUNCTION refuse_claims() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
			CREATE TRIGGER refuse_claims BEFORE UPDATE ON abom_frontier FOR EACH ROW EXECUTE FUNCTION refuse_claims()`
		allow = `DROP TRIGGER refuse_claims ON abom_frontier`
	}
	if _, err := s.db.raw.Exec(refuse); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Claim(1); err == nil {
		t.Fatal("a claim the database refused succeeded")
	}
	if _, err := s.db.raw.Exec(allow); err != nil {
		t.Fatal(err)
	}

	if got := claimed(t, q, 1); !slices.Equal(got, []string{"octo/two"}) {
		t.Errorf("claimed %v after a claim failed; want octo/two, inside the closure it was writing", got)
	}
}
