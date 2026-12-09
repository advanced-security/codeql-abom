from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("import-actions-test-fixtures.sh")


class ImportActionsTestFixturesTest(unittest.TestCase):
    # The import refuses copyleft text as TestCorpusContainsNoCopyleftLicenseText does, whatever its case
    # and whether or not it is the GPL's: an SPDX identifier is as often written in lower case, and a weak
    # copyleft license such as MPL-2.0 still binds the file it covers.
    def test_copyleft_text_fails_the_import(self):
        for marker in ("# License: agpl-3.0-only", "# SPDX-License-Identifier: MPL-2.0"):
            with self.subTest(marker=marker):
                run = self.imported(marker)
                self.assertNotEqual(run.returncode, 0, run.stdout + run.stderr)
                self.assertIn("copyleft license text remains", run.stdout)
                self.assertIn("web-frontend/.github/workflows/ci.yml", run.stdout)

    def imported(self, marker):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "scripts").mkdir()
            shutil.copy(SCRIPT, root / "scripts" / SCRIPT.name)
            source = root / ".codeql/sparse-checkout/actions/ql/test/query-tests/Security/CWE-094/.github/workflows"
            source.mkdir(parents=True)
            (source / "ci.yml").write_text(marker + "\non: push\n")
            (root / "testdata/corpus-replacements/globex-industries/web-frontend").mkdir(parents=True)
            (root / "testdata/corpus").mkdir(parents=True)
            return subprocess.run(["bash", str(root / "scripts" / SCRIPT.name), "--repo", "globex-industries/web-frontend"],
                                  capture_output=True, text=True)


if __name__ == "__main__":
    unittest.main()
