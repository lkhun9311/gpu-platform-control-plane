#!/usr/bin/env bash
# Records one GitOps promotion and its rollback on a kind cluster of its own, with Argo CD tracking a local git repository.
#
# Why this exists:
# ci.yml's pin step commits the operator and gateway digests straight to main, and Argo CD deploys whatever main pins.
# The way back from a bad pin is therefore another commit, and nothing had shown that a revert commit really returns the
# running Pod to the digest it replaced.
# This drill shows that one round trip, on kind, and records the evidence for each step.
#
# What it does, on a cluster named $CLUSTER that it creates and deletes itself:
#   1. builds the gateway from Dockerfile.gateway as image X, and X plus one LABEL as image Y, and pushes both to a
#      registry container on the kind network, so each has a registry digest the way CI's push gives one;
#   2. serves a bare repository holding a copy of config/gateway through `git daemon` in a container on the kind
#      network, so Argo CD pulls from this machine and nothing touches GitHub;
#      a daemon on the host, at the kind network's gateway address, was tried first and its connections from the
#      repo-server timed out, most likely dropped by the host's firewall, and container-to-container traffic on the
#      bridge does not pass through the host's input rules;
#   3. installs Argo CD from the argo-cd chart at the version infra/aws/argo-bootstrap pins, and applies
#      config/argocd/gateway.yaml with its repoURL changed and nothing else;
#   4. commit A pins X with the same `kustomize edit set image` ci.yml runs, commit B pins Y the same way, and then
#      `git revert B` makes the third commit.
# For each of the three commits it records the commit SHA, the digest that commit pins, the Application's sync
# revision, sync status and health, the digest the gateway Pod is actually running, a smoke request through the
# gateway Service, and the seconds until the Application saw the revision, finished syncing it, and the Pod ran it.
# An in-cluster prober also hits /readyz twice a second for the whole drill, so the gap each Recreate rollout leaves
# is recorded beside the steps.
#
# What it asserts (verdict.txt; `judge DIR` re-scores a run directory with no cluster):
#   - X and Y are two different registry digests;
#   - each commit pins the digest its step expects, and A, B and the revert are three commits in one linear history;
#   - after each commit the Application reports that commit as its sync revision and its last sync, Synced and
#     Healthy, and exactly one gateway Pod is Ready and running the expected digest;
#   - the smoke request was answered at every step: /readyz 200, and an unauthenticated chat completion 401 with the
#     gateway's Bearer challenge, which only the gateway's own request pipeline sends;
#   - the final running digest is X;
#   - the Application's sync history is A, then B, then the revert.
# Convergence seconds and the prober's gaps are recorded, not judged, because one run on kind registers no bound.
# A step whose Application keeps an error condition for ERROR_GRACE seconds, or that does not converge in STEP_TIMEOUT,
# stops the drill there and prints the Application's own condition message, rather than waiting on a failure in silence.
#
# What it does not show: anything about EKS, ECR, the app-of-apps root or the other Applications, a CI workflow
# making the commits, a webhook, or a change in behaviour between X and Y, which run the same binary.
# The README written into the run directory says this in full.
#
# Expected runtime: 15 to 30 minutes.
# The gateway image build takes 2 to 5 minutes (longer with a cold Go module cache), the cluster about 1, and the
# Argo CD install 2 to 4 while it pulls its images.
# Each of the three steps then waits for Argo CD's own refresh, about three minutes by default, unless
# REFRESH=annotate asks for a refresh right after each push, which brings the whole drill to about 12 minutes.
# Expected memory: about 3 GiB on the host while the cluster runs.
# The kind node is capped at NODE_MEMORY (4g) and holds Argo CD's seven Pods, the gateway and the prober.
# The image build before the cluster exists peaks at about 1.5 GiB.
# The run refuses to start below MIN_AVAIL_GIB of available memory, because other sessions share this machine.
#
# Before the first run: `make kustomize`, because the pin commits use the same kustomize CLI as ci.yml.
#
# Usage:
#   hack/argo-revert-drill.sh              run the drill
#   hack/argo-revert-drill.sh judge DIR    re-judge a run directory, with no cluster
#
# Environment:
#   CLUSTER=argo-revert   the kind cluster to create; it must not exist, and only the cluster this run created is deleted
#   OUT=dir               the run directory (default results/<UTC date>-argo-revert-drill-<UTC time>); it must be empty
#   REFRESH=poll          poll waits for Argo CD's own refresh, as production does with no webhook; annotate asks for one
#   STEP_TIMEOUT=600      seconds each step may take to converge
#   ERROR_GRACE=90        seconds an Application error condition may last before the step fails with its message
#   REG_PORT=5055         the host port the registry container listens on, on 127.0.0.1
#   NODE_MEMORY=4g        the kind node's memory cap
#   MIN_AVAIL_GIB=6       the available memory below which the run refuses to start
#   KEEP=1                leaves the cluster, the registry and the git server up
#   ALLOW_DIRTY=1         runs with uncommitted changes under the paths the drill builds and deploys from
#
# Exit 0 is PASS, 1 an assertion that failed, 2 a refusal or a setup failure.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd) || exit 2

