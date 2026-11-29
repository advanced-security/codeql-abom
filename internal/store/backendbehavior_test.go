package store

import (
	"path/filepath"
	"reflect"
	"testing"
)

// readsForTests are what a test reads back through the concrete store and nothing in production
// asks, named one by one so leaving one out of the contract is a decision.
var readsForTests = map[string]bool{
	"ActionsInventory": true, "ActionsReachedThroughComposites": true, "AuthoringEvents": true,
	"AuthoringReviews": true, "CatalogCommit": true, "CatalogCoverage": true, "Delivery": true,
	"KeptObjects": true, "LedgerCounts": true, "ListedFactsOf": true, "LockCoverageCounts": true,
	"LockGraphAt": true, "PropertyValues": true, "RecentWorkflowRuns": true, "RecordRefResolution": true,
	"RefsCovered": true, "RepositoriesOverview": true, "RetainedDatabaseAt": true, "RetainedDatabases": true,
	"SHAForTag": true, "SemverForSHA": true, "SetupLedger": true, "SimulatedWorld": true,
}

func TestTheBackendContractIncludesEverySQLiteStorageOperation(t *testing.T) {
	concrete, contract := reflect.TypeFor[*Store](), reflect.TypeFor[Backend]()
	for i := 0; i < concrete.NumMethod(); i++ {
		method := concrete.Method(i)
		// Raw SQLite fixtures are not portable persistence capabilities.
		if method.Name == "DB" || method.Name == "SnapshotInto" || readsForTests[method.Name] {
			continue
		}
		if _, ok := contract.MethodByName(method.Name); !ok {
			t.Errorf("SQLite operation %s is absent from the backend contract", method.Name)
		}
	}
}

func TestSQLiteFailedBackendOpenReturnsNilRatherThanAnInterfaceHoldingANilPointer(t *testing.T) {
	s, err := OpenBackend(filepath.Join(t.TempDir(), "missing", "abom.db"), Options{})
	if err == nil {
		if s != nil {
			_ = s.Close()
		}
		t.Fatal("opening inside a missing directory succeeded")
	}
	if s != nil {
		t.Fatalf("opening failed but returned a non-nil backend: %T", s)
	}
}
