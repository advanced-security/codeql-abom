package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

var pathParameter = regexp.MustCompile(`\{[a-z]+(\.\.\.)?\}`)

func demoServer(t *testing.T) *Server {
	srv, _ := newServer(t)
	srv.Instance = Instance{Mode: ModeDemo, Dataset: "demo-test", Scenario: "corpus-1",
		Authoring: "unavailable", Repositories: "simulated"}
	return srv
}

func demoRefused(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden && rec.Header().Get("X-Abom-Refused-By") == "demo"
}

// Deny by default: a Demo instance runs only the practice it names, so a control added to the
// server later is refused there until someone decides it belongs in practice.
func TestDemoAdmitsOnlyThePracticeControlsItNames(t *testing.T) {
	srv := demoServer(t)
	handler := srv.Handler()
	for _, rt := range srv.table() {
		if !rt.mutation() || !strings.Contains(rt.pattern, "/api/") {
			if rt.demo == practice {
				t.Errorf("%s is practiced in a Demo, and changes nothing there", rt.pattern)
			}
			continue
		}
		method, path, _ := strings.Cut(rt.pattern, " ")
		r := localRequest(method, pathParameter.ReplaceAllString(path, "1"), strings.NewReader("{}"))
		r.Header.Set("X-Abom-Control", "1")
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if want := rt.demo != practice; demoRefused(rec) != want {
			t.Errorf("%s: refused by Demo = %v, want %v (%d %s)", rt.pattern, demoRefused(rec), want,
				rec.Code, rec.Body.String())
		}
	}
}

// Demo never helps share modified practice data, and a GET download is as much an export as a POST.
func TestDemoWithholdsDownloadsButNotTheReadsBehindThem(t *testing.T) {
	handler := demoServer(t).Handler()
	for path, refused := range map[string]bool{
		"/api/graph/export":                       true,
		"/api/graph/export?format=json":           true,
		"/api/bom?format=cyclonedx&download=true": true,
		"/api/node/acme-corp%2Fci/-/closure.svg":  true,
		"/api/node/acme-corp%2Fci/-/closure":      false,
		"/api/bom?format=summary":                 false,
		"/api/summary":                            false,
		// A query's bundle is its practice files and fixtures as one archive; the dialog reads them.
		"/api/queries/bundle?query=acme/a":                    true,
		"/api/queries/components?query=acme/a":                false,
		"/api/queries/component?query=acme/a&path=src%2FA.ql": false,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, localRequest(http.MethodGet, path, nil))
		if demoRefused(rec) != refused {
			t.Errorf("GET %s: refused by Demo = %v, want %v", path, demoRefused(rec), refused)
		}
	}
}

// An ordinary server is untouched by Demo's policy.
func TestAnOrdinaryServerIsNotSubjectToDemoPolicy(t *testing.T) {
	srv, _ := newServer(t)
	handler := srv.Handler()
	for _, req := range []*http.Request{
		localRequest(http.MethodGet, "/api/graph/export", nil),
		localRequest(http.MethodPost, "/api/discovery/start", nil),
	} {
		req.Header.Set("X-Abom-Control", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if demoRefused(rec) {
			t.Errorf("%s %s was refused by Demo policy on an ordinary server", req.Method, req.URL)
		}
	}
}

// The interface labels an instance from what the server says it is, never from browser state.
func TestTheInstanceSaysWhatTheServerIs(t *testing.T) {
	ordinary, _ := newServer(t)
	if got := decode[Instance](t, get(t, ordinary, "/api/instance")); got.Mode != ModeNormal || got.Dataset != "" {
		t.Errorf("an ordinary server says %+v", got)
	}
	rec := get(t, demoServer(t), "/api/instance")
	got := decode[Instance](t, rec)
	if got.Mode != ModeDemo || got.Dataset != "demo-test" || got.Repositories != "simulated" {
		t.Errorf("a Demo server says %+v", got)
	}
	var raw map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	for key := range raw {
		if strings.Contains(strings.ToLower(key), "path") || strings.Contains(strings.ToLower(key), "dir") {
			t.Errorf("the instance description exposes %q", key)
		}
	}
}

// A Codespace forwards the interface under one exact name; admitting it must not admit any other.
func TestOnlyTheExactForwardedHostIsAdmitted(t *testing.T) {
	srv, _ := newServer(t)
	srv.AllowedHosts = []string{"abom-demo-8099.app.github.dev"}
	handler := srv.Handler()
	for host, want := range map[string]int{
		"abom-demo-8099.app.github.dev":      http.StatusOK,
		"ABOM-DEMO-8099.app.github.dev":      http.StatusOK,
		"other-8099.app.github.dev":          http.StatusForbidden,
		"abom-demo-8099.app.github.dev.evil": http.StatusForbidden,
		"127.0.0.1:8099":                     http.StatusOK,
	} {
		r := localRequest(http.MethodGet, "/api/summary", nil)
		r.Host = host
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("Host %s answered %d, want %d", host, rec.Code, want)
		}
	}
}

