package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access"
	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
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
	home := &homeApp{app: app, target: publish.Target{Owner: "acme", Repo: "abom-queries"}, dir: t.TempDir()}
	if _, err := c.githubConfig(home); err == nil || !strings.Contains(err.Error(), githubSecretEnv) ||
		!strings.Contains(err.Error(), ghapp.ClientSecretFile(home.dir)) {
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

// The client secret app create --home kept is what signs people in when nothing names another, and
// one named in the environment or a file wins over it.
func TestGitHubSignInUsesTheClientSecretTheHomeAppKept(t *testing.T) {
	c := accessFlags{mode: "github", githubRedirect: "https://abom.example/auth/callback",
		githubRoleMap: "acme/abom-operators=operator", githubRefresh: 5 * time.Minute}
	app := &ghapp.App{Credentials: ghapp.Credentials{AppID: 1, ClientID: "Iv23li"}}
	home := &homeApp{app: app, target: publish.Target{Owner: "acme", Repo: "abom-queries"}, dir: t.TempDir()}
	if err := os.WriteFile(ghapp.ClientSecretFile(home.dir), []byte("from-creation\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if cfg, err := c.githubConfig(home); err != nil || cfg.ClientSecret != "from-creation" {
		t.Errorf("GitHub sign-in with the kept client secret = %q, %v", cfg.ClientSecret, err)
	}
	t.Setenv(githubSecretEnv, "from-env")
	if cfg, err := c.githubConfig(home); err != nil || cfg.ClientSecret != "from-env" {
		t.Errorf("GitHub sign-in with a client secret named as well = %q, %v; want the named one", cfg.ClientSecret, err)
	}
}

// homeTeams stands in for the home App: every team the role map names exists, and nobody is asked about.
type homeTeams struct{}

func (homeTeams) WhoIs(context.Context, string) (access.GitHubUser, error) {
	return access.GitHubUser{}, nil
}
func (homeTeams) Role(context.Context, string, string, int64) (string, error) {
	return "", nil
}
func (homeTeams) TeamExists(context.Context, string, string) (bool, error) { return true, nil }
func (homeTeams) RevokeUserToken(context.Context, string) error            { return nil }

// changeLookups counts how often a store is asked whether GitHub reported a membership change.
type changeLookups struct {
	store.Backend
	asked atomic.Int64
}

func (c *changeLookups) SessionRolesStaleSince() (time.Time, bool, error) {
	c.asked.Add(1)
	return c.Backend.SessionRolesStaleSince()
}

// Every signed-in request asks whether GitHub reported a membership change, and the interface reads
// through the read pool so that no read waits behind a write: asked of the writer, every request,
// static files too, queues behind discovery's writes. The pool is opened after sign-in is wired.
func TestASignedInRequestAsksTheReadPoolWhetherItsRoleChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abom.db")
	s, err := store.Open(path, store.Options{AuthzDir: store.DefaultAuthzDir(path)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	writer, pool := &changeLookups{Backend: s}, &changeLookups{Backend: s}
	srv := &serve.Server{Store: writer}
	srv.Log = io.Discard
	a, err := newGitHubSignIn(context.Background(), access.GitHubConfig{App: homeTeams{}, HomeOrg: "acme",
		Web: "https://github.com", ClientID: "Iv23li", ClientSecret: "s3cret",
		RedirectURL: "https://abom.example/auth/callback", Refresh: 5 * time.Minute,
		RoleMap: map[string]string{"acme/abom-operators": authz.RoleOperator}}, srv)
	if err != nil {
		t.Fatal(err)
	}
	srv.ReadPool = pool

	now := time.Now()
	u := access.User{ID: "https://github.com#583231", Username: "octocat", Role: authz.RoleOperator,
		Claimed: []string{"acme/abom-operators"}, Grants: []access.Grant{{By: "acme/abom-operators", Role: authz.RoleOperator}},
		Expires: now.Add(time.Hour), Provider: "GitHub"}
	record, err := json.Marshal(struct {
		User   access.User `json:"user"`
		RoleAt time.Time   `json:"roleAt"`
		UsedAt time.Time   `json:"usedAt"`
	}{u, now, now})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutSession(audit.Digest([]byte("kept-session")), record, now, u.Expires); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
	r.AddCookie(&http.Cookie{Name: access.SessionCookie, Value: "kept-session"})

	if got, ok := a.User(r); !ok || got.Role != authz.RoleOperator {
		t.Fatalf("the kept session signed in %+v, %v; want octocat as an operator", got, ok)
	}
	if writer.asked.Load() != 0 || pool.asked.Load() == 0 {
		t.Errorf("a signed-in read asked the writer %d times and the read pool %d whether its role changed; "+
			"want the read pool alone", writer.asked.Load(), pool.asked.Load())
	}
}
