package serve

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
)

// causeOther is an unavailable row whose reason Git or a probe did not word, so it is not named.
const causeOther = "other"

var (
	frontierRowsDesc = prometheus.NewDesc("abom_frontier_rows",
		"Queue rows by tier and state; stuck rows failed at least the attempt ceiling.", []string{"tier", "state"}, nil)
	unavailableRowsDesc = prometheus.NewDesc("abom_frontier_unavailable_rows",
		"Unavailable queue rows by tier and cause: access needs the App's access, absent names a reference that is gone.",
		[]string{"tier", "cause"}, nil)
	unavailableOldestDesc = prometheus.NewDesc("abom_frontier_unavailable_oldest_timestamp_seconds",
		"When the longest-unavailable row of a tier and cause was settled; absent when there is none, or none recorded when.",
		[]string{"tier", "cause"}, nil)
	accountUnreadDesc = prometheus.NewDesc("abom_account_unread",
		"1 when a declared account was never read, or its last read, or that of a repository in it, failed.",
		[]string{"account"}, nil)
	accountReadDesc = prometheus.NewDesc("abom_account_last_read_timestamp_seconds",
		"When a declared account was last listed or swept; absent when never.", []string{"account"}, nil)
	changesPendingDesc = prometheus.NewDesc("abom_changes_pending",
		"Rows waiting in a spell of pending work, by tier, what began the spell and the state it waits in.",
		[]string{"tier", "via", "state"}, nil)
	changesOldestDesc = prometheus.NewDesc("abom_changes_oldest_pending_timestamp_seconds",
		"When the longest-waiting spell of a tier and cause began; absent when none waits, or none recorded its start.",
		[]string{"tier", "via"}, nil)
	readingTakenDesc = prometheus.NewDesc("abom_coverage_reading_timestamp_seconds",
		"When the coverage a scrape serves was read from the store; absent until a reading has succeeded.", nil, nil)
	readingSecondsDesc = prometheus.NewDesc("abom_coverage_reading_seconds",
		"How long the served reading of coverage took, which no scrape waits for once one is served.", nil, nil)
	readingFailuresDesc = prometheus.NewDesc("abom_coverage_reading_failures_total",
		"Readings of coverage the store failed; each leaves the last reading served.", nil, nil)
)

// Every tier, cause and state of a spell is a series, zero included, so a rate or a sum over them never
// reads a series that appeared midway as a jump.
var (
	spellTiers  = []string{store.TierOwned, store.TierDirect, store.TierTransitive}
	spellCauses = []string{store.ViaNew, store.ViaEvent, store.ViaPoll, store.ViaSweep, store.ViaResync,
		store.ViaReobserve, store.ViaReanalyze, store.ViaReconsider, telemetry.Unrecorded}
	spellStates = []string{store.FrontierQueued, store.FrontierRetrying, store.FrontierStuck,
		store.FrontierWaiting, store.StatusRunning}
)

// coverageEvery is how long one reading of the queue serves scrapes. Shorter than any scrape interval
// worth configuring, so each scrape sees a reading taken since the one before it.
const coverageEvery = 30 * time.Second

// coverageCache is what /metrics last read of coverage. A scrape is served from it, so a scrape costs
// the same at a hundred thousand repositories as at a hundred and never waits behind ingestion for
// the store's one connection.
type coverageCache struct {
	// now times the readings; nil is the wall clock.
	now func() time.Time
	// settled hears of each reading as it settles, without waiting for anyone to listen; nil tells nobody.
	settled chan struct{}

	mu       sync.Mutex
	metrics  []prometheus.Metric
	taken    time.Time
	took     time.Duration
	reading  bool
	failures int
}

func (c *coverageCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// currentCoverage is what a scrape serves, never waiting for the store: a reading past its period, or
// the first, is taken in the background while the last is served, and before the first nothing is.
func (s *Server) currentCoverage() []prometheus.Metric {
	c := &s.coverage
	c.mu.Lock()
	if !c.reading && (c.metrics == nil || c.clock().Sub(c.taken) >= coverageEvery) {
		c.reading = true
		go s.readCoverage()
	}
	defer c.mu.Unlock()
	out := slices.Clip(c.metrics)
	if !c.taken.IsZero() {
		out = append(out,
			prometheus.MustNewConstMetric(readingTakenDesc, prometheus.GaugeValue, float64(c.taken.UnixMilli())/1000),
			prometheus.MustNewConstMetric(readingSecondsDesc, prometheus.GaugeValue, c.took.Seconds()))
	}
	return append(out, prometheus.MustNewConstMetric(readingFailuresDesc, prometheus.CounterValue, float64(c.failures)))
}

// readCoverage takes a reading and keeps it; one that failed keeps the last.
func (s *Server) readCoverage() {
	c := &s.coverage
	at := c.clock()
	started := time.Now()
	metrics, err := s.coverageMetrics()
	took := time.Since(started)
	c.mu.Lock()
	c.reading = false
	if err != nil {
		c.failures++
	} else {
		c.metrics, c.taken, c.took = metrics, at, took
	}
	c.mu.Unlock()
	select {
	case c.settled <- struct{}{}:
	default:
	}
}

// coverageCollector hands a scrape what coverage last read. It describes nothing, because which
// accounts it reports are read from the store.
type coverageCollector struct{ s *Server }

func (coverageCollector) Describe(chan<- *prometheus.Desc) {}

func (c coverageCollector) Collect(ch chan<- prometheus.Metric) {
	for _, m := range c.s.currentCoverage() {
		ch <- m
	}
}

// served is what this server adds to the process's own instruments, built once.
type served struct {
	once     sync.Once
	registry *prometheus.Registry
	handler  http.Handler
	requests *prometheus.HistogramVec
}

// metricsHandler serves the process's instruments and this server's coverage, in one scrape.
func (s *Server) metricsHandler() http.Handler {
	s.instruments()
	return s.served.handler
}

func (s *Server) instruments() *served {
	s.served.once.Do(func() {
		s.served.registry = prometheus.NewRegistry()
		s.served.requests = prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "abom_http_request_seconds",
			Help:    "Time to answer a request, by class of route and class of status; which route is diagnostics' to say.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"class", "code"})
		s.served.registry.MustRegister(coverageCollector{s}, s.served.requests)
		s.served.handler = telemetry.Handler(s.served.registry)
	})
	return &s.served
}

// timeRequest counts one answered request by its class of route and of status.
func (s *Server) timeRequest(class string, status int, took time.Duration) {
	s.instruments().requests.WithLabelValues(class, statusClass(status)).Observe(took.Seconds())
}

// statusClass is a status's hundred.
func statusClass(status int) string {
	if status < 100 || status > 599 {
		return "other"
	}
	return strconv.Itoa(status/100) + "xx"
}

func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) {
	s.metricsHandler().ServeHTTP(w, r)
}

