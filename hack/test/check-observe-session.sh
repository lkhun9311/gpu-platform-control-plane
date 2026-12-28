#!/usr/bin/env bash
#
# Runs STUDY=observe against recording stubs so every refusal and both study hand-offs are exercised without a cluster.
#
#   bash hack/test/check-observe-session.sh
#
# A committed copy keeps the provenance gate meaningful while every external tool stops before any paid operation.
# ShellCheck cannot see the variables and functions consumed by the production bodies loaded through eval.
# shellcheck disable=SC2034,SC2153,SC2317
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() {
  echo "FAIL: $*"
  fails=$((fails + 1))
}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/home"

# The common stub records calls and permits only version, credential, repository, and fault-cell setup operations.
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
tool=$(basename "$0")
[[ -z "${STUB_CALLS:-}" ]] || printf '%s %s\n' "$tool" "$*" >>"$STUB_CALLS"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  "aws configure export-credentials"*)
    printf '{"Version":1,"AccessKeyId":"ASIASTUB","SecretAccessKey":"stub","SessionToken":"stub","Expiration":"%s"}\n' \
      "$(date -u -d "+${STUB_CRED_MINUTES:-900} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  "aws ecr describe-repositories"*)
    [[ -n "${STUB_ECR:-}" ]] || { echo "stub aws refuses ecr" >&2; exit 1; }
    echo "$STUB_ECR" ;;
  "aws ecr get-login-password"*) echo password ;;
  "docker login"*) cat >/dev/null ;;
  "docker push"*) exit 0 ;;
  "kustomize build config/nvidia-device-plugin") cat "$STUB_PLUGIN" ;;
  "kustomize build"*) echo 'apiVersion: v1' ;;
  "gh "*) echo "stub gh refuses" >&2; exit 1 ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/stub"
for tool in aws kubectl terraform helm docker kustomize gh go; do
  ln -s stub "$work/bin/$tool"
done
ln -s "$(command -v git)" "$work/bin/git"

# The timeout wrapper records the enforced wall clock before delegating to the host timeout implementation.
cat >"$work/bin/timeout" <<'EOF'
#!/usr/bin/env bash
[[ -z "${STUB_TIMEOUT_CALLS:-}" ]] || printf '%s\n' "$*" >>"$STUB_TIMEOUT_CALLS"
exec /usr/bin/timeout "$@"
EOF
chmod +x "$work/bin/timeout"

# make_repo copies exactly the session inputs needed before its first non-preflight call and commits the clean fixture.
make_repo() {
  local repo=$1
  mkdir -p "$repo/hack/lib" "$repo/hack/eks-serve/observe-study" "$repo/experiments/otel-collector-fault"
  cp hack/eks-gitops-session.sh "$repo/hack/"
  cp hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/claim-volumes.sh hack/lib/restart-session.sh hack/lib/phase-supervisor.sh \
    hack/lib/train-session.sh hack/lib/gpu-ttl.sh hack/lib/boundary-gates.sh "$repo/hack/lib/"
  cp hack/eks-serve/observe-study/run.sh "$repo/hack/eks-serve/observe-study/"
  cp experiments/otel-collector-fault/contract.json experiments/otel-collector-fault/contract-reduced.json \
    "$repo/experiments/otel-collector-fault/"
  printf 'ex/\n' >"$repo/.gitignore"
  git -C "$repo" init -q && git -C "$repo" add -A &&
    git -C "$repo" -c user.name=check -c user.email=check@example.invalid commit -qm fixture
}

repo="$work/repo"
make_repo "$repo" || { echo "FAIL: could not make the session fixture"; exit 1; }
REPO="$repo"
ALL_REPOS="gpu-platform-e2e/controller gpu-platform-e2e/gateway gpu-platform-e2e/benchharness gpu-platform-e2e/control-api"

