package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestListRepositoriesPaginates(t *testing.T) {
	var page2URL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, page2URL))
			fmt.Fprint(w, `[{"full_name":"octo-org/a","archived":false},
			                {"full_name":"octo-org/b","archived":false}]`)
		default:
			fmt.Fprint(w, `[{"full_name":"octo-org/c","archived":false}]`)
		}
	}))
	defer srv.Close()
	page2URL = srv.URL + "/organizations/1/repos?page=2"

	c := New(srv.URL, "t", srv.Client())
	c.sleep = func(time.Duration) {}

	repos, err := c.ListRepositories(context.Background(), "octo-org")
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	want := []string{"octo-org/a", "octo-org/b", "octo-org/c"}
	if strings.Join(names(repos), ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", repos, want)
	}
}

// Archived repositories cannot receive a version bump, so including them inflates every
// remediation estimate.
func TestListRepositoriesSkipsArchived(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"full_name":"octo-org/a","archived":false},
		                {"full_name":"octo-org/old","archived":true}]`)
	}))
	defer srv.Close()

	c := New(srv.URL, "t", srv.Client())
	repos, err := c.ListRepositories(context.Background(), "octo-org")
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	if len(repos) != 1 || repos[0].FullName != "octo-org/a" {
		t.Errorf("got %v, want [octo-org/a]", repos)
	}
}

func TestListRepositoriesStopsWithoutNextLink(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `[{"full_name":"octo-org/a"}]`)
	}))
	defer srv.Close()

	c := New(srv.URL, "t", srv.Client())
	if _, err := c.ListRepositories(context.Background(), "octo-org"); err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	if calls != 1 {
		t.Errorf("made %d calls, want 1", calls)
	}
}

// A next page is asked for with the account's token, so a link to anywhere but the API is refused
// rather than followed: a proxy or a hostile server would otherwise learn the token.
func TestANextPageOnAnotherHostIsRefusedAndNeverSentTheToken(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the next page was asked of another host with %q", r.Header.Get("Authorization"))
	}))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/organizations/1/repos?page=2>; rel="next"`, elsewhere.URL))
		fmt.Fprint(w, `[{"full_name":"octo-org/a"}]`)
	}))
	defer srv.Close()

	c := New(srv.URL, "ghs_secret", srv.Client())
	if _, err := c.ListRepositories(context.Background(), "octo-org"); err == nil {
		t.Error("a next page on another host was followed, or taken as the last page")
	}
}
