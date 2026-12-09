package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/store"
)

func savedHome(t *testing.T, webhookSecret string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := ghapp.Conversion{ID: 77, Slug: "abom-home-acme", ClientID: "Iv23liHOME", WebhookSecret: &webhookSecret,
		PEM:     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		HTMLURL: "https://github.com/apps/abom-home-acme"}
	c.Owner.Login, c.Owner.Type = "acme", "Organization"
	dir := filepath.Join(t.TempDir(), "github-app-home")
	if _, err := ghapp.Save(dir, c, "https://abom.example/api/events/github", "https://api.github.com"); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A home App installed more broadly than one repository stops serve, because it would hold a write
// ABOM must not; one whose installations could not be read is kept, with no home org, and asked again
// at each export, because that says nothing about how it is installed. One installed on exactly the
// home repository names the home org, and is told of membership changes under its own secret.
func TestServeRefusesAMisinstalledHomeAppAndKeepsAnUnreadableOne(t *testing.T) {
	if h, err := homeFor(context.Background(), filepath.Join(t.TempDir(), "none"), "", &strings.Builder{}); h != nil || err != nil {
		t.Errorf("no home App configured = %v, %v; want none and no error", h, err)
	}

	dir := savedHome(t, "the home App's secret")
	everywhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "account": map[string]any{"login": "acme"},
			"repository_selection": "all", "permissions": ghapp.HomePermissions}})
	}))
	defer everywhere.Close()
	if h, err := homeFor(context.Background(), dir, everywhere.URL, &strings.Builder{}); h != nil ||
		err == nil || !strings.Contains(err.Error(), "every repository") {
		t.Errorf("a home App on every repository = %v, %v; want serve refused naming why", h, err)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	var log strings.Builder
	h, err := homeFor(context.Background(), dir, down.URL, &log)
	if h == nil || err != nil || h.target.Owner != "" || !strings.Contains(log.String(), "each export") {
		t.Fatalf("an unreadable listing = %+v, %v, log %q; want the home App kept with no home org, and a warning",
			h, err, log.String())
	}
	if secret := h.secrets()["77"]; string(secret) != "the home App's secret" {
		t.Errorf("the home App's deliveries verify with %q; want its own webhook secret", secret)
	}

	if _, err := homeFor(context.Background(), savedHome(t, ""), down.URL, &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "webhook secret") {
		t.Errorf("a home App with no webhook secret = %v; want serve refused, since it is told of membership changes", err)
	}
}

// settledHome is the home App on has-ghas/abom-queries, whose export #7 GitHub says merged, passed its
// tests and went out in v0.2.0.
func settledHome(t *testing.T) *homeApp {
	t.Helper()
	app := homeInstalled(t)
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	merged := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	app.Handle("GET /repos/has-ghas/abom-queries/pulls/7", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"state": "closed", "merged": true, "merge_commit_sha": "merge-sha", "merged_at": merged,
			"head": map[string]any{"sha": "head-sha"}})
	})
	app.Handle("GET /repos/has-ghas/abom-queries/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"workflow_runs": []map[string]any{{"name": "Test queries", "status": "completed",
			"conclusion": "success", "html_url": "https://github.com/has-ghas/abom-queries/actions/runs/3", "created_at": merged}}})
	})
	app.Handle("GET /repos/has-ghas/abom-queries/releases", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, []map[string]any{{"tag_name": "v0.2.0", "html_url": "https://github.com/has-ghas/abom-queries/releases/tag/v0.2.0",
			"published_at": time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)}})
	})
	app.Handle("GET /repos/has-ghas/abom-queries/compare/{basehead}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"status": "ahead"})
	})
	return &homeApp{app: app.App(), target: publish.Target{Owner: "has-ghas", Repo: "abom-queries"}}
}

