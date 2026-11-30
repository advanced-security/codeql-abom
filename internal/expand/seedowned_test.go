package expand

import (
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// SeedFrontier reads edges, so it can only queue the dependencies of a repository already analyzed;
// your own repositories are queued for analysis, or the crawl runs entirely on other people's code.
func TestOwnedRepositoriesAreQueuedForAnalysis(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}

	n, err := QueueOwned(h.store, h.queue)
	if err != nil {
		t.Fatalf("QueueOwned: %v", err)
	}

	if n != 1 {
		t.Errorf("queued %d, want the declared repository queued", n)
	}
	if got := h.queued(); len(got) != 1 || got[0].NodeKey != "acme/service" {
		t.Errorf("queue holds %+v, want acme/service", got)
	}
}

// A repository the operator owns is the origin of its own report, so it precedes every dependency
// in the claim order. Claiming is `depth ASC`, and queuing an owned repository at depth 1 would
// put it behind the whole first hop of somebody else's supply chain.
func TestAnOwnedRepositoryIsQueuedAtDepthZero(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}

	if _, err := QueueOwned(h.store, h.queue); err != nil {
		t.Fatalf("QueueOwned: %v", err)
	}

	if got := h.queued(); len(got) != 1 || got[0].Depth != 0 {
		t.Errorf("queued at depth %d, want 0", got[0].Depth)
	}
}

// Analysis batches by `owner/repo@ref`, so an item with no owner or repo is a checkout nobody can
// perform and it would sit in the queue failing forever.
func TestAQueuedOwnedRepositoryCarriesItsOwnerAndRepo(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}

	if _, err := QueueOwned(h.store, h.queue); err != nil {
		t.Fatalf("QueueOwned: %v", err)
	}

	it := h.queued()[0]
	if it.Owner != "acme" || it.Repo != "service" {
		t.Errorf("owner/repo = %q/%q, want acme/service", it.Owner, it.Repo)
	}
}

// A repository outside the declared scope is not the operator's to analyze. Queuing it would spend
// their machine on somebody else's code and put it in their bill of materials as a root.
func TestAnUndeclaredRepositoryIsNotQueued(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}
	if _, err := h.store.InsertUpstreamRepository("stranger/thing"); err != nil {
		t.Fatalf("InsertUpstreamRepository: %v", err)
	}

	if _, err := QueueOwned(h.store, h.queue); err != nil {
		t.Fatalf("QueueOwned: %v", err)
	}

	for _, it := range h.queued() {
		if strings.HasPrefix(it.NodeKey, "stranger/") {
			t.Errorf("queued %q, which nobody declared", it.NodeKey)
		}
	}
}

// Seeding runs on every start. A second pass must not re-queue a repository that has already been
// analyzed, or the crawl re-analyzes the whole estate whenever the server restarts.
func TestSeedingTwiceDoesNotQueueTheSameRepositoryAgain(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}
	if _, err := QueueOwned(h.store, h.queue); err != nil {
		t.Fatalf("first QueueOwned: %v", err)
	}

	again, err := QueueOwned(h.store, h.queue)
	if err != nil {
		t.Fatalf("second QueueOwned: %v", err)
	}

	if again != 0 {
		t.Errorf("queued %d on the second pass, want 0", again)
	}
	if got := h.queued(); len(got) != 1 {
		t.Errorf("queue holds %d rows, want 1", len(got))
	}
}

// An owned repository is queued because the operator owns it, not because anything referenced it.
// Naming a referrer would invent a dependency that does not exist.
func TestAnOwnedRepositoryIsNotAttributedToAReferrer(t *testing.T) {
	h := newSeedHarness(t)
	h.declare("acme/service")
	if _, err := h.store.InsertOwnedRepository("acme/service"); err != nil {
		t.Fatalf("InsertOwnedRepository: %v", err)
	}

	if _, err := QueueOwned(h.store, h.queue); err != nil {
		t.Fatalf("QueueOwned: %v", err)
	}

	var from string
	if err := h.store.DB().QueryRow(
		`SELECT COALESCE(discovered_from, '') FROM abom_frontier WHERE node_key = ?`,
		"acme/service").Scan(&from); err != nil {
		t.Fatalf("reading discovered_from: %v", err)
	}
	if from != "" {
		t.Errorf("discovered_from = %q, want nothing claimed", from)
	}
}

// queued reads the whole queue, whatever its state.
func (h *seedHarness) queued() []queuedRow {
	h.t.Helper()
	rows, err := h.store.DB().Query(
		`SELECT node_key, COALESCE(owner,''), COALESCE(repo,''), depth
		   FROM abom_frontier ORDER BY node_key`)
	if err != nil {
		h.t.Fatalf("reading the queue: %v", err)
	}
	defer rows.Close()

	var out []queuedRow
	for rows.Next() {
		var r queuedRow
		if err := rows.Scan(&r.NodeKey, &r.Owner, &r.Repo, &r.Depth); err != nil {
			h.t.Fatalf("scanning a queue row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatalf("reading the queue: %v", err)
	}
	return out
}

type queuedRow struct {
	NodeKey string
	Owner   string
	Repo    string
	Depth   int
}

// wholeOwned counts reads of every owned repository in the organization.
type wholeOwned struct {
	store.Backend
	reads int
}

func (w *wholeOwned) OwnedRepositories() ([]string, error) {
	w.reads++
	return w.Backend.OwnedRepositories()
}

// Each account's owned repositories are queued as soon as its listing is recorded, so seeding one
// account queues that account alone, whatever case its name is given in, and reads no other's.
func TestSeedingOneAccountQueuesThatAccountAlone(t *testing.T) {
	h := newSeedHarness(t)
	for _, name := range []string{"acme/service", "acme/worker", "octo/tool"} {
		h.declare(name)
		if _, err := h.store.InsertOwnedRepository(name); err != nil {
			t.Fatalf("InsertOwnedRepository: %v", err)
		}
	}

	counted := &wholeOwned{Backend: h.store}
	n, err := QueueOwned(counted, h.queue, "ACME")
	if err != nil {
		t.Fatal(err)
	}
	if counted.reads != 0 {
		t.Errorf("queueing one account read every owned repository %d times; want that account's alone", counted.reads)
	}

	var keys []string
	for _, item := range h.queued() {
		keys = append(keys, item.NodeKey)
	}
	if n != 2 || strings.Join(keys, " ") != "acme/service acme/worker" {
		t.Errorf("queued %d: %v, want acme's two repositories and nothing of octo's", n, keys)
	}
}
