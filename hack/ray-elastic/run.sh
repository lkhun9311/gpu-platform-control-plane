#!/usr/bin/env bash
# Preempts and readmits an autoscaled RayJob on kind, with a real KubeRay operator and the real Ray autoscaler, under
# two builds of one Kueue commit: as released (fix) and with the reconciler change of kueue#19219 reverted (revert).
# The registration is 2026-12-25-preempt-readmit/README.md; score.py judges what this script records.
#
#   hack/ray-elastic/run.sh OUT_DIR
#   REPS=5            repetitions of each arm, interleaved
#   EXTRA=2           more repetitions of an arm allowed to replace invalid ones
#   HOLD=300          seconds the smaller preemptor keeps its quota after the RayJob is readmitted
#   WORK=DIR          where Kueue is cloned and built; reused when it already holds the pinned commit
#
# It writes its own kubeconfig under WORK and never reads ~/.kube.
set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=hack/lib/kind-owned.sh
. "$HERE/../lib/kind-owned.sh" || exit 2

OUT=${1:?usage: hack/ray-elastic/run.sh OUT_DIR}
CLUSTER=${CLUSTER:-ray-elastic}
REPS=${REPS:-5} EXTRA=${EXTRA:-2} HOLD=${HOLD:-300}
WORK=${WORK:-${TMPDIR:-/tmp}/ray-elastic}
# The build changes directory, so a relative path would name another folder there.
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
# The runner deletes and resets folders in here, so it takes an empty folder or one it marked itself, never a project's.
if [ ! -e "$WORK/.ray-elastic-work" ]; then
  [ -z "$(ls -A "$WORK")" ] || { echo "refuse: WORK=$WORK holds files this runner did not make" >&2; exit 1; }
  touch "$WORK/.ray-elastic-work"
fi
KCFG=$WORK/kubeconfig-$CLUSTER

KUEUE_REPO=https://github.com/kubernetes-sigs/kueue
KUEUE_COMMIT=48134195f871750f3274c47794605e682c3b5000
FIX_COMMIT=e6f33722005a1600dfdda080ba0d25829e6ab661
FIX_FILE=pkg/controller/jobframework/reconciler.go
FIX_SYMBOL=admittedSliceReplacedByProbe
GATES=ElasticJobsViaWorkloadSlices=true,ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp=true
KUBERAY_VERSION=v1.8.0
KUBERAY_IMAGE=quay.io/kuberay/operator@sha256:78b4c221cce3b03723baa0f74f4bff072671db521bc099fe16c6d34fc1f476f6
RAY_IMAGE=us-central1-docker.pkg.dev/k8s-staging-images/kueue/ray-project-mini@sha256:8a0bb5dea8e3218438856cd7c8a856049dd12b3117badee5d63d65acfde73df1
BASE_IMAGE=gcr.io/distroless/static@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
# kind load names images by tag, so the pinned digests get local tags inside the cluster.
RAY_TAG=ray-elastic/ray:pinned KUBERAY_TAG=ray-elastic/kuberay:pinned

if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT")" ]; then
  echo "refuse: $OUT is not empty, and an earlier run's rows would mix into this one's verdict" >&2
  exit 1
fi
mkdir -p "$OUT" "$WORK"
OUT=$(cd "$OUT" && pwd)
log() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$OUT/run.log"; }
k() { kubectl --kubeconfig "$KCFG" --context "kind-$CLUSTER" "$@"; }