// What became of each unsettled export of the home repository is read through the home App and kept;
// an export of another repository is not the home App's to read. A delivery wakes the reading only
// for the home repository.
func TestTheHomeAppReadsWhatBecameOfEachExport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	s, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	opened := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, e := range []store.QueryExport{
		{Query: "abom/actions/unpinned", Version: "v1", Bundle: "sha-1", Repository: "has-ghas/abom-queries", Number: 7,
			URL: "https://github.com/has-ghas/abom-queries/pull/7", Branch: "abom/export/unpinned-v1", Decision: "d-1", OpenedAt: opened},
		{Query: "abom/actions/unpinned", Version: "v0", Bundle: "sha-0", Repository: "has-ghas/old-queries", Number: 3,
			URL: "https://github.com/has-ghas/old-queries/pull/3", Branch: "abom/export/unpinned-v0", Decision: "d-0", OpenedAt: opened},
	} {
		if err := s.RecordExport(e); err != nil {
			t.Fatal(err)
		}
	}
	h := settledHome(t)
	var log strings.Builder
	h.settle(context.Background(), s, &log)

	exports, err := s.QueryExports("abom/actions/unpinned")
	if err != nil || len(exports) != 2 {
		t.Fatalf("exports = %+v, %v", exports, err)
	}
	byNumber := map[int]store.QueryExport{}
	for _, e := range exports {
		byNumber[e.Number] = e
	}
	if e := byNumber[7]; e.State != "merged" || e.TestConclusion != "success" || e.ReleaseTag != "v0.2.0" || e.CheckedAt.IsZero() {
		t.Errorf("#7 reads %+v; want merged, its tests passed, in v0.2.0", e.ExportStatus)
	}
	if e := byNumber[3]; !e.CheckedAt.IsZero() || log.Len() != 0 {
		t.Errorf("an export of another repository was read: %+v, log %q", e.ExportStatus, log.String())
	}

	woken := 0
	changed := h.changed(func() { woken++ })
	changed("has-ghas/other")
	changed("has-ghas/abom-queries")
	if woken != 1 {
		t.Errorf("deliveries woke the reading %d times; want once, for the home repository", woken)
	}
}

// A home repository GitHub could not name at startup is read again by the reading itself, which follows
// its exports alone; a delivery has to wake it, or every export waits out the sweep until a restart.
func TestADeliveryWakesTheReadingWhileTheHomeRepositoryIsUnread(t *testing.T) {
	woken := 0
	changed := (&homeApp{}).changed(func() { woken++ })
	changed("has-ghas/abom-queries")
	if woken != 1 {
		t.Errorf("a delivery woke the reading %d times while the home repository was unread; want once", woken)
	}
}

// Exports open wherever the home App is installed now, so the reading follows the same repository: one
// the installation moved to while serve ran has its exports read, and its deliveries wake the reading.
func TestTheReadingFollowsTheHomeRepositoryTheInstallationNamesNow(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordExport(store.QueryExport{Query: "abom/actions/unpinned", Version: "v1", Bundle: "sha-1",
		Repository: "has-ghas/abom-queries", Number: 7, URL: "https://github.com/has-ghas/abom-queries/pull/7",
		Branch: "abom/export/unpinned-v1", Decision: "d-1", OpenedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h := settledHome(t)
	h.target = publish.Target{Owner: "has-ghas", Repo: "old-queries"}

	var log strings.Builder
	h.settle(context.Background(), s, &log)

	exports, err := s.QueryExports("abom/actions/unpinned")
	if err != nil || len(exports) != 1 || exports[0].State != "merged" {
		t.Errorf("exports = %+v, %v, log %q; want #7 of the repository the installation names now, read", exports, err, log.String())
	}
	woken := 0
	changed := h.changed(func() { woken++ })
	changed("has-ghas/old-queries")
	changed("has-ghas/abom-queries")
	if woken != 1 {
		t.Errorf("deliveries woke the reading %d times; want once, for the repository the installation names now", woken)
	}
}
