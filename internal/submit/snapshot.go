// Package submit projects ABOM's dependency closure into GitHub's dependency submission format.
//
// A submission that names a path GitHub analyzes replaces GitHub's reading of that path, so ABOM
// submits only what GitHub cannot see, under a path of its own.
package submit

import (
	"cmp"

	"github.com/advanced-security/codeql-abom/internal/normalize"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// SyntheticManifestPath is deliberately not a file in the repository. GitHub's static analysis
// never claims it, which is what makes a submission additive instead of destructive.
const SyntheticManifestPath = ".abom/transitive-dependencies.json"

// Correlator and DetectorName are the pair GitHub supersedes on, so they must not vary between
// runs: a drifting correlator leaves the previous submission live forever.
const (
	Correlator   = "abom-transitive-actions"
	DetectorName = "codeql-abom"
	DetectorURL  = "https://github.com/advanced-security/codeql-abom"
)

// Metadata is what a snapshot needs about the repository it describes.
type Metadata struct {
	Repository      string
	SHA             string
	Ref             string
	ScannedAt       string
	DetectorVersion string
	JobID           string
}

type Snapshot struct {
	Version   int                 `json:"version"`
	Job       Job                 `json:"job"`
	SHA       string              `json:"sha"`
	Ref       string              `json:"ref"`
	Detector  Detector            `json:"detector"`
	Scanned   string              `json:"scanned"`
	Manifests map[string]Manifest `json:"manifests"`
}

type Job struct {
	Correlator string `json:"correlator"`
	ID         string `json:"id"`
}

type Detector struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

type Manifest struct {
	Name     string              `json:"name"`
	File     ManifestFile        `json:"file"`
	Resolved map[string]Resolved `json:"resolved"`
}

type ManifestFile struct {
	SourceLocation string `json:"source_location"`
}

type Resolved struct {
	PackageURL   string `json:"package_url"`
	Relationship string `json:"relationship"`
	Scope        string `json:"scope"`
}

// Build projects a closure into a snapshot carrying only the dependencies GitHub cannot derive.
// Nothing transitive yields no manifests, which releases the path back to GitHub; an empty
// `resolved` would keep it owned and blank.
func Build(m Metadata, closure []store.ClosureEntry) Snapshot {
	snap := Snapshot{
		Job:       Job{Correlator: Correlator, ID: cmp.Or(m.JobID, m.SHA)},
		SHA:       m.SHA,
		Ref:       m.Ref,
		Detector:  Detector{Name: DetectorName, Version: cmp.Or(m.DetectorVersion, "0.0.0"), URL: DetectorURL},
		Scanned:   m.ScannedAt,
		Manifests: map[string]Manifest{},
	}

	resolved := map[string]Resolved{}
	for _, e := range closure {
		if e.Relationship != "indirect" {
			continue
		}
		// Submit what runs, named by a verified version when there is one: GitHub matches
		// advisories on semantic versions, never commits.
		ref := e.Ref
		if e.LockedCommit != "" {
			ref = e.LockedCommit
		}
		if e.Version != "" {
			ref = e.Version
		}
		purl := normalize.PackageURL(e.Owner, e.Repo, e.Subpath, ref)
		if purl == "" {
			continue
		}
		resolved[purl] = Resolved{PackageURL: purl, Relationship: "indirect", Scope: "runtime"}
	}
	if len(resolved) == 0 {
		return snap
	}

	snap.Manifests[SyntheticManifestPath] = Manifest{
		Name:     SyntheticManifestPath,
		File:     ManifestFile{SourceLocation: SyntheticManifestPath},
		Resolved: resolved,
	}
	return snap
}
