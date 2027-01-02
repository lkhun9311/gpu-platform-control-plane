#!/usr/bin/env bash
#
# Runs STUDY=late against stubs: its refusals come before anything is created, and its purchase follows its gates.
#
# Run this test with bash hack/test/check-late-session.sh.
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
# The real one, which the session only looks for before it builds anything.
ln -s "$(command -v go)" "$work/bin/go"

cp hack/eks-gitops-session.sh "$work/repo/hack/"
mkdir -p "$work/repo/infra/aws/bootstrap" && cp infra/aws/bootstrap/variables.tf "$work/repo/infra/aws/bootstrap/"
cp -R hack/lib "$work/repo/hack/"
mkdir -p "$work/repo/experiments/a10g-capacity"
cp -R hack/autoscale-late "$work/repo/hack/"
cp -R experiments/a10g-capacity/kit "$work/repo/experiments/a10g-capacity/"
cp -R experiments/gateway-sustained-capacity "$work/repo/experiments/"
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
    GPUAAS_LAB_ENV=/nonexistent SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=late LATE_CONFIRM=2xg5.xlarge TTL_MINUTES=661 EXDIR="$work/ex/run" "$@" \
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
session "without the study's confirmation" "STUDY=late needs LATE_CONFIRM=2xg5.xlarge" LATE_CONFIRM=
session "with a yes that names no purchase" "STUDY=late needs LATE_CONFIRM=2xg5.xlarge" LATE_CONFIRM=yes
session "with a short TTL" "needs TTL_MINUTES of at least 661" TTL_MINUTES=660
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "with SERVE" "would buy GPUs twice" SERVE=yes TTL_MINUTES=700
session "with a higher price ceiling" "is not a lower price" LATE_MAX_PRICE=0.69
session "with a price that is no number" "is not a lower price" LATE_MAX_PRICE=0.4x
session "with a higher cost cap" "is not a lower one" LATE_COST_CAP=26
session "with a cap the deadlines exceed" "above the cap of" LATE_COST_CAP=20
session "with a TTL that costs more than the cap" "above the cap of" TTL_MINUTES=1100
session "with another mode's price setting" "does not read MAX_SPOT_PRICE" MAX_SPOT_PRICE=0.4
for v in LATE_REHEARSAL=1 LATE_REHEARSAL_REPS=1 LATE_ENGINE=x LATE_CLIENT_IMAGE=x LATE_ENGINE_WAIT_S=1 LATE_OBJECT_WAIT_S=1 LATE_SIGNAL_WAIT_S=1 LATE_NODES=x; do
  session "with the rehearsal's ${v%%=*}" "refuses ${v%%=*}: it belongs to the kind rehearsal" "$v"
done
session "with a Spot price above the ceiling in one zone" "over the ceiling" STUB_SPOT=0.69
session "with a Spot quota that does not hold two nodes" "more are needed" STUB_QUOTA=7.0
session "with a credential that ends first" "the credential expires in" STUB_CRED_MINUTES=690
gt -C "$work/origin.git" update-ref -d refs/heads/deploy
session "with no deploy branch for Argo CD to run" "origin has no deploy branch"
gt -C "$work/repo" push -q origin deploy
echo x >"$work/repo/dirty"
session "with uncommitted changes" "the working tree has uncommitted changes"
rm "$work/repo/dirty"
# The control: with every gate passed the session goes on, and the first call after them that the stub refuses is what ends it.
session "with everything in order, up to the account's clusters" "could not"
grep -q 'could not .*kill\|kill switch watchdog' "$work/ex/run/session.log" && bad "the control met another session's watchdog on this machine and shows nothing"
if grep -q '^aws ec2 describe-spot-price-history' "$work/calls" && grep -q '^aws eks list-clusters' "$work/calls" && [[ -s "$work/ex/run/late-price.txt" ]] &&
  grep -q 'gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT' "$work/ex/run/session.log"; then
  ok "the gates passed: the price was read and two g5.xlarge on Spot planned"
