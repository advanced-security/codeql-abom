package serve

import (
	"net/http"
	"net/http/pprof"
	"net/url"
	"slices"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/authz"
)

// admission is what a route asks of a request before its handler runs.
type admission uint8

const (
	// session is host-checked and, with sign-in on, needs a session; a write is a decided control.
	session admission = iota
	// previewing is a session's POST that carries a body and writes nothing, so nothing decides it.
	previewing
	// signIn is the sign-in exchange, which no session can exist before.
	signIn
	// probe addresses the pod, so no host list can name it; it reads nothing.
	probe
	// webhook authenticates the raw body by its own signature, from wherever GitHub sends it.
	webhook
)

// source is where a GET is answered from: the read pool when there is one, unless it says writer.
type source uint8

const (
	pool source = iota
	// writer answers from what this process holds beside the store, which a pool's copy has not got.
	writer
)

// demo is what a Demo instance does with a route beyond serving reads and refusing controls.
type demo uint8

const (
	// practice is a control Demo offers, over its own synthetic data.
	practice demo = iota + 1
	// withheld is a read that exists to carry data out of the instance.
	withheld
)

// route is one entry of the routing table, which everything that classifies a request reads.
type route struct {
	pattern string
	h       http.HandlerFunc
	// params are the query parameters the route applies, every other one refused by name; nil checks none.
	params []string
	// op is the operation a control is decided as.
	op string
	// attributed is a control that records who did it, which waits until somebody is known to have.
	attributed bool
	access     admission
	reads      source
	demo       demo
}

// none is the parameter list of a route that applies no parameter at all.
var none = []string{}

// mutation reports whether a route's pattern admits a method that may change something.
func (rt route) mutation() bool {
	method, _, ok := strings.Cut(rt.pattern, " ")
	return !ok || method != http.MethodGet && method != http.MethodHead
}

