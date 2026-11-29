package serve

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
)

// series is one sample of a scrape: a family's name, its labels and its value.
type series struct {
	name   string
	labels map[string]string
	value  float64
}

var (
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)`)
	labelPair  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)
)

// exposition reads Prometheus' text format as a scraper does, so a test asserts what a series says
// rather than how one encoder happened to order its labels.
func exposition(t *testing.T, body string) []series {
	t.Helper()
	var out []series
	for line := range strings.Lines(body) {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("not a sample: %q", line)
		}
		v, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		s := series{name: m[1], labels: map[string]string{}, value: v}
		for _, p := range labelPair.FindAllStringSubmatch(m[2], -1) {
			s.labels[p[1]] = p[2]
		}
		out = append(out, s)
	}
	return out
}

// valueOf finds the one series of name whose labels include every pair given.
func valueOf(all []series, name string, labels ...string) (float64, bool) {
	for _, s := range all {
		if s.name != name {
			continue
		}
		match := true
		for i := 0; i+1 < len(labels); i += 2 {
			if s.labels[labels[i]] != labels[i+1] {
				match = false
				break
			}
		}
		if match {
			return s.value, true
		}
	}
	return 0, false
}

// settled hears of each reading of coverage srv takes from now on.
func settled(srv *Server) chan struct{} {
	if srv.coverage.settled == nil {
		srv.coverage.settled = make(chan struct{}, 64)
	}
	return srv.coverage.settled
}

// awaitReading waits for the next reading of coverage to settle.
func awaitReading(t *testing.T, srv *Server) {
	t.Helper()
	select {
	case <-settled(srv):
	case <-time.After(30 * time.Second):
		t.Fatal("no reading of coverage settled")
	}
}

// read waits for the first reading of coverage, which the first scrape a process answers only starts.
func read(t *testing.T, srv *Server, scrape func()) {
	t.Helper()
	if srv.coverage.readings() > 0 {
		return
	}
	settled(srv)
	scrape()
	awaitReading(t, srv)
}

// scrape is what a scrape serves once coverage has been read.
func scrape(t *testing.T, srv *Server) []series {
	t.Helper()
	read(t, srv, func() { get(t, srv, "/metrics") })
	rec := get(t, srv, "/metrics")
	if rec.Code != 200 {
		t.Fatalf("/metrics answered %d: %s", rec.Code, rec.Body.String())
	}
	return exposition(t, rec.Body.String())
}

// An alert is only as good as the series it reads. Every tier and state is a series, zero included,
// so "more than zero stuck" can fire and clear; a time nobody measured is no series at all, never a
// zero that reads as 1970; and an unavailable row says whether access or a gone reference is why.
func TestMetricsCountTheQueueByTierStateAndCauseAndSayWhichAccountsAreUnread(t *testing.T) {
	srv, s := newServer(t)
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{{Owner: "octo", Kind: store.AccountOrganization, Enabled: true}},
		store.DeclaredByInterface); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`
		INSERT INTO abom_frontier (node_key, owner, repo, ref, depth, status, score, enqueued_at, attempts, completed_at, reason)
		VALUES ('a/stuck','a','stuck','v1',1,'pending',1,'2026-01-01',?,NULL,'exit status 32'),
		       ('b/private','b','private','v1',2,'unavailable',1,'2026-01-01',0,'2026-02-03T04:05:06Z',
		        'dependency unavailable: cloning https://github.com/b/private.git at "v1": remote: Repository not found.'),
		       ('b/later','b','later','v1',2,'unavailable',1,'2026-01-01',0,'2026-02-04T00:00:00Z',
		        'dependency unavailable: cloning https://github.com/b/later.git at "v1": remote: Repository not found.'),
		       ('b/empty','b','empty','v1',2,'unavailable',1,'2026-01-01',0,NULL,
		        'dependency unavailable: empty has no workflows or action manifest')`,
		store.DefaultStuckAfter); err != nil {
		t.Fatal(err)
	}

	read(t, srv, func() { get(t, srv, "/metrics") })
	rec := get(t, srv, "/metrics")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q, want Prometheus text exposition", ct)
	}
	if !strings.Contains(rec.Body.String(), "# TYPE abom_frontier_rows gauge\n") {
		t.Errorf("abom_frontier_rows is not typed a gauge:\n%s", rec.Body.String())
	}
	all := exposition(t, rec.Body.String())
	for _, want := range []struct {
		name   string
		labels []string
		value  float64
	}{
		{"abom_frontier_rows", []string{"tier", "direct", "state", "stuck"}, 1},
		{"abom_frontier_rows", []string{"tier", "direct", "state", "retrying"}, 0},
		{"abom_frontier_rows", []string{"tier", "owned", "state", "unavailable"}, 0},
		{"abom_frontier_rows", []string{"tier", "transitive", "state", "unavailable"}, 3},
		{"abom_frontier_unavailable_rows", []string{"tier", "transitive", "cause", "access"}, 2},
		{"abom_frontier_unavailable_rows", []string{"tier", "transitive", "cause", "other"}, 1},
		{"abom_frontier_unavailable_rows", []string{"tier", "transitive", "cause", "absent"}, 0},
		{"abom_frontier_unavailable_oldest_timestamp_seconds", []string{"tier", "transitive", "cause", "access"}, 1770091506},
		{"abom_account_unread", []string{"account", "octo"}, 1},
	} {
		got, ok := valueOf(all, want.name, want.labels...)
		if !ok || got != want.value {
			t.Errorf("%s%v = %v (present %v), want %v", want.name, want.labels, got, ok, want.value)
		}
	}
	for _, never := range []struct {
		name   string
		labels []string
	}{
		{"abom_frontier_unavailable_oldest_timestamp_seconds", []string{"tier", "transitive", "cause", "other"}},
		{"abom_frontier_unavailable_oldest_timestamp_seconds", []string{"tier", "transitive", "cause", "absent"}},
		{"abom_account_last_read_timestamp_seconds", []string{"account", "octo"}},
	} {
		if _, ok := valueOf(all, never.name, never.labels...); ok {
			t.Errorf("/metrics carries %s%v, which nothing measured", never.name, never.labels)
		}
	}
}

// The process's own instruments, such as what the worker pools spent, are scraped beside coverage
// from the same endpoint, so one scrape says how much is left to analyze and what analyzing costs.
func TestMetricsCarryTheProcessInstrumentsBesideCoverage(t *testing.T) {
	carried := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "abom_test_carried_beside_coverage_total", Help: "A test's own counter."})
	telemetry.Registry.MustRegister(carried)
	t.Cleanup(func() { telemetry.Registry.Unregister(carried) })
	carried.Add(3)
	srv, _ := newServer(t)

	all := scrape(t, srv)

	if got, ok := valueOf(all, "abom_test_carried_beside_coverage_total"); !ok || got != 3 {
		t.Errorf("the process's counter reads %v (present %v), want 3", got, ok)
	}
	if _, ok := valueOf(all, "abom_frontier_rows"); !ok {
		t.Error("the scrape carries no coverage")
	}
}

// countingStore counts the reads coverage takes, holds them while blocked is set, and fails them
// while failing is.
type countingStore struct {
	store.Backend
	reads   atomic.Int32
	blocked atomic.Pointer[chan struct{}]
	failing atomic.Bool
}

func (c *countingStore) FrontierTallies(stuckAfter int) ([]store.FrontierTally, error) {
	c.reads.Add(1)
	if hold := c.blocked.Load(); hold != nil {
		<-*hold
	}
	if c.failing.Load() {
		return nil, errors.New("the store is gone")
	}
	return c.Backend.FrontierTallies(stuckAfter)
}

func (c *countingStore) UnavailableRows() ([]store.UnavailableRow, error) {
	c.reads.Add(1)
	return c.Backend.UnavailableRows()
}

func (c *countingStore) OwnedScope() ([]store.DeclaredAccount, error) {
	c.reads.Add(1)
	return c.Backend.OwnedScope()
}

// A scrape that waited for the store would wait behind ingestion on its one connection, and time out
// exactly when a saturated crawl is the thing being watched. So a burst of scrapes reads the store
// once a period, and a scrape due a new reading answers from the last one while it is taken.
func TestAScrapeAnswersFromTheLastReadingAndNeverWaitsForTheStore(t *testing.T) {
	srv, s := newServer(t)
	counted := &countingStore{Backend: s}
	srv.Store = counted
	var mu sync.Mutex
	now := time.Unix(1_000_000, 0)
	srv.coverage.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	for range 5 {
		scrape(t, srv)
	}
	if n := srv.coverage.readings(); n != 1 {
		t.Fatalf("a burst of five scrapes took %d readings of the store, want 1", n)
	}
	first := counted.reads.Load()
	if first == 0 {
		t.Fatal("no scrape read coverage at all")
	}
	if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, ref, depth, status, score, enqueued_at)
		VALUES ('c/new','c','new','',1,'pending',1,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	again := scrape(t, srv)
	if counted.reads.Load() != first {
		t.Fatalf("five scrapes and a sixth within the period read the store %d times, want the %d reads of one reading",
			counted.reads.Load(), first)
	}
	if got, _ := valueOf(again, "abom_frontier_rows", "tier", "direct", "state", "queued"); got != 0 {
		t.Errorf("a scrape within the period counted %v queued rows; it should answer from the last reading", got)
	}

	hold := make(chan struct{})
	counted.blocked.Store(&hold)
	mu.Lock()
	now = now.Add(time.Hour)
	mu.Unlock()
	answered := make(chan []series, 1)
	go func() { answered <- exposition(t, get(t, srv, "/metrics").Body.String()) }()
	select {
	case stale := <-answered:
		if got, _ := valueOf(stale, "abom_frontier_rows", "tier", "direct", "state", "queued"); got != 0 {
			t.Errorf("the scrape that started a reading counted %v queued rows, want the last reading's 0", got)
		}
	case <-time.After(10 * time.Second):
		close(hold)
		t.Fatal("a scrape waited for the store")
	}
	counted.blocked.Store(nil)
	close(hold)
	awaitReading(t, srv)
	if got, _ := valueOf(scrape(t, srv), "abom_frontier_rows", "tier", "direct", "state", "queued"); got != 1 {
		t.Errorf("the reading a stale scrape started reached the next scrape as %v queued, want 1", got)
	}
}

// Not even the first scrape a process answers waits for the store: a coordinator restarted mid-crawl is
// scraped while ingestion holds the store's one connection. It answers with no coverage, since none has
// been read, never with a zero, and the reading it starts is what a later scrape serves.
func TestTheFirstScrapeDoesNotWaitForTheStoreEither(t *testing.T) {
	srv, s := newServer(t)
	counted := &countingStore{Backend: s}
	srv.Store = counted
	settled(srv)
	if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, ref, depth, status, score, enqueued_at)
		VALUES ('c/first','c','first','',1,'pending',1,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	counted.blocked.Store(&hold)
	answered := make(chan []series, 1)
	go func() { answered <- exposition(t, get(t, srv, "/metrics").Body.String()) }()
	select {
	case first := <-answered:
		if _, ok := valueOf(first, "abom_frontier_rows", "tier", "direct", "state", "queued"); ok {
			t.Error("the first scrape served coverage nothing had read yet")
		}
		if _, ok := valueOf(first, "abom_coverage_reading_timestamp_seconds"); ok {
			t.Error("the first scrape dated a reading nothing had taken")
		}
	case <-time.After(10 * time.Second):
		close(hold)
		t.Fatal("the first scrape waited for the store")
	}
	// A reading the store is slow to answer is the one every scrape meanwhile waits on, not one each.
	get(t, srv, "/metrics")
	if n := counted.reads.Load(); n != 1 {
		t.Errorf("two scrapes while the store was held began %d readings, want 1", n)
	}
	counted.blocked.Store(nil)
	close(hold)
	awaitReading(t, srv)
	served := exposition(t, get(t, srv, "/metrics").Body.String())
	if got, _ := valueOf(served, "abom_frontier_rows", "tier", "direct", "state", "queued"); got != 1 {
		t.Errorf("the reading the first scrape started reached the next scrape as %v queued, want 1", got)
	}
}

// A reading the store failed must not blank coverage: every coverage alert would go quiet at once, and
// "nothing stuck" would read the same as "nothing known". The failure is counted, and when the served
// reading was taken says how stale it is.
func TestAFailedReadingKeepsTheLastAndSaysSo(t *testing.T) {
	srv, s := newServer(t)
	counted := &countingStore{Backend: s}
	srv.Store = counted
	if _, err := s.DB().Exec(`INSERT INTO abom_frontier (node_key, owner, repo, ref, depth, status, score, enqueued_at)
		VALUES ('c/kept','c','kept','',1,'pending',1,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_000_000, 0)
	srv.coverage.now = func() time.Time { return now }
	scrape(t, srv)

	counted.failing.Store(true)
	now = now.Add(time.Hour)
	scrape(t, srv)
	awaitReading(t, srv)
	all := scrape(t, srv)

	if got, _ := valueOf(all, "abom_frontier_rows", "tier", "direct", "state", "queued"); got != 1 {
		t.Errorf("after a failed reading the queue reads %v queued, want the last reading's 1", got)
	}
	if got, _ := valueOf(all, "abom_coverage_reading_failures_total"); got != 1 {
		t.Errorf("failed readings = %v, want 1", got)
	}
	if got, ok := valueOf(all, "abom_coverage_reading_timestamp_seconds"); !ok || got != 1_000_000 {
		t.Errorf("the served reading was taken at %v (present %v), want the first reading's 1000000", got, ok)
	}
}

