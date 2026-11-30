package declare

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), DefaultFileName)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "abom.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	return s
}

func hasGhas() []store.DeclaredAccount {
	return []store.DeclaredAccount{{Owner: "has-ghas", Kind: store.AccountOrganization, Enabled: true}}
}

func ownedScope(t *testing.T, s *store.Store) []store.DeclaredAccount {
	t.Helper()
	got, err := s.OwnedScope()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Its absence is the ordinary case on a fresh clone and must not read as a failure.
func TestAnAbsentFileDeclaresNothingAndIsNotAnError(t *testing.T) {
	accounts, err := Load(filepath.Join(t.TempDir(), "nothing-here.json"))
	if err != nil || accounts != nil {
		t.Errorf("Load = %+v, %v; want nothing and no error", accounts, err)
	}
}

// A file that cannot be used must never read as one that declared nothing: the silent failures
// look exactly like a file the operator never filled in.
func TestAFileThatCannotBeUsedIsRefusedRatherThanReadAsEmpty(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"truncated": {`{"own": {"orgs": [`, ""},
		// `--org` is the flag and `orgs` the key, so `org` is the likely misspelling; the error must name it.
		"a misspelled key": {`{"own": {"org": ["has-ghas"]}}`, `"org"`},
		// The same rule `own --include` follows: an include for an undeclared account restricts nothing.
		"an include naming an undeclared account": {
			`{"own": {"orgs": ["has-ghas"], "includes": ["other/thing"]}}`, "other"},
		"a property scope naming an undeclared organization": {
			`{"own": {"orgs": ["has-ghas"], "properties": [{"org": "other", "match": [{"name": "t", "value": "a"}]}]}}`, "other"},
		"a property scope naming a user account": {
			`{"own": {"users": ["me"], "properties": [{"org": "me", "match": [{"name": "t", "value": "a"}]}]}}`, "names me,"},
	} {
		if _, err := Load(write(t, c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Load error = %v, want one naming %q", name, err, c.want)
		}
	}
}

func TestTheFileDeclaresTheAccountsItNames(t *testing.T) {
	accounts, err := Load(write(t, `{"own": {"orgs": ["has-ghas"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 {
		t.Fatalf("want one account, got %d", len(accounts))
	}
	got := accounts[0]
	if got.Owner != "has-ghas" || got.Kind != store.AccountOrganization || !got.Enabled {
		t.Errorf("an organization named in the file is declared and enabled; got %+v", got)
	}
}

// A property scope in the file is the same object `own --property` takes, so the two channels
// cannot describe different scopes; a value is kept whole, whatever characters it holds.
func TestTheFileDeclaresAPropertyScopeAsTheFlagDoes(t *testing.T) {
	accounts, err := Load(write(t, `{"own": {"orgs": ["has-ghas"], "properties": [
	  {"org": "has-ghas", "match": [{"name": "github-codeql-config-file",
	    "value": "remote=has-ghas/x@main:codeql-config-np.yml,b"}]}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || !accounts[0].IncludesOnly || len(accounts[0].Properties) != 1 {
		t.Fatalf("declared %+v, want has-ghas restricted to one property scope", accounts)
	}
	term := accounts[0].Properties[0].Terms[0]
	if term.Name != "github-codeql-config-file" || term.Value != "remote=has-ghas/x@main:codeql-config-np.yml,b" {
		t.Errorf("term %+v, want the value whole", term)
	}
}

// Seeding is for a database that has never been told anything.
func TestSeedingAppliesOnlyWhenNothingIsDeclared(t *testing.T) {
	s := newStore(t)
	existing := store.DeclaredAccount{Owner: "chosen-by-hand", Kind: store.AccountOrganization, Enabled: true}
	if err := s.DeclareOwnedScope(context.Background(), []store.DeclaredAccount{existing}, store.DeclaredByInterface); err != nil {
		t.Fatal(err)
	}

	if seeded, err := Seed(s, hasGhas()); err != nil || seeded {
		t.Errorf("Seed = %v, %v; a declaration already exists, so the file must not replace it", seeded, err)
	}
	if got := ownedScope(t, s); len(got) != 1 || got[0].Owner != "chosen-by-hand" {
		t.Errorf("the operator's own declaration has to survive a restart; got %+v", got)
	}
}

func TestSeedingAnEmptyDeclarationRecordsThatItCameFromAFile(t *testing.T) {
	s := newStore(t)

	if seeded, err := Seed(s, hasGhas()); err != nil || !seeded {
		t.Fatalf("Seed = %v, %v; nothing was declared, so the file is what declares it", seeded, err)
	}
	got := ownedScope(t, s)
	if len(got) != 1 || got[0].Owner != "has-ghas" {
		t.Fatalf("want has-ghas declared, got %+v", got)
	}
	if got[0].DeclaredBy != store.DeclaredByConfig {
		t.Errorf("provenance must say a file wrote this, not a person; got %q", got[0].DeclaredBy)
	}
}

// Seeding declares; it never vouches. A file that could skip verification would be a back door.
// The membership list must name *something*: an empty `abom_account` cannot tell "the token saw the
// list and this was not on it" from "no list was ever recorded", and only the first is evidence
// against the operator.
func TestAFileDeclarationIsStillSubjectToVerification(t *testing.T) {
	s := newStore(t)
	if _, err := Seed(s, hasGhas()); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceAccounts(store.Verification{
		Login:    "somebody",
		Scopes:   []string{"read:org"},
		Accounts: []store.Account{{Owner: "somewhere-else", Kind: store.AccountOrganization, Role: "admin"}},
	}); err != nil {
		t.Fatal(err)
	}

	if owned, err := s.RepositoryIsOwned("has-ghas/anything"); err != nil || owned {
		t.Errorf("RepositoryIsOwned = %v, %v; a contradicted declaration roots nothing, however it arrived", owned, err)
	}
}
