// Package simgithub serves a synthetic world as GitHub Enterprise Server serves its organizations:
// the REST and GraphQL reads ABOM makes, an App's installations and tokens, and git's smart HTTP
// service. It answers what ABOM asks and refuses anything else by name, so a read ABOM adds fails a
// test rather than receiving a plausible empty answer.
package simgithub

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// Limits are GitHub's rate limits as the simulator applies them; Off answers every request.
type Limits struct {
	// Core and GraphQL are an installation's hourly budget of REST requests and GraphQL points.
	Core, GraphQL int
	// Anonymous is an unauthenticated address's hourly REST budget.
	Anonymous int
	// Concurrent is how many requests one installation may have in flight before GitHub's secondary
	// limit refuses the next.
	Concurrent int
	Off        bool
}

// EnterpriseLimits are an installation's limits on an enterprise's organization.
var EnterpriseLimits = Limits{Core: 15_000, GraphQL: 10_000, Anonymous: 60, Concurrent: 100}

// Server is a simulated GitHub serving one world.
type Server struct {
	World *synthetic.World
	// Started is when simulated time began, held at StartAt until a rate is set.
	Started time.Time
	// Cache is where repositories are materialized for cloning.
	Cache string
	// Key is the App's; deliveries are signed with WebhookSecret.
	Key           *rsa.PrivateKey
	WebhookSecret []byte
	Limits        Limits
	// Latency is added before every answer, as a far GitHub would.
	Latency time.Duration
	Log     io.Writer
	// Wall is the real clock; nil is time.Now.
	Wall func() time.Time
	// StartAt is the simulated time the clock starts at; zero is the world's anchor.
	StartAt time.Time
	// Relay names the channel deliveries are published on, at /relay/{channel} as smee.io publishes
	// one; empty publishes none.
	Relay string
	// Deliveries is how GitHub fails to deliver them.
	Deliveries Deliveries

	clockMu  sync.Mutex
	segments []ClockSegment
	relay    relay
	// after runs f once d has passed; nil is time.AfterFunc.
	after func(d time.Duration, f func())
	// landed are the commits delivered during the run by repository, commits how many of each kind,
	// and fresh what the last reading of ABOM's analysis found of them; guarded by mu.
	landed  map[string][]landing
	commits map[string]int64
	fresh   freshness

	tokens  tokens
	mu      sync.Mutex
	budgets map[string]*budget
	flight  map[int64]int
	counts  map[string]*count
	refused map[string]bool
	cache   repoCache
	listing listingCache
}

type count struct {
	requests, bytes, limited, failed int64
	seconds                          float64
}

type budget struct {
	used  int
	reset time.Time
}

