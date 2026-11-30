package expand

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
)

func TestLocalCheckoutReuseDoesNotRequireRemoteEligibility(t *testing.T) {
	cache := &CheckoutCache{Dir: t.TempDir()}
	stage, err := cache.Stage()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stagedTree(stage), ".github", "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ci.yml"), []byte("on: push\njobs: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	if _, err := cache.Retain(stage, "acme", "private", sha, sparsePatterns); err != nil {
		t.Fatal(err)
	}
	read := &countingSourceReader{visibility: "private"}
	e := &Expander{Cache: cache, Fetcher: &Checkout{},
		SourcePolicy: &sourcepolicy.Policy{Read: read, Owned: func(string) (bool, error) { return false, nil }}}
	b := batch{owner: "acme", repo: "private", ref: sha}
	_, retained, err := e.materialize(context.Background(), b, filepath.Join(t.TempDir(), "src"), sha, true)
	if err != nil || !retained || read.reads != 0 {
		t.Fatalf("local reuse: retained=%v checked=%d err=%v", retained, read.reads, err)
	}
	b.ref = strings.Repeat("b", 40)
	_, _, err = e.materialize(context.Background(), b, filepath.Join(t.TempDir(), "src"), b.ref, true)
	if !IsUnavailable(err) || read.reads != 1 {
		t.Fatalf("cache miss: checked=%d err=%v", read.reads, err)
	}
}

// countingSourceReader counts eligibility reads, answering public unless told otherwise.
type countingSourceReader struct {
	reads      int
	visibility string
}

func (r *countingSourceReader) SourceAccess(_ context.Context, repository string) (catalog.SourceAccess, error) {
	r.reads++
	return catalog.SourceAccess{Repository: repository, Visibility: cmp.Or(r.visibility, "public")}, nil
}
func (r *countingSourceReader) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return catalog.DefaultSetup{}, nil
}
func (r *countingSourceReader) CheckScanningAccess(context.Context, string) error { return nil }

// An operator who fixed eligibility and asks to run a repository now must get a fresh check, even
// when the name they typed carries surrounding whitespace; otherwise the memo refuses for minutes.
func TestRequeueingAPaddedRepositoryNameRefreshesItsSourceEligibility(t *testing.T) {
	h := newHarness(t)
	settledRow(t, h, "octo", "mine")
	read := &countingSourceReader{}
	h.expander.SourcePolicy = &sourcepolicy.Policy{Read: read, Owned: func(string) (bool, error) { return false, nil }}
	if err := h.expander.SourcePolicy.Check(context.Background(), "octo/mine"); err != nil {
		t.Fatal(err)
	}

	got, err := h.expander.RequeueRepository("  octo/mine  ")
	if err != nil || got.Requeued != 1 {
		t.Fatalf("RequeueRepository: requeued=%d err=%v", got.Requeued, err)
	}
	if err := h.expander.SourcePolicy.Check(context.Background(), "octo/mine"); err != nil {
		t.Fatal(err)
	}
	if read.reads != 2 {
		t.Errorf("eligibility read %d times, want 2: the requeue did not invalidate the memo", read.reads)
	}
}

// The checkout timeout is the budget for acquiring a source; an eligibility check that stalls on
// the network would otherwise hold a fetching worker with no bound at all.
func TestTheCheckoutTimeoutBoundsTheSourceEligibilityCheck(t *testing.T) {
	refused := errors.New("refused after observing the deadline")
	var bounded bool
	c := &Checkout{Timeout: time.Hour, SourcePolicy: func(ctx context.Context, _ string) error {
		deadline, ok := ctx.Deadline()
		remaining := time.Until(deadline)
		bounded = ok && remaining > 0 && remaining <= time.Hour
		return refused
	}}
	if _, err := c.Fetch(context.Background(), t.TempDir(), "acme", "private", ""); !errors.Is(err, refused) {
		t.Fatalf("Fetch: %v, want the policy refusal", err)
	}
	if !bounded {
		t.Error("the source policy did not run under the checkout deadline")
	}
}

func TestSourcePolicyRefusalsStayVisibleAtEveryDependencyDepth(t *testing.T) {
	for _, depth := range []int{0, 1, 3} {
		h := newHarness(t)
		h.enqueue(item("gradle", "actions", "setup-gradle", depth))
		h.fetchErr["gradle/actions"] = &sourcepolicy.Denied{Repository: "gradle/actions", Reason: "private and not owned"}
		stats := h.run(100)
		if stats.Unavailable != 1 || stats.Processed != 0 || len(h.built) != 0 {
			t.Fatalf("depth %d: stats=%+v built=%v", depth, stats, h.built)
		}
	}
}

