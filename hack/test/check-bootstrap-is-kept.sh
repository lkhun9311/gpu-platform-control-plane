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
trap '[[ -s "$W/killswitch-sleep.pid" ]] && kill "$(cat "$W/killswitch-sleep.pid")" 2>/dev/null; rm -rf "$W"' EXIT

# The runbook runs from a throwaway tree whose bin/ comes first on its PATH, as the runbook itself arranges.
F="$W/repo"
mkdir -p "$F/hack/lib" "$F/bin" "$F/infra/aws"
cp "$REPO/hack/m5a-ephemeral-runbook.sh" "$F/hack/"
cp "$REPO/hack/lib/lab-env.sh" "$REPO/hack/lib/deploy-pin.sh" "$F/hack/lib/"
cp -r "$REPO/infra/aws/bootstrap" "$REPO/infra/aws/cluster" "$F/infra/aws/"
mkdir -p "$W/cfg/config/manager" "$W/cfg/config/crd" "$W/cfg/config/operator" "$W/cfg/config/samples"
printf 'images:\n- name: controller\n  newName: registry.example/operator\n  digest: sha256:%064d\n' 0 >"$W/cfg/config/manager/kustomization.yaml"
tar -cf "$W/config.tar" -C "$W/cfg" config
for t in terraform kubectl aws; do
  printf '#!/usr/bin/env bash\necho "%s $*" >>"%s/calls"\nexit 0\n' "$t" "$W" >"$F/bin/$t"
done
cat >"$F/bin/git" <<STUB
#!/usr/bin/env bash
case "\$1" in
  fetch) exit 0 ;;
  rev-parse) echo 1111222233331111222233331111222233330000 ;;
  archive) cat "$W/config.tar" ;;
  *) exit 0 ;;
esac
STUB
# The kill switch sleeps for its whole time limit, so the stub records its pid and the trap above ends it.
cat >"$F/bin/sleep" <<STUB
#!/usr/bin/env bash
if [ "\$1" -ge 600 ] 2>/dev/null; then echo \$\$ >"$W/killswitch-sleep.pid"; exec /bin/sleep "\$1"; fi
exit 0
STUB
# nohup is recorded with the program it was given, which is the only way to read what the kill switch would run.
cat >"$F/bin/nohup" <<STUB
#!/usr/bin/env bash
printf '%s\n' "\$*" >"$W/killswitch-program"
exec /usr/bin/nohup "\$@"
STUB
chmod +x "$F/bin/"*
: >"$W/calls"
(cd "$F" && LAB_ACCOUNT=111122223333 GPUAAS_LAB_ENV=/nonexistent M5A_CONFIRM=yes M5A_EVIDENCE_DIR="$W/evidence" \
  PATH="$F/bin:$PATH" bash hack/m5a-ephemeral-runbook.sh >"$W/run.log" 2>&1); rc=$?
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

# Every script and workflow: a destroy of that root, by its path or by a variable assigned to its path.
hits=""
while IFS= read -r f; do
  vars=$(grep -oE '^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*=("|'"'"')?infra/aws/bootstrap/?("|'"'"')?[[:space:]]*$' "$f" | sed -E 's/^[[:space:]]*//; s/=.*//' | paste -sd'|')
  pattern='infra/aws/bootstrap'
  [[ -z "$vars" ]] || pattern="$pattern|\\\$\\{?($vars)\\b"
  found=$(grep -nE "^[^#]*terraform[^#]*($pattern)[^#]*[[:space:]]destroy\\b" "$f" || true)
  [[ -z "$found" ]] || hits+="$f: $found"$'\n'
done < <(git ls-files 'hack/*.sh' 'hack/**/*.sh' '.github/workflows/*.yml' 'Makefile' 'oss/**/*.sh' | grep -v '^hack/test/check-bootstrap-is-kept.sh$')
[[ -z "$hits" ]] && ok "no tracked script, workflow or Makefile recipe destroys the bootstrap root" || bad "a destroy of the bootstrap root: $hits"

# The resources themselves: a destroy of the whole root must fail at its plan.
if why=$(python3 - "$REPO/infra/aws/bootstrap" 2>&1 <<'PY'
import pathlib, re, sys
need = [("aws_lambda_function", "sweeper"), ("aws_cloudwatch_event_rule", "sweeper"), ("aws_cloudwatch_event_target", "sweeper"),
        ("aws_lambda_function", "reaper"), ("aws_cloudwatch_event_rule", "reaper"), ("aws_cloudwatch_event_target", "reaper"),
        ("aws_iam_role", "ttl_scaledown"), ("aws_budgets_budget", "demo"), ("aws_s3_bucket", "state"), ("aws_kms_key", "state")]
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
