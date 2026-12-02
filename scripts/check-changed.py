#!/usr/bin/env python3
"""Chooses what `make check` runs from what changed against main, and runs it as `make verify` does.

A change is every file that differs from the merge base with main, committed or not, and every
untracked file git does not ignore. Each file names the checks that can see it: Go code its package
and everything that imports it, the interface its component tests, the chart its renders. A file
nothing here can place runs `make verify` whole, so a selection can only ever be too wide.
"""

import os
import subprocess
import sys
from dataclasses import dataclass, field

VERIFY_GROUPS = os.path.join(os.path.dirname(os.path.abspath(__file__)), "verify.groups")


def verify_groups(path=VERIFY_GROUPS):
    """The groups `make verify` runs, in its order, each with its targets."""
    groups = {}
    with open(path) as f:
        for line in f:
            if line[:1].isalpha():
                name, targets = line.strip().split(":", 1)
                groups[name] = targets.split(",")
    return groups


# Order is verify's: the longest group starts first, and a group's checks run in its order.
GROUPS = list(verify_groups())
CHECKS = verify_groups()["checks"]

# A change to any of these reaches every check.
EVERYTHING = {"Makefile", "go.mod", "go.sum", ".codeql-version", "scripts/verify.groups"}
EVERYTHING_UNDER = ("testdata/",)
# What signing in in a browser depends on: the access package, the test identity provider and the suite.
SIGN_IN = ("internal/access/", "infra/tests/oidc-issuer/", "ui/tests/e2e/signin/", "ui/tests/e2e/playwright.signin.config.mjs")

# Documentation a check reads: check-versions holds the agent's image to the Copilot CLI this page
# installs, so it is checked before the rest of the documentation is passed over.
VERSIONED_DOCS = ("docs/demo.md",)
# Read by people, and by no check.
UNCHECKED = {"LICENSE", "NOTICE", "CODEOWNERS", ".gitattributes", ".gitignore"}
UNCHECKED_UNDER = ("docs/", "plans/", ".github/skills/", ".github/instructions/", ".github/agents/",
                   ".github/codeql/")

# Files Go tests read without importing them: a change to one runs the tests of each package named.
READ_BY_TESTS = {
    "infra/k8s/helm/codeql-abom/dashboards/": ("internal/telemetry", "cmd/abom-sim"),
    "infra/k8s/helm/codeql-abom/templates/monitoring.yaml": ("internal/telemetry", "cmd/abom-sim"),
    "infra/k8s/helm/codeql-abom/values.yaml": ("internal/egress", "internal/telemetry"),
    "infra/k8s/eks/values.yaml": ("internal/telemetry",),
    "infra/k8s/helm/abom-sim/values.yaml": ("internal/telemetry",),
    "infra/tests/kind/values.yaml": ("internal/telemetry",),
    "infra/tests/kind/simulator/values.yaml": ("internal/telemetry",),
    "infra/tests/kind/monitoring/values.yaml": ("internal/telemetry",),
    "infra/tests/kind/stress.sh": ("internal/telemetry",),
    "infra/tests/kind/profiles/": ("internal/synthetic",),
}
# The series guard reads every metric the code declares, and every series abom-sim's report asks for,
# from the Go source beneath these, tests aside: a change to any of it runs the guard.
SERIES_GUARD = "internal/telemetry"
SERIES_SOURCE = ("internal/", "cmd/")
# The scripts shellcheck reads.
SHELL_SCRIPTS = ("scripts/", ".github/actions/", "infra/tests/kind/")
# The values files check-chart renders the charts with, and the profile it gives the simulator's.
CHART_VALUES = ("infra/tests/kind/values.yaml", "infra/tests/kind/simulator/values.yaml",
                "infra/tests/kind/monitoring/values.yaml", "infra/tests/kind/profiles/ten-organizations.json")

STORE = "/internal/store"


