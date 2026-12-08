package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/publish"
)

// Sign-in is configured from flags, with the secret from a file or the environment and never from
// a flag a process listing would show; a role map is key=role pairs, whose roles access judges.
func TestSignInIsConfiguredWithoutASecretOnTheCommandLine(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := accessFlags{mode: "oidc", issuer: "https://login.example/tenant/v2.0", clientID: "abom",
		secretFile: secret, redirect: "https://abom.example/auth/callback", roleMap: "Readers=viewer, Ops=operator",
		idle: 30 * time.Minute}
	cfg, err := c.config()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientSecret != "from-file" || cfg.RoleMap["Readers"] != authz.RoleViewer || cfg.RoleMap["Ops"] != authz.RoleOperator ||
		cfg.Idle != 30*time.Minute {
		t.Errorf("config = %+v", cfg)
	}

	c.secretFile = ""
	t.Setenv(oidcSecretEnv, "from-env")
	if cfg, err := c.config(); err != nil || cfg.ClientSecret != "from-env" {
		t.Errorf("config = %+v, %v; want the secret from the environment", cfg, err)
	}

	c.roleMap = "Readers"
	if _, err := c.config(); err == nil || !strings.Contains(err.Error(), "--oidc-role-map") {
		t.Errorf("a role map entry naming no role was accepted: %v", err)
	}
	if cfg, err := (accessFlags{mode: "none"}).config(); err != nil || cfg.Issuer != "" {
		t.Errorf("no sign-in = %+v, %v", cfg, err)
	}
}

// Signing in with GitHub goes through the home App, with its client secret from a file or the
// environment, and the home org its installation is on.
func TestGitHubSignInNeedsTheHomeAppItsSecretAndItsOrg(t *testing.T) {
	c := accessFlags{mode: "github", githubRedirect: "https://abom.example/auth/callback",
		githubRoleMap: "acme/abom-operators=operator, acme:owners=admin", githubRefresh: 5 * time.Minute,
		idle: 20 * time.Minute}
	if _, err := c.githubConfig(nil); err == nil || !strings.Contains(err.Error(), "app create --home") {
		t.Errorf("GitHub sign-in without the home App = %v; want it to say how to create one", err)
	}
	app := &ghapp.App{Credentials: ghapp.Credentials{AppID: 1, ClientID: "Iv23li"}}
	if _, err := c.githubConfig(&homeApp{app: app}); err == nil || !strings.Contains(err.Error(), "home org") {
		t.Errorf("GitHub sign-in with no home org read = %v; want it refused for want of the home org", err)
	}
	home := &homeApp{app: app, target: publish.Target{Owner: "acme", Repo: "abom-queries"}}
	if _, err := c.githubConfig(home); err == nil || !strings.Contains(err.Error(), githubSecretEnv) {
		t.Errorf("GitHub sign-in without a client secret = %v; want it to say where the secret goes", err)
	}

	t.Setenv(githubSecretEnv, "from-env")
	cfg, err := c.githubConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	if app.Credentials.ClientSecret != "from-env" || cfg.ClientSecret != "from-env" || cfg.ClientID != "Iv23li" ||
		cfg.Web != "https://github.com" || cfg.HomeOrg != "acme" || cfg.Refresh != 5*time.Minute ||
		cfg.Idle != 20*time.Minute ||
		cfg.RoleMap["acme/abom-operators"] != authz.RoleOperator || cfg.RoleMap["acme:owners"] != authz.RoleAdmin {
		t.Errorf("config = %+v; secret %q", cfg, app.Credentials.ClientSecret)
	}
}
