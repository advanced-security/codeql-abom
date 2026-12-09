package corpus

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// copyleft is the license text the corpus may not carry, matched as import-actions-test-fixtures.sh
// matches it: demo data is MIT, and copyleft licenses, weak ones included, would bind whoever copies it.
var copyleft = regexp.MustCompile(`(?i)(^|[^[:alnum:]])((A|L)?GPL|MPL|EPL|EUPL|CDDL|SSPL|CC-BY-SA|OSL-[0-9])([^[:alnum:]]|$)|` +
	`Affero|GNU\s+(Lesser\s+)?General Public License|(Mozilla|Eclipse|Server Side) Public License|` +
	`European Union Public Licen[cs]e|Common Development and Distribution License|Open Software License|ShareAlike`)

// The guard knows copyleft licenses beyond the GPL family, by SPDX identifier and by name, and no
// permissive one: a weak copyleft license such as MPL-2.0 still binds the file it covers.
func TestTheCopyleftGuardKnowsCopyleftLicensesAndNoPermissiveOne(t *testing.T) {
	for _, text := range []string{
		"# License: agpl-3.0-only", "SPDX-License-Identifier: GPL-2.0-or-later", "GNU Lesser General Public License",
		"# SPDX-License-Identifier: MPL-2.0", "Mozilla Public License 2.0", "EPL-2.0", "Eclipse Public License",
		"EUPL-1.2", "European Union Public License", "CDDL-1.0", "Common Development and Distribution License",
		"SSPL-1.0", "Server Side Public License", "OSL-3.0", "Open Software License", "CC-BY-SA-4.0", "ShareAlike",
	} {
		if !copyleft.MatchString(text) {
			t.Errorf("%q passes the copyleft guard", text)
		}
	}
	for _, text := range []string{"MIT License", "SPDX-License-Identifier: Apache-2.0", "BSD-3-Clause", "CC-BY-4.0",
		"uses: actions/setup-node@v4", "ISC"} {
		if copyleft.MatchString(text) {
			t.Errorf("%q is refused as copyleft", text)
		}
	}
}

func TestCorpusContainsNoCopyleftLicenseText(t *testing.T) {
	root := filepath.Join("..", "..", "testdata", "corpus")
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