else
  bad "the control did not pass the gates: $(grep FATAL "$work/ex/run/session.log")"
fi
src="$work/ex/run/late-source"
# The runner works from the pinned copy alone, so what it reads and builds must be in it.
if (cd "$src" && [[ "$(python3 -B hack/autoscale-late/score.py start /nonexistent)" == "no result: "* ]] && [[ -f hack/lib/argo-auto.sh ]] &&
  [[ -f experiments/gateway-sustained-capacity/contract.json && -f hack/autoscale-late/eks-nodes.sh ]] && CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$work/capacityrun" ./cmd/capacityrun) >"$work/pinned.log" 2>&1; then
  ok "the pinned source holds the runner, its scorer and the sender's source"
else
  bad "the pinned source is not enough to run the study: $(tail -n 3 "$work/pinned.log")"
fi

# purchase NAME [VAR=VALUE...]: late_run with everything around it replaced, its calls in order in $work/order.
purchase() {
  rm -rf "$work/p"
  mkdir -p "$work/p/hack/lib"
  printf 'rebalance_off() { echo rebalance-off >>"$ORDER"; [[ -z "${NO_REBALANCE:-}" ]] || { echo "still on"; return 1; }; echo off; }\n' >"$work/p/hack/lib/capacity-rebalance.sh"
  printf 'ttl_arm() { echo "arm $3" >>"$ORDER"; TTL_SCHEDULE_NAME=t; [[ -z "${NO_TTL:-}" ]]; }\n' >"$work/p/hack/lib/gpu-ttl.sh"
  : >"$work/order"
  env SESSION_CONFIRM=yes ORDER="$work/order" LIB="$PWD/hack/lib/late-session.sh" EXDIR="$work/p" "$@" bash -uc '
cd "$EXDIR"
. "$LIB"
CLUSTER=c REGION=r TRAIN_GROUP=gpu LATE_TYPE=g5.xlarge LATE_COMMIT=h LATE_MAX_PRICE=0.68
LATE_GPU_MIN=555 LATE_RUN_BUDGET=1000 WAIT_GPU_NODE=1 WAIT_GPU_PLUGIN=1 SESSION_CALL=1 LEASE_KEY=l GPU_TTL_FILE=$EXDIR/ttl GPU_INSTANCES_FILE=$EXDIR/instances
KILL_AT=$(($(date +%s) + ${LEFT_MIN:-600} * 60)) TTL_ROLE_ARN=x SCALED_UP="" GPU_ARMED=""
log() { :; }; ok() { echo "ok $*" >>"$EXDIR/said"; }; bad() { echo "bad $*" >>"$EXDIR/said"; }
late_money() { echo money >>"$ORDER"; echo "price"; [[ -z "${NO_MONEY:-}" ]]; }
late_runner() { echo "runner $1" >>"$ORDER"; mkdir -p "$EXDIR/late"; echo "prediction 1: holds: x" >"$EXDIR/late/verdict.txt"; [[ "${FAIL_AT:-}" != "$1" ]]; }
phase_supervisor_ready() { [[ -z "${NO_CGROUP:-}" ]]; }
phase_mono() { echo 1; }
paid_phase() { echo "phase $1" >>"$ORDER"; shift 2; "$@"; }
with_kubectl_by() { shift; "$@"; }
lease_set_gpu() { echo lease >>"$ORDER"; [[ -z "${NO_LEASE:-}" ]]; }
train_qualify_nodes() { echo "qualify $3 nodes of $5" >>"$ORDER"; [[ -z "${NO_GPUS:-}" ]] || { echo "allocatable nvidia.com/gpu None"; return 1; }; echo "n1 i-1"; echo "n2 i-2"; }
aws() { case "$1 $2" in "eks update-nodegroup-config") echo buy >>"$ORDER" ;; "ec2 describe-instances") echo spot >>"$ORDER"; printf "${SPOT_SAYS:-}"; [[ -z "${NO_SPOT_ANSWER:-}" ]] ;; esac; }
late_run
echo "returned $? scaled=$SCALED_UP armed=$GPU_ARMED" >>"$ORDER"'
}
order() { paste -sd' ' "$work/order"; }
expect() {
  if [[ "$(order)" == "$2" ]]; then ok "$1"; else bad "$1: want '$2', got '$(order)'"; fi
}
before="runner prepare money rebalance-off arm 555 lease phase scale-up buy phase s0 qualify 2 nodes of 1"
purchase
expect "the purchase comes after the preparation, the price, the deadline and the lease, and every later call is bounded" "$before phase late runner run phase spot-check spot returned 0 scaled=1 armed=1"
purchase NO_GPUS=1
expect "nodes that do not report their GPUs end the run before anything is measured" "$before returned 1 scaled=1 armed=1"
grep -q '^bad S0: .*released now' "$work/p/said" && ok "and the session says that it releases them" || bad "S0 did not say that the nodes are released"
purchase SESSION_CONFIRM=
expect "the library refuses on its own when the session's confirmation is missing" "returned 1 scaled= armed="
purchase FAIL_AT=prepare
expect "a cluster that cannot be prepared buys nothing" "runner prepare returned 1 scaled= armed="
purchase NO_MONEY=1
expect "a price or a quota that moved buys nothing" "runner prepare money returned 1 scaled= armed="
purchase NO_CGROUP=1
expect "a machine that cannot bound a phase buys nothing" "runner prepare money returned 1 scaled= armed="
purchase LEFT_MIN=560
expect "too little time before the watchdog buys nothing" "runner prepare money returned 1 scaled= armed="
purchase NO_REBALANCE=1
expect "a group that may replace its nodes buys nothing" "runner prepare money rebalance-off returned 1 scaled= armed="
purchase NO_TTL=1
expect "a deadline that was not registered buys nothing" "runner prepare money rebalance-off arm 555 returned 1 scaled= armed="
purchase NO_LEASE=1
expect "a lease that was not written buys nothing and leaves its deadline to be removed" "runner prepare money rebalance-off arm 555 lease returned 1 scaled= armed=1"
purchase SPOT_SAYS=i-1
grep -q '^bad late: a Spot node was taken back during the run: i-1' "$work/p/said" && ok "a reclaimed node is named in the session's record" || bad "a reclaimed node was not named"
purchase NO_SPOT_ANSWER=1
grep -q '^bad late: whether a Spot node was taken back could not be asked' "$work/p/said" && ok "a Spot check that failed without a word is not read as no reclamation" || bad "a failed Spot check passed"
# The study's own question comes before every measurement and after the last, or a verdict could rest on a node nobody asked about.
asks=$(grep -c '^ *nodes_kept "' hack/autoscale-late/run.sh)
last=$(grep -n 'nodes_kept "after the last measurement"' hack/autoscale-late/run.sh | cut -d: -f1)
score=$(grep -n 'score.py" study' hack/autoscale-late/run.sh | cut -d: -f1)
if [[ "$asks" == 4 && -n "$last" && "$last" -lt "$score" ]]; then ok "the study asks about its nodes before each measurement and before its verdict"; else bad "the study can score without asking about its nodes"; fi
purchase FAIL_AT=run
grep -q '^bad late stopped' "$work/p/said" && ok "a study that stopped is reported as stopped" || bad "a study that stopped was not reported"

