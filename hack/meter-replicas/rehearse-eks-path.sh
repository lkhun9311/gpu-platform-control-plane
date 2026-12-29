#!/usr/bin/env bash
# Rehearses STUDY=kindstudies of hack/eks-gitops-session.sh for free, from the state in which a paid session hands its
# cluster to the first study.
#
#   bash hack/meter-replicas/rehearse-eks-path.sh
#   OUT=<new dir> bash hack/meter-replicas/rehearse-eks-path.sh
#
# The paid run of 2026-12-29 ended as no result one minute into the study.
# The session's Argo CD had left the deploy branch's definitions behind under its own field manager, and the study's apply
# of this commit's definitions ended in a conflict with it.
# Every rehearsal before had started on an empty kind cluster, so none had met what Argo CD leaves.
# This one makes that state first, and then runs what the session runs:
#   - the Applications are read from the main branch's config/argocd, and what each one without a cascade finalizer
#     deploys is applied from the branch it names, server-side and as the field manager argocd-controller;
#   - e2e_clear_gitops and clear_kueue_and_operator are taken from hack/eks-gitops-session.sh itself;
#   - the study is started by studies_start of hack/lib/studies-session.sh, so it is hack/meter-replicas/run-eks.sh with the
#     session's own environment, from a clone of this commit and from images that nodes pull from a registry.
#
# What stands in for EKS:
#   - Argo CD is not installed.
#     Its Applications are objects of a stand-in definition, and those with a cascade finalizer are left out together
#     with what they deploy, because Argo CD deletes both itself before the study starts.
#   - The volumes are directories under one path that both nodes mount, so a volume follows a Pod to the other node as
#     an EBS volume does within one zone; nothing attaches or detaches one.
#   - The cluster's context is renamed, because run-eks.sh refuses a context that starts with kind-.
#     It refuses those because a kind volume cannot follow a Pod, and here it can.
#   - studies_storage is not run: it asks for the EBS driver, which kind does not have.
#     A claim written on one node and read on the other is the check in its place.
#
# What it cannot show: how long EBS takes to move a volume, a default class made by the session, Argo CD's own deletion of
# what its other Applications deployed, the cert-manager definitions its chart keeps, images pulled through a NAT gateway
# and anything about Spot.
# So a pass says that the study runs from the session's handover and that every cell can be a result; it is not a result.
#
# A pass leaves rehearsal.txt in the record, and hack/lib/studies-session.sh refuses a paid session unless a committed
# record passed for the same source.
#
# The branches that the Applications name are fetched from the remote first, as the session's gate fetches them.
#   KEEP=1               leaves the cluster and the registry up
#   ALLOW_OTHER_KIND=1   runs beside another kind cluster
#
# It refuses to start under MIN_AVAIL_GIB (default 10) of MemAvailable.
# Expected: 60 to 90 minutes, of which the builds take about 10, and about 7 GiB of memory.
# The cluster (studies-eks) and the registry container are made by this run and removed at its end unless KEEP=1.
#
# Exit 0 REHEARSAL PASS, 1 REHEARSAL FAIL, 2 refused before anything was made.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 2
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2
# shellcheck source=hack/lib/studies-session.sh
. hack/lib/studies-session.sh || exit 2
# shellcheck source=hack/lib/redact-identifiers.sh
. hack/lib/redact-identifiers.sh || exit 2
CLUSTER_NAME=studies-eks
# Not kind-<name>: see above.
CTX=studies-eks-rehearsal
KEEP=${KEEP:-0}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-10}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
CPUSET=${CPUSET:-16-31}
REG_PORT=${REG_PORT:-5078}
SEED_REMOTE=$STUDIES_SEED_REMOTE
# The registry image hack/argo-revert-drill.sh pins.
REG_IMAGE=registry:3@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
SYS_NS=gpu-platform-control-plane-system
ARGO_MANAGER=argocd-controller
SHARED=/shared-volumes
OUT=${OUT:-$STUDIES_REHEARSALS/$(date -u +%Y%m%dT%H%M%SZ)}
abort() { echo "ABORT: $*" >&2; exit 2; }

