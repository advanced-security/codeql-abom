package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access"
	"github.com/advanced-security/codeql-abom/internal/authz"
)

// people stands in for the provider: each session cookie value names one signed-in person.
type people map[string]access.User

func (p people) User(r *http.Request) (access.User, bool) {
	c, err := r.Cookie(access.SessionCookie)
	if err != nil {
		return access.User{}, false
	}
	u, ok := p[c.Value]
	return u, ok
}
func (people) Login(w http.ResponseWriter, _ *http.Request)    { w.WriteHeader(http.StatusFound) }
func (people) Callback(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
func (people) Logout(w http.ResponseWriter, _ *http.Request)   { w.WriteHeader(http.StatusNoContent) }
func (people) Page(w http.ResponseWriter, _ *http.Request)     { w.WriteHeader(http.StatusOK) }

// Idle gives every live session 42 seconds of a 15-minute limit.
func (p people) Idle(r *http.Request) (left, limit time.Duration) {
	if _, ok := p.User(r); !ok {
		return 0, 0
	}
	return 42 * time.Second, 15 * time.Minute
}

// Ended reads a session cookie "ended:<why>" as one that ended for that reason.
func (p people) Ended(r *http.Request) string {
	c, err := r.Cookie(access.SessionCookie)
	if err != nil {
		return ""
	}
	if why, ok := strings.CutPrefix(c.Value, "ended:"); ok {
		return why
	}
	return "ended"
}

// Activity answers whether the request names somebody, as the real one does once it has recorded the use.
func (p people) Activity(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.User(r); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var signedIn = people{
	"viewer":   {ID: "https://idp.example#s1", Username: "vera@example.com", Role: authz.RoleViewer},
	"operator": {ID: "https://idp.example#s2", Username: "otto@example.com", Role: authz.RoleOperator},
	"nobody":   {ID: "https://idp.example#s3", Username: "nora@example.com"},
}

func as(session string, r *http.Request) *http.Request {
	if session != "" {
		r.AddCookie(&http.Cookie{Name: access.SessionCookie, Value: session})
	}
	return r
}

func serveAs(s *Server, session string, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, as(session, r))
	return w
}

// With sign-in on, the API answers nobody who has not signed in, and says where to; signing in
// itself, and the webhook its own signature authenticates, stay reachable.
func TestASignedInDeploymentAnswersNobodyAnonymous(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn

	w := serveAs(s, "", localRequest(http.MethodGet, "/api/summary", nil))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"login":"/auth/"`) {
		t.Errorf("an anonymous read answered %d: %s", w.Code, w.Body.String())
	}
	if w := serveAs(s, "", localRequest(http.MethodGet, "/auth/login", nil)); w.Code != http.StatusFound {
		t.Errorf("signing in answered %d", w.Code)
	}
	if w := serveAs(s, "", localRequest(http.MethodPost, "/api/events/github", strings.NewReader("{}"))); w.Code == http.StatusUnauthorized &&
		strings.Contains(w.Body.String(), "sign in") {
		t.Error("the webhook asked GitHub to sign in")
	}
	if w := serveAs(s, "viewer", localRequest(http.MethodGet, "/api/owned-scope", nil)); w.Code != http.StatusOK {
		t.Errorf("a viewer's read answered %d: %s", w.Code, w.Body.String())
	}
}

// Signed in is not the same as granted: a person ABOM's app roles say nothing about is told so.
func TestAPersonWithoutAnABOMRoleIsToldSo(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	w := serveAs(s, "nobody", localRequest(http.MethodGet, "/api/summary", nil))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "role") {
		t.Errorf("a person with no role answered %d: %s", w.Code, w.Body.String())
	}
}

// The interface holds no data, so a person with no role still gets it: it is what tells them they
// have no role, and where they sign out. Every API read and control but who they are stays refused.
func TestAPersonWithoutAnABOMRoleGetsTheInterfaceAndNothingElse(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	s.UI = fstest.MapFS{"index.html": {Data: []byte("<html></html>")}, "_framework/blazor.js": {Data: []byte("//")}}
	for path, want := range map[string]int{
		"/":                     http.StatusOK,
		"/settings":             http.StatusOK,
		"/_framework/blazor.js": http.StatusOK,
		"/api/me":               http.StatusOK,
		"/api/summary":          http.StatusForbidden,
		"/api/no-such-thing":    http.StatusForbidden,
	} {
		if w := serveAs(s, "nobody", localRequest(http.MethodGet, path, nil)); w.Code != want {
			t.Errorf("GET %s with no role answered %d: %s; want %d", path, w.Code, w.Body.String(), want)
		}
	}
	w := serveAs(s, "nobody", controlRequest("/"))
	if w.Code != http.StatusForbidden {
		t.Errorf("POST / with no role answered %d: %s", w.Code, w.Body.String())
	}
}

// A role below what an operation needs is refused, and the refusal is a signed decision naming the
// person: refused by a signed-in principal is part of the record, unlike a boundary refusal.
func TestARoleBelowAnOperationsIsRefusedAndTheRefusalSigned(t *testing.T) {
	s, st, dir := controlServer(t, "")
	s.Access = signedIn
	r := localRequest(http.MethodPost, "/api/discovery/start", nil)
	r.Header.Set(controlHeader, "1")

	w := serveAs(s, "viewer", r)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), authz.RoleOperator) {
		t.Errorf("a viewer starting discovery answered %d: %s", w.Code, w.Body.String())
	}
	d, _ := headDecision(t, st, dir)
	if d.Allowed() || d.Operation() != authz.OpDiscoveryControl || d.Principal() != authz.SignedIn("https://idp.example#s1", "vera@example.com") {
		t.Errorf("logged %s allowed=%v by %+v; want Vera's refusal", d.Operation(), d.Allowed(), d.Principal())
	}
}

// Every decision names the person who asked, not the local principal.
func TestEveryControlNamesTheSignedInPerson(t *testing.T) {
	s, st, dir := controlServer(t, "")
	s.Access = signedIn
	r := localRequest(http.MethodPut, "/api/views/mine", strings.NewReader(`{"terms":"scope=owned"}`))
	r.Header.Set(controlHeader, "1")

	serveAs(s, "operator", r)
	d, _ := headDecision(t, st, dir)
	if !d.Allowed() || d.Principal() != authz.SignedIn("https://idp.example#s2", "otto@example.com") {
		t.Errorf("logged allowed=%v by %+v; want Otto's", d.Allowed(), d.Principal())
	}
}

// One request, one person, linked: the decision about a declaration's content names who asked and
// cites the route decision that admitted them, so the log reads as one act rather than two.
func TestAContentDecisionNamesWhoAskedAndCitesTheRouteDecision(t *testing.T) {
	s, st, dir := controlServer(t, "")
	s.Access = signedIn
	r := localRequest(http.MethodPut, "/api/owned-scope",
		strings.NewReader(`[{"owner":"acme","kind":"organization","enabled":true}]`))
	r.Header.Set(controlHeader, "1")

	serveAs(s, "operator", r)

	entries, err := st.Assertions(0, 0)
	if err != nil || len(entries) < 2 {
		t.Fatalf("logged %d entries, %v; want the route decision and the declaration's", len(entries), err)
	}
	bundle, err := authz.ReadBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	route, err := bundle.DecisionOf(entries[len(entries)-2], st, nil)
	if err != nil {
		t.Fatal(err)
	}
	content, err := bundle.DecisionOf(entries[len(entries)-1], st, nil)
	if err != nil {
		t.Fatal(err)
	}
	otto := authz.SignedIn("https://idp.example#s2", "otto@example.com")
	if route.Subject() != authz.RouteSubject("PUT /api/owned-scope") || route.Principal() != otto {
		t.Fatalf("the route decision is %s by %+v", route.Subject(), route.Principal())
	}
	if content.Principal() != otto || !strings.Contains(string(content.Evidence()), `"route":"`+route.Digest()+`"`) {
		t.Errorf("the declaration's decision names %+v with evidence %s; want Otto, citing %s",
			content.Principal(), content.Evidence(), route.Digest())
	}
}

// The interface asks who is signed in, what their role allows and what each control needs, to say
// why a control is not offered rather than let it fail; without sign-in everything is allowed.
func TestMeSaysWhoIsSignedInAndWhatTheyMayDo(t *testing.T) {
	type me struct {
		Mode  string            `json:"mode"`
		User  *access.User      `json:"user"`
		May   []string          `json:"may"`
		Needs map[string]string `json:"needs"`
		Words map[string]string `json:"words"`
		Ranks map[string]int    `json:"ranks"`
	}
	s, _, _ := controlServer(t, "")
	local := decode[me](t, get(t, s, "/api/me"))
	if local.Mode != "local" || local.User != nil || !slices.Contains(local.May, authz.OpConfigure) {
		t.Errorf("local /api/me = %+v", local)
	}
	// The interface words each operation and orders roles as the server does, holding no copy of either.
	for _, op := range authz.Operations() {
		if local.Words[op.Name] == "" || local.Words[op.Name] == op.Name {
			t.Errorf("/api/me says %q for what %s lets you do", local.Words[op.Name], op.Name)
		}
	}
	if r := local.Ranks; !(0 < r[authz.RoleViewer] && r[authz.RoleViewer] < r[authz.RoleAnalyst] &&
		r[authz.RoleAnalyst] < r[authz.RoleOperator] && r[authz.RoleOperator] < r[authz.RoleAdmin]) {
		t.Errorf("/api/me ranks roles %v, want viewer < analyst < operator < admin", r)
	}

	s.Access = signedIn
	var viewer me
	if err := json.Unmarshal(serveAs(s, "viewer", localRequest(http.MethodGet, "/api/me", nil)).Body.Bytes(), &viewer); err != nil {
		t.Fatal(err)
	}
	if viewer.Mode != "signed-in" || viewer.User == nil || viewer.User.Username != "vera@example.com" ||
		!slices.Contains(viewer.May, authz.OpSavedView) || slices.Contains(viewer.May, authz.OpDiscoveryControl) {
		t.Errorf("a viewer's /api/me = %+v", viewer)
	}
	// What a control waits for is said by name, so the interface can say which role to ask for.
	need, _ := authz.Lookup(authz.OpDiscoveryControl)
	if viewer.Needs[authz.OpDiscoveryControl] != need.Role {
		t.Errorf("a viewer is told %q is needed for %s, want %q", viewer.Needs[authz.OpDiscoveryControl],
			authz.OpDiscoveryControl, need.Role)
	}
}

// With sign-in on, a session is needed for everything but signing in, not only /api/: the metrics
// name the declared accounts, pprof serves memory, and the interface drawn for nobody reads as an
// instance somebody is signed in to.
func TestASignedInDeploymentGuardsEveryRouteButSigningIn(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	s.UI = fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	s.Diagnostics = true
	for path, want := range map[string]int{
		"/metrics":       http.StatusUnauthorized,
		"/debug/pprof/":  http.StatusUnauthorized,
		"/api/metrics":   http.StatusUnauthorized,
		"/":              http.StatusFound,
		"/auth/":         http.StatusOK,
		"/auth/login":    http.StatusFound,
		"/healthz":       http.StatusOK,
		"/no-such-thing": http.StatusFound,
	} {
		if w := serveAs(s, "", localRequest(http.MethodGet, path, nil)); w.Code != want {
			t.Errorf("anonymous GET %s answered %d: %s; want %d", path, w.Code, w.Body.String(), want)
		}
	}
	if w := serveAs(s, "nobody", localRequest(http.MethodGet, "/metrics", nil)); w.Code != http.StatusForbidden {
		t.Errorf("GET /metrics with no role answered %d", w.Code)
	}
	if w := serveAs(s, "viewer", localRequest(http.MethodGet, "/metrics", nil)); w.Code != http.StatusOK {
		t.Errorf("a viewer's GET /metrics answered %d: %s", w.Code, w.Body.String())
	}
}

// The interface reports what the person does to /auth/activity, which keeps their session. Sign-in
// answers it, as it does signing out, whatever role the person holds.
func TestUseIsReportedToSignInWhateverTheRole(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	for who, want := range map[string]int{"viewer": http.StatusNoContent, "nobody": http.StatusNoContent,
		"": http.StatusUnauthorized} {
		if w := serveAs(s, who, localRequest(http.MethodPost, "/auth/activity", nil)); w.Code != want {
			t.Errorf("%q reporting use answered %d: %s; want %d", who, w.Code, w.Body.String(), want)
		}
	}
}

// Opening the interface without a session goes straight to signing in, remembering where it was,
// rather than drawing pages whose every figure was refused. Its other files are refused like any
// read; signed in, or with sign-in off, it is served as ever.
func TestTheInterfaceIsOnlyServedToASession(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.UI = fstest.MapFS{
		"index.html":                       {Data: []byte("<html></html>")},
		"css/app.css":                      {Data: []byte("body{}")},
		"_framework/blazor.webassembly.js": {Data: []byte("//")},
	}
	if w := serveAs(s, "", localRequest(http.MethodGet, "/", nil)); w.Code != http.StatusOK {
		t.Fatalf("with sign-in off, GET / answered %d", w.Code)
	}

	s.Access = signedIn
	for path, want := range map[string]string{
		"/":                    "/auth/login?return=%2F",
		"/inventory?unit=jobs": "/auth/login?return=%2Finventory%3Funit%3Djobs",
		"/node/acme/jobs/.github/workflows/ci.yml": "/auth/login?return=%2Fnode%2Facme%2Fjobs%2F.github%2Fworkflows%2Fci.yml",
	} {
		w := serveAs(s, "", localRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("anonymous GET %s answered %d to %q (%s); want a fresh redirect to %q",
				path, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"), want)
		}
	}
	for _, path := range []string{"/css/app.css", "/_framework/blazor.webassembly.js", "/_framework/missing.js"} {
		if w := serveAs(s, "", localRequest(http.MethodGet, path, nil)); w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous GET %s answered %d; want it refused", path, w.Code)
		}
	}
	if w := serveAs(s, "", localRequest(http.MethodPost, "/", nil)); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous POST / answered %d; only a page is sent to sign in", w.Code)
	}
	for _, path := range []string{"/", "/inventory", "/css/app.css"} {
		if w := serveAs(s, "viewer", localRequest(http.MethodGet, path, nil)); w.Code != http.StatusOK {
			t.Errorf("a viewer's GET %s answered %d", path, w.Code)
		}
	}
}

// A load balancer probes by the target's address, which no host list names and which signs in as
// nobody: /healthz answers it with a constant and nothing else, and every other route still refuses.
func TestALoadBalancerCanProbeHealthAndNothingElse(t *testing.T) {
	s, _ := newServer(t)
	for path, want := range map[string]int{"/healthz": http.StatusOK, "/api/frontier": http.StatusForbidden} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "10.0.42.7:8080"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want || (path == "/healthz" && w.Body.String() != "ok\n") {
			t.Errorf("GET %s by address = %d %q; want %d", path, w.Code, w.Body.String(), want)
		}
	}
}

// The probe port is what a cluster's kubelet and scraper reach by the pod's address, with no session
// and no host list to name them. It answers health and metrics, and nothing that reads or changes
// what ABOM holds, so binding the interface to loopback leaves nothing else reachable that way.
func TestTheProbePortServesHealthAndMetricsAndNothingElse(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = signedIn
	s.Diagnostics = true
	probes := s.ProbeHandler()
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/metrics", http.StatusOK},
		{http.MethodGet, "/api/summary", http.StatusNotFound},
		{http.MethodGet, "/api/me", http.StatusNotFound},
		{http.MethodGet, "/debug/pprof/", http.StatusNotFound},
		{http.MethodPost, "/api/discovery/start", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Host = "10.0.42.7:9090"
		w := httptest.NewRecorder()
		probes.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s %s on the probe port answered %d; want %d", c.method, c.path, w.Code, c.want)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.Host = "10.0.42.7:9090"
	read(t, s, func() { probes.ServeHTTP(httptest.NewRecorder(), r) })
	w := httptest.NewRecorder()
	probes.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "# TYPE abom_frontier_rows gauge") {
		t.Errorf("the probe port's metrics are not the coverage metrics: %.200s", w.Body.String())
	}
}

// Which codeql or copilot binary the coordinator runs is the coordinator's configuration, not an
// authoring choice: an analyst may start sessions, and only an administrator names the programs.
func TestOnlyAnAdministratorChoosesWhichToolBinaryRuns(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = people{
		"analyst": {ID: "https://idp.example#s4", Username: "ana@example.com", Role: authz.RoleAnalyst},
		"admin":   {ID: "https://idp.example#s5", Username: "ada@example.com", Role: authz.RoleAdmin},
	}
	put := func() *http.Request {
		r := localRequest(http.MethodPut, "/api/authoring/tools/copilot", strings.NewReader(`{"path":""}`))
		r.Header.Set(controlHeader, "1")
		return r
	}
	if w := serveAs(s, "analyst", put()); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "admin") {
		t.Errorf("an analyst choosing the copilot binary answered %d: %s", w.Code, w.Body.String())
	}
	if w := serveAs(s, "admin", put()); w.Code == http.StatusForbidden {
		t.Errorf("an administrator choosing the copilot binary was refused: %s", w.Body.String())
	}
}

// Who you are says how long the session has before it ends unused, and the whole of the limit, so the
// interface can ask whether you are still there first. At this machine without sign-in there is no
// session to end, and nothing is said.
func TestWhoYouAreSaysHowLongTheSessionHasLeft(t *testing.T) {
	s, _, _ := controlServer(t, "")
	var local struct {
		Idle *json.RawMessage `json:"idle"`
	}
	if err := json.Unmarshal(serveAs(s, "", localRequest(http.MethodGet, "/api/me", nil)).Body.Bytes(), &local); err != nil || local.Idle != nil {
		t.Errorf("without sign-in, who you are says a session ends: %v %s", err, *local.Idle)
	}

	s.Access = signedIn
	var me struct {
		Idle *struct {
			LeftSeconds  int `json:"leftSeconds"`
			LimitSeconds int `json:"limitSeconds"`
		} `json:"idle"`
	}
	w := serveAs(s, "viewer", localRequest(http.MethodGet, "/api/me", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || me.Idle == nil ||
		me.Idle.LeftSeconds != 42 || me.Idle.LimitSeconds != 900 {
		t.Errorf("who you are says %s; want 42 of 900 seconds left", w.Body.String())
	}
}

// refusingCallback refuses every callback, as a sign-in GitHub answered badly would be.
type refusingCallback struct{ people }

func (refusingCallback) Callback(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusBadRequest)
}

// A sign-in's code and state travel in its address. The log keeps the path of anything under /auth/,
// never its query: the code is a credential until it is exchanged, and a log is read by more people
// than a sign-in is.
func TestTheLogNeverKeepsASignInsCode(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.Access = refusingCallback{signedIn}
	var log strings.Builder
	s.Log = &log

	serveAs(s, "", localRequest(http.MethodGet, "/auth/callback?code=c0de-s3cret&state=st4te-s3cret", nil))

	if !strings.Contains(log.String(), "/auth/callback") {
		t.Fatalf("the refused callback was not logged: %q", log.String())
	}
	if strings.Contains(log.String(), "s3cret") {
		t.Errorf("the log keeps the sign-in's code or state: %q", log.String())
	}
}

// Only a person opening a page with no session goes straight to sign in. A page opened again where its
// session ended, as a restored or reloaded tab is, goes to ABOM's page, which says why and waits: GitHub
// would sign it straight back in. The interface's own fetch of a page, which looks for a newer build,
// is refused, never redirected, or it would start a sign-in of its own over one in progress.
func TestOnlyAPersonOpeningAPageWithNoSessionGoesStraightToSignIn(t *testing.T) {
	s, _, _ := controlServer(t, "")
	s.UI = fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	s.Access = signedIn
	open := func(session, mode, path string) *httptest.ResponseRecorder {
		r := localRequest(http.MethodGet, path, nil)
		if mode != "" {
			r.Header.Set("Sec-Fetch-Mode", mode)
		}
		return serveAs(s, session, r)
	}

	if w := open("", "navigate", "/inventory"); w.Code != http.StatusFound ||
		w.Header().Get("Location") != "/auth/login?return=%2Finventory" {
		t.Errorf("opening a page with no session answered %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := open("ended:idle", "navigate", "/inventory"); w.Code != http.StatusFound ||
		w.Header().Get("Location") != "/auth/?signin=idle&return=%2Finventory" {
		t.Errorf("opening a page whose session ended answered %d to %q", w.Code, w.Header().Get("Location"))
	}
	for _, session := range []string{"", "ended:idle"} {
		w := open(session, "cors", "/")
		if w.Code != http.StatusUnauthorized || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 {
			t.Errorf("the interface's own fetch of a page, session %q, answered %d to %q", session, w.Code,
				w.Header().Get("Location"))
		}
	}
}
