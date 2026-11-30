package submit

import (
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

func closureOf(name, ref string) []store.ClosureEntry {
	owner, repo, _ := strings.Cut(name, "/")
	return []store.ClosureEntry{
		{Owner: owner, Repo: repo, Ref: ref, Relationship: "indirect", ParentKey: "vendor/action"},
	}
}

// A version bump keeps the package count identical while changing every consumer's answer, so
// renewal must compare content.
func TestADigestChangesWhenAVersionChanges(t *testing.T) {
	before := Build(meta(), closureOf("actions/cache", "v6.1.0"))
	after := Build(meta(), closureOf("actions/cache", "v6.2.0"))

	if Digest(before) == Digest(after) {
		t.Errorf("a version bump left the digest unchanged (%s); "+
			"the submission would silently keep reporting the old one", Digest(before))
	}
}

// The same supply chain must compare equal, or renewal resubmits the corpus on every pass.
func TestADigestIsStableAcrossRunsOfTheSameClosure(t *testing.T) {
	a := Build(meta(), closureOf("actions/cache", "v6.1.0"))
	b := Build(anotherRun(), closureOf("actions/cache", "v6.1.0"))

	if Digest(a) != Digest(b) {
		t.Errorf("digest moved with the commit or the clock: %s then %s", Digest(a), Digest(b))
	}
}

// The closure arrives in SQL's order, which is not content.
func TestADigestIgnoresTheOrderPackagesArriveIn(t *testing.T) {
	forward := Build(meta(), append(closureOf("actions/cache", "v6.1.0"),
		closureOf("actions/upload-artifact", "v7")...))
	reverse := Build(meta(), append(closureOf("actions/upload-artifact", "v7"),
		closureOf("actions/cache", "v6.1.0")...))

	if Digest(forward) != Digest(reverse) {
		t.Errorf("digest depends on ordering: %s then %s", Digest(forward), Digest(reverse))
	}
}

// A release must be distinguishable from never having submitted, or a repository whose transitive
// dependencies disappeared would never be released.
func TestAReleaseHasItsOwnDigestRatherThanTheEmptyOne(t *testing.T) {
	release := Digest(Build(meta(), nil))
	if release == "" {
		t.Error("a release digests to the empty string, which cannot be told from never submitted")
	}
	if release == Digest(Build(meta(), closureOf("actions/cache", "v6.1.0"))) {
		t.Error("a release digests the same as a submission with content")
	}
}
