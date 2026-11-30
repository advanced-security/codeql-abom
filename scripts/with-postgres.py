#!/usr/bin/env python3
"""Provide a disposable PostgreSQL runtime on the caller's Docker daemon."""

import os
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time
import uuid


IMAGE = "postgres@sha256:f3bd19c606e442c3d7bdfa8002e03fe260a1023351e0ea4598032022b68dd6e3"
READY_ATTEMPTS = 60
DSN_ENV = "ABOM_TEST_POSTGRES_DSN"
CONTAINER_ENV = "ABOM_TEST_POSTGRES_CONTAINER"
BACKEND_ENV = "ABOM_TEST_STORE_BACKEND"
# How many processes run a suite at once; each test migrates its own schema, so they share one primary
# without seeing each other.
SHARDS_ENV = "ABOM_TEST_SHARDS"
# Never more shards than CPUs: on a 2-vCPU CI runner, 4 were slower than 2.
MAX_SHARDS = 4
PROBE = ["python3", "-c", """
import os, socket, struct, urllib.parse
url = urllib.parse.urlsplit(os.environ["ABOM_TEST_POSTGRES_DSN"])
with socket.create_connection((url.hostname, url.port), 5) as connection:
    connection.sendall(struct.pack("!II", 8, 80877103))
    assert connection.recv(1) in (b"S", b"N"), "not a PostgreSQL SSL response"
print("PostgreSQL answered its wire protocol; storage compatibility was not tested")
"""]


def shard_count():
    """How many processes run a suite: ABOM_TEST_SHARDS, or one per CPU up to MAX_SHARDS."""
    value = os.environ.get(SHARDS_ENV, "").strip()
    if not value:
        return min(MAX_SHARDS, os.cpu_count() or 1)
    try:
        shards = int(value)
    except ValueError:
        shards = 0
    if shards < 1:
        raise RuntimeError(f"{SHARDS_ENV} must be a positive integer, not {value!r}")
    return shards


# The packages whose tests run on PostgreSQL, and which of their tests: the read pool beside a held
# write is the one test outside the store and the graph that needs the server.
SUITES = [
    ("./internal/serve", "^TestReadPool"),
    ("./internal/store", "^Test"),
    ("./internal/graph", "^Test"),
]


def listed(binary, package, pattern, environment):
    """The tests binary would run for pattern, refusing a listing that failed."""
    found = subprocess.run([binary, "-test.list", pattern], cwd=package, env=environment,
                           check=False, capture_output=True, text=True, timeout=120)
    if found.returncode:
        output = ((found.stdout or "") + (found.stderr or "")).strip()
        raise RuntimeError(f"listing the {package} tests failed with exit {found.returncode}: {output}")
    return sorted(name for name in found.stdout.split() if name.startswith("Test"))


def run_suites(environment, only=None):
    """Run each suite as one compile and several concurrent processes, its tests matching only if given."""
    shards = shard_count()
    root = os.getcwd()
    with tempfile.TemporaryDirectory(prefix="abom-postgres-suites-") as scratch:
        selected = []
        for index, (target, pattern) in enumerate(SUITES):
            binary = os.path.join(scratch, f"suite-{index}.test")
            built = subprocess.run(["go", "test", "-c", "-race", "-o", binary, target],
                                   env=environment, check=False)
            if built.returncode:
                return built.returncode
            package = os.path.join(root, target)
            names = listed(binary, package, pattern, environment)
            if not names:
                raise RuntimeError(f"the {target} test binary listed no tests, so the suite would pass having run none")
            if only is not None:
                names = [name for name in names if re.search(only, name)]
            if names:
                selected.append((target, package, binary, names))
        if not selected:
            raise RuntimeError(f"no test matches {only!r}, so the run would pass having run none")
        failed = 0
        for target, package, binary, names in selected:
            failed = shard(target, package, binary, names, shards, scratch, environment) or failed
        return failed


def shard(target, package, binary, names, shards, scratch, environment):
    """Run names across concurrent processes of binary, reporting each process's output whole."""
    groups = [group for group in (names[i::shards] for i in range(shards)) if group]
    print(f"{target}: {len(names)} tests in {len(groups)} concurrent processes", flush=True)
    processes = []
    try:
        for index, group in enumerate(groups):
            path = os.path.join(scratch, f"{os.path.basename(binary)}-{index}.log")
            # The shard writes through its own copy of the descriptor, so this one closes at once.
            with open(path, "w") as log:
                process = subprocess.Popen(
                    [binary, "-test.run", "^(" + "|".join(group) + ")$", "-test.count=1", "-test.timeout=20m"],
                    cwd=package, env=environment, stdout=log, stderr=subprocess.STDOUT)
            processes.append((index, group, process, path))
        failed = 0
        for index, group, process, path in processes:
            code = process.wait()
            with open(path) as log:
                output = log.read()
            print(f"--- {target} shard {index + 1} of {len(groups)}: {len(group)} tests, exit {code}", flush=True)
            print(output, end="", flush=True)
            failed = failed or code
        return failed
    finally:
        # Interrupted: a shard still running would hold the container this run is about to remove.
        for _, _, process, _ in processes:
            if process.poll() is None:
                process.kill()
                process.wait()


