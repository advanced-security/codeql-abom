package store

import (
	"strings"
	"testing"
)

// One repository's setup class is read once per repository a listing names, so each table is searched
// by the repository, never scanned: a full pass would grow with the square of the organization.
func TestSQLiteOneRepositorysSetupClassIsLookedUpNotScanned(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateIndexes(); err != nil {
		t.Fatal(err)
	}
	query, args := setupClassesQuery([]string{"octo/app"})
	for _, step := range sqlitePlan(t, s, query, args...) {
		for _, table := range []string{"r", "lr", "sr", "sa", "ca"} {
			if strings.HasPrefix(step, "SCAN "+table+" ") || step == "SCAN "+table {
				t.Errorf("one repository's class scans %s: %q", table, step)
			}
		}
	}
	// The names asked are resolved to the ones stored first, which is where case is forgiven.
	query, args = storedNamesQuery([]string{"Octo/App"})
	for _, step := range sqlitePlan(t, s, query, args...) {
		if strings.HasPrefix(step, "SCAN") {
			t.Errorf("resolving one name scans: %q", step)
		}
	}
}

// GitHub names are case-insensitive, so a repository asked for in another case is the one recorded.
func TestASetupClassIsFoundWhateverCaseItIsAskedIn(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.InsertOwnedRepository("octo/App"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertOwnedRepository("octo/other"); err != nil {
		t.Fatal(err)
	}
	classes, err := s.SetupClasses("OCTO/app")
	if err != nil {
		t.Fatal(err)
	}
	if len(classes) != 1 || classes[0].Repository != "octo/App" {
		t.Errorf("asked for OCTO/app, got %+v; want octo/App alone", classes)
	}
	if classes, err := s.SetupClasses("octo/nobody"); err != nil || len(classes) != 0 {
		t.Errorf("asked for a repository nobody recorded, got %+v (%v); want none", classes, err)
	}
}

// Every declared repository's own state is read per repository from the queue, by name lowered, which
// an index must serve or each repository scans the whole queue.
func TestSQLiteEachDeclaredRepositorysStateIsLookedUpNotScanned(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateIndexes(); err != nil {
		t.Fatal(err)
	}
	for _, step := range sqlitePlan(t, s, ownedRepositoriesQuery) {
		if strings.HasPrefix(step, "SCAN f") {
			t.Errorf("each declared repository scans the queue: %q", step)
		}
	}
}