@dataclass
class Plan:
    groups: dict = field(default_factory=dict)
    packages: list = field(default_factory=list)

    def add(self, group, *targets):
        have = self.groups.setdefault(group, [])
        have.extend(t for t in targets if t not in have)

    def specs(self):
        out = []
        for group in GROUPS:
            if group not in self.groups:
                continue
            targets = self.groups[group]
            if group == "checks":
                unknown = [t for t in targets if t not in CHECKS]
                if unknown:
                    raise ValueError(f"make verify runs no check named {unknown}")
                targets = [t for t in CHECKS if t in targets]
            out.append(group + ":" + ",".join(targets))
        return out


def package_of(path, dirs):
    """The Go package whose directory holds path, or its testdata; None when no package does."""
    d = os.path.dirname(path)
    while d:
        if d in dirs:
            return dirs[d]
        d = os.path.dirname(d)
    return None


def plan(changed, packages, dirs):
    """What to run for the changed paths, or None for everything.

    packages maps each Go package to the packages its code and tests import, transitively; dirs
    maps a package's directory, relative to the repository, to the package.
    """
    p = Plan()
    touched, read = set(), set()
    for path in changed:
        top = path.split("/", 1)[0]
        if path in EVERYTHING or path.startswith(EVERYTHING_UNDER):
            return None
        if path in VERSIONED_DOCS:
            p.add("checks", "check-versions")
            continue
        if path in UNCHECKED or path.startswith(UNCHECKED_UNDER) or path.endswith(".md"):
            continue
        for prefix, readers in READ_BY_TESTS.items():
            if path.startswith(prefix):
                if any(d not in dirs for d in readers):
                    return None
                read.update(dirs[d] for d in readers)
        if path.startswith(SERIES_SOURCE) and path.endswith(".go") and not path.endswith("_test.go"):
            if SERIES_GUARD not in dirs:
                return None
            read.add(dirs[SERIES_GUARD])
        if path.endswith(".sh") and path.startswith(SHELL_SCRIPTS):
            p.add("checks", "shellcheck")
        if path in CHART_VALUES:
            p.add("checks", "chart")
            continue
        if path.endswith(".go") or top in ("cmd", "internal"):
            pkg = package_of(path, dirs)
            if pkg is None:
                return None
            touched.add(pkg)
            p.add("checks", "check-corrupt", "fmt", "vet", "lint")
            if path.startswith(SIGN_IN):
                p.add("interface", "e2e-signin")
        elif path.startswith(SIGN_IN):
            p.add("interface", "e2e-signin")
            p.add("checks", "js")
        elif path.startswith("ui/tests/e2e/"):
            p.add("checks", "js")
        elif path.startswith(("ui/wwwroot/js/", "ui/tools/")):
            p.add("checks", "js", "style")
        elif path.startswith("ui/wwwroot/css/"):
            p.add("checks", "style")
        elif top == "ui":
            p.add("interface", "ui-test")
            p.add("checks", "style")
        elif top == "ql" or path == "codeql-workspace.yml":
            p.add("ql", "ql")
            if path.endswith(("codeql-pack.yml", "codeql-pack.lock.yml", ".qls")) or path == "codeql-workspace.yml":
                p.add("checks", "check-versions", "check-release-version")
        elif path.startswith("infra/k8s/") or path in ("scripts/check-chart.sh", "scripts/setup-helm.sh"):
            p.add("checks", "chart")
        elif path.startswith("infra/qlaas-repo-template/"):
            p.add("checks", "check-versions", "workflows")
        elif path.startswith("infra/docker/") or path == ".dockerignore":
            p.add("checks", "check-versions")
        elif path in ("scripts/check-versions.sh", "scripts/check-release-version.sh", "scripts/release-version.sh",
                      "scripts/upgrade-packs.sh", "scripts/update-release-version.sh"):
            p.add("checks", "check-versions", "check-release-version")
        elif path in ("scripts/check-workflows.sh", ".github/actionlint.yaml"):
            p.add("checks", "workflows")
        elif path.startswith("infra/tests/kind/"):
            # Every image it runs is pinned, which check-versions holds it to.
            p.add("checks", "check-versions")
        elif top in ("scripts", ".devcontainer"):
            p.add("checks", "script-test")
        elif path.startswith((".github/workflows/", ".github/actions/")):
            p.add("checks", "pins", "workflows")
        elif path in (".github/dependabot.yml", ".github/dependency-review-config.yml"):
            continue
        elif path == ".golangci.yml":
            p.add("checks", "lint")
        elif path == ".node-version":
            p.add("checks", "js")
        else:
            return None
    if touched or read:
        p.packages = sorted(pkg for pkg, deps in packages.items() if pkg in touched or deps & touched or pkg in read)
        p.add("go", "go-test")
        if any(pkg.endswith(STORE) for pkg in p.packages):
            p.add("postgres", "test-postgres")
    if p.groups:
        p.add("checks", "check-versions")
    return p


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def changed_since(base):
    names = set(git("diff", "--name-only", "--no-renames", base).split())
    names |= set(git("ls-files", "--others", "--exclude-standard").split())
    return sorted(names)