# session runs the copied script in an empty environment so no host credential or tool can enter the check.
session() {
  local ttl=$1
  shift
  env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" SESSION_CONFIRM=yes AWS_PROFILE=stub \
    STUB_CRED_MINUTES="${STUB_CRED_MINUTES:-900}" STUB_ECR="${STUB_ECR:-}" EGRESS_CIDR=192.0.2.1/32 STUDY=observe TTL_MINUTES="$ttl" \
    EXDIR="$REPO/ex/run-$ttl-$RANDOM" "$@" timeout 60 bash "$REPO/hack/eks-gitops-session.sh" 2>&1
}

# refusal requires the session's final fatal line to identify the rejected input in its own words.
refusal() {
  local name=$1 want=$2 ttl=$3 out
  shift 3
  out="$(session "$ttl" "$@")"
  if [[ "$(grep 'FATAL' <<<"$out" | tail -1)" == *"$want"* ]]; then
    ok "$name: $want"
  else
    bad "$name was not refused with '$want': $(grep 'FATAL' <<<"$out" | tail -1 | cut -c1-180)"
  fi
}

refusal "another node group" "NODEGROUP=gpu would scale another group" 550 NODEGROUP=gpu
refusal "an unknown observe variant" "OBSERVE_VARIANT must be full or reduced" 550 OBSERVE_VARIANT=unknown
for variable in REHEARSAL REHEARSAL_SCALE ENGINE_FILE ENGINE_WAIT_S; do
  refusal "$variable set" "STUDY=observe refuses REHEARSAL, REHEARSAL_SCALE, ENGINE_FILE and ENGINE_WAIT_S" 550 "$variable=changed"
done

# The extracted production assignment must retain every bounded share rather than merely round to the same TTL minute.
budget_assignment="$(sed -n '/^  observe)/,/^    ;;/p' "$repo/hack/eks-gitops-session.sh" | grep 'SERVE_BUDGET=')"
WAIT_GPU_NODE=900
WAIT_GPU_PLUGIN=600
OBSERVE_BUDGET=17400
OTEL_FAULT_BUDGET=7200
OTEL_FAULT_WAITS=2400
WAIT_GPU_GONE=600
eval "$budget_assignment"
expected_budget=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + OBSERVE_BUDGET + OTEL_FAULT_BUDGET + OTEL_FAULT_WAITS + WAIT_GPU_GONE + 300))
if [[ "$SERVE_BUDGET" == 29400 && "$SERVE_BUDGET" == "$expected_budget" ]]; then
  ok "SERVE_BUDGET is the exact sum of every observe share: 29,400 seconds"
else
  bad "SERVE_BUDGET is $SERVE_BUDGET, not the exact $expected_budget-second observe sum"
fi

OBSERVE_BUDGET=11000
OTEL_FAULT_BUDGET=3600
eval "$budget_assignment"
expected_budget=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + OBSERVE_BUDGET + OTEL_FAULT_BUDGET + OTEL_FAULT_WAITS + WAIT_GPU_GONE + 300))
if [[ "$SERVE_BUDGET" == 19400 && "$SERVE_BUDGET" == "$expected_budget" ]]; then
  ok "reduced SERVE_BUDGET is the exact sum of every observe share: 19,400 seconds"
else
  bad "reduced SERVE_BUDGET is $SERVE_BUDGET, not the exact $expected_budget-second observe sum"
fi

# The default components total 29,400 seconds, and the cluster allowance raises the minimum TTL to 550 minutes.
refusal "a TTL below the full observe budget" "SERVE=yes needs TTL_MINUTES of at least 550" 549
refusal "a TTL below the reduced observe budget" "SERVE=yes needs TTL_MINUTES of at least 384" 383 OBSERVE_VARIANT=reduced
out="$(STUB_ECR="$ALL_REPOS" session 384 OBSERVE_VARIANT=reduced)"
if grep -q "could not read the nightly destroy workflow's state" <<<"$out" &&
  ! grep -q "FATAL: STUDY=observe" <<<"$out"; then
  ok "the reduced observe budget fits at its 384-minute minimum"
else
  bad "the reduced session was not accepted at 384 minutes: $(grep 'FATAL' <<<"$out" | tail -1)"