BG=()
cleanup() {
  local p rc=0
  for p in "${BG[@]}"; do kill "$p" 2>/dev/null || true; done
  ko_delete "$CLUSTER" "$KO_MARK" "$KCFG" || rc=1
  return $rc
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# The cluster comes first, so a name that belongs to someone else stops the run before anything is built.
ko_create "$CLUSTER" "$KO_MARK" --image "$NODE_IMAGE" --kubeconfig "$KCFG" --wait 180s 2>>"$OUT/run.log" || {
  echo "could not create the kind cluster $CLUSTER; see $OUT/run.log" >&2
  exit 1
}

# ---- build both arms from one commit with one toolchain, so the reverted hunk is the only difference between them
fetch_source() {
  local dir=$1
  [ -d "$dir/.git" ] || git clone -q --filter=blob:none "$KUEUE_REPO" "$dir"
  git -C "$dir" checkout -q --force --detach "$KUEUE_COMMIT"
  git -C "$dir" clean -fdq
}
build_arm() {
  local arm=$1 dir=$WORK/src-$1 has=0
  fetch_source "$dir"
  # Only the reconciler hunk is taken back; the tests of that commit do not reach the binary.
  [ "$arm" = fix ] || git -C "$dir" show "$FIX_COMMIT" -- "$FIX_FILE" | git -C "$dir" apply -R
  git -C "$dir" diff >"$OUT/kueue-$arm.diff"
  # The build path is trimmed and the version is fixed, so the two binaries differ only by the source.
  (cd "$dir" && CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$WORK/img-$arm/manager" ./cmd/kueue)
  # An arm built from the wrong tree would still run and would look like a result, so the binary itself is asked.
  go tool nm "$WORK/img-$arm/manager" >"$WORK/nm-$arm"
  if grep -q "$FIX_SYMBOL" "$WORK/nm-$arm"; then has=1; fi
  case $arm:$has in fix:1 | revert:0) ;; *) log "refuse: the $arm binary has the wrong $FIX_SYMBOL state ($has)"; exit 1 ;; esac
  printf 'FROM %s\nCOPY manager /manager\nUSER 65532:65532\nENTRYPOINT ["/manager"]\n' "$BASE_IMAGE" >"$WORK/img-$arm/Dockerfile"
  docker build -q -t "ray-elastic/kueue:$arm" "$WORK/img-$arm" >/dev/null
}
mkdir -p "$WORK/img-fix" "$WORK/img-revert"
log "building Kueue ${KUEUE_COMMIT:0:9}, as is and without the change of ${FIX_COMMIT:0:9}"
build_arm fix
build_arm revert
grep -q "kuberay/ray-operator $KUBERAY_VERSION\$" "$WORK/src-fix/go.mod" || { log "refuse: Kueue's go.mod no longer names KubeRay $KUBERAY_VERSION"; exit 1; }
# The operator's manifests come from the Go module Kueue pins, whose content go.sum checks.
KUBERAY_DIR=$(cd "$WORK/src-fix" && go mod download -json "github.com/ray-project/kuberay/ray-operator@$KUBERAY_VERSION" | jq -r .Dir)

docker pull -q "$RAY_IMAGE" >/dev/null
docker pull -q "$KUBERAY_IMAGE" >/dev/null
docker tag "$RAY_IMAGE" "$RAY_TAG"
docker tag "$KUBERAY_IMAGE" "$KUBERAY_TAG"
for i in "$RAY_TAG" "$KUBERAY_TAG" ray-elastic/kueue:fix ray-elastic/kueue:revert; do
  # An archive of one platform, because kind load fails on an index whose other platforms were never pulled.
  docker save --platform linux/amd64 "$i" -o "$WORK/image.tar"
  kind load image-archive "$WORK/image.tar" --name "$CLUSTER" >>"$OUT/run.log" 2>&1
done
rm -f "$WORK/image.tar"

# ---- operators
rm -rf "$WORK/deploy" && mkdir -p "$WORK/deploy/kueue" "$WORK/deploy/kuberay"
cp -r "$KUBERAY_DIR/config" "$WORK/deploy/kuberay/config" && chmod -R u+w "$WORK/deploy/kuberay"
cat >"$WORK/deploy/kueue/kustomization.yaml" <<EOF
resources: [../../src-fix/config/default]
images:
- {name: us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue, newName: ray-elastic/kueue, newTag: fix}
patches:
- target: {kind: Deployment, name: kueue-controller-manager}
  patch: |-
    - {op: replace, path: /spec/template/spec/containers/0/imagePullPolicy, value: IfNotPresent}
    - op: replace
      path: /spec/template/spec/containers/0/args
      value: ["--config=/controller_manager_config.yaml", "--zap-log-level=4", "--feature-gates=$GATES"]
EOF
cat >"$WORK/deploy/kuberay/kustomization.yaml" <<EOF
namespace: kuberay
resources: [namespace.yaml, config/default]
images:
- {name: quay.io/kuberay/operator, newName: ray-elastic/kuberay, newTag: pinned}
EOF
printf 'apiVersion: v1\nkind: Namespace\nmetadata: {name: kuberay}\n' >"$WORK/deploy/kuberay/namespace.yaml"
kubectl kustomize "$WORK/deploy/kuberay" | k apply --server-side -f - >>"$OUT/run.log"
k -n kuberay rollout status deploy/kuberay-operator --timeout=180s >>"$OUT/run.log"
kubectl kustomize "$WORK/deploy/kueue" | k apply --server-side -f - >>"$OUT/run.log"
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=180s >>"$OUT/run.log"