# Whatever late_run returns, the nodes are released: train_down follows it and is the exit trap before it.
block=$(awk '/^# --- STUDY=late: when a second engine comes too late/ { on=1 } on { print } on && /^fi$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$block" == *"trap 'train_down' EXIT"*"late_run || true"*$'\n  train_down\nfi' ]]; then ok "the nodes are released on every path"; else bad "the session's block does not release the nodes on every path"; fi
# The baseline does not sync serve-a, so the study is reached only through the pinned build and the serving bundle, in that order.
if [[ "$block" == *'! deploy_cluster_wait "$DEPLOY_SYNC_WAIT"'*'! serve_step serve-sync || ! serve_step serve-rehearse'*'late_run || true'* ]]; then
  ok "the pinned build runs and serve-a is synced before the study starts"
else
  bad "the session reaches the study without the pinned build or without serve-a's objects"
fi

# nodes NAME WANT ARGS [VAR=VALUE...]: eks-nodes.sh against a group that holds $GROUP, its writes in $work/writes and its record in $work/seen.
nodes() {
  local name=$1 want=$2 args=$3 out rc=0
  shift 3
  mkdir -p "$work/nodes"
  cat >"$work/nodes/aws" <<'EOF3'
#!/usr/bin/env bash
case "$*" in
  "ec2 describe-instances --filters "*) [ -z "${NO_ANSWER:-}" ] || { echo denied >&2; exit 254; }; printf "${ROWS:-}" ;;
  "eks describe-nodegroup"*nodegroup.labels*) echo "${LABEL-true}" ;;
  "eks describe-nodegroup"*) echo "${GROUPS_NAMED-eks-gpu-1}" ;;
  "autoscaling describe-auto-scaling-groups"*MaxSize*) echo 2 ;;
  "autoscaling describe-auto-scaling-groups"*) tr ' ' '\t' <"$STATE" ;;
  "autoscaling terminate-instance-in-auto-scaling-group"*) echo "end $4" >>"$WRITES" ;;
  "autoscaling set-desired-capacity"*) echo "want $6" >>"$WRITES"; [ -n "${NO_SPOT:-}" ] || echo "$(cat "$STATE") i-0c" >"$STATE" ;;
  *) exit 1 ;;
