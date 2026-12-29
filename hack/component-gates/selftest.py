#!/usr/bin/env python3
"""Breaks each rule of hack/check-component-gates.py and hack/vuln-scan.py on purpose and expects the finding.

A rule that reads the wrong key finds nothing and looks like a pass, so each one is shown a copy of the tree with one fault.
Run from anywhere: python3 -I -B hack/component-gates/selftest.py
"""
import importlib.util
import pathlib
import shutil
import sys
import tempfile
import unittest

HACK = pathlib.Path(__file__).resolve().parent.parent
ROOT = HACK.parent


def load(name, file):
    spec = importlib.util.spec_from_file_location(name, HACK / file)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


gates = load("component_gates", "check-component-gates.py")
scan = load("vuln_scan", "vuln-scan.py")

# What the rules read, copied so a fault never touches the working tree.
COPIED = [
    ".github/workflows",
    "services/control-api/README.md",
    "services/control-api/build.gradle",
    "services/control-api/src/main",
    "services/billing/README.md",
    "services/billing/build.gradle",
    "services/billing/src/main",
    "web/console/README.md",
    "web/console/src",
    "internal/gateway/metrics.go",
    "internal/incident",
]


class Rules(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.dir.name)
        for path in COPIED:
            src, dst = ROOT / path, self.root / path
            dst.parent.mkdir(parents=True, exist_ok=True)
            if src.is_dir():
                shutil.copytree(src, dst)
            else:
                shutil.copy(src, dst)

    def tearDown(self):
        self.dir.cleanup()

    def edit(self, path, old, new, count=1):
        file = self.root / path
        text = file.read_text(encoding="utf-8")
        self.assertEqual(text.count(old), count, f"{path}: expected {count} of {old!r}")
        file.write_text(text.replace(old, new), encoding="utf-8")

    def findings(self):
        return gates.check(gates.Tree(self.root))

    def expect(self, *needles):
        found = self.findings()
        self.assertTrue(any(all(n in line for n in needles) for line in found), f"no finding with {needles} in {found}")

    def test_the_copy_is_clean(self):
        self.assertEqual(self.findings(), [])

    def test_proto_dropped_from_billing(self):
        self.edit(".github/workflows/billing.yml", "      - services/control-api/src/main/proto/**\n", "", 2)
        self.expect("paths:", "billing.yml", "src/main/proto")

    def test_golden_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - internal/controller/testdata/**\n", "", 2)
        self.expect("paths:", "control-api.yml", "internal/controller/testdata")

    def test_export_golden_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - internal/usage/**\n", "", 2)
        self.expect("paths:", "control-api.yml", "internal/usage")

    def test_new_gradle_input_is_noticed(self):
        self.edit("services/billing/build.gradle", "    inputs.file('../../hack/eks-gitops-session.sh')\n",
                  "    inputs.file('../../hack/eks-gitops-session.sh')\n    inputs.file('../../internal/usage/export.go')\n")
        self.expect("paths:", "billing.yml", "internal/usage/export.go")

    def test_metric_names_dropped_from_console(self):
        self.edit(".github/workflows/console.yml", "      - internal/gateway/metrics.go\n", "", 2)
        self.expect("paths:", "console.yml", "internal/gateway/metrics.go")

    def test_push_and_pull_request_differ(self):
        self.edit(".github/workflows/console.yml", "      - internal/incident/**\n  pull_request:", "  pull_request:")
        self.expect("paths:", "console.yml", "different lists")

    def test_new_outside_read_in_a_console_test(self):
        (self.root / "web/console/src/new.test.ts").write_text('const p = process.cwd() + "/../../go.mod";\n', encoding="utf-8")
        self.expect("paths:", "new.test.ts", "CONSOLE_OUTSIDE_READS")

    def test_service_change_must_run_the_lint(self):
        self.edit(".github/workflows/jvm-gates.yml", "      - services/billing/**\n", "", 2)
        self.expect("paths:", "jvm-gates.yml", "services/billing/build.gradle")

    def test_readme_command_differs(self):
        self.edit("web/console/README.md", "`npm run lint`", "`npm run eslint`")
        self.expect("readme:", "web/console/README.md", "npm run lint")

    def test_workflow_command_changes(self):
        self.edit(".github/workflows/jvm-gates.yml", "./gradlew detekt --console=plain", "./gradlew detekt --console=plain --quiet")
        self.expect("readme:", "services/billing/README.md", "--quiet")

    def test_readme_names_another_service(self):
        self.edit("services/billing/README.md", "hack/vuln-scan.py jar services/billing", "hack/vuln-scan.py jar services/control-api")
        self.expect("readme:", "services/billing/README.md", "jar services/billing")

    def test_job_without_timeout(self):
        self.edit(".github/workflows/console.yml", "    timeout-minutes: 10\n", "", 4)
        self.expect("shape:", "console.yml", "timeout-minutes")

    def test_action_pinned_to_a_tag(self):
        self.edit(".github/workflows/console.yml", "actions/setup-node@8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce", "actions/setup-node@v7", 4)
        self.expect("shape:", "console.yml", "not pinned")

    def test_checkout_keeps_the_credential(self):
        self.edit(".github/workflows/image-scan.yml", "          persist-credentials: false\n", "          fetch-depth: 1\n", 2)
        self.expect("shape:", "image-scan.yml", "persist-credentials")

    def test_wider_permission(self):
        self.edit(".github/workflows/gate-wiring.yml", "      contents: read\n", "      contents: write\n")
        self.expect("shape:", "gate-wiring.yml", "contents: read")

    def test_runs_on_every_push(self):
        self.edit(".github/workflows/image-scan.yml", "  push:\n    branches: [dev, main]\n", "  push:\n")
        self.expect("shape:", "image-scan.yml", "dev and main")

    def test_runs_on_a_schedule(self):
        self.edit(".github/workflows/image-scan.yml", "  pull_request:\n", "  pull_request:\n  workflow_dispatch:\n")
        self.expect("shape:", "image-scan.yml", "nothing else")

    def test_an_accepted_feature_appears(self):
        (self.root / "services/billing/src/main/kotlin/Stream.kt").write_text("val e = SseEmitter()\n", encoding="utf-8")
        self.expect("ignored:", "Stream.kt", "SseEmitter")


class Globs(unittest.TestCase):
    def test_one_star_stops_at_a_slash(self):
        self.assertTrue(gates.matches(["hack/*.sh"], "hack/a.sh"))
        self.assertFalse(gates.matches(["hack/*.sh"], "hack/lib/a.sh"))

    def test_two_stars_cross_slashes(self):
        self.assertTrue(gates.matches(["services/billing/**"], "services/billing/src/main/A.kt"))
        self.assertTrue(gates.matches(["**/test_*.py"], "test_a.py"))
        self.assertTrue(gates.matches(["**/test_*.py"], "hack/x/test_a.py"))
        self.assertFalse(gates.matches(["services/billing/**"], "services/billing-old/A.kt"))

    def test_a_later_exclusion_wins(self):
        self.assertFalse(gates.matches(["docs/**", "!docs/a.md"], "docs/a.md"))
        self.assertTrue(gates.matches(["docs/**", "!docs/a.md"], "docs/b.md"))

    def test_a_dot_is_a_dot(self):
        self.assertFalse(gates.matches(["go.mod"], "goXmod"))