{
  echo "kueue_commit $KUEUE_COMMIT"
  echo "reverted_in_revert_arm $FIX_COMMIT $FIX_FILE"
  echo "feature_gates $GATES"
  echo "kuberay_operator $KUBERAY_VERSION $KUBERAY_IMAGE"
  echo "ray_image $RAY_IMAGE"
  echo "node_image $NODE_IMAGE"
  echo "go $(cd "$WORK/src-fix" && go env GOVERSION)"
  echo "kind $(kind version)"
  for arm in fix revert; do echo "manager_sha256_$arm $(sha256sum "$WORK/img-$arm/manager" | cut -d' ' -f1)"; done
  echo "harness_commit $(git -C "$HERE" rev-parse HEAD)"
  echo "harness_dirty_files $(git -C "$HERE" status --porcelain --untracked-files=no -- "$HERE" | wc -l)"
  echo "hold_seconds $HOLD"
} >"$OUT/versions.txt"

# Three in a row, because the Service's endpoint can still move just after the first answer.
webhook_answers() {
  local i
  for i in 1 2 3; do
    render queue.yaml | sed -n '/^kind: ClusterQueue/,/^---/p' | sed -e '1i apiVersion: kueue.x-k8s.io/v1beta2' -e '/^---/d' |
      k create --dry-run=server -f - >/dev/null 2>&1 || return 1
    sleep "0.$i"
  done
}

# ---- one arm's Kueue, and nothing left of the other's
use_arm() {
  local arm=$1 pod lease
  # Down to zero first: with two managers up, the one holding the lease could still be the other arm's.
  k -n kueue-system scale deploy/kueue-controller-manager --replicas=0 >/dev/null
  k -n kueue-system wait --for=delete pod -l control-plane=controller-manager --timeout=90s >/dev/null 2>&1 || true
  k -n kueue-system set image deploy/kueue-controller-manager "manager=ray-elastic/kueue:$arm" >/dev/null
  k -n kueue-system scale deploy/kueue-controller-manager --replicas=1 >/dev/null
  k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=180s >/dev/null
  pod=$(k -n kueue-system get pod -l control-plane=controller-manager -o name)
  # The webhook answers some time after the Pod is ready, and an object created before that is refused.
  # A dry-run create reaches it every time, where applying an unchanged object never does.
  NS=webhook-check wait_for 120 "Kueue ($arm) answers its webhook" webhook_answers || return 1
  printf '%s\n' 'apiVersion: kueue.x-k8s.io/v1beta2' 'kind: ResourceFlavor' 'metadata: {name: default}' '---' \
    'apiVersion: kueue.x-k8s.io/v1beta2' 'kind: WorkloadPriorityClass' 'metadata: {name: high}' 'value: 1000' \
    'description: preempts the RayJob' | k apply -f - >/dev/null || return 1
  # Only the leader schedules; the lease names it.
  lease=c1f6bfd2.kueue.x-k8s.io
  wait_for 60 "Kueue ($arm) leads" sh -c "kubectl --kubeconfig '$KCFG' -n kueue-system get lease $lease -o jsonpath='{.spec.holderIdentity}' | grep -q '^${pod#pod/}_'" || return 1
  k -n kueue-system get "$pod" -o jsonpath='{.spec.containers[0].image}'
}

# wait_for SECONDS WHAT CMD...: 0 once CMD succeeds, 1 at the deadline; both are logged, so a timeout is never silent.
watches_up() { [ "$(jq -Rr 'fromjson? | select(.type == "WATCHING") | .kind' "$1" | sort -u | wc -l)" = 7 ]; }
wait_for() {
  local secs=$1 what=$2 end
  shift 2
  end=$((SECONDS + secs))
  until "$@"; do
    [ "$SECONDS" -lt "$end" ] || { log "  timeout after ${secs}s: $what" >&2; return 1; }
    sleep 1
  done
}

mark() { printf '{"t":%s,"mark":"%s"}\n' "$(date +%s.%N)" "$1" >>"$DIR/marks.jsonl"; log "  $1"; }
progress() { docker exec "$CLUSTER-control-plane" sh -c "cat /var/local-path-provisioner/*_${NS}_progress/progress.jsonl 2>/dev/null" || true; }
render() { sed -e "s/JOB_NAME/${2:-}/; s/JOB_CPU/${3:-}/; s/JOB_SECONDS/${4:-}/; s/NAME/$NS/; s#RAY_IMAGE#$RAY_TAG#" "$HERE/$1"; }

