#!/usr/bin/env bash
#
# Runs STUDY=wronganswers against stubs: its refusals come before anything is created, and its purchase follows its gates.
#
# Run this test with bash hack/test/check-wrong-session.sh.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin" "$work/repo/hack" "$work/ex"
cat >"$work/bin/stub" <<'EOF2'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub needs a call log}"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  "aws configure export-credentials"*)
    printf '{"Version":"1","AccessKeyId":"ASIASTUB","SecretAccessKey":"stub-secret","SessionToken":"stub-token","Expiration":"%s"}\n' \
      "$(date -u -d "+${STUB_CRED_MINUTES:-1000} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  "aws sts get-caller-identity"*) echo 111122223333 ;;
  # The ECR mirror holds every image a session asks for (hack/test/check-node-mirror.sh has the mirror that does not).
  "aws ecr batch-get-image"*) echo '{"layers": []}' ;;
  "aws eks describe-cluster"*) echo "ResourceNotFoundException" >&2; exit 254 ;;
  "aws ec2 describe-spot-price-history"*) printf '[["zone-a","%s"],["zone-b","0.33"]]\n' "${STUB_SPOT:-0.62}" ;;
  "aws pricing get-products"*) python3 -c 'import json, sys; print(json.dumps({"PriceList": [json.dumps({"terms": {"OnDemand": {"a": {"priceDimensions": {"b": {"unit": "Hrs", "pricePerUnit": {"USD": sys.argv[1]}}}}}}})]}))' "${STUB_ON_DEMAND:-1.237}" ;;
  "aws ec2 describe-instance-types"*) echo 4 ;;
  "aws ec2 describe-instances"*) echo '[]' ;;
  "aws service-quotas get-service-quota"*) echo "${STUB_QUOTA:-64.0}" ;;
  "gh api repos/"*"/destroy.yml --jq .state"*) echo disabled_manually ;;
  "gh api --paginate "*) echo 0 ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF2
chmod +x "$work/bin/stub"
for tool in aws terraform kubectl helm gh; do ln -s stub "$work/bin/$tool"; done
# Only looked for before anything is built, so a machine without them can run this test.
for tool in java docker; do ln -s stub "$work/bin/$tool"; done

cp hack/eks-gitops-session.sh "$work/repo/hack/"
mkdir -p "$work/repo/infra/aws/bootstrap" && cp infra/aws/bootstrap/variables.tf "$work/repo/infra/aws/bootstrap/"
cp -R hack/lib "$work/repo/hack/"
cp -R hack/wrong-answers "$work/repo/hack/"
mkdir -p "$work/repo/hack/model-release" "$work/repo/config"
cp hack/model-release/contain.py hack/model-release/install-containment.sh "$work/repo/hack/model-release/"
cp -R config/release-containment "$work/repo/config/"
mkdir -p "$work/repo/config/tenants" && cp -R config/tenants/serve-a "$work/repo/config/tenants/"
mkdir -p "$work/repo/services/control-api"
git archive HEAD services/control-api | tar -x -C "$work/repo"
cp -R go.mod go.sum api cmd internal "$work/repo/"
find "$work/repo" -name __pycache__ -prune -exec rm -rf {} +
# Only the cgroup entry is replaced, because no case here is allowed to reach a paid phase.
printf '\nphase_supervisor_enter() { return 0; }\n' >>"$work/repo/hack/lib/phase-supervisor.sh"
# The gates read origin's deploy branch, so the copy has an origin whose deploy branch holds one recorded build of it.
mkdir -p "$work/repo/config/crd/bases"
cp config/crd/bases/platform.lkhun9311.github.io_inferencedeployments.yaml "$work/repo/config/crd/bases/"
gt() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=main "$@"; }
gt -C "$work/repo" init -q && gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm init &&
  gt clone -q --bare "$work/repo" "$work/origin.git" && gt -C "$work/repo" remote add origin "$work/origin.git" &&
  gt -C "$work/repo" checkout -q -b deploy && mkdir -p "$work/repo/config/manager" "$work/repo/config/gateway" &&
  for c in manager:operator gateway:gateway; do
    printf 'images:\n- digest: sha256:%064d\n  name: x\n  newName: registry.example/gpu-platform-%s\n' 1 "${c#*:}" >"$work/repo/config/${c%%:*}/kustomization.yaml"
  done &&
  gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm "chore: pin operator and gateway images built from $(git -C "$work/repo" rev-parse main)" &&
  gt -C "$work/repo" push -q origin deploy && gt -C "$work/repo" checkout -q main || { echo "FAIL: could not make the session's repository"; exit 1; }