// What is put back follows a fix, whether somebody chose the row or its reference answered again,
// so it runs ahead of the ranking with its source eligibility read again, and a row nobody chose
// keeps its place in line.
func TestWhatIsPutBackRunsNextWithItsEligibilityReadAgain(t *testing.T) {
	for name, putBack := range map[string]func(*testing.T, *harness) (back, expedited int){
		"a resync": func(t *testing.T, h *harness) (int, int) {
			got, expedited, err := h.expander.PutBack([]store.NodeRef{{NodeKey: "octo/mine"}}, nil)
			if err != nil {
				t.Fatalf("PutBack: %v", err)
			}
			return got.Requeued, expedited
		},
		"a reference that answers again": func(t *testing.T, h *harness) (int, int) {
			mine := store.Key{NodeKey: "octo/mine"}
			if err := h.queue.Unavailable(mine, ErrUnavailable.Error()+
				`: cloning https://github.com/octo/mine.git at "": remote: Repository not found.`); err != nil {
				t.Fatal(err)
			}
			p := &probeFunc{answers: map[string]string{"octo/mine@HEAD": "0123"}}
			stats, err := (&Rechecker{Expander: h.expander, Probe: p}).Reprobe(context.Background(), -time.Hour, nil, 10)
			if err != nil {
				t.Fatalf("Reprobe: %v", err)
			}
			return stats.Back, expeditedRows(t, h)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			settledRow(t, h, "octo", "mine")
			settledRow(t, h, "octo", "other")
			read := &countingSourceReader{}
			h.expander.SourcePolicy = &sourcepolicy.Policy{Read: read, Owned: func(string) (bool, error) { return false, nil }}
			for _, repo := range []string{"octo/mine", "octo/other"} {
				if err := h.expander.SourcePolicy.Check(context.Background(), repo); err != nil {
					t.Fatal(err)
				}
			}

			if back, expedited := putBack(t, h); back != 1 || expedited != 1 {
				t.Errorf("put back %d and expedited %d, want the one chosen row put back and run next", back, expedited)
			}
			if s := statusOfRow(t, h, "octo/other"); s != "done" {
				t.Errorf("octo/other, which nobody chose, is %q", s)
			}
			for _, repo := range []string{"octo/mine", "octo/other"} {
				if err := h.expander.SourcePolicy.Check(context.Background(), repo); err != nil {
					t.Fatal(err)
				}
			}
			if read.reads != 3 {
				t.Errorf("eligibility read %d times, want 3: only the chosen repository is read again", read.reads)
			}
		})
	}
}

// A worker can claim a row the moment it is pending again. Were its repository's eligibility still
// remembered then, the claim would refuse it for the reason that was just fixed.
func TestARowPutBackIsNeverClaimedOnItsRememberedEligibility(t *testing.T) {
	h := newHarness(t)
	settledRow(t, h, "octo", "mine")
	read := &countingSourceReader{}
	policy := &sourcepolicy.Policy{Read: read, Owned: func(string) (bool, error) { return false, nil }}
	h.expander.SourcePolicy = policy
	if err := policy.Check(context.Background(), "octo/mine"); err != nil {
		t.Fatal(err)
	}

	var readAtClaim int
	h.expander.Store = claimOnResync{Backend: h.expander.Store, claim: func() {
		if err := policy.Check(context.Background(), "octo/mine"); err != nil {
			t.Fatal(err)
		}
		readAtClaim = read.reads
	}}
	if got, _, err := h.expander.PutBack([]store.NodeRef{{NodeKey: "octo/mine"}}, nil); err != nil || got.Requeued != 1 {
		t.Fatalf("PutBack: requeued=%d err=%v", got.Requeued, err)
	}
	if readAtClaim != 2 {
		t.Errorf("a claim as the row came back read eligibility %d times, want 2: it used the remembered answer", readAtClaim)
	}
}

// claimOnResync claims, as a worker would, as soon as the chosen rows are pending again.
type claimOnResync struct {
	store.Backend
	claim func()
}

func (b claimOnResync) ResyncRows(refs []store.NodeRef, beforeClaimable func(store.Resync) store.ResyncHold) (store.Resync, error) {
	got, err := b.Backend.ResyncRows(refs, beforeClaimable)
	b.claim()
	return got, err
}

// expeditedRows counts the rows marked to run ahead of the ranking.
func expeditedRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM abom_frontier WHERE expedited_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