wl() { k -n "$NS" get workloads -o json; }
# The RayJob's slices that are not finished, as jq input for the checks below.
RAY='[.items[] | select(any(.metadata.ownerReferences[]?; .kind == "RayJob")) | select(any(.status.conditions[]?; .type == "Finished" and .status == "True") | not)]'
has() { jq -e --arg t "$1" 'any(.status.conditions[]?; .type == $t and .status == "True")' >/dev/null; }
workers_at() { [ "$(k -n "$NS" get rayclusters -o json | jq '[.items[].spec.workerGroupSpecs[0].replicas] | add // -1')" = "$1" ]; }
workers_running() {
  [ "$(k -n "$NS" get pods -l ray.io/node-type=worker -o json |
    jq '[.items[] | select(.status.phase == "Running" and .metadata.deletionTimestamp == null)] | length')" = "$1" ]
}
wide_a_done() { [ "$(progress | grep -c '"stage": "wide-a"')" -ge 12 ]; }
cq_cpu_is() { [ "$(k get clusterqueue "$NS" -o json | jq -r '.status.flavorsReservation[0].resources[] | select(.name == "cpu").total')" = "$1" ]; }
scaled_down() { workers_at 1 && workers_running 1 && cq_cpu_is 2100m; }
job_admitted() { wl | jq -c --arg j "$1" '.items[] | select(any(.metadata.ownerReferences[]?; .name == $j))' | has Admitted; }
ray_evicted() { wl | jq -c "$RAY | .[]" | jq -e 'select(any(.status.conditions[]?; .type == "Evicted" and .status == "True"))' >/dev/null; }
clusters_gone() { [ "$(k -n "$NS" get rayclusters -o name | wc -l)" = 0 ]; }
ray_readmitted() { wl | jq -e "$RAY | any(.[]; .status.admission != null and (any(.status.conditions[]?; .type == \"Evicted\" and .status == \"True\") | not))" >/dev/null; }
rayjob_ended() { k -n "$NS" get rayjob primes -o json | jq -e '.status.jobDeploymentStatus == "Complete" or .status.jobDeploymentStatus == "Failed"' >/dev/null; }
job_ended() { k -n "$NS" get job "$1" -o json | jq -e '.status.succeeded == 1' >/dev/null; }

# The runner acts on what it sees and records when; whether a repetition is valid or passes is score.py's to say.
sequence() {
  render rayjob.yaml | k apply -f - >/dev/null
  mark rayjob-created
  wait_for 300 "three workers finish the first wide stage" wide_a_done || return 0
  mark wide-a-done
  wait_for 240 "the autoscaler keeps one worker" scaled_down || return 0
  mark scaled-down
  # The capacity the autoscaler gave back goes to one Job, and a second one can only be admitted by preempting the RayJob.
  render highjob.yaml keep 2 3600 | k apply -f - >/dev/null
  wait_for 60 "the first high-priority Job is admitted" job_admitted keep || return 0
  mark keep-admitted
  render highjob.yaml preempt 1 30 | k apply -f - >/dev/null
  mark preemptor-created
  wait_for 60 "the RayJob is evicted" ray_evicted || return 0
  mark evicted
  wait_for 120 "KubeRay deletes the RayCluster" clusters_gone || return 0
  mark raycluster-gone
  wait_for 120 "the preemptor is admitted" job_admitted preempt || return 0
  wait_for 120 "the preemptor finishes" job_ended preempt || return 0
  mark preemptor-finished
  wait_for 120 "the RayJob is readmitted" ray_readmitted || return 0
  mark readmitted
  # Fixed in both arms, so the time the quota stays short does not depend on what the RayJob does with it.
  sleep "$HOLD"
  mark hold-over
  # Marked before the request, because the watch can bring the deletion before kubectl returns.
  mark quota-freed
  k -n "$NS" delete job keep --wait=false >/dev/null
  wait_for 600 "the RayJob ends" rayjob_ended || return 0
  mark rayjob-ended
}

count_left() {
  k -n "$NS" get rayjobs,rayclusters,pods,jobs,services,workloads -o json | jq -c --arg when "$1" --argjson t "$(date +%s)" '
    {t: $t, when: $when, left: [.items[] | {kind, name: .metadata.name, phase: .status.phase,
      finished: any(.status.conditions[]?; .type == "Finished" and .status == "True"),
      owners: [.metadata.ownerReferences[]?.kind], ray: .metadata.labels["ray.io/cluster"]}]}'
}