fi
out="$(STUB_ECR="$ALL_REPOS" STUB_CRED_MINUTES=580 session 550)"
if [[ "$(grep 'FATAL' <<<"$out" | tail -1)" == *"STUDY=observe: the credential expires in"* ]]; then
  ok "a credential that expires before the 550-minute session and its destroy is refused"
else
  bad "the short credential was not refused by the observe gate: $(grep 'FATAL' <<<"$out" | tail -1)"
fi

out="$(session 550)"
if [[ "$(grep 'FATAL' <<<"$out" | tail -1)" == *"STUDY=observe could not read its ECR repositories"* ]]; then
  ok "an unreadable repository set is refused"
else
  bad "an unreadable repository set was not identified: $(grep 'FATAL' <<<"$out" | tail -1)"
fi
for missing in $ALL_REPOS; do
  present=""
  for candidate in $ALL_REPOS; do
    [[ "$candidate" == "$missing" ]] || present="${present:+$present }$candidate"
  done
  out="$(STUB_ECR="$present" session 550)"
  if [[ "$(grep 'FATAL' <<<"$out" | tail -1)" == *"ECR repository $missing is missing"* ]]; then
    ok "the missing repository $missing is named"
  else
    bad "the missing repository $missing was not identified: $(grep 'FATAL' <<<"$out" | tail -1)"
  fi
done

out="$(STUB_ECR="$ALL_REPOS" session 550)"
if grep -q "could not read the nightly destroy workflow's state" <<<"$out" &&
  ! grep -q "FATAL: STUDY=observe" <<<"$out"; then
  ok "the 29,400-second observe budget fits at 550 minutes and reaches the first stubbed real call"
else
  bad "the accepted observe session stopped before the first real call: $(grep 'FATAL' <<<"$out" | tail -1)"
fi

# function_body extracts a top-level function exactly as the larger session checks extract their isolated subjects.
function_body() {
  local name=$1 script=$2
  sed -n "/^$name() {/,/^}/p" "$script"
}

# install_runner writes a recorder at both the checkout path used by prepare and the pinned path used by run.
install_runner() {
  local root=$1 exdir=$2
  mkdir -p "$root/hack/eks-serve/observe-study" "$exdir/observe-study/tooling/hack/eks-serve/observe-study"
  cat >"$root/hack/eks-serve/observe-study/run.sh" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s\n' "$0" "$1" "$CONTEXT" "$EXDIR" "$STUDY_DEADLINE" \
  "$TEARDOWN_RESERVE" "${REHEARSAL+x}" "${REHEARSAL_SCALE+x}" "${ENGINE_FILE+x}" "${ENGINE_WAIT_S+x}" \
  "$OBSERVE_CONTRACT" >>"$HANDOFF_CALLS"
EOF
  chmod +x "$root/hack/eks-serve/observe-study/run.sh"
  cp "$root/hack/eks-serve/observe-study/run.sh" "$exdir/observe-study/tooling/hack/eks-serve/observe-study/run.sh"
}

# check_observe_step runs the production body and rejects any changed order, path, deadline, or rehearsal isolation.
check_observe_step() {
  local script=$1 tag=$2 contract=$3 root exdir calls body expected first second
  root="$work/step-$tag"
  exdir="$root/ex"
  calls="$root/calls"
  mkdir -p "$root"
  install_runner "$root" "$exdir"
  body="$(function_body observe_step "$script")"
  (
    cd "$root" || exit 1
    CLUSTER=observe-context
    EXDIR="$exdir"
    KILL_AT=50000
    GPU_DEADLINE=40000
    OTEL_FAULT_BUDGET=7200
    OTEL_FAULT_WAITS=2400
    OBSERVE_CONTRACT="$contract"
    HANDOFF_CALLS="$calls"
    export HANDOFF_CALLS REHEARSAL=1 REHEARSAL_SCALE=0.01 ENGINE_FILE=other.yaml ENGINE_WAIT_S=1
    log() { :; }
    ok() { :; }
    bad() { echo "FAIL: observe_step: $*"; }
    eval "$body"
    observe_step prepare && observe_step run
  ) >/dev/null 2>&1 || { echo "FAIL: observe_step did not complete both phases"; return 1; }
  first="$(sed -n '1p' "$calls")"
  second="$(sed -n '2p' "$calls")"
  expected="hack/eks-serve/observe-study/run.sh|prepare|observe-context|$exdir|50000|600|||||$contract"
  [[ "$first" == "$expected" ]] || { echo "FAIL: prepare hand-off was '$first'"; return 1; }
  expected="$exdir/observe-study/tooling/hack/eks-serve/observe-study/run.sh|run|observe-context|$exdir|30400|600|||||$contract"
  [[ "$second" == "$expected" ]] || { echo "FAIL: run hand-off was '$second'"; return 1; }
  [[ "$(wc -l <"$calls")" == 2 ]] || { echo "FAIL: observe_step made more than prepare then run"; return 1; }
}

