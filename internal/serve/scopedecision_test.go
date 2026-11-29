package serve

import (
	"net/http"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Settings needs to say whether the declaration on record drives anything: one saved here is signed,
// and one that names no decision is shown as needing to be saved again.
func TestTheDeclarationsDecisionIsServed(t *testing.T) {
	srv, s := newServer(t)
	if got := decode[store.ScopeVerdict](t, get(t, srv, "/api/owned-scope/decision")); got.State != store.ScopeNone {
		t.Errorf("nothing declared reads %+v; want none", got)
	}

	if rec := control(t, srv, http.MethodPut, "/api/owned-scope",
		`[{"owner":"octo-org","kind":"organization","enabled":true}]`); rec.Code != http.StatusOK {
		t.Fatalf("declaring: status %d: %s", rec.Code, rec.Body.String())
	}
	signed := decode[store.ScopeVerdict](t, get(t, srv, "/api/owned-scope/decision"))
	if signed.State != store.ScopeSigned || signed.Digest == "" || signed.DecidedAt == "" {
		t.Errorf("a declaration saved here reads %+v; want it signed", signed)
	}

	if _, err := s.DB().Exec(`UPDATE abom_owned_scope SET decision_digest = NULL`); err != nil {
		t.Fatal(err)
	}
	if got := decode[store.ScopeVerdict](t, get(t, srv, "/api/owned-scope/decision")); got.State != store.ScopeUnsigned || got.Reason == "" {
		t.Errorf("an undecided declaration reads %+v; want unsigned with the reason", got)
	}
}

// Re-analyzing what you own acts on the declaration, so while it is not confirmed the server refuses
// to, for the CLI and the API as for the interface; the other tiers do not depend on it.
func TestOwnedWorkIsNotRequeuedUnderAnUnconfirmedDeclaration(t *testing.T) {
	srv, s := newServer(t)
	srv.Discovery = &fakeDiscovery{}
	if rec := control(t, srv, http.MethodPut, "/api/owned-scope",
		`[{"owner":"octo-org","kind":"organization","enabled":true}]`); rec.Code != http.StatusOK {
		t.Fatalf("declaring: status %d: %s", rec.Code, rec.Body.String())
	}
	if rec := control(t, srv, http.MethodPost, "/api/discovery/requeue/"+store.TierOwned, ""); rec.Code != http.StatusOK {
		t.Errorf("requeueing owned work under a signed declaration answered %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := s.DB().Exec(`UPDATE abom_owned_scope SET decision_digest = NULL`); err != nil {
		t.Fatal(err)
	}
	rec := control(t, srv, http.MethodPost, "/api/discovery/requeue/"+store.TierOwned, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), string(problemScopeUndecided)) {
		t.Errorf("requeueing owned work under an unsigned declaration answered %d: %s", rec.Code, rec.Body.String())
	}
	if rec := control(t, srv, http.MethodPost, "/api/discovery/requeue/"+store.TierDirect, ""); rec.Code != http.StatusOK {
		t.Errorf("requeueing direct dependencies under an unsigned declaration answered %d: %s", rec.Code, rec.Body.String())
	}
}
