package normalize

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Region is a source span. Zero values mean the SARIF omitted the field.
type Region struct {
	StartLine   int
	StartColumn int
	EndLine     int
	EndColumn   int
}

// ResultHash identifies a finding by its content, independent of the run and the repository: a
// rebuild of an unchanged corpus yields the same hashes, and one defect reached through many
// repositories is a group-by, so the repository is a column beside this value, never inside it.
// The line number is absent (inserted lines above must not make a new finding): CodeQL's
// primaryLocationLineHash carries the location, and without it the region stands in under a
// different tag so the two forms cannot collide.
func ResultHash(ruleID, path, lineHash string, region Region) string {
	h := sha256.New()
	write := func(tag, value string) {
		fmt.Fprintf(h, "%s:%d:%s\x00", tag, len(value), value)
	}
	write("rule", strings.ToLower(ruleID))
	write("path", strings.ToLower(strings.TrimPrefix(path, "/")))

	if lineHash != "" {
		write("line", lineHash)
	} else {
		write("region", fmt.Sprintf("%d:%d:%d:%d",
			region.StartLine, region.StartColumn, region.EndLine, region.EndColumn))
	}
	return hex.EncodeToString(h.Sum(nil))
}