if handoff_out="$(check_observe_step "$repo/hack/eks-gitops-session.sh" normal experiments/gateway-sustained-capacity/contract.json)"; then
  ok "observe_step calls the checkout's prepare then its pinned run with the two deadlines and no rehearsal variables"
else
  bad "${handoff_out#FAIL: }"
fi

if handoff_out="$(check_observe_step "$repo/hack/eks-gitops-session.sh" reduced experiments/gateway-sustained-capacity/contract-reduced.json)"; then
  ok "reduced observe_step passes the reduced ladder contract to prepare and run"
else
  bad "${handoff_out#FAIL: }"
fi

# install_otel writes a scoring stub so the production function reaches and records only its final bounded hand-off.
install_otel() {
  local root=$1
  cat >"$root/hack/otel-load-kind.sh" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s|%s|%s|%s|%s|%s|%s|%s\n' "$TARGET" "$ENGINE" "$BLOCKS" "$PACE_RPS" "$BLOCK_S" "$FAULT_AT_S" "$FAULT_HOLD_S" "$C" "$CONTRACT" >"$OTEL_CAPTURE"
mkdir -p "$OUT"
echo '{"verdict":"PASS"}' >"$OUT/cell-verdict.json"
EOF
  chmod +x "$root/hack/otel-load-kind.sh"
}

# The plugin's manifest as kustomize renders it, in the namespace that clearing Argo CD's applications deletes.
{
  echo "kind: DaemonSet"
  echo "metadata:"
  echo "  name: nvidia-device-plugin"
  echo "  $(grep '^namespace: ' config/nvidia-device-plugin/kustomization.yaml)"
} >"$work/device-plugin.yaml"