// table is every route the server answers, with what each asks of a request.
func (s *Server) table() []route {
	routes := []route{
		{pattern: "GET /api/summary", h: s.summary},
		{pattern: "GET /api/instance", h: s.instance},
		{pattern: "GET /api/remediation", h: s.remediation, params: []string{"top", "offset", "sort", "desc", "view",
			"properties", "notProperties", "advisorySeverity", "reached"}},
		{pattern: "GET /api/advisories", h: s.advisories, params: []string{"top", "properties", "notProperties"}},
		{pattern: "GET /api/exposure", h: s.exposure, params: []string{"by", "top", "properties", "notProperties"}},
		// The focus walk refuses the property terms: /api/graph/full with a focus drawn over it answers that.
		{pattern: "GET /api/graph", h: s.graph, params: []string{"focus", "hops", "max", "direction", "granularity",
			"expand", "mode"}},
		{pattern: "GET /api/graph/full", h: s.fullGraph},
		{pattern: "GET /api/graph/export", h: s.graphExport, demo: withheld},
		{pattern: "GET /api/graph/layout", h: s.graphLayout},
		{pattern: "GET /api/graph/version", h: s.graphVersion},
		{pattern: "GET /api/graph/delta", h: s.graphDelta},
		{pattern: "GET /api/bom", h: s.bom},
		{pattern: "GET /api/discovery/status", h: s.discoveryStatus},
		{pattern: "POST /api/discovery/start", h: s.discoveryStart, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/pause", h: s.discoveryPause, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/resume-on-start", h: s.discoveryResumeOnStart, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/requeue/{tier}", h: s.discoveryRequeue, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/requeue-stale", h: s.discoveryRequeueStale, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/requeue-repository", h: s.discoveryRequeueRepository, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/resync", h: s.discoveryResync, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/discovery/retry-unavailable", h: s.discoveryRetryUnavailable, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/locks/verify", h: s.verifyLock, op: authz.OpLockVerify},
		{pattern: "GET /api/locks/verifications", h: s.lockVerifications},
		{pattern: "GET /api/discovery/suites", h: s.tierSuites},
		{pattern: "PUT /api/discovery/suites/{tier}", h: s.setTierSuites, op: authz.OpConfigure, demo: practice},
		{pattern: "GET /api/discovery/objective", h: s.objective},
		{pattern: "GET /api/checks", h: s.checks, params: []string{"offset", "top"}},
		{pattern: "GET /api/code-scanning/readings", h: s.codeScanningReadings, params: []string{"class", "summary"}},
		{pattern: "GET /api/code-scanning/writes", h: s.codeScanningWrites},
		{pattern: "GET /api/code-scanning/previews", h: s.previews},
		{pattern: "POST /api/code-scanning/previews", h: s.createPreview, op: authz.OpEnableScanning},
		{pattern: "GET /api/code-scanning/previews/{id}", h: s.preview},
		{pattern: "GET /api/code-scanning/previews/{id}/rows", h: s.previewRows, params: []string{"top", "offset"}},
		{pattern: "POST /api/code-scanning/previews/{id}/approve", h: s.approvePreview, op: authz.OpEnableScanning},
		{pattern: "GET /api/code-scanning/batches", h: s.batches},
		{pattern: "POST /api/code-scanning/batches", h: s.startBatch, op: authz.OpEnableScanning},
		{pattern: "GET /api/code-scanning/batches/{id}", h: s.batch},
		{pattern: "POST /api/code-scanning/batches/{id}/{action}", h: s.actOnBatch, op: authz.OpEnableScanning},
		{pattern: "GET /api/code-scanning/ledger", h: s.ledger, params: []string{"repository", "batch", "top"}},
		{pattern: "GET /api/pools", h: s.poolsReport, params: none},
		{pattern: "PUT /api/pools", h: s.setPoolRate, op: authz.OpConfigure},
		{pattern: "GET /api/nodes", h: s.nodes, params: []string{"q", "top", "properties", "notProperties"}},
		{pattern: "GET /api/node/{key...}", h: s.node},
		{pattern: "GET /api/pinning", h: s.pinning, params: []string{"scope", "parent", "q", "style", "flagged", "top",
			"properties", "notProperties"}},
		{pattern: "GET /api/pinning/totals", h: s.pinningTotals, params: []string{"q", "style", "flagged",
			"properties", "notProperties"}},
		{pattern: "GET /api/accounts", h: s.accounts},
		{pattern: "POST /api/accounts/refresh", h: s.refreshAccounts, op: authz.OpVerifyIdentity},
		{pattern: "POST /api/accounts/{owner}/repositories", h: s.accountRepositories, op: authz.OpDiscoveryControl},
		{pattern: "POST /api/accounts/{owner}/properties", h: s.accountProperties, op: authz.OpDiscoveryControl},
		{pattern: "GET /api/owner-candidates", h: s.ownerCandidates},
		{pattern: "GET /api/owned-scope", h: s.ownedScope},
		{pattern: "PUT /api/owned-scope", h: s.setOwnedScope, op: authz.OpDeclareScope},
		{pattern: "GET /api/owned-scope/decision", h: s.ownedScopeDecision, params: none},
		{pattern: "POST /api/owned-scope/preview", h: s.previewOwnedScope, access: previewing},
		{pattern: "POST /api/owned-scope/enumerate", h: s.enumerate, op: authz.OpDiscoveryControl},
		{pattern: "GET /api/properties", h: s.properties, params: []string{"property"}},
		{pattern: "GET /api/policies", h: s.policies},
		{pattern: "PUT /api/policies", h: s.savePolicy, op: authz.OpPolicy},
		{pattern: "POST /api/policies/{name}/simulate", h: s.simulatePolicy, op: authz.OpPolicy},
		{pattern: "POST /api/policies/{name}/adopt", h: s.adoptPolicy, op: authz.OpPolicy},
		{pattern: "POST /api/policies/{name}/waivers", h: s.grantWaiver, op: authz.OpPolicy},
		{pattern: "GET /api/policy-waivers", h: s.policyWaivers},
		{pattern: "GET /api/match", h: s.match},
		{pattern: "GET /api/databases", h: s.databases},
		// What declarations were read is held by this process, which a pool's copy never learns.
		{pattern: "GET /api/queries", h: s.queries, reads: writer},
		{pattern: "POST /api/queries/stage", h: s.advanceQuery, op: authz.OpQueryLifecycle, attributed: true, demo: practice},
		{pattern: "POST /api/queries/test", h: s.testQuery, op: authz.OpQueryTest, demo: practice},
		{pattern: "POST /api/queries/ast", h: s.printQueryAST, op: authz.OpQueryTest, attributed: true, demo: practice},
		{pattern: "GET /api/queries/asts", h: s.queryASTs, params: []string{"query"}},
		{pattern: "GET /api/queries/step", h: s.queryStep, params: []string{"query", "step"}},
		{pattern: "GET /api/queries/components", h: s.queryComponentsList, params: []string{"query"}},
		{pattern: "GET /api/queries/exports", h: s.queryExports, params: []string{"query"}},
		{pattern: "GET /api/queries/component", h: s.queryComponent, params: []string{"query", "path"}},
		{pattern: "GET /api/queries/bundle", h: s.queryBundle, params: []string{"query"}, demo: withheld},
		{pattern: "POST /api/queries/export", h: s.exportQuery, params: []string{"query", "bundle"}, op: authz.OpExportQuery},
		{pattern: "GET /api/audit/authz", h: s.authzLog, params: []string{"after", "limit"}},
		{pattern: "GET /api/query-requests", h: s.queryRequests},
		{pattern: "POST /api/query-requests", h: s.saveQueryRequest, op: authz.OpQueryRequest, attributed: true, demo: practice},
		{pattern: "PUT /api/query-requests/{id}", h: s.editQueryRequest, op: authz.OpQueryRequest, demo: practice},
		{pattern: "DELETE /api/query-requests/{id}", h: s.deleteQueryRequest, op: authz.OpQueryRequest, demo: practice},
		{pattern: "POST /api/query-requests/example", h: s.readRequestExample, op: authz.OpQueryRequest, demo: practice},
		{pattern: "GET /api/authoring/readiness", h: s.authoringReadiness, params: []string{"fresh"}},
		{pattern: "PUT /api/authoring/tools/{tool}", h: s.setTool, op: authz.OpConfigure},
		{pattern: "GET /api/query-requests/{id}/sessions", h: s.requestSessions},
		{pattern: "POST /api/query-requests/{id}/sessions", h: s.startSession, op: authz.OpAuthoring, attributed: true, demo: practice},
		{pattern: "POST /api/query-requests/{id}/sessions/stop", h: s.stopSession, op: authz.OpAuthoring, demo: practice},
		{pattern: "GET /api/query-requests/{id}/asts", h: s.requestASTs},
		{pattern: "GET /api/authoring-events", h: s.auditEvents, params: auditTerms},
		{pattern: "GET /api/authoring-events/export", h: s.auditExport, params: auditTerms, demo: withheld},
		{pattern: "GET /api/authoring-sessions", h: s.auditSessions, params: []string{"request", "run"}},
		{pattern: "GET /api/authoring-sessions/{id}", h: s.auditSession, params: none},
		{pattern: "GET /api/authoring-sessions/{id}/events", h: s.auditEvents, params: auditTerms},
		{pattern: "GET /api/authoring-sessions/{id}/reproduction", h: s.auditReproduction,
			params: append(slices.Clone(auditTerms), "download")},
		{pattern: "GET /api/authoring-sessions/{id}/asts/{digest}", h: s.authoringASTByDigest, params: none},
		{pattern: "GET /api/authoring-asts/{id}", h: s.authoringAST},
		{pattern: "GET /api/runs", h: s.runs},
		{pattern: "POST /api/runs", h: s.startRun, op: authz.OpRequestedRun, attributed: true, demo: practice},
		{pattern: "GET /api/runs/suggestion", h: s.runSuggestion, params: []string{"query"}},
		{pattern: "GET /api/runs/{id}", h: s.run},
		{pattern: "GET /api/runs/{id}/results", h: s.runResults, params: []string{"repository", "query"}},
		{pattern: "POST /api/runs/{id}/start", h: s.executeRun, op: authz.OpRequestedRun, demo: practice},
		{pattern: "POST /api/runs/{id}/cancel", h: s.cancelRun, op: authz.OpRequestedRun, demo: practice},
		{pattern: "POST /api/runs/{id}/convert", h: s.convertHeld, op: authz.OpRequestedRun, attributed: true, demo: practice},
		{pattern: "GET /api/runs/{id}/comparisons", h: s.comparisons},
		{pattern: "POST /api/runs/{id}/comparisons", h: s.startComparison, op: authz.OpRequestedRun, attributed: true},
		{pattern: "GET /api/runs/{id}/drafts", h: s.runDrafts},
		{pattern: "POST /api/runs/{id}/drafts", h: s.startDraft, op: authz.OpAuthoring, attributed: true, demo: practice},
		{pattern: "POST /api/runs/{id}/drafts/stop", h: s.stopDraft, op: authz.OpAuthoring, demo: practice},
		{pattern: "GET /api/comparisons/{id}", h: s.comparison},
		{pattern: "GET /api/comparisons/{id}/results", h: s.comparisonResults, params: []string{"repository"}},
		{pattern: "GET /api/findings", h: s.findings, params: findingReviewParameters},
		{pattern: "GET /api/findings/{id}", h: s.findingTrace},
		{pattern: "GET /api/findings/{id}/review", h: s.findingReview,
			params: append(slices.Clone(findingReviewParameters), "evaluation")},
		{pattern: "GET /api/views", h: s.views},
		{pattern: "PUT /api/views/{name}", h: s.saveView, op: authz.OpSavedView, demo: practice},
		{pattern: "DELETE /api/views/{name}", h: s.deleteView, op: authz.OpSavedView, demo: practice},
		{pattern: "GET /api/filters", h: s.filters},
		{pattern: "GET /api/filters/counts", h: s.filterCounts},
		{pattern: "GET /api/filters/{term}/values", h: s.filterValues},
		// A preview is remembered by this process, so the removal applied is the one somebody read.
		{pattern: "GET /api/prune", h: s.prune, reads: writer},
		{pattern: "POST /api/prune/apply", h: s.pruneApply, op: authz.OpPrune},
		{pattern: "POST /api/prune/compact", h: s.pruneCompact, op: authz.OpPrune},
		{pattern: "GET /api/frontier", h: s.frontier, params: []string{"status", "top"}},
		{pattern: "GET /api/actions", h: s.actions, params: []string{"q", "top", "offset", "sort", "desc", "view",
			"kinds", "origins", "minReach", "scope", "flags", "ref", "at",
			"rules", "notRules", "tags", "notTags", "provider", "severity", "securitySeverity", "source",
			"repositories", "mode", "properties", "notProperties"}},
		{pattern: "GET /api/workflows", h: s.workflows, params: []string{"q", "top", "offset", "sort", "desc", "view",
			"scope", "flags", "properties", "notProperties"}},
		{pattern: "GET /api/jobs", h: s.jobs, params: []string{"q", "top", "offset", "sort", "desc", "view",
			"scope", "flags", "properties", "notProperties"}},
		{pattern: "GET /api/relationships", h: s.relationships, params: []string{"q", "top", "offset", "sort", "desc",
			"view", "scope", "boundary", "edgeKinds", "ref", "rules", "notRules", "mode", "properties", "notProperties"}},
		{pattern: "GET /api/repositories", h: s.repositories, params: []string{"q", "top", "offset", "sort", "desc",
			"view", "scope", "flags", "properties", "notProperties", "codeScanning"}},
		{pattern: "GET /api/repositories/{owner}/{name}", h: s.repository},
		{pattern: "POST /api/repositories/{owner}/{name}/snapshot/preview", h: s.snapshotPreview, access: previewing},
		{pattern: "POST /api/repositories/{owner}/{name}/snapshot/submit", h: s.snapshotSubmit, op: authz.OpSubmitSnapshot},
		{pattern: "GET /api/submissions", h: s.submissions},
		{pattern: "POST /api/submissions/renew", h: s.renew, op: authz.OpSubmitSnapshot},
		{pattern: "POST /api/events/github", h: s.receiveGitHubEvent, access: webhook},
		{pattern: "GET /api/events/github", h: s.gitHubEventStatus},
		{pattern: "GET /api/me", h: s.me, params: none},
		// Prometheus scrapes this path by convention, outside /api/, in its own text format.
		{pattern: "GET /metrics", h: s.serveMetrics, params: none, reads: writer},
		{pattern: "GET /healthz", h: healthy, access: probe},
	}
	if s.Access != nil {
		routes = append(routes,
			route{pattern: "GET /auth/{$}", h: s.Access.Page, access: signIn},
			route{pattern: "GET /auth/login", h: s.Access.Login, access: signIn},
			route{pattern: "GET /auth/callback", h: s.Access.Callback, access: signIn},
			route{pattern: "POST /auth/logout", h: s.Access.Logout, access: signIn},
			route{pattern: "POST /auth/activity", h: s.Access.Activity, access: signIn})
	}
	return routes
}

