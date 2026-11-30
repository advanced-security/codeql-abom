package advisory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/ghapp/ghapptest"
)

// Advisories belong to no account, so the designated installation reads them; with none, nothing is read anonymously.
func TestAdvisoriesAreReadWithTheDesignatedInstallation(t *testing.T) {
	rec := &recorder{pages: map[string]string{"": "[]"}}
	c := newServer(t, rec)
	c.Tokens = ghapptest.Installed{Lent: "lent-designated"}
	if _, err := c.Fetch(context.Background(), []string{"actions/checkout"}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := rec.asked()[0].Header.Get("Authorization"); got != "Bearer lent-designated" {
		t.Errorf("Authorization = %q, want the designated installation's token", got)
	}

	c.Tokens = ghapptest.Installed{Err: ghapp.ErrNoInstallation}
	if _, err := c.Fetch(context.Background(), []string{"actions/checkout"}); !errors.Is(err, ghapp.ErrNoInstallation) {
		t.Errorf("with nothing to read with, Fetch = %v; want ErrNoInstallation", err)
	}
	if len(rec.asked()) != 1 {
		t.Errorf("%d requests made; one with no credential must not be sent at all", len(rec.asked()))
	}
}

// A token GitHub revoked early is replaced, rather than failing every advisory read until it expires.
func TestARevokedTokenIsReplacedOnce(t *testing.T) {
	for _, accepted := range []string{"fresh", "none"} {
		var requests int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if requests > 3 || r.Header.Get("Authorization") == "Bearer "+accepted {
				_, _ = w.Write([]byte("[]"))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		}))
		source := &ghapptest.Rejecting{}
		c := &Client{BaseURL: srv.URL, Tokens: source}
		_, err := c.Fetch(context.Background(), []string{"actions/checkout"})
		srv.Close()
		switch {
		case accepted == "fresh" && (err != nil || requests != 2 || !slices.Equal(source.Rejected(), []string{"stale"})):
			t.Errorf("a revoked token: %v after %d requests, rejecting %v", err, requests, source.Rejected())
		case accepted == "none" && (err == nil || requests != 2):
			t.Errorf("a credential GitHub always refuses: %v after %d requests", err, requests)
		}
	}
}

// Any other refusal is GitHub's answer about the read, and keeps the token.
func TestAnAdvisoryReadRefusedOtherwiseKeepsItsToken(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv.Close()
	source := &ghapptest.Rejecting{}
	c := &Client{BaseURL: srv.URL, Tokens: source}
	if _, err := c.Fetch(context.Background(), []string{"actions/checkout"}); err == nil || requests != 1 ||
		len(source.Rejected()) != 0 {
		t.Errorf("a 422: %v after %d requests, rejecting %v", err, requests, source.Rejected())
	}
}