# check_fault_cell supplies harmless shell functions for setup and verifies the registered contract reaches timeout.
check_fault_cell() {
  local script=$1 tag=$2 contract=$3 blocks=$4 budget=$5 root exdir body capture timeouts expected actual run_out
  root="$work/fault-$tag"
  root="$(readlink -f "$root")"
  exdir="$root/ex"
  capture="$root/otel.env"
  timeouts="$root/timeout.calls"
  mkdir -p "$root/hack" "$exdir"
  install_otel "$root"
  git -C "$root" init -q && git -C "$root" add -A &&
    git -C "$root" -c user.name=check -c user.email=check@example.invalid commit -qm fixture
  body="$(function_body observe_fault_cell "$script")"
  run_out="$( (
    cd "$root" || exit 1
    PATH="$work/bin:/usr/bin:/bin"
    STUB_CALLS="$root/tool.calls"
    STUB_TIMEOUT_CALLS="$timeouts"
    OTEL_CAPTURE="$capture"
    STUB_PLUGIN="$work/device-plugin.yaml"
    export PATH STUB_CALLS STUB_TIMEOUT_CALLS OTEL_CAPTURE STUB_PLUGIN
    EXDIR="$exdir"
    CLUSTER=observe-context
    GPU_DEADLINE=$(($(date +%s) + 20000))
    OTEL_FAULT_BUDGET="$budget"
    OTEL_FAULT_WAITS=2400
    OTEL_FAULT_CONTRACT="$contract"
    OTEL_FAULT_BLOCKS="$blocks"
    LAB_ACCOUNT=123456789012 # gates:allow-sensitive placeholder account for the offline fixture
    REGION=ap-northeast-2
    log() { :; }
    ok() { :; }
    bad() { echo "FAIL: observe_fault_cell: $*"; }
    kc() {
      # The API server refuses an object whose namespace the clearing deleted, which is how the 2026-12-26 cell ended.
      if [[ " $* " == *" apply -f - "* ]]; then
        [[ "$(grep '^  namespace: ')" == "  namespace: kube-system" ]] || { echo "namespace not found" >&2; return 1; }
      fi
      [[ " $* " == *" get nodes "* ]] && echo 1
      return 0
    }
    e2e_wait() { return 0; }
    e2e_clear_gitops() { return 0; }
    boundary_public_ips() { return 0; }
    make() { printf 'make %s\n' "$*" >>"$STUB_CALLS"; }
    jq() { echo PASS; }
    eval "$body"
    observe_fault_cell
  ) 2>&1)" || { echo "FAIL: observe_fault_cell did not reach its bounded runner: $(tr '\n' ';' <<<"$run_out")"; return 1; }
  expected="existing|vllm|$blocks|$(jq -r '.run.pace_rps' "$contract")|$(jq -r '.run.block_s' "$contract")|$(jq -r '.run.fault_at_s' "$contract")|$(jq -r '.run.fault_hold_s' "$contract")|$(jq -r '.run.concurrency' "$contract")|$contract"
  actual="$(cat "$capture" 2>/dev/null)"
  [[ "$actual" == "$expected" ]] || { echo "FAIL: fault hand-off was '$actual', expected '$expected'"; return 1; }
  grep -qx -- "--signal=TERM --kill-after=120 $budget bash hack/otel-load-kind.sh" "$timeouts" || {
    echo "FAIL: fault hand-off was not under timeout $budget: $(tail -1 "$timeouts" 2>/dev/null)"
    return 1
  }
}

full_fault_contract=experiments/otel-collector-fault/contract.json
full_fault_blocks="control graceful abrupt control graceful abrupt control graceful abrupt"
if fault_out="$(check_fault_cell "$repo/hack/eks-gitops-session.sh" normal "$full_fault_contract" "$full_fault_blocks" 7200)"; then
  ok "observe_fault_cell passes the registered target, engine, blocks, pacing, fault timing, concurrency, and 7,200-second timeout"
else
  bad "${fault_out#FAIL: }"
fi

reduced_fault_contract=experiments/otel-collector-fault/contract-reduced.json
reduced_fault_blocks="control graceful abrupt"
if fault_out="$(check_fault_cell "$repo/hack/eks-gitops-session.sh" reduced "$reduced_fault_contract" "$reduced_fault_blocks" 3600)"; then
  ok "reduced observe_fault_cell passes three blocks, the reduced contract, and the 3,600-second timeout"
else
  bad "${fault_out#FAIL: }"
fi

# The session as it ran on 2026-12-26 applied the plugin to its own, deleted namespace, and that copy must fail here.
sed "/^observe_fault_cell() {/,/^}/ s/ | sed 's[^']*kube-system[^']*'//" "$repo/hack/eks-gitops-session.sh" >"$work/plugin-mutant.sh"
if cmp -s "$repo/hack/eks-gitops-session.sh" "$work/plugin-mutant.sh"; then
  bad "the device plugin mutant changed nothing"
elif fault_out="$(check_fault_cell "$work/plugin-mutant.sh" plugin-mutant "$full_fault_contract" "$full_fault_blocks" 7200)"; then
  bad "a device plugin applied to the deleted namespace still passed"
elif [[ "$fault_out" == *"the NVIDIA device plugin could not be applied again"* ]]; then
  ok "a device plugin applied to the deleted namespace is reported"
else
  bad "the device plugin mutant failed for another reason: $fault_out"
fi

