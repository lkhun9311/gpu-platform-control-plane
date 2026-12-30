#!/usr/bin/env python3
"""Breaks each rule of hack/check-component-gates.py and hack/vuln-scan.py on purpose and expects the finding.

A rule that reads the wrong key finds nothing and looks like a pass, so each one is shown the tree with one fault.
Run from anywhere: python3 -I -B hack/component-gates/selftest.py
"""
import importlib.util
import pathlib
import re
import sys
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

IGNORE = "hack/vuln-scan/trivyignore.yaml"
SSE = "services/billing/src/main/kotlin/Stream.kt"


def acceptances(*ids):
    """An ignore file of this test's own, so the cases do not depend on what is accepted today."""
    return gates.yaml.safe_dump({"vulnerabilities": [{"id": i, "statement": "absent", "expired_at": "2099-01-01"} for i in ids]})


class Rules(unittest.TestCase):
    """Each case hands the rules the real tree with one file changed in memory, so nothing is written."""

    def setUp(self):
        self.changed = {}

    def edit(self, path, old, new, count=1):
        text = self.changed.get(path) or (ROOT / path).read_text(encoding="utf-8")
        self.assertEqual(text.count(old), count, f"{path}: expected {count} of {old!r}")
        self.changed[path] = text.replace(old, new)

    def findings(self):
        return gates.check(gates.Tree(ROOT, self.changed))

    def expect(self, *needles):
        found = self.findings()
        self.assertTrue(any(all(n in line for n in needles) for line in found), f"no finding with {needles} in {found}")

    def test_the_tree_is_clean(self):
        self.assertEqual(self.findings(), [])

    def test_proto_dropped_from_billing(self):
        self.edit(".github/workflows/billing.yml", "      - services/control-api/src/main/proto/**\n", "", 2)
        self.expect("paths:", "billing.yml", "src/main/proto")

    def test_proto_filter_narrowed_to_one_level(self):
        self.edit(".github/workflows/billing.yml", "services/control-api/src/main/proto/**", "services/control-api/src/main/proto/*", 2)
        self.expect("paths:", "billing.yml", ".proto")

    def test_controller_files_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - internal/controller/*.go\n", "", 2)
        self.expect("paths:", "control-api.yml", "internal/controller/")

    def test_goldens_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - internal/controller/testdata/**\n", "", 2)
        self.expect("paths:", "control-api.yml", "internal/controller/testdata")

    def test_export_golden_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - internal/usage/**\n", "", 2)
        self.expect("paths:", "control-api.yml", "internal/usage")

    def test_collector_configuration_dropped_from_control_api(self):
        self.edit(".github/workflows/control-api.yml", "      - config/incident-logs/collector-config.yaml\n", "", 2)
        self.expect("paths:", "control-api.yml", "collector-config.yaml")

    def test_own_directory_narrowed(self):
        self.edit(".github/workflows/control-api.yml", "      - services/control-api/**\n", "      - services/control-api/src/**\n", 2)
        self.expect("paths:", "control-api.yml", "services/control-api/build.gradle")

    def test_gradle_input_dropped(self):
        self.edit("services/control-api/build.gradle", "    inputs.file('../../config/incident-logs/collector-config.yaml')\n", "")
        self.expect("inputs:", "collector-config.yaml", "RequestEvidenceTest")

    def test_billing_gradle_input_dropped(self):
        self.edit("services/billing/build.gradle", "    inputs.file('../../hack/eks-gitops-session.sh')\n", "")
        self.expect("inputs:", "eks-gitops-session.sh", "SessionRecordingTest")

    def test_new_outside_read_in_a_jvm_test(self):
        self.changed["services/billing/src/test/kotlin/NewTest.kt"] = 'val p = java.nio.file.Path.of("../../go.mod")\n'
        self.expect("paths:", "NewTest.kt", "OUTSIDE_READS")

    def test_a_listed_test_that_stopped_reading(self):
        self.changed["web/console/src/report-words.test.ts"] = "export {};\n"
        self.expect("paths:", "report-words.test.ts", "holds no path")

    def test_a_listed_file_that_is_gone(self):
        self.changed["internal/gateway/metrics.go"] = None
        self.expect("paths:", "metric-names.test.ts", "matches no file")

    def test_a_file_tree_narrowed_past_a_file_a_test_reads(self):
        self.edit("services/control-api/build.gradle", "inputs.files(fileTree('../../internal/controller/testdata'))",
                  "inputs.files(fileTree('../../internal/controller/testdata') { include 'inference-*.golden.json' })")
        self.expect("inputs:", "triton-pod-template.golden.json")

    def test_a_file_tree_that_excludes_a_file_a_test_reads(self):
        self.edit("services/control-api/build.gradle", "{ include '*.go' }", "{ exclude 'inference_engine*' }")
        self.expect("inputs:", "inference_engine.go")

    def test_an_input_in_a_form_the_check_does_not_read(self):
        tree = "inputs.files(fileTree('../../internal/controller/testdata'))"
        for written in (
            """inputs.files(fileTree("../../internal/controller/testdata") { include "inference-*.golden.json" })""",
            "inputs.files(fileTree('../../internal/controller/testdata') { include ['inference-*.golden.json'] })",
            "inputs.files(fileTree('../../internal/controller/testdata') { include '*.json'; exclude 'triton*' })",
            "inputs.files(fileTree('../../internal/controller/testdata') {\n        exclude 'triton*'\n    })",
            "inputs.dir('../../internal/controller/testdata')",
        ):
            with self.subTest(written):
                self.changed = {}
                self.edit("services/control-api/build.gradle", tree, written)
                self.expect("inputs:", "in a form this check does not read")

    def test_an_input_of_another_task(self):
        line = "    inputs.file('../../config/incident-logs/collector-config.yaml')\n"
        self.edit("services/control-api/build.gradle", line, "")
        self.edit("services/control-api/build.gradle", "tasks.named('bootJar') {\n", "tasks.named('bootJar') {\n" + line)
        self.expect("inputs:", "outside the test task", "collector-config.yaml")
        self.expect("inputs:", "does not declare", "collector-config.yaml")

    def test_a_gradle_input_taken_out_by_a_comment(self):
        line = "inputs.file('../../hack/eks-gitops-session.sh')"
        for commented in ("// " + line, "/* " + line + " */"):
            with self.subTest(commented):
                self.changed = {}
                self.edit("services/billing/build.gradle", line, commented)
                self.expect("inputs:", "eks-gitops-session.sh")

    def test_a_listed_test_names_one_more_file(self):
        for quote in "\"'`":
            with self.subTest(quote):
                self.changed = {}
                self.edit("web/console/src/report-words.test.ts", '"investigate.go"]', f'"investigate.go", {quote}../gateway/kvguard.go{quote}]')
                self.expect("paths:", "report-words.test.ts", "kvguard.go")

    def test_a_listed_test_names_a_file_of_another_directory(self):
        self.edit("web/console/src/report-words.test.ts", '"investigate.go"]', '"investigate.go", "kvguard.go"]')
        self.expect("paths:", "report-words.test.ts", "internal/gateway/kvguard.go")

    def test_compiled_protos_must_run_the_library_scan(self):
        self.edit(".github/workflows/jvm-gates.yml", "      - services/control-api/**\n",
                  "      - services/control-api/**\n      - '!services/control-api/src/main/proto/**'\n", 2)
        self.expect("paths:", "jvm-gates.yml", ".proto", "billing reads it")

    def test_a_push_only_exclusion(self):
        path = ".github/workflows/console.yml"
        doc = gates.Tree(ROOT).workflow("console.yml")
        doc["on"]["push"].pop("paths")
        doc["on"]["pull_request"].pop("paths")
        doc["on"]["push"]["paths-ignore"] = ["web/console/src/**"]
        self.changed[path] = gates.yaml.safe_dump(doc)
        self.expect("paths:", "console.yml", "different lists")
        self.expect("paths:", "console.yml", "web/console/src/")

    def test_metric_names_dropped_from_console(self):
        self.edit(".github/workflows/console.yml", "      - internal/gateway/metrics.go\n", "", 2)
        self.expect("paths:", "console.yml", "internal/gateway/metrics.go")

    def test_push_and_pull_request_differ(self):
        self.edit(".github/workflows/console.yml", "      - internal/incident/**\n  pull_request:", "  pull_request:")
        self.expect("paths:", "console.yml", "different lists")

    def test_new_outside_read_in_a_console_test(self):
        self.changed["web/console/src/new.test.ts"] = 'const p = process.cwd() + "/../../go.mod";\n'
        self.expect("paths:", "new.test.ts", "OUTSIDE_READS")

    def test_a_console_test_that_opens_a_file_by_a_relative_path(self):
        for source in ('import { readFileSync } from "node:fs";', "import fs from 'fs';", 'import text from "../../../go.mod?raw";'):
            with self.subTest(source):
                self.changed = {"web/console/src/new.test.ts": source + "\n"}
                self.expect("paths:", "new.test.ts", "OUTSIDE_READS")

    def test_a_listed_test_joins_the_path_of_a_file_with_a_listed_name(self):
        self.edit("web/console/src/api/metric-names.test.ts", '"internal", "gateway", "metrics.go");',
                  '"internal", "gateway", "metrics.go");\nconst OTHER = join(process.cwd(), "..", "..", "internal", "controller", "metrics.go");')
        self.expect("paths:", "metric-names.test.ts", "internal/controller/metrics.go")

    def test_service_change_must_run_the_lint(self):
        self.edit(".github/workflows/jvm-gates.yml", "      - services/billing/**\n", "", 2)
        self.expect("paths:", "jvm-gates.yml", "services/billing/")

    def test_accepted_list_change_must_run_the_scan(self):
        self.edit(".github/workflows/jvm-gates.yml", "      - hack/vuln-scan/**\n", "", 2)
        self.expect("paths:", "jvm-gates.yml", "hack/vuln-scan/")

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
        # Whatever commit the action is pinned to today, so an update of the pin does not fail this case.
        path = ".github/workflows/console.yml"
        text, swapped = re.subn(r"actions/setup-node@[0-9a-f]{40}", "actions/setup-node@v7", (ROOT / path).read_text(encoding="utf-8"))
        self.assertGreater(swapped, 0)
        self.changed[path] = text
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

    def test_runs_on_another_event(self):
        self.edit(".github/workflows/image-scan.yml", "  pull_request:\n", "  pull_request:\n  workflow_dispatch:\n")
        self.expect("shape:", "image-scan.yml", "nothing else")

    def test_an_accepted_feature_appears(self):
        self.changed[IGNORE] = acceptances("CVE-2026-47890", "CVE-2026-59313")
        self.changed[SSE] = "val e = SseEmitter()\n"
        self.expect("ignored:", "Stream.kt", "SseEmitter")

    def test_a_feature_may_return_once_its_acceptance_is_gone(self):
        self.changed[IGNORE] = acceptances("CVE-2026-47884")
        self.changed[SSE] = "val e = SseEmitter()\n"
        self.assertEqual(self.findings(), [])

    def test_one_of_two_acceptances_still_refuses_the_feature(self):
        self.changed[IGNORE] = acceptances("CVE-2026-59313")
        self.changed[SSE] = "val e = SseEmitter()\n"
        self.expect("ignored:", "Stream.kt", "CVE-2026-59313")

    def test_an_empty_acceptance_list_refuses_nothing(self):
        self.changed[IGNORE] = "vulnerabilities: []\n"
        self.changed[SSE] = "val e = SseEmitter()\n"
        self.assertEqual(self.findings(), [])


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
    DOC = {"scanned": [{"name": "a", "dockerfile": "Dockerfile", "context": ".", "artifact": "a", "why": "ships"}],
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

    def test_no_artifact(self):
        doc = {"scanned": [{"name": "a", "dockerfile": "Dockerfile", "context": ".", "why": "ships"}], "not_scanned": []}
        self.assertTrue(any("no artifact" in f for f in self.problems(doc, ["Dockerfile"])))

    def test_listed_twice(self):
        doc = {"scanned": self.DOC["scanned"], "not_scanned": [{"dockerfile": "Dockerfile", "why": "x"}]}
        self.assertTrue(any("listed twice" in f for f in self.problems(doc, ["Dockerfile"])))

    def test_the_real_list_matches_the_tree(self):
        self.assertEqual(scan.problems(scan.load(), scan.tracked_dockerfiles()), [])


class Verdict(unittest.TestCase):
    JAR = {"Class": "lang-pkgs", "Target": "Java", "Packages": [{"Name": "a", "FilePath": "app/billing.jar/BOOT-INF/lib/a.jar"}]}
    AGENT = {"Class": "lang-pkgs", "Target": "Java", "Packages": [{"Name": "o", "FilePath": "app/otel/agent.jar"}]}
    BASE = {"Class": "lang-pkgs", "Target": "usr/bin/pebble", "Packages": [{"Name": "stdlib"}]}
    BINARY = {"Class": "lang-pkgs", "Target": "manager", "Packages": [{"Name": "stdlib"}]}
    OS = {"Class": "os-pkgs", "Target": "image (debian 13)", "Packages": [{"Name": "tzdata"}]}
    VULN = {"Severity": "HIGH", "VulnerabilityID": "X-1", "PkgName": "a", "InstalledVersion": "1", "FixedVersion": "2"}

    def test_clean(self):
        self.assertEqual(scan.verdict({"Results": [self.OS, self.JAR]}, "t", "app/billing.jar"), 0)
        self.assertEqual(scan.verdict({"Results": [self.OS, self.BINARY]}, "t", "manager"), 0)

    def test_finding(self):
        self.assertEqual(scan.verdict({"Results": [dict(self.JAR, Vulnerabilities=[self.VULN])]}, "t", "app/billing.jar"), 1)

    def test_nothing_examined_is_not_clean(self):
        self.assertEqual(scan.verdict({"Results": []}, "t", "manager"), 1)
        self.assertEqual(scan.verdict({}, "t", "manager"), 1)
        self.assertEqual(scan.verdict({"Results": [dict(self.BINARY, Packages=[])]}, "t", "manager"), 1)

    def test_a_scan_that_saw_only_os_packages_is_not_clean(self):
        self.assertEqual(scan.verdict({"Results": [self.OS]}, "t", "manager"), 1)

    def test_libraries_of_the_base_or_the_agent_do_not_stand_for_the_service(self):
        self.assertEqual(scan.verdict({"Results": [self.OS, self.AGENT, self.BASE]}, "t", "app/billing.jar"), 1)

    def test_a_jar_with_a_longer_name_is_another_file(self):
        other = dict(self.JAR, Packages=[{"Name": "a", "FilePath": "app/billing.jar.bak/BOOT-INF/lib/a.jar"}])
        self.assertEqual(scan.verdict({"Results": [other]}, "t", "app/billing.jar"), 1)


if __name__ == "__main__":
    result = unittest.main(exit=False, verbosity=1).result
    # A run that executed nothing, or skipped a case, checked nothing.
    sys.exit(0 if result.wasSuccessful() and result.testsRun > 0 and not result.skipped else 1)
