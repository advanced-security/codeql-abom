package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/sourcepolicy"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// A delivery promises what follows it, so the processor asks the loop, which answers only what it can
// do: one that cannot enumerate, refresh advisories or probe would settle "listing requested" for a
// listing nothing will run.
func TestTheEventProcessorAsksOnlyWhatTheLoopCanDo(t *testing.T) {
	s := openStore(t)
	kinds := []supervisor.Asking{supervisor.List, supervisor.ListWhole, supervisor.Read, supervisor.Reprobe,
		supervisor.RefreshAdvisories}
	idle := &supervisor.Supervisor{Store: s, Queue: s.Frontier(store.FrontierOptions{}), Expander: &expand.Expander{}}
	if p := newProcessor(s, idle, nil, nil, 0, io.Discard); p.Loop != idle {
		t.Error("the processor does not ask the loop")
	}
	for _, kind := range kinds {
		if idle.Answers(kind) {
			t.Errorf("a loop that cannot enumerate, refresh advisories or probe answers ask %d", kind)
		}
	}

	busy := &supervisor.Supervisor{Store: s, Queue: s.Frontier(store.FrontierOptions{}), Expander: &expand.Expander{},
		Enumerate: func(context.Context, enumerate.Ask) (int, error) { return 0, nil },
		Advisor:   func(context.Context) (int, error) { return 0, nil },
		Rechecker: &expand.Rechecker{}}
	for _, kind := range kinds {
		if !busy.Answers(kind) {
			t.Errorf("a loop that can do all of it does not answer ask %d", kind)
		}
	}
	if p := newProcessor(s, busy, nil, nil, 0, io.Discard); p.Wake == nil {
		t.Error("the processor cannot wake the loop")
	}
}

// A repository event makes the loop's admission read the repository again: kept for a day, a public
// reading would admit a repository just made private.
func TestARepositoryEventReachesTheLoopsAdmission(t *testing.T) {
	s := openStore(t)
	reads := 0
	policy := &sourcepolicy.Policy{Read: countedSource{&reads}, Owned: func(string) (bool, error) { return false, nil }}
	loop := &supervisor.Supervisor{Store: s, Queue: s.Frontier(store.FrontierOptions{}), Expander: &expand.Expander{SourcePolicy: policy}}
	p := newProcessor(s, loop, nil, nil, 0, io.Discard)
	if p.Forget == nil {
		t.Fatal("the processor has no way to have admission read a repository again")
	}
	_ = policy.Check(context.Background(), "acme/repo")
	p.Forget("ACME/repo")
	_ = policy.Check(context.Background(), "acme/repo")
	if reads != 2 {
		t.Errorf("after the event admission read the repository %d times in all, want twice", reads)
	}
}

// countedSource reads every repository as public, counting the reads.
type countedSource struct{ reads *int }

func (c countedSource) SourceAccess(_ context.Context, repository string) (catalog.SourceAccess, error) {
	*c.reads++
	return catalog.SourceAccess{Repository: repository, Visibility: "public"}, nil
}
func (countedSource) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return catalog.DefaultSetup{}, nil
}
func (countedSource) CheckScanningAccess(context.Context, string) error { return nil }

// Following up an event is work of its own. What the processor reads of GitHub — protected
// branches, a database, a push's dependency comparison — is on the event follow-up meter, and
// enumeration's shows only enumeration.
func TestEventFollowUpReadsAreChargedToTheirOwnPool(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "test-token")
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
	}))
	defer gh.Close()
	s := openStore(t)
	pools := work.NewTokenPools()
	reader := githubReader(context.Background(), gh.URL, s, nil, pools, eventReads)
	loop := &supervisor.Supervisor{Store: s, Queue: s.Frontier(store.FrontierOptions{}), Expander: &expand.Expander{}}
	p := newProcessor(s, loop, reader, nil, 0, io.Discard)
	if p.Branches == nil || p.Databases == nil || p.Setup == nil || p.Dependencies == nil {
		t.Fatalf("the processor was left without a reader: %+v", p)
	}

	ctx := context.Background()
	if _, err := p.Branches(ctx, "acme/service"); err != nil {
		t.Fatalf("Branches: %v", err)
	}
	if _, err := p.Dependencies(ctx, "acme/service", strings.Repeat("a", 40), strings.Repeat("b", 40)); err != nil {
		t.Fatalf("Dependencies: %v", err)
	}
	_, _ = p.Databases(ctx, "acme/service", "actions")

	spent := map[string]int{}
	for _, sp := range pools.Drain() {
		spent[sp.Pool+"/"+sp.Unit] += sp.Requests
	}
	if spent[work.PoolEvents+"/"+work.UnitREST] != 3 || len(spent) != 1 {
		t.Errorf("spent %v, want three REST requests on the event follow-up pool and nothing else", spent)
	}
}

// Holding a push for code scanning trades latency for what the crawl then takes, so a server that
// takes nothing from code scanning never holds one, whatever wait it was given.
func TestAPushWaitsForCodeScanningOnlyWhereTheCrawlTakesWhatItSupplies(t *testing.T) {
	s := openStore(t)
	loop := &supervisor.Supervisor{Store: s, Queue: s.Frontier(store.FrontierOptions{}), Expander: &expand.Expander{}}
	if p := newProcessor(s, loop, nil, nil, 10*time.Minute, io.Discard); p.CodeScanningWait != 0 {
		t.Errorf("a crawl taking nothing from code scanning holds pushes for %s", p.CodeScanningWait)
	}
	loop.Expander.CodeScanning = catalog.New("http://127.0.0.1:1", "", nil)
	if p := newProcessor(s, loop, nil, nil, 10*time.Minute, io.Discard); p.CodeScanningWait != 10*time.Minute {
		t.Errorf("a crawl taking code scanning's work holds pushes for %s, want 10m", p.CodeScanningWait)
	}
}
