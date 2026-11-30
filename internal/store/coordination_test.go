package store

import (
	"errors"
	"testing"
	"time"
)

// A coordinator that lost its lease must not finish an attempt or publish what it buffered: its
// successor has already taken the work over.
func TestSchedulerOwnershipAndIngestionReceiptsAreFenced(t *testing.T) {
	var s Backend = newTestStore(t)
	first, acquired, err := s.AcquireLease("discovery", "first", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("first acquisition: %+v %v %v", first, acquired, err)
	}
	if _, acquired, err := s.AcquireLease("discovery", "second", time.Minute); err != nil || acquired {
		t.Fatalf("a second coordinator acquired a live lease: %v %v", acquired, err)
	}
	renewed, ok, err := s.RenewLease(first, time.Minute)
	if err != nil || !ok || renewed.Fence != first.Fence {
		t.Fatalf("renewal changed ownership: %+v %v %v", renewed, ok, err)
	}
	checkReceiptReplay(t, s, first)
	if began, err := s.BeginReceipt("attempt-two", "digest-two", first); err != nil || !began {
		t.Fatal("second receipt was not acquired", err)
	}
	fenced, err := s.WithLease(first)
	if err != nil {
		t.Fatal(err)
	}
	writer := fenced.NewWriter(0)
	if err := writer.AddNode(Node{Key: "stale/producer", Kind: "action"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseLease(first); err != nil {
		t.Fatal(err)
	}
	second, acquired, err := s.AcquireLease("discovery", "second", time.Minute)
	if err != nil || !acquired || second.Fence <= first.Fence {
		t.Fatalf("takeover did not advance the fence: %+v %v %v", second, acquired, err)
	}
	checkFormerCoordinatorIsFenced(t, s, first, writer)
	checkTakeoverRecoversTheAttempt(t, s, second)
}

func checkFormerCoordinatorIsFenced(t *testing.T, s Backend, first Lease, writer GraphWriter) {
	t.Helper()
	if _, ok, err := s.RenewLease(first, time.Minute); err != nil || ok {
		t.Fatalf("a former coordinator renewed somebody else's lease: %v %v", ok, err)
	}
	if err := s.CompleteReceipt("attempt-two", "digest-two", first); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a former coordinator completed an attempt: %v", err)
	}
	if err := writer.Flush(); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a former coordinator wrote buffered graph facts: %v", err)
	}
	if _, err := s.NodeID("stale/producer"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the rejected producer's graph facts were persisted: %v", err)
	}
}

func checkTakeoverRecoversTheAttempt(t *testing.T, s Backend, second Lease) {
	t.Helper()
	if began, err := s.BeginReceipt("attempt-two", "digest-two", second); err != nil || !began {
		t.Fatalf("takeover did not recover the incomplete attempt: %v %v", began, err)
	}
	if err := s.AbortReceipt("attempt-two", second); err != nil {
		t.Fatal(err)
	}
	if began, err := s.BeginReceipt("attempt-two", "digest-two", second); err != nil || !began {
		t.Fatalf("a failed attempt could not retry: %v %v", began, err)
	}
}

func checkReceiptReplay(t *testing.T, s Backend, lease Lease) {
	t.Helper()
	if began, err := s.BeginReceipt("attempt-one", "digest-one", lease); err != nil || !began {
		t.Fatalf("receipt acquisition: %v %v", began, err)
	}
	if _, err := s.BeginReceipt("attempt-one", "digest-one", lease); !errors.Is(err, ErrReceiptBusy) {
		t.Fatalf("an unfinished attempt looked completed: %v", err)
	}
	if err := s.CompleteReceipt("attempt-one", "digest-one", lease); err != nil {
		t.Fatal(err)
	}
	if began, err := s.BeginReceipt("attempt-one", "digest-one", lease); err != nil || began {
		t.Fatalf("a committed attempt was accepted twice: %v %v", began, err)
	}
	if _, err := s.BeginReceipt("attempt-one", "different-digest", lease); err == nil {
		t.Fatal("the same attempt ID accepted different evidence")
	}
}

// A lease is renewed while a long write holds the store, as recomputing reach does for twenty
// seconds and more: a renewal that waited behind it let the lease lapse, and a coordinator whose
// lease lapses stops, its pushes refused and its crawl left paused. SQLite serializes every write at
// the file, so there a second connection would wait all the same.
func TestALeaseIsRenewedWhileALongWriteHoldsTheStore(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite serializes every write at the file, so a renewal waits on a long write whatever its connection")
	}
	lease, acquired, err := s.AcquireLease("discovery", "holder", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquiring: %v %v", acquired, err)
	}
	// Through the fence, as every write the coordinator makes is: it holds the lease's row.
	long, err := s.withLease(lease).db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = long.Rollback() }()
	if _, err := long.Exec(`UPDATE abom_commit_sequence SET value = value WHERE singleton = 1`); err != nil {
		t.Fatal(err)
	}
	renewed := make(chan error, 1)
	go func() {
		_, ok, err := s.RenewLease(lease, time.Minute)
		if err == nil && !ok {
			err = ErrLeaseLost
		}
		renewed <- err
	}()

	select {
	case err := <-renewed:
		if err != nil {
			t.Errorf("renewing beside a long write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the lease was not renewed while a write held the store")
	}
}

// A write under the lease holds its row against a takeover but not against its holder's renewal: the
// renewal must not wait on the holder's own writes, and a successor must wait for every one still in
// flight. Read here outside the write lock, which also orders a takeover, so the row's own locks show.
func TestAWriteUnderTheLeaseHoldsItsRowAgainstATakeoverButNotARenewal(t *testing.T) {
	s := newTestStore(t)
	if !s.db.postgres {
		t.Skip("SQLite serializes every write at the file")
	}
	lease, acquired, err := s.AcquireLease("discovery", "holder", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("acquiring: %v %v", acquired, err)
	}
	inFlight, err := s.withLease(lease).db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inFlight.Rollback() }()
	other, err := openPostgres(s.dsn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock := func(mode string) error {
		raw, err := other.db.raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Rollback() }()
		tx := &transaction{Tx: raw, postgres: true}
		if _, err := tx.Exec(`SET LOCAL lock_timeout = '300ms'`); err != nil {
			t.Fatal(err)
		}
		_, _, err = other.readLease(tx, "discovery", mode)
		return err
	}

	takeover, renewal := lock(leaseTakeover), lock(leaseRenew)

	if takeover == nil {
		t.Error("a takeover locked the lease's row while a write under it was in flight")
	}
	if renewal != nil {
		t.Errorf("a renewal waited on a write under the lease it renews: %v", renewal)
	}
}
