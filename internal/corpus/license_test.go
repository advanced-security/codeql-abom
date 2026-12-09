package corpus

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCorpusContainsNoCopyleftLicenseText(t *testing.T) {
	root := filepath.Join("..", "..", "testdata", "corpus")
	copyleft := regexp.MustCompile(`(?i)((^|[^[:alnum:]])(A|L)?GPL([^[:alnum:]]|$)|Affero|GNU\s+(Lesser\s+)?General Public License|SPDX-License-Identifier:\s*(A|L)?GPL)`)
	var flagged []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if copyleft.Match(content) {
			flagged = append(flagged, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(flagged) > 0 {
		t.Errorf("copyleft license text found in corpus files:\n%s", strings.Join(flagged, "\n"))
	}
}