for t in kind kubectl docker jq python3 git curl openssl make java timeout; do command -v "$t" >/dev/null || abort "missing $t"; done
python3 -I -c 'import yaml' 2>/dev/null || abort "PyYAML for python3 is needed"
[[ $MIN_AVAIL_GIB =~ ^[0-9]+$ && $REG_PORT =~ ^[0-9]+$ ]] || abort "MIN_AVAIL_GIB and REG_PORT must be whole numbers"
[ ! -e "$OUT" ] || abort "$OUT exists"
# The settings that shorten the study belong to the kind run of its seven cells, and a session refuses them too.
for v in CELLS METER_CELLS METER_LIMITS AFTER_SETUP; do
  [ -z "${!v:-}" ] || abort "$v is set, and the rehearsal runs every registered cell as a paid session does"
done
# The host is looked at before the remote is, so a refusal here has not fetched anything.
mem_kb=$(awk '/^MemAvailable:/{print $2}' /proc/meminfo)
[ "${mem_kb:-0}" -ge $((MIN_AVAIL_GIB * 1024 * 1024)) ] || abort "MemAvailable is $((mem_kb / 1024 / 1024)) GiB, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB"
listed=$(kind get clusters 2>&1) || abort "could not list the kind clusters: ${listed:0:200}"
listed=$(grep -v '^No kind clusters found\.$' <<<"$listed")
if grep -qxF -- "$CLUSTER_NAME" <<<"$listed"; then
  abort "a kind cluster named $CLUSTER_NAME already exists; delete it yourself if it is yours"
