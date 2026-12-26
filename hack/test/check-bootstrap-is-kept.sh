#!/usr/bin/env bash
# Checks that nothing in this repository destroys the bootstrap Terraform root, with every tool a recording stub.
#
#   bash hack/test/check-bootstrap-is-kept.sh
#
# That root holds what stops spending when a session cannot: the termination sweeper, the session reaper, the GPU
# deadline role, the budget and the state bucket.
# hack/m5a-ephemeral-runbook.sh applied and destroyed it, and its detached kill switch destroyed it again at its time limit.
# Three things are held here: what the runbook asks Terraform to do when it runs, what any script or workflow says
# about that root, and the lifecycle rule on the resources themselves.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO="$PWD"
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap '[[ -s "$W/killswitch.pid" ]] && kill "$(cat "$W/killswitch.pid")" 2>/dev/null; rm -rf "$W"' EXIT

# The runbook runs from a throwaway tree whose bin/ comes first on its PATH, as the runbook itself arranges.
F="$W/repo"
mkdir -p "$F/hack/lib" "$F/bin" "$F/infra/aws"
cp "$REPO/hack/m5a-ephemeral-runbook.sh" "$F/hack/"
cp "$REPO/hack/lib/lab-env.sh" "$REPO/hack/lib/deploy-pin.sh" "$F/hack/lib/"
# Empty roots: the Terraform stub reads nothing, and a copy would drag provider downloads and local state along.
mkdir -p "$F/infra/aws/bootstrap" "$F/infra/aws/cluster"
mkdir -p "$W/cfg/config/manager" "$W/cfg/config/crd" "$W/cfg/config/operator" "$W/cfg/config/samples"
printf 'images:\n- name: controller\n  newName: registry.example/operator\n  digest: sha256:%064d\n' 0 >"$W/cfg/config/manager/kustomization.yaml"
tar -cf "$W/config.tar" -C "$W/cfg" config
printf '#!/usr/bin/env bash\necho "kubectl $*" >>"%s/calls"\nexit 0\n' "$W" >"$F/bin/kubectl"
# Terraform marks its destroy, and the tag listing answers one retained resource always and a second one after the
# destroy when the scenario asks for a leftover.
cat >"$F/bin/terraform" <<STUB
#!/usr/bin/env bash
echo "terraform \$*" >>"$W/calls"
[[ -n "\${STUB_NO_INIT:-}" && " \$* " == *" init "* ]] && exit 1
case " \$* " in *" destroy "*)
  : >"$W/destroyed"
  [[ -n "\${STUB_LOSE_BASELINE:-}" ]] && rm -f "$W/evidence/tagged-resources-before-apply.txt" ;;
esac
exit 0
STUB
cat >"$F/bin/aws" <<STUB
#!/usr/bin/env bash
echo "aws \$*" >>"$W/calls"
case "\$1" in
  resourcegroupstaggingapi)
    [[ -n "\${STUB_NO_TAGS:-}" ]] && exit 254
    printf 'arn:aws:lambda:stub:function:kept-by-bootstrap'
    [[ -n "\${STUB_LEFTOVER:-}" && -e "$W/destroyed" ]] && printf '\tarn:aws:ec2:stub:natgateway/left-behind'
    echo ;;
esac
exit 0
STUB
cat >"$F/bin/git" <<STUB
#!/usr/bin/env bash
case "\$1" in
  fetch) exit 0 ;;
  rev-parse) echo 1111222233331111222233331111222233330000 ;;
  archive) cat "$W/config.tar" ;;
  *) exit 0 ;;