# session NAME WANT [VAR=VALUE...]: the session refuses with WANT, creates nothing and arms nothing.
session() {
  local name=$1 want=$2 out rc calls watchdog
  shift 2
  calls="$work/calls"
  : >"$calls"
  rm -rf "$work/ex/run"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" LAB_ACCOUNT=111122223333 STATE_BUCKET=stub-state STATE_KMS=stub-key \
    GPUAAS_LAB_ENV=/nonexistent SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=wronganswers WRONG_CONFIRM=2xg5.xlarge-spot TTL_MINUTES=493 EXDIR="$work/ex/run" "$@" \
    timeout 60 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  watchdog="$(cat "$work/ex/run/ttl.pid" 2>/dev/null || true)"
  if [[ "$watchdog" =~ ^[0-9]+$ ]]; then kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true; fi
  if [[ -n "$watchdog" ]]; then
    bad "$name: armed a watchdog before refusing"
  elif ((rc == 0)); then
    bad "$name: exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name: did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif grep -Eq '^terraform .*\b(init|apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws ssm put-parameter\b|^kubectl .*\b(apply|create)\b' "$calls"; then
    bad "$name: reached a call that creates something: $(grep -E 'init|apply|destroy|update-nodegroup|put-parameter|create' "$calls" | head -1)"
  else
    ok "$name"
  fi
}

session "without the session's confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
session "without the study's confirmation" "needs WRONG_CONFIRM=2xg5.xlarge-spot or 2xg5.xlarge-ondemand" WRONG_CONFIRM=
session "with a yes that names no purchase" "needs WRONG_CONFIRM=2xg5.xlarge-spot or 2xg5.xlarge-ondemand" WRONG_CONFIRM=yes
session "with a yes that does not say how the nodes are bought" "needs WRONG_CONFIRM=2xg5.xlarge-spot or 2xg5.xlarge-ondemand" WRONG_CONFIRM=2xg5.xlarge
session "with a short TTL" "needs TTL_MINUTES of at least 493" TTL_MINUTES=492
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "with SERVE" "would buy GPUs twice" SERVE=yes TTL_MINUTES=700
session "with a higher price ceiling" "is not a lower price" WRONG_MAX_PRICE=0.76
session "with a price that is no number" "is not a lower price" WRONG_MAX_PRICE=0.4x
session "with a higher cost cap" "is not a lower one" WRONG_COST_CAP=15
session "with a cap the deadlines exceed" "above the cap of" WRONG_COST_CAP=13
session "with a TTL that costs more than the cap" "above the cap of" TTL_MINUTES=1100
session "with another mode's price setting" "does not read MAX_SPOT_PRICE" MAX_SPOT_PRICE=0.4
for v in WRONG_REHEARSAL=1 WRONG_REHEARSAL_REPS=1 WRONG_STUB_IMAGE=x WRONG_CLIENT_IMAGE=x; do
  session "with the rehearsal's ${v%%=*}" "refuses ${v%%=*}: it belongs to the kind rehearsal" "$v"