# The ladder must end when the engine never drains, and it must still write its report.
runner=hack/eks-serve/observe-study/run.sh
ladder_run() { # BUSY prints the stages that ran, the marker and whether a report was written.
  local d="$work/ladder-$1" BUSY=$1
  rm -rf "$d"
  mkdir -p "$d"
  (
    OUT="$d" PIN=/nonexistent
    log() { :; }
    stop() { echo "stop: $*"; exit 1; }
    sleep() { :; }
    left() { echo 99999; }
    target() { echo http://x; }
    # An engine that never drains has to outlast its timeout here, so that one is short.
    # One that drains is asked once and needs room for it, because a second can be over before the first look on a busy host.
    cj() { if [[ "$1" != *drain_gauge* ]]; then echo 1000; elif [[ "$BUSY" == idle ]]; then echo 60; else echo 1; fi; }
    in_client() { echo "$BUSY"; }
    stage() { echo x >>"$OUT/stages"; }
    python3() {
      case "$*" in
        *" next "*) if [[ "$(wc -l <"$OUT/stages" 2>/dev/null || echo 0)" -ge 2 ]]; then echo '{"kind":"done","why":"x"}'
          else echo '{"kind":"hold","dir":"h","path":"direct","segments":"s","seed":1,"request_id_prefix":"p"}'; fi ;;
        *" report "*) echo report ;;
      esac
    }
    eval "$(function_body engine_idle "$runner")"
    eval "$(function_body drain "$runner")"
    eval "$(function_body cell_ladder "$runner")"
    cell_ladder
  ) >/dev/null 2>&1
  echo "$(wc -l <"$d/stages") $(cd "$d/ladder" && find . -name 'STOPPED*' -printf '%f') $(cat "$d/ladder/report.txt" 2>/dev/null)"
}
got="$(ladder_run idle)"
[[ "$got" == "2  report" ]] && ok "a ladder whose engine drains runs every stage" || bad "the drained ladder gave '$got'"
got="$(ladder_run 3.0)"
[[ "$got" == "1 STOPPED-UNDRAINED report" ]] && ok "a ladder whose engine never drains ends with its report" ||
  bad "the undrained ladder gave '$got'"

# The mutant removes the purchase guard and alters the runner argument so both semantic checks must report failure.
mutant="$work/mutant"
make_repo "$mutant" || { echo "FAIL: could not make the mutant fixture"; exit 1; }
# The dollar signs are literals in the node-group mutation pattern.
# shellcheck disable=SC2016
sed -i '/^  observe)/,/^    ;;/ { /\[\[ "\$NODEGROUP" == gpu_single \]\] ||/ { N; d; } }' "$mutant/hack/eks-gitops-session.sh"
# The dollar signs are literals in the hand-off mutation pattern and replacement.
# shellcheck disable=SC2016
sed -i '/^observe_step() {/,/^}/ s/bash "\$runner" "\$1"/bash "\$runner" "altered-\$1"/' "$mutant/hack/eks-gitops-session.sh"
git -C "$mutant" add -A && git -C "$mutant" -c user.name=check -c user.email=check@example.invalid commit -qm mutant

REPO="$mutant"
out="$(STUB_ECR="$ALL_REPOS" session 550 NODEGROUP=gpu)"
REPO="$repo"
if [[ "$(grep 'FATAL' <<<"$out" | tail -1)" != *"NODEGROUP=gpu would scale another group"* ]]; then
  echo "FAIL: mutant accepted NODEGROUP=gpu past the observe purchase guard" >"$work/node-mutant.result"
fi
if grep -q '^FAIL:' "$work/node-mutant.result" 2>/dev/null; then
  ok "the failing-first copy reports $(cat "$work/node-mutant.result")"
else
  bad "the copy without the observe node-group guard did not make the check report FAIL"
fi

if mutant_out="$(check_observe_step "$mutant/hack/eks-gitops-session.sh" mutant experiments/gateway-sustained-capacity/contract.json)"; then
  bad "the copy with the altered run.sh hand-off still passed"
elif [[ "$mutant_out" == FAIL:* ]]; then
  ok "the failing-first copy reports $mutant_out"
else
  bad "the altered hand-off failed without a FAIL report: $mutant_out"
fi

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