# judge DIR: prints one ok or FAIL line per check and a verdict line, and returns 0 for PASS and 1 for FAIL.
# It reads only the run directory's TSV files, so an archived run can be re-scored without a cluster.
judge() {
  python3 - "$1" <<'PY'
import csv
import os
import re
import sys

d = sys.argv[1]
oks, fails = [], []
HEX = re.compile(r"^sha256:[0-9a-f]{64}$")
SHA = re.compile(r"^[0-9a-f]{40}$")


def rows(name):
    with open(os.path.join(d, name), newline="") as f:
        return list(csv.DictReader(f, delimiter="\t"))


try:
    images = {r["image"]: r["digest"] for r in rows("images.tsv")}
    steps = rows("steps.tsv")
    history = [r["revision"] for r in rows("history.tsv")]
except (OSError, KeyError, csv.Error) as e:
    print(f"FAIL: the run directory cannot be judged: {e}")
    print("verdict: FAIL")
    sys.exit(1)

x, y = images.get("X", ""), images.get("Y", "")
if HEX.match(x) and HEX.match(y) and x != y:
    oks.append(f"X {x[:19]} and Y {y[:19]} are two different registry digests")
else:
    fails.append(f"X '{x}' and Y '{y}' are not two different sha256 digests")

names = [s.get("step", "") for s in steps]
if names != ["A", "B", "revert"]:
    fails.append(f"the steps are {names}, want A, B, revert")
want = {"A": x, "B": y, "revert": x}
commit = {s.get("step", ""): s.get("commit", "") for s in steps}

for s in steps:
    n = s.get("step", "")
    w = want.get(n, "")
    c = s.get("commit", "")
    checks = [
        (SHA.match(c) is not None, f"commit '{c}' is not a full SHA"),
        (s.get("pinned_in_git") == w, f"pinned in git '{s.get('pinned_in_git')}', want '{w}'"),
        (s.get("app_revision") == c, f"Application revision '{s.get('app_revision')}', want the commit"),
        (s.get("op_revision") == c, f"last sync revision '{s.get('op_revision')}', want the commit"),
        (s.get("app_sync") == "Synced", f"sync status '{s.get('app_sync')}', want Synced"),
        (s.get("op_phase") == "Succeeded", f"last sync phase '{s.get('op_phase')}', want Succeeded"),
        (s.get("app_health") == "Healthy", f"health '{s.get('app_health')}', want Healthy"),
        (s.get("gateway_pods") == "1", f"{s.get('gateway_pods')} gateway Pods, want 1"),
        (s.get("running_digest") == w, f"running digest '{s.get('running_digest')}', want '{w}'"),
        (re.fullmatch(r"[0-9]+(\.[0-9]+)?", s.get("converged_s", "")) is not None,
         f"did not converge: converged_s is '{s.get('converged_s')}', Application condition '{s.get('app_condition', '-')}'"),
        (s.get("smoke_readyz") == "200", f"smoke /readyz answered '{s.get('smoke_readyz')}', want 200"),
        (s.get("smoke_chat") == "401" and s.get("smoke_challenge") == "yes",
         f"smoke chat answered '{s.get('smoke_chat')}' with challenge '{s.get('smoke_challenge')}', want 401 with a Bearer challenge"),
    ]
    bad = [m for good, m in checks if not good]
    if bad:
        fails.extend(f"{n}: {m}" for m in bad)
    else:
        oks.append(f"{n}: {c[:12]} pins {w[:19]}, Synced, Healthy, one Pod running it, smoke answered, converged in {s['converged_s']} s")

# A linear history is what a revert on main gives; a reset or a force push would also return to X and is not this drill.
if commit.get("B") and steps and commit.get("A"):
    parents = {s.get("step", ""): s.get("parent", "") for s in steps}
    if parents.get("B") == commit["A"] and parents.get("revert") == commit["B"]:
        oks.append("B's parent is A and the revert's parent is B")
    else:
        fails.append(f"history is not linear: B's parent '{parents.get('B')}', the revert's parent '{parents.get('revert')}'")
if len({commit.get(n) for n in ("A", "B", "revert")}) != 3:
    fails.append("A, B and the revert are not three different commits")

last = steps[-1] if steps else {}
if last.get("step") == "revert" and HEX.match(x) and last.get("running_digest") == x:
    oks.append(f"the final running digest is X, {x[:19]}")
else:
    fails.append(f"the final running digest '{last.get('running_digest')}' is not X '{x}'")

seq = []
for r in history:
    if not seq or seq[-1] != r:
        seq.append(r)
expect = [commit.get(n, "") for n in ("A", "B", "revert")]
if seq == expect:
    oks.append("the Application's sync history is A, B, revert")
else:
    fails.append(f"the Application's sync history is {[r[:12] for r in seq]}, want {[r[:12] for r in expect]}")

for m in oks:
    print(f"ok: {m}")
for m in fails:
    print(f"FAIL: {m}")
print("verdict:", "FAIL" if fails else "PASS")
sys.exit(1 if fails else 0)
PY
}

case "${1:-}" in
  judge)
    if [ $# -ne 2 ] || [ ! -d "$2" ]; then
      echo "usage: $0 judge RUN_DIR" >&2
      exit 2
    fi
    judge "$2"
    exit $?
    ;;
  "") ;;
  *)
    echo "usage: $0 [judge RUN_DIR]" >&2
    exit 2
    ;;
esac

# shellcheck source=hack/lib/kind-owned.sh
. "$ROOT/hack/lib/kind-owned.sh" || exit 2
cd "$ROOT" || exit 2
export PATH="$ROOT/bin:$PATH"