done
session "with a Spot price above the ceiling in one zone" "over the ceiling" STUB_SPOT=0.76
session "with a Spot quota that does not hold two nodes" "more are needed" STUB_QUOTA=7.0
# On-Demand has a ceiling and a cap of its own.
session "On-Demand with a higher price ceiling" "is not a lower price" WRONG_CONFIRM=2xg5.xlarge-ondemand WRONG_MAX_PRICE=1.25
session "On-Demand with a higher cost cap" "is not a lower one" WRONG_CONFIRM=2xg5.xlarge-ondemand WRONG_COST_CAP=20
session "On-Demand with a TTL that costs more than the cap" "above the cap of" WRONG_CONFIRM=2xg5.xlarge-ondemand TTL_MINUTES=520
session "On-Demand with a price above the ceiling" "above the ceiling of" WRONG_CONFIRM=2xg5.xlarge-ondemand STUB_ON_DEMAND=1.241
session "On-Demand with a quota that does not hold two nodes" "is above the quota" WRONG_CONFIRM=2xg5.xlarge-ondemand STUB_QUOTA=7.0
session "Spot under a yes to On-Demand's price" "is not a lower price" WRONG_MAX_PRICE=1.24
session "with a credential that ends first" "the credential expires in" STUB_CRED_MINUTES=520
gt -C "$work/origin.git" update-ref -d refs/heads/deploy
session "with no deploy branch for Argo CD to run" "origin has no deploy branch"
gt -C "$work/repo" push -q origin deploy
echo x >"$work/repo/dirty"
session "with uncommitted changes" "the working tree has uncommitted changes"
rm "$work/repo/dirty"
# The control: with every gate passed the session goes on, and the first call after them that the stub refuses is what ends it.
session "with everything in order, up to the account's clusters" "could not"
grep -q 'could not .*kill\|kill switch watchdog' "$work/ex/run/session.log" && bad "the control met another session's watchdog on this machine and shows nothing"
if grep -q '^aws ec2 describe-spot-price-history' "$work/calls" && grep -q '^aws eks list-clusters' "$work/calls" && [[ -s "$work/ex/run/wrong-price.txt" ]] &&
  grep -q 'gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT' "$work/ex/run/session.log"; then
  ok "the gates passed: the price was read and two g5.xlarge on Spot planned"
else
  bad "the control did not pass the gates: $(grep FATAL "$work/ex/run/session.log")"
fi
session "with everything in order on On-Demand, up to the account's clusters" "could not" WRONG_CONFIRM=2xg5.xlarge-ondemand STUB_SPOT=9
if grep -q '^aws pricing get-products' "$work/calls" && ! grep -q '^aws ec2 describe-spot-price-history' "$work/calls" && grep -q '^aws eks list-clusters' "$work/calls" &&
  grep -q 'On-Demand in .* at \$1.237 an hour' "$work/ex/run/wrong-price.txt" &&
  grep -q 'gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=ON_DEMAND' "$work/ex/run/session.log"; then
  ok "the gates passed: the list price was read and two g5.xlarge On-Demand planned"
else
  bad "the On-Demand control did not pass the gates: $(grep FATAL "$work/ex/run/session.log")"
fi
src="$work/ex/run/wrong-source"
# The runner works from the pinned copy alone, so what it reads and builds must be in it.
if (cd "$src" && [[ "$(python3 -B hack/wrong-answers/score.py cell /nonexistent /nonexistent)" == "no result: "* ]] && [[ -f config/release-containment/policy/policy.yaml && -f config/release-containment/rights/rbac.yaml && -x hack/model-release/install-containment.sh ]] && python3 -B hack/model-release/contain.py --help >/dev/null && [[ -x services/control-api/gradlew && -f services/control-api/Dockerfile ]] &&
  [[ "$(TARGET=eks CONTEXT=c OUT="$work/pinned" DEADLINE=0 CONTROL_API_IMAGE=x@sha256:0 bash hack/wrong-answers/run.sh 2>&1)" == "usage: run.sh"* ]]) >"$work/pinned.log" 2>&1; then
  ok "the pinned source holds the runner, its scorer and the control API"
else
  bad "the pinned source is not enough to run the study: $(tail -n 3 "$work/pinned.log")"
fi

