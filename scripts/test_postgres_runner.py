import importlib.util
import io
import os
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch


SPEC = importlib.util.spec_from_file_location(
    "postgres_runner", Path(__file__).with_name("with-postgres.py"))
runner = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(runner)


class DockerRunnerTests(unittest.TestCase):
    def test_missing_daemon_never_runs_the_suite(self):
        with patch.object(runner.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "docker")):
            with self.assertRaisesRegex(RuntimeError, "running Docker daemon"):
                runner.run([(None, ["go", "test", "./internal/store/..."])])

    def test_suite_gets_loopback_database_and_only_its_container_is_removed(self):
        calls = []

        def execute(args, **kwargs):
            calls.append((args, kwargs))
            if args[:2] == ["docker", "run"]:
                return subprocess.CompletedProcess(args, 0, stdout="abc123\n")
            if args[:2] == ["docker", "port"]:
                return subprocess.CompletedProcess(args, 0, stdout="127.0.0.1:54321\n")
            if args[0] == "contract-suite":
                dsn = kwargs["env"]["ABOM_TEST_POSTGRES_DSN"]
                self.assertEqual(kwargs["env"]["ABOM_TEST_POSTGRES_CONTAINER"], "abc123")
                self.assertRegex(dsn, r"^postgresql://abom_test:[a-f0-9]+@127\.0\.0\.1:54321/abom_test\?sslmode=disable$")
                return subprocess.CompletedProcess(args, 7)
            return subprocess.CompletedProcess(args, 0, stdout="")

        with patch.object(runner.subprocess, "run", side_effect=execute):
            result = runner.run([(None, ["contract-suite", "--one"])])
        self.assertEqual(result, 7)
        run = next(args for args, _ in calls if args[:2] == ["docker", "run"])
        self.assertIn("127.0.0.1::5432", run)
        self.assertIn("/var/lib/postgresql/data", run)
        self.assertIn("@sha256:", run[-1])
        self.assertEqual(calls[-1][0], ["docker", "rm", "--force", "--volumes", "abc123"])
        suite = next(args for args, _ in calls if args[0] == "contract-suite")
        self.assertEqual(suite, ["contract-suite", "--one"])

    def test_failed_readiness_removes_the_container_and_never_runs_the_suite(self):
        calls = []

        def execute(args, **kwargs):
            calls.append(args)
            if args[:2] == ["docker", "run"]:
                return subprocess.CompletedProcess(args, 0, stdout="abc123\n")
            if args[:2] == ["docker", "exec"]:
                return subprocess.CompletedProcess(args, 1)
            return subprocess.CompletedProcess(args, 0, stdout="")

        with patch.object(runner.subprocess, "run", side_effect=execute), \
                patch.object(runner.time, "sleep"), patch.object(runner, "READY_ATTEMPTS", 2):
            with self.assertRaisesRegex(RuntimeError, "did not become ready"):
                runner.run([(None, ["contract-suite"])])
        self.assertNotIn(["contract-suite"], calls)
        self.assertEqual(calls[-1], ["docker", "rm", "--force", "--volumes", "abc123"])

    def test_socket_only_initialization_is_not_ready_for_the_suite(self):
        for becomes_ready in (True, False):
            with self.subTest(tcp_becomes_ready=becomes_ready):
                calls = []
                listening = False

                def execute(args, **kwargs):
                    calls.append(args)
                    if args[:2] == ["docker", "run"]:
                        return subprocess.CompletedProcess(args, 0, stdout="abc123\n")
                    if args[:4] == ["docker", "exec", "abc123", "pg_isready"]:
                        tcp = "--host" in args and args[args.index("--host") + 1] == "127.0.0.1"
                        return subprocess.CompletedProcess(args, 0 if listening or not tcp else 2)
                    if args[:2] == ["docker", "port"]:
                        return subprocess.CompletedProcess(args, 0, stdout="127.0.0.1:54321\n")
                    if args[0] == "contract-suite":
                        self.assertTrue(listening, "contracts started against the initialization server")
                    return subprocess.CompletedProcess(args, 0, stdout="")

                def finish_initialization(_seconds):
                    nonlocal listening
                    listening = becomes_ready

                with patch.object(runner.subprocess, "run", side_effect=execute), \
                        patch.object(runner.time, "sleep", side_effect=finish_initialization), \
                        patch.object(runner, "READY_ATTEMPTS", 2):
                    if becomes_ready:
                        self.assertEqual(runner.run([(None, ["contract-suite"])]), 0)
                    else:
                        with self.assertRaisesRegex(RuntimeError, "did not become ready"):
                            runner.run([(None, ["contract-suite"])])
                        self.assertNotIn(["contract-suite"], calls)

                probes = [args for args in calls if "pg_isready" in args]
                self.assertEqual(len(probes), 2)
                for args in probes:
                    self.assertEqual(args[args.index("--port") + 1], "5432")
                self.assertEqual(calls[-1], ["docker", "rm", "--force", "--volumes", "abc123"])

    def test_an_existing_database_target_is_not_replaced(self):
        with patch.dict(os.environ, {"ABOM_TEST_POSTGRES_DSN": "postgresql://existing"}), \
                patch.object(runner.subprocess, "run") as execute:
            with self.assertRaisesRegex(RuntimeError, "already set"):
                runner.run([(None, ["contract-suite"])])
            execute.assert_not_called()

    def test_a_timed_out_launch_removes_only_its_generated_container_name(self):
        calls = []

        def execute(args, **kwargs):
            calls.append(args)
            if args[:2] == ["docker", "run"]:
                raise subprocess.TimeoutExpired(args, 180)
            return subprocess.CompletedProcess(args, 0)

        with patch.object(runner.subprocess, "run", side_effect=execute):
            with self.assertRaises(subprocess.TimeoutExpired):
                runner.run([(None, ["contract-suite"])])
        launch = next(args for args in calls if args[:2] == ["docker", "run"])
        name = launch[launch.index("--name") + 1]
        self.assertTrue(name.startswith("abom-store-test-"))
        self.assertEqual(calls[-1], ["docker", "rm", "--force", "--volumes", name])

    def test_cleanup_failure_is_not_reported_as_a_success(self):
        def execute(args, **kwargs):
            if args[:2] == ["docker", "run"]:
                return subprocess.CompletedProcess(args, 0, stdout="abc123\n")
            if args[:2] == ["docker", "port"]:
                return subprocess.CompletedProcess(args, 0, stdout="127.0.0.1:54321\n")
            if args[:2] == ["docker", "rm"]:
                raise subprocess.CalledProcessError(1, args)
            return subprocess.CompletedProcess(args, 0, stdout="")

        with patch.object(runner.subprocess, "run", side_effect=execute), \
                patch("sys.stderr", new_callable=io.StringIO):
            with self.assertRaisesRegex(RuntimeError, "removing PostgreSQL test container"):
                runner.run([(None, ["contract-suite"])])


    def test_backend_test_is_every_suite_on_postgres(self):
        self.assertIs(runner.COMMANDS["test"], runner.COMMANDS["store"])
        self.assertEqual(runner.COMMANDS["store"], [("postgres", runner.run_suites)])
        self.assertEqual([target for target, _ in runner.SUITES],
                         ["./internal/serve", "./internal/store", "./internal/graph"])


