#!/usr/bin/env python3
"""Scans the production images and the JVM services' jars for known vulnerabilities, and fails on a fixable HIGH or CRITICAL one.

  vuln-scan.py list          the scanned images as the JSON a workflow matrix reads
  vuln-scan.py check         every tracked Dockerfile is either scanned or listed with the reason it is not
  vuln-scan.py image NAME    builds one image of hack/vuln-scan/images.json and scans it
  vuln-scan.py jar DIR       builds the service's jar with ./gradlew bootJar and scans the libraries inside it

Trivy runs from the image images.json pins by digest, so nothing is installed.
An unfixed finding is left out, because a rebuild cannot act on it and a gate that cannot be cleared gets ignored.
A scan that listed no library of the jar or of the image's own binary exits 1 too: an unreadable file and a clean one would otherwise print the same.
hack/vuln-scan/trivyignore.yaml holds the findings accepted for now, each with a reason and a date it expires on.
"""
import json
import os
import pathlib
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
LIST = ROOT / "hack" / "vuln-scan" / "images.json"
IGNORE = ROOT / "hack" / "vuln-scan" / "trivyignore.yaml"
SEVERITY = "CRITICAL,HIGH"


def load(path=LIST):
    doc = json.loads(pathlib.Path(path).read_text(encoding="utf-8"))
    if "@sha256:" not in doc["trivy_image"]:
        sys.exit(f"{path}: trivy_image is not pinned by digest")
    return doc


def tracked_dockerfiles(root=ROOT):
    out = subprocess.run(["git", "ls-files"], cwd=root, check=True, capture_output=True, text=True).stdout
    return sorted(f for f in out.splitlines() if f.rsplit("/", 1)[-1].startswith("Dockerfile"))


def problems(doc, tracked, root=ROOT):
    """What is wrong with the list, as lines; an empty answer means every Dockerfile has a decision."""
    found = []
    seen = {}
    for kind in ("scanned", "not_scanned"):
        for entry in doc[kind]:
            path = entry["dockerfile"]
            if path in seen:
                found.append(f"{path} is listed twice")
            seen[path] = kind
            if not entry.get("why", "").strip():
                found.append(f"{path} is listed without a reason")
    for path in tracked:
        if path not in seen:
            found.append(f"{path} is tracked and not listed: add it to scanned, or to not_scanned with the reason")
    for path in seen:
        if path not in tracked:
            found.append(f"{path} is listed and not a tracked Dockerfile")
    names = [e["name"] for e in doc["scanned"]]
    if len(set(names)) != len(names):
        found.append("two scanned images share one name")
    for entry in doc["scanned"]:
        if not entry.get("artifact"):
            found.append(f"{entry['name']}: no artifact, the file whose libraries the scan must have read")
        if "gradle" in entry and not entry.get("jar"):
            found.append(f"{entry['name']}: no jar, the file ./gradlew bootJar writes")
        for key in ("context", "gradle"):
            if key in entry and not (root / entry[key]).is_dir():
                found.append(f"{entry['name']}: {key} {entry[key]} is not a directory")
    return found


def run(cmd, **kwargs):
    print("+ " + " ".join(str(c) for c in cmd), flush=True)
    return subprocess.run(cmd, check=True, **kwargs)


def trivy(doc, mounts, args):
    """Runs Trivy and returns its JSON report; a Trivy that could not scan ends the program."""
    cmd = ["docker", "run", "--rm", "-v", f"{os.environ.get('VULN_SCAN_CACHE', 'vuln-scan-trivy-cache')}:/root/.cache/trivy"]
    for mount in [f"{IGNORE}:/trivyignore.yaml:ro", *mounts]:
        cmd += ["-v", mount]
    cmd += [doc["trivy_image"], *args, "--severity", SEVERITY, "--ignore-unfixed", "--ignorefile", "/trivyignore.yaml",
            "--quiet", "--format", "json", "--list-all-pkgs", "--show-suppressed"]
    print("+ " + " ".join(cmd), flush=True)
    done = subprocess.run(cmd, capture_output=True, text=True)
    if done.returncode != 0:
        sys.exit(f"vuln-scan: Trivy exited {done.returncode} and scanned nothing:\n{done.stderr[-4000:]}")
    return json.loads(done.stdout)