# purchase NAME [VAR=VALUE...]: wrong_run with everything around it replaced, its calls in order in $work/order.
purchase() {
  rm -rf "$work/p"
  mkdir -p "$work/p/hack/lib"
  printf 'rebalance_off() { echo rebalance-off >>"$ORDER"; [[ -z "${NO_REBALANCE:-}" ]] || { echo "still on"; return 1; }; echo off; }\n' >"$work/p/hack/lib/capacity-rebalance.sh"
  printf 'ttl_arm() { echo "arm $3" >>"$ORDER"; TTL_SCHEDULE_NAME=t; [[ -z "${NO_TTL:-}" ]]; }\n' >"$work/p/hack/lib/gpu-ttl.sh"
  : >"$work/order"
  env SESSION_CONFIRM=yes ORDER="$work/order" LIB="$PWD/hack/lib/wrong-session.sh" EXDIR="$work/p" "$@" bash -uc '
cd "$EXDIR"
. "$LIB"
CLUSTER=c REGION=r TRAIN_GROUP=gpu WRONG_TYPE=g5.xlarge WRONG_CAPACITY=${CAPACITY:-SPOT} WRONG_COMMIT=h WRONG_MAX_PRICE=0.68
WRONG_GPU_MIN=307 WRONG_RUN_BUDGET=1000 WAIT_GPU_NODE=1 WAIT_GPU_PLUGIN=1 SESSION_CALL=1 LEASE_KEY=l GPU_TTL_FILE=$EXDIR/ttl GPU_INSTANCES_FILE=$EXDIR/instances
KILL_AT=$(($(date +%s) + ${LEFT_MIN:-600} * 60)) TTL_ROLE_ARN=x SCALED_UP="" GPU_ARMED=""
log() { :; }; ok() { echo "ok $*" >>"$EXDIR/said"; }; bad() { echo "bad $*" >>"$EXDIR/said"; }
wrong_money() { echo money >>"$ORDER"; echo "price"; [[ -z "${NO_MONEY:-}" ]]; }
wrong_runner() { echo "runner $1${WRONG_NODES:+ on $WRONG_NODES}" >>"$ORDER"; mkdir -p "$EXDIR/wrong"; echo "prediction 1: holds: x" >"$EXDIR/wrong/verdict.txt"; [[ "${FAIL_AT:-}" != "$1" ]]; }
wrong_image() { echo image >>"$ORDER"; [[ -z "${NO_IMAGE:-}" ]] || { echo "no image"; return 1; }; echo x@sha256:0; }
phase_supervisor_ready() { [[ -z "${NO_CGROUP:-}" ]]; }
phase_mono() { echo 1; }
paid_phase() { echo "phase $1" >>"$ORDER"; shift 2; "$@"; }
with_kubectl_by() { shift; "$@"; }
lease_set_gpu() { echo lease >>"$ORDER"; [[ -z "${NO_LEASE:-}" ]]; }
train_qualify_nodes() { echo "qualify $3 nodes of $5" >>"$ORDER"; [[ -z "${NO_GPUS:-}" ]] || { echo "allocatable nvidia.com/gpu None"; return 1; }; echo "n1 i-1"; echo "n2 i-2"; }
timeout() { shift 3; "$@"; }
kubectl() { [[ "$*" == *"get nodes n1 n2 "* ]] || return 1; printf "%b" "${NODE_UIDS-b-2\\na-1\\n}"; }
aws() { case "$1 $2" in "eks update-nodegroup-config") echo buy >>"$ORDER" ;; "ec2 describe-instances") echo spot >>"$ORDER" ;; esac; }
wrong_run
echo "returned $? scaled=$SCALED_UP armed=$GPU_ARMED" >>"$ORDER"'
}
order() { paste -sd' ' "$work/order"; }
expect() {
  if [[ "$(order)" == "$2" ]]; then ok "$1"; else bad "$1: want '$2', got '$(order)'"; fi
}
before="image runner prepare money rebalance-off arm 307 lease phase scale-up buy phase s0 qualify 2 nodes of 1"
purchase
expect "the purchase comes after the preparation, the price, the deadline and the lease, and every later call is bounded" "$before phase node-uids phase wronganswers runner run on a-1,b-2 phase spot-check spot returned 0 scaled=1 armed=1"
purchase CAPACITY=ON_DEMAND
expect "On-Demand goes the same way without the rebalance step" "${before/ rebalance-off/} phase node-uids phase wronganswers runner run on a-1,b-2 phase spot-check spot returned 0 scaled=1 armed=1"
purchase NO_GPUS=1
expect "nodes that do not report their GPUs end the run before anything is measured" "$before returned 1 scaled=1 armed=1"
grep -q '^bad S0: .*released now' "$work/p/said" && ok "and the session says that it releases them" || bad "S0 did not say that the nodes are released"
purchase NODE_UIDS='a-1\n'
expect "a node that is gone right after it was qualified ends the run before anything is measured" "$before phase node-uids returned 1 scaled=1 armed=1"
purchase SESSION_CONFIRM=
expect "the library refuses on its own when the session's confirmation is missing" "returned 1 scaled= armed="
purchase NO_IMAGE=1
expect "a control API that cannot be built buys nothing" "image returned 1 scaled= armed="
purchase FAIL_AT=prepare
expect "a cluster that cannot be prepared buys nothing" "image runner prepare returned 1 scaled= armed="
purchase NO_MONEY=1
expect "a price or a quota that moved buys nothing" "image runner prepare money returned 1 scaled= armed="
purchase NO_CGROUP=1
expect "a machine that cannot bound a phase buys nothing" "image runner prepare money returned 1 scaled= armed="
purchase LEFT_MIN=316
expect "too little time before the watchdog buys nothing" "image runner prepare money returned 1 scaled= armed="
purchase NO_REBALANCE=1
expect "a group that may replace its nodes buys nothing" "image runner prepare money rebalance-off returned 1 scaled= armed="
purchase NO_TTL=1
expect "a deadline that was not registered buys nothing" "image runner prepare money rebalance-off arm 307 returned 1 scaled= armed="
purchase NO_LEASE=1
expect "a lease that was not written buys nothing and leaves its deadline to be removed" "image runner prepare money rebalance-off arm 307 lease returned 1 scaled= armed=1"
purchase FAIL_AT=run
grep -q '^bad wronganswers stopped' "$work/p/said" && ok "a study that stopped is reported as stopped" || bad "a study that stopped was not reported"