def merge_base():
    for ref in (os.environ.get("ABOM_CHECK_BASE"), "main", "origin/main"):
        if not ref:
            continue
        try:
            return git("merge-base", "HEAD", ref).strip(), ref
        except subprocess.CalledProcessError:
            continue
    return None, None


def go_packages():
    """Each package with what it and its tests import, transitively, and each package's directory."""
    # Resolved, as go list resolves them: /tmp is /private/tmp on macOS.
    root = os.path.realpath(os.getcwd())
    out = subprocess.run(["go", "list", "-test", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{join .Deps \" \"}}", "./..."],
                         check=True, capture_output=True, text=True).stdout
    packages, dirs = {}, {}
    for line in out.splitlines():
        path, directory, deps = (line.split("\t") + ["", ""])[:3]
        base = path.split(" ", 1)[0]
        if base.endswith(".test"):
            base = base[: -len(".test")]
        base = base.removesuffix("_test")
        packages.setdefault(base, set()).update(deps.split())
        if " " not in path and not path.endswith(".test"):
            dirs[os.path.relpath(os.path.realpath(directory), root)] = base
    return packages, dirs


def main(argv):
    # --plan says what would run, and runs nothing.
    only_plan = "--plan" in argv
    os.chdir(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
    # The make on PATH, never one an environment variable names: this execs it.
    make = "make"
    base, ref = merge_base()
    if base is None:
        print("check: no merge base with main, so everything runs", flush=True)
        return 0 if only_plan else os.execvp(make, [make, "verify"])
    changed = changed_since(base)
    if not changed:
        print(f"check: nothing differs from {ref} ({base[:12]})")
        return 0
    packages, dirs = go_packages()
    chosen = plan(changed, packages, dirs)
    if chosen is None:
        print(f"check: {len(changed)} files differ from {ref}, and one reaches every check, so everything runs",
              flush=True)
        return 0 if only_plan else os.execvp(make, [make, "verify"])
    if not chosen.groups:
        print(f"check: {len(changed)} files differ from {ref}, and no check reads any of them")
        return 0
    print(f"check: {len(changed)} files differ from {ref} ({base[:12]})")
    if chosen.packages:
        print(f"check: {len(chosen.packages)} Go packages: those changed and everything that imports them")
    print("check: the browser suite runs only in make verify", flush=True)
    if only_plan:
        print("\n".join(["check: " + spec for spec in chosen.specs()] + ["  " + pkg for pkg in chosen.packages]))
        return 0
    env = dict(os.environ, ABOM_GO_PACKAGES=" ".join(chosen.packages),
               ABOM_VERIFY_LOGS=os.path.join(os.environ.get("ABOM_TMP", ".abom"), "check"))
    return os.execvpe("scripts/verify.sh", ["scripts/verify.sh", *chosen.specs()], env)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