// The series a scrape serves cannot grow with the corpus: a label naming a repository, a reference or
// an owner would multiply them by a hundred thousand, and Prometheus would carry every one forever.
func TestTheSeriesAScrapeServesDoNotGrowWithTheRepositoriesQueued(t *testing.T) {
	srv, s := newServer(t)
	now := time.Unix(1_000_000, 0)
	srv.coverage.now = func() time.Time { return now }
	queue := func(from, n int) {
		t.Helper()
		states := []string{"pending", "running", "done", "unavailable", "nothing"}
		for i := from; i < from+n; i++ {
			state := states[i%len(states)]
			if _, err := s.DB().Exec(`INSERT INTO abom_frontier
				(node_key, owner, repo, ref, depth, status, score, enqueued_at, completed_at, reason, attempts)
				VALUES (?, ?, ?, ?, ?, ?, 1, '2026-01-01', '2026-01-02T00:00:00Z', 'remote: Repository not found.', ?)`,
				fmt.Sprintf("owner%d/repo%d", i, i), fmt.Sprintf("owner%d", i), fmt.Sprintf("repo%d", i),
				fmt.Sprintf("v%d", i), i%4, state, i%3); err != nil {
				t.Fatal(err)
			}
		}
	}
	count := func() map[string]int {
		t.Helper()
		got := map[string]int{}
		for _, s := range scrape(t, srv) {
			if strings.HasPrefix(s.name, "abom_") {
				got[s.name]++
			}
		}
		return got
	}

	queue(0, 25)
	scrape(t, srv)
	small := count()
	queue(25, 250)
	now = now.Add(time.Hour)
	scrape(t, srv)
	awaitReading(t, srv)
	all := scrape(t, srv)
	total := 0.0
	for _, s := range all {
		if s.name == "abom_frontier_rows" {
			total += s.value
		}
	}
	if total != 275 {
		t.Fatalf("the scrape counts %v queue rows, want all 275: it was not served from the new reading", total)
	}
	large := count()
	names := map[string]bool{}
	for n := range large {
		names[n] = true
	}
	for n := range small {
		names[n] = true
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if large[name] != small[name] {
			t.Errorf("%s grew from %d series to %d when the queue grew elevenfold", name, small[name], large[name])
		}
	}
}