// routing is the tree a request is matched in, and the table entry behind each pattern.
type routing struct {
	mux    *http.ServeMux
	routes map[string]route
}

// match finds the route a request is for; false for the interface, a diagnostic or nothing at all.
func (t routing) match(r *http.Request) (route, string, bool) {
	_, pattern := t.mux.Handler(r)
	rt, ok := t.routes[pattern]
	return rt, pattern, ok
}

// routing builds the tree from the table; a pooled GET is answered by a copy of this server reading the pool.
func (s *Server) routing() routing {
	t := routing{mux: http.NewServeMux(), routes: map[string]route{}}
	var pooled []route
	if s.ReadPool != nil {
		pooled = (&Server{Store: s.ReadPool, Config: s.Config}).table()
	}
	for i, rt := range s.table() {
		h := rt.h
		switch {
		case pooled != nil && !rt.mutation() && rt.reads == pool && strings.HasPrefix(rt.pattern, "GET /api/"):
			h = readSource("read-pool", pooled[i].h)
		case pooled != nil:
			h = readSource("primary", h)
		}
		if rt.params != nil {
			h = reading(h, rt.params...)
		}
		t.mux.HandleFunc(rt.pattern, h)
		t.routes[rt.pattern] = rt
	}
	if s.UI != nil {
		// Every method, since ServeMux refuses a method-restricted catch-all beside the /api/ pattern below.
		t.mux.Handle("/", s.ui())
	}
	if s.Diagnostics {
		// The whole /debug/pprof/ tree, not only the index: the profiles are separate handlers.
		t.mux.HandleFunc("GET /debug/pprof/", pprof.Index)
		t.mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
		t.mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
		t.mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
		t.mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	}
	// Absent whatever the method: a 405 for a withdrawn route says the resource is still there.
	t.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, problemNotFound, "nothing answers "+r.Method+" "+r.URL.Path)
	})
	return t
}

