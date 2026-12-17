"""The CLI upgrade keeps the authoring image's npm lock at the same release."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent.parent
PACKAGE = "codeql-development-mcp-server"


class UpdateReleaseVersionTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        for path in ("scripts/update-release-version.sh", ".codeql-version",
                     "internal/runner/printast.go", "internal/harness/copilot.go",
                     "infra/docker/authoring/package.json", "infra/docker/authoring/package-lock.json"):
            target = self.root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy(ROOT / path, target)
        manifest = self.root / "ql/actions/lib/codeql-pack.yml"
        manifest.parent.mkdir(parents=True)
        shutil.copy(ROOT / "ql/actions/lib/codeql-pack.yml", manifest)
        tools = self.root / "bin"
        tools.mkdir()
        npm = tools / "npm"
        npm.write_text("""#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path(os.environ["NPM_ARGS"]).write_text("\\n".join(sys.argv[1:]))
if os.environ.get("NPM_FAIL"):
    sys.exit(1)
folder = pathlib.Path(sys.argv[sys.argv.index("--prefix") + 1])
version = sys.argv[-1].split("@")[-1]
manifest = folder / "package.json"
lock = folder / "package-lock.json"
data = json.loads(manifest.read_text())
data["dependencies"]["codeql-development-mcp-server"] = version
manifest.write_text(json.dumps(data, indent=2))
data = json.loads(lock.read_text())
data["packages"][""]["dependencies"]["codeql-development-mcp-server"] = version
data["packages"]["node_modules/codeql-development-mcp-server"]["version"] = version
lock.write_text(json.dumps(data, indent=2))
""")
        npm.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{tools}{os.pathsep}{os.environ['PATH']}",
                        NPM_ARGS=str(self.root / "npm-args"))

    def run_update(self, *args, env=None):
        return subprocess.run([str(self.root / "scripts/update-release-version.sh"), *args],
                              cwd=self.root, env=env or self.env, text=True, capture_output=True, timeout=30)

    def test_upgrade_updates_the_manifest_and_resolved_lock_to_the_base_release(self):
        result = self.run_update("--skip-cli-validation", "9.8.7-next.1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        folder = self.root / "infra/docker/authoring"
        manifest = json.loads((folder / "package.json").read_text())
        lock = json.loads((folder / "package-lock.json").read_text())
        self.assertEqual(manifest["dependencies"][PACKAGE], "9.8.7")
        self.assertEqual(lock["packages"][""]["dependencies"][PACKAGE], "9.8.7")
        self.assertEqual(lock["packages"][f"node_modules/{PACKAGE}"]["version"], "9.8.7")
        args = (self.root / "npm-args").read_text().splitlines()
        for arg in ("--package-lock-only", "--ignore-scripts", "--save-exact", f"{PACKAGE}@9.8.7"):
            self.assertIn(arg, args)
        result = self.run_update("--check", "9.8.7-next.1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_dry_run_never_invokes_npm_or_changes_the_package(self):
        folder = self.root / "infra/docker/authoring"
        before = [(folder / name).read_bytes() for name in ("package.json", "package-lock.json")]
        result = self.run_update("--skip-cli-validation", "--dry-run", "9.8.7")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "npm-args").exists())
        self.assertEqual(before, [(folder / name).read_bytes() for name in ("package.json", "package-lock.json")])

    def test_npm_failure_stops_the_upgrade(self):
        before = (self.root / ".codeql-version").read_bytes()
        result = self.run_update("--skip-cli-validation", "9.8.7", env=dict(self.env, NPM_FAIL="1"))
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual((self.root / ".codeql-version").read_bytes(), before)

    def test_check_rejects_an_outdated_authoring_lock(self):
        folder = self.root / "infra/docker/authoring"
        lock = folder / "package-lock.json"
        data = json.loads(lock.read_text())
        data["packages"][f"node_modules/{PACKAGE}"]["version"] = "0.0.1"
        lock.write_text(json.dumps(data, indent=2))
        result = self.run_update("--check")
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("package-lock.json", result.stdout)

    def test_check_rejects_an_outdated_authoring_manifest(self):
        manifest = self.root / "infra/docker/authoring/package.json"
        data = json.loads(manifest.read_text())
        data["dependencies"][PACKAGE] = "0.0.1"
        manifest.write_text(json.dumps(data, indent=2))
        result = self.run_update("--check")
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("package.json", result.stdout)

    def test_check_rejects_an_outdated_lock_declaration(self):
        lock = self.root / "infra/docker/authoring/package-lock.json"
        data = json.loads(lock.read_text())
        data["packages"][""]["dependencies"][PACKAGE] = "0.0.1"
        lock.write_text(json.dumps(data, indent=2))
        result = self.run_update("--check")
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("package-lock.json (declaration)", result.stdout)


if __name__ == "__main__":
    unittest.main()