// Load on the API shows where a scraper reads, without mapping the API: a class of route, never a
// route, because route names with their latencies are a map of what exists and what is expensive.
// That map stays behind --diagnostics.
func TestRequestsAreTimedByClassOfRouteAndNeverByRoute(t *testing.T) {
	srv, _ := newServer(t)
	get(t, srv, "/api/summary")
	get(t, srv, "/api/frontier")
	get(t, srv, "/api/nothing-answers-this")
	get(t, srv, "/api/graph/export")
	srv.Handler().ServeHTTP(httptest.NewRecorder(), controlRequest("/api/discovery/start"))

	all := scrape(t, srv)

	classes := map[string]bool{"read": true, "control": true, "events": true, "export": true, "auth": true,
		"metrics": true, "interface": true, "other": true}
	codes := map[string]bool{"1xx": true, "2xx": true, "3xx": true, "4xx": true, "5xx": true}
	seen := 0
	for _, s := range all {
		if s.name != "abom_http_request_seconds_count" {
			continue
		}
		seen++
		if len(s.labels) != 2 || !classes[s.labels["class"]] || !codes[s.labels["code"]] {
			t.Errorf("a request series is labeled %v; want only a class of route and a class of status", s.labels)
		}
	}
	if seen == 0 {
		t.Fatal("no request was timed")
	}
	if got, _ := valueOf(all, "abom_http_request_seconds_count", "class", "read", "code", "2xx"); got != 2 {
		t.Errorf("answered reads = %v, want the summary and the frontier", got)
	}
	if got, _ := valueOf(all, "abom_http_request_seconds_count", "class", "read", "code", "4xx"); got != 1 {
		t.Errorf("refused reads = %v, want the path nothing answers", got)
	}
	if got, ok := valueOf(all, "abom_http_request_seconds_count", "class", "export"); !ok || got != 1 {
		t.Errorf("exports = %v (present %v), want the graph export", got, ok)
	}
	if got, ok := valueOf(all, "abom_http_request_seconds_count", "class", "control"); !ok || got != 1 {
		t.Errorf("controls = %v (present %v), want the start", got, ok)
	}
}