CLUSTER=${CLUSTER:-argo-revert}
KCTX=kind-$CLUSTER
NODE=$CLUSTER-control-plane
# Every image is pinned by digest, so two runs of this drill differ only in what the drill changes.
NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
REG_IMAGE=registry:3@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
PROBE_IMAGE=curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69
# The git server runs the Argo CD image, because it ships git-daemon and alpine/git does not.
GIT_IMAGE=quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909
ARGO_CHART_REPO=https://argoproj.github.io/argo-helm
ARGO_VARS=infra/aws/argo-bootstrap/variables.tf
REG_NAME=$CLUSTER-registry
GIT_NAME=$CLUSTER-git
REG_PORT=${REG_PORT:-5055}
REFRESH=${REFRESH:-poll}
STEP_TIMEOUT=${STEP_TIMEOUT:-600}
ERROR_GRACE=${ERROR_GRACE:-90}
NODE_MEMORY=${NODE_MEMORY:-4g}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-6}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${OUT:-results/$(date -u +%Y-%m-%d)-argo-revert-drill-${STAMP#*T}}
NS=gpu-platform-control-plane-system
APP=gpu-platform-gateway
PROBE_NS=argo-revert-probe
SVC_URL=http://gateway.$NS.svc:8080
IMG_LOCAL=argo-revert-drill/gateway
IMG_REPO=localhost:$REG_PORT/gateway-drill
# Containers this run starts carry this label, so the teardown removes those and never one that only shares a name.
RUN_LABEL=argo-revert-drill.run=$KO_RUN_ID

# A refusal happens before anything exists, so it writes nothing, not even the run directory.
refuse() {
  echo "argo-revert-drill: refusing: $*" >&2
  exit 2
}

# --- refusals, before anything is built or created ------------------------------------------------------------------
case $REFRESH in poll | annotate) ;; *) refuse "REFRESH=$REFRESH; want poll or annotate" ;; esac
for v in REG_PORT STEP_TIMEOUT ERROR_GRACE MIN_AVAIL_GIB; do
  [[ ${!v} =~ ^[0-9]+$ ]] || refuse "$v=${!v} is not a whole number"
done
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
  refuse "$OUT already holds files; a run directory records one run"
fi
for tool in docker kind kubectl helm kustomize jq git python3 curl ss awk; do
  command -v "$tool" >/dev/null || refuse "missing tool $tool (kustomize comes from make kustomize)"
done

# The chart version is read from the Terraform that installs Argo CD on EKS, so the drill cannot drift from it.
ARGO_CHART=$(awk '/variable "argocd_chart_version"/ { f = 1 } f && /default[[:space:]]*=/ { gsub(/.*=[[:space:]]*"|".*/, ""); print; exit }' "$ARGO_VARS" 2>/dev/null)
[[ $ARGO_CHART =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || refuse "could not read argocd_chart_version's default from $ARGO_VARS (got '$ARGO_CHART')"

# The archive names a commit as the source of image X and of the manifests, which is false with these paths edited.
DIRTY_PATHS=(cmd internal go.mod go.sum Dockerfile.gateway config/gateway config/argocd/gateway.yaml config/crd
  hack/argo-revert-drill.sh hack/lib/kind-owned.sh "$ARGO_VARS")
dirty=$(git status --porcelain -- "${DIRTY_PATHS[@]}" 2>&1) || refuse "git status failed: $dirty"
if [ -n "$dirty" ] && [ "${ALLOW_DIRTY:-0}" != 1 ]; then
  refuse "uncommitted changes under the paths the drill builds and deploys from, so no commit names what ran: $(tr '\n' ' ' <<<"$dirty")"
fi

avail_kib=$(awk '/^MemAvailable:/ { print $2 }' /proc/meminfo 2>/dev/null)
[[ $avail_kib =~ ^[0-9]+$ ]] || refuse "could not read MemAvailable from /proc/meminfo"
if [ $((avail_kib / 1048576)) -lt "$MIN_AVAIL_GIB" ]; then
  refuse "$((avail_kib / 1048576)) GiB available, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB; another cluster may be running"
fi

# ss's own failure is a refusal, because an empty listing read as "nothing listens" would pass every port.
listening=$(ss -ltnH 2>&1) || refuse "ss could not list listening sockets: $listening"
if awk '{ print $4 }' <<<"$listening" | grep -qE "[:.]$REG_PORT\$"; then
  refuse "port $REG_PORT is already listening; set REG_PORT"
fi

for name in "$REG_NAME" "$GIT_NAME"; do
  found=$(docker ps -a -q --filter "name=^/${name}\$" 2>&1) || refuse "docker could not list containers: $found"
  [ -z "$found" ] || refuse "a container named $name already exists and this run did not create it"
done

rc=0
ko_listed "$CLUSTER" || rc=$?
case $rc in
  0) refuse "a kind cluster named $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create" ;;
  2) refuse "kind could not list its clusters" ;;
esac

# --- the run --------------------------------------------------------------------------------------------------------
mkdir -p "$OUT" || refuse "could not create $OUT"
OUT_ABS=$(cd "$OUT" && pwd) || refuse "could not resolve $OUT"
LOG=$OUT/log.txt
# Credentials and scratch repositories stay out of the run directory, which is meant to be committed.
WORK=$(mktemp -d "${TMPDIR:-/tmp}/argo-revert-drill.XXXXXX") || refuse "mktemp failed"
KUBECONFIG=$WORK/kubeconfig
export KUBECONFIG
CLONE=$WORK/clone
SRV=$WORK/srv
OWN_CLUSTER=0
BUILT=0

now() { date +%s.%N; }
since() { awk -v a="$(now)" -v b="$1" 'BEGIN { printf "%.3f", a - b }'; }
log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() {
  echo "+ $*" >>"$LOG"
  "$@" >>"$LOG" 2>&1
}
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }
g() { git -C "$CLONE" "$@"; }

