package simgithub

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/expand"
)

// GitHub revoking every token ABOM holds costs it a token each, never a repository: a 401 to a cached
// token read as the repository refusing to be read would leave a whole frontier unavailable.
func TestEveryTokenRevokedCostsATokenNotARepository(t *testing.T) {
	sim, srv, app := simulated(t, 40)
	ctx := context.Background()
	org := sim.World.Orgs()[0]
	var private string
	for _, r := range sim.World.Repositories(org) {
		if r.Visibility != "public" && r.CodeSecurity && !r.Empty {
			private = r.Name
			break
		}
	}
	client := catalog.New(app.API, "", nil)
	client.Tokens = app
	checkout := &expand.Checkout{BaseURL: srv.URL, Tokens: app}
	read := func() {
		t.Helper()
		if _, err := client.SourceAccess(ctx, org+"/"+private); err != nil {
			t.Errorf("reading %s: %v", private, err)
		}
		if _, err := checkout.Resolve(ctx, org, private, ""); err != nil {
			t.Errorf("resolving %s: %v", private, err)
		}
		if _, err := checkout.Fetch(ctx, filepath.Join(t.TempDir(), "tree"), org, private, ""); err != nil {
			t.Errorf("cloning %s: %v", private, err)
		}
	}
	read()
	revokeAll := func() {
		sim.tokens.mu.Lock()
		sim.tokens.held = nil
		sim.tokens.mu.Unlock()
	}
	revokeAll()
	if _, err := client.SourceAccess(ctx, org+"/"+private); err != nil {
		t.Errorf("reading %s after every token was revoked: %v", private, err)
	}
	revokeAll()
	if _, err := checkout.Resolve(ctx, org, private, ""); err != nil {
		t.Errorf("resolving %s after every token was revoked: %v", private, err)
	}
	revokeAll()
	if _, err := checkout.Fetch(ctx, filepath.Join(t.TempDir(), "again"), org, private, ""); err != nil {
		t.Errorf("cloning %s after every token was revoked: %v", private, err)
	}
}
