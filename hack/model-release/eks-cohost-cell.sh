#!/usr/bin/env bash
# Runs the co-host release cell: two real vLLM revisions of one model on one A10G, a good candidate promoted and a
# regressed one rolled back, ROUNDS times each, every serving change made as a git commit that Argo CD syncs, then
# scores the run with cohost_judge.py and the history with release.py gitops-check.
#
# The registration is docs/superpowers/specs/2026-12-12-cohost-release-registration.md.
# This script buys nothing and creates no cluster.
# It runs against a cluster that already has Argo CD with the repository's root, operator and gateway Applications
# synced from main (what hack/eks-gitops-session.sh leaves), and one Ready node of the sharing group
# (infra/aws/cluster gpu_shared, desired size 1).
# The time-slicing device plugin that advertises its card as two nvidia.com/gpu is not in the root's tree, so the
# cell deploys it through an Application of its own from the same repository.
#
# The repository Argo CD reads for the cell is a git server the cell runs inside the cluster, seeded with this commit's
# config/: no run pushes to GitHub, so a release commit cannot land there.
# The root Application's automated sync is turned off for the run, so it does not put the gateway Application back on
# GitHub while the cell has moved it; both are restored at the end.
#
# Environment:
#   KCTX              kube context (required; never guessed)
#   OUT               the run directory; it must not exist yet
#   TENANT            the tenant the cell's GPUQuotaPolicy and key name (default release-cohost); SERVING_NS the same
#   REFS_DIR          the model references (default config/model-release/models/qwen25-3b): r1 stable, r2 good, r3 bad
#   PROMPT_FILE       the prompt every request sends (default hack/model-release/prompts/release-prompt.txt)
#   MAX_TOKENS        the output length every request asks for (default 64)
#   REQUESTS          the gate window's requests (default 240); CONCURRENCY its workers (default 8)
#   GUARD_CONCURRENCY the workers that keep traffic on the model through every action (default 2), each pausing
#                     GUARD_PAUSE_S (default 0.1) between requests
#   ROUNDS            good and bad rounds each (default 3; the history check registers 3)
#   WAIT_S            how long an engine may take to become Ready (default 900: a cold start downloads 5.75 GiB)
#   SYNC_TIMEOUT_S    how long Argo CD may take to sync one commit (default 300)
#   CELL_DEADLINE     epoch seconds by which the cell must have finished, the session's teardown reserve already taken
#                     off (required except under REHEARSAL); a round that might not finish in time is not started
#   REHEARSAL=1       allows a kind context and stub references, takes the operator and gateway from CONTROLLER_REF
#                     and GATEWAY_REF (image@sha256 references the cluster can pull), and skips the GPU reads
#
# Exit 0 is a PASS, 1 a FAIL or INVALID, 2 a precondition or setup failure.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 2

: "${KCTX:?KCTX must name the cluster}" "${OUT:?OUT must name a new run directory}"
REHEARSAL=${REHEARSAL:-0}
TENANT=${TENANT:-release-cohost}
SERVING_NS=${SERVING_NS:-release-cohost}
REFS_DIR=${REFS_DIR:-config/model-release/models/qwen25-3b}
PROMPT_FILE=${PROMPT_FILE:-hack/model-release/prompts/release-prompt.txt}
MAX_TOKENS=${MAX_TOKENS:-64}
REQUESTS=${REQUESTS:-240}
CONCURRENCY=${CONCURRENCY:-8}
# The guard is paced by its pause, not by the engine's speed, so its rate has a ceiling the tenant's quota can hold
# beside the window; unpaced, the kind rehearsal's guard sent 190 requests a second and the gateway refused 88% of
# them with 429.
GUARD_CONCURRENCY=${GUARD_CONCURRENCY:-2}
GUARD_PAUSE_S=${GUARD_PAUSE_S:-0.1}
QUOTA_RPM=12000
ROUNDS=${ROUNDS:-3}
WAIT_S=${WAIT_S:-900}
SYNC_TIMEOUT_S=${SYNC_TIMEOUT_S:-300}
GUARD_MAX_S=${GUARD_MAX_S:-1800}
NS=gpu-platform-control-plane-system
GIT_NS=model-release-gitops
# The git server runs the Argo CD image, because it ships git-daemon; the kind revert drill pinned the same digest.
GIT_IMAGE=quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909
REPO_URL=git://release-git.$GIT_NS.svc.cluster.local/release.git
ROOT_APP=gpu-platform-root
GW_APP=gpu-platform-gateway
SERVING_APP=model-release-cohost
SHARING_APP=model-release-timeslicing
OPERATOR_APP=gpu-platform-operator
CRDS_APP=gpu-platform-crds
# The time kept in hand before a round starts: three cold engine starts at the startup probe's bound, the window,
# the guards and the syncs.
# The sync, readiness and removal waits are also cut at CELL_DEADLINE; the settle, the window, the guard and the
# roll-out check keep their own bounds of a few minutes, which the budget covers.
ROUND_BUDGET_S=${ROUND_BUDGET_S:-3600}
SERVING_DIR=config/model-release/cohost
GW_LOCAL=${GW_LOCAL:-18080}
METRICS_LOCAL=${METRICS_LOCAL:-18081}
GIT_LOCAL=${GIT_LOCAL:-19418}
GW=http://127.0.0.1:$GW_LOCAL
URL=$GW/v1/chat/completions
METRICS_URL=http://127.0.0.1:$METRICS_LOCAL/metrics
REL=(python3 -I hack/model-release/release.py)
PAYLOAD=(--prompt-file "$PROMPT_FILE" --max-tokens "$MAX_TOKENS")