// Handler is everything the simulator answers.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern, route string, h func(http.ResponseWriter, *http.Request, caller)) {
		mux.Handle(pattern, s.measured(route, s.authed(route, h)))
	}
	api("GET /api/v3/app", "app", s.app)
	api("GET /api/v3/app/installations", "app-installations", s.installations)
	api("POST /api/v3/app/installations/{id}/access_tokens", "access-tokens", s.accessToken)
	api("DELETE /api/v3/installation/token", "revoke-token", s.revokeToken)
	api("GET /api/v3/installation/repositories", "installation-repositories", s.installationRepositories)
	api("GET /api/v3/orgs/{owner}/repos", "list-repos", s.listRepos)
	api("GET /api/v3/users/{owner}/repos", "list-repos", s.listRepos)
	api("GET /api/v3/orgs/{owner}/properties/schema", "properties", s.empty)
	api("GET /api/v3/orgs/{owner}/properties/values", "properties", s.empty)
	api("GET /api/v3/repos/{owner}/{repo}", "repository", s.repository)
	api("GET /api/v3/repos/{owner}/{repo}/properties/values", "properties", s.repoEmpty)
	api("GET /api/v3/repos/{owner}/{repo}/commits/{ref...}", "commit", s.commit)
	api("GET /api/v3/repos/{owner}/{repo}/git/trees/{sha}", "tree", s.tree)
	api("GET /api/v3/repos/{owner}/{repo}/compare/{spec...}", "compare", s.compare)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/default-setup", "code-scanning", s.defaultSetup)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/alerts", "code-scanning", s.alerts)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/analyses", "code-scanning", s.analyses)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/analyses/{id}", "code-scanning", s.analysis)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/codeql/databases", "code-scanning", s.databases)
	api("GET /api/v3/repos/{owner}/{repo}/code-scanning/{rest...}", "code-scanning", s.unanswered)
	api("GET /api/v3/orgs/{owner}/code-security/configurations", "configurations", s.configurations)
	api("GET /api/v3/orgs/{owner}/code-security/configurations/{id}/repositories", "configurations",
		s.configurationRepositories)
	api("GET /api/v3/repos/{owner}/{repo}/code-security-configuration", "configurations", s.repositoryConfiguration)
	api("GET /api/v3/repos/{owner}/{repo}/actions/permissions", "actions-permissions", s.actionsPermissions)
	api("GET /api/v3/repos/{owner}/{repo}/branches", "branches", s.branches)
	api("GET /api/v3/advisories", "advisories", s.advisories)
	api("POST /api/graphql", "graphql", s.graphql)
	mux.Handle("GET /{owner}/{repo}/info/refs", s.measured("git", s.authed("git", s.git)))
	mux.Handle("POST /{owner}/{repo}/git-upload-pack", s.measured("git", s.authed("git", s.git)))
	// The coordinator reads which world it is reading from the API it reads.
	mux.HandleFunc("GET /_sim/identity", s.identity)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.refuse(r)
		answer(w, http.StatusNotFound, "Not Found: the ABOM simulator does not answer "+r.Method+" "+r.URL.Path)
	})
	return mux
}

// refuse records a request nothing answers, once per method and path shape, so a read ABOM added
// is named in the log rather than read as an empty answer.
func (s *Server) refuse(r *http.Request) {
	shape := r.Method + " " + shapeOf(r.URL.Path)
	s.mu.Lock()
	first := !s.refused[shape]
	if s.refused == nil {
		s.refused = map[string]bool{}
	}
	s.refused[shape] = true
	s.mu.Unlock()
	if first && s.Log != nil {
		fmt.Fprintf(s.Log, "%s simgithub: refused %s, which the simulator does not answer\n",
			s.wall().UTC().Format(time.RFC3339), shape)
	}
}

// shapeOf is a path with what varies between requests replaced, so one kind of request is one line:
// an account, the repository after it, a commit and a number.
func shapeOf(p string) string {
	parts := strings.Split(p, "/")
	shape := slices.Clone(parts)
	for i, part := range parts {
		_, err := strconv.ParseUint(part, 10, 64)
		repository := i > 1 && strings.HasPrefix(parts[i-1], synthetic.Owner) && (i == 2 || parts[i-2] == "repos")
		if strings.HasPrefix(part, synthetic.Owner) || repository || len(part) == 40 || err == nil {
			shape[i] = "*"
		}
	}
	return strings.Join(shape, "/")
}

// Refused are the shapes of requests nothing answered.
func (s *Server) Refused() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.refused))
}

// caller is who a request is from: nobody, the App itself, or an installation through a token.
type caller struct {
	app   bool
	grant *grant
	token string
	addr  string
}

func (c caller) installation() int64 {
	if c.grant == nil {
		return 0
	}
	return c.grant.installation
}

// authed reads who a request is from and charges its route's budget before answering.
func (s *Server) authed(route string, h func(http.ResponseWriter, *http.Request, caller)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Latency > 0 {
			time.Sleep(s.Latency)
		}
		c, ok := s.identify(r)
		if !ok {
			if route == "git" {
				w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			}
			answer(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		if route == "git" || route == "app" || route == "app-installations" || route == "access-tokens" {
			h(w, r, c)
			return
		}
		resource := "core"
		if route == "graphql" {
			resource = "graphql"
		}
		if !s.charge(w, c, resource) {
			return
		}
		if release, ok := s.enter(w, c); ok {
			defer release()
			h(w, r, c)
		}
	})
}

