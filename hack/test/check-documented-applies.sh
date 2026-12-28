#!/usr/bin/env bash
# Checks that every `terraform apply` or `plan` a root's README shows passes each variable that has no default.
# Terraform asks for a missing one, and fails when input is disabled, so the documented procedure stops half way.
# Mutation that turns this red: drop the allowed_account_ids line from either README.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
python3 - infra/aws <<'PY'
import pathlib, re, sys
bad, checked = 0, {}
for readme in sorted(pathlib.Path(sys.argv[1]).glob("*/README.md")):
    root = readme.parent
    tf = "\n".join(p.read_text() for p in sorted(root.glob("*.tf")))
    required = [name for name, body in re.findall(r'(?ms)^variable "(\w+)" \{\n(.*?)^\}', tf) if not re.search(r"(?m)^  default\s*=", body)]
    for block in re.findall(r"(?ms)^```(?:bash|sh)\n(.*?)^```", readme.read_text()):
        # A command goes on over its trailing backslashes, and a comment line is not one.
        for command in re.sub(r"\\\n\s*", " ", block).splitlines():
            m = re.match(r"\s*terraform (?:-\S+ )*(apply|plan)\b", command)
            if not m:
                continue
            checked[root.name] = checked.get(root.name, 0) + 1
            passed = set(re.findall(r"""-var[ =]["']?(\w+)=""", command))
            for name in required:
                if name not in passed:
                    bad += 1
                    print(f"FAIL: {readme}: its terraform {m.group(1)} does not pass {name}, which has no default")
# These two are run by hand from their README, so a README whose command was not recognised is not a pass.
for root in ("argo-bootstrap", "bootstrap"):
    if not checked.get(root):
        bad += 1
        print(f"FAIL: no terraform command was found in {root}'s README, so it was not checked")
if bad:
    sys.exit(1)
print(f"ok: every documented command passes the variables without a default ({', '.join(f'{k} {v}' for k, v in sorted(checked.items()))})")
PY