esac
EOF3
  printf '#!/usr/bin/env bash\necho aws:///z/%s\n' "${NODE_ID:-i-0b}" >"$work/nodes/kubectl"
  chmod +x "$work/nodes/aws" "$work/nodes/kubectl"
  : >"$work/writes"
  tr ' ' '\n' <<<"${SEEN:-}" >"$work/seen"
  echo "$GROUP" >"$work/state"
  # shellcheck disable=SC2086 # the arguments are words
  out="$(env "$@" PATH="$work/nodes:$PATH" STATE="$work/state" WRITES="$work/writes" NODES_POLL=0 CONTEXT=c REGION=r NODE_GROUP=gpu GPU_INSTANCES_FILE="$work/seen" \
    bash hack/autoscale-late/eks-nodes.sh $args 2>&1)" || rc=$?
  if [[ "$rc|$(paste -sd' ' "$work/writes")|$(grep . "$work/seen" | sort -u | paste -sd' ')" == "$want" ]]; then ok "$name"; else bad "$name: want '$want', got '$rc|$(paste -sd' ' "$work/writes")|$(grep . "$work/seen" | sort -u | paste -sd' ')': $out"; fi
}
GROUP="i-0a i-0b" nodes "the named node is ended and the group's size goes down with it" "0|end i-0b|i-0a i-0b" "down n2"
NODE_ID=i-0d GROUP="i-0a i-0b" nodes "a node of another group is not ended" "1||i-0a i-0b" "down n2"
GROUP="i-0b" nodes "the only node is not ended" "1||i-0b" "down n2"
GROUP="i-0a" nodes "a second node is asked for, seen and written down for the release" "0|want 2|i-0a i-0c" up
GROUP="i-0a i-0b" nodes "a third node is never asked for" "1||" up
GROUP="i-0a" nodes "a node that Spot does not give is a failure" "1|want 2|" up NO_SPOT=1
GROUP="i-0a i-0b" nodes "a node group with two scaling groups is refused" "1||" "down n2" GROUPS_NAMED="g1 g2"

