package submit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/store"
)

func meta() Metadata {
	return Metadata{
		Repository: "advanced-security/codeql-abom-test1",
		SHA:        "5f2a2d7425ce7567773b0d95894d961c8c659f07",
		Ref:        "refs/heads/main",
		ScannedAt:  "2026-09-08T22:00:00Z",
	}
}

// anotherRun differs from meta() in everything a rerun moves: the commit and the clock.
func anotherRun() Metadata {
	m := meta()
	m.SHA = "0000000000000000000000000000000000000000"
	m.ScannedAt = "2026-12-25T00:00:00Z"
	return m
}

// Owning a path GitHub analyzes replaces GitHub's reading of it, so the manifest path is the
// safety property and nothing may point it at a workflow.
func TestTheManifestNeverClaimsAPathGitHubAnalyzes(t *testing.T) {
	closure := []store.ClosureEntry{
		{Manifest: ".github/workflows/ci.yml", Owner: "helper", Repo: "tool", Ref: "v2",
			Relationship: "indirect", ParentKey: "vendor/action"},
	}
	snap := Build(meta(), closure)

	for name, m := range snap.Manifests {
		if strings.HasPrefix(m.File.SourceLocation, ".github/workflows/") {
			t.Fatalf("manifest %q claims a workflow path: %s", name, m.File.SourceLocation)
		}
		if m.File.SourceLocation != SyntheticManifestPath {
			t.Errorf("manifest %q source_location = %q, want the synthetic path",
				name, m.File.SourceLocation)
		}
	}
}

// GitHub already finds direct dependencies by static analysis. Resubmitting them adds nothing and
// would make the submission look like a replacement for work GitHub is doing correctly.
func TestOnlyTheDependenciesGitHubCannotSeeAreSubmitted(t *testing.T) {
	closure := []store.ClosureEntry{
		{Owner: "actions", Repo: "checkout", Ref: "v4", Relationship: "direct"},
		{Owner: "helper", Repo: "tool", Ref: "v2", Relationship: "indirect",
			ParentKey: "vendor/action"},
	}
	snap := Build(meta(), closure)

	var got []string
	for _, m := range snap.Manifests {
		for _, r := range m.Resolved {
			got = append(got, r.PackageURL)
		}
	}
	if len(got) != 1 || got[0] != "pkg:githubactions/helper/tool@2.%2A.%2A" {
		t.Errorf("resolved = %v, want only the indirect dependency", got)
	}
}

// A local action, a container action or an unresolved expression has no package, and must not
// become one with an empty version: that is a fabricated dependency.
func TestAReferenceWithNoPackageIsDropped(t *testing.T) {
	closure := []store.ClosureEntry{
		{Owner: "acme", Repo: "widget", Ref: "docker://alpine:3.20", Relationship: "indirect"},
		{Owner: "", Repo: "", Ref: "./local", Relationship: "indirect"},
	}
	snap := Build(meta(), closure)

	for _, m := range snap.Manifests {
		if len(m.Resolved) != 0 {
			t.Errorf("resolved = %+v, want nothing submittable", m.Resolved)
		}
	}
}

// An empty manifests object releases a previously submitted path back to GitHub's static analysis,
// so nothing to add must serialize as {} rather than null or no submission at all.
func TestAnEmptyClosureReleasesThePathInsteadOfHoldingItBlank(t *testing.T) {
	body, err := json.Marshal(Build(meta(), nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(body), `"manifests":{}`) {
		t.Errorf("serialized snapshot does not carry an empty manifests object: %s", body)
	}
}

// GitHub supersedes on the correlator and detector name, so if they drift between runs the old
// submission is never replaced and stale manifests accumulate.
func TestTheCorrelatorIsStableAcrossRuns(t *testing.T) {
	a, b := Build(meta(), nil), Build(anotherRun(), nil)

	if a.Job.Correlator != b.Job.Correlator {
		t.Errorf("correlator drifted: %q then %q", a.Job.Correlator, b.Job.Correlator)
	}
	if a.Detector.Name != b.Detector.Name {
		t.Errorf("detector drifted: %q then %q", a.Detector.Name, b.Detector.Name)
	}
}