// readSource says which connection answered, so a reader can tell a pool's answer from the writer's.
func readSource(source string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Abom-Read-Source", source)
		h(w, r)
	}
}

// Handler builds the routing tree and the middleware every request passes through.
func (s *Server) Handler() http.Handler {
	t := s.routing()
	return gzipped(s.observe(t, s.guardRequests(t, s.demoPolicy(t, t.mux))))
}

// safe reports whether a method only reads.
func safe(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// controlled reports whether a request is a decided control: a write, by its method, to a session's route.
func controlled(r *http.Request, rt route) bool {
	return rt.access == session && !safe(r.Method)
}

func (s *Server) guardRequests(t routing, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt, pattern, known := t.match(r)
		// Named before any copy, so observe times even a refused request by its route.
		r.Pattern = pattern
		if known && (rt.access == webhook || rt.access == probe) {
			next.ServeHTTP(w, r)
			return
		}
		if !s.allowHost(w, r) {
			return
		}
		if !safe(r.Method) && crossSite(r) {
			writeProblem(w, problemCrossSite, "cross-site requests cannot control ABOM")
			return
		}
		if s.Access != nil && (!known || rt.access != signIn) {
			var ok bool
			if r, ok = s.signedIn(w, r, pattern); !ok {
				return
			}
		}
		if known && controlled(r, rt) {
			var ok bool
			if r, ok = s.decidedControl(w, r, rt); !ok {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// signedIn answers who is asking, or refuses the request and answers false.
func (s *Server) signedIn(w http.ResponseWriter, r *http.Request, pattern string) (*http.Request, bool) {
	u, ok := s.Access.User(r)
	if !ok {
		// ABOM's own page, never GitHub's, which would sign a session that ended unused or signed out
		// straight back in with nobody there.
		page, why := "/auth/", s.Access.Ended(r)
		if why != "" {
			page += "?signin=" + url.QueryEscape(why)
		}
		// Only a person opening a page goes on by a redirect: one with no session straight to sign in,
		// one whose session ended to the page that says so. The interface's own fetch is refused.
		if pattern == "/" && safe(r.Method) && s.entry(r.URL.Path) && navigation(r) {
			back := url.QueryEscape(r.URL.RequestURI())
			target := "/auth/login?return=" + back
			if why != "" {
				target = page + "&return=" + back
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, target, http.StatusFound)
			return r, false
		}
		writeProblem(w, problemSignInRequired, "sign in to use ABOM", withLogin(page))
		return r, false
	}
	// Who you are, and the interface, which holds no data, are answered without a role, so the
	// interface can say why nothing else is and offer to sign out.
	if u.Role == "" && pattern != "GET /api/me" && (pattern != "/" || !safe(r.Method)) {
		writeProblem(w, problemNoRole, u.Called()+" holds no ABOM app role; ask an administrator to assign one")
		return r, false
	}
	return r.WithContext(withUser(r.Context(), u)), true
}

// navigation reports whether a request is a person opening a page, as a browser marks one. A request
// a browser does not mark, as curl's is not, is taken for one.
func navigation(r *http.Request) bool {
	mode := r.Header.Get("Sec-Fetch-Mode")
	return mode == "" || mode == "navigate"
}

// decidedControl signs the decision a control is, or refuses the request and answers false.
func (s *Server) decidedControl(w http.ResponseWriter, r *http.Request, rt route) (*http.Request, bool) {
	if r.Header.Get(controlHeader) == "" {
		writeProblem(w, problemControlHeaderMissing, "missing "+controlHeader)
		return r, false
	}
	if rt.attributed && s.actor(r) == "" {
		writeProblem(w, problemIdentityRequired, "this is recorded as yours, and this server has not "+
			"verified who you are on GitHub; refresh your accounts in Settings")
		return r, false
	}
	decision, ok := s.recordControl(w, r, rt)
	if !ok {
		return r, false
	}
	return r.WithContext(authz.WithRequester(r.Context(),
		authz.Requester{Principal: decision.Principal(), Route: decision.Digest()})), true
}

// crossSite reports whether a browser says another site sent the request.
func crossSite(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "" && site != "same-origin" && site != "none"
}

// demoPolicy refuses, in a Demo instance, every control it does not practice and every download.
func (s *Server) demoPolicy(t routing, next http.Handler) http.Handler {
	if s.Instance.Mode != ModeDemo {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt, pattern, _ := t.match(r)
		switch {
		case safe(r.Method) && (rt.demo == withheld || r.URL.Query().Has("download") ||
			strings.HasSuffix(r.URL.Path, "/closure.svg")):
			refuseInDemo(w, "This Demo instance does not export or download practice data.")
			return
		case !safe(r.Method) && strings.Contains(pattern, "/api/") && rt.demo != practice:
			refuseInDemo(w, "This Demo instance does not offer this control: it practices on "+
				"synthetic data and changes nothing outside it.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// class names what kind of work a route does, in words that do not say which route it is.
func (t routing) class(pattern string) string {
	rt, known := t.routes[pattern]
	method, path, _ := strings.Cut(pattern, " ")
	if path == "" {
		method, path = "", method
	}
	switch {
	case pattern == "":
		return "other"
	case known && rt.access == webhook:
		return "events"
	case pattern == "GET /metrics":
		return "metrics"
	case known && rt.access == signIn:
		return "auth"
	case known && rt.op != "":
		return "control"
	case strings.HasSuffix(path, "/export") || path == "/api/bom":
		return "export"
	case strings.HasPrefix(path, "/api/") && (method == "" || safe(method)):
		return "read"
	case strings.HasPrefix(path, "/api/"):
		return "other"
	}
	return "interface"
}