func (s *Server) identify(r *http.Request) (caller, bool) {
	c := caller{addr: r.RemoteAddr}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		c.addr = host
	}
	auth := r.Header.Get("Authorization")
	var token string
	switch {
	case auth == "":
		return c, true
	case strings.HasPrefix(auth, "Basic "):
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
		if err != nil {
			return c, false
		}
		_, token, _ = strings.Cut(string(raw), ":")
	case strings.HasPrefix(auth, "Bearer "), strings.HasPrefix(auth, "token "):
		_, token, _ = strings.Cut(auth, " ")
	default:
		return c, false
	}
	if strings.Count(token, ".") == 2 {
		if s.Key == nil || verifyJWT(&s.Key.PublicKey, token, s.wall()) != nil {
			return c, false
		}
		c.app = true
		return c, true
	}
	g, ok := s.tokens.lookup(token, s.wall())
	if !ok {
		return c, false
	}
	c.grant, c.token = &g, token
	return c, true
}

// charge spends one unit of the caller's hourly budget, refusing as GitHub does once none is left.
func (s *Server) charge(w http.ResponseWriter, c caller, resource string) bool {
	limit := s.Limits.Core
	key := resource + ":" + strconv.FormatInt(c.installation(), 10)
	switch {
	case c.grant == nil:
		limit, key = s.Limits.Anonymous, "anonymous:"+c.addr
	case resource == "graphql":
		limit = s.Limits.GraphQL
	}
	if s.Limits.Off || limit <= 0 {
		limit = 1 << 30
	}
	now := s.wall()
	s.mu.Lock()
	if s.budgets == nil {
		s.budgets = map[string]*budget{}
	}
	b := s.budgets[key]
	if b == nil || now.After(b.reset) {
		b = &budget{reset: now.Add(time.Hour).Truncate(time.Second)}
		s.budgets[key] = b
	}
	b.used++
	used := b.used
	s.mu.Unlock()
	h := w.Header()
	h.Set("X-RateLimit-Limit", strconv.Itoa(limit))
	h.Set("X-RateLimit-Remaining", strconv.Itoa(max(0, limit-used)))
	h.Set("X-RateLimit-Used", strconv.Itoa(min(used, limit)))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(b.reset.Unix(), 10))
	h.Set("X-RateLimit-Resource", resource)
	if used > limit {
		s.limited(w, "API rate limit exceeded for installation. Check the X-RateLimit headers for when it resets.")
		return false
	}
	return true
}

// enter counts a request in flight for its installation, refusing past GitHub's secondary limit.
func (s *Server) enter(w http.ResponseWriter, c caller) (func(), bool) {
	if s.Limits.Off || s.Limits.Concurrent <= 0 || c.grant == nil {
		return func() {}, true
	}
	id := c.grant.installation
	s.mu.Lock()
	if s.flight == nil {
		s.flight = map[int64]int{}
	}
	if s.flight[id] >= s.Limits.Concurrent {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		s.limited(w, "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.")
		return nil, false
	}
	s.flight[id]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.flight[id]--
		s.mu.Unlock()
	}, true
}

func (s *Server) limited(w http.ResponseWriter, message string) {
	w.Header().Set("X-Abom-Sim-Limited", "1")
	answer(w, http.StatusForbidden, message)
}

// measured counts a route's requests, bytes, refusals and time.
func (s *Server) measured(route string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cw := &countingWriter{ResponseWriter: w, body: w, status: http.StatusOK}
		h.ServeHTTP(cw, r)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.counts == nil {
			s.counts = map[string]*count{}
		}
		c := s.counts[route]
		if c == nil {
			c = &count{}
			s.counts[route] = c
		}
		c.requests++
		c.bytes += cw.bytes
		c.seconds += time.Since(start).Seconds()
		if cw.Header().Get("X-Abom-Sim-Limited") != "" {
			c.limited++
		} else if cw.status >= 500 {
			c.failed++
		}
	})
}