STORE = [("postgres", run_suites)]
COMMANDS = {
    "probe": [(None, PROBE)],
    # Every suite that needs PostgreSQL, in concurrent shards.
    "store": STORE,
    "test": STORE,
}


def run(runs, only=None):
    if not runs:
        raise RuntimeError("a PostgreSQL test command is required")
    if os.environ.get(DSN_ENV):
        raise RuntimeError(f"{DSN_ENV} is already set; refusing to replace an existing database target")
    try:
        subprocess.run(["docker", "info"], check=True, capture_output=True, timeout=30)
    except (OSError, subprocess.SubprocessError) as error:
        raise RuntimeError("PostgreSQL tests need a running Docker daemon; no backend was tested") from error

    password = secrets.token_hex(24)
    environment = dict(os.environ, POSTGRES_PASSWORD=password)
    name = "abom-store-test-" + uuid.uuid4().hex
    launch = [
        "docker", "run", "--detach", "--name", name,
        "--label", "codeql-abom.test=store", "--memory", "2g",
        "--tmpfs", "/var/lib/postgresql/data",
        "--publish", "127.0.0.1::5432",
        "--env", "POSTGRES_USER=abom_test", "--env", "POSTGRES_DB=abom_test",
        "--env", "POSTGRES_PASSWORD", IMAGE,
    ]
    try:
        created = subprocess.run(
            launch, env=environment, check=True, capture_output=True, text=True, timeout=180)
    except (subprocess.TimeoutExpired, KeyboardInterrupt):
        remove(name)
        raise
    container = created.stdout.strip()
    if not re.fullmatch(r"[a-f0-9]+", container):
        remove(name)
        raise RuntimeError("Docker did not return a container ID for the PostgreSQL test instance")
    try:
        # The entrypoint's temporary Unix-socket server shuts down before the TCP service starts.
        for _ in range(READY_ATTEMPTS):
            ready = subprocess.run([
                "docker", "exec", container, "pg_isready",
                "--host", "127.0.0.1", "--port", "5432",
                "--username", "abom_test", "--dbname", "abom_test",
            ], capture_output=True, timeout=10)
            if ready.returncode == 0:
                break
            time.sleep(1)
        else:
            subprocess.run(["docker", "logs", container], check=False, timeout=10)
            raise RuntimeError("the PostgreSQL test container did not become ready")
        published = subprocess.run(
            ["docker", "port", container, "5432/tcp"],
            check=True, capture_output=True, text=True, timeout=10).stdout.strip()
        match = re.fullmatch(r"127\.0\.0\.1:([0-9]+)", published)
        if not match or not 0 < int(match[1]) < 65536:
            raise RuntimeError("Docker did not bind PostgreSQL to a single loopback port")
        dsn = f"postgresql://abom_test:{password}@{published}/abom_test?sslmode=disable"
        test_environment = dict(os.environ, **{DSN_ENV: dsn, CONTAINER_ENV: container})
        for backend, command in runs:
            environment = test_environment
            if backend:
                print(f"store tests: {backend}", flush=True)
                environment = dict(test_environment, **{BACKEND_ENV: backend})
            if callable(command):
                code = command(environment, only)
            else:
                code = subprocess.run(command, env=environment, check=False).returncode
            if code:
                return code
        return 0
    finally:
        remove(container)


def remove(container):
    try:
        subprocess.run(
            ["docker", "rm", "--force", "--volumes", container],
            check=True, capture_output=True, timeout=30)
    except (OSError, subprocess.SubprocessError) as error:
        raise RuntimeError(f"removing PostgreSQL test container {container} failed") from error


if __name__ == "__main__":
    def interrupt(_signum, _frame):
        raise KeyboardInterrupt
    signal.signal(signal.SIGTERM, interrupt)
    try:
        if len(sys.argv) not in (2, 3) or sys.argv[1] not in COMMANDS or (len(sys.argv) == 3 and sys.argv[1] == "probe"):
            raise RuntimeError("choose 'probe', or 'store' or 'test' with an optional test name pattern, "
                               "for PostgreSQL verification")
        sys.exit(run(COMMANDS[sys.argv[1]], only=sys.argv[2] if len(sys.argv) == 3 else None))
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        print(f"postgres-tests: {error}", file=sys.stderr)
        sys.exit(1)
    except KeyboardInterrupt:
        sys.exit(130)