both='i-0a\tNone\ni-0b\tNone\n'
GROUP="i-0a i-0b" SEEN="i-0a i-0b" nodes "two nodes that stayed are said to have" "0||i-0a i-0b" kept ROWS="$both"
GROUP="i-0a i-0b" SEEN="i-09 i-0a i-0b" nodes "a node the study ended itself is not a reclaimed one" "0||i-09 i-0a i-0b" kept ROWS="${both}i-09\tClient.UserInitiatedShutdown\n"
GROUP="i-0a i-0c" SEEN="i-0a i-0b" nodes "a node put in the place of another is refused and written down for the release" "1||i-0a i-0b i-0c" kept ROWS="${both}i-0c\tNone\n"
GROUP="i-0a" SEEN="i-0a i-0b" nodes "a node that Spot took back and the group dropped is refused" "1||i-0a i-0b" kept ROWS='i-0a\tNone\ni-0b\tServer.SpotInstanceTermination\n'
GROUP="i-0a i-0b" SEEN="i-0a i-0b" nodes "a node named as taken back is refused while the group still lists it" "1||i-0a i-0b" kept ROWS='i-0a\tNone\ni-0b\tServer.SpotInstanceTermination\n'
GROUP="i-0a" SEEN="i-0a i-0b" nodes "one node left is refused before AWS says why" "1||i-0a i-0b" kept ROWS="$both"
GROUP="i-0a i-0b" SEEN="i-0a i-0b" nodes "a call that failed is not an answer" "1||i-0a i-0b" kept NO_ANSWER=1
GROUP="i-0a i-0b" SEEN="i-0a i-0b" nodes "an empty answer is not an answer" "1||i-0a i-0b" kept ROWS=
GROUP="" SEEN="i-0a i-0b" nodes "a group that cannot be read is refused" "1||i-0a i-0b" kept ROWS="$both"

GROUP="" nodes "the check before the purchase changes nothing" "0||" check
GROUP="" nodes "a group whose nodes the study would not find is refused before the purchase" "1||" check LABEL=None

# runner NAME STEP WANT [VAR=VALUE...]: run.sh against a cluster made up of canned answers; it ends with WANT, and what it stopped on is its own word.
# The cluster is one where things appear in time: what $LATE names is not there until it was asked for $AFTER times.
# A command that uses it before then fails, as on a real cluster, and is written to $EARLY.
runner() {
  local name=$1 step=$2 want=$3 out rc=0
  shift 3
  mkdir -p "$work/cluster"
  cat >"$work/cluster/kubectl" <<'EOF4'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$KCALLS"
ref=sha256:$(printf '%064d' 1)
available='"status":{"conditions":[{"type":"Available","status":"True"},{"type":"Established","status":"True"}]}'
line="$*"
if [ -n "${LATE:-}" ] && [ "$(wc -l <"$ASKED")" -lt "${AFTER:-0}" ]; then
  case "$line" in
    *" get "*"$LATE"*"-o json") echo x >>"$ASKED"; echo "NotFound: $LATE" >&2; exit 1 ;;
    *" $LATE"* | *" ${LATE/\// }"*) echo "$line" >>"$EARLY"; echo "NotFound: $LATE" >&2; exit 1 ;;
  esac