# Whatever wrong_run returns, the nodes are released: train_down follows it and is the exit trap before it.
block=$(awk '/^# --- STUDY=wronganswers: what clients receive from/ { on=1 } on { print } on && /^fi$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$block" == *"trap 'train_down' EXIT"*"wrong_run || true"*$'\n  train_down\nfi' ]]; then ok "the nodes are released on every path"; else bad "the session's block does not release the nodes on every path"; fi
# The baseline does not sync serve-a, so the study is reached only through the pinned build and the serving bundle, in that order.
if [[ "$block" == *'! deploy_cluster_wait "$DEPLOY_SYNC_WAIT"'*'! serve_step serve-sync || ! serve_step serve-rehearse'*'wrong_run || true'* ]]; then
  ok "the pinned build runs and serve-a is synced before the study starts"
else
  bad "the session reaches the study without the pinned build or without serve-a's objects"
fi


# refuses NAME WANT [VAR=VALUE...]: run.sh ends with 2 before it calls anything.
refuses() {
  local name=$1 want=$2 out rc=0
  shift 2
  out="$(env -i PATH="$work/none:/usr/bin:/bin" OUT="$work/refused" DEADLINE=0 CONTROL_API_IMAGE=x@sha256:0 "$@" bash hack/wrong-answers/run.sh prepare 2>&1)" || rc=$?
  if ((rc == 2)) && [[ "$out" == *"$want"* && ! -e "$work/refused" ]]; then ok "$name"; else bad "$name: exit $rc, $out"; fi
}
refuses "the runner takes no kind cluster for EKS" "eks with a kind context" TARGET=eks CONTEXT=kind-x
refuses "the runner takes no image by tag on EKS" "by digest" TARGET=eks CONTEXT=c CONTROL_API_IMAGE=x:latest
refuses "the runner takes no rehearsal setting on EKS" "belongs to the rehearsal" TARGET=eks CONTEXT=c WRONG_REHEARSAL_REPS=1
refuses "the runner takes no other cluster for the rehearsal" "needs a kind context" TARGET=kind CONTEXT=c WRONG_REHEARSAL=1

# nodes NAME WANT NOW: the runner's own check between two cells, with the cluster holding the nodes NOW.
nodes() {
  local out rc=0
  out="$(NOW="$3" bash -uc '
TARGET=eks GPU_NODES=a-1,b-2 LOG=/dev/null
k() { [[ "$NOW" != unreadable ]] || return 1; python3 -c "
import json, os
print(json.dumps({\"items\": [{\"metadata\": {\"uid\": u.strip(\"!\")}, \"status\": {\"conditions\": [{\"type\": \"Ready\", \"status\": str(\"!\" not in u)}]}} for u in os.environ[\"NOW\"].split()]}))"; }
no_result() { echo "$1"; exit 1; }
'"$(sed -n '/^nodes_now() {/,/^}/p; /^same_nodes() {/,/^}/p' hack/wrong-answers/run.sh)"'
same_nodes r2-stale; echo same' 2>&1)" || rc=$?
  if [[ "$out" == *"$2"* ]] && (( (rc == 0) == ($(grep -c '^same$' <<<"$out")) )); then ok "$1"; else bad "$1: exit $rc, $out"; fi
}
nodes "a cell runs on the two nodes that were qualified" "same" "b-2 a-1"
nodes "a node replaced by another ends the study before the next cell" "no longer the two that were qualified" "b-2 c-3"
nodes "a node that is not Ready ends it as well" "no longer the two that were qualified" "b-2 a-1!"
nodes "nodes nobody can read are no reason to go on" "could not be read" unreadable
# Every way into a cell and the way out of it ask; a call that is gone would leave the four checks above green.
if [[ "$(grep -c '^  same_nodes "' hack/wrong-answers/run.sh)" == 5 ]]; then ok "every cell asks for its nodes before and after"; else bad "a cell does not ask for its nodes: $(grep -n 'same_nodes "' hack/wrong-answers/run.sh)"; fi

# let_go NAME WANT AFTER [FIRST]: stray_let_go against a deployment whose ReplicaSets behave as AFTER says once the label is gone.
# The Pods are "uid owned|orphan|ending"; FIRST is what is there before, and by default the release has started its own.
let_go() {
  local out
  printf '%s\n' "${4-old owned
new owned}" >"$work/pods"
  : >"$work/log"
  out="$(PODS="$work/pods" LOG="$work/log" AFTER="$3" bash -uc '
NS=n NAME=m STRAY_POD=old STRAY_UID=old
bound() { echo 1; }; sleep() { :; }; die() { echo "$1"; exit 1; }; no_result() { die "$1"; }
wait_until() { shift; "$@"; }
k() {
  case "$*" in
    *"label pod old pod-template-hash-") echo labelled >>"$LOG"; printf "%s\n" "$AFTER" >"$PODS" ;;
    *) python3 -c "
import json, os, sys
pods = [{\"metadata\": {\"uid\": u, **({\"ownerReferences\": [1]} if s == \"owned\" else {}), **({\"deletionTimestamp\": \"now\"} if s == \"ending\" else {})}} for u, s in (l.split() for l in open(os.environ[\"PODS\"]))]
print(json.dumps(next(p for p in pods if p[\"metadata\"][\"uid\"] == \"old\") if sys.argv[1] == \"one\" else {\"items\": pods}))" "$([[ "$*" == *"get pod old"* ]] && echo one || echo all)" ;;
  esac
}
'"$(sed -n '/^own_pod() {/,/^}/p; /^stray_let_go() {/,/^}/p' hack/wrong-answers/run.sh)"'
stray_let_go r1-stale; echo left behind' 2>&1)"
  if [[ "$out" == "$2" ]]; then ok "$1"; else bad "$1: $out"; fi
}
let_go "the old replica is let go once the release has one of its own" "left behind" $'old orphan\nnew owned'
let_go "a release that started nothing is found before the label is taken off" "r1-stale: the release started no replica of its own" $'old orphan' 'old owned'
if [[ -s "$work/log" ]]; then bad "the label was taken off before the release had a replica"; else ok "and the old replica keeps its label"; fi
let_go "a replica the rollout is already ending is not one left behind" "r1-stale: the ReplicaSet did not let the old replica go, or had already ended it" $'old ending\nnew owned'
let_go "a replacement that should have had no place is no result" "r1-stale: the old ReplicaSet made another replica, which the quota of two should have refused" $'old orphan\nnew owned\nmore owned'
# Every engine is rendered for a surge, because under Recreate the old one would be stopped before it could be let go.
if [[ "$(grep -c 'rollout: Surge' hack/wrong-answers/run.sh)" == 1 ]] && ! grep -q 'Recreate\|cordon' hack/wrong-answers/run.sh && grep -q 'create quota two-cards --hard=pods=2' hack/wrong-answers/rehearse-kind.sh; then
  ok "every rollout is a surge, and the rehearsal has two places as the paid run does"
else
  bad "the rollout or the two places differ from what the cells need"
fi

# install NAME WANT_ORDER WANT_RC CHANGE TOKEN: install-containment.sh against an API server that answers a forbidden change and a long token so.
install() {
  local out rc=0
  mkdir -p "$work/install"
  cat >"$work/install/kubectl" <<'EOF6'
#!/usr/bin/env bash
case "$*" in
  *"apply -k config/release-containment/"*) echo "${!#}" | sed 's#.*/##' >>"$ORDER" ;;
  *" patch pod p --dry-run=server "*"--as=system:serviceaccount:control-api:release-containment "*) said=$CHANGE ;;
  *" create token release-containment --duration=1h") said=$TOKEN ;;
  *) echo "the stub does not know: $*" >>"$ORDER" ;;
esac
[[ "${said-allowed}" == allowed ]] || { echo "$said" >&2; exit 1; }
EOF6
  chmod +x "$work/install/kubectl"
  : >"$work/order"
  out="$(PATH="$work/install:$PATH" ORDER="$work/order" CHANGE="$4" TOKEN="$5" CONTAINMENT_WAIT_S=0 bash hack/model-release/install-containment.sh c n p 2>&1)" || rc=$?
  if [[ "$(order)" == "$2" && "$rc" == "$3" ]]; then ok "$1"; else bad "$1: '$(order)', exit $rc, $out"; fi
}
by_policy="ValidatingAdmissionPolicy 'release-containment' with binding 'release-containment' denied request: no"
by_tokens="ValidatingAdmissionPolicy 'release-containment-tokens' with binding 'release-containment-tokens' denied request: no"
install "the right is given once both policies were seen to refuse" "policy rights" 0 "$by_policy" "$by_tokens"
install "a policy that is not in force yet gives no right" "policy" 1 allowed "$by_tokens"
install "a refusal by anything else gives no right" "policy" 1 "pods is forbidden: User cannot patch" "$by_tokens"
install "a token that may last longer gives no right" "policy" 1 "$by_policy" allowed
install "a server that does not answer gives no right" "policy" 1 "$by_policy" "Unable to connect to the server"
if grep -rq 'release-containment/rights' --include=*.sh hack --exclude=check-wrong-session.sh --exclude=install-containment.sh; then bad "something else gives the right"; else ok "nothing else in hack gives the right"; fi

# The release step's kubeconfig: an administrator's certificate in it would be used before the token.
mkdir -p "$work/access"
if (API_NS=a SECRETS="$work/access" bash -uc '
k() { case "$*" in "config view"*"jsonpath={.clusters[0].cluster}") echo "{\"server\":\"https://s.example\"}" ;; "-n a create token release-containment --duration=10m") echo short ;; *) return 1 ;; esac; }
'"$(sed -n '/^contain_access() {/,/^}/p' hack/wrong-answers/run.sh)"'
contain_access') && [[ "$(python3 -c 'import json, sys; c = json.load(open(sys.argv[1])); print(json.dumps([c["users"], c["clusters"]]))' "$work/access/containment.json")" == '[[{"name": "u", "user": {"token": "short"}}], [{"name": "c", "cluster": {"server": "https://s.example"}}]]' &&
  "$(stat -c %a "$work/access/containment.json")" == 600 ]]; then
  ok "the release step holds a short token and nothing else"
else
  bad "the release step's kubeconfig is not one short token: $(cat "$work/access/containment.json" 2>&1)"
fi

# late NAME WANT GONE LABEL: prepare on a cluster where the object GONE never comes; nothing may be changed there, and it is named.
late() {
  local out rc=0
  mkdir -p "$work/late"
  cat >"$work/late/kubectl" <<'EOF5'
#!/usr/bin/env bash
case " $* " in
  *" patch "* | *" create "* | *" apply "* | *" delete "* | *" label "*) echo "$*" >>"$CHANGED"; exit 1 ;;
  *"$GONE"*) echo "NotFound" >&2; exit 1 ;;
  *"jsonpath={.metadata.labels"*) echo "$TENANT" ;;
  *) echo '{"items":[{"status":{"conditions":[{"type":"Available","status":"True"},{"type":"Established","status":"True"}]}}]}' ;;
