from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("import-actions-test-fixtures.sh")


class ImportActionsTestFixturesTest(unittest.TestCase):
    # The import refuses copyleft text as TestCorpusContainsNoCopyleftLicenseText does, whatever its case:
    # an SPDX identifier is as often written in lower case, and the Go guard alone would only catch it later.
    def test_copyleft_text_in_any_case_fails_the_import(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "scripts").mkdir()
            shutil.copy(SCRIPT, root / "scripts" / SCRIPT.name)
            source = root / ".codeql/sparse-checkout/actions/ql/test/query-tests/Security/CWE-094/.github/workflows"
            source.mkdir(parents=True)
            (source / "ci.yml").write_text("# License: agpl-3.0-only\non: push\n")
            (root / "testdata/corpus-replacements/globex-industries/web-frontend").mkdir(parents=True)
            (root / "testdata/corpus").mkdir(parents=True)

            run = subprocess.run(["bash", str(root / "scripts" / SCRIPT.name), "--repo", "globex-industries/web-frontend"],
                                 capture_output=True, text=True)

            self.assertNotEqual(run.returncode, 0, run.stdout + run.stderr)
            self.assertIn("copyleft license text remains", run.stdout)
            self.assertIn("web-frontend/.github/workflows/ci.yml", run.stdout)


if __name__ == "__main__":
    unittest.main()