fi
if [ -n "$listed" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then
  abort "other kind clusters exist ($(tr '\n' ' ' <<<"$listed")); ALLOW_OTHER_KIND=1 runs beside them"
fi

dirty=$(git status --porcelain -- "${STUDIES_SOURCE_PATHS[@]}") || abort "could not read the tree's state"
[ -z "$dirty" ] || abort "uncommitted changes under the rehearsed paths; the rehearsed code must be a commit:
$dirty"
SOURCE_ID=$(studies_source_id) || abort "$SOURCE_ID"
HEAD_SHA=$(git rev-parse HEAD) || abort "could not read HEAD"
# Fetched here, so the digest and everything seeded below are of what the remote holds now.
# The commits are kept with it, so a branch that moves while the images build cannot change what is seeded under this digest.
revs=$(mktemp) || abort "no temporary file"
SEED_ID=$(studies_seed_id fetch "$revs") || { rm -f "$revs"; abort "$SEED_ID"; }
declare -A SEED_REV=()
while IFS=$'\t' read -r branch sha; do SEED_REV[$branch]=$sha; done <"$revs"
rm -f "$revs"
SEED_ROOT=${SEED_REV[main]:-}
[ -n "$SEED_ROOT" ] || abort "the digest of what Argo CD leaves named no commit of main"
# The session's own code, so what is rehearsed is what runs; a function that was renamed stops the rehearsal here.
session_function() {
  awk -v s="$1() {" '$0 == s { on = 1 } on { print } on && $0 == "}" { exit }' hack/eks-gitops-session.sh
}
functions=""
for f in e2e_wait e2e_clear_diagnostics e2e_clear_gitops clear_kueue_and_operator; do
  taken=$(session_function "$f")
  [ -n "$taken" ] && [ "$(tail -n 1 <<<"$taken")" = "}" ] || abort "could not take $f from hack/eks-gitops-session.sh"
  functions+="$taken"$'\n'
done
eval "$functions"

mkdir -p "$OUT" || exit 2
OUT=$(realpath "$OUT")
LOG=$OUT/rehearse.log
WORK=$(mktemp -d) || exit 2
# The rehearsal's own kubeconfig, so the renamed context reaches no other session and no other context is at hand.
export KUBECONFIG=$WORK/kubeconfig
CREATED=""
REG_ID=""
failures=0
log() { printf '%s  [rehearse] %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
ok() { log "ok   $*"; }
bad() { log "BAD  $*"; failures=$((failures + 1)); }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$CTX" "$@"; }
# The session's kc, which the functions taken from it call.
kc() { kubectl --context "$CTX" --request-timeout=20s "$@"; }
RESULT=FAIL
STUDY_S=""
# finish: the record's own verdict and its seal, on every way out, so a rehearsal that was cut is a record of a failure.
finish() {
  local sums why
  {
    echo "source=$SOURCE_ID"
    echo "commit=$HEAD_SHA"
    echo "seed=$SEED_ID"
    echo "seed_main=$SEED_ROOT"
    echo "study_seconds=$STUDY_S"
    echo "failures=$failures"
    echo "result=$RESULT"
  } >"$OUT/rehearsal.txt"
  if [ "$KEEP" = 1 ]; then
    log "KEEP=1: cluster $CLUSTER_NAME, registry ${REG_ID:0:12} and $WORK are left"
  else
    [ -z "$CREATED" ] || ko_delete "$CLUSTER_NAME" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "delete the cluster $CLUSTER_NAME by hand"
    [ -z "$REG_ID" ] || docker rm -f -v "$REG_ID" >>"$LOG" 2>&1 || log "remove the registry container $REG_ID by hand"
    # The Pods wrote the volumes as other users, so a container removes them.
    [ ! -d "$WORK/volumes" ] || docker run --rm -v "$WORK:/w" busybox:1.37.0 rm -rf /w/volumes >>"$LOG" 2>&1 || log "remove $WORK/volumes by hand"
    rm -rf "$WORK"
  fi
  # The logs name this machine's paths and the cluster's addresses, and the record is committed to a public repository.
  # They go before the seal, so the seal is of the bytes that are committed; without them the record is not a pass.
  if ! redact_identifiers "$OUT" >"$OUT/redacted.txt" 2>&1; then
    echo "the record's identifiers could not be taken out; do not commit $OUT" >&2
    sed -i 's/^result=.*/result=FAIL/' "$OUT/rehearsal.txt"
  fi
  # Packed after the identifiers are out and before the seal, so the seal is of the small form that is committed.
  if ! why=$(studies_pack_cells "$OUT"); then
    echo "the cells could not be packed ($why); do not commit $OUT" >&2
    sed -i 's/^result=.*/result=FAIL/' "$OUT/rehearsal.txt"
  fi
  if sums=$(set -o pipefail; cd "$OUT" && find . -type f ! -path ./SHA256SUMS -print0 | sort -z | xargs -0 sha256sum); then
    printf '%s\n' "$sums" >"$OUT/SHA256SUMS"
  else
    echo "the record could not be sealed" >&2
  fi
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
die() {
  log "FAILED at: $*"
  [ -z "$CREATED" ] || k get pods -A -o wide >"$OUT/failure-pods.txt" 2>&1
  log "REHEARSAL FAIL: it did not reach its end; nothing is bought on this source"
  exit 1
}
# apply ARGS...: applied until it takes, because a webhook or a definition of the step before may not serve yet.
apply() {
  for _ in $(seq 30); do
    k apply "$@" >>"$LOG" 2>&1 && return 0
    sleep 10
  done
  return 1
}

log "== cluster, registry and volumes that can follow a Pod (source $SOURCE_ID, commit $HEAD_SHA)"
mkdir -p "$WORK/volumes" && chmod 777 "$WORK/volumes" || die "the volumes' directory"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- {role: control-plane, image: "$KO_EKS_NODE_IMAGE", extraMounts: [{hostPath: "$WORK/volumes", containerPath: "$SHARED"}]}
- {role: worker, image: "$KO_EKS_NODE_IMAGE", extraMounts: [{hostPath: "$WORK/volumes", containerPath: "$SHARED"}]}
EOF
run ko_create "$CLUSTER_NAME" "$KO_MARK" --config "$WORK/kind.yaml" --wait 180s || die "kind create"
CREATED=1
run kubectl config rename-context "kind-$CLUSTER_NAME" "$CTX" || die "rename the context"
REG_ID=$(docker run -d --restart=no --network kind -p "127.0.0.1:$REG_PORT:5000" "$REG_IMAGE" 2>>"$LOG") || die "start the registry"
REG_NAME=$(docker inspect -f '{{slice .Name 1}}' "$REG_ID") || die "read the registry's name"
# The scorer gives a cell no result unless the cluster has exactly two nodes, as the paid session's has.
# So the control plane is the second node, and its taint goes, because a replica has to be able to move to it.
run k taint nodes "$CLUSTER_NAME-control-plane" node-role.kubernetes.io/control-plane:NoSchedule- || die "open the control plane to Pods"
for n in "$CLUSTER_NAME-control-plane" "$CLUSTER_NAME-worker"; do
  run docker update --cpuset-cpus "$CPUSET" "$n" || die "confine $n"
  run docker exec "$n" mkdir -p "/etc/containerd/certs.d/localhost:$REG_PORT" || die "the registry's directory on $n"
  printf '[host."http://%s:5000"]\n' "$REG_NAME" |
    run docker exec -i "$n" cp /dev/stdin "/etc/containerd/certs.d/localhost:$REG_PORT/hosts.toml" || die "point $n at the registry"
done
# kind's provisioner pins a volume to the node that made it unless it is told that one path is shared by every node.
k -n local-path-storage get configmap local-path-config -o json 2>>"$LOG" |
  jq --arg p "$SHARED" '.data["config.json"] = ({nodePathMap: [], sharedFileSystemPath: $p} | tojson)' |
  run k apply -f - || die "tell the provisioner about the shared path"
run k -n local-path-storage rollout restart deploy/local-path-provisioner || die "restart the provisioner"
run k -n local-path-storage rollout status deploy/local-path-provisioner --timeout=180s || die "the provisioner's rollout"
# In place of studies_storage: one claim, written on one node and read on the other.
probe_pod() {
  cat <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $STUDIES_PROBE_NS}
spec:
  restartPolicy: Never
  nodeSelector: {kubernetes.io/hostname: $2}
  containers: [{name: probe, image: "busybox:1.37.0", command: [sh, -c, "$3"], volumeMounts: [{name: v, mountPath: /v}]}]
  volumes: [{name: v, persistentVolumeClaim: {claimName: probe}}]
EOF
}
probe_phase() {
  local phase=""
  for _ in $(seq 48); do
    phase=$(k -n "$STUDIES_PROBE_NS" get pod "$1" -o jsonpath='{.status.phase}' 2>>"$LOG") || phase=""
    [ "$phase" = Succeeded ] || [ "$phase" = Failed ] && break
    sleep 5
  done
  [ "$phase" = Succeeded ]
}
run k create namespace "$STUDIES_PROBE_NS" || die "the probe's namespace"
cat <<EOF | run k apply -f - || die "the probe's claim"
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: probe, namespace: $STUDIES_PROBE_NS}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
EOF
probe_pod write "$CLUSTER_NAME-worker" "echo ok >/v/ok && sync" | run k apply -f - || die "the probe that writes"
probe_phase write || die "a claim got no volume a Pod could write to"
probe_pod read "$CLUSTER_NAME-control-plane" "grep -qx ok /v/ok" | run k apply -f - || die "the probe that reads"
probe_phase read || die "what one node wrote to a volume could not be read on the other, so no volume can follow a Pod here"
k -n "$STUDIES_PROBE_NS" describe pvc,pod >"$OUT/probe.txt" 2>&1 || true
run k delete namespace "$STUDIES_PROBE_NS" --wait=false || true
ok "a claim that names no class got a volume, and what a Pod wrote on one node another read on the other"

log "== the commit's clone and its images, as studies_prepare makes them, with a local registry in place of ECR"
STUDIES_DIR=$OUT/studies
STUDIES_SRC=$WORK/source
mkdir -p "$STUDIES_DIR" || die "the studies' directory"
run git clone -q --shared --no-checkout "$PWD" "$STUDIES_SRC" && run git -C "$STUDIES_SRC" checkout -q --detach "$HEAD_SHA" || die "stage the source of $HEAD_SHA"
PREFIX=localhost:$REG_PORT/gpu-platform-e2e
for _ in $(seq 30); do curl -sf -o /dev/null "http://127.0.0.1:$REG_PORT/v2/" && break; sleep 1; done
(cd "$STUDIES_SRC" && TARGET=eks IMAGE_PREFIX=$PREFIX timeout -k 30 2400 bash hack/eks-integration/images.sh "$STUDIES_DIR/images.env") >"$STUDIES_DIR/images.log" 2>&1 ||
  die "the images were not built or pushed ($(tail -n 1 "$STUDIES_DIR/images.log" | cut -c1-200))"
image=$PREFIX/controller:studies-${HEAD_SHA:0:12}
run timeout -k 30 1200 docker build --platform linux/amd64 -t "$image" -f "$STUDIES_SRC/Dockerfile" "$STUDIES_SRC" || die "the operator's image"
run timeout -k 30 600 docker push "$image" || die "push the operator's image"
echo "CONTROLLER_IMAGE=$image" >>"$STUDIES_DIR/images.env" || die "record the operator's image"

log "== what a paid session leaves: the Applications of $SEED_REMOTE/main ($SEED_ROOT) and what they deployed"
# seed_tree SHA: the config directory of a commit, once.
seed_tree() {
  [ -d "$WORK/seed/$1" ] && return 0
  mkdir -p "$WORK/seed/$1" && git archive "$1" config | tar -x -C "$WORK/seed/$1"
}
studies_seed_apps "$SEED_ROOT" "$WORK/seed-root" >"$WORK/apps.tsv" 2>>"$LOG" || die "read the Applications of $SEED_ROOT"
grep -q $'^gpu-platform-root\t' "$WORK/apps.tsv" || die "$SEED_ROOT declares no gpu-platform-root"
cat <<'EOF' | run k apply -f - || die "the stand-in for Argo CD's Application definition"
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: applications.argoproj.io}
spec:
  group: argoproj.io
  scope: Namespaced
  names: {kind: Application, listKind: ApplicationList, plural: applications, singular: application}
  versions:
  - name: v1alpha1
    served: true
    storage: true
    schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}