class SuiteShardTests(unittest.TestCase):
    """Each PostgreSQL suite is one compile and several concurrent processes on one primary."""

    LISTED = {
        "internal/serve": ["TestReadPoolAnswers"],
        "internal/store": [f"TestStore{i:02d}" for i in range(10)] + ["BenchmarkIgnored", "ExampleIgnored"],
        "internal/graph": ["TestGraph00", "TestGraph01"],
    }

    def shard(self, shards, failing=None, listed=None, refuse_start=None, only=None):
        """Run the suites against fakes, keeping what they did on self for after a raise."""
        self.calls, self.launched, self.opened = [], [], []
        launched = self.launched

        def execute(args, **kwargs):
            self.calls.append((args, kwargs))
            if args[:2] == ["docker", "run"]:
                return subprocess.CompletedProcess(args, 0, stdout="abc123\n")
            if args[:2] == ["docker", "port"]:
                return subprocess.CompletedProcess(args, 0, stdout="127.0.0.1:54321\n")
            if len(args) > 1 and args[1] == "-test.list":
                names = next(names for package, names in self.LISTED.items() if kwargs["cwd"].endswith(package))
                return listed or subprocess.CompletedProcess(args, 0, stdout="\n".join(names) + "\nok\n")
            return subprocess.CompletedProcess(args, 0, stdout="")

        class Process:
            def __init__(self, args, **kwargs):
                if refuse_start is not None and len(launched) == refuse_start:
                    raise OSError("the shard could not start")
                launched.append(self)
                self.args, self.kwargs = args, kwargs
                self.code, self.killed = None, False

            def poll(self):
                return self.code

            def wait(self, timeout=None):
                run = self.args[self.args.index("-test.run") + 1]
                self.code = 3 if failing and failing in run else 0
                return self.code

            def kill(self):
                self.killed = True

        def tracked(*args, **kwargs):
            file = open(*args, **kwargs)
            self.opened.append(file)
            return file

        with patch.object(runner.subprocess, "run", side_effect=execute), \
                patch.object(runner.subprocess, "Popen", Process), \
                patch.object(runner, "open", tracked, create=True), \
                patch.dict(os.environ, {runner.SHARDS_ENV: str(shards)}), \
                patch("sys.stdout", new_callable=io.StringIO):
            return runner.run(runner.COMMANDS["store"], only=only)

    def scratch(self):
        """The directory the suites were compiled into, which must not outlive the run."""
        compiled = next(args for args, _ in self.calls if args[:3] == ["go", "test", "-c"])
        return os.path.dirname(compiled[compiled.index("-o") + 1])

    def ran(self, package):
        """The tests each process of package ran."""
        seen = []
        for process in self.launched:
            if process.kwargs["cwd"].endswith(package):
                run = process.args[process.args.index("-test.run") + 1]
                self.assertRegex(run, r"^\^\(.*\)\$$")
                seen += run[2:-2].split("|")
        return sorted(seen)

    def assert_cleaned_up(self):
        self.assertTrue(self.opened, "no shard log was opened, so nothing below was checked")
        self.assertTrue(all(file.closed for file in self.opened), "a shard log was left open")
        self.assertFalse(os.path.exists(self.scratch()), "the scratch directory outlived the run")
        self.assertEqual(self.calls[-1][0], ["docker", "rm", "--force", "--volumes", "abc123"])

    def test_each_suite_is_compiled_once_with_the_race_detector(self):
        self.assertEqual(self.shard(4), 0)
        compiles = [args for args, _ in self.calls if args[:3] == ["go", "test", "-c"]]
        self.assertEqual([args[-1] for args in compiles], [target for target, _ in runner.SUITES])
        for args in compiles:
            self.assertIn("-race", args)

    def test_each_suite_lists_only_its_own_tests(self):
        self.assertEqual(self.shard(4), 0)
        patterns = [args[2] for args, _ in self.calls if len(args) > 1 and args[1] == "-test.list"]
        self.assertEqual(patterns, [pattern for _, pattern in runner.SUITES])

    def test_every_test_runs_in_exactly_one_concurrent_shard(self):
        self.assertEqual(self.shard(4), 0)
        for process in self.launched:
            self.assertEqual(process.kwargs["env"][runner.BACKEND_ENV], "postgres")
            self.assertTrue(process.kwargs["env"][runner.DSN_ENV].startswith("postgresql://"))
            self.assertIn("-test.count=1", process.args)
        for package, names in self.LISTED.items():
            self.assertEqual(self.ran(package), [n for n in names if n.startswith("Test")])

    def test_more_shards_than_tests_starts_no_empty_process(self):
        self.assertEqual(self.shard(50), 0)
        self.assertEqual(len(self.launched), 1 + 10 + 2)

    def test_a_pattern_runs_only_the_tests_it_matches(self):
        self.assertEqual(self.shard(4, only="Store0[12]|Graph01"), 0)
        self.assertEqual(self.ran("internal/store"), ["TestStore01", "TestStore02"])
        self.assertEqual(self.ran("internal/graph"), ["TestGraph01"])
        self.assertEqual(self.ran("internal/serve"), [])

    # A pattern matching nothing would otherwise be reported as a pass.
    def test_a_pattern_matching_no_test_is_refused_rather_than_passed(self):
        with self.assertRaisesRegex(RuntimeError, "no test matches"):
            self.shard(4, only="NoSuchTest")
        self.assertEqual(self.launched, [])

    def test_a_failing_shard_fails_the_run_after_every_shard_reports(self):
        self.assertNotEqual(self.shard(4, failing="TestStore03"), 0)
        self.assertTrue(all(process.code is not None for process in self.launched))
        self.assertEqual(self.ran("internal/graph"), ["TestGraph00", "TestGraph01"])
        self.assert_cleaned_up()

    def test_a_passing_run_leaves_no_shard_log_open_or_scratch_behind(self):
        self.assertEqual(self.shard(4), 0)
        self.assert_cleaned_up()

    # Popen raising after the shard's log was opened leaked that log, and left the shards already
    # started running against a container the harness was about to remove.
    def test_a_shard_that_cannot_start_leaves_nothing_running_or_open(self):
        with self.assertRaisesRegex(OSError, "could not start"):
            self.shard(4, refuse_start=2)
        self.assertEqual(len(self.launched), 2)
        self.assertTrue(self.launched[1].killed, "a started shard outlived the run")
        self.assert_cleaned_up()

    # A raised CalledProcessError names the command, not what the binary printed about why.
    def test_a_listing_that_fails_says_what_the_test_binary_printed(self):
        refused = subprocess.CompletedProcess([], 2, stdout="", stderr="panic: the store would not open\n")
        with self.assertRaisesRegex(RuntimeError, "panic: the store would not open"):
            self.shard(4, listed=refused)
        self.assertEqual(self.launched, [])
        self.assertEqual(self.calls[-1][0], ["docker", "rm", "--force", "--volumes", "abc123"])

    # A suite that ran nothing would otherwise be reported as a pass.
    def test_a_listing_of_no_tests_is_refused_rather_than_passed(self):
        empty = subprocess.CompletedProcess([], 0, stdout="ok\n")
        with self.assertRaisesRegex(RuntimeError, "listed no tests"):
            self.shard(4, listed=empty)
        self.assertEqual(self.launched, [])