esac
EOF5
  chmod +x "$work/late/kubectl"
  : >"$work/changed"
  rm -rf "$work/lateout" "$work/lateout.secrets"
  out="$(env PATH="$work/late:$PATH" GONE="$3" TENANT="$4" CHANGED="$work/changed" TARGET=eks CONTEXT=c OUT="$work/lateout" DEADLINE=0 CONTROL_API_IMAGE=x@sha256:0 \
    bash <(sed "s#^cd .*#cd '$PWD'#; s/^OBJECT_WAIT_S=.*/OBJECT_WAIT_S=1/" hack/wrong-answers/run.sh) prepare 2>&1)" || rc=$?
  if ((rc == 1)) && [[ "$out" == *"$2"* && ("$3" == nothing-is-gone || ! -s "$work/changed") ]]; then ok "$1"; else bad "$1: exit $rc, $out; changed: $(head -n 1 "$work/changed")"; fi
}
for gone in crd/inferencedeployments namespace/serve-a gpuquotapolicy/serve-a-quota resourcequota/ secret/gateway-api-keys \
  clusterrolebinding/inferencedeployment-release-writer deploy/kueue-controller-manager application/gpu-platform-root; do
  late "a cluster without $gone is left as it is, and the study says what it lacks" "$gone" "$gone" serve-a