EOF
run k wait --for=condition=Established crd/applications.argoproj.io --timeout=60s || die "the Application definition"
run k create namespace argocd || die "namespace argocd"
: >"$OUT/seed.tsv"
while IFS=$'\t' read -r name file cascade automated rev path ns makes _; do
  # A namespace that Argo CD made for an Application outlives it, whether or not what it deployed does.
  if [ "$automated" = automated ] && [ "$makes" = makes-namespace ] && ! k get namespace "$ns" >/dev/null 2>&1; then
    run k create namespace "$ns" || die "namespace $ns of $name"
  fi
  if [ "$name" = gpu-platform-root ]; then
    # With its finalizer, which the clear has to take off again.
    apply -f "$file" || die "the root Application"
    printf '%s\t%s\t%s\n' "$name" "$SEED_ROOT" "the Application only; its children are seeded one by one" >>"$OUT/seed.tsv"
  elif [ "$cascade" = cascade ]; then
    # Argo CD deletes what such an Application deployed and then the Application, and without Argo CD it would never go.
    printf '%s\t%s\t%s\n' "$name" - "left out: Argo CD deletes it and what it deployed (cascade finalizer)" >>"$OUT/seed.tsv"
  elif [ "$automated" != automated ] || [ "$rev" = - ]; then
    apply -f "$file" || die "the Application $name"
    printf '%s\t%s\t%s\n' "$name" - "the Application only: it is not synced by itself, or deploys a chart" >>"$OUT/seed.tsv"
  else
    sha=${SEED_REV[$rev]:-}
    [ -n "$sha" ] || die "$name deploys $rev, which the digest of what Argo CD leaves did not read"
    [[ $path == config/* ]] || die "$name deploys $path, which is not under config"
    seed_tree "$sha" || die "read config of $sha"
    kubectl kustomize "$WORK/seed/$sha/$path" >"$WORK/seed-$name.yaml" 2>>"$LOG" || die "render $path of $sha"
    apply --server-side --field-manager="$ARGO_MANAGER" -f "$WORK/seed-$name.yaml" || die "seed what $name deployed"
    apply -f "$file" || die "the Application $name"
    printf '%s\t%s\t%s\n' "$name" "$sha" "$path of $rev applied as $ARGO_MANAGER; it stays when the Application goes (no cascade finalizer)" >>"$OUT/seed.tsv"
  fi
done <"$WORK/apps.tsv"
grep -q "applied as $ARGO_MANAGER" "$OUT/seed.tsv" || die "no Application of $SEED_ROOT leaves anything behind, so this rehearsal has nothing to start from"
if k -n kueue-system get deploy kueue-controller-manager >/dev/null 2>&1; then
  run k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s || die "the GitOps Kueue's rollout"
fi
# The runbook's seed-key step makes the gateway's key Secret, which the study makes again under the same name.
k get namespace "$SYS_NS" >/dev/null 2>&1 || run k create namespace "$SYS_NS" || die "namespace $SYS_NS"
run k -n "$SYS_NS" create secret generic gateway-api-keys || die "the seeded key Secret"
ok "the cluster holds what $(grep -c "applied as $ARGO_MANAGER" "$OUT/seed.tsv") Application(s) deployed under the field manager $ARGO_MANAGER (seed.tsv)"

log "== the session's e2e_clear_gitops"
# managed FILE: every object that carries the field manager of Argo CD, by kind, namespace and name.
# A kind that cannot be listed is named in the log and is not read as a kind without such objects.
managed() {
  local kinds kind items unread=""
  kinds=$(k api-resources --verbs=list -o name 2>>"$LOG" | grep -v -E '^events(\.|$)') && [ -n "$kinds" ] || return 1
  : >"$WORK/managed"
  for kind in $kinds; do
    items=$(k get "$kind" -A -o json --show-managed-fields 2>>"$LOG") || { unread="$unread $kind"; continue; }
    jq -r --arg m "$ARGO_MANAGER" '.items[] | select(any(.metadata.managedFields[]?; .manager == $m)) |
      [.kind, .metadata.namespace // "-", .metadata.name] | @tsv' <<<"$items" >>"$WORK/managed" || return 1
  done
  [ -z "$unread" ] || log "could not list:$unread"
  sort -u "$WORK/managed" >"$1"
}
managed "$OUT/managed-before-clear.tsv" || die "list what $ARGO_MANAGER manages"
[ -s "$OUT/managed-before-clear.tsv" ] || die "nothing carries the field manager $ARGO_MANAGER, so the seed did not take"
E2E_DIR=$OUT/e2e
began=$(date +%s)
if e2e_clear_gitops; then
  ok "what Argo CD deployed is cleared as the session clears it, in $(($(date +%s) - began)) s"
else
  die "e2e_clear_gitops failed (see $E2E_DIR/clear.log)"
fi
managed "$OUT/left-over.tsv" || die "list what $ARGO_MANAGER still manages"
k get namespaces -o name >"$OUT/namespaces-after-clear.txt" 2>&1
log "after the clear $(wc -l <"$OUT/left-over.tsv") object(s) still carry the field manager $ARGO_MANAGER (left-over.tsv)"
# What the study's two server-side applies would meet without a force, asked of the server and changing nothing.
# The Kueue line is empty when the clear left none of Kueue's objects, whatever the main branch's Kueue was.
for m in crd kueue-controller; do
  kubectl kustomize "$STUDIES_SRC/config/$m" >"$WORK/own-$m.yaml" 2>>"$LOG" || die "render this commit's config/$m"
  { echo "== config/$m of $HEAD_SHA, server-side without --force-conflicts, dry run"
    k apply --server-side --dry-run=server -f "$WORK/own-$m.yaml" 2>&1 | grep -v -E 'serverside-applied \(server dry run\)$' || true; } >>"$OUT/handover-conflicts.txt"
done
if grep -q "conflict with \"$ARGO_MANAGER\"" "$OUT/handover-conflicts.txt"; then
  log "this commit's definitions differ from the ones $ARGO_MANAGER left, so an apply without a force ends in a conflict (handover-conflicts.txt)"
else
  log "this commit's definitions are the ones $ARGO_MANAGER left, so this run does not show the conflict of 2026-12-29"
fi
if grep -E $'^(ClusterRole|ClusterRoleBinding|RoleBinding)\t' "$OUT/left-over.tsv" | grep -q kueue; then
  bad "Kueue's roles are still there under $ARGO_MANAGER, and the study's Kueue would conflict with them once it differs"
else
  ok "none of Kueue's roles is left for the study's own Kueue to conflict with"
fi

log "== the study, started as the session starts it"
budget=$(study_1145_seconds) || die "read how long the study may take: $budget"
mkdir -p "$STUDIES_DIR/1145"
CLUSTER=$CTX
began=$(date +%s)
rc=0
studies_start 1145 "$STUDIES_DIR/1145" "$budget" || rc=$?
STUDY_S=$(($(date +%s) - began))
case $rc in
  0) ok "study 1145: PASS in $STUDY_S s of at most $budget; $(grep -c ': holds:' "$STUDIES_DIR/1145/run/verdict.txt" 2>/dev/null || true) predictions held" ;;
  1) bad "study 1145: FAIL after $STUDY_S s; see $STUDIES_DIR/1145/run/verdict.txt" ;;
  124 | 137) bad "study 1145: stopped at its $budget s" ;;
  *) bad "study 1145: NO RESULT after $STUDY_S s (exit $rc: $(tail -n 1 "$STUDIES_DIR/1145/console.log" | cut -c1-200))" ;;
esac
# Where a setup that failed stopped, which is the line the paid run of 2026-12-29 ended on.
grep -h -B 14 'FAILED at:' "$STUDIES_DIR/1145/run/log.txt" 2>/dev/null | grep -E 'conflict|FAILED at:|error' | cut -c1-300 >>"$LOG"
managed "$OUT/managed-after-study.tsv" || bad "could not list what $ARGO_MANAGER manages after the study"
if ((rc == 0)); then
  # A definition that is the same on both branches stays shared with $ARGO_MANAGER, so it is not asked who else owns one.
  # An apply of this commit's definitions without a force succeeds only when no other owner holds another value.
  if k apply --server-side --dry-run=server -f "$WORK/own-crd.yaml" >"$OUT/own-definitions-after-study.txt" 2>&1; then
    ok "this commit's definitions are the cluster's, and applying them again without a force meets no other owner"
  else
    bad "this commit's definitions are not what the cluster holds after the study (own-definitions-after-study.txt)"
  fi
fi

log "== the session's clear after a study"
if clear_kueue_and_operator "$OUT/clear-after-study.log"; then
  ok "the study's Kueue and operator are cleared as the session clears them"
else
  bad "clear_kueue_and_operator failed after the study (see clear-after-study.log)"
fi

log "record: $OUT"
if [ "$failures" = 0 ]; then
  RESULT=PASS
  log "REHEARSAL PASS: the study runs from the session's handover; none of this is a result"
  exit 0
fi
log "REHEARSAL FAIL: $failures check(s) failed; nothing is bought on this source"
exit 1
