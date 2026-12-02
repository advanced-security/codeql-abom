import importlib.util
from pathlib import Path
import re
import subprocess
import unittest

SPEC = importlib.util.spec_from_file_location("check_changed", Path(__file__).with_name("check-changed.py"))
check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check)

M = "github.com/advanced-security/codeql-abom"
# failure is imported by expand and, through it, by serve; store by serve; authz by store.
PACKAGES = {
    M + "/internal/failure": set(),
    M + "/internal/authz": set(),
    M + "/internal/access": set(),
    M + "/internal/store": {M + "/internal/authz"},
    M + "/internal/expand": {M + "/internal/failure"},
    M + "/internal/serve": {M + "/internal/expand", M + "/internal/failure", M + "/internal/store", M + "/internal/authz"},
    M + "/cmd/codeql-abom": {M + "/internal/serve", M + "/internal/store", M + "/internal/authz"},
    M + "/internal/telemetry": set(),
    M + "/internal/synthetic": set(),
    M + "/internal/egress": {M + "/internal/telemetry"},
    M + "/cmd/abom-sim": {M + "/internal/synthetic"},
}
DIRS = {path.removeprefix(M + "/"): path for path in PACKAGES}


def chosen(*paths):
    return check.plan(list(paths), PACKAGES, DIRS)