def libraries_of(results, artifact):
    """How many libraries Trivy listed for one file: a Go binary is a result of its own, a jar is the file of each library in it."""
    count = 0
    for r in results:
        if r.get("Class") != "lang-pkgs":
            continue
        for package in r.get("Packages") or []:
            path = package.get("FilePath") or ""
            if r.get("Target") == artifact or path == artifact or path.startswith(artifact + "/"):
                count += 1
    return count


def verdict(report, what, artifact):
    """Prints the findings and returns the exit code.

    artifact is the file the scan is for: the service's jar, or the binary an image starts.
    A report with no library of that file is a scan that did not read it, whatever else it lists.
    A base image brings programs of its own, so libraries somewhere in the image do not show that.
    """
    results = report.get("Results") or []
    counts = {}
    for r in results:
        counts[r.get("Class")] = counts.get(r.get("Class"), 0) + len(r.get("Packages") or [])
    own = libraries_of(results, artifact)
    examined = ", ".join(f"{n} {kind}" for kind, n in sorted(counts.items(), key=str)) or "nothing"
    examined += f", {own} of them in {artifact}"
    # Said on every run, so the list of accepted findings is never out of sight.
    accepted = sum(len(r.get("ExperimentalModifiedFindings") or []) for r in results)
    examined += f"; {accepted} finding(s) accepted by {IGNORE.name}"
    findings = [(r.get("Target", "?"), v) for r in results for v in (r.get("Vulnerabilities") or [])]
    for target, v in findings:
        print(f"{v.get('Severity')} {v.get('VulnerabilityID')} {v.get('PkgName')} {v.get('InstalledVersion')}"
              f" -> fixed in {v.get('FixedVersion')} ({target})")
    if own == 0:
        print(f"vuln-scan: FAIL {what}: Trivy examined {examined}, so this is not a clean result")
        return 1
    if findings:
        print(f"vuln-scan: FAIL {what}: {len(findings)} fixable {SEVERITY} finding(s); examined {examined}")
        return 1
    print(f"vuln-scan: ok {what}: no fixable {SEVERITY} finding; examined {examined}")
    return 0


def boot_jar(directory):
    run(["./gradlew", "bootJar", "--console=plain"], cwd=ROOT / directory)


def scan_image(doc, name):
    entry = next((e for e in doc["scanned"] if e["name"] == name), None)
    if entry is None:
        sys.exit(f"vuln-scan: {name} is not a scanned image of {LIST}")
    if "gradle" in entry:
        boot_jar(entry["gradle"])
    tag = f"scan/{name}:ci"
    run(["docker", "build", "-f", entry["dockerfile"], "-t", tag, entry["context"]], cwd=ROOT)
    report = trivy(doc, ["/var/run/docker.sock:/var/run/docker.sock"], ["image", tag])
    return verdict(report, f"image {name}", entry["artifact"])


def scan_jar(doc, directory):
    directory = directory.rstrip("/")
    entry = next((e for e in doc["scanned"] if e.get("gradle") == directory), None)
    if entry is None:
        sys.exit(f"vuln-scan: {directory} is not the gradle directory of a scanned image of {LIST}")
    boot_jar(directory)
    libs = ROOT / directory / "build" / "libs"
    report = trivy(doc, [f"{libs}:/scan:ro"], ["rootfs", "--scanners", "vuln", "/scan"])
    return verdict(report, f"jar {directory}", entry["jar"])


def main(argv):
    doc = load()
    if argv == ["list"]:
        print(json.dumps({"include": [{"name": e["name"], "java": "gradle" in e} for e in doc["scanned"]]}))
        return 0
    if argv == ["check"]:
        found = problems(doc, tracked_dockerfiles())
        for line in found:
            print(f"vuln-scan: {line}")
        if not found:
            print(f"vuln-scan: ok, {len(doc['scanned'])} Dockerfiles scanned and {len(doc['not_scanned'])} listed with a reason")
        return 1 if found else 0
    if len(argv) == 2 and argv[0] == "image":
        return scan_image(doc, argv[1])
    if len(argv) == 2 and argv[0] == "jar":
        return scan_jar(doc, argv[1])
    sys.exit(__doc__)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
