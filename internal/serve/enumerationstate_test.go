package serve

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/enumerate"
	"github.com/advanced-security/codeql-abom/internal/store"
)

func readScope(t *testing.T, srv *Server) []declaredAccountView {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, localRequest("GET", "/api/owned-scope", nil))
	var out []declaredAccountView
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decoding %s: %v", rec.Body.String(), err)
	}
	return out
}

// A repository deleted after the last full listing is still reported until the next one. That is
// correct and it is only defensible if a reader can see how long ago the listing was — otherwise
// the staleness has to be inferred from nothing.
func TestTheScopeSaysWhenAnAccountWasLastReadAndHow(t *testing.T) {
	srv, st := newServer(t)
	declareOwners(t, st, "advanced-security")

	before := readScope(t, srv)
	if len(before) != 1 {
		t.Fatalf("scope holds %d accounts, want 1", len(before))
	}
	if !before[0].Enumeration.ListedAt.IsZero() || before[0].Enumeration.Route != "" {
		t.Errorf("an unread account reported %+v, want nothing established", before[0].Enumeration)
	}

	readWith(srv, fakeEnumerator(map[string][]string{
		"advanced-security": {"advanced-security/one"},
	}), nil)
	var report enumerate.Report
	postJSON(t, srv, "/api/owned-scope/enumerate", &report)

	after := readScope(t, srv)
	if after[0].Enumeration.ListedAt.IsZero() {
		t.Error("a full listing has run, so when it ran has to reach the reader")
	}
	if after[0].Enumeration.Route != catalog.RouteGraphQL {
		t.Errorf("route %q, want the route that answered to be stated",
			after[0].Enumeration.Route)
	}
}

// Which route answered is a hidden variable in every figure downstream unless it is reported. The
// two are meant to agree; when they do not, only an attributable figure is diagnosable.
func TestASweptAccountIsNotReportedAsFullyListed(t *testing.T) {
	srv, st := newServer(t)
	declareOwners(t, st, "advanced-security")
	mark := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	if err := st.RecordFullListing("advanced-security", catalog.RouteREST, 3, mark, mark); err != nil {
		t.Fatal(err)
	}
	listed := readScope(t, srv)[0].Enumeration.ListedAt

	readWith(srv, func(context.Context, string, catalog.Marks) (catalog.Listing, error) {
		return catalog.Listing{Route: catalog.RouteGraphQL, Full: false}, nil
	}, nil)
	var report enumerate.Report
	postJSON(t, srv, "/api/owned-scope/enumerate", &report)

	after := readScope(t, srv)[0].Enumeration
	if !after.ListedAt.Equal(listed) {
		t.Errorf("the sweep moved the full-listing time from %v to %v", listed, after.ListedAt)
	}
	if after.SweptAt.IsZero() {
		t.Error("the sweep ran, and when it ran is the other half of the answer")
	}
}

// Failing to read the marks must not empty the declaration: an account whose enumeration state
// cannot be read is still an account the operator declared.
func TestAnAccountWithNoMarksIsStillDeclared(t *testing.T) {
	srv, st := newServer(t)
	if err := st.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{
		{Owner: "advanced-security", Kind: store.AccountOrganization, Enabled: true},
	}, store.DeclaredByCLI); err != nil {
		t.Fatal(err)
	}

	got := readScope(t, srv)
	if len(got) != 1 || got[0].Owner != "advanced-security" {
		t.Errorf("scope = %+v, want the declaration regardless of its marks", got)
	}
}

// A repository a full listing no longer names reaches the reader by name, with when, beside the
// listing that established it: a count alone sends a reader looking for which.
func TestTheScopeNamesWhatAFullListingNoLongerHolds(t *testing.T) {
	srv, st := newServer(t)
	declareOwners(t, st, "advanced-security")
	for _, name := range []string{"advanced-security/one", "advanced-security/gone"} {
		if _, err := st.InsertOwnedRepository(name); err != nil {
			t.Fatal(err)
		}
	}
	if got := readScope(t, srv)[0].Enumeration.Missing; got == nil || len(got) != 0 {
		t.Errorf("an unread account names %v missing, want an empty list", got)
	}

	readWith(srv, fakeEnumerator(map[string][]string{
		"advanced-security": {"advanced-security/one"},
	}), nil)
	var report enumerate.Report
	postJSON(t, srv, "/api/owned-scope/enumerate", &report)

	missing := readScope(t, srv)[0].Enumeration.Missing
	if len(missing) != 1 || missing[0].Repository != "advanced-security/gone" || missing[0].MissingAt.IsZero() {
		t.Errorf("the scope names %+v missing, want advanced-security/gone with when", missing)
	}
}

// Previewing the declaration already in force changes nothing, missing repositories included: they
// left the scope when the listing stopped naming them, and saving the same declaration again would
// not bring them back, so a preview naming them as entering promises something saving will not do.
func TestPreviewingTheSameDeclarationDoesNotBringAMissingRepositoryBack(t *testing.T) {
	srv, st := newServer(t)
	declareOwners(t, st, "advanced-security")
	for _, name := range []string{"advanced-security/one", "advanced-security/gone"} {
		if _, err := st.InsertOwnedRepository(name); err != nil {
			t.Fatal(err)
		}
	}
	readWith(srv, fakeEnumerator(map[string][]string{
		"advanced-security": {"advanced-security/one"},
	}), nil)
	var report enumerate.Report
	postJSON(t, srv, "/api/owned-scope/enumerate", &report)

	preview, err := srv.scopePreview([]store.DeclaredAccount{
		{Owner: "advanced-security", Kind: "organization", Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.RootsNext != preview.RootsNow || preview.EnteringCount != 0 {
		t.Errorf("the unchanged declaration previews %d roots against %d, entering %v",
			preview.RootsNext, preview.RootsNow, preview.Entering)
	}
}