class CheckChangedTest(unittest.TestCase):
    def test_a_go_change_runs_its_package_and_everything_that_imports_it(self):
        p = chosen("internal/failure/failure.go")
        # And the series guard, which reads every non-test Go file.
        self.assertEqual(p.packages, [M + "/internal/expand", M + "/internal/failure", M + "/internal/serve",
                                      M + "/internal/telemetry"])
        self.assertEqual(p.specs(), ["go:go-test", "checks:check-corrupt,check-versions,fmt,vet,lint"])

    def test_a_file_a_package_reads_is_a_change_to_that_package(self):
        self.assertEqual(chosen("internal/expand/testdata/case/workflow.yml").packages,
                         [M + "/internal/expand", M + "/internal/serve"])

    def test_the_store_on_postgresql_runs_when_anything_it_imports_changed(self):
        self.assertIn("postgres", chosen("internal/authz/key.go").groups)
        self.assertNotIn("postgres", chosen("internal/failure/failure.go").groups)

    def test_the_interface_runs_its_component_tests_and_style(self):
        self.assertEqual(chosen("ui/Pages/Settings.razor").specs(), ["interface:ui-test", "checks:check-versions,style"])
        self.assertEqual(chosen("ui/wwwroot/css/app.css").specs(), ["checks:check-versions,style"])
        self.assertEqual(chosen("ui/wwwroot/js/graph.js").specs(), ["checks:check-versions,js,style"])

    def test_each_kind_of_file_reaches_the_check_that_reads_it(self):
        for path, spec in {
            "ql/actions/lib/abom/actions/LockCoverage.qll": "ql:ql",
            "infra/k8s/helm/codeql-abom/values.yaml": "checks:check-versions,chart",
            "infra/tests/kind/values.yaml": "checks:check-versions,chart",
            "infra/tests/kind/simulator/values.yaml": "checks:check-versions,chart",
            "infra/k8s/helm/abom-sim/templates/deployment.yaml": "checks:check-versions,chart",
            "infra/k8s/helm/abom-sim/values.yaml": "checks:check-versions,chart",
            # check-chart gives it to the simulator's chart, as stress.sh does.
            "infra/tests/kind/profiles/ten-organizations.json": "checks:check-versions,chart",
            "infra/tests/kind/deps.yaml": "checks:check-versions",
            "infra/tests/kind/up.sh": "checks:check-versions,shellcheck",
            "scripts/verify.sh": "checks:check-versions,shellcheck,script-test",
            ".github/workflows/self-audit.yml": "checks:check-versions,pins,workflows",
            ".github/actions/setup-codeql/action.yml": "checks:check-versions,pins,workflows",
            ".github/actions/setup-codeql/install.sh": "checks:check-versions,pins,workflows,shellcheck",
            ".github/actionlint.yaml": "checks:check-versions,workflows",
            "infra/qlaas-repo-template/workflows/test.yml": "checks:check-versions,workflows",
            "scripts/check-workflows.sh": "checks:check-versions,workflows,shellcheck",
            "scripts/with-postgres.py": "checks:check-versions,script-test",
            "infra/docker/Dockerfile": "checks:check-versions",
            # check-versions holds the agent's image to the Copilot CLI this page installs.
            "docs/demo.md": "checks:check-versions",
        }.items():
            self.assertIn(spec, chosen(path).specs(), path)

    def test_signing_in_runs_the_browser_suite_with_sign_in_on(self):
        for path in ("ui/tests/e2e/signin/signin.spec.mjs", "ui/tests/e2e/playwright.signin.config.mjs",
                     "internal/access/access.go"):
            self.assertIn("e2e-signin", chosen(path).groups.get("interface", []), path)
        self.assertNotIn("interface", chosen("ui/tests/e2e/specs/tips.spec.mjs").groups)

    # The series guard and the knee's test read the dashboards and the chart's rules, the egress test
    # the hosts the chart's values admit, the monitoring guard every values file, and the generator's
    # test the profiles a stress run draws from: none of them imports what it reads.
    def test_a_file_a_test_reads_runs_that_test(self):
        for path, readers in {
            "infra/k8s/helm/codeql-abom/dashboards/abom-change-flow.json": [M + "/cmd/abom-sim", M + "/internal/telemetry"],
            "infra/k8s/helm/codeql-abom/templates/monitoring.yaml": [M + "/cmd/abom-sim", M + "/internal/telemetry"],
            "infra/k8s/helm/codeql-abom/values.yaml": [M + "/internal/egress", M + "/internal/telemetry"],
            "infra/k8s/eks/values.yaml": [M + "/internal/telemetry"],
            "infra/k8s/helm/abom-sim/values.yaml": [M + "/internal/telemetry"],
            "infra/tests/kind/values.yaml": [M + "/internal/telemetry"],
            "infra/tests/kind/simulator/values.yaml": [M + "/internal/telemetry"],
            "infra/tests/kind/monitoring/values.yaml": [M + "/internal/telemetry"],
            "infra/tests/kind/stress.sh": [M + "/internal/telemetry"],
            "infra/tests/kind/profiles/ten-organizations.json": [M + "/internal/synthetic"],
        }.items():
            p = chosen(path)
            self.assertEqual(p.packages, readers, path)
            self.assertIn("go:go-test", p.specs(), path)

    # The series guard reads the series the code declares and abom-sim's report reads from the Go source
    # itself: a change to any of it runs the guard, and a change to a test, which the guard skips, does not.
    def test_a_change_to_what_declares_or_reads_a_series_runs_the_series_guard(self):
        for path in ("internal/serve/coveragemetrics.go", "cmd/abom-sim/report.go", "internal/failure/failure.go"):
            self.assertIn(M + "/internal/telemetry", chosen(path).packages, path)
        for path in ("internal/serve/coveragemetrics_test.go", "ui/Pages/Settings.razor"):
            self.assertNotIn(M + "/internal/telemetry", chosen(path).packages, path)

    def test_what_only_people_read_runs_nothing(self):
        p = chosen("docs/architecture.md", "plans/next.md", ".github/skills/x/SKILL.md", "infra/tests/kind/README.md")
        self.assertEqual(p.groups, {})

    # A check verify does not run would be dropped from what make check runs, and read as passing.
    def test_every_check_a_change_chooses_is_one_make_verify_runs(self):
        root = Path(__file__).resolve().parent.parent
        paths = [str(f.relative_to(root)) for top in ("scripts", "infra", ".github", "ui/tests/e2e/specs", "ql/actions/lib")
                 for f in (root / top).rglob("*") if f.is_file() and "node_modules" not in f.parts]
        for path in paths:
            p = chosen(path)
            if p is not None:
                p.specs()

    def test_make_verify_runs_the_groups_make_check_chooses_from(self):
        root = Path(__file__).resolve().parent.parent
        groups = check.verify_groups()
        self.assertEqual(check.GROUPS[-1], "checks")
        ran = subprocess.run(["make", "-n", "--no-print-directory", "verify"], cwd=root, capture_output=True, text=True,
                             check=True).stdout
        self.assertIn("scripts/verify.sh " + " ".join(f"{g}:{','.join(t)}" for g, t in groups.items()), ran)
        targets = set(re.findall(r"^([a-z][a-z0-9-]*):", (root / "Makefile").read_text(), re.M))
        for group, names in groups.items():
            self.assertLessEqual(set(names), targets, group)

    # Wider is the only safe way to be wrong.
    def test_what_reaches_everything_or_cannot_be_placed_runs_everything(self):
        for path in ["Makefile", "go.mod", ".codeql-version", "testdata/corpus/x.json", "somewhere/new.txt",
                     "internal/gone/removed.go"]:
            self.assertIsNone(chosen("internal/failure/failure.go", path), path)


if __name__ == "__main__":
    unittest.main()
