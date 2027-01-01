#!/usr/bin/env bash
# Checks that every kind rehearsal of an EKS cell pins its node image by digest, at the Kubernetes minor EKS runs.
# Without a pin the rehearsal runs whatever the installed kind defaults to, and a pass says nothing of the paid run's minor.
# A rehearsal script is any tracked hack/**/rehearse*.sh, so a new one is held to this until it is exempted with a reason.
# Mutations that turn this red: set KO_EKS_NODE_IMAGE to another minor, or drop --image from any one rehearsal.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
python3 - <<'PY'
import pathlib, re, subprocess, sys
EXEMPT = {
    # The paid run these rehearse is itself a kind cluster on one instance, not EKS.
    "hack/test/rehearse-bringup.sh", "hack/test/rehearse-m5b-arms.sh", "hack/test/rehearse-m5c-deploy.sh",
    "hack/test/rehearse-m5c-failures.sh", "hack/test/rehearse-m5c-matrix.sh", "hack/test/rehearse-prospective-admission.sh",
    # Their result is a kind result, with no EKS cell behind it, and gie-epp pins its own minor in versions.env.
    "hack/gie-epp/rehearse-kind.sh", "hack/meter-replicas/rehearse-kind.sh",
    "hack/model-release/rehearse-kind.sh",
}
tf = pathlib.Path("infra/aws/cluster/variables.tf").read_text()
block = re.search(r'(?ms)^variable "cluster_version" \{(.*?)^\}', tf)
minor = block and re.search(r'(?m)^  default\s*=\s*"(\d+\.\d+)"', block.group(1))
if not minor:
    sys.exit("FAIL: cluster_version's default was not found, so nothing was checked")
minor = minor.group(1)
want = re.compile(r"kindest/node:v" + re.escape(minor) + r"\.\d+@sha256:[0-9a-f]{64}")
shared = pathlib.Path("hack/lib/kind-owned.sh").read_text()

def image(name, text):
    """The value a shell variable is set to in a script, or in kind-owned.sh, which every rehearsal sources."""
    for source in (text, shared):
        m = re.search(rf"(?m)^{name}=(?:\$\{{{name}:-)?[\"']?([^\"'}}\s]+)", source)
        if m:
            return m.group(1)
    return ""

bad, seen = 0, 0
files = subprocess.run(["git", "ls-files", "hack"], check=True, capture_output=True, text=True).stdout.split("\n")
scripts = {f for f in files if re.search(r"/rehearse[^/]*\.sh$", f) and "/rehearsals/" not in f}
for f in sorted(EXEMPT - scripts):
    bad += 1
    print(f"FAIL: {f} is exempted and is not there")
for f in sorted(scripts - EXEMPT):
    text = pathlib.Path(f).read_text()
    creates = [l for l in text.splitlines() if re.search(r"\bko_create \"|\bkind create cluster\b", l) and not l.lstrip().startswith("#")]
    if not creates:
        bad += 1
        print(f"FAIL: {f} creates no cluster this check can read; exempt it with a reason if it needs none")
    for line in creates:
        seen += 1
        # The image comes from --image, or from every node of the config the script writes.
        names = re.findall(r'--image "\$(\w+)"', line)
        if not names:
            nodes = [l for l in text.splitlines() if re.search(r"\brole: ", l)]
            names = [m.group(1) if (m := re.search(r'image: "\$(\w+)"', l)) else None for l in nodes] or [None]
        for name in set(names):
            value = image(name, text) if name else ""
            if not want.fullmatch(value):
                bad += 1
                print(f"FAIL: {f}: node image '{value or 'none given'}', want kindest/node v{minor} with its digest, as cluster_version says")
if bad:
    sys.exit(1)
print(f"ok: {seen} rehearsals of EKS cells pin a v{minor} node image by digest")
PY