class ShardCountTests(unittest.TestCase):
    """ABOM_TEST_SHARDS chooses how many processes run each suite."""

    def count(self, value):
        with patch.dict(os.environ, {runner.SHARDS_ENV: value}):
            return runner.shard_count()

    def test_unset_or_empty_is_one_per_cpu_up_to_four(self):
        # On a 2-vCPU CI runner, 4 shards were slower than 2.
        for cpus, shards in [(None, 1), (1, 1), (2, 2), (16, 4)]:
            with self.subTest(cpus=cpus), patch.object(runner.os, "cpu_count", return_value=cpus), \
                    patch.dict(os.environ):
                os.environ.pop(runner.SHARDS_ENV, None)
                self.assertEqual(runner.shard_count(), shards)
                self.assertEqual(self.count(""), shards)

    def test_a_positive_integer_is_taken(self):
        self.assertEqual(self.count("1"), 1)
        self.assertEqual(self.count(" 6 "), 6)

    def test_anything_else_is_refused_by_name(self):
        for value in ["auto", "0", "-2", "4.0"]:
            with self.subTest(value=value):
                with self.assertRaises(RuntimeError) as refused:
                    self.count(value)
                self.assertIn(f"{runner.SHARDS_ENV} must be a positive integer, not {value!r}",
                              str(refused.exception))


if __name__ == "__main__":
    unittest.main()