type countingWriter struct {
	http.ResponseWriter
	// body is the same writer, as the plain io.Writer counting needs.
	body   io.Writer
	status int
	bytes  int64
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.body.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Identity names the world served, how its clock has run, and how deliveries fail, outside every
// path a GitHub answers.
type Identity struct {
	World        string         `json:"world"`
	Seed         uint64         `json:"seed"`
	Repositories int            `json:"repositories"`
	Profile      string         `json:"profile"`
	Calibration  string         `json:"calibration"`
	Pool         string         `json:"pool"`
	Orgs         []string       `json:"orgs"`
	Anchor       time.Time      `json:"anchor"`
	Now          time.Time      `json:"now"`
	Clock        []ClockSegment `json:"clock"`
	Deliveries   struct {
		Lost        float64 `json:"lost"`
		DelayedUpTo string  `json:"delayedUpTo"`
	} `json:"deliveries"`
}

func (s *Server) identity(w http.ResponseWriter, _ *http.Request) {
	id := Identity{World: s.World.ID, Seed: s.World.Seed, Repositories: s.World.Size, Profile: s.World.Profile.Name,
		Calibration: s.World.Profile.Calibration, Pool: s.World.Pool.Digest, Orgs: s.World.Orgs(),
		Anchor: s.World.Profile.Anchor, Now: s.Now(), Clock: s.schedule()}
	id.Deliveries.Lost, id.Deliveries.DelayedUpTo = s.Deliveries.Lost, s.Deliveries.DelayedUpTo.String()
	writeJSON(w, http.StatusOK, id)
}

// ControlHandler serves what runs the simulation: its clock, the freshness readings a run is judged
// by, the simulator's own metrics, and the relay a coordinator reads deliveries from in smee.io's place.
// It is served apart from the GitHub surface, which every pool's egress listener reaches.
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_sim/identity", s.identity)
	mux.HandleFunc("GET /_sim/metrics", s.metrics)
	mux.HandleFunc("POST /_sim/clock", s.clock)
	mux.HandleFunc("POST /_sim/freshness", s.readFreshness)
	mux.HandleFunc("GET /relay/{channel}", s.relayStream)
	return mux
}

// metrics are the simulator's own counts, in Prometheus' text format.
func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	routes := slices.Sorted(maps.Keys(s.counts))
	var b strings.Builder
	for _, f := range []struct {
		name string
		of   func(*count) string
	}{
		{"abom_sim_requests", func(c *count) string { return strconv.FormatInt(c.requests, 10) }},
		{"abom_sim_bytes", func(c *count) string { return strconv.FormatInt(c.bytes, 10) }},
		{"abom_sim_limited", func(c *count) string { return strconv.FormatInt(c.limited, 10) }},
		{"abom_sim_failed", func(c *count) string { return strconv.FormatInt(c.failed, 10) }},
		{"abom_sim_seconds", func(c *count) string { return strconv.FormatFloat(c.seconds, 'f', 3, 64) }},
	} {
		fmt.Fprintf(&b, "# TYPE %s counter\n", f.name)
		for _, r := range routes {
			fmt.Fprintf(&b, "%s{route=%q} %s\n", f.name, r, f.of(s.counts[r]))
		}
	}
	fmt.Fprintf(&b, "# TYPE abom_sim_refused_shapes gauge\nabom_sim_refused_shapes %d\n", len(s.refused))
	fmt.Fprintf(&b, "# TYPE abom_sim_materialized gauge\nabom_sim_materialized %d\n", s.cache.size())
	s.changeMetrics(&b)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = io.WriteString(w, b.String())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func answer(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message,
		"documentation_url": "https://docs.github.com/rest"})
}
