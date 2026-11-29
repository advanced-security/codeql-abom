package submit

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// Digest identifies what a snapshot would publish. It hashes the sorted purls — content, not a
// count a version bump leaves unchanged, and not SQL order — and leaves out the commit and scan
// time, which move on every run.
func Digest(snap Snapshot) string {
	var purls []string
	for _, m := range snap.Manifests {
		for _, r := range m.Resolved {
			purls = append(purls, r.PackageURL)
		}
	}
	sort.Strings(purls)

	// Prefixed so a release digests to a value of its own, distinct from never having submitted.
	sum := sha256.Sum256([]byte("abom-snapshot-v1\n" + strings.Join(purls, "\n")))
	return hex.EncodeToString(sum[:])
}