esac
STUB
printf '#!/usr/bin/env bash\nexit 0\n' >"$F/bin/sleep"
# The kill switch is recorded and not run: its program is the evidence, and run it would write its destroy into the
# same call log as the runbook's own teardown and let a runbook with no teardown pass.
# A real sleep stands in for it, so the runbook has a process to disarm, and the trap above ends it if the runbook does not.
cat >"$F/bin/nohup" <<STUB
#!/usr/bin/env bash
printf '%s\n' "\$*" >"$W/killswitch-program"
echo \$\$ >"$W/killswitch.pid"
exec /bin/sleep 600
STUB
chmod +x "$F/bin/"*
runbook() {
  : >"$W/calls"
  rm -f "$W/destroyed"
  (cd "$F" && env -u M5A_TTL_MINUTES -u M5A_CLUSTER -u AWS_REGION LAB_ACCOUNT=111122223333 GPUAAS_LAB_ENV=/nonexistent M5A_CONFIRM=yes \
    M5A_EVIDENCE_DIR="$W/evidence" PATH="$F/bin:$PATH" bash hack/m5a-ephemeral-runbook.sh >"$W/run.log" 2>&1)
}
# A run that stops before its apply has nothing to destroy, so it must leave no destroy waiting either.
for stop in STUB_NO_TAGS STUB_NO_INIT; do
  rm -f "$W/killswitch-program"
  export "$stop=1"; runbook; rc=$?; unset "$stop"
  if [[ $rc != 0 && ! -e "$W/killswitch-program" ]] && ! grep -q ' apply ' "$W/calls"; then
    ok "a runbook stopped by $stop applied nothing and armed no kill switch"
  else
    bad "a runbook stopped by $stop exited $rc, kill switch armed: $([[ -e "$W/killswitch-program" ]] && echo yes || echo no)"
  fi
done
# The leftover scenario runs first, so the call log and the kill switch's program read below are the clean run's.
STUB_LEFTOVER=1 runbook; rc=$?
if [[ $rc != 0 ]] && grep -q 'left-behind' "$W/evidence/tagged-resources-left-over.txt" && ! grep -q 'kept-by-bootstrap' "$W/evidence/tagged-resources-left-over.txt"; then
  ok "a resource that appears after the destroy fails the runbook, and the retained bootstrap resource is not counted"
else
  bad "the leftover scenario exited $rc: $(tail -n 2 "$W/run.log")"
fi
STUB_LOSE_BASELINE=1 runbook; rc=$?
[[ $rc != 0 ]] && grep -q 'LEFTOVERS (unknown)' "$W/run.log" && ok "a teardown that cannot be compared with the baseline is not reported as clean" || bad "without a baseline the runbook exited $rc: $(tail -n 1 "$W/run.log")"
runbook; rc=$?
[[ $rc == 0 ]] && ok "the runbook ran to its end against the stubs" || bad "the runbook exited $rc: $(tail -n 3 "$W/run.log")"
# Without these two the checks below would pass on a runbook that asked Terraform for nothing.
grep -q '^terraform -chdir=infra/aws/cluster apply ' "$W/calls" && grep -q '^terraform -chdir=infra/aws/cluster destroy ' "$W/calls" \
  && ok "the runbook applies and destroys the cluster root" || bad "the runbook did not apply and destroy the cluster root: $(grep '^terraform' "$W/calls" | paste -sd';')"
touched=$(grep '^terraform' "$W/calls" | grep -v ' fmt ' | grep 'bootstrap' || true)
[[ -z "$touched" ]] && ok "the runbook asks Terraform for nothing in the bootstrap root" || bad "the runbook ran: $(paste -sd';' <<<"$touched")"
if [[ -s "$W/killswitch-program" ]]; then
  grep -q "destroy" "$W/killswitch-program" && ok "the kill switch's program was captured, and it destroys something" || bad "the kill switch's program names no destroy: $(head -c 300 "$W/killswitch-program")"
  grep -q "bootstrap" "$W/killswitch-program" && bad "the kill switch's program names the bootstrap root" || ok "the kill switch's program does not name the bootstrap root"
else
  bad "the kill switch's program was not captured, so what it would destroy is unknown"
fi