class ImageList(unittest.TestCase):
    DOC = {"scanned": [{"name": "a", "dockerfile": "Dockerfile", "context": ".", "why": "ships"}],
           "not_scanned": [{"dockerfile": "lab/Dockerfile", "why": "a lab"}]}

    def problems(self, doc, tracked):
        return scan.problems(doc, tracked, ROOT)

    def test_complete_list(self):
        self.assertEqual(self.problems(self.DOC, ["Dockerfile", "lab/Dockerfile"]), [])

    def test_new_dockerfile_without_a_decision(self):
        found = self.problems(self.DOC, ["Dockerfile", "lab/Dockerfile", "new/Dockerfile"])
        self.assertTrue(any("new/Dockerfile is tracked and not listed" in f for f in found), found)

    def test_listed_file_that_is_gone(self):
        found = self.problems(self.DOC, ["Dockerfile"])
        self.assertTrue(any("lab/Dockerfile is listed and not a tracked Dockerfile" in f for f in found), found)

    def test_no_reason(self):
        doc = {"scanned": self.DOC["scanned"], "not_scanned": [{"dockerfile": "lab/Dockerfile", "why": " "}]}
        found = self.problems(doc, ["Dockerfile", "lab/Dockerfile"])
        self.assertTrue(any("without a reason" in f for f in found), found)

    def test_listed_twice(self):
        doc = {"scanned": self.DOC["scanned"], "not_scanned": [{"dockerfile": "Dockerfile", "why": "x"}]}
        self.assertTrue(any("listed twice" in f for f in self.problems(doc, ["Dockerfile"])))

    def test_the_real_list_matches_the_tree(self):
        self.assertEqual(scan.problems(scan.load(), scan.tracked_dockerfiles()), [])


class Verdict(unittest.TestCase):
    PKG = {"Class": "lang-pkgs", "Target": "Java", "Packages": [{"Name": "a"}]}
    VULN = {"Severity": "HIGH", "VulnerabilityID": "X-1", "PkgName": "a", "InstalledVersion": "1", "FixedVersion": "2"}

    def test_clean(self):
        self.assertEqual(scan.verdict({"Results": [self.PKG]}, "t"), 0)

    def test_finding(self):
        self.assertEqual(scan.verdict({"Results": [dict(self.PKG, Vulnerabilities=[self.VULN])]}, "t"), 1)

    def test_nothing_examined_is_not_clean(self):
        self.assertEqual(scan.verdict({"Results": []}, "t"), 1)
        self.assertEqual(scan.verdict({}, "t"), 1)
        self.assertEqual(scan.verdict({"Results": [dict(self.PKG, Packages=[])]}, "t"), 1)

    def test_a_scan_that_saw_only_os_packages_is_not_clean(self):
        self.assertEqual(scan.verdict({"Results": [dict(self.PKG, Class="os-pkgs")]}, "t"), 1)


if __name__ == "__main__":
    result = unittest.main(exit=False, verbosity=1).result
    # A run that executed nothing, or skipped a case, checked nothing.
    sys.exit(0 if result.wasSuccessful() and result.testsRun > 0 and not result.skipped else 1)