[ -e "$OUT" ] && { echo "eks-cohost-cell: OUT=$OUT exists; a run never writes over another" >&2; exit 2; }
mkdir -p "$OUT/gitops" || exit 2
OUT=$(cd "$OUT" && pwd) || exit 2
LOG=$OUT/log.txt
CLONE=$OUT/gitops/work
log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG" >&2; }
# The tenant key is a credential, so the command line is logged with it replaced.
run() { local line="+ $*"; [ -n "${KEY:-}" ] && line=${line//$KEY/<key>}; echo "$line" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }
g() { git -C "$CLONE" "$@"; }
now() { date +%s.%N; }
# until_s SECONDS: the epoch second a wait of SECONDS ends at, never past the cell's deadline.
until_s() { local t=$(( $(date +%s) + $1 )); echo $(( t < ${CELL_DEADLINE:-$t} ? t : ${CELL_DEADLINE:-$t} )); }
die() {
  log "SETUP FAILED: $*"
  jq -n --arg step "$*" '{verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  exit 2
}
PF_PIDS=()
GUARD_PID=
# Each OWN_ or restore value is set only once this run has created or changed the thing, so a run refused at a
# precondition leaves an earlier run's namespaces, Applications and engines alone.
OWN_GIT=
OWN_SHARING=
OWN_SERVING=
OWN_KEY=
ROOT_AUTOMATED=
declare -A APP_SOURCES=()
STOPPED=
cleanup() {
  [ -n "$GUARD_PID" ] && kill "$GUARD_PID" 2>/dev/null
  if [ "${KEEP:-0}" != 1 ]; then
    # Deleting the serving Application prunes the engines through its finalizer; they hold the card otherwise.
    if [ -n "$OWN_SERVING" ]; then
      k -n argocd delete application "$SERVING_APP" --ignore-not-found --wait=true --timeout=300s >>"$LOG" 2>&1
      k -n "$SERVING_NS" delete inferencedeployment --all --ignore-not-found --wait=false >>"$LOG" 2>&1
    fi
    [ -n "$OWN_SHARING" ] && k -n argocd delete application "$SHARING_APP" --ignore-not-found --wait=true --timeout=300s >>"$LOG" 2>&1
  fi
  # The key is revoked, so a log or archive that ever carried it carries a dead one.
  [ -n "$OWN_KEY" ] && k -n "$NS" patch secret gateway-api-keys --type json \
    -p "[{\"op\":\"remove\",\"path\":\"/data/$KEY\"}]" >>"$LOG" 2>&1
  # The moved Applications go back to their own sources, and the root's automated sync back on, so the cluster ends
  # as the session left it; the root would otherwise never put them back on main.
  local app
  for app in "${!APP_SOURCES[@]}"; do
    k -n argocd patch application "$app" --type merge -p "{\"spec\":{\"source\":${APP_SOURCES[$app]}}}" >>"$LOG" 2>&1
  done
  [ -n "$ROOT_AUTOMATED" ] && k -n argocd patch application "$ROOT_APP" --type merge \
    -p "{\"spec\":{\"syncPolicy\":{\"automated\":$ROOT_AUTOMATED}}}" >>"$LOG" 2>&1
  [ "${KEEP:-0}" != 1 ] && [ -n "$OWN_GIT" ] && k delete namespace "$GIT_NS" --ignore-not-found --wait=false >>"$LOG" 2>&1
  for p in "${PF_PIDS[@]}"; do kill "$p" 2>/dev/null; done
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for setting in REQUESTS CONCURRENCY GUARD_CONCURRENCY ROUNDS WAIT_S MAX_TOKENS SYNC_TIMEOUT_S; do
  [[ ${!setting} =~ ^[1-9][0-9]*$ ]] || die "$setting must be a positive whole number, got '${!setting}'"
done
# The guard's ceiling stays within half the tenant's quota, so the window always has the other half and a 429 in
# either is a fault rather than the cell's own traffic.
awk -v c="$GUARD_CONCURRENCY" -v p="$GUARD_PAUSE_S" -v q="$QUOTA_RPM" 'BEGIN { exit !(p > 0 && c / p * 60 <= q / 2) }' \
  || die "GUARD_CONCURRENCY=$GUARD_CONCURRENCY with GUARD_PAUSE_S=$GUARD_PAUSE_S can exceed half the quota of $QUOTA_RPM a minute"
case "$KCTX" in
  kind-*) [ "$REHEARSAL" = 1 ] || die "KCTX=$KCTX is a kind cluster; the cell runs real engines, and REHEARSAL=1 is for testing the script" ;;
esac
for tool in kubectl kustomize git jq curl python3; do
  command -v "$tool" >/dev/null || die "$tool is not installed"
done
for r in r1 r2 r3; do
  run "${REL[@]}" verify-ref "$REFS_DIR/$r.json" || die "verify-ref $REFS_DIR/$r.json"
done
mkdir -p "$OUT/refs"
cp "$REFS_DIR"/r1.json "$REFS_DIR"/r2.json "$REFS_DIR"/r3.json "$OUT/refs/" || die "snapshot the references"
STABLE_REF=$OUT/refs/r1.json GOOD_REF=$OUT/refs/r2.json BAD_REF=$OUT/refs/r3.json
BASE=$(jq -r .name "$STABLE_REF")
IMAGE_ARGS=()
if [ "$REHEARSAL" = 1 ]; then
  IMAGE_ARGS=(--image "${STUB_IMG:?REHEARSAL=1 needs STUB_IMG}")
  : "${CONTROLLER_REF:?REHEARSAL=1 needs CONTROLLER_REF}" "${GATEWAY_REF:?REHEARSAL=1 needs GATEWAY_REF}"
  CELL_DEADLINE=${CELL_DEADLINE:-$(( $(date +%s) + 86400 ))}
else
  [ "$(jq -r '.engine.profile' "$STABLE_REF")" = v0.27.1-a10g-cohost ] || die "r1 does not run the co-host profile"
  # The operator runs the digest config/manager pins, which ci.yml wrote after building the commit before it.
  # An operator built before the co-host profiles would refuse to render them, so the pin must postdate them.
  pin_commit=$(git log -1 --format=%H -- config/manager/kustomization.yaml)
  git show "$pin_commit:internal/controller/inference_engine.go" 2>/dev/null | grep -q 'VLLMProfileV0271A10GCohostSeqs2' \
    || die "the operator pin (${pin_commit:0:12}) was built before the co-host profiles; merge them and let ci.yml pin a new digest first"
fi
[[ ${CELL_DEADLINE:-} =~ ^[0-9]+$ ]] || die "CELL_DEADLINE must be epoch seconds"
[ $(( CELL_DEADLINE - $(date +%s) )) -ge $(( 1800 + ROUND_BUDGET_S )) ] \
  || die "CELL_DEADLINE leaves less than setup and one round; nothing is started"
cp "$PROMPT_FILE" "$OUT/prompt.txt" || die "copy the prompt"
STABLE_BACKEND=$SERVING_NS/$BASE
CANARY_BACKEND=$SERVING_NS/$BASE-canary
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty=$(git status --porcelain -- hack/model-release config internal api cmd | wc -l)"
  echo "context=$KCTX rehearsal=$REHEARSAL requests=$REQUESTS concurrency=$CONCURRENCY guard=$GUARD_CONCURRENCY rounds=$ROUNDS"
  echo "maxTokens=$MAX_TOKENS promptSha256=$(sha256sum "$PROMPT_FILE" | cut -c1-64)"
} >"$OUT/provenance.txt"

log "== preconditions"
k get --raw /readyz >/dev/null 2>&1 || die "the cluster at $KCTX does not answer"
for app in "$ROOT_APP" "$GW_APP"; do
  k -n argocd get application "$app" >/dev/null 2>&1 || die "Argo CD has no Application $app"
done
k -n "$NS" rollout status deploy/gateway --timeout=60s >>"$LOG" 2>&1 || die "the gateway is not rolled out"
OPDEP=$(k -n "$NS" get deploy -l control-plane=controller-manager -o name 2>>"$LOG")
[ "$(wc -w <<<"$OPDEP")" = 1 ] || die "not exactly one operator Deployment: '$OPDEP'"
[ -z "$(k get ns "$SERVING_NS" "$GIT_NS" --ignore-not-found -o name 2>>"$LOG")" ] \
  || die "$SERVING_NS or $GIT_NS already exists; the cell starts from neither"
if [ "$REHEARSAL" != 1 ]; then
  # The co-host profiles are placed only on the sharing node, so the run needs exactly one, Ready.
  SHARE_NODE=$(k get nodes -l platform.lkhun9311.github.io/gpu-sharing=true -o json 2>>"$LOG" \
    | jq -r '[.items[] | select(any(.status.conditions[]; .type == "Ready" and .status == "True"))]
      | if length == 1 then .[0].metadata.name else "" end')
  [ -n "$SHARE_NODE" ] || die "there is not exactly one Ready node of the sharing group"
  echo "$SHARE_NODE" >"$OUT/node.txt"
fi

# pinned_digest KUSTOMIZATION: the one digest a kustomization's images list pins, as ci.yml's pin step writes it.
pinned_digest() {
  python3 -I -c 'import sys, yaml
imgs = (yaml.safe_load(open(sys.argv[1])) or {}).get("images") or []
assert len(imgs) == 1, imgs
print(imgs[0]["digest"])' "$1"
}

# running_digests NAMESPACE SELECTOR: the image digests every non-terminating Pod runs, deduplicated.
running_digests() {
  k -n "$1" get pods -l "$2" -o json 2>>"$LOG" | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)
    | .status.containerStatuses[0].imageID // "-" | sub("^.*@"; "")] | unique | join(",")'
}

# gitops_push MSG: commits what is staged, pushes, asks the Applications to refresh, and prints the new SHA.
# The refresh is asked for so each step waits on the sync and not on Argo CD's three-minute poll.
gitops_push() {
  local msg=$1 app
  g diff --cached --quiet && { log "  commit '$msg' would change nothing"; return 1; }
  run g commit -q -m "$msg" || return 1
  run g push -q origin main || return 1
  for app in "$CRDS_APP" "$OPERATOR_APP" "$GW_APP" "$SHARING_APP" "$SERVING_APP"; do
    k -n argocd get application "$app" >/dev/null 2>&1 \
      && run k -n argocd annotate application "$app" argocd.argoproj.io/refresh=normal --overwrite
  done
  g rev-parse HEAD
}

# app_synced APP SHA STEP: waits until APP's sync revision and its last operation are SHA, Synced and Healthy, and
# appends one row to gitops/steps.tsv: step, app, sha, parent, subject, seconds to see it, seconds to sync it.
app_synced() {
  local app=$1 sha=$2 step=$3 t0 deadline seen= synced= el facts rev sync health phase oprev
  t0=$(now)
  deadline=$(until_s "$SYNC_TIMEOUT_S")
  while :; do
    el=$(awk -v a="$(now)" -v b="$t0" 'BEGIN { printf "%.3f", a - b }')
    facts=$(k -n argocd get application "$app" -o json 2>>"$LOG") || facts='{}'
    IFS=$'\t' read -r rev sync health phase oprev < <(jq -r '[.status.sync.revision // "-", .status.sync.status // "-",
      .status.health.status // "-", .status.operationState.phase // "-",
      .status.operationState.syncResult.revision // "-"] | @tsv' <<<"$facts")
    [ -z "$seen" ] && [ "$rev" = "$sha" ] && seen=$el
    # An InferenceDeployment has no Argo CD health check, so Healthy here says the sync applied, not that it serves;
    # await_ready is what says that.
    if [ "$rev" = "$sha" ] && [ "$sync" = Synced ] && [ "$phase" = Succeeded ] && [ "$oprev" = "$sha" ] \
        && [ "$health" = Healthy ]; then
      synced=$el
      break
    fi
    [ "$(date +%s)" -ge "$deadline" ] && break
    sleep 1
  done
  # What Argo CD said at the end is the only record of why a step did not sync, so it is kept for every step.
  printf '%s\n' "$facts" >"$OUT/gitops/application-$app-$step.json"
  [ -n "$synced" ] || k -n "$SERVING_NS" get inferencedeployments,deployments,pods -o json \
    >"$OUT/gitops/serving-$step.json" 2>>"$LOG" || true
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$step" "$app" "$sha" "$(g rev-parse "$sha^" 2>/dev/null || echo -)" \
    "$(g log -1 --format=%s "$sha" 2>/dev/null)" "${seen:--}" "${synced:-timeout}" "$sync" "$health" >>"$OUT/gitops/steps.tsv"
  [ -n "$synced" ] || { log "  $app did not sync ${sha:0:12} within ${SYNC_TIMEOUT_S}s: revision $rev, $sync, $health, operation $phase"; return 1; }
  log "  $app synced ${sha:0:12} ($step): seen ${seen}s, synced ${synced}s"
}

log "== git server and the seed"
# The root would undo a change to the gateway Application within its next sync, so its automated sync is off for the
# run, and only after no sync of it is running.
[ "$(k -n argocd get application "$ROOT_APP" -o jsonpath='{.status.operationState.phase}' 2>>"$LOG")" != Running ] \
  || die "$ROOT_APP has a sync running"
root_automated=$(k -n argocd get application "$ROOT_APP" -o json 2>>"$LOG" | jq -c '.spec.syncPolicy.automated // empty')
[ -n "$root_automated" ] || die "$ROOT_APP has no automated sync to restore; the cluster is not as the session leaves it"
gw_source=$(k -n argocd get application "$GW_APP" -o json 2>>"$LOG" | jq -c '.spec.source')
[ -n "$gw_source" ] && [ "$gw_source" != null ] || die "read $GW_APP's source"
k -n argocd get application "$ROOT_APP" "$GW_APP" -o json >"$OUT/gitops/applications-before.json" 2>>"$LOG"
ROOT_AUTOMATED=$root_automated
run k -n argocd patch application "$ROOT_APP" --type json -p '[{"op":"remove","path":"/spec/syncPolicy/automated"}]' \
  || die "turn off $ROOT_APP's automated sync"
OWN_GIT=1
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "start the git server"
apiVersion: v1
kind: Namespace
metadata:
  name: $GIT_NS
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: release-git
  namespace: $GIT_NS
spec:
  replicas: 1
  selector:
    matchLabels: {app: release-git}
  template:
    metadata:
      labels: {app: release-git}
    spec:
      containers:
        - name: git
          image: $GIT_IMAGE
          env: [{name: HOME, value: /tmp}]
          command: [sh, -c]
          # The repository lives only as long as the Pod; the run's own clone and bundle are the record.
          args:
            - git init -q --bare -b main /srv/git/release.git
              && git -C /srv/git/release.git config daemon.receivepack true
              && exec git daemon --export-all --enable=receive-pack --reuseaddr --base-path=/srv/git
              --listen=0.0.0.0 --port=9418 /srv/git
          ports: [{containerPort: 9418, name: git}]
          readinessProbe: {tcpSocket: {port: 9418}, periodSeconds: 2}
          volumeMounts: [{name: repo, mountPath: /srv/git}]
          resources: {requests: {cpu: 50m, memory: 64Mi}, limits: {memory: 256Mi}}
      volumes: [{name: repo, emptyDir: {}}]
---
apiVersion: v1
kind: Service
metadata:
  name: release-git
  namespace: $GIT_NS
spec:
  selector: {app: release-git}
  ports: [{name: git, port: 9418, targetPort: git}]
EOF
run k -n "$GIT_NS" rollout status deploy/release-git --timeout=300s || die "the git server did not start"
# forward ARGS...: a port-forward restarted whenever it ends, because one ends for good when its Pod is replaced.
forward() {
  ( trap 'kill $(jobs -p) 2>/dev/null; exit 0' TERM
    while :; do k port-forward "$@" >>"$OUT/port-forward.log" 2>&1 & wait $!; echo "$(date -u +%FT%TZ) forward $* ended" >>"$OUT/port-forward.log"; sleep 1; done ) &
  PF_PIDS+=($!)
}
forward -n "$GIT_NS" svc/release-git "$GIT_LOCAL:9418"
for _ in $(seq 1 30); do git ls-remote "git://127.0.0.1:$GIT_LOCAL/release.git" >/dev/null 2>&1 && break; sleep 1; done
git ls-remote "git://127.0.0.1:$GIT_LOCAL/release.git" >/dev/null 2>&1 || die "the git server does not answer"
run git init -q -b main "$CLONE" && run g remote add origin "git://127.0.0.1:$GIT_LOCAL/release.git" \
  && run g config user.name model-release-cell && run g config user.email model-release@localhost || die "git init"
cp -r config "$CLONE/config" || die "copy config"
rm -rf "${CLONE:?}/$SERVING_DIR" && mkdir -p "$CLONE/$SERVING_DIR" || die "the serving directory"
if [ "$REHEARSAL" = 1 ]; then
  # On kind the pins name what the cluster can pull; on EKS they are the ECR digests ci.yml wrote on main.
  (cd "$CLONE/config/manager" && kustomize edit set image "controller=$CONTROLLER_REF") >>"$LOG" 2>&1 \
    && (cd "$CLONE/config/gateway" && kustomize edit set image "gateway=$GATEWAY_REF") >>"$LOG" 2>&1 \
    || die "rehearsal pins"
fi
# The cell's tenant, its quota and its namespace are part of the serving state, so the stable's commit adds an
# engine to a tenant Argo CD already made.
# The namespace opts into the operator's weight cache; it sets no Pod Security level, which would refuse the hostPath.
# The rate limit is generous on purpose: a 429 inside a window would be refused as unattributed, not judged.
cat >"$CLONE/$SERVING_DIR/tenant.yaml" <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $SERVING_NS
  labels:
    platform.lkhun9311.github.io/engine-weight-cache: hostPath
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: $TENANT-quota
spec:
  tenant: $TENANT
  targetNamespace: $SERVING_NS
  gpuClass: a10g
  limits:
    gpuCount: 2
  rateLimit:
    requestsPerMinute: $QUOTA_RPM
    burst: 600
EOF
printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- tenant.yaml\n' \
  >"$CLONE/$SERVING_DIR/kustomization.yaml"
run g add -A && SEED_SHA=$(gitops_push "chore: seed the platform config from $(git rev-parse --short=12 HEAD)") \
  || die "seed commit"
printf 'step\tapp\tsha\tparent\tsubject\tseen_s\tsynced_s\tsync\thealth\n' >"$OUT/gitops/steps.tsv"
CDIG=$(pinned_digest "$CLONE/config/manager/kustomization.yaml") || die "read the operator pin"
GDIG=$(pinned_digest "$CLONE/config/gateway/kustomization.yaml") || die "read the gateway pin"
printf 'image\tdigest\nseed\t%s\ncontroller\t%s\ngateway\t%s\n' "$SEED_SHA" "$CDIG" "$GDIG" >"$OUT/gitops/pins.tsv"

log "== the platform through Argo CD, from the cell's repository"
# One commit configures what the cell needs of the platform, and is the one change to the seed's platform config.
# The gate reads every request's diagnostics entry, which the gateway keeps only when asked.
# The Deployment has no args, so the patch adds the list; the check after the sync fails if it ever replaced one.
# The operator gets a node directory for engine weights, which only a namespace labelled for it uses, so the cell's
# thirteen engine starts download the 5.75 GiB of weights once rather than thirteen times.
for f in config/gateway/kustomization.yaml config/manager/kustomization.yaml; do
  grep -q '^patches:' "$CLONE/$f" && die "$f already carries patches; the cell's patch would need merging"
done
cat >>"$CLONE/config/gateway/kustomization.yaml" <<'YAML'
patches:
- target: {kind: Deployment, name: gateway}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args
      value: ["--diagnostics-requests=20000"]
YAML
cat >>"$CLONE/config/manager/kustomization.yaml" <<'YAML'
patches:
- target: {kind: Deployment, name: controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --engine-weight-cache-dir=/var/lib/gpu-platform/engine-weights
YAML
for d in config/gateway config/operator config/operator-webhook; do
  kustomize build "$CLONE/$d" >"$OUT/gitops/rendered-${d//\//-}.yaml" 2>>"$LOG" || die "$d does not build with the cell's patch"
done
run g add config/gateway/kustomization.yaml config/manager/kustomization.yaml \
  && DIAG_SHA=$(gitops_push "chore: configure the platform for the release cell") || die "platform commit"
# The CRDs, the operator and the gateway all follow the cell's repository for the run, so a merge to main during it
# cannot change the platform under a round.
for app in "$CRDS_APP" "$OPERATOR_APP" "$GW_APP"; do
  src=$(k -n argocd get application "$app" -o json 2>>"$LOG" | jq -c '.spec.source // empty') || src=
  if [ -z "$src" ]; then
    [ "$REHEARSAL" = 1 ] && { log "  no Application $app on this cluster; it stays as the rehearsal applied it"; continue; }
    die "Argo CD has no Application $app"
  fi
  APP_SOURCES[$app]=$src
  run k -n argocd patch application "$app" --type merge \
    -p "{\"spec\":{\"source\":{\"repoURL\":\"$REPO_URL\",\"targetRevision\":\"main\"}}}" || die "move $app"
  run k -n argocd annotate application "$app" argocd.argoproj.io/refresh=normal --overwrite
  # A move that renders the same resources leaves the Application Synced, and automated sync starts no operation for
  # it, so its last operation would stay at the old repository's revision; the cell asks for the sync it waits on.
  run k -n argocd patch application "$app" --type merge \
    -p "{\"operation\":{\"initiatedBy\":{\"username\":\"model-release-cell\"},\"sync\":{\"revision\":\"$DIAG_SHA\"}}}"
  app_synced "$app" "$DIAG_SHA" "platform-$app" || die "$app did not sync the platform commit"
done
run k -n "$NS" rollout status deploy/gateway --timeout=300s || die "gateway rollout"
run k -n "$NS" rollout status "$OPDEP" --timeout=300s || die "operator rollout"
[ "$(running_digests "$NS" app.kubernetes.io/component=gateway)" = "$GDIG" ] \
  || die "the gateway runs $(running_digests "$NS" app.kubernetes.io/component=gateway), the pin is $GDIG"
k -n "$NS" get deploy gateway -o json | jq -e '.spec.template.spec.containers[0].args == ["--diagnostics-requests=20000"]' \
  >/dev/null || die "the synced gateway's arguments are not exactly the diagnostics flag"
[ "$(running_digests "$NS" control-plane=controller-manager)" = "$CDIG" ] \
  || die "the operator runs $(running_digests "$NS" control-plane=controller-manager), the pin is $CDIG"
if [ -n "${APP_SOURCES[$OPERATOR_APP]:-}" ]; then
  k -n "$NS" get "$OPDEP" -o json | jq -e '.spec.template.spec.containers[0].args
    | index("--engine-weight-cache-dir=/var/lib/gpu-platform/engine-weights")' >/dev/null \
    || die "the synced operator does not carry the weight cache directory"
fi
log "  operator ${CDIG:0:19} and gateway ${GDIG:0:19} run the pins, synced from ${DIAG_SHA:0:12}"

# application_yaml NAME PATH NAMESPACE: an Application of the cell's repository.
# Its finalizer makes deleting it at the end prune what it deployed, the engines that hold the card included.
application_yaml() {
  cat <<EOF
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: $1
  namespace: argocd
  finalizers: [resources-finalizer.argocd.argoproj.io]
spec:
  project: default
  source:
    repoURL: $REPO_URL
    targetRevision: main
    path: $2
  destination:
    server: https://kubernetes.default.svc
    namespace: $3
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
EOF
}

if [ "$REHEARSAL" != 1 ]; then
  log "== the time-slicing device plugin through Argo CD"
  application_yaml "$SHARING_APP" config/nvidia-device-plugin-timeslicing "$NS" >"$OUT/gitops/timeslicing-application.yaml"
  OWN_SHARING=1
  run k apply -f "$OUT/gitops/timeslicing-application.yaml" || die "create the time-slicing Application"
  app_synced "$SHARING_APP" "$DIAG_SHA" timeslicing || die "the time-slicing Application did not sync"
  deadline=$(( $(date +%s) + 300 ))
  until [ "$(k get node "$SHARE_NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>>"$LOG")" = 2 ]; do
    [ "$(date +%s)" -ge "$deadline" ] && die "$SHARE_NODE does not advertise two nvidia.com/gpu after the time-slicing plugin synced"
    sleep 5
  done
  k get node "$SHARE_NODE" -o json >"$OUT/node.json" 2>>"$LOG"
  log "  $SHARE_NODE advertises nvidia.com/gpu 2"
fi

application_yaml "$SERVING_APP" "$SERVING_DIR" "$SERVING_NS" >"$OUT/gitops/serving-application.yaml"
OWN_SERVING=1
run k apply -f "$OUT/gitops/serving-application.yaml" || die "create the serving Application"
app_synced "$SERVING_APP" "$DIAG_SHA" tenant || die "the serving Application did not sync the tenant"
# The CRD and the admission webhook the cluster runs must take the stable's profile in the tenant's namespace before
# any engine is committed, so a platform that cannot serve the cell stops here and not after a commit.
"${REL[@]}" render --ref "$STABLE_REF" --ref-source "$REFS_DIR/r1.json" --role stable --base "$BASE" --namespace "$SERVING_NS" \
  "${IMAGE_ARGS[@]}" --out "$OUT/gitops/dry-run.yaml" 2>>"$LOG" \
  && run k apply --dry-run=server -f "$OUT/gitops/dry-run.yaml" || die "the cluster refuses the stable's InferenceDeployment"

# The key is added to the gateway's secret, which no Application owns.
KEY=$(python3 -I -c 'import secrets; print("rc-" + secrets.token_hex(16))')
OWN_KEY=1
run k -n "$NS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$KEY\":\"$TENANT\"}}" \
  || die "add the tenant's key"

# The gateway's metrics port is not on its Service, so both forwards go to the Deployment.
# A forward is a client path only: the gate reads the gateway's own first-content time from its diagnostics, so the
# forward's latency is in no judged figure; a request the forward drops is still counted as failed.
forward -n "$NS" deploy/gateway "$GW_LOCAL:8080" "$METRICS_LOCAL:8081"
for _ in $(seq 1 30); do curl -s -o /dev/null "$METRICS_URL" && break; sleep 1; done
curl -sf -o /dev/null "$METRICS_URL" || die "the gateway's metrics did not answer through the port-forward"

# await_ready NAME GEN REF OUT: the controller observed GEN, the Deployment renders REF's arguments, every replica Ready.
await_ready() {
  local name=$1 gen=$2 ref=$3 out=$4 want deadline facts
  want=$("${REL[@]}" expect-args --ref "$ref") || return 1
  deadline=$(until_s "$WAIT_S")
  while :; do
    facts=$(jq -cn --argjson i "$(k -n "$SERVING_NS" get inferencedeployment "$name" -o json 2>>"$LOG" || echo null)" \
      --argjson d "$(k -n "$SERVING_NS" get deploy "$name" -o json 2>>"$LOG" || echo null)" --argjson gen "$gen" --argjson want "$want" '
      {observed: (($i.status.observedGeneration // 0) >= $gen), phase: $i.status.phase,
       renders: ($d.spec.template.spec.containers[0].args == $want),
       converged: ($d != null and ($d.status.observedGeneration // 0) == $d.metadata.generation
         and ($d.spec.replicas // 0) > 0 and ($d.status.updatedReplicas // 0) == $d.spec.replicas
         and ($d.status.readyReplicas // 0) == $d.spec.replicas and ($d.status.replicas // 0) == $d.spec.replicas)}
      | .ready = (.observed and .phase == "Ready" and .renders and .converged)') || facts='{"ready": false}'
    if [ "$(jq -r .ready <<<"$facts")" = true ]; then
      jq --argjson t "$(date +%s)" '. + {result: "ready", at: $t}' <<<"$facts" >"$out"
      return 0
    fi
    [ "$(date +%s)" -ge "$deadline" ] && { jq '. + {result: "timeout"}' <<<"$facts" >"$out"; return 1; }
    sleep 5
  done
}

# await_gone NAME: the object and its Pods are gone, read from the API server; a failed read is not an absence.
await_gone() {
  local deadline obj pods
  deadline=$(until_s "$WAIT_S")
  while :; do
    if obj=$(k -n "$SERVING_NS" get inferencedeployment "$1" --ignore-not-found -o name 2>>"$LOG") \
        && pods=$(k -n "$SERVING_NS" get pods -l "app.kubernetes.io/instance=$1" -o name 2>>"$LOG") \
        && [ -z "$obj" ] && [ -z "$pods" ]; then
      return 0
    fi
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 3
  done
}

generation_of() { k -n "$SERVING_NS" get inferencedeployment "$1" -o jsonpath='{.metadata.generation}' 2>>"$LOG"; }

# render_to ROLE REF FILE: the InferenceDeployment REF renders for ROLE, written into the clone.
render_to() {
  "${REL[@]}" render --ref "$2" --ref-source "$REFS_DIR/$(basename "$2")" --role "$1" --base "$BASE" \
    --namespace "$SERVING_NS" "${IMAGE_ARGS[@]}" --out "$CLONE/$SERVING_DIR/$3" 2>>"$LOG"
}

# commit_stable REF SUBJECT STEP: writes REF as the stable, commits, waits for the sync, prints the generation.
commit_stable() {
  local sha
  render_to stable "$1" stable.yaml || return 1
  if ! grep -q '^- stable.yaml$' "$CLONE/$SERVING_DIR/kustomization.yaml"; then
    (cd "$CLONE/$SERVING_DIR" && kustomize edit add resource stable.yaml) >>"$LOG" 2>&1 || return 1
  fi
  run g add "$SERVING_DIR" || return 1
  sha=$(gitops_push "$2") || return 1
  app_synced "$SERVING_APP" "$sha" "$3" || return 1
  generation_of "$BASE"
}

# commit_canary REF STEP: adds REF as the canary in one commit, which a roll-back reverts.
commit_canary() {
  local sha
  render_to canary "$1" canary.yaml || return 1
  (cd "$CLONE/$SERVING_DIR" && kustomize edit add resource canary.yaml) >>"$LOG" 2>&1 || return 1
  run g add "$SERVING_DIR" || return 1
  sha=$(gitops_push "feat: serve $(jq -r .revision "$1") as the canary") || return 1
  app_synced "$SERVING_APP" "$sha" "$2" || return 1
  generation_of "$BASE-canary"
}

# remove_canary WHY STEP: after a promotion a commit removing it; after a roll-back git revert of the commit adding it.
remove_canary() {
  local sha canary
  if [ "$1" = promote ]; then
    (cd "$CLONE/$SERVING_DIR" && kustomize edit remove resource canary.yaml) >>"$LOG" 2>&1 || return 1
    run g rm -q "$SERVING_DIR/canary.yaml" && run g add "$SERVING_DIR" || return 1
    sha=$(gitops_push "chore: remove the canary now that stable serves its revision") || return 1
  else
    # The commit is found in the history and not carried in a variable, because commit_canary runs in a subshell.
    canary=$(g log -1 --format=%H --grep='^feat: serve .* as the canary$')
    [ -n "$canary" ] && [ "$canary" = "$(g rev-parse HEAD)" ] || { log "  the last commit is not a canary to revert"; return 1; }
    run g revert --no-edit "$canary" && run g push -q origin main || return 1
    run k -n argocd annotate application "$SERVING_APP" argocd.argoproj.io/refresh=normal --overwrite
    sha=$(g rev-parse HEAD)
  fi
  app_synced "$SERVING_APP" "$sha" "$2"
}

# pods_json NAME FILE: the engine's Pods, which carry its restarts and its last termination reason.
pods_json() {
  k -n "$SERVING_NS" get pods -l "app.kubernetes.io/instance=$1" -o json >"$2" 2>>"$LOG" || echo '{"items":[]}' >"$2"
}

# note_restarts NAME: appends every engine container's restart count and last termination reason seen now.
# It runs before each deletion or restart, because a deleted Pod's restarts are gone with it.
note_restarts() {
  local f
  f=$(mktemp "$OUT/pods.XXXXXX")
  pods_json "$1" "$f"
  jq -c '.items[] | {pod: .metadata.name, restarts: ([.status.containerStatuses[]?.restartCount] | add // 0),
    oom: ([.status.containerStatuses[]?.lastState.terminated.reason // empty] | index("OOMKilled") != null)}' "$f" \
    >>"$OUT/restarts.jsonl" 2>>"$LOG"
  rm -f "$f"
}

# engine_memory NAME ROLE: the card the engine runs on, the card's memory in use, and the KV cache the engine reports.
engine_memory() {
  local name=$1 role=$2 pod smi kv
  [ "$REHEARSAL" = 1 ] && return 0
  pod=$(k -n "$SERVING_NS" get pods -l "app.kubernetes.io/instance=$name" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
  [ -n "$pod" ] || { log "  no Pod for $name to read memory from"; return 1; }
  smi=$(k -n "$SERVING_NS" exec "$pod" -- nvidia-smi --query-gpu=uuid,memory.used,memory.total --format=csv,noheader,nounits 2>>"$LOG")
  k -n "$SERVING_NS" logs "$pod" >"$OUT/engine-$role-$pod.log" 2>>"$LOG"
  kv=$(sed -n 's/.*GPU KV cache size: \([0-9,]*\) tokens.*/\1/p' "$OUT/engine-$role-$pod.log" | tail -1 | tr -d ,)
  jq -cn --arg pod "$pod" --arg role "$role" --arg smi "$smi" --arg kv "$kv" '
    ($smi | split(",") | map(gsub("^ +| +$"; ""))) as $s
    | {pod: $pod, role: $role, uuid: $s[0], memoryUsedMiB: ($s[1] | tonumber? // null),
       memoryTotalMiB: ($s[2] | tonumber? // null), kvTokens: ($kv | tonumber? // null)}' >>"$OUT/memory.jsonl"
}

# The sharing node must stay the same Ready node; anything else is outside what the cell tests.
check_node() {
  [ "$REHEARSAL" = 1 ] && return 0
  local ready
  # A read that fails says nothing about the node, so it is kept apart from the events that make a run INVALID.
  if ! ready=$(k get node "$SHARE_NODE" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>>"$LOG") || [ -z "$ready" ]; then
    echo "{\"error\": \"node $SHARE_NODE not read at $(date -u +%FT%TZ)\"}" >>"$OUT/collection-errors.jsonl"
    return 0
  fi
  [ "$ready" = True ] || echo "{\"event\": \"node $SHARE_NODE Ready=$ready at $(date -u +%FT%TZ)\"}" >>"$OUT/external.jsonl"
}

# guard_start DIR TAG / guard_stop DIR TAG START END: traffic on the model through an action, at the window's load.
guard_start() {
  local dir=$1 tag=$2
  rm -f "$dir/$tag.stop"
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/$tag-metrics-before.json"
  "${REL[@]}" guard --url "$URL" --key "$KEY" --model "$BASE" --run-id "$(basename "$dir")-$tag" \
    --concurrency "$GUARD_CONCURRENCY" --pause-s "$GUARD_PAUSE_S" --stop-file "$dir/$tag.stop" --max-s "$GUARD_MAX_S" \
    --rows "$dir/$tag-rows.jsonl" "${PAYLOAD[@]}" >>"$LOG" 2>&1 &
  GUARD_PID=$!
  sleep 3
}
guard_stop() {
  local dir=$1 tag=$2 started=$3 ended=$4
  sleep 5
  touch "$dir/$tag.stop"
  wait "$GUARD_PID"
  guard_rc=$?
  GUARD_PID=
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/$tag-metrics-after.json"
  "${REL[@]}" guard-check --rule cohost-recreate --rows "$dir/$tag-rows.jsonl" --stable-backend "$STABLE_BACKEND" \
    --action-start "$started" --action-end "$ended" --metrics-before "$dir/$tag-metrics-before.json" \
    --metrics-after "$dir/$tag-metrics-after.json" --tenant "$TENANT" --model "$BASE" >"$dir/$tag.json" 2>>"$LOG"
  [ -s "$dir/$tag.json" ] || echo '{"passed": false, "reason": "no guard summary"}' >"$dir/$tag.json"
  # A guard that stopped on its own bound covered less than the action, so it cannot pass.
  if [ "$guard_rc" != 0 ]; then
    jq --argjson rc "$guard_rc" '. + {guardExit: $rc, passed: false}' "$dir/$tag.json" >"$dir/$tag.json.tmp" \
      && mv "$dir/$tag.json.tmp" "$dir/$tag.json"
  fi
}

# release_round NAME CREF: one canary of CREF beside the stable r1, judged, then promoted or reverted.
release_round() {
  local name=$1 cref=$2 dir=$OUT/$1 gen before after started ended decision= action rollout=null untouched=null
  mkdir -p "$dir"
  log "== $name: $(jq -r '.revision + " (" + (.engine.profile // "stub") + ")"' "$cref") over r1"
  before=$(k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json | jq -c '{generation: .metadata.generation, spec}')
  # The stable is watched while the canary loads, compiles and allocates its cache on the same card.
  guard_start "$dir" canary-start
  started=$(now)
  if gen=$(commit_canary "$cref" "$name-canary"); then
    await_ready "$BASE-canary" "$gen" "$cref" "$dir/canary-wait.json" || log "  the canary never became Ready"
  else
    log "  the canary commit did not sync"
  fi
  ended=$(now)
  guard_stop "$dir" canary-start "$started" "$ended"
  engine_memory "$BASE-canary" canary
  check_node
  if [ "$(jq -r .result "$dir/canary-wait.json" 2>/dev/null)" = ready ] \
      && run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id "$name-settle" \
           --backends "$STABLE_BACKEND,$CANARY_BACKEND" --max-s 120 "${PAYLOAD[@]}"; then
    run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-before.json"
    run "${REL[@]}" load --url "$URL" --diag-base "$GW" --key "$KEY" --model "$BASE" --run-id "$name" \
      --requests "$REQUESTS" --concurrency "$CONCURRENCY" --timeout-s 120 --rows "$dir/rows.jsonl" \
      --window "$dir/window.json" "${PAYLOAD[@]}"
    run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-after.json"
    run "${REL[@]}" decide --rows "$dir/rows.jsonl" --window "$dir/window.json" --before "$dir/metrics-before.json" \
      --after "$dir/metrics-after.json" --stable-ref "$STABLE_REF" --canary-ref "$cref" --artifacts-root . \
      --stable-backend "$STABLE_BACKEND" --canary-backend "$CANARY_BACKEND" --tenant "$TENANT" --out "$dir/record.json"
    "${REL[@]}" recheck --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
      --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" >"$dir/recheck.txt" 2>&1
    decision=$("${REL[@]}" action --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
      --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" 2>>"$LOG")
  fi
  [ -s "$dir/record.json" ] || jq -n '{schema: "model-release-record/v1", verdict: "refused",
    reasons: [{code: "not-judged", detail: "the canary was not Ready, or the gateway never routed to both arms"}]}' >"$dir/record.json"
  action=$(jq -r '.action // "remove-canary"' <<<"${decision:-null}" 2>/dev/null)
  log "  verdict $(jq -c '{verdict, reasons: [.reasons[]? | {code, relative, absolute}], arms: (.arms // {} | map_values({rows, errors, ttftP99Ms}))}' "$dir/record.json"); action $action"

  note_restarts "$BASE"
  note_restarts "$BASE-canary"
  guard_start "$dir" guard
  started=$(now)
  if [ "$action" = promote ]; then
    # The canary already runs the candidate, so it answers while the stable engine restarts in place on its device;
    # the canary is removed by a later commit, only once the stable serves the candidate.
    k -n "$SERVING_NS" get deploy "$BASE" -o json >"$dir/stable-before-deployment.json" 2>>"$LOG"
    pods_json "$BASE" "$dir/stable-before-pods.json"
    promoted=0
    gen=$(commit_stable "$cref" "feat: promote $(jq -r .revision "$cref") to stable" "$name-promote") \
      && await_ready "$BASE" "$gen" "$cref" "$dir/stable-wait.json" && promoted=1
    k -n "$SERVING_NS" get deploy "$BASE" -o json >"$dir/stable-after-deployment.json" 2>>"$LOG"
    pods_json "$BASE" "$dir/stable-after-pods.json"
    "${REL[@]}" rollout-check --dep-before "$dir/stable-before-deployment.json" --dep-after "$dir/stable-after-deployment.json" \
      --pods-before "$dir/stable-before-pods.json" --pods-after "$dir/stable-after-pods.json" --ref "$cref" \
      >"$dir/rollout.json" 2>>"$LOG" || promoted=0
    rollout=$(jq -c . "$dir/rollout.json" 2>/dev/null || echo null)
    engine_memory "$BASE" stable
    note_restarts "$BASE-canary"
    # The canary goes only once the stable serves the candidate; otherwise it may be the one engine still serving,
    # so the run stops here with both left as they are for the evidence, and the rounds after it are not run.
    if [ "$promoted" = 1 ]; then
      remove_canary promote "$name-remove-canary" && await_gone "$BASE-canary" || STOPPED="$name: the canary was not removed"
    else
      STOPPED="$name: the stable did not become Ready on the candidate, or the roll-out check failed"
    fi
  else
    remove_canary rollback "$name-revert" && await_gone "$BASE-canary" || STOPPED="$name: the canary was not reverted"
    after=$(k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json | jq -c '{generation: .metadata.generation, spec}')
    if [ "$before" = "$after" ]; then untouched=true; else untouched=false; fi
  fi
  ended=$(now)
  guard_stop "$dir" guard "$started" "$ended"
  check_node
  jq --arg action "$action" --argjson guard "$(cat "$dir/guard.json")" --argjson start "$(cat "$dir/canary-start.json")" \
     --argjson rollout "${rollout:-null}" --argjson untouched "$untouched" --arg recheck "$(tail -1 "$dir/recheck.txt" 2>/dev/null)" \
     '. + {driver: {action: $action, guard: $guard, canaryStartGuard: $start, rollout: $rollout,
                    stableUntouched: $untouched, recheck: $recheck}}' "$dir/record.json" >"$dir/release-record.json"

  if [ "$action" = promote ] && [ -z "$STOPPED" ]; then
    # The next round starts from r1 again; this restart has no canary beside it, so it is recorded and not judged.
    log "  reset the stable to r1"
    note_restarts "$BASE"
    if gen=$(commit_stable "$STABLE_REF" "chore: reset stable to $(jq -r .revision "$STABLE_REF")" "$name-reset") \
        && await_ready "$BASE" "$gen" "$STABLE_REF" "$dir/reset-wait.json"; then
      engine_memory "$BASE" reset
    else
      STOPPED="$name: the stable did not return to r1, so the next round has no baseline"
    fi
  fi
  [ -n "$STOPPED" ] && log "  STOPPED: $STOPPED"
}

log "== stable r1 and the single-engine baseline"
mkdir -p "$OUT/baseline"
gen=$(commit_stable "$STABLE_REF" "feat: serve $(jq -r .revision "$STABLE_REF") as stable" stable) || die "commit the stable"
await_ready "$BASE" "$gen" "$STABLE_REF" "$OUT/baseline/wait.json" || die "the stable never became Ready"
engine_memory "$BASE" stable-alone
run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id baseline-settle --backends "$STABLE_BACKEND" \
  --max-s 120 "${PAYLOAD[@]}" || die "the gateway never routed to the stable"
# The same load as a gate window, on the stable alone, so the stable arm of each window can be set against it.
run "${REL[@]}" load --url "$URL" --diag-base "$GW" --key "$KEY" --model "$BASE" --run-id baseline \
  --requests "$REQUESTS" --concurrency "$CONCURRENCY" --timeout-s 120 --rows "$OUT/baseline/rows.jsonl" \
  --window "$OUT/baseline/window.json" "${PAYLOAD[@]}" || die "the baseline load"
python3 -I hack/model-release/cohost_judge.py --summarise-baseline "$OUT/baseline/rows.jsonl" >"$OUT/baseline/summary.json" \
  || die "summarise the baseline"
# A second baseline at half the concurrency gives the lone engine the load one arm of a paired window has, so the
# report can separate sharing the card from sharing the clients; it is reported, not judged.
mkdir -p "$OUT/baseline-half"
run "${REL[@]}" load --url "$URL" --diag-base "$GW" --key "$KEY" --model "$BASE" --run-id baseline-half \
  --requests $(( REQUESTS / 2 )) --concurrency $(( (CONCURRENCY + 1) / 2 )) --timeout-s 120 \
  --rows "$OUT/baseline-half/rows.jsonl" --window "$OUT/baseline-half/window.json" "${PAYLOAD[@]}"
python3 -I hack/model-release/cohost_judge.py --summarise-baseline "$OUT/baseline-half/rows.jsonl" \
  >"$OUT/baseline-half/summary.json" 2>>"$LOG"

# Good and bad rounds alternate, so neither kind runs only on a fresher or a more worn card than the other.
for i in $(seq 1 "$ROUNDS"); do
  for kind in good bad; do
    [ -n "$STOPPED" ] && break 2
    if [ $(( CELL_DEADLINE - $(date +%s) )) -lt "$ROUND_BUDGET_S" ]; then
      STOPPED="the deadline leaves less than one round before $kind-$i"
      log "  STOPPED: $STOPPED"
      break 2
    fi
    if [ "$kind" = good ]; then release_round "good-$i" "$GOOD_REF"; else release_round "bad-$i" "$BAD_REF"; fi
  done
done
note_restarts "$BASE"
[ -n "$STOPPED" ] && jq -n --arg why "$STOPPED" '{stopped: $why}' >"$OUT/stopped.json"

g log --reverse --format='%H%x09%P%x09%s%x09%T' >"$OUT/gitops/git-log.tsv"
run g bundle create "$OUT/gitops/release-repo.bundle" --all
"${REL[@]}" gitops-check --log "$OUT/gitops/git-log.tsv" --steps "$OUT/gitops/steps.tsv" --mode eks-cohost \
  >"$OUT/gitops/check.json" 2>>"$LOG"
jq -s '.' "$OUT/memory.jsonl" >"$OUT/memory.json" 2>/dev/null || echo '[]' >"$OUT/memory.json"
jq -s '{counts: (group_by(.pod) | map({key: .[0].pod, value: (map(.restarts) | max)}) | from_entries),
        oomKilled: ([.[] | select(.oom) | .pod] | unique)}' "$OUT/restarts.jsonl" >"$OUT/restarts.json" 2>/dev/null \
  || echo '{"counts": {}, "oomKilled": []}' >"$OUT/restarts.json"
[ -s "$OUT/external.jsonl" ] && jq -s '{events: [.[].event]}' "$OUT/external.jsonl" >"$OUT/external.json"
[ "$REHEARSAL" = 1 ] && log "== REHEARSAL=1: memory and node are not read on kind, so E1 fails by design there"
python3 -I hack/model-release/cohost_judge.py "$OUT" >"$OUT/summary.json"
status=$?
log "== $(jq -c '{verdict, findings: (.findings | map_values(length))}' "$OUT/summary.json")"
exit "$status"