write_setup_failed_readme() {
  cat >"$OUT/README.md" <<EOF
# GitOps promotion and rollback drill on kind: setup failed

The run of \`hack/argo-revert-drill.sh\` at commit \`$(git rev-parse HEAD)\` stopped before the drill could finish.
It stopped at: $1.
Nothing about promotion or rollback was shown by this run.
\`log.txt\` holds the commands and their output.
EOF
}

die() {
  log "SETUP FAILED at: $*"
  printf 'verdict: SETUP-FAILED at %s\n' "$*" >"$OUT/verdict.txt"
  write_setup_failed_readme "$*"
  tail -20 "$LOG" >&2
  exit 2
}

teardown() {
  if [ "${KEEP:-0}" = 1 ]; then
    log "KEEP=1: leaving cluster $CLUSTER, containers $REG_NAME and $GIT_NAME, and $WORK, which $GIT_NAME serves"
    return
  fi
  local id
  for id in $(docker ps -a -q --filter "label=$RUN_LABEL" 2>>"$LOG"); do
    docker rm -f -v "$id" >>"$LOG" 2>&1 || log "teardown: could not remove container $id"
  done
  if [ "$OWN_CLUSTER" = 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
  if [ "$BUILT" = 1 ]; then
    docker image rm "$IMG_LOCAL:x-$STAMP" "$IMG_LOCAL:y-$STAMP" "$IMG_REPO:x-$STAMP" "$IMG_REPO:y-$STAMP" >>"$LOG" 2>&1 || true
  fi
  rm -rf -- "$WORK"
}
trap teardown EXIT
# An interrupt or a TERM becomes an ordinary exit, so the EXIT trap runs and the cluster does not outlive the run.
trap 'exit 130' INT TERM

log "argo-revert-drill: cluster $CLUSTER, run directory $OUT, Argo CD chart $ARGO_CHART, REFRESH=$REFRESH"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_paths=$(grep -c . <<<"$dirty")"
  echo "started_utc=$STAMP"
  echo "cluster=$CLUSTER node_image=$NODE_IMAGE node_memory=$NODE_MEMORY"
  echo "argo_chart=argo-cd $ARGO_CHART from $ARGO_CHART_REPO, read from $ARGO_VARS"
  echo "registry_image=$REG_IMAGE probe_image=$PROBE_IMAGE"
  echo "refresh=$REFRESH step_timeout=$STEP_TIMEOUT"
  echo "kind=$(kind version 2>&1)"
  echo "kubectl=$(kubectl version --client -o json 2>/dev/null | jq -r '.clientVersion.gitVersion' 2>/dev/null)"
  echo "helm=$(helm version --short 2>&1)"
  echo "kustomize=$(kustomize version 2>&1)"
  echo "docker=$(docker version --format '{{.Server.Version}}' 2>&1)"
  echo "git=$(git --version)"
  echo "other_kind_clusters=$(kind get clusters 2>/dev/null | grep -vx -- "$CLUSTER" | tr '\n' ' ')"
} >"$OUT/provenance.txt"

log "== images X and Y"
BUILT=1
run docker build -f Dockerfile.gateway -t "$IMG_LOCAL:x-$STAMP" . || die "build image X from Dockerfile.gateway"
# Y is X with one label, so the two digests differ while the binary, and so every answer the smoke reads, is the same.
printf 'FROM %s\nLABEL drill.variant=y\n' "$IMG_LOCAL:x-$STAMP" | run docker build -t "$IMG_LOCAL:y-$STAMP" - ||
  die "build image Y"

log "== cluster $CLUSTER"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
# containerd reads per-registry hosts files from here, which is how the node reaches the registry container by name.
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- role: control-plane
  image: $NODE_IMAGE
EOF
run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" --wait 120s || die "kind create $CLUSTER"
OWN_CLUSTER=1
# Other sessions share this machine, so the node is capped rather than left to grow.
run docker update --memory "$NODE_MEMORY" --memory-swap "$NODE_MEMORY" "$NODE" || die "cap the node's memory"

log "== registry $REG_NAME"
run docker run -d --restart=no --name "$REG_NAME" --label "$RUN_LABEL" --network kind \
  -p "127.0.0.1:$REG_PORT:5000" "$REG_IMAGE" || die "start the registry container"
run docker exec "$NODE" mkdir -p "/etc/containerd/certs.d/localhost:$REG_PORT" || die "make the node's registry hosts directory"
printf '[host."http://%s:5000"]\n' "$REG_NAME" |
  run docker exec -i "$NODE" cp /dev/stdin "/etc/containerd/certs.d/localhost:$REG_PORT/hosts.toml" ||
  die "point the node at the registry"
ready=0
for _ in $(seq 1 30); do
  curl -sf -o /dev/null "http://127.0.0.1:$REG_PORT/v2/" && { ready=1; break; }
  sleep 1
done
[ "$ready" = 1 ] || die "the registry did not answer on 127.0.0.1:$REG_PORT"

# push_digest TAG SOURCE: pushes SOURCE as IMG_REPO:TAG and prints the digest the registry itself serves for it.
# The registry's answer is used rather than docker's, because it is the digest the node resolves when it pulls.
push_digest() {
  local tag=$1 src=$2 d
  run docker tag "$src" "$IMG_REPO:$tag" || return 1
  run docker push "$IMG_REPO:$tag" || return 1
  d=$(curl -sfI \
    -H "Accept: application/vnd.oci.image.index.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.list.v2+json" \
    -H "Accept: application/vnd.oci.image.manifest.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.v2+json" \
    "http://127.0.0.1:$REG_PORT/v2/gateway-drill/manifests/$tag" | tr -d '\r' |
    awk -F': ' 'tolower($1) == "docker-content-digest" { print $2 }')
  [[ $d =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  echo "$d"
}
X=$(push_digest "x-$STAMP" "$IMG_LOCAL:x-$STAMP") || die "push X and read its registry digest"
Y=$(push_digest "y-$STAMP" "$IMG_LOCAL:y-$STAMP") || die "push Y and read its registry digest"
[ "$X" != "$Y" ] || die "X and Y have the same digest $X, so the drill could not tell them apart"
printf 'image\tdigest\treference\tsource\nX\t%s\t%s@%s\tDockerfile.gateway at %s\nY\t%s\t%s@%s\tX plus LABEL drill.variant=y\n' \
  "$X" "$IMG_REPO" "$X" "$(git rev-parse HEAD)" "$Y" "$IMG_REPO" "$Y" >"$OUT/images.tsv"
log "X=$X Y=$Y"
# Both are pulled now, so each step's time is Argo CD and the rollout, not a registry transfer that ECR would not match.
for d in "$X" "$Y"; do
  run docker exec "$NODE" crictl pull "$IMG_REPO@$d" || die "pull $IMG_REPO@$d onto the node"
done

log "== local git repository"
mkdir -p "$SRV" || die "make $SRV"
run git init -q --bare -b main "$SRV/drill.git" || die "git init the bare repository"
run git clone -q "$SRV/drill.git" "$CLONE" || die "clone the bare repository"
run g config user.name argo-revert-drill || die "set the drill's git identity"
run g config user.email argo-revert-drill@localhost || die "set the drill's git identity"
mkdir -p "$CLONE/config" && cp -r config/gateway "$CLONE/config/gateway" || die "copy config/gateway"
run g add -A || die "stage the seed"
run g commit -q -m "chore: seed the gateway manifests from $(git rev-parse --short=12 HEAD)" || die "commit the seed"
run g push -q origin main || die "push the seed"
# The server runs as this user, so the bind-mounted repository is owned by the reader and git's ownership check passes.
# It is read-only because serving a fetch never writes, and the drill's own pushes go to the same directory from the host.
run docker run -d --restart=no --name "$GIT_NAME" --label "$RUN_LABEL" --network kind --user "$(id -u):$(id -g)" \
  -e HOME=/tmp -v "$SRV:/srv/git:ro" --entrypoint git "$GIT_IMAGE" \
  daemon --export-all --reuseaddr --base-path=/srv/git --listen=0.0.0.0 --port=9418 /srv/git || die "start the git server container"
GIT_IP=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$GIT_NAME" 2>>"$LOG")
[[ $GIT_IP =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "read the git server's address on the kind network (got '$GIT_IP')"
# By address, because the Pods' DNS does not resolve docker's container names.
REPO_URL=git://$GIT_IP/drill.git
# Two checks before Argo CD is involved, so an unreachable server is a setup failure named here and not a stalled step.
# The first fetches from another container on the kind network, which shows the daemon serves the repository.
# The second opens a connection from the node, whose network namespace the repo-server's traffic leaves through.
served=0
for _ in $(seq 1 10); do
  run docker run --rm --label "$RUN_LABEL" --network kind --user "$(id -u):$(id -g)" -e HOME=/tmp --entrypoint git \
    "$GIT_IMAGE" ls-remote "$REPO_URL" main && { served=1; break; }
  sleep 1
done
[ "$served" = 1 ] || die "the git server does not serve $REPO_URL on the kind network"
run docker exec "$NODE" timeout 5 bash -c "exec 3<>/dev/tcp/$GIT_IP/9418" || die "the node cannot reach the git server at $GIT_IP:9418"

log "== Argo CD (argo-cd chart $ARGO_CHART), CRDs, prober"
run helm --kubeconfig "$KUBECONFIG" --kube-context "$KCTX" install argo-cd argo-cd --repo "$ARGO_CHART_REPO" \
  --version "$ARGO_CHART" -n argocd --create-namespace --wait --timeout 10m || die "install Argo CD"
# The gateway's cache watches the platform's custom resources and reports ready only after it syncs them.
kustomize build config/crd 2>>"$LOG" | run k apply --server-side -f - || die "apply the CRDs"
run k create namespace "$PROBE_NS" || die "create $PROBE_NS"
# The prober asks from inside the cluster, through the Service, because a port-forward hides what a client sees.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "create the prober"
apiVersion: v1
kind: Pod
metadata:
  name: prober
  namespace: $PROBE_NS
spec:
  terminationGracePeriodSeconds: 1
  containers:
  - name: curl
    image: $PROBE_IMAGE
    command: ["/bin/sh", "-c"]
    args:
    - |
      while :; do
        echo "readyz \$(curl -s -o /dev/null -m 1 -w '%{http_code}' $SVC_URL/readyz)"
        sleep 0.5
      done
EOF
run k -n "$PROBE_NS" wait --for=condition=Ready pod/prober --timeout=180s || die "the prober did not become Ready"
# Found by the chart's component label, because the object's name depends on how the chart shortens the release name.
CONTROLLER=$(k -n argocd get statefulset -l app.kubernetes.io/component=application-controller -o name 2>>"$LOG" | head -1)
[ -n "$CONTROLLER" ] || die "find the Argo CD application controller"
{
  echo "argo_chart=$ARGO_CHART"
  echo "controller_image=$(k -n argocd get "$CONTROLLER" -o jsonpath='{.spec.template.spec.containers[0].image}' 2>&1)"
  echo "argocd-cm=$(k -n argocd get cm argocd-cm -o json 2>&1 | jq -c '.data // {}' 2>&1)"
  echo "argocd-cmd-params-cm=$(k -n argocd get cm argocd-cmd-params-cm -o json 2>&1 | jq -c '.data // {}' 2>&1)"
} >"$OUT/argocd-settings.txt"

# pin DIGEST: the commit ci.yml's pin step makes, with the same kustomize command on the same file.
pin() {
  (cd "$CLONE/config/gateway" && kustomize edit set image "gateway=$IMG_REPO@$1") >>"$LOG" 2>&1 || return 1
  run g add config/gateway/kustomization.yaml || return 1
  if g diff --cached --quiet; then
    log "pinning $1 changed nothing"
    return 1
  fi
  run g commit -q -m "chore: pin gateway image to digest ${1:7:12}"
}

# push: publishes main and prints the moment the push returned, which is when Argo CD could first see the commit.
push() {
  run g push -q origin main || return 1
  now
}

refresh() {
  if [ "$REFRESH" = annotate ]; then
    run k -n argocd annotate application "$APP" argocd.argoproj.io/refresh=normal --overwrite
  fi
}

# smoke: one request to /readyz and one unauthenticated chat completion, through the Service, from the prober.
# The 401 with the gateway's Bearer challenge comes from the gateway's request pipeline, which a bare probe does not run.
# It retries for up to 15 seconds because the Service's endpoints can trail the Pod's readiness.
smoke() {
  local i rz hdr chat chal
  SMOKE=(- - no 0)
  for i in $(seq 1 15); do
    rz=$(k -n "$PROBE_NS" exec prober -- curl -s -o /dev/null -m 3 -w '%{http_code}' "$SVC_URL/readyz" 2>>"$LOG")
    hdr=$(k -n "$PROBE_NS" exec prober -- curl -s -m 3 -o /dev/null -D - -X POST -H 'Content-Type: application/json' \
      -d '{}' "$SVC_URL/v1/chat/completions" 2>>"$LOG" | tr -d '\r')
    chat=$(awk 'NR == 1 { print $2 }' <<<"$hdr")
    chal=no
    grep -qi '^www-authenticate: bearer' <<<"$hdr" && chal=yes
    SMOKE=("${rz:--}" "${chat:--}" "$chal" "$i")
    [ "$rz" = 200 ] && [ "$chat" = 401 ] && [ "$chal" = yes ] && return 0
    sleep 1
  done
  return 1
}

# Empty and null fields become "-", because read with a tab IFS merges empty fields and shifts every column after them.
JQ_APP='def d: if . == null or . == "" then "-" else tostring end;
  [(.status.sync.revision | d), (.status.sync.status | d), (.status.health.status | d),
   (.status.operationState.phase | d), (.status.operationState.syncResult.revision | d),
   (([.status.conditions[]? | select(.type | test("Error$")) | "\(.type): \(.message)"]
     + (if .status.operationState.phase == "Failed" or .status.operationState.phase == "Error"
        then ["sync \(.status.operationState.phase): \(.status.operationState.message)"] else [] end))
    | first // null | d | gsub("[\t\n]"; " ") | .[0:400])] | @tsv'
JQ_PODS='def d: if . == null or . == "" then "-" else tostring end;
  [.items[] | select(.metadata.deletionTimestamp == null)] as $p
  | [($p | length), ($p[0].metadata.name | d), ($p[0].status.containerStatuses[0].imageID | d | sub("^.*@"; "")),
     ([$p[0].status.conditions[]? | select(.type == "Ready") | .status][0] | d)] | @tsv'

printf 'step\tclock_from\tcommit\tparent\tpinned_in_git\texpected_digest\tapp_revision\tapp_sync\tapp_health\top_phase\top_revision\tgateway_pods\tpod\trunning_digest\tseen_s\tsynced_s\tconverged_s\tsmoke_readyz\tsmoke_chat\tsmoke_challenge\tsmoke_attempts\tapp_condition\n' >"$OUT/steps.tsv"
printf 'step\tstart_epoch\tend_epoch\n' >"$OUT/timing.tsv"

# converge STEP SHA DIGEST T0 CLOCK_FROM: waits until the Application has synced SHA and one Ready Pod runs DIGEST.
# Every change of the observed state is written to transitions-STEP.tsv, so a step that fails shows where it stopped.
# An error condition that outlasts ERROR_GRACE ends the step at once, because Argo CD retries a ComparisonError forever
# and the step would otherwise wait out STEP_TIMEOUT with the cause visible only in the Application's status.
# The grace exists because a refresh can report an error once and clear it on the next attempt.
converge() {
  local step=$1 sha=$2 want=$3 t0=$4 from=$5 deadline seen="" synced="" conv="" el app pods state last="" err_since=""
  local rev sync health phase oprev cond npods pod running ready pinned parent
  deadline=$(($(date +%s) + STEP_TIMEOUT))
  printf 'elapsed_s\tapp_revision\tapp_sync\tapp_health\top_phase\top_revision\tapp_condition\tgateway_pods\tpod\trunning_digest\tready\n' \
    >"$OUT/transitions-$step.tsv"
  while :; do
    el=$(since "$t0")
    app=$(k -n argocd get application "$APP" -o json 2>>"$LOG") || app='{}'
    pods=$(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o json 2>>"$LOG") || pods='{"items":[]}'
    IFS=$'\t' read -r rev sync health phase oprev cond < <(jq -r "$JQ_APP" <<<"$app")
    IFS=$'\t' read -r npods pod running ready < <(jq -r "$JQ_PODS" <<<"$pods")
    state="$rev	$sync	$health	$phase	$oprev	$cond	$npods	$pod	$running	$ready"
    if [ "$state" != "$last" ]; then
      printf '%s\t%s\n' "$el" "$state" >>"$OUT/transitions-$step.tsv"
      last=$state
    fi
    [ -z "$seen" ] && [ "$rev" = "$sha" ] && seen=$el
    if [ -z "$synced" ] && [ "$rev" = "$sha" ] && [ "$sync" = Synced ] && [ "$phase" = Succeeded ] && [ "$oprev" = "$sha" ]; then
      synced=$el
    fi
    if [ -n "$synced" ] && [ "$health" = Healthy ] && [ "$npods" = 1 ] && [ "$ready" = True ] && [ "$running" = "$want" ]; then
      conv=$el
      break
    fi
    if [ "$cond" = - ]; then
      err_since=""
    elif [ -z "$err_since" ]; then
      err_since=$(date +%s)
    elif [ $(($(date +%s) - err_since)) -ge "$ERROR_GRACE" ]; then
      conv=error
      break
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      conv=timeout
      break
    fi
    sleep 1
  done
  printf '%s\t%s\t%s\n' "$step" "$t0" "$(now)" >>"$OUT/timing.tsv"
  log "$step: seen ${seen:--} s, synced ${synced:--} s, converged $conv s; running ${running:0:19}, want ${want:0:19}"
  case $conv in
    error) log "$step FAILED: the Application held an error condition for ${ERROR_GRACE}s: $cond" ;;
    timeout) log "$step FAILED: no convergence within ${STEP_TIMEOUT}s; sync $sync, health $health, condition: $cond" ;;
  esac
  # A step that failed is not smoked, so a dead step costs no extra 15 seconds before the drill reports it.
  if [ "$conv" = error ] || [ "$conv" = timeout ]; then
    SMOKE=(- - no 0)
  else
    smoke || log "$step: the smoke request was not answered as expected: ${SMOKE[*]}"
  fi
  log "$step: smoke readyz ${SMOKE[0]}, chat ${SMOKE[1]}, challenge ${SMOKE[2]}, attempts ${SMOKE[3]}"
  k -n argocd get application "$APP" -o json >"$OUT/application-$step.json" 2>>"$LOG"
  pinned=$(g show "$sha:config/gateway/kustomization.yaml" 2>>"$LOG" | grep -oE 'sha256:[0-9a-f]{64}' | head -1)
  parent=$(g rev-parse "$sha^" 2>>"$LOG")
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$step" "$from" "$sha" "${parent:--}" "${pinned:--}" "$want" "$rev" "$sync" "$health" "$phase" "$oprev" \
    "$npods" "$pod" "$running" "${seen:--}" "${synced:--}" "$conv" "${SMOKE[@]}" "$cond" >>"$OUT/steps.tsv"
  case $conv in error | timeout) return 1 ;; esac
}

# The Application under test is the repository's own gateway Application; only its source is moved to the local daemon.
sed "s|repoURL: https://github.com/lkhun9311/gpu-platform-control-plane.git|repoURL: $REPO_URL|" config/argocd/gateway.yaml \
  >"$WORK/gateway-app.yaml" || die "write the Application"
diff config/argocd/gateway.yaml "$WORK/gateway-app.yaml" >"$OUT/application-diff.txt"
[ "$(grep -c '^[<>]' "$OUT/application-diff.txt")" = 2 ] || die "the Application differs from config/argocd/gateway.yaml in more than repoURL"

STEPS_DONE=0
drill() {
  local sha t0
  log "== step A: pin X and create the Application"
  pin "$X" || die "commit A"
  push >/dev/null || die "push A"
  sha=$(g rev-parse HEAD)
  run k apply -f "$WORK/gateway-app.yaml" || die "apply the Application"
  t0=$(now)
  converge A "$sha" "$X" "$t0" application-created || return
  STEPS_DONE=1

  log "== step B: pin Y"
  pin "$Y" || die "commit B"
  t0=$(push) || die "push B"
  sha=$(g rev-parse HEAD)
  B_SHA=$sha
  refresh
  converge B "$sha" "$Y" "$t0" push || return
  STEPS_DONE=2

  log "== step revert: git revert B"
  run g revert --no-edit "$B_SHA" || die "git revert B"
  t0=$(push) || die "push the revert"
  sha=$(g rev-parse HEAD)
  refresh
  converge revert "$sha" "$X" "$t0" push || return
  STEPS_DONE=3
}
drill
log "steps converged: $STEPS_DONE of 3"
if [ "$STEPS_DONE" != 3 ]; then
  echo "argo-revert-drill: stopped after $STEPS_DONE of 3 steps; see $OUT/steps.tsv and $OUT/transitions-*.tsv" >&2
fi

log "== evidence"
k -n argocd get application "$APP" -o json >"$OUT/application-final.json" 2>>"$LOG"
{
  printf 'id\trevision\tdeployed_at\n'
  jq -r '.status.history[]? | [.id, .revision, .deployedAt] | @tsv' "$OUT/application-final.json" 2>>"$LOG"
} >"$OUT/history.tsv"
k -n "$PROBE_NS" logs prober --timestamps >"$OUT/probe.log" 2>>"$LOG"
k -n argocd logs "$CONTROLLER" --tail=2000 2>>"$LOG" |
  grep -F "$APP" >"$OUT/controller.log"
{
  for c in $(g rev-list --reverse main); do
    echo "$(g log -1 --format='%H %P %s' "$c")"
    echo "  pins: $(g show "$c:config/gateway/kustomization.yaml" | grep -E 'digest:|newName:' | tr -s ' ' | tr '\n' ' ')"
  done
} >"$OUT/git-log.txt" 2>>"$LOG"
run g bundle create "$OUT_ABS/drill-repo.bundle" main || log "could not write the git bundle"

# The prober's gaps: for each step, the probes between its start and its end, how many failed, and the longest run of
# failures, measured from the first failed probe to the next answered one.
python3 - "$OUT/probe.log" "$OUT/timing.tsv" >"$OUT/probe-windows.tsv" 2>>"$LOG" <<'PY'
import csv
import sys
from datetime import datetime, timezone

probes = []
with open(sys.argv[1]) as f:
    for line in f:
        parts = line.split()
        if len(parts) != 3 or parts[1] != "readyz":
            continue
        ts = parts[0].rstrip("Z")
        head, _, frac = ts.partition(".")
        t = datetime.strptime(head, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc).timestamp()
        probes.append((t + float("0." + (frac or "0")), parts[2]))
print("step\tprobes\tfailed\tlongest_failed_run_s")
with open(sys.argv[2]) as f:
    for row in csv.DictReader(f, delimiter="\t"):
        a, b = float(row["start_epoch"]), float(row["end_epoch"])
        win = [p for p in probes if a <= p[0] <= b]
        failed = sum(1 for _, c in win if c != "200")
        longest, start = 0.0, None
        for t, c in win:
            if c != "200" and start is None:
                start = t
            elif c == "200" and start is not None:
                longest, start = max(longest, t - start), None
        if start is not None:
            longest = max(longest, win[-1][0] - start)
        print(f"{row['step']}\t{len(win)}\t{failed}\t{longest:.3f}")
PY

judge "$OUT" | tee "$OUT/verdict.txt"
verdict_rc=${PIPESTATUS[0]}

# The README is written from the run's own files, so each figure in it can be traced to the row it came from.
{
  echo "# GitOps promotion and rollback drill on kind"
  echo
  echo "## What was run"
  echo
  echo "- **Script:** \`hack/argo-revert-drill.sh\` at commit \`$(git rev-parse HEAD)\`, started $STAMP (UTC); \`provenance.txt\` lists the tool versions."
  echo "- **Cluster:** kind cluster \`$CLUSTER\`, one node, \`$NODE_IMAGE\`, capped at $NODE_MEMORY."
  echo "- **Argo CD:** the argo-cd chart $ARGO_CHART, the version \`$ARGO_VARS\` pins, at its default settings; \`argocd-settings.txt\` records the controller image and both ConfigMaps."
  echo "- **Application:** \`config/argocd/gateway.yaml\` with only its repoURL changed (\`application-diff.txt\`), so automated sync, prune and self-heal are the repository's own."
  echo "- **Git:** a bare repository on this machine, served by \`git daemon\` from a container on the kind network (\`$GIT_IMAGE\`), which Argo CD reached at \`git://<container address>/drill.git\`; \`drill-repo.bundle\` holds its four commits and \`git-log.txt\` what each pins."
  echo "- **Images:** X built from \`Dockerfile.gateway\` at the commit above, Y is X plus one label; both pushed to a \`registry:3\` container and pulled onto the node before the drill (\`images.tsv\`)."
  echo "- **Refresh:** REFRESH=$REFRESH; with poll the Application found each commit by Argo CD's own periodic refresh, with annotate a refresh was requested right after each push."
  echo
  echo "## Steps"
  echo
  echo "| Step | Commit | Pinned in git | Application revision | Sync, health | Running digest | Smoke: readyz, chat | Seen, synced, converged (s) | Clock from |"
  echo "|---|---|---|---|---|---|---|---|---|"
  awk -F'\t' 'NR > 1 { printf "| %s | `%s` | `%s` | `%s` | %s, %s | `%s` | %s, %s (challenge %s) | %s, %s, %s | %s |\n", $1, substr($3, 1, 12), substr($5, 1, 19), substr($7, 1, 12), $8, $9, substr($14, 1, 19), $18, $19, $20, $15, $16, $17, $2 }' "$OUT/steps.tsv"
  echo
  echo "Every value is copied from \`steps.tsv\`; \`transitions-<step>.tsv\` holds each change of state the drill observed, with its elapsed seconds."
  echo "Step A's clock starts when the Application was created, so it is a first sync, not a promotion, and is not comparable with B and the revert, whose clocks start when the push returned."
  echo "Times are read by a client polling once a second, so they carry up to a second of polling delay."
  echo
  echo "## Availability during each step"
  echo
  echo "| Step | Probes | Failed | Longest failed run (s) |"
  echo "|---|---|---|---|"
  awk -F'\t' 'NR > 1 { printf "| %s | %s | %s | %s |\n", $1, $2, $3, $4 }' "$OUT/probe-windows.tsv"
  echo
  echo "An in-cluster prober asked the gateway Service's /readyz twice a second for the whole drill (\`probe.log\`, timestamps from the kubelet)."
  echo "The gateway Deployment uses the Recreate strategy, so each rollout is expected to leave a gap while the old Pod drains and the new one becomes ready; this records its length and does not judge it."
  echo
  echo "## Verdict"
  echo
  echo '```'
  cat "$OUT/verdict.txt"
  echo '```'
  echo
  echo "## What this shows"
  echo
  echo "On one kind cluster, with Argo CD at the chart version the EKS bootstrap pins and the repository's own gateway Application, a commit that pinned a second digest was deployed, and \`git revert\` of that commit returned the running gateway Pod to the first digest, with the gateway answering after each step."
  echo "The verdict above says whether every assertion held in this run."
  echo
  echo "## What this does not show"
  echo
  echo "- **Not EKS or ECR:** one kind node, one environment; the registry is a local \`registry:3\` container, and its digests stand in for ECR's."
  echo "- **Not CI:** this script made the commits, with the same \`kustomize edit set image\` command \`ci.yml\` runs; no workflow ran, no image was built by CI, and the pin's \`[skip ci]\` push to GitHub was not exercised."
  echo "- **Not GitHub:** Argo CD read a local repository over \`git://\`; GitHub's latency, authentication and rate limits played no part, and no webhook was configured."
  echo "- **Not a behavioural rollback:** X and Y run the same binary and differ only by a label, so the smoke request cannot tell them apart; the running digest is the evidence of which image ran."
  echo "- **Not the platform:** only the gateway Application ran; the root app-of-apps, the operator and the other Applications were not installed, and the operator's pin, which \`ci.yml\` commits beside the gateway's, was not changed."
  echo "- **Not a timing claim:** one run, with both images already on the node; the convergence seconds include Argo CD's refresh interval, the rollout and a second of polling, and say nothing about a production cluster."
} >"$OUT/README.md"

exit "$verdict_rc"