// What waits is counted by tier, by what began its wait and by the state it waits in, every
// combination a series so a sum over them never jumps when one first appears; the oldest wait of a
// tier and cause is dated, and a wait whose start was never recorded dates nothing.
func TestTheBacklogIsCountedByWhatBeganItAndItsOldestWaitDated(t *testing.T) {
	srv, s := newServer(t)
	if _, err := s.DB().Exec(`
		INSERT INTO abom_frontier (node_key, owner, repo, ref, depth, status, score, enqueued_at, attempts, pending_since, pending_via)
		VALUES ('a/one','a','one','',1,'pending',1,'2026-01-01',0,'2026-03-01T12:00:01Z','event'),
		       ('a/two','a','two','',1,'pending',1,'2026-01-01',0,'2026-03-01T12:00:01.5Z','event'),
		       ('a/three','a','three','',1,'running',1,'2026-01-01',0,'2026-03-01T13:00:00Z','poll'),
		       ('a/four','a','four','',1,'pending',1,'2026-01-01',2,NULL,NULL),
		       ('a/five','a','five','',1,'done',1,'2026-01-01',0,'2026-03-01T09:00:00Z','new')`); err != nil {
		t.Fatal(err)
	}

	all := scrape(t, srv)

	for _, want := range []struct {
		labels []string
		value  float64
	}{
		{[]string{"tier", "direct", "via", "event", "state", "queued"}, 2},
		{[]string{"tier", "direct", "via", "poll", "state", "running"}, 1},
		{[]string{"tier", "direct", "via", "unrecorded", "state", "retrying"}, 1},
		{[]string{"tier", "direct", "via", "new", "state", "queued"}, 0},
		{[]string{"tier", "owned", "via", "sweep", "state", "stuck"}, 0},
	} {
		if got, ok := valueOf(all, "abom_changes_pending", want.labels...); !ok || got != want.value {
			t.Errorf("abom_changes_pending%v = %v (present %v), want %v", want.labels, got, ok, want.value)
		}
	}
	if got, ok := valueOf(all, "abom_changes_oldest_pending_timestamp_seconds", "tier", "direct", "via", "event"); !ok ||
		got != float64(time.Date(2026, 3, 1, 12, 0, 1, 0, time.UTC).Unix()) {
		t.Errorf("the oldest event wait began at %v (present %v), want 12:00:01, which is before 12:00:01.5 "+
			"however the two are written", got, ok)
	}
	for _, never := range [][]string{{"tier", "direct", "via", "unrecorded"}, {"tier", "direct", "via", "new"}} {
		if _, ok := valueOf(all, "abom_changes_oldest_pending_timestamp_seconds", never...); ok {
			t.Errorf("the oldest wait of %v is dated, but nothing waiting there recorded a start", never)
		}
	}
}