// A Demo's simulated GitHub holds only its fictional repositories. An upstream Action the Inventory
// lists is named there, never served, so a run over it is named as outside rather than attempted
// and failed, and a run over nothing else is refused with that reason.
func TestADemoRunLeavesOutAndNamesRepositoriesItCannotServe(t *testing.T) {
	srv := demoServer(t)
	srv.Served = func(repository string) bool { return repository == "acme-corp/payments" }

	set := decode[store.DatabaseSet](t, get(t, srv,
		"/api/databases?repositories=acme-corp%2Fpayments,actions%2Fcheckout"))
	var members []string
	for _, d := range set.Databases {
		members = append(members, d.Repository)
	}
	for _, g := range set.Gaps {
		members = append(members, g.Repository)
	}
	if !slices.Equal(members, []string{"acme-corp/payments"}) {
		t.Errorf("members %v, want only the served repository", members)
	}
	if len(set.Outside) != 1 || set.Outside[0].Repository != "actions/checkout" || set.Outside[0].Reason == "" {
		t.Errorf("outside %+v, want actions/checkout named with a reason", set.Outside)
	}

	only := decode[store.DatabaseSet](t, get(t, srv, "/api/databases?repositories=actions%2Fcheckout"))
	if len(only.Databases)+len(only.Gaps) != 0 || !strings.Contains(only.Unresolved, "actions/checkout") {
		t.Errorf("a scope wholly outside resolved to %+v", only)
	}
	r := localRequest(http.MethodPost, "/api/runs?repositories=actions%2Fcheckout",
		strings.NewReader(`{"queries":[{"queryId":"acme/q","queryVersion":"v"}],"by":"t"}`))
	r.Header.Set("X-Abom-Control", "1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "actions/checkout") {
		t.Errorf("a run wholly outside answered %d %s", rec.Code, rec.Body.String())
	}
}

// An ordinary server fetches any repository, so nothing is ever outside its scope.
func TestAnOrdinaryRunHasNothingOutside(t *testing.T) {
	srv, _ := newServer(t)
	set := decode[store.DatabaseSet](t, get(t, srv, "/api/databases?repositories=actions%2Fcheckout"))
	if len(set.Outside) != 0 || len(set.Databases)+len(set.Gaps) != 1 {
		t.Errorf("an ordinary resolution %+v", set)
	}
}

// A request cites the lines its examples came from, so a Demo reads a linked example from its own
// repositories rather than refusing the link a request is filed with.
func TestDemoReadsALinkedExample(t *testing.T) {
	handler := demoServer(t).Handler()
	r := localRequest(http.MethodPost, "/api/query-requests/example",
		strings.NewReader(`{"side":"non-compliant","url":"https://github.com/acme-corp/payments/blob/main/ci.yml"}`))
	r.Header.Set("X-Abom-Control", "1")
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	if demoRefused(rec) {
		t.Fatalf("a Demo refused to read a linked example: %d %s", rec.Code, rec.Body.String())
	}
}