# Every script and workflow: a destroy of that root, however the root is named to Terraform.
# Three forms are read: the path or a variable holding it on the destroy's own line, a workflow step whose
# working-directory is the root, and a script that changes into the root and destroys without naming one.
if hits=$(git ls-files 'hack/*.sh' 'hack/**/*.sh' '.github/workflows/*.yml' 'Makefile' 'oss/**/*.sh' | grep -v '^hack/test/check-bootstrap-is-kept.sh$' |
  python3 -c '
import re, sys
ROOT = r"infra/aws/bootstrap(?![\w-])"
hits = []
for path in sys.stdin.read().split():
    try:
        lines = open(path, encoding="utf-8", errors="replace").read().splitlines()
    except OSError as e:
        sys.exit(f"{path}: {e}")
    code = [re.sub(r"(^|\s)#.*", "", l) for l in lines]
    names = [m.group(1) for l in code for m in [re.match(r"\s*(?:export\s+)?([A-Za-z_]\w*)=[\x22\x27]?" + ROOT + r"/?[\x22\x27]?\s*$", l)] if m]
    where = ROOT + "".join(r"|\$\{?" + n + r"\b" for n in names)
    destroys = [i for i, l in enumerate(code) if re.search(r"\bterraform\b.*\bdestroy\b", l)]
    for i in destroys:
        if re.search(where, code[i]):
            hits.append(f"{path}:{i + 1}: {lines[i].strip()}")
    bare = [i for i in destroys if "-chdir" not in code[i]]
    if path.endswith((".yml", ".yaml")):
        starts = [i for i, l in enumerate(code) if re.match(r"\s*- (name|uses|run|id|if):", l)] + [len(code)]
        for a, b in zip(starts, starts[1:]):
            if any(re.search(r"working-directory:\s*[\x22\x27]?" + ROOT, l) for l in code[a:b]):
                hits += [f"{path}:{i + 1}: a destroy in a step whose working-directory is the bootstrap root" for i in bare if a <= i < b]
        if any(re.match(r"\s{0,6}working-directory:\s*[\x22\x27]?" + ROOT, l) for l in code) and bare:
            hits.append(f"{path}: a default working-directory of the bootstrap root beside a destroy")
    elif bare and any(re.search(r"\b(cd|pushd)\s+[\x22\x27]?(" + where + ")", l) for l in code):
        hits += [f"{path}:{i + 1}: a destroy after a change into the bootstrap root" for i in bare]
print("\n".join(dict.fromkeys(hits)))
sys.exit(1 if hits else 0)
' 2>&1); then
  ok "no tracked script, workflow or Makefile recipe destroys the bootstrap root"
else
  bad "a destroy of the bootstrap root: $hits"
fi

# The resources themselves: a destroy of the whole root must fail at its plan.
if why=$(python3 - "$REPO/infra/aws/bootstrap" 2>&1 <<'PY'
import pathlib, re, sys
need = [("aws_lambda_function", "sweeper"), ("aws_cloudwatch_event_rule", "sweeper"), ("aws_cloudwatch_event_target", "sweeper"),
        ("aws_lambda_function", "reaper"), ("aws_cloudwatch_event_rule", "reaper"), ("aws_cloudwatch_event_target", "reaper"),
        ("aws_iam_role", "ttl_scaledown"), ("aws_budgets_budget", "demo"), ("aws_s3_bucket", "state"), ("aws_kms_key", "state"),
        ("aws_kms_key", "cluster")]
text = "\n".join(re.sub(r"(#|//).*", "", p.read_text()) for p in sorted(pathlib.Path(sys.argv[1]).glob("*.tf")))
missing = []
for kind, name in need:
    block = re.search(r'^resource "%s" "%s" \{(.*?)^\}' % (kind, name), text, re.S | re.M)
    if not block:
        missing.append(f"{kind}.{name} is not defined")
    elif not re.search(r"lifecycle\s*\{[^}]*prevent_destroy\s*=\s*true", block.group(1), re.S):
        missing.append(f"{kind}.{name} has no prevent_destroy")
if missing:
    sys.exit("; ".join(missing))
print(f"{len(need)} resources carry prevent_destroy")
PY
); then ok "$why"; else bad "$why"; fi

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
