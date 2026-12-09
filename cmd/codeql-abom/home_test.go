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

	"github.com/advanced-security/codeql-abom/internal/ghapp"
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