fi
case "$line" in
  *" get pods -l control-plane=controller-manager -o json") printf '{"items":[{"metadata":{},"status":{"containerStatuses":[{"name":"manager","imageID":"r/o@%s"}]}}]}\n' "${RUNS:-$ref}" ;;
  *" get pods -l app.kubernetes.io/component=gateway -o json") printf '{"items":[{"metadata":{},"status":{"containerStatuses":[{"name":"gateway","imageID":"r/g@%s"}]}}]}\n' "$ref" ;;
  *" get deploy -l "*"-o json" | *" get svc -l "*"-o json") printf '{"items":[{%s}]}\n' "$available" ;;
  *" get crd/"*"-o json" | *" get deploy/kueue"*"-o json" | *" get namespace/"*"-o json" | *" get gpuquotapolicy/"*"-o json" | *" get resourcequota/"*"-o json" | *" get secret/"*"-o json" | *" get application/"*"-o json")
    printf '{%s}\n' "$available" ;;
  *" -n late-client apply -f -" | *" apply -f -")
    text=$(cat)
    # A new namespace has no ServiceAccount at first, and the server refuses a Pod until it has one.
    if [[ "$text" == *"name: client,"* && "$(wc -l <"$ACCOUNT")" -lt "${NO_ACCOUNT:-0}" ]]; then
      echo x >>"$ACCOUNT"
      echo 'pods "client" is forbidden: serviceaccount "default" not found' >&2
      exit 1
    fi ;;
  *"client.py route "*) printf '%s\n' "${ROUTE:-routed}"; [ -z "${ROUTE:-}" ] ;;
  *"get deploy -l control-plane=controller-manager -o name") echo deployment.apps/op ;;
  *"get deployment.apps/op -o jsonpath={.spec.template.spec.containers[0].args}") echo '["--leader-elect"]' ;;
  *"get resourcequota"*) echo '{"requests.nvidia.com/gpu": "2"}' ;;
  *"get application"*) echo '{"spec":{}}' ;;
  *"get deploy late -o json")
    printf '{"spec":{"template":{"spec":{"containers":[{"args":["x"%s],"lifecycle":{"preStop":{"sleep":{"seconds":60}}}}],"volumes":[{"hostPath":{"path":"/var/lib/gpuaas/hf-cache/serve-a-u"}}]}}}}\n' "${ENGINE_ARG-,\"--shutdown-timeout=25\"}" ;;
  *"exec client -- sha256sum "*"${SPOILED:-/none}") echo "spoiled  -" ;;
  *"exec client -- sha256sum "*) f=$(basename "${@: -1}"); cat "$KSUMS/$f" ;;
  *"exec -i client -- sh -c cat"*) sha256sum | sed 's/-$//' >"$KSUMS/$(basename "${@: -1}")" ;;
  *"get svc -l app.kubernetes.io/component=gateway"*) echo gateway ;;
  *"get nodes -l platform.lkhun9311.github.io/train=true"*) printf '%b' "${NODES-n1 1\nn2 1\n}" ;;
  *" patch inferencedeployment late "*) [[ "$line" =~ minReplicas\"?:\ *([0-9]+) ]] && echo "${BASH_REMATCH[1]}" >"$KSUMS/engines" ;;
  *"get pods -l app.kubernetes.io/instance=late -o json")
    # With COME set the engines a patch asked for are there at once.
    n=0
    [ -z "${COME:-}" ] || n=$(cat "$KSUMS/engines" 2>/dev/null || echo 0)
    items=$(for i in $(seq 1 "$n"); do printf '{"metadata":{"name":"e%s"},"spec":{"nodeName":"n%s"},"status":{"podIP":"10.0.0.%s","conditions":[{"type":"Ready","status":"True"}]}}\n' "$i" "$i" "$i"; done | paste -sd,)
    printf '{"items":[%s]}\n' "$items" ;;
  *"client.py answer "*) echo '" Paris"' ;;
  *'"ScalingActive"'*.reason*) echo "${SIGNALS-SignalsRead}" ;;
  *'"ScalingActive"'*.message*) echo "holding replicas: the queue is not a gauge" ;;
  *"client -- sh -c exec /work/capacityrun"*) echo "a load was sent" >&2; exit 1 ;;
