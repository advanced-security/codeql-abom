package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// The served crawl claims, settles and measures inside one owned closure, walked once: the queue
// claims only inside it, the expander's settles share the queue's walk rather than reading every
// dependency edge again, and the server measures the closure the crawl claims in.
func TestTheServedCrawlClaimsSettlesAndMeasuresInsideOneWalk(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "test-token")
	s := openStore(t)
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "octo", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertOwnedRepository("octo/mine"); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseServeArgs([]string{"--db", filepath.Join(t.TempDir(), "abom.db"), "--expand-round=45s",
		"--work-dir", t.TempDir()}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	counted := &edgeReads{Backend: s}
	loop, err := newSupervisor(counted, cfg.discovery, "", nil, io.Discard)
	if err != nil {
		t.Fatalf("newSupervisor: %v", err)
	}
	if loop.Options.Round != 45*time.Second {
		t.Errorf("--expand-round=45s runs rounds of %v", loop.Options.Round)
	}
	if _, err := loop.Queue.Enqueue([]store.Item{
		{NodeKey: "octo/mine", Owner: "octo", Repo: "mine", Depth: 0},
		{NodeKey: "octo/mine/.github/actions/a", Owner: "octo", Repo: "mine", Subpath: ".github/actions/a", Depth: 1},
		{NodeKey: "left/behind", Owner: "left", Repo: "behind", Depth: 1},
	}); err != nil {
		t.Fatal(err)
	}
	var claimed []string
	for range 3 {
		items, err := loop.Queue.Claim(1)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		for _, it := range items {
			claimed = append(claimed, it.NodeKey)
		}
	}
	if slices.Contains(claimed, "left/behind") || len(claimed) != 2 {
		t.Errorf("claimed %v, want only what the owned closure holds", claimed)
	}
	if loop.Expander.Walks == nil {
		t.Fatal("the served crawl's settles take the owned closure whole")
	}
	if _, err := loop.Expander.Walks.Names(); err != nil {
		t.Fatal(err)
	}
	if n := counted.n.Load(); n != 1 {
		t.Errorf("the claims and the settles' walk read the organization's dependency edges %d times; want once", n)
	}

	srv, err := newConfiguredServer(context.Background(), serveConfig{}, started{}, s, loop, pools{}, io.Discard)
	if err != nil {
		t.Fatalf("newConfiguredServer: %v", err)
	}
	if srv.QueueClosure == nil {
		t.Fatal("the server measures the whole queue while the crawl claims inside the closure")
	}
	if names, err := srv.QueueClosure(); err != nil || !slices.Equal(names, []string{"octo/mine"}) {
		t.Errorf("the server's closure = %v, %v; want the owned repository", names, err)
	}
}

// A repository read in full that declares nothing was not a failure: the log says what was read.
// A real failure still says FAILED.
func TestTheDiscoveryLogDoesNotCallNothingToAnalyzeAFailure(t *testing.T) {
	var log bytes.Buffer
	logged := logDiscoveryFailures(&log)

	logged(work.Event{Kind: work.EventFailed, Job: work.Job{Repository: "octo/docs"},
		Err: &expand.NothingToAnalyze{Why: "docs has no workflows or action manifest"}})
	logged(work.Event{Kind: work.EventFailed, Job: work.Job{Repository: "octo/app"},
		Err: errors.New("codeql database create: exit status 32")})

	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 2 || strings.Contains(lines[0], "FAILED") || strings.Contains(lines[0], "unavailable") ||
		!strings.Contains(lines[0], "read octo/docs: docs has no workflows or action manifest") {
		t.Errorf("log = %q, want the read stated without calling it a failure", log.String())
	}
	if !strings.Contains(lines[len(lines)-1], "FAILED octo/app") {
		t.Errorf("log = %q, want the real failure still called one", log.String())
	}
}

// edgeReads counts the reads of every dependency edge in the organization.
type edgeReads struct {
	store.Backend
	n atomic.Int32
}

func (e *edgeReads) RepositoryDependencies() ([]store.RepositoryDependency, error) {
	e.n.Add(1)
	return e.Backend.RepositoryDependencies()
}
