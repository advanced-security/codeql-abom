"""Tests of scripts/record-demo-scenario.py that need neither Copilot nor CodeQL."""

import importlib.util
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / "record-demo-scenario.py"
spec = importlib.util.spec_from_file_location("record_demo_scenario", SCRIPT)
recorder = importlib.util.module_from_spec(spec)
spec.loader.exec_module(recorder)


def fake_qlmcp(directory, release):
    """A ql-mcp that, like the real one, names its release in the first line it logs."""
    path = Path(directory) / "codeql-development-mcp-server"
    path.write_text("#!/bin/sh\n"
                    f'echo "[INFO] Starting CodeQL Development MCP McpServer v{release} in stdio mode" >&2\n'
                    'echo "[ERROR] CODEQL_PATH points to a file that does not exist" >&2\n'
                    "exit 1\n")
    path.chmod(0o755)
    return path


class QlMcpTests(unittest.TestCase):
    """A recording spends Copilot credits, so a ql-mcp that cannot print a tree is refused first."""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(self.dir, ignore_errors=True))
        self.pin = recorder.pin()

    def test_a_qlmcp_from_another_codeql_release_is_refused(self):
        qlmcp = fake_qlmcp(self.dir, "2.25.2")
        with self.assertRaises(SystemExit):
            recorder.checked_qlmcp(qlmcp)

    def test_a_qlmcp_that_names_no_release_is_refused(self):
        qlmcp = Path(self.dir) / "codeql-development-mcp-server"
        qlmcp.write_text("#!/bin/sh\nexit 1\n")
        qlmcp.chmod(0o755)
        with self.assertRaises(SystemExit):
            recorder.checked_qlmcp(qlmcp)

    def test_a_qlmcp_from_the_pinned_release_or_a_later_patch_is_used(self):
        minor, patch = self.pin.rsplit(".", 1)
        for release in (self.pin, f"{minor}.{int(patch) + 1}"):
            qlmcp = fake_qlmcp(self.dir, release)
            self.assertEqual(recorder.checked_qlmcp(qlmcp), qlmcp, release)


class StartTests(unittest.TestCase):
    """The proxy and server hold fixed ports, so a start that fails must not leave them running."""

    def test_a_demo_that_never_answers_stops_what_it_started(self):
        work = Path(tempfile.mkdtemp())
        self.addCleanup(lambda: __import__("shutil").rmtree(work, ignore_errors=True))
        binary = work / "codeql-abom"
        binary.write_text("#!/bin/sh\nexec sleep 60\n")
        binary.chmod(0o755)

        def never(what, *_):
            recorder.die(f"{what} never came")

        saved = recorder.WORK, recorder.wait_until
        recorder.WORK, recorder.wait_until = work, never
        self.addCleanup(lambda: setattr(recorder, "WORK", saved[0]) or setattr(recorder, "wait_until", saved[1]))
        demo = recorder.Demo(sessions=False, from_history=False)
        self.addCleanup(lambda: [p.kill() for p, _ in demo.processes if p.poll() is None])

        with self.assertRaises(SystemExit):
            demo.start(binary, "codeql", None, None)
        self.assertTrue(demo.processes, "the server was never spawned")
        self.assertEqual([p.args[0] for p, _ in demo.processes if p.poll() is None], [])


if __name__ == "__main__":
    unittest.main()
