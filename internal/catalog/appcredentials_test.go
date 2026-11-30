package catalog

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/ghapp/ghapptest"
)

// githubSeeing answers trees: public ones to any bearer, private ones only to their owner's installation.
func githubSeeing(t *testing.T, private map[string]string) (*httptest.Server, func() map[string]string) {
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		for repo, bearer := range private {
			if strings.HasPrefix(r.URL.Path, "/repos/"+repo+"/") && r.Header.Get("Authorization") != "Bearer "+bearer {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
		}
		if strings.Contains(r.URL.Path, "/git/trees/") {
			_, _ = w.Write([]byte(`{"tree":[{"path":"action.yml","mode":"100644","type":"blob","sha":"abc"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"errors":[{"message":"stop here"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]string{}
		for k, v := range seen {
			out[k] = v
		}
		return out
	}
}

// Each read carries its account's own token, a lent one for a repository of an uninstalled owner, or none for its account.
func TestEachReadCarriesTheTokenOfTheAccountItConcerns(t *testing.T) {
	srv, seen := githubSeeing(t, map[string]string{"has-ghas/widgets": "own-has-ghas", "acme/private": "own-acme"})
	client := New(srv.URL, "person-token", nil)
	client.Tokens = ghapptest.Installed{Own: map[string]string{"has-ghas": "own-has-ghas"}, Lent: "lent-designated"}
	ctx := context.Background()

	if _, err := client.Tree(ctx, "has-ghas/widgets", "abc"); err != nil {
		t.Errorf("an installed owner's private tree: %v", err)
	}
	if _, err := client.Tree(ctx, "actions/checkout", "abc"); err != nil {
		t.Errorf("a public tree of an owner without an installation: %v", err)
	}
	_, err := client.Tree(ctx, "acme/private", "abc")
	if !errors.Is(err, ghapp.ErrNotInstalled) || !errors.Is(err, ghapp.ErrNotFound) || !strings.Contains(err.Error(), "acme") {
		t.Errorf("a private repository whose owner has no installation = %v; want ErrNotInstalled naming acme, still a 404", err)
	}
	if _, err := client.PropertySchema(ctx, "actions"); !errors.Is(err, ghapp.ErrNotInstalled) {
		t.Errorf("an account read without its own installation = %v; want ErrNotInstalled", err)
	}
	if _, err := client.ListAll(ctx, "actions"); !errors.Is(err, ghapp.ErrNotInstalled) {
		t.Errorf("listing an account without its own installation = %v; want ErrNotInstalled", err)
	}
	_, _ = client.ListAll(ctx, "has-ghas")

	got := seen()
	for path, want := range map[string]string{
		"/repos/has-ghas/widgets/git/trees/abc": "Bearer own-has-ghas",
		"/repos/actions/checkout/git/trees/abc": "Bearer lent-designated",
		"/graphql":                              "Bearer own-has-ghas",
	} {
		if got[path] != want {
			t.Errorf("%s carried %q, want %q", path, got[path], want)
		}
	}
	for path, bearer := range got {
		if strings.Contains(path, "/actions") && !strings.HasPrefix(path, "/repos/") {
			t.Errorf("%s was requested; an account without its own installation must not be read as one", path)
		}
		if strings.Contains(bearer, "person-token") {
			t.Errorf("%s carried the person's token while an App is configured", path)
		}
	}

	plain := New(srv.URL, "person-token", nil)
	_, _ = plain.Tree(ctx, "actions/checkout", "abc")
	_, _ = plain.PropertySchema(ctx, "has-ghas")
	got = seen()
	if got["/repos/actions/checkout/git/trees/abc"] != "Bearer person-token" ||
		got["/orgs/has-ghas/properties/schema"] != "Bearer person-token" {
		t.Errorf("without an App the person's token must be sent with every read: %v", got)
	}
}

// A real App drives the reader end to end: its own installation where it has one, the earliest lent elsewhere.
func TestARealAppReadsEachRepositoryThroughTheRightInstallation(t *testing.T) {
	app := ghapptest.NewApp(t,
		ghapptest.Installation{ID: 12, Login: "advanced-security", Selection: "selected"},
		ghapptest.Installation{ID: 11, Login: "has-ghas"})
	var mu sync.Mutex
	servedBy := map[string]int64{}
	app.Handle("GET /repos/{owner}/{repo}/git/trees/{sha}", func(w http.ResponseWriter, r *http.Request) {
		minted, ok := app.Bearer(r)
		if !ok || r.PathValue("owner") == "acme" {
			ghapptest.Fail(w, http.StatusNotFound, "Not Found")
			return
		}
		mu.Lock()
		servedBy[r.PathValue("owner")+"/"+r.PathValue("repo")] = minted.Installation
		mu.Unlock()
		_, _ = w.Write([]byte(`{"tree":[]}`))
	})
	client := New(app.URL, "", nil)
	client.Tokens = app.App()
	ctx := context.Background()
	for _, repository := range []string{"advanced-security/codeql-abom-test1", "has-ghas/widgets", "actions/checkout"} {
		if _, err := client.Tree(ctx, repository, "abc"); err != nil {
			t.Errorf("Tree(%s): %v", repository, err)
		}
	}
	if _, err := client.Tree(ctx, "acme/private", "abc"); !errors.Is(err, ghapp.ErrNotInstalled) {
		t.Errorf("a private repository on an owner without an installation = %v; want ErrNotInstalled", err)
	}
	want := map[string]int64{"advanced-security/codeql-abom-test1": 12, "has-ghas/widgets": 11, "actions/checkout": 11}
	mu.Lock()
	defer mu.Unlock()
	if !maps.Equal(servedBy, want) {
		t.Errorf("served by installations %v, want %v", servedBy, want)
	}
}

// A token GitHub rejects is replaced once, and a replacement it rejects too is GitHub's answer: a
// credential that will never work must not be asked about forever.
func TestARejectedTokenIsReplacedOnceAndNoMore(t *testing.T) {
	for _, accepted := range []string{"fresh", "none"} {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A loop that never stops asking is answered, so it fails on the count rather than hangs.
			if requests.Add(1) <= 3 && r.Header.Get("Authorization") != "Bearer "+accepted {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
				return
			}
			_, _ = w.Write([]byte(`{"full_name":"octo/app","visibility":"private"}`))
		}))
		source := &ghapptest.Rejecting{}
		c := New(srv.URL, "", nil)
		c.Tokens = source
		resp, err := c.do(context.Background(), srv.URL+"/repos/octo/app", jsonAccept)
		if err == nil {
			resp.Body.Close()
		}
		srv.Close()
		var status *ghapp.StatusError
		switch {
		case accepted == "fresh" && (err != nil || requests.Load() != 2 || !slices.Equal(source.Rejected(), []string{"stale"})):
			t.Errorf("a stale token: %v after %d requests, rejecting %v", err, requests.Load(), source.Rejected())
		case accepted == "none" && (!errors.As(err, &status) || status.Code != http.StatusUnauthorized || requests.Load() != 2):
			t.Errorf("a credential GitHub always refuses: %v after %d requests", err, requests.Load())
		}
	}
}

// GitHub refusing a repository is not GitHub refusing the token: a crawl reads a 404 from every
// repository code scanning never analyzed, and a token minted for each would spend the App's budget.
func TestARefusedRepositoryKeepsItsToken(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"no analysis found"}`))
		}))
		source := &ghapptest.Rejecting{}
		c := New(srv.URL, "", nil)
		c.Tokens = source
		resp, err := c.do(context.Background(), srv.URL+"/repos/octo/app/code-scanning/alerts", jsonAccept)
		if resp != nil {
			_ = resp.Body.Close()
		}
		srv.Close()
		if err == nil || requests.Load() != 1 || len(source.Rejected()) != 0 {
			t.Errorf("a %d: %v after %d requests, rejecting %v", code, err, requests.Load(), source.Rejected())
		}
	}
}

// A refusal is stored as a reason and shown, so GitHub echoing the credential it refused must not
// put the token there.
func TestARefusalNeverRepeatsTheTokenItRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"refused ` + r.Header.Get("Authorization") + `"}`))
	}))
	defer srv.Close()
	_, err := New(srv.URL, "ghs_0123456789abcdefghij", srv.Client()).Tree(context.Background(), "octo/app", "abc")
	if err == nil || strings.Contains(err.Error(), "ghs_0123456789") {
		t.Errorf("a refusal reads %v", err)
	}
}
