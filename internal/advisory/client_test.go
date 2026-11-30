package advisory

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// recorder serves canned pages and records what was asked.
type recorder struct {
	mu       sync.Mutex
	requests []*http.Request
	// pages maps a query cursor to a response body; "" is the first page.
	pages map[string]string
	// nextOf maps a cursor to the cursor that follows it.
	nextOf map[string]string
	status int
	header map[string]string
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, req.Clone(context.Background()))
	r.mu.Unlock()

	for k, v := range r.header {
		w.Header().Set(k, v)
	}
	if r.status != 0 && r.status != http.StatusOK {
		w.WriteHeader(r.status)
		fmt.Fprint(w, `{"message":"nope"}`)
		return
	}

	cursor := req.URL.Query().Get("after")
	if next, ok := r.nextOf[cursor]; ok {
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/advisories?after=%s>; rel="next"`, req.Host, next))
	}
	body, ok := r.pages[cursor]
	if !ok {
		body = "[]"
	}
	fmt.Fprint(w, body)
}

func newServer(t *testing.T, r *recorder) *Client {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, HTTP: srv.Client()}
}

func fixtureBody(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return string(b)
}

func (r *recorder) asked() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*http.Request, len(r.requests))
	copy(out, r.requests)
	return out
}

// The whole package list travels in the query string, so it has to be split or a large
// organization's list would overrun the URL.
func TestFetchBatchesPackages(t *testing.T) {
	rec := &recorder{pages: map[string]string{"": "[]"}}
	c := newServer(t, rec)
	c.BatchSize = 2

	if _, err := c.Fetch(context.Background(),
		[]string{"a/one", "b/two", "c/three", "d/four", "e/five"}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	got := rec.asked()
	var affects []string
	for _, req := range got {
		affects = append(affects, req.URL.Query().Get("affects"))
	}
	if want := []string{"a/one,b/two", "c/three,d/four", "e/five"}; !slices.Equal(affects, want) {
		t.Errorf("batches affect %q, want %q", affects, want)
	}
}

// A heavily affected batch can span pages.
func TestFetchFollowsPagination(t *testing.T) {
	body := fixtureBody(t)
	rec := &recorder{
		pages:  map[string]string{"": body, "second": `[]`},
		nextOf: map[string]string{"": "second"},
	}
	c := newServer(t, rec)

	got, err := c.Fetch(context.Background(), []string{"github/codeql-action"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if len(rec.asked()) != 2 {
		t.Errorf("made %d requests, want 2: the next link was not followed", len(rec.asked()))
	}
	if len(got) != 4 {
		t.Errorf("collected %d advisories, want 4", len(got))
	}
}

// The same advisory can affect packages in more than one batch.
func TestFetchDeduplicatesAcrossBatches(t *testing.T) {
	rec := &recorder{pages: map[string]string{"": fixtureBody(t)}}
	c := newServer(t, rec)
	c.BatchSize = 1

	got, err := c.Fetch(context.Background(), []string{"a/one", "b/two", "c/three"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if len(rec.asked()) != 3 {
		t.Fatalf("made %d requests, want 3", len(rec.asked()))
	}
	if len(got) != 4 {
		t.Errorf("collected %d advisories, want the 4 distinct ones", len(got))
	}
}

func TestFetchSendsAuthorizationOnlyWithAToken(t *testing.T) {
	for want, tokens := range map[string]ghapp.TokenSource{"Bearer secret-value": ghapp.Static("secret-value"), "": nil} {
		rec := &recorder{pages: map[string]string{"": "[]"}}
		c := newServer(t, rec)
		c.Tokens = tokens

		if _, err := c.Fetch(context.Background(), []string{"a/one"}); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if got := rec.asked()[0].Header.Get("Authorization"); got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
	}
}

// Unauthenticated callers get 60 requests an hour, so exhaustion must say what to do about it
// rather than surfacing a bare 403, and another failure must not be mistaken for it.
func TestFetchExplainsRateLimitExhaustionAndNothingElse(t *testing.T) {
	for name, c := range map[string]struct {
		rec        *recorder
		exhaustion bool
	}{
		"exhausted": {&recorder{status: http.StatusForbidden,
			header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1700000000"}}, true},
		"a server error": {&recorder{status: http.StatusInternalServerError}, false},
	} {
		_, err := newServer(t, c.rec).Fetch(context.Background(), []string{"a/one"})
		if err == nil || strings.Contains(err.Error(), "GITHUB_TOKEN") != c.exhaustion {
			t.Errorf("%s: error %v; says how to raise the limit = %v, want %v", name, err, err != nil, c.exhaustion)
		}
	}
}

func TestFetchStopsOnCancellation(t *testing.T) {
	rec := &recorder{pages: map[string]string{"": "[]"}}
	c := newServer(t, rec)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := c.Fetch(ctx, []string{"a/one"}); err == nil {
		t.Error("Fetch ignored a canceled context")
	}
}

// A next page is asked for with the installation's token, so a link to anywhere but the API is
// refused rather than followed.
func TestANextAdvisoryPageOnAnotherHostIsRefused(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the next page was asked of another host with %q", r.Header.Get("Authorization"))
	}))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/advisories?after=x>; rel="next"`, elsewhere.URL))
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Tokens: ghapp.Static("ghs_secret")}
	if _, err := c.Fetch(context.Background(), []string{"actions/checkout"}); err == nil {
		t.Error("a next page on another host was followed, or taken as the last page")
	}
}