esac
EOF4
  chmod +x "$work/cluster/kubectl"
  rm -rf "$work/study" "$work/sums"
  mkdir -p "$work/sums"
  : >"$work/kcalls"
  : >"$work/asked"
  : >"$work/early"
  : >"$work/account"
  [[ -z "${PLANNED:-}" ]] || { mkdir -p "$work/study" && echo '{}' >"$work/study/plan.json"; }
  out="$(env "$@" PATH="$work/cluster:$PATH" KCALLS="$work/kcalls" KSUMS="$work/sums" ASKED="$work/asked" EARLY="$work/early" ACCOUNT="$work/account" \
    OPERATOR_IMAGE="r/o@sha256:$(printf '%064d' 1)" GATEWAY_IMAGE="r/g@sha256:$(printf '%064d' 1)" CONTEXT=c OUT="$work/study" DEADLINE=$(($(date +%s) + 9999)) LATE_NODES="$work/nodes-ok" LATE_ENGINE_WAIT_S=0 LATE_SIGNAL_WAIT_S=0 LATE_OBJECT_WAIT_S="${OBJECT_WAIT:-20}" \
    timeout 100 bash hack/autoscale-late/run.sh "$step" 2>&1)" || rc=$?
  if [[ "$rc" == "${want%% *}" && "$out" == *"${want#* }"* ]]; then ok "$name"; else bad "$name: want '$want', got $rc: $(tail -n 3 <<<"$out") $(tail -n 3 "$work/study/run.log")"; fi
}
echo 'exit 0' >"$work/nodes-ok"
runner "a cluster in order is prepared without a GPU" prepare "0 prepared without a GPU"
grep -q -- '--engine-weight-cache-dir=/var/lib/gpuaas/hf-cache' "$work/kcalls" && ok "and the operator keeps the weights on the node" || bad "the operator was not told to keep the weights"
keyless() { [[ -d "$work/study" && -z "$(find "$work/study" -name '*.secret')" ]] && ! grep -rqE 'late-[0-9a-f]{24}' "$work/study"; }
keyless && ok "and the gateway key stays out of the evidence" || bad "the evidence holds the gateway key"
# Mutation that turns this red: hand the key over through a file in the evidence directory.
runner "a setup that fails with the key in hand is a failure" prepare "1 key arrived changed" SPOILED=key.secret
keyless && ok "and its evidence holds no gateway key either" || bad "the evidence of a failed setup holds the gateway key"
runner "an operator that lets engines abort their streams buys nothing" prepare "1 older than this study" ENGINE_ARG=
# Each object the runner does not make itself comes late once, and nothing may use it before it was seen.
# The names are written here and not read from the runner, or one it forgot would be forgotten here too.
for object in crd/inferencedeployments.platform.lkhun9311.github.io crd/gpuquotapolicies.platform.lkhun9311.github.io namespace/serve-a gpuquotapolicy/serve-a-quota \
  resourcequota/gpuquota-serve-a-quota secret/gateway-api-keys "deploy -l control-plane=controller-manager" "deploy -l app.kubernetes.io/component=gateway" \
  "svc -l app.kubernetes.io/component=gateway" deploy/kueue-controller-manager application/gpu-platform-root application/gpu-platform-operator \
  application/gpu-platform-gateway application/gpu-platform-crds; do
  runner "$object that comes late is waited for" prepare "0 prepared without a GPU" LATE="$object" AFTER=1
  [[ -s "$work/asked" && ! -s "$work/early" ]] || bad "$object was used before it was there: $(head -n 1 "$work/early")"
done
OBJECT_WAIT=1 runner "an object that never comes is named" prepare "1 the cluster lacks what this study works on: namespace/serve-a: not there" LATE=namespace/serve-a AFTER=999
grep -qE ' (label|patch|apply|delete) ' "$work/kcalls" && bad "and the cluster was changed before that" || ok "and nothing in the cluster was changed before that"
OBJECT_WAIT=1 runner "an operator of another build is refused by its digest" prepare "1 the manager runs" RUNS=sha256:older
runner "a client Pod refused while its namespace has no ServiceAccount is asked for again" prepare "0 prepared without a GPU" NO_ACCOUNT=1
OBJECT_WAIT=0 runner "one GPU node is not enough" run "1 S0: want two nodes" NODES="n1 1\\n"
OBJECT_WAIT=0 runner "a node without its GPU is not enough" run "1 S0: want two nodes" NODES="n1 1\\nn2 \\n"
PLANNED=1 runner "a plan from an earlier attempt is not used" run "1 already holds a plan"
runner "engines that never come end the study" run "1 there were not 2 Ready engine(s)"
runner "an operator that cannot read the engine ends the study" run "1 does not read the engine's signals: holding replicas: the queue is not a gauge" COME=1 SIGNALS=MetricsUnavailable
grep -q capacityrun "$work/kcalls" && bad "and a load was sent before that" || ok "and no load was sent before that"
runner "one that reads it goes on to the load" run "1 the calibration's load failed" COME=1

((fails == 0)) || { echo "$fails failed"; exit 1; }
echo "every check passed"
