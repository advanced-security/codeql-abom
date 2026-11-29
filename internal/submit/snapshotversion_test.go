package submit

import (
	"maps"
	"slices"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// GitHub alerts only on semantic versions, never commits, so a dependency is submitted as the
// version the crawl verified, else the commit its lock selects, else the reference as written —
// never a version nobody measured.
func TestADependencyIsSubmittedAsWhatRunsNamedByAVerifiedVersion(t *testing.T) {
	const commit = "de0fac2e4500dabe0009e67214ff5f5447ce83dd"
	const locked = "11bd71901bbe5b1630ceea73d27597364c9af683"
	const pkg = "pkg:githubactions/actions/checkout@"
	for name, c := range map[string]struct{ ref, locked, version, want string }{
		"verified version replaces the commit": {commit, "", "v4.2.2", "4.2.2"},
		"unverified commit stays the commit":   {commit, "", "", commit},
		"tag is unchanged":                     {"v4", "", "", "4.%2A.%2A"},
		"locked and measured":                  {"v4", locked, "v4.2.2", "4.2.2"},
		"locked and unmeasured":                {"v4", locked, "", locked},
	} {
		entry := store.ClosureEntry{Owner: "actions", Repo: "checkout", Relationship: "indirect",
			Ref: c.ref, LockedCommit: c.locked, Version: c.version}
		resolved := Build(meta(), []store.ClosureEntry{entry}).Manifests[SyntheticManifestPath].Resolved
		if got := slices.Sorted(maps.Keys(resolved)); !slices.Equal(got, []string{pkg + c.want}) {
			t.Errorf("%s: resolved = %v, want %s alone", name, got, pkg+c.want)
		}
	}
}