repetition() {
  local arm=$1 n=$2 image port pxy rec
  NS=re-$arm-$n DIR=$OUT/$arm-$n
  mkdir -p "$DIR"
  log "$arm-$n"
  # A repetition whose Kueue never led is recorded as such, and score.py calls it invalid.
  image=$(use_arm "$arm") || image=none
  printf '{"arm":"%s","n":%s,"image":"%s","hold":%s}\n' "$arm" "$n" "$image" "$HOLD" >"$DIR/meta.json"
  [ "$image" != none ] || return 0
  render queue.yaml | k apply -f - >/dev/null
  k -n "$NS" create configmap driver --from-file="$HERE/driver.py" >/dev/null
  : >"$DIR/proxy.port"
  : >"$DIR/watch.jsonl"
  kubectl --kubeconfig "$KCFG" --context "kind-$CLUSTER" proxy --port=0 >"$DIR/proxy.port" 2>>"$OUT/run.log" &
  pxy=$!
  BG+=("$pxy")
  wait_for 20 "kubectl proxy" grep -q 'Starting to serve' "$DIR/proxy.port"
  port=$(sed -n 's/.*:\([0-9]*\)$/\1/p' "$DIR/proxy.port")
  rm -f "$DIR/proxy.port"
  python3 -I -B "$HERE/record.py" "$port" "$NS" "$NS" "$DIR/watch.jsonl" 2>>"$OUT/run.log" &
  rec=$!
  BG+=("$rec")
  # Distinct watches, because one that reconnects writes its line again.
  # A watch that never starts makes the repetition invalid, which the scorer says, and does not end the study.
  wait_for 30 "seven watches" watches_up "$DIR/watch.jsonl" || log "  not every watch started"

  sequence

  # KubeRay and Kueue get a fixed time to clean up before what is left is called a leak.
  sleep 45
  count_left after-end >"$DIR/left.jsonl"
  progress >"$DIR/progress.jsonl"
  # Only this repetition's lines of the managers' logs, because they name what the watches cannot: why a step was taken.
  k -n kueue-system logs deploy/kueue-controller-manager --tail=-1 | grep -F "$NS" >"$DIR/kueue.log" || true
  k -n kuberay logs deploy/kuberay-operator --tail=-1 | grep -F "$NS" >"$DIR/kuberay.log" || true
  k -n "$NS" delete rayjob,job --all --timeout=120s >/dev/null || true
  sleep 15
  count_left after-delete >>"$DIR/left.jsonl"
  kill "$rec" "$pxy" 2>/dev/null || true
  wait "$rec" "$pxy" 2>/dev/null || true
  BG=()
  k delete ns "$NS" --timeout=120s >/dev/null || log "  the namespace $NS was not deleted in 120s"
  k delete clusterqueue "$NS" --timeout=60s >/dev/null || log "  the ClusterQueue $NS was not deleted in 60s"
}

valid() { python3 -I -B "$HERE/score.py" --valid "$1"; }
declare -A VALID=([fix]=0 [revert]=0)
# Interleaved, and the arm that goes first alternates, so a drift of the machine does not land on one arm.
for n in $(seq 1 $((REPS + EXTRA))); do
  arms="fix revert"
  [ $((n % 2)) = 1 ] || arms="revert fix"
  for arm in $arms; do
    [ "${VALID[$arm]}" -lt "$REPS" ] || continue
    repetition "$arm" "$n"
    if valid "$OUT/$arm-$n"; then VALID[$arm]=$((VALID[$arm] + 1)); else log "  $arm-$n is invalid and is kept"; fi
  done
done
# The rows are meant to be committed, so Pod addresses and this machine's paths are taken out of the logs.
# A repetition that never started has none of these files, and it still has to reach the scorer.
shopt -s nullglob
sed -i -E "s#$HOME#~#g; s/\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b/<ip>/g" "$OUT/run.log" "$OUT"/*/kueue.log "$OUT"/*/kuberay.log
rows=("$OUT"/*/kueue.log "$OUT"/*/kuberay.log "$OUT"/*/watch.jsonl)
[ ${#rows[@]} -eq 0 ] || gzip -f "${rows[@]}"
shopt -u nullglob
python3 -I -B "$HERE/score.py" "$OUT" --write
log "done"