// gauges collects the series of one reading.
type gauges []prometheus.Metric

func (g *gauges) add(d *prometheus.Desc, v float64, labels ...string) {
	*g = append(*g, prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...))
}

// coverageMetrics reads what an alert needs about coverage: the queue by tier and state, unavailable
// rows by cause with the oldest one's settling time, and which declared accounts discovery could not
// read.
//
// A time nobody recorded is no series at all, never a zero, which an alert on age would read as
// fifty years.
func (s *Server) coverageMetrics() ([]prometheus.Metric, error) {
	var out gauges
	for _, read := range []func(*gauges) error{s.frontierGauges, s.spellGauges, s.unavailableGauges, s.accountGauges} {
		if err := read(&out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Server) frontierGauges(g *gauges) error {
	tallies, err := s.Store.FrontierTallies(s.queue().StuckAfterAttempts())
	for _, t := range tallies {
		g.add(frontierRowsDesc, float64(t.Rows), t.Tier, t.State)
	}
	return err
}

func (s *Server) spellGauges(g *gauges) error {
	spells, err := s.Store.SpellTallies(s.queue().StuckAfterAttempts())
	if err != nil {
		return err
	}
	type grid struct{ tier, via, state string }
	waiting, oldestSpell := map[grid]int{}, map[[2]string]time.Time{}
	for _, t := range spells {
		waiting[grid{t.Tier, t.Via, t.State}] += t.Rows
		at := oldestSpell[[2]string{t.Tier, t.Via}]
		if !t.Oldest.IsZero() && (at.IsZero() || t.Oldest.Before(at)) {
			oldestSpell[[2]string{t.Tier, t.Via}] = t.Oldest
		}
	}
	for _, tier := range spellTiers {
		for _, via := range spellCauses {
			for _, state := range spellStates {
				g.add(changesPendingDesc, float64(waiting[grid{tier, via, state}]), tier, via, state)
			}
			if at := oldestSpell[[2]string{tier, via}]; !at.IsZero() {
				g.add(changesOldestDesc, float64(at.UnixMilli())/1000, tier, via)
			}
		}
	}
	return nil
}

func (s *Server) unavailableGauges(g *gauges) error {
	unavailable, err := s.Store.UnavailableRows()
	if err != nil {
		return err
	}
	type key struct{ tier, cause string }
	rows, oldest := map[key]int{}, map[key]time.Time{}
	for _, u := range unavailable {
		k := key{u.Tier, expand.Cause(u.Reason)}
		if k.cause == "" {
			k.cause = causeOther
		}
		rows[k]++
		if at, err := time.Parse(time.RFC3339Nano, u.SettledAt); err == nil && (oldest[k].IsZero() || at.Before(oldest[k])) {
			oldest[k] = at
		}
	}
	for _, tier := range spellTiers {
		for _, cause := range []string{expand.CauseAccess, expand.CauseAbsent, causeOther} {
			g.add(unavailableRowsDesc, float64(rows[key{tier, cause}]), tier, cause)
			if at := oldest[key{tier, cause}]; !at.IsZero() {
				g.add(unavailableOldestDesc, float64(at.Unix()), tier, cause)
			}
		}
	}
	return nil
}

// accountGauges covers every declared account, not only those a decision verifies: an undecided one
// is still one nothing reads, which is what this reports.
func (s *Server) accountGauges(g *gauges) error {
	declared, err := s.Store.OwnedScope()
	if err != nil {
		return err
	}
	slices.SortFunc(declared, func(a, b store.DeclaredAccount) int { return strings.Compare(a.Owner, b.Owner) })
	for _, a := range declared {
		if !a.Enabled {
			continue
		}
		marks, _, err := s.Store.EnumerationState(a.Owner)
		if err != nil {
			return err
		}
		read := marks.ListedAt
		if marks.SweptAt.After(read) {
			read = marks.SweptAt
		}
		unread := 0.0
		if read.IsZero() || len(marks.Failures) > 0 {
			unread = 1
		}
		g.add(accountUnreadDesc, unread, a.Owner)
		if !read.IsZero() {
			g.add(accountReadDesc, float64(read.Unix()), a.Owner)
		}
	}
	return nil
}