done
# The control: with every object there, the first change is reached and is the one that the stub refuses.
late "a cluster that holds everything is worked on" "could not turn off gpu-platform-root's automated sync" nothing-is-gone serve-a

# boundary NAME WANT REFUSES LABEL GONE: the tenant's bundle on a cluster whose apply or read answers so, as on EKS where nothing else applies it.
boundary() {
  local out
  : >"$work/log"
  out="$(NS=serve-a LOG="$work/log" REFUSES="$3" LABEL="$4" GONE="$5" bash -uc '
k() { case "$*" in
  "apply --server-side --force-conflicts --field-manager=wrong-answers -k config/tenants/serve-a") [[ "$REFUSES" != apply ]] && kustomize build "${!#}" >/dev/null ;;
  "get namespace serve-a -o jsonpath="*) echo "$LABEL" ;;
  *"$GONE"*) return 1 ;;
  "-n serve-a get role/control-api-served-revision rolebinding/control-api-served-revision") ;;
  *) echo "unknown: $*"; return 1 ;;
esac; }
'"$(sed -n '/^tenant_boundary() {/,/^}/p' hack/wrong-answers/run.sh)"'
why=""; tenant_boundary && echo "in force" || echo "$why"' 2>&1)"
  if [[ "$out" == "$2" ]]; then ok "$1"; else bad "$1: $out"; fi
}
boundary "the tenant's bundle is applied and seen" "in force" nothing serve-a nothing-is-gone
boundary "a bundle that is refused is named" "it was not applied" apply serve-a nothing-is-gone
boundary "a tenant label that did not stay is named" "namespace/serve-a carries tenant label '' and not serve-a" nothing "" nothing-is-gone
boundary "a right that is not there is named" "the control API's right to read an engine Pod is not there" nothing serve-a role/control-api-served-revision
# The rehearsal once applied the bundle itself, passed, and left the paid cluster without it.
prepare_body="$(sed -n '/^prepare() {/,/^}/p' hack/wrong-answers/run.sh)"
if grep -q 'wait_until 60 tenant_boundary || die' <<<"$prepare_body" && ! grep -q 'config/tenants' hack/wrong-answers/rehearse-kind.sh &&
  (. hack/lib/wrong-session.sh && [[ " ${WRONG_SOURCE[*]} " == *" config/tenants/serve-a "* ]]); then
  ok "the study applies the bundle on both clusters, and the staged source holds it"
else
  bad "the bundle is applied by something other than the study, or is not in the staged source"
fi

if ((fails > 0)); then echo "$fails check(s) failed"; exit 1; fi
