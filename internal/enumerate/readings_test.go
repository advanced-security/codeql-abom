package enumerate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// Each owned repository costs a request or more to read what it protects and how code scanning is
// set up, so read before the queue they would hold a large organization's first analysis behind its
// budget: a listing queues first, and hands them to the readings rather than reading them itself.
func TestAListingQueuesBeforeAnyRepositoryIsReadOneByOne(t *testing.T) {
	s := newStore(t)
	branches, setup := &protections{}, &setups{}
	readings := &Readings{Store: s, Branches: branches.read, Setup: setup.read}
	readAtQueue := -1
	report, err := Run(context.Background(), Options{Store: s,
		Read:     byAccount(map[string]catalog.Listing{"has-ghas": {Route: catalog.RouteGraphQL, Full: true, Repositories: onMain("has-ghas/one", "has-ghas/two")}}),
		Readings: readings,
		Queue: func(...string) (int, error) {
			readAtQueue = len(branches.asked) + len(setup.sorted())
			return 2, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if readAtQueue != 0 || report.Queued != 2 {
		t.Errorf("%d repositories read before %d were queued; want none read first", readAtQueue, report.Queued)
	}
	if len(branches.asked)+len(setup.sorted()) != 0 {
		t.Errorf("the listing read %v and %v itself; want them handed over", branches.asked, setup.sorted())
	}
	if handed := readings.Progress().Pending; handed != 2 {
		t.Errorf("handed %d to be read; want both owned repositories the listing named", handed)
	}
}

// A repository somebody named, by an event or a resync, is read before it is queued: the fix that
// prompted it is as often to the token or the setup as to the repository.
func TestANamedRepositoryIsStillReadBeforeItIsQueued(t *testing.T) {
	s := newStore(t)
	branches, setup := &protections{}, &setups{}
	readings := &Readings{Store: s, Branches: branches.read, Setup: setup.read}
	var readAtQueue []string
	if _, err := Run(context.Background(), Options{Store: s,
		Ask: Ask{Repositories: []string{"has-ghas/one"}},
		ReadRepository: func(context.Context, string) (catalog.Listing, error) {
			return catalog.Listing{Route: catalog.RouteREST, Repositories: onMain("has-ghas/one")}, nil
		},
		Readings: readings,
		Queue: func(owners ...string) (int, error) {
			readAtQueue = append(slices.Clone(branches.asked), owners...)
			return 1, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(readAtQueue, []string{"has-ghas/one", "has-ghas"}) || !slices.Equal(setup.sorted(), []string{"has-ghas/one"}) {
		t.Errorf("read %v before queueing and set up %v; want has-ghas/one read, then has-ghas queued", readAtQueue, setup.sorted())
	}
	if pending := readings.Progress().Pending; pending != 0 {
		t.Errorf("handed %d on; a named repository is read before it is queued", pending)
	}
}

// ownership counts how often the whole organization's owned repositories are listed.
type ownership struct {
	store.Backend
	listed int
}

func (o *ownership) OwnedRepositories() ([]string, error) {
	o.listed++
	return o.Backend.OwnedRepositories()
}

// Every repository handed over is read once, whatever the listings that named it again while it
// waited; one that cannot be read is counted and left for the next listing rather than asked again
// until it answers. Ownership is read for what is being read, never the whole organization per batch.
func TestReadingsReadEachRepositoryHandedToThemOnce(t *testing.T) {
	s := newStore(t)
	names := []string{"has-ghas/one", "has-ghas/two"}
	for i := range 300 {
		names = append(names, fmt.Sprintf("has-ghas/other-%03d", i))
	}
	for _, name := range names {
		if _, err := s.InsertOwnedRepository(name); err != nil {
			t.Fatal(err)
		}
	}
	counted := &ownership{Backend: s}
	branches := &protections{fail: map[string]error{"has-ghas/two": errors.New("502 Bad Gateway")}}
	setup := &setups{}
	r := &Readings{Store: counted, Branches: branches.read, Setup: setup.read}
	r.Add([]string{"has-ghas/one", "has-ghas/two", "someone/else"})
	r.Add([]string{"has-ghas/one"})

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx, t.Logf) }()
	waittest.Until(t, "both owned repositories read", func() bool { return r.Progress().Read+r.Progress().Unread >= 2 })
	stop()
	<-done

	if got := r.Progress(); got.Pending != 0 || got.Read != 1 || got.Unread != 1 || got.Why == "" {
		t.Errorf("progress %+v; want has-ghas/one read, has-ghas/two unread and why, nothing pending", got)
	}
	if !slices.Equal(branches.asked, []string{"has-ghas/one", "has-ghas/two"}) {
		t.Errorf("branches asked of %v; want each owned repository once", branches.asked)
	}
	if !slices.Equal(setup.sorted(), []string{"has-ghas/one", "has-ghas/two"}) {
		t.Errorf("setup read for %v; want each owned repository once", setup.sorted())
	}
	if counted.listed != 0 {
		t.Errorf("listed every owned repository %d times to read 3; want ownership read for those 3", counted.listed)
	}
}

// Every worker waits while nothing is queued, so each account is queued as soon as it is recorded,
// while the rest are listed.
func TestEachAccountIsQueuedAsSoonAsItIsListed(t *testing.T) {
	s := newStore(t)
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true},
		{Owner: "octo", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	listings := byAccount(map[string]catalog.Listing{
		"has-ghas": {Route: catalog.RouteGraphQL, Full: true, Repositories: onMain("has-ghas/one")},
		"octo":     {Route: catalog.RouteGraphQL, Full: true, Repositories: onMain("octo/two")},
	})
	var order []string
	report, err := Run(context.Background(), Options{Store: s,
		Read: func(ctx context.Context, account string, marks catalog.Marks) (catalog.Listing, error) {
			order = append(order, "list "+account)
			return listings(ctx, account, marks)
		},
		Queue: func(owners ...string) (int, error) {
			order = append(order, "queue "+strings.Join(owners, ","))
			return 1, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list has-ghas", "queue has-ghas", "list octo", "queue octo"}
	if !slices.Equal(order, want) || report.Queued != 2 {
		t.Errorf("did %v, queuing %d; want %v, queuing 2", order, report.Queued, want)
	}
}
